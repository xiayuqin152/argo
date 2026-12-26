package sessions

import (
	"bytes"
	"cmp"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/perfmode"
)

// ReadChatUserTurns is backed by a bounded, incremental compact-event cache.
// A streaming transcript usually appends a few KiB at a time; the cache
// rescans only the new complete records and replays the compact state machine
// over the previously validated window instead of re-reading up to 256 MiB.

const (
	userTurnsCacheMaxEntries       = 128
	ecoUserTurnsCacheMaxEntries    = 32
	userTurnsCacheMaxEvents        = 32768
	userTurnsCacheMaxBytes         = 4 << 20
	userTurnsCacheMaxTotalBytes    = 64 << 20
	ecoUserTurnsCacheMaxTotalBytes = 16 << 20
	userTurnsFingerprintBytes      = 4096
)

type userTurnsCacheKey struct {
	engine string
	path   string
}

type userTurnsCacheEntry struct {
	engine      string
	path        string
	stamp       providers.TranscriptStamp
	stable      bool
	size        int64
	scanStart   int64
	coveredFrom int64
	headHash    [sha256.Size]byte
	tailHash    [sha256.Size]byte
	events      []userTurnsEvent
	eventsBytes int
	turns       []ChatUserTurn
	elem        *list.Element
}

type userTurnsCache struct {
	mu         sync.Mutex
	items      map[userTurnsCacheKey]*userTurnsCacheEntry
	order      list.List
	totalBytes int64
}

var chatUserTurnsCache = &userTurnsCache{}

func (c *userTurnsCache) limits() (int, int64) {
	if perfmode.IsEco() {
		return ecoUserTurnsCacheMaxEntries, ecoUserTurnsCacheMaxTotalBytes
	}
	return userTurnsCacheMaxEntries, userTurnsCacheMaxTotalBytes
}

func (c *userTurnsCache) remove(ent *userTurnsCacheEntry) {
	if ent.elem != nil {
		c.order.Remove(ent.elem)
	}
	if _, ok := c.items[userTurnsCacheKey{engine: ent.engine, path: ent.path}]; ok {
		delete(c.items, userTurnsCacheKey{engine: ent.engine, path: ent.path})
		c.totalBytes -= int64(ent.eventsBytes)
		if c.totalBytes < 0 {
			c.totalBytes = 0
		}
	}
}

func (c *userTurnsCache) trim() {
	maxEntries, maxTotal := c.limits()
	for (len(c.items) > maxEntries || c.totalBytes > maxTotal) && c.order.Len() > 0 {
		ent := c.order.Back().Value.(*userTurnsCacheEntry)
		c.remove(ent)
	}
}

func (c *userTurnsCache) get(engine, path string) *userTurnsCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.trim()
	ent := c.items[userTurnsCacheKey{engine: engine, path: path}]
	if ent != nil && ent.elem != nil {
		c.order.MoveToFront(ent.elem)
	}
	return ent
}

func (c *userTurnsCache) put(ent *userTurnsCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items == nil {
		c.items = map[userTurnsCacheKey]*userTurnsCacheEntry{}
	}
	key := userTurnsCacheKey{engine: ent.engine, path: ent.path}
	if old, ok := c.items[key]; ok {
		// Another reader may already have stored a newer snapshot.
		if old.stamp.Identity == ent.stamp.Identity && old.size > ent.size {
			return
		}
		c.remove(old)
	}
	maxEntries, maxTotal := c.limits()
	if int64(ent.eventsBytes) > maxTotal {
		return
	}
	for (len(c.items) >= maxEntries || c.totalBytes+int64(ent.eventsBytes) > maxTotal) && c.order.Len() > 0 {
		c.remove(c.order.Back().Value.(*userTurnsCacheEntry))
	}
	ent.elem = c.order.PushFront(ent)
	c.items[key] = ent
	c.totalBytes += int64(ent.eventsBytes)
}

func (c *userTurnsCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.items = nil
	c.order.Init()
	c.totalBytes = 0
}

func cloneUserTurns(turns []ChatUserTurn) []ChatUserTurn {
	if len(turns) == 0 {
		return []ChatUserTurn{}
	}
	out := make([]ChatUserTurn, len(turns))
	copy(out, turns)
	return out
}

// userTurnsEvent is the compact, state-independent projection of one record
// that can influence ReadChatUserTurns. Large tool outputs and other skipped
// records produce no event and are dropped from the cache tape.
type userTurnsEvent struct {
	offset int64
	size   int64
	kind   uint8

	// Claude observe / turn fields.
	wantUser      bool
	wantAssistant bool
	mayParent     bool
	parentAt      int64
	parentInf     int64
	uuid          string
	parent        string
	typ           string
	toolUses      []string
	toolResults   []string
	answerExcerpt string
	turn          ChatUserTurn
	turnOK        bool
	peerDelivery  string
	commandIDs    [3]string
	queued        bool

	// Codex fields.
	head           codexHeadInfo
	turnID         string
	collect        codexCollectEvent
	hasCollect     bool
	oversizedImage bool
}

const (
	evClaudeObserve uint8 = iota + 1
	evClaudeTurn
	evClaudeStopRelay
	evCodexRecord
	evClaudeParentMarker
)

type codexHeadInfo struct {
	topType     string
	payloadType string
	role        string
	name        string
	namespace   string
	complete    bool
	eventKind   string
}

type codexCollectKind uint8

const (
	codexCollectNone codexCollectKind = iota
	codexCollectContext
	codexCollectTaskStarted
	codexCollectEnd
	codexCollectResetNext
	codexCollectNotice
	codexCollectMessage
)

type codexCollectEvent struct {
	kind     codexCollectKind
	turnID   string
	callID   string
	id       string
	excerpt  string
	progress bool
	visible  bool
	msg      providers.CodexAnswer
}

func userTurnsEventBytes(ev *userTurnsEvent) int {
	n := 320
	add := func(s string) { n += len(s) }
	add(ev.uuid)
	add(ev.parent)
	add(ev.typ)
	add(ev.answerExcerpt)
	add(ev.turn.ID)
	add(ev.turn.NativeID)
	add(ev.turn.Text)
	add(ev.turn.Answer)
	add(ev.turn.At)
	add(ev.turn.By)
	add(ev.turn.Reason)
	add(ev.turn.Error)
	add(ev.peerDelivery)
	for _, id := range ev.commandIDs {
		add(id)
	}
	for _, id := range ev.toolUses {
		add(id)
		n += 16
	}
	for _, id := range ev.toolResults {
		add(id)
		n += 16
	}
	add(ev.head.topType)
	add(ev.head.payloadType)
	add(ev.head.role)
	add(ev.head.name)
	add(ev.head.namespace)
	add(ev.head.eventKind)
	add(ev.turnID)
	add(ev.collect.turnID)
	add(ev.collect.callID)
	add(ev.collect.id)
	add(ev.collect.excerpt)
	add(ev.collect.msg.Source)
	add(ev.collect.msg.ID)
	add(ev.collect.msg.TurnID)
	add(ev.collect.msg.Text)
	return n
}

type userTurnsTape struct {
	events   []userTurnsEvent
	bytes    int
	overflow bool
}

func (t *userTurnsTape) append(ev *userTurnsEvent) {
	if ev == nil || t.overflow {
		return
	}
	b := userTurnsEventBytes(ev)
	if len(t.events) >= userTurnsCacheMaxEvents || t.bytes+b > userTurnsCacheMaxBytes {
		t.overflow = true
		t.events = nil
		return
	}
	t.events = append(t.events, *ev)
	t.bytes += b
}

func hashUserTurnsRange(f *os.File, offset, length int64) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	if length <= 0 {
		return sha256.Sum256(nil), nil
	}
	if length > userTurnsFingerprintBytes {
		length = userTurnsFingerprintBytes
	}
	var buf [userTurnsFingerprintBytes]byte
	read, err := f.ReadAt(buf[:length], offset)
	if err != nil && !(errors.Is(err, io.EOF) && int64(read) == length) {
		return sum, err
	}
	if int64(read) != length {
		return sum, io.ErrUnexpectedEOF
	}
	return sha256.Sum256(buf[:length]), nil
}

func userTurnsPrefixHashes(f *os.File, size int64) (head, tail [sha256.Size]byte, err error) {
	n := min(size, int64(userTurnsFingerprintBytes))
	head, err = hashUserTurnsRange(f, 0, n)
	if err != nil {
		return head, tail, err
	}
	tail, err = hashUserTurnsRange(f, size-n, n)
	return head, tail, err
}

func readChatUserTurnsCached(ctx context.Context, engine, path string) ([]ChatUserTurn, int64, error) {
	f, stamp, size, err := openTranscriptContext(ctx, path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if size == 0 {
		return []ChatUserTurn{}, 0, nil
	}

	prev := chatUserTurnsCache.get(engine, path)
	if prev != nil && prev.engine == engine && stamp.Identity == prev.stamp.Identity && size >= prev.size {
		if size == prev.size {
			if prev.stable && stamp == prev.stamp {
				if err := checkSnapshot(f, stamp); err != nil {
					return nil, 0, err
				}
				return cloneUserTurns(prev.turns), size, nil
			}
			// The complete prefix has the same size but metadata changed.
			// A growing incomplete tail can leave this prefix unchanged; an
			// equal-size rewrite must be revalidated conservatively.
			head, tail, herr := userTurnsPrefixHashes(f, prev.size)
			if herr == nil && head == prev.headHash && tail == prev.tailHash && stamp.Size > prev.stamp.Size {
				if err := checkSnapshot(f, stamp); err != nil {
					return nil, 0, err
				}
				return cloneUserTurns(prev.turns), size, nil
			}
		} else {
			head, tail, herr := userTurnsPrefixHashes(f, prev.size)
			if herr == nil && head == prev.headHash && tail == prev.tailHash {
				newScanStart := max(int64(0), size-userTurnsScanBudget)
				if newScanStart < prev.size {
					return readChatUserTurnsIncremental(ctx, f, engine, path, stamp, size, prev, newScanStart)
				}
			}
		}
	}
	return readChatUserTurnsFresh(ctx, f, engine, path, stamp, size)
}

func readChatUserTurnsFresh(ctx context.Context, f *os.File, engine, path string, stamp providers.TranscriptStamp, size int64) ([]ChatUserTurn, int64, error) {
	scanStart := max(int64(0), size-userTurnsScanBudget)
	state := newUserTurnsScanState(engine, scanStart)
	state.upper = size
	state.file = f
	tape := &userTurnsTape{}
	if err := scanUserTurnsRange(ctx, f, engine, scanStart, size, state, tape); err != nil {
		return nil, 0, err
	}
	coveredFrom := scanStart
	if state.stopped {
		coveredFrom = state.stopOffset
	}
	turns := finishUserTurns(state)
	if err := checkSnapshot(f, stamp); err != nil {
		return nil, 0, err
	}
	if !tape.overflow {
		if head, tail, herr := userTurnsPrefixHashes(f, size); herr == nil {
			chatUserTurnsCache.put(&userTurnsCacheEntry{
				engine:      engine,
				path:        path,
				stamp:       stamp,
				stable:      stamp.Stable(),
				size:        size,
				scanStart:   scanStart,
				coveredFrom: coveredFrom,
				headHash:    head,
				tailHash:    tail,
				events:      tape.events,
				eventsBytes: tape.bytes,
				turns:       turns,
			})
		}
	}
	return cloneUserTurns(turns), size, nil
}

func readChatUserTurnsIncremental(ctx context.Context, f *os.File, engine, path string, stamp providers.TranscriptStamp, size int64, prev *userTurnsCacheEntry, newScanStart int64) ([]ChatUserTurn, int64, error) {
	state := newUserTurnsScanState(engine, newScanStart)
	state.upper = size
	state.file = f
	newTape := &userTurnsTape{}

	if err := scanUserTurnsRange(ctx, f, engine, prev.size, size, state, newTape); err != nil {
		return nil, 0, err
	}
	coveredFrom := newScanStart
	oldCount := 0
	contTape := &userTurnsTape{}
	if state.stopped {
		coveredFrom = state.stopOffset
	} else {
		for i := range prev.events {
			ev := &prev.events[i]
			if ev.offset < newScanStart {
				break
			}
			if err := state.applyEvent(ev); err != nil {
				return nil, 0, err
			}
			oldCount = i + 1
			if state.stopped {
				coveredFrom = ev.offset
				break
			}
		}
		if !state.stopped && newScanStart < prev.coveredFrom {
			// The previous scan stopped early at prev.coveredFrom. If dedup
			// or new records kept us below the cap there, replay the older
			// part of the current window from disk.
			scanTape := contTape
			if newTape.overflow {
				scanTape = newTape
			}
			if err := scanUserTurnsRange(ctx, f, engine, newScanStart, prev.coveredFrom, state, scanTape); err != nil {
				return nil, 0, err
			}
			if state.stopped {
				coveredFrom = state.stopOffset
			}
		}
	}

	turns := finishUserTurns(state)
	if err := checkSnapshot(f, stamp); err != nil {
		return nil, 0, err
	}
	combined, combinedBytes, overflow := combineUserTurnsTape(newTape, prev.events[:oldCount], contTape)
	if !overflow {
		if head, tail, herr := userTurnsPrefixHashes(f, size); herr == nil {
			chatUserTurnsCache.put(&userTurnsCacheEntry{
				engine:      engine,
				path:        path,
				stamp:       stamp,
				stable:      stamp.Stable(),
				size:        size,
				scanStart:   newScanStart,
				coveredFrom: coveredFrom,
				headHash:    head,
				tailHash:    tail,
				events:      combined,
				eventsBytes: combinedBytes,
				turns:       turns,
			})
		}
	}
	return cloneUserTurns(turns), size, nil
}

func combineUserTurnsTape(newTape *userTurnsTape, oldEvents []userTurnsEvent, contTape *userTurnsTape) ([]userTurnsEvent, int, bool) {
	if newTape.overflow || contTape.overflow {
		return nil, 0, true
	}
	totalCount := len(newTape.events) + len(oldEvents) + len(contTape.events)
	if totalCount == 0 {
		return nil, 0, false
	}
	if len(newTape.events) == 0 && len(contTape.events) == 0 {
		bytes := 0
		for i := range oldEvents {
			bytes += userTurnsEventBytes(&oldEvents[i])
		}
		if totalCount > userTurnsCacheMaxEvents || bytes > userTurnsCacheMaxBytes {
			return nil, 0, true
		}
		if cap(oldEvents) > len(oldEvents) {
			oldEvents = slices.Clone(oldEvents)
		}
		return oldEvents, bytes, false
	}
	events := make([]userTurnsEvent, 0, totalCount)
	events = append(events, newTape.events...)
	events = append(events, oldEvents...)
	events = append(events, contTape.events...)
	bytes := newTape.bytes + contTape.bytes
	for i := range oldEvents {
		bytes += userTurnsEventBytes(&oldEvents[i])
	}
	if totalCount > userTurnsCacheMaxEvents || bytes > userTurnsCacheMaxBytes {
		return nil, 0, true
	}
	return events, bytes, false
}

type userTurnsScanState struct {
	engine     string
	rev        []ChatUserTurn
	seenIdx    map[messageKey]int
	codex      codexTurnAnswers
	answers    claudeTurnAnswers
	stopped    bool
	stopOffset int64
	scanStart  int64

	// upper is the complete-record EOF used to recover the reverse scan's
	// 256 KiB chunk boundaries when replaying cached Claude events.
	upper       int64
	chunkEnd    int64
	chunkParent bool
	file        *os.File
}

func newUserTurnsScanState(engine string, scanStart int64) *userTurnsScanState {
	state := &userTurnsScanState{
		engine:    engine,
		seenIdx:   make(map[messageKey]int),
		scanStart: scanStart,
	}
	switch engine {
	case "codex":
		state.codex.promptTurns = make(map[string]string)
		state.codex.waiting = make(map[string]int)
	case "claude":
		state.answers.pending = make(map[string]turnAnswer)
		state.answers.tools = make(map[string]turnAnswer)
		state.answers.queued = make(map[int]turnAnswer)
	}
	return state
}

func finishUserTurns(state *userTurnsScanState) []ChatUserTurn {
	if len(state.rev) == 0 {
		return []ChatUserTurn{}
	}
	if state.engine == "claude" {
		if state.scanStart == 0 && !state.stopped {
			for idx, reply := range state.answers.queued {
				if state.answers.chosen[idx].text == "" {
					state.answers.assign(idx, reply)
				}
			}
		}
		for i := range state.rev {
			state.rev[i].Answer = state.answers.chosen[i].text
		}
	}
	slices.SortFunc(state.rev, func(a, b ChatUserTurn) int {
		return cmp.Compare(a.Offset, b.Offset)
	})
	if state.engine == "codex" {
		state.codex.assign(state.rev)
	}
	return state.rev
}

func (state *userTurnsScanState) applyEvent(ev *userTurnsEvent) error {
	switch state.engine {
	case "claude":
		return applyClaudeEvent(state, ev)
	case "codex":
		applyCodexEvent(state, ev)
	}
	return nil
}

func applyClaudeEvent(state *userTurnsScanState, ev *userTurnsEvent) error {
	spanning, linkParent, err := state.trackClaudeChunk(ev)
	if err != nil {
		return err
	}
	a := &state.answers
	switch ev.kind {
	case evClaudeStopRelay:
		delete(a.pending, "")
		clear(a.queued)
		for _, id := range ev.commandIDs {
			delete(a.pending, id)
		}
	case evClaudeTurn:
		key := promptKey(ev.turn.NativeID, ev.peerDelivery)
		idx, dup := state.seenIdx[key]
		if !dup {
			if len(state.rev) >= maxChatUserTurns {
				state.stopped = true
				state.stopOffset = ev.offset
				return nil
			}
			idx = len(state.rev)
			state.seenIdx[key] = idx
			state.rev = append(state.rev, ev.turn)
		}
		state.rev[idx] = ev.turn
		row := claudeTurnLine{navClaudeLine: navClaudeLine{UUID: ev.commandIDs[0]}}
		row.Attachment.SourceUUID = ev.commandIDs[1]
		row.Attachment.DeliveryID = ev.commandIDs[2]
		a.claim(idx, &row, ev.queued)
	case evClaudeObserve:
		if !ev.wantUser && (!ev.wantAssistant || a.pending[""].text != "" && len(a.tools) == 0) {
			if len(a.pending) == 0 {
				return nil
			}
			if ev.wantAssistant {
				if !spanning {
					if !ev.mayParent {
						return nil
					}
				} else if !linkParent {
					return nil
				}
			} else if len(a.tools) == 0 && !spanning {
				if !ev.mayParent {
					return nil
				}
			} else if !linkParent {
				return nil
			}
		}
		applyClaudeObserve(a, ev)
	case evClaudeParentMarker:
		// Chunk visibility was already recorded by trackClaudeChunk.
	}
	return nil
}

// trackClaudeChunk mirrors readChatUserTurnsDirect's reverse-scan gating:
// a record within a chunk inherits the parent-key visibility of the same
// chunk suffix, while a record spanning a 256 KiB boundary is judged by its
// own line and the prefix visible in its chunk. It also records whether older
// records in this chunk can see this record's parent key.
func (state *userTurnsScanState) trackClaudeChunk(ev *userTurnsEvent) (spanning, linkParent bool, err error) {
	if state.upper <= 0 {
		return false, ev.mayParent, nil
	}
	const chunk = int64(pageChunk)
	var end int64
	switch {
	case ev.offset >= state.upper:
		end = state.upper
	case ev.offset <= 0:
		end = state.upper - ((state.upper-1)/chunk)*chunk
	default:
		end = state.upper - ((state.upper-ev.offset)/chunk)*chunk
	}
	if end != state.chunkEnd {
		state.chunkEnd = end
		state.chunkParent = false
	}
	spanning = ev.offset+ev.size > end
	contrib := ev.mayParent
	if spanning {
		prefix, perr := state.claudePrefixParent(ev, end-ev.offset)
		if perr != nil {
			return false, false, perr
		}
		linkParent = prefix || state.chunkParent
		if !linkParent {
			spanParent, serr := state.claudeSpanParent(ev, end-ev.offset)
			if serr != nil {
				return false, false, serr
			}
			linkParent = spanParent
		}
		contrib = prefix
	} else {
		linkParent = ev.mayParent || state.chunkParent
	}
	if contrib {
		state.chunkParent = true
	}
	return spanning, linkParent, nil
}

// claudeSpanParent evaluates mayHaveChatParent over each newer 256 KiB chunk
// slice of a spanning record, matching the direct scanner's parentInTail.
func (state *userTurnsScanState) claudeSpanParent(ev *userTurnsEvent, from int64) (bool, error) {
	if from >= ev.size {
		return false, nil
	}
	if state.file == nil {
		return ev.mayParent, nil
	}
	const chunk = int64(pageChunk)
	for pos := from; pos < ev.size; {
		next := min(ev.size, pos+chunk)
		buf := make([]byte, next-pos)
		if _, err := state.file.ReadAt(buf, ev.offset+pos); err != nil {
			return false, err
		}
		if mayHaveChatParent(buf) {
			return true, nil
		}
		pos = next
	}
	return false, nil
}

// claudePrefixParent reports whether mayHaveChatParent sees a match in the
// first limit bytes of ev's line, matching the direct scanner's chunk slice.
func (state *userTurnsScanState) claudePrefixParent(ev *userTurnsEvent, limit int64) (bool, error) {
	if limit <= 0 {
		return false, nil
	}
	if ev.size > 0 && limit >= ev.size {
		return ev.mayParent, nil
	}
	if ev.parentInf >= 0 && limit >= ev.parentInf {
		return true, nil
	}
	if state.file == nil {
		return ev.mayParent, nil
	}
	maxKey := max(len(chatParentKey), len(chatLogicalParentKey))
	start := limit - int64(maxKey)
	if start < 0 {
		start = 0
	}
	buf := make([]byte, limit-start)
	if _, err := state.file.ReadAt(buf, ev.offset+start); err != nil {
		return false, err
	}
	return mayHaveChatParent(buf), nil
}

func applyClaudeObserve(a *claudeTurnAnswers, ev *userTurnsEvent) {
	parent := ev.parent
	if ev.typ == "assistant" && len(a.tools) != 0 {
		for _, id := range ev.toolUses {
			if reply := a.tools[id]; reply.offset > a.pending[parent].offset {
				a.pending[parent] = reply
			}
			delete(a.tools, id)
		}
	}
	if reply, ok := a.pending[ev.uuid]; ev.uuid != "" && ok {
		delete(a.pending, ev.uuid)
		if parent != "" {
			if reply.offset > a.pending[parent].offset {
				a.pending[parent] = reply
			}
			return
		}
		if ev.typ == "user" {
			for _, id := range ev.toolResults {
				if id != "" && reply.offset > a.tools[id].offset {
					a.tools[id] = reply
				}
			}
		}
	}
	if !ev.wantAssistant || a.pending[parent].text != "" {
		return
	}
	if ev.answerExcerpt != "" {
		a.pending[parent] = turnAnswer{offset: ev.offset, text: ev.answerExcerpt}
	}
}

func applyCodexEvent(state *userTurnsScanState, ev *userTurnsEvent) {
	wantUser, wantAssistant := codexNavRolesInfo(ev.head, &state.codex)
	if !wantUser && !wantAssistant {
		return
	}
	if ev.size > maxRecord {
		if !wantUser || !ev.oversizedImage {
			return
		}
		wantAssistant = false
	}
	if wantUser && ev.turnOK {
		key := promptKey(ev.turn.NativeID, ev.peerDelivery)
		idx, dup := state.seenIdx[key]
		if !dup {
			if len(state.rev) >= maxChatUserTurns {
				state.stopped = true
				state.stopOffset = ev.offset
				return
			}
			idx = len(state.rev)
			state.seenIdx[key] = idx
			state.rev = append(state.rev, ev.turn)
		}
		state.rev[idx] = ev.turn
		state.codex.prompt(ev.turn.NativeID, ev.turnID)
		return
	}
	if wantAssistant && ev.hasCollect {
		applyCodexCollect(state, ev)
	}
}

func applyCodexCollect(state *userTurnsScanState, ev *userTurnsEvent) {
	c := &state.codex
	ce := &ev.collect
	switch ce.kind {
	case codexCollectContext:
		c.context(ce.turnID)
	case codexCollectTaskStarted:
		c.context(ce.turnID)
		c.next = providers.CodexAnswer{}
	case codexCollectEnd:
		c.ends = append(c.ends, codexTurnEnd{len(c.reversed), ce.turnID})
	case codexCollectResetNext:
		c.next = providers.CodexAnswer{}
	case codexCollectNotice:
		c.next = providers.CodexAnswer{}
		if ce.excerpt != "" {
			c.reversed = append(c.reversed, codexTurnAnswer{
				offset: ev.offset,
				id:     ce.callID,
				text:   ce.excerpt,
				turnID: ce.turnID,
				notice: true,
			})
		}
	case codexCollectMessage:
		if ce.progress {
			if c.next.Source != "" && ce.visible {
				c.next = providers.CodexAnswer{}
			}
			return
		}
		pair := ce.msg.PairsWith(c.next)
		text := ce.excerpt
		if pair {
			text = c.reversed[len(c.reversed)-1].text
		}
		if text == "" {
			if c.next.Source != "" && ce.visible {
				c.next = providers.CodexAnswer{}
			}
			return
		}
		c.reversed = append(c.reversed, codexTurnAnswer{
			offset:   ev.offset,
			id:       ce.id,
			text:     text,
			turnID:   ce.turnID,
			pairNext: pair,
		})
		c.next = ce.msg
	}
}

func codexNavRolesInfo(h codexHeadInfo, turns *codexTurnAnswers) (user, assistant bool) {
	topType, payloadType, role, name, namespace, complete := h.topType, h.payloadType, h.role, h.name, h.namespace, h.complete
	if turns != nil {
		pending := turns.next.Source != "" || turns.bound < len(turns.reversed) || len(turns.waiting) != 0
		switch topType {
		case "":
			return true, true
		case "turn_context":
			return false, pending
		case "event_msg":
			kind := payloadType
			if kind == "item_completed" {
				kind = h.eventKind
			}
			switch kind {
			case "", "AgentMessage":
				return false, true
			case "task_started", "task_complete", "turn_aborted":
				return false, pending
			}
			return false, turns.next.Source != "" && providers.CodexAnswerBoundary(kind)
		}
		if turns.next.Source != "" && providers.CodexAnswerBoundary(payloadType) {
			return false, true
		}
	}
	if len(topType) > 0 && topType != "response_item" {
		return false, false
	}
	switch payloadType {
	case "":
		return true, true
	case "message":
		return len(role) == 0 || role == "user", len(role) == 0 || role == "assistant"
	case "function_call", "custom_tool_call":
		switch name {
		case "functions.send_message_to_user_async":
			return false, true
		case "send_message_to_user_async":
			return false, len(namespace) == 0 || namespace == "functions" || !complete
		case "":
			return false, !complete
		}
	}
	return false, false
}

func codexHeadCouldBeUser(info codexHeadInfo) bool {
	if info.topType == "" {
		return true
	}
	if info.topType != "response_item" {
		return false
	}
	switch info.payloadType {
	case "":
		return true
	case "message":
		return info.role == "" || info.role == "user"
	}
	return false
}

func scanUserTurnsRange(ctx context.Context, f *os.File, engine string, startBound, upper int64, state *userTurnsScanState, tape *userTurnsTape) error {
	if startBound >= upper {
		return nil
	}
	readStart := max(int64(0), startBound-1)
	pos := upper
	end := upper
	stopped := false

	chunk := boundedChunkPool.Get().(*[]byte)
	defer boundedChunkPool.Put(chunk)
	buf := *chunk
	var chunkLo int64
	var fullChunk []byte
	var starts []uint32
	var headBuf [pageHead]byte

	for pos > readStart && !stopped {
		if err := ctx.Err(); err != nil {
			return err
		}
		lo := max(pos-int64(len(buf)), readStart)
		fullChunk = buf[:pos-lo]
		read, err := f.ReadAt(fullChunk, lo)
		if err != nil {
			return err
		}
		fullChunk = fullChunk[:read]
		chunkLo = lo
		search := fullChunk
		if pos == upper && len(search) > 0 {
			search = search[:len(search)-1]
		}
		pos = lo
		starts = starts[:0]
		if lo == 0 && startBound == 0 {
			starts = append(starts, 0)
		}
		for off := 0; off < len(search); {
			i := bytes.IndexByte(search[off:], '\n')
			if i < 0 {
				break
			}
			off += i + 1
			starts = append(starts, uint32(off))
		}
		starts = append(starts, uint32(read))
		for i := len(starts) - 2; i >= 0 && !stopped; i-- {
			if err := ctx.Err(); err != nil {
				return err
			}
			start := chunkLo + int64(starts[i])
			recordEnd := end
			end = start
			n := recordEnd - start
			if n <= 1 {
				continue
			}
			var head, line []byte
			if recordEnd <= chunkLo+int64(len(fullChunk)) {
				line = fullChunk[starts[i]:starts[i+1]]
				head = line[:min(len(line), pageHead)]
			} else {
				head = headBuf[:min(n, pageHead)]
				if _, err := f.ReadAt(head, start); err != nil {
					return err
				}
				head = append([]byte(nil), head...)
			}
			ev, err := extractUserTurnsEvent(ctx, f, engine, start, recordEnd, n, head, line)
			if err != nil {
				return err
			}
			if ev == nil && engine == "claude" {
				// Rows with no compact event still expose parent-key bytes to
				// older records' chunk suffix in the direct reverse scan.
				markerLine := line
				if markerLine == nil && n <= maxRecord {
					markerLine = make([]byte, n)
					if _, err := f.ReadAt(markerLine, start); err != nil {
						return err
					}
				}
				var parentAt int64 = -1
				var parentInf int64 = -1
				if markerLine != nil {
					parentAt = int64(chatParentKeyIndex(markerLine))
					parentInf = int64(chatParentKeyThreshold(markerLine))
				} else {
					parentAt = int64(chatParentKeyIndex(fullChunk[starts[i]:]))
				}
				if parentAt >= 0 || parentInf >= 0 {
					ev = &userTurnsEvent{
						offset:    start,
						size:      n,
						kind:      evClaudeParentMarker,
						mayParent: parentAt >= 0,
						parentAt:  parentAt,
						parentInf: parentInf,
					}
				}
			}
			if ev != nil {
				tape.append(ev)
				if err := state.applyEvent(ev); err != nil {
					return err
				}
				if state.stopped {
					stopped = true
				}
			}
		}
	}
	return nil
}

func extractUserTurnsEvent(ctx context.Context, f *os.File, engine string, start, recordEnd, n int64, head, chunkLine []byte) (*userTurnsEvent, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	loadLine := func(line *[]byte) ([]byte, error) {
		if *line != nil {
			return *line, nil
		}
		l := make([]byte, n)
		copy(l, head)
		if int64(len(head)) < n {
			if _, err := f.ReadAt(l[len(head):], start+int64(len(head))); err != nil {
				return nil, err
			}
		}
		*line = l
		return l, nil
	}
	switch engine {
	case "claude":
		return extractClaudeUserTurnsEvent(f, start, recordEnd, n, head, chunkLine, loadLine)
	case "codex":
		return extractCodexUserTurnsEvent(f, start, recordEnd, n, head, chunkLine, loadLine)
	default:
		return nil, nil
	}
}

func extractClaudeUserTurnsEvent(f *os.File, start, recordEnd, n int64, head, chunkLine []byte, loadLine func(*[]byte) ([]byte, error)) (*userTurnsEvent, error) {
	wantUser := navRecordWanted("claude", "user", head)
	wantAssistant := navRecordWanted("claude", "assistant", head)
	line := chunkLine

	if n > maxRecord {
		if !wantUser || n > maxChatImageRecord {
			return nil, nil
		}
		hasImg, err := fileHasEmbeddedImageMarker(f, start, recordEnd, head)
		if err != nil || !hasImg {
			return nil, err
		}
		wantAssistant = false
		if _, err := loadLine(&line); err != nil {
			return nil, err
		}
		if line[len(line)-1] != '\n' {
			return nil, io.ErrUnexpectedEOF
		}
		return buildClaudeUserTurnsEvent(start, line, wantUser, wantAssistant)
	}

	if !wantUser && !wantAssistant {
		if _, err := loadLine(&line); err != nil {
			return nil, err
		}
		if line[len(line)-1] != '\n' {
			return nil, io.ErrUnexpectedEOF
		}
		parentAt := int64(chatParentKeyIndex(line))
		mayParent := parentAt >= 0
		parentInf := int64(chatParentKeyThreshold(line))
		if !mayParent && !bytes.Contains(line, []byte(`"uuid"`)) {
			return nil, nil
		}
		var link struct {
			Type              string `json:"type"`
			UUID              string `json:"uuid"`
			ParentUUID        string `json:"parentUuid"`
			LogicalParentUUID string `json:"logicalParentUuid"`
		}
		if json.Unmarshal(line, &link) != nil {
			return nil, nil
		}
		parent := cmp.Or(link.ParentUUID, link.LogicalParentUUID)
		if link.UUID == "" && parent == "" {
			return nil, nil
		}
		return &userTurnsEvent{
			offset:    start,
			size:      n,
			kind:      evClaudeObserve,
			uuid:      link.UUID,
			parent:    parent,
			typ:       link.Type,
			mayParent: mayParent,
			parentAt:  parentAt,
			parentInf: parentInf,
		}, nil
	}
	if _, err := loadLine(&line); err != nil {
		return nil, err
	}
	if line[len(line)-1] != '\n' {
		return nil, io.ErrUnexpectedEOF
	}
	return buildClaudeUserTurnsEvent(start, line, wantUser, wantAssistant)
}

func buildClaudeUserTurnsEvent(start int64, line []byte, wantUser, wantAssistant bool) (*userTurnsEvent, error) {
	wire := line
	var image *chatImageEnvelope
	if wantUser {
		image, wire = decodeImageEnvelope(line)
	}
	var row claudeTurnLine
	if !row.decode(wire, wantUser || wantAssistant) {
		return nil, nil
	}
	parentAt := int64(chatParentKeyIndex(line))
	mayParent := parentAt >= 0
	parentInf := int64(chatParentKeyThreshold(line))
	size := int64(len(line))
	if wantUser {
		nativeID := cmp.Or(row.Attachment.SourceUUID, row.UUID, row.Attachment.DeliveryID, row.Message.ID)
		items := decodeUserTurnClaude(&row.navClaudeLine, line, image)
		if len(items) == 1 && (items[0].PersonaStop || items[0].IsPersonaRelay()) {
			return &userTurnsEvent{
				offset:        start,
				size:          size,
				kind:          evClaudeStopRelay,
				wantUser:      true,
				wantAssistant: wantAssistant,
				commandIDs:    row.commandIDs(),
				mayParent:     mayParent,
				parentAt:      parentAt,
				parentInf:     parentInf,
			}, nil
		}
		if turn, ok := decodeUserTurnRecord("claude", nativeID, start, line, items); ok {
			peer := ""
			if len(items) > 0 {
				peer = items[0].PeerDelivery
			}
			queued := row.Type == "attachment" || row.QueueTranscriptOnly || row.IsVisibleInTranscriptOnly
			return &userTurnsEvent{
				offset:        start,
				size:          size,
				kind:          evClaudeTurn,
				wantUser:      true,
				wantAssistant: wantAssistant,
				turn:          turn,
				turnOK:        true,
				peerDelivery:  peer,
				commandIDs:    row.commandIDs(),
				queued:        queued,
				mayParent:     mayParent,
				parentAt:      parentAt,
				parentInf:     parentInf,
			}, nil
		}
	}
	ev := &userTurnsEvent{
		offset:        start,
		size:          size,
		kind:          evClaudeObserve,
		wantUser:      wantUser,
		wantAssistant: wantAssistant,
		uuid:          row.UUID,
		parent:        row.parentUUID(),
		typ:           row.Type,
		mayParent:     mayParent,
		parentAt:      parentAt,
		parentInf:     parentInf,
	}
	if wantAssistant {
		text := decodeAssistantAnswerClaude(&row.navClaudeLine)
		ev.answerExcerpt = chatAnswerExcerpt(text, maxChatAnswerRunes)
	}
	for _, link := range row.toolLinks() {
		switch link.Type {
		case "tool_use":
			ev.toolUses = append(ev.toolUses, link.ID)
		case "tool_result":
			if link.ToolUseID != "" {
				ev.toolResults = append(ev.toolResults, link.ToolUseID)
			}
		}
	}
	if !claudeObserveNeeded(ev) {
		return nil, nil
	}
	return ev, nil
}

func claudeObserveNeeded(ev *userTurnsEvent) bool {
	if ev.uuid != "" || ev.parent != "" || ev.answerExcerpt != "" {
		return true
	}
	if ev.typ == "assistant" && len(ev.toolUses) > 0 {
		return true
	}
	if ev.typ == "user" && len(ev.toolResults) > 0 {
		return true
	}
	return false
}

func extractCodexUserTurnsEvent(f *os.File, start, recordEnd, n int64, head, chunkLine []byte, loadLine func(*[]byte) ([]byte, error)) (*userTurnsEvent, error) {
	topType, payloadType, role, name, namespace, complete := navCodexLeading(head)
	info := codexHeadInfo{
		topType:     string(topType),
		payloadType: string(payloadType),
		role:        string(role),
		name:        string(name),
		namespace:   string(namespace),
		complete:    complete,
	}
	if info.topType == "event_msg" && info.payloadType == "item_completed" {
		info.eventKind = providers.CodexEventKind(head)
	}
	line := chunkLine

	if n > maxRecord {
		if n > maxChatImageRecord || !codexHeadCouldBeUser(info) {
			return nil, nil
		}
		hasImg, err := fileHasEmbeddedImageMarker(f, start, recordEnd, head)
		if err != nil || !hasImg {
			return nil, err
		}
		if _, err := loadLine(&line); err != nil {
			return nil, err
		}
		if line[len(line)-1] != '\n' {
			return nil, io.ErrUnexpectedEOF
		}
		ev := &userTurnsEvent{
			offset:         start,
			size:           n,
			kind:           evCodexRecord,
			head:           info,
			oversizedImage: true,
		}
		if turn, turnID, peer, ok := extractCodexUserTurn(start, line); ok {
			ev.turn = turn
			ev.turnOK = true
			ev.turnID = turnID
			ev.peerDelivery = peer
		} else {
			return nil, nil
		}
		return ev, nil
	}

	var needUser, needCollect bool
	switch info.topType {
	case "":
		needUser, needCollect = true, true
	case "response_item":
		switch info.payloadType {
		case "function_call", "custom_tool_call":
			needCollect = true
		case "message":
			needUser = info.role == "" || info.role == "user"
			needCollect = info.role == "" || info.role == "assistant"
		case "":
			needUser, needCollect = true, true
		default:
			return nil, nil
		}
	case "event_msg":
		switch info.payloadType {
		case "", "task_started", "task_complete", "turn_aborted", "item_completed":
			needCollect = true
		default:
			return nil, nil
		}
	case "turn_context":
		needCollect = true
	default:
		return nil, nil
	}
	if !needUser && !needCollect {
		return nil, nil
	}
	if _, err := loadLine(&line); err != nil {
		return nil, err
	}
	if line[len(line)-1] != '\n' {
		return nil, io.ErrUnexpectedEOF
	}
	ev := &userTurnsEvent{
		offset: start,
		size:   n,
		kind:   evCodexRecord,
		head:   info,
	}
	if needUser {
		if turn, turnID, peer, ok := extractCodexUserTurn(start, line); ok {
			ev.turn = turn
			ev.turnOK = true
			ev.turnID = turnID
			ev.peerDelivery = peer
		}
	}
	if needCollect {
		if ce, ok := extractCodexCollectFromLine(start, line); ok {
			ev.collect = ce
			ev.hasCollect = true
		}
	}
	if !ev.turnOK && !ev.hasCollect {
		return nil, nil
	}
	return ev, nil
}

func extractCodexUserTurn(start int64, line []byte) (ChatUserTurn, string, string, bool) {
	var wire navCodexBlocks
	items := decodeNavCodex(&wire, "user", line, false)
	turn, ok := decodeUserTurnRecord("codex", "", start, line, items)
	if !ok {
		return ChatUserTurn{}, "", "", false
	}
	peer := ""
	if len(items) > 0 {
		peer = items[0].PeerDelivery
	}
	return turn, wire.Payload.TurnID, peer, true
}

func extractCodexCollectFromLine(start int64, line []byte) (codexCollectEvent, bool) {
	var blocks navCodexBlocks
	if err := json.Unmarshal(line, &blocks); err == nil {
		return extractCodexCollect(start, &blocks, providers.BlockText)
	} else if _, ok := err.(*json.UnmarshalTypeError); ok {
		var raw navCodexLine[any]
		if json.Unmarshal(line, &raw) == nil {
			return extractCodexCollect(start, &raw, providers.MessageText)
		}
	}
	return codexCollectEvent{}, false
}

func extractCodexCollect[T any](start int64, r *navCodexLine[T], textOf func(T) string) (codexCollectEvent, bool) {
	if r.Metadata.CompactionOutput {
		return codexCollectEvent{}, false
	}
	p := &r.Payload
	id, content := p.ID, p.Content
	var progress bool
	switch r.Type {
	case "turn_context":
		if p.TurnID == "" {
			return codexCollectEvent{}, false
		}
		return codexCollectEvent{kind: codexCollectContext, turnID: p.TurnID}, true
	case "event_msg":
		switch p.Type {
		case "task_started":
			return codexCollectEvent{kind: codexCollectTaskStarted, turnID: p.TurnID}, true
		case "task_complete", "turn_aborted":
			return codexCollectEvent{kind: codexCollectEnd, turnID: p.TurnID}, true
		}
		it := &p.Item
		if p.Type != "item_completed" || it.Delivery == "async" {
			return codexCollectEvent{}, false
		}
		if it.Type != "AgentMessage" {
			if providers.CodexAnswerBoundary(it.Type) {
				return codexCollectEvent{kind: codexCollectResetNext}, true
			}
			return codexCollectEvent{}, false
		}
		progress = it.Phase != "" && it.Phase != "final_answer" && it.Phase != "final"
		id, content = it.ID, it.Content
	case "response_item":
		if p.Type == "function_call" || p.Type == "custom_tool_call" {
			ev := codexCollectEvent{kind: codexCollectNotice, turnID: p.TurnID, callID: p.CallID}
			if raw, ok := r.notice(); ok {
				ev.excerpt = chatAnswerExcerpt(raw, maxChatAnswerRunes)
			}
			return ev, true
		}
		if p.Type != "message" || p.Role != "assistant" {
			return codexCollectEvent{}, false
		}
		progress = p.Phase == "commentary"
	default:
		return codexCollectEvent{}, false
	}
	msg := providers.CodexAnswer{Source: r.Type, ID: id, TurnID: p.TurnID, Text: textOf(content)}
	ev := codexCollectEvent{
		kind:     codexCollectMessage,
		id:       id,
		turnID:   p.TurnID,
		progress: progress,
		visible:  strings.TrimSpace(model.Clean(msg.Text)) != "",
		msg:      msg.Compact(),
	}
	if !progress {
		ev.excerpt = chatAnswerExcerpt(msg.Text, maxChatAnswerRunes)
	}
	return ev, true
}
