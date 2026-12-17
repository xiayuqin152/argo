package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// Native IDs are opaque. A notice, progress message and answer can share
// an ID. A response_item and an AgentMessage can be the same answer.
type messageKey struct {
	kind, id string
	// A single tool block has its own identity, independent of text.
	call, session, parent string
}

func nativeKey(role, id string, commentary bool) messageKey {
	if commentary {
		role = "commentary"
	}
	return messageKey{kind: role, id: id}
}

// Persona may write a queued prompt and the actual input with unrelated
// UUIDs. Use the delivery only for replay checks. Links still use each UUID.
func promptKey(id, delivery string) messageKey {
	if delivery != "" {
		return messageKey{kind: "peer", id: delivery}
	}
	return messageKey{kind: "user", id: id}
}

// Only a standalone tool record can be suppressed as a whole. A replayed
// prompt may also carry new results. A reused receipt UUID can refer to
// a different invocation through its parent.
func claudeToolKey(o map[string]any) messageKey {
	blocks, _ := obj(o["message"])["content"].([]any)
	if len(blocks) != 1 || str(o["uuid"]) == "" {
		return messageKey{}
	}
	b := obj(blocks[0])
	k := messageKey{kind: str(b["type"]), id: str(o["uuid"]), session: str(o["sessionId"])}
	switch k.kind {
	case "tool_use":
		k.call = str(b["id"])
	case "tool_result":
		k.call, k.parent = str(b["tool_use_id"]), str(o["parentUuid"])
	}
	if k.call == "" {
		return messageKey{}
	}
	return k
}

func historyKey(engine string, record map[string]any, entries, steps []model.Entry) messageKey {
	if engine == "claude" && len(steps) > 0 {
		if k := claudeToolKey(record); k.call != "" {
			return k
		}
	}
	if len(entries) == 0 {
		return messageKey{}
	}
	e := entries[0]
	if engine == "claude" && e.Role == "user" {
		return promptKey(e.NativeID, providers.ClaudePeerDeliveryID(record))
	}
	return nativeKey(e.Role, e.NativeID, e.Commentary)
}

func searchKey(m providers.SearchMessage) messageKey {
	if m.Role == "user" {
		return promptKey(m.ID, m.PeerDelivery)
	}
	if m.Notice {
		return messageKey{kind: "notice", id: m.ID}
	}
	return nativeKey(m.Role, m.ID, m.Commentary)
}

func chatKey(engine string, record map[string]any, it providers.ChatItem) messageKey {
	if it.IsPersonaRelay() {
		return messageKey{kind: providers.PersonaRelay, id: it.ID}
	}
	if it.Type != "message" {
		if engine == "codex" && it.Type == "tool" && providers.IsUserNoticeToolName(it.Name) {
			return messageKey{kind: "notice", id: it.Call}
		}
		if engine == "claude" && (it.Type == "tool" || it.Type == "result") {
			return claudeToolKey(record)
		}
		return messageKey{}
	}
	if engine == "codex" {
		return nativeKey(it.Role, it.ID, obj(record["payload"])["phase"] == "commentary")
	}
	// Take the record ID before a block suffix or an offset fallback is added.
	id := providers.ClaudePromptID(record)
	if id == "" {
		id = str(obj(record["message"])["id"])
	}
	if it.Role == "user" {
		return promptKey(id, it.PeerDelivery)
	}
	return messageKey{kind: it.Role, id: id}
}

// All message blocks from the same native record share one owner.
type messageOwners map[messageKey]int64

func (owners messageOwners) claim(key messageKey, at int64) {
	if existing, ok := owners[key]; !ok || at < existing {
		owners[key] = at
	}
}

// Leave only the records to suppress. Work once per native record, even
// when hundreds of blocks share a multi-megabyte, truncated display ID.
func (keys pageKeys) retainReplays(owners messageOwners, preserve int64) {
	if key := keys[preserve]; key.id != "" {
		owners[key] = preserve
	}
	for at, key := range keys {
		if key.id == "" || owners[key] == at {
			delete(keys, at)
		}
	}
}

// The display projection can omit a Codex answer's named half. Resolve
// aliases on native records in file order, including context skipped by rg.
// A matched pair is consumed, leaving a third message independent.
type codexPairs struct {
	turn     string
	prev     providers.CodexAnswer
	at, next int64
	visible  bool
	query    string
}

// Navigation matches the displayed text. An earlier version without the
// query can still establish a pair, but cannot own the search hit.
func (p *codexPairs) matches(text string, limit int) bool {
	return p.query == "" || strings.Contains(strings.ToLower(model.ClipMasked(model.Clean(text), limit)), p.query)
}

func (p *codexPairs) observe(at int64, o map[string]any, chat bool, note func(int64, messageKey)) {
	if obj(o["metadata"])["compaction_output"] == true {
		return
	}
	source := str(o["type"])
	payload := obj(o["payload"])
	kind, turn := str(payload["type"]), str(payload["turn_id"])
	switch source {
	case "turn_context":
		if turn != "" {
			p.turn = turn
		}
		return
	case "event_msg":
		switch kind {
		case "task_started":
			p.turn = turn
		case "task_complete", "turn_aborted":
			if !providers.CodexCompatibleTurns(p.turn, turn) {
				return
			}
			p.turn = ""
		case "item_completed":
			kind = str(obj(payload["item"])["type"])
		}
	}
	visible := !chat || source == "response_item" && kind != "agent_message"
	if source == "response_item" && (kind == "message" || kind == "agent_message") && payload["role"] == "user" {
		user := providers.CodexUserContent(payload["content"])
		if user.IsPrompt() {
			p.prev = providers.CodexAnswer{}
			if id := str(payload["id"]); id != "" && visible && (chat || user.Text != "") && p.matches(user.Text, 256<<10) {
				note(at, messageKey{kind: "user", id: id})
			}
		}
		return
	}
	if providers.CodexAnswerBoundary(kind) {
		p.prev = providers.CodexAnswer{}
	}
	m, ok := providers.SearchMessageOf("codex", o)
	if !ok {
		return
	}
	visible = visible && p.matches(m.Text, 65536)
	if visible && m.ID != "" {
		note(at, searchKey(m))
	}
	a := m.Answer
	if a.TurnID == "" {
		a.TurnID = p.turn
	}
	if p.prev.PairsWith(a) {
		if p.prev.ID == "" && p.visible {
			note(p.at, messageKey{kind: "assistant", id: a.ID})
		} else if visible && a.ID == "" {
			note(at, messageKey{kind: "assistant", id: p.prev.ID})
		}
		p.prev = providers.CodexAnswer{}
		return
	}
	p.prev, p.at, p.visible = a, at, visible
}

// Filter unrelated IDs before decoding prior records. An anonymous half
// calls for a separate chronological scan only if there are two sources.
type replayLookup struct {
	ids       map[string]bool
	anonymous bool
}

func replayRecordWanted(engine string, line []byte, prior *replayLookup) bool {
	lookup := prior != nil && len(line) > 0 && line[len(line)-1] == '\n'
	root := navSkipSpace(line, 0)
	var field int
	if engine == "claude" {
		if !providers.ChatRecordWanted(engine, line) {
			return false
		}
		kind, _, _, _ := navClaudeLeading(line)
		if !lookup || string(kind) == "attachment" || len(kind) == 0 || chatFieldStart(line, root, "origin") != 0 {
			return true
		}
		field = chatFieldStart(line, root, "uuid")
	} else {
		top, kind, _, _, _, _ := navCodexLeading(line)
		switch string(top) {
		case "":
			return true
		case "turn_context":
			return !lookup
		case "response_item":
			switch string(kind) {
			case "":
				return true
			case "message", "agent_message", "function_call", "custom_tool_call":
				if !lookup {
					return true
				}
				name := "id"
				if providers.CodexAnswerBoundary(string(kind)) {
					name = "call_id"
				}
				field = chatFieldStart(line, chatFieldStart(line, root, "payload"), name)
			default:
				return false
			}
		case "event_msg":
			event := providers.CodexEventKind(line)
			if event == "" {
				return true
			}
			if event != "AgentMessage" || !lookup {
				return event == "AgentMessage" || !lookup && providers.CodexAnswerBoundary(event)
			}
			payload := chatFieldStart(line, root, "payload")
			field = chatFieldStart(line, chatFieldStart(line, payload, "item"), "id")
		default:
			return false
		}
	}
	id, _, ok := navPlainString(line, field)
	if engine == "codex" && (field == 0 || ok && len(id) == 0) {
		prior.anonymous = true
		return false
	}
	return !ok || len(id) == 0 || prior.ids[string(id)]
}

// Walk complete records in [from,to). The first and last may intersect
// the byte bound. A visitor can stop at the first decisive boundary.
func walkReplay(ctx context.Context, f *os.File, from, to, lineLimit int64, want func([]byte) bool, visit func(int64, int64, []byte) (bool, error)) error {
	if from >= to {
		return nil
	}
	at := max(0, from-1)
	r := consumeReaderPool.Get().(*bufio.Reader)
	r.Reset(chatContextReader{ctx, io.NewSectionReader(f, at, to-at)})
	defer func() {
		r.Reset(nil)
		consumeReaderPool.Put(r)
	}()
	if from > 0 {
		n, err := readRecordLength(r)
		if errors.Is(err, io.EOF) {
			if at+n < to {
				return ErrSourceChanged
			}
			return nil
		}
		if err != nil {
			return err
		}
		at += n
	}
	for at < to {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := r.ReadSlice('\n')
		n := int64(len(line))
		wanted := want(line)
		fragmented := errors.Is(err, bufio.ErrBufferFull)
		if fragmented {
			var rest int64
			rest, err = readRecordLength(r)
			n += rest
		}
		tail := errors.Is(err, io.EOF)
		if tail {
			if at+n < to {
				return ErrSourceChanged
			}
			// Search can include a final JSON object without LF. A byte
			// window ending inside a longer record is not a physical EOF.
			info, err := f.Stat()
			if err != nil {
				return err
			}
			if info.Size() > to {
				break
			}
		} else if err != nil {
			return err
		}
		if wanted && n <= lineLimit {
			if fragmented {
				line, err = readChatSpan(ctx, f, at, at+n)
				if err != nil {
					return err
				}
			}
			if tail && !json.Valid(line) {
				break
			}
			more, err := visit(at, at+n, line)
			if err != nil || !more {
				return err
			}
		}
		at += n
	}
	return nil
}

func codexReplayRecord(line []byte) bool {
	return replayRecordWanted("codex", line, nil)
}

// A single-source transcript has no pairs. Check headers before decoding
// any intervening bodies, especially for older rollouts with no IDs.
func hasCodexAgentMessage(ctx context.Context, f *os.File, from, to int64) (bool, error) {
	found := false
	err := walkReplay(ctx, f, from, to, maxRecord, func(line []byte) bool {
		top, _, _, _, _, _ := navCodexLeading(line)
		if len(top) == 0 {
			return true
		}
		if string(top) != "event_msg" {
			return false
		}
		event := providers.CodexEventKind(line)
		return event == "" || event == "AgentMessage"
	}, func(_, _ int64, line []byte) (bool, error) {
		found = true
		return false, nil
	})
	return found, err
}

// Continue through a pending anonymous half, even when the page ended
// exactly there. Ordered search hits can resume at the previous read end.
func (p *codexPairs) scan(ctx context.Context, f *os.File, chat bool, from, through, limit, lineLimit int64, note func(int64, messageKey)) error {
	if p.next < from {
		*p = codexPairs{query: p.query}
	}
	pending := func() bool { return p.at < through && p.prev.Source != "" && p.prev.ID == "" }
	return walkReplay(ctx, f, max(from, p.next), limit, lineLimit, codexReplayRecord, func(at, end int64, line []byte) (bool, error) {
		if at >= through && !pending() {
			return false, nil
		}
		var o map[string]any
		if json.Unmarshal(line, &o) == nil {
			p.observe(at, o, chat, note)
		}
		p.next = end
		return end < through || pending(), nil
	})
}

// Use the same visibility rules and native IDs as the requested projection.
// A large shared Claude ID must never be expanded across a whole prior record.
func priorClaudeKey(ctx context.Context, f *os.File, chat bool, at int64, o map[string]any, query string) (messageKey, error) {
	if !chat {
		entries, steps := providers.SessionRecord("claude", o)
		return historyKey("claude", o, entries, steps), nil
	}
	rec, err := newBoundedChatRecord(ctx, "claude", o)
	if err != nil {
		return messageKey{}, err
	}
	for i := range rec.count() {
		item, err := rec.item(ctx, f, "claude", at, i)
		if err != nil || item.key.id != "" && (query == "" || strings.Contains(strings.ToLower(item.Text), query)) {
			return item.key, err
		}
	}
	return messageKey{}, nil
}

// Cursors carry no seen set. Resolve identities from a bounded native window
// without advancing the source span or retaining message bodies.
type pageKeys map[int64]messageKey

// Native id, call_id, uuid, source_uuid and delivery_id fields all end
// in id". Fall back to normal decoding on an escaped suffix, an escaped
// value or invalid UTF-8. A false positive only costs a rescan.
func mayRepeatID(line []byte, ids map[string]bool) bool {
	if bytes.Contains(line, []byte("\\u0069d\"")) || bytes.Contains(line, []byte("\\u0064\"")) {
		return true
	}
	for {
		i := bytes.Index(line, []byte(`id"`))
		if i < 0 {
			return false
		}
		line = line[i+3:]
		colon := navSkipSpace(line, 0)
		if colon == len(line) || line[colon] != ':' {
			continue
		}
		value := navSkipSpace(line, colon+1)
		if value == len(line) || line[value] != '"' {
			continue
		}
		id, _, plain := navPlainString(line, value)
		if !plain || !utf8.Valid(id) || ids[string(id)] {
			return true
		}
	}
}

// A user prompt clears any pending answer. If no earlier record names
// a page ID (including aliases from either side of the cursor), replay
// resolution can start at that prompt. Keep the original window whenever
// pairing could depend on an earlier explicit turn context.
func (keys pageKeys) replayStart(ctx context.Context, f *os.File, engine string, from, start, through, size int64) (int64, error) {
	ids := make(map[string]bool, len(keys))
	assistant := false
	for _, k := range keys {
		// Persona delivery and relay IDs may be derived from a digest.
		if k.kind == "peer" || k.kind == providers.PersonaRelay {
			return from, nil
		}
		assistant = assistant || k.kind == "assistant"
		if k.id != "" {
			ids[k.id] = true
		}
	}
	anchor := start
	if engine == "codex" && assistant {
		anchor = from
		through = max(start, through)
		budget := pageChunk
		knownTurn := false
		err := walkReplay(ctx, f, max(from, start-pageHead), min(size, through+maxRecord), maxRecord, codexReplayRecord, func(at, _ int64, line []byte) (bool, error) {
			if at > start && anchor == from {
				return false, nil
			}
			var o map[string]any
			if json.Unmarshal(line, &o) != nil {
				return true, nil
			}
			payload := obj(o["payload"])
			// task_started resets both parts of codexPairs. A user
			// prompt alone clears the pending answer but inherits the turn.
			if o["type"] == "event_msg" && payload["type"] == "task_started" && obj(o["metadata"])["compaction_output"] != true {
				if anchor == from {
					anchor = at
				}
				knownTurn = anchor != from
			}
			if anchor != from && !knownTurn && str(payload["turn_id"]) != "" {
				anchor = from
				return false, nil
			}
			m, ok := providers.SearchMessageOf("codex", o)
			if !ok {
				return true, nil
			}
			if anchor == from && at <= start && m.Role == "user" && payload["type"] == "message" && payload["role"] == "user" {
				anchor = at
			}
			if anchor != from && m.Answer.ID != "" {
				budget -= len(m.Answer.ID)
				if budget < 0 || len(ids) >= 2*pageSteps {
					anchor = from
					return false, nil
				}
				ids[m.Answer.ID] = true
			}
			return at < through, nil
		})
		if err != nil || anchor == from {
			return from, err
		}
	}
	want := func(line []byte) bool {
		return len(line) > 0 && line[len(line)-1] == '\n' || replayRecordWanted(engine, line, nil)
	}
	err := walkReplay(ctx, f, from, anchor, maxRecord, want, func(_, _ int64, line []byte) (bool, error) {
		if mayRepeatID(line, ids) {
			anchor = from
			return false, nil
		}
		return true, nil
	})
	return anchor, err
}

func (keys pageKeys) resolve(ctx context.Context, f *os.File, engine string, chat bool, size, preserve int64, query string) error {
	owners := messageOwners{}
	start, through := size, int64(0)
	for at, key := range keys {
		if key.id != "" {
			owners.claim(key, at)
			start = min(start, at)
		} else if engine == "codex" && key.kind == "assistant" {
			start = min(start, at)
			through = max(through, at+1)
		}
	}
	from := max(0, start-maxRecord)
	if start > pageHead && start < size {
		var err error
		from, err = keys.replayStart(ctx, f, engine, from, start, through, size)
		if err != nil {
			return err
		}
	}
	if start > 0 && len(owners) != 0 {
		anonymous, err := owners.prior(ctx, f, engine, chat, from, start, query)
		if err != nil {
			return err
		}
		if anonymous {
			through = max(through, start)
		}
	}
	if through > 0 {
		limit := min(size, through+maxRecord)
		possible, err := hasCodexAgentMessage(ctx, f, from, limit)
		if err != nil {
			return err
		}
		if possible {
			pairs := codexPairs{query: query}
			err = pairs.scan(ctx, f, chat, from, through, limit, maxRecord, func(at int64, key messageKey) {
				if at < start {
					if key.kind == "assistant" {
						owners.claim(key, at)
					}
				} else if k := keys[at]; k.kind == "assistant" && k.id == "" {
					keys[at] = key
					owners.claim(key, at)
				}
			})
			if err != nil {
				return err
			}
		}
	}
	keys.retainReplays(owners, preserve)
	return nil
}

// Check just the page's names. An anonymous half before the cursor needs
// chronological pairing, including context excluded by this ID check.
func (owners messageOwners) prior(ctx context.Context, f *os.File, engine string, chat bool, from, start int64, query string) (bool, error) {
	prior := replayLookup{ids: make(map[string]bool, len(owners))}
	assistant := false
	for key := range owners {
		prior.ids[key.id] = true
		assistant = assistant || key.kind == "assistant"
	}
	remaining := len(owners)
	claim := func(at int64, key messageKey) {
		if off, wanted := owners[key]; wanted && off >= start {
			owners[key] = at
			remaining--
		}
	}
	want := func(line []byte) bool { return replayRecordWanted(engine, line, &prior) }
	err := walkReplay(ctx, f, from, start, maxRecord, want, func(at, _ int64, line []byte) (bool, error) {
		o, err := DecodeChatRecord(line)
		if err != nil {
			return true, nil
		}
		if engine == "claude" {
			key, err := priorClaudeKey(ctx, f, chat, at, o, query)
			if err != nil {
				return false, err
			}
			claim(at, key)
		} else {
			record := codexPairs{query: query}
			record.observe(at, o, chat, claim)
			if record.visible && record.prev.Source != "" && record.prev.ID == "" {
				prior.anonymous = true
			}
		}
		return remaining > 0, nil
	})
	return remaining > 0 && assistant && prior.anonymous, err
}

// Only page identities and suppressed offsets are shared. Navigation is
// query-dependent and bypasses this cache entirely.
type replayWindow struct {
	stamp          providers.TranscriptStamp
	engine         string
	chat           bool
	size, preserve int64
}

type replayCheck struct {
	window replayWindow
	input  pageKeys
	done   chan struct{}
	skip   []int64 // published on close(done), nil if the reader failed
}

var replayChecks struct {
	sync.Mutex
	recent [4]*replayCheck
	next   int
}

func (keys pageKeys) resolvePage(ctx context.Context, f *os.File, w replayWindow) error {
	resolve := func() error { return keys.resolve(ctx, f, w.engine, w.chat, w.size, w.preserve, "") }
	if w.size <= pageChunk || len(keys) == 0 || len(keys) > pageSteps {
		return resolve()
	}
	c := &replayChecks
	// Bound the combined strings of all slots to one page chunk.
	budget := pageChunk / len(c.recent)
	for _, k := range keys {
		budget -= len(k.kind) + len(k.id) + len(k.call) + len(k.session) + len(k.parent)
		if budget < 0 {
			return resolve()
		}
	}
	if err := w.stamp.WaitStable(ctx); err != nil {
		return err
	}
	c.Lock()
	for _, prev := range c.recent {
		if prev == nil || prev.window != w || !maps.Equal(prev.input, keys) {
			continue
		}
		c.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-prev.done:
		}
		if prev.skip == nil {
			return resolve()
		}
		clear(keys)
		for _, at := range prev.skip {
			keys[at] = prev.input[at]
		}
		return ctx.Err()
	}
	check := &replayCheck{window: w, input: maps.Clone(keys), done: make(chan struct{})}
	slot := c.next
	c.recent[slot] = check
	c.next = (slot + 1) % len(c.recent)
	c.Unlock()

	defer close(check.done)
	err := resolve()
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		info, statErr := f.Stat()
		if statErr == nil && providers.StampTranscript(info) == w.stamp {
			check.skip = make([]int64, 0, len(keys))
			for at := range keys {
				check.skip = append(check.skip, at)
			}
			return nil
		}
		err = statErr
	}
	c.Lock()
	if c.recent[slot] == check {
		c.recent[slot] = nil
	}
	c.Unlock()
	return err
}
