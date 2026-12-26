package sessions

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/perfmode"
)

// BoundedChatBytes includes the complete JSON envelope and Encoder's newline.
const BoundedChatBytes = 1 << 20

const boundedChatStringBytes = 64 << 10

// Cache limits for the bounded chat projection LRU. Eco mode keeps fewer
// sessions and less retained memory.
const (
	boundedChatCacheMaxEntries       = 32
	boundedChatCacheMaxBytes   int64 = 32 << 20
	boundedChatCacheEcoEntries       = 8
	boundedChatCacheEcoBytes   int64 = 8 << 20
)

// Share compact Claude projections across transcripts. A validated image can
// have a larger source line, but each retained index is always capped at
// maxRecord. The key is the transcript path; file identity, stamps and record
// digests still validate every reuse.
type boundedChatCachedRecord struct {
	snapshot   providers.TranscriptStamp
	stable     bool
	start, end int64
	digest     [sha256.Size]byte
	projection boundedChatRecord
}

type boundedChatCacheKey struct {
	engine string
	path   string
}

type boundedChatCacheEntry struct {
	key        boundedChatCacheKey
	record     *boundedChatCachedRecord
	weight     int64
	prev, next *boundedChatCacheEntry
}

// boundedChatCacheStore is a concurrency-safe bounded LRU. A single slot
// made concurrent panes or tabs evict each other's pages on every request.
type boundedChatCacheStore struct {
	mu         sync.Mutex
	entries    map[boundedChatCacheKey]*boundedChatCacheEntry
	head, tail *boundedChatCacheEntry
	totalBytes int64
}

var boundedChatCache = &boundedChatCacheStore{entries: make(map[boundedChatCacheKey]*boundedChatCacheEntry)}

func boundedChatCacheKeyFor(engine, path string) boundedChatCacheKey {
	return boundedChatCacheKey{engine: engine, path: filepath.Clean(path)}
}

func boundedChatCacheLimits() (int, int64) {
	if perfmode.IsEco() {
		return boundedChatCacheEcoEntries, boundedChatCacheEcoBytes
	}
	return boundedChatCacheMaxEntries, boundedChatCacheMaxBytes
}

func (c *boundedChatCacheStore) unlinkLocked(e *boundedChatCacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		c.head = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		c.tail = e.prev
	}
	e.prev, e.next = nil, nil
}

func (c *boundedChatCacheStore) pushFrontLocked(e *boundedChatCacheEntry) {
	e.prev = nil
	e.next = c.head
	if c.head != nil {
		c.head.prev = e
	} else {
		c.tail = e
	}
	c.head = e
}

func (c *boundedChatCacheStore) moveToFrontLocked(e *boundedChatCacheEntry) {
	if c.head == e {
		return
	}
	c.unlinkLocked(e)
	c.pushFrontLocked(e)
}

func (c *boundedChatCacheStore) removeLocked(key boundedChatCacheKey) {
	e := c.entries[key]
	if e == nil {
		return
	}
	delete(c.entries, key)
	c.unlinkLocked(e)
	c.totalBytes -= e.weight
}

func (c *boundedChatCacheStore) trimLocked() {
	maxEntries, maxBytes := boundedChatCacheLimits()
	for (len(c.entries) > maxEntries || c.totalBytes > maxBytes) && c.tail != nil {
		c.removeLocked(c.tail.key)
	}
}

func (c *boundedChatCacheStore) lookup(key boundedChatCacheKey, info providers.TranscriptStamp, size int64) *boundedChatCachedRecord {
	if key.engine != "claude" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil {
		return nil
	}
	if e.record.snapshot.Identity != info.Identity {
		c.removeLocked(key)
		return nil
	}
	if e.record.end > size {
		c.removeLocked(key)
		return nil
	}
	c.moveToFrontLocked(e)
	c.trimLocked()
	return e.record
}

func (c *boundedChatCacheStore) refresh(key boundedChatCacheKey, old, updated *boundedChatCachedRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[key]
	if e == nil || e.record != old {
		return
	}
	e.record = updated
	c.moveToFrontLocked(e)
	c.trimLocked()
}

func (c *boundedChatCacheStore) put(key boundedChatCacheKey, record *boundedChatCachedRecord, weight int) {
	if key.engine != "claude" || weight < 0 {
		return
	}
	w := int64(weight)
	if _, maxBytes := boundedChatCacheLimits(); w > maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(key)
	e := &boundedChatCacheEntry{key: key, record: record, weight: w}
	c.entries[key] = e
	c.pushFrontLocked(e)
	c.totalBytes += w
	c.trimLocked()
}

// Load returns the most recently used cached projection, matching the
// earlier single-slot observer.
func (c *boundedChatCacheStore) Load() *boundedChatCachedRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.head == nil {
		return nil
	}
	return c.head.record
}

var errChatIdentityTooLarge = errors.New("原生会话身份超出聊天响应字节上限")

var boundedChunkPool = sync.Pool{
	New: func() any {
		b := make([]byte, pageChunk)
		return &b
	},
}

type jsonByteCounter int

func (c *jsonByteCounter) Write(p []byte) (int, error) {
	*c += jsonByteCounter(len(p))
	return len(p), nil
}

func boolJSONBytes(v bool) int {
	if v {
		return 4
	}
	return 5
}

// BoundedChatItem keeps the ordinary projection, with an independent identity
// for every block even when an unusually large native ID needs shortening.
type BoundedChatItem struct {
	providers.ChatItem
	Cursor           string              `json:"cursor"`
	FileRefs         []ChatFileReference `json:"fileRefs,omitempty"`
	referenceSources *chatReferenceSources
	key              messageKey
}

// ChatLifecycle carries optional terminal/CLI lifecycle metadata serialized at
// the top level of BoundedChatPage before computing its 1 MiB JSON byte budget.
type ChatLifecycle struct {
	Alive          *bool
	Exited         bool
	Released       bool
	AwaitingViewer bool
	ExitCode       *int
}

// BoundedChatPage uses block boundaries, unlike the legacy complete-record Page.
type BoundedChatPage struct {
	Bounded        bool                        `json:"bounded"`
	ByteLimit      int                         `json:"byteLimit"`
	Identity       model.TerminalAgentIdentity `json:"identity"`
	Fresh          bool                        `json:"fresh,omitempty"`
	Cleared        bool                        `json:"cleared,omitempty"`
	Alive          *bool                       `json:"alive,omitempty"`
	Exited         bool                        `json:"exited,omitempty"`
	Released       bool                        `json:"released,omitempty"`
	AwaitingViewer bool                        `json:"awaitingViewer,omitempty"`
	ExitCode       *int                        `json:"exitCode,omitempty"`
	DefaultModel   string                      `json:"defaultModel,omitempty"`
	ModelSelection string                      `json:"modelSelection,omitempty"`
	Items          []BoundedChatItem           `json:"items"`
	Start          string                      `json:"start"`
	End            string                      `json:"end"`
	Size           int64                       `json:"size"`
	Older          bool                        `json:"older"`
	Newer          bool                        `json:"newer"`
	Skipped        int                         `json:"skipped"`
}

type chatCursor struct {
	offset int64
	block  int
}

func (c chatCursor) String() string { return fmt.Sprintf("%d:%d", c.offset, c.block) }

func parseChatCursor(raw string) (chatCursor, error) {
	a, b, ok := strings.Cut(raw, ":")
	if !ok || a == "" || b == "" || strings.Trim(a, "0123456789") != "" || strings.Trim(b, "0123456789") != "" {
		return chatCursor{}, ErrBadCursor
	}
	offset, e1 := strconv.ParseInt(a, 10, 64)
	block, e2 := strconv.Atoi(b)
	if e1 != nil || e2 != nil {
		return chatCursor{}, ErrBadCursor
	}
	return chatCursor{offset, block}, nil
}

// ReadBoundedChatPage reads locally from a block cursor, retaining one
// native record and one response page per request. direction is before, after, or around;
// an absent cursor opens the tail. around starts at the named block (EOF opens
// the tail). The legacy readers and their size/whole-record contracts are intact.
func ReadBoundedChatPage(ctx context.Context, engine, path, raw, direction string, identity model.TerminalAgentIdentity) (BoundedChatPage, error) {
	return ReadBoundedChatPageWithLifecycle(ctx, engine, path, raw, direction, identity, ChatLifecycle{})
}

// ReadBoundedChatPageWithLifecycle is ReadBoundedChatPage with lifecycle fields
// populated before baseWire JSON sizing so the serialized response strictly
// stays within BoundedChatBytes.
func ReadBoundedChatPageWithLifecycle(ctx context.Context, engine, path, raw, direction string, identity model.TerminalAgentIdentity, lc ChatLifecycle) (BoundedChatPage, error) {
	f, info, size, err := openTranscriptContext(ctx, path)
	if err != nil {
		return BoundedChatPage{}, err
	}
	defer f.Close()
	if err := ctx.Err(); err != nil {
		return BoundedChatPage{}, err
	}
	cursor := chatCursor{offset: size}
	if raw != "" {
		cursor, err = parseChatCursor(raw)
		if err != nil {
			return BoundedChatPage{}, err
		}
	}
	if err := checkCursor(f, cursor.offset, size); err != nil {
		return BoundedChatPage{}, err
	}
	cacheKey := boundedChatCacheKeyFor(engine, path)
	reader := boundedChatReader{ctx: ctx, f: f, info: info, size: size, engine: engine, recordStart: -1, cacheKey: cacheKey}
	if entry := boundedChatCache.lookup(cacheKey, info, size); entry != nil {
		reader.cached = entry
	}
	defer reader.release()
	if cursor.block > 0 {
		if cursor.offset == size {
			return BoundedChatPage{}, ErrBadCursor
		}
		end, err := reader.boundary(cursor.offset, true)
		if err != nil {
			return BoundedChatPage{}, err
		}
		items, err := reader.record(cursor.offset, end)
		if err != nil {
			return BoundedChatPage{}, err
		}
		if cursor.block >= items.count() {
			return BoundedChatPage{}, ErrBadCursor
		}
	}
	forward := direction == "after" || direction == "around" && cursor.offset < size
	p := BoundedChatPage{
		Bounded:        true,
		ByteLimit:      BoundedChatBytes,
		Identity:       identity,
		Exited:         lc.Exited,
		Released:       lc.Released,
		AwaitingViewer: lc.AwaitingViewer,
		Items:          []BoundedChatItem{},
		Size:           size,
	}
	if lc.Alive != nil {
		v := *lc.Alive
		p.Alive = &v
	}
	if lc.Exited && lc.ExitCode != nil {
		v := *lc.ExitCode
		p.ExitCode = &v
	}
	p.move(cursor, true)
	p.move(cursor, false)
	baseWire, err := json.Marshal(p)
	if err != nil {
		return BoundedChatPage{}, err
	}
	baseEnvelope := len(baseWire) + 1 - len(p.Start) - len(p.End) - boolJSONBytes(p.Older) - boolJSONBytes(p.Newer)
	encodedBytes := len(baseWire) + 1
	var itemCounter jsonByteCounter
	itemEnc := json.NewEncoder(&itemCounter)
	items := []BoundedChatItem{}
	itemBytes := 0
	scanned := int64(0)
	preserve := int64(-1)
	if direction == "around" {
		preserve = cursor.offset
	}
	for len(items) < pageSteps && (forward && cursor.offset < size || !forward && cursor != (chatCursor{})) {
		if err := ctx.Err(); err != nil {
			return BoundedChatPage{}, err
		}
		start, end := cursor.offset, cursor.offset
		if forward || cursor.block > 0 {
			end, err = reader.boundary(start, true)
		} else {
			start, err = reader.boundary(end, false)
		}
		if err != nil {
			return BoundedChatPage{}, err
		}
		blocks, err := reader.record(start, end)
		if err != nil {
			return BoundedChatPage{}, err
		}
		scanned += end - start
		lo, hi := 0, blocks.count()
		if forward {
			lo = cursor.block
		} else if cursor.block > 0 {
			hi = cursor.block
		}
		for step := 0; step < hi-lo && len(items) < pageSteps; step++ {
			i := lo + step
			if !forward {
				i = hi - 1 - step
			}
			at := chatCursor{start, i}
			rawItem, err := blocks.item(ctx, f, engine, start, i)
			if err != nil {
				return BoundedChatPage{}, err
			}
			next := at
			if forward {
				next.block++
				if next.block == blocks.count() {
					next = chatCursor{offset: end}
				}
			}
			candidate := p
			candidate.move(next, forward)
			// Standard field caps fit an ordinary envelope. If the native
			// identity is itself unusually large, shorten the first block
			// further instead of dropping it or returning an oversized page.
			for cap := boundedChatStringBytes; ; cap /= 2 {
				item := boundedChatItem(rawItem, at, cap)
				itemCounter = 0
				if err := itemEnc.Encode(&item); err != nil {
					return BoundedChatPage{}, err
				}
				encodedLen := int(itemCounter) - 1
				n := candidate.encodedSize(baseEnvelope, itemBytes+encodedLen, len(items)+1)
				if n <= BoundedChatBytes {
					items = append(items, item)
					itemBytes += encodedLen
					encodedBytes = n
					p, cursor = candidate, next
					break
				}
				if len(items) > 0 {
					return p.finish(&reader, items, forward, encodedBytes, preserve)
				}
				if cap <= 8 {
					return BoundedChatPage{}, errChatIdentityTooLarge
				}
			}
		}
		if len(items) == pageSteps {
			break
		}
		// Non-chat/empty records still consume a span, including an empty
		// page that stops at the scan budget. No oversized record is skipped.
		cursor = chatCursor{offset: start}
		if forward {
			cursor.offset = end
		}
		candidate := p
		candidate.move(cursor, forward)
		// An empty record can still grow a cursor's decimal encoding. Keep
		// the earlier span if that last byte would overflow a full page.
		n := candidate.encodedSize(baseEnvelope, itemBytes, len(items))
		if n > BoundedChatBytes {
			if len(items) == 0 {
				return BoundedChatPage{}, errChatIdentityTooLarge
			}
			return p.finish(&reader, items, forward, encodedBytes, preserve)
		}
		p = candidate
		encodedBytes = n
		if scanned >= pageScanBytes {
			break
		}
	}
	return p.finish(&reader, items, forward, encodedBytes, preserve)
}

func (p *BoundedChatPage) move(c chatCursor, forward bool) {
	if forward {
		p.End, p.Newer = c.String(), c.offset < p.Size
	} else {
		p.Start, p.Older = c.String(), c != (chatCursor{})
	}
}

// Items is empty while collecting. Its encoded [] is replaced by the sum of
// each actual item encoding and its commas; envelope escaping is counted once
// in baseEnvelope.
func (p BoundedChatPage) encodedSize(baseEnvelope, itemBytes, count int) int {
	return baseEnvelope + len(p.Start) + len(p.End) + boolJSONBytes(p.Older) + boolJSONBytes(p.Newer) + itemBytes + max(0, count-1)
}

func (p BoundedChatPage) finish(reader *boundedChatReader, items []BoundedChatItem, forward bool, encodedBytes int, preserve int64) (BoundedChatPage, error) {
	if encodedBytes > BoundedChatBytes {
		return BoundedChatPage{}, errChatIdentityTooLarge
	}
	if !forward {
		slices.Reverse(items)
	}
	// Size the native span first. Replays still advance both block cursors.
	keys := pageKeys{}
	for _, item := range items {
		if item.key.kind != "" {
			keys[item.Offset] = item.key
		}
	}
	if err := keys.resolvePage(reader.ctx, reader.f, replayWindow{reader.info, reader.engine, true, reader.size, preserve}); err != nil {
		return BoundedChatPage{}, err
	}
	out := items[:0]
	for _, item := range items {
		if _, replayed := keys[item.Offset]; !replayed || item.key.kind == "" {
			item.key = messageKey{}
			out = append(out, item)
		}
	}
	clear(items[len(out):])
	p.Items = out
	if err := checkSnapshot(reader.f, reader.info); err != nil {
		return BoundedChatPage{}, err
	}
	return p, nil
}

func boundedChatItem(raw BoundedChatItem, at chatCursor, cap int) BoundedChatItem {
	item := raw
	item.Cursor = at.String()
	item.TruncatedFields = slices.Clone(raw.TruncatedFields)
	item.Images = slices.Clone(raw.Images)
	item.FileRefs = nil
	if item.Type == "message" && raw.referenceSources != nil && len(raw.referenceSources.spans) > 0 {
		source := *raw.referenceSources
		source.spans = slices.Clone(source.spans)
		item.referenceSources = &source
	} else {
		item.referenceSources = nil
	}
	for _, field := range []struct {
		name  string
		value *string
	}{
		{"id", &item.ID}, {"text", &item.Text}, {"name", &item.Name}, {"call", &item.Call},
		{"diff", &item.Diff}, {"at", &item.At}, {"cwd", &item.Cwd}, {"output", &item.Output},
	} {
		var value string
		var cut bool
		if field.name == "diff" && raw.Diff != "" && raw.Diff == raw.Text {
			// A raw apply_patch call carries the same payload in both fields.
			value, cut = item.Text, item.Text != raw.Text
		} else if field.name == "text" && item.referenceSources != nil {
			value, cut, item.referenceSources.spans = boundedChatStringWithSpans(*field.value, cap, item.referenceSources.spans)
		} else if field.name == "text" && item.Type == "tool" && providers.IsUserNoticeToolName(item.Name) {
			var handled bool
			value, cut, handled = boundedUserNoticeJSON(context.Background(), item.Name, *field.value, cap)
			if !handled {
				value, cut = boundedChatString(*field.value, cap)
			}
		} else {
			value, cut = boundedChatString(*field.value, cap)
		}
		if cut {
			*field.value = value
			item.Truncated = true
			if !slices.Contains(item.TruncatedFields, field.name) {
				item.TruncatedFields = append(item.TruncatedFields, field.name)
			}
		}
	}
	if item.Type == "message" && item.referenceSources != nil {
		var refCounter jsonByteCounter
		refEnc := json.NewEncoder(&refCounter)
		// References share the text field's encoded budget. Derive them again
		// after every cut: a hidden suffix or half a path must never become a card.
		for textCap := cap; ; textCap /= 2 {
			item.FileRefs = item.referenceSources.visible(item.Text, slices.Contains(item.TruncatedFields, "text"))
			textBytes, _ := jsonStringBytes(context.Background(), item.Text)
			refBytes := 0
			if len(item.FileRefs) > 0 {
				refCounter = 0
				_ = refEnc.Encode(item.FileRefs)
				refBytes = len(`,"fileRefs":`) + int(refCounter) - 1
			}
			if textBytes+refBytes <= cap {
				break
			}
			item.Text, _, item.referenceSources.spans = boundedChatStringWithSpans(item.Text, textCap/2, item.referenceSources.spans)
			item.Truncated = true
			if !slices.Contains(item.TruncatedFields, "text") {
				item.TruncatedFields = append(item.TruncatedFields, "text")
			}
		}
	}
	item.referenceSources = nil
	return item
}

// A single cached chunk finds adjacent JSONL boundaries in either direction.
// A long Claude record can also reuse its boundaries and block index across requests.
type boundedChatReader struct {
	ctx                    context.Context
	f                      *os.File
	info                   providers.TranscriptStamp
	cached                 *boundedChatCachedRecord
	cacheKey               boundedChatCacheKey
	size                   int64
	engine                 string
	bufPtr                 *[]byte
	buf                    []byte
	headBuf                []byte
	br                     *bufio.Reader
	base                   int64
	used                   int
	recordStart, recordEnd int64
	projection             *boundedChatRecord
}

func (r *boundedChatReader) release() {
	if r.bufPtr != nil {
		boundedChunkPool.Put(r.bufPtr)
		r.bufPtr = nil
		r.buf = nil
	}
	if r.br != nil {
		r.br.Reset(nil)
		consumeReaderPool.Put(r.br)
		r.br = nil
	}
}

// An append changes the file stamp. Check just this complete record once
// before reusing both boundaries and its index. The preceding LF matters
// too: an edit can join two records without changing the second one's bytes.
func (r *boundedChatReader) reuseRecord(c *boundedChatCachedRecord) (bool, error) {
	if c.stable && c.snapshot == r.info {
		return true, nil
	}
	if checkCursor(r.f, c.start, r.size) != nil {
		return false, nil
	}
	stable := r.info.Stable()
	h := sha256.New()
	section := io.NewSectionReader(r.f, c.start, c.end-c.start)
	if _, err := io.Copy(h, chatContextReader{r.ctx, section}); err != nil {
		return false, err
	}
	if !bytes.Equal(h.Sum(nil), c.digest[:]) {
		return false, nil
	}
	updated := *c
	updated.snapshot, updated.stable = r.info, stable
	boundedChatCache.refresh(r.cacheKey, c, &updated)
	r.cached = &updated
	return true, nil
}

func (r *boundedChatReader) boundary(at int64, forward bool) (int64, error) {
	if forward && at == r.recordStart {
		return r.recordEnd, nil
	}
	if !forward && r.recordStart >= 0 && at == r.recordEnd {
		return r.recordStart, nil
	}
	if c := r.cached; c != nil && (forward && at == c.start || !forward && at == c.end) {
		ok, err := r.reuseRecord(c)
		if err != nil {
			return 0, err
		}
		if ok {
			projection := c.projection
			r.recordStart, r.recordEnd, r.projection = c.start, c.end, &projection
			if forward {
				return c.end, nil
			}
			return c.start, nil
		}
		r.cached = nil
	}
	pos := at
	if !forward {
		pos-- // exclude this record's terminating newline
	}
	for !forward && pos > 0 || forward && pos < r.size {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		if r.used == 0 || forward && (pos < r.base || pos >= r.base+int64(r.used)) || !forward && (pos <= r.base || pos > r.base+int64(r.used)) {
			if r.bufPtr == nil {
				r.bufPtr = boundedChunkPool.Get().(*[]byte)
				r.buf = *r.bufPtr
			}
			r.base = pos
			if !forward {
				r.base = max(0, pos+1-int64(len(r.buf)))
			}
			n := min(int64(len(r.buf)), r.size-r.base)
			if !forward {
				n = min(pos+1-r.base, r.size-r.base)
			}
			var err error
			r.used, err = r.f.ReadAt(r.buf[:n], r.base)
			if err != nil {
				return 0, err
			}
		}
		if forward {
			chunk := r.buf[pos-r.base : int64(r.used)]
			if i := bytes.IndexByte(chunk, '\n'); i >= 0 {
				return pos + int64(i) + 1, nil
			}
			pos = r.base + int64(r.used)
		} else {
			if i := bytes.LastIndexByte(r.buf[:pos-r.base], '\n'); i >= 0 {
				return r.base + int64(i) + 1, nil
			}
			pos = r.base
		}
	}
	if forward {
		return r.size, nil
	}
	return 0, nil
}

func readChatSpan(ctx context.Context, f *os.File, start, end int64) ([]byte, error) {
	data := make([]byte, end-start)
	for off := start; off < end; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next := min(off+pageChunk, end)
		if _, err := f.ReadAt(data[off-start:next-start], off); err != nil {
			return nil, err
		}
		off = next
	}
	return data, nil
}

func (r *boundedChatReader) record(start, end int64) (*boundedChatRecord, error) {
	if start == r.recordStart && end == r.recordEnd {
		return r.projection, nil
	}
	r.recordStart, r.recordEnd, r.projection = start, end, &boundedChatRecord{}
	if end-start <= 1 {
		return r.projection, nil
	}
	headLen := min(end-start, pageHead)
	var head []byte
	if r.used > 0 && start >= r.base && start+headLen <= r.base+int64(r.used) {
		head = r.buf[start-r.base : start-r.base+headLen]
	} else {
		if r.headBuf == nil {
			r.headBuf = make([]byte, pageHead)
		}
		head = r.headBuf[:headLen]
		if _, err := r.f.ReadAt(head, start); err != nil {
			return nil, err
		}
	}
	if !providers.ChatRecordWanted(r.engine, head) {
		return r.projection, nil
	}
	// Unlike pageRecord, this opt-in reader does not discard records over
	// maxRecord. It decodes one record, then bounds every outgoing field.
	var object map[string]any
	var line []byte
	inChunk := r.used > 0 && start >= r.base && end <= r.base+int64(r.used)
	cacheSized := r.engine == "claude" && end-start > pageChunk && end-start <= maxChatImageRecord
	stable := cacheSized && r.info.Stable()
	if inChunk {
		line = r.buf[start-r.base : end-r.base]
	} else if end-start <= maxChatImageRecord {
		// The boundary scan already established the exact length. Read into
		// one allocation instead of growing a Decoder buffer geometrically.
		var err error
		line, err = readChatSpan(r.ctx, r.f, start, end)
		if err != nil {
			return nil, err
		}
	}
	if line != nil {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		var err error
		object, err = DecodeChatRecord(line)
		if err != nil {
			var syntax *json.SyntaxError
			var valueType *json.UnmarshalTypeError
			if !errors.As(err, &syntax) && !errors.As(err, &valueType) {
				return nil, err
			}
			return r.projection, nil // malformed native lines follow the legacy filtering
		}
	} else {
		if r.br == nil {
			r.br = consumeReaderPool.Get().(*bufio.Reader)
		}
		r.br.Reset(chatContextReader{r.ctx, io.NewSectionReader(r.f, start, end-start)})
		decoder := json.NewDecoder(r.br)
		if err := decoder.Decode(&object); err != nil {
			if r.ctx.Err() != nil {
				return nil, r.ctx.Err()
			}
			var syntax *json.SyntaxError
			var valueType *json.UnmarshalTypeError
			if !errors.As(err, &syntax) && !errors.As(err, &valueType) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, err
			}
			return r.projection, nil // malformed native lines follow the legacy filtering
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			if r.ctx.Err() != nil {
				return nil, r.ctx.Err()
			}
			var syntax *json.SyntaxError
			if err != nil && !errors.As(err, &syntax) && !errors.Is(err, io.ErrUnexpectedEOF) {
				return nil, err
			}
			return r.projection, nil
		}
	}
	projection, err := newBoundedChatRecord(r.ctx, r.engine, object)
	r.projection = projection
	if err == nil && cacheSized && projection.cacheable(end-start) {
		// The first request already owns the decoded tools. Later requests
		// read only the tools they visit from the validated file snapshot.
		cached := *projection
		weight, ok, err := cached.compactForCache(r.ctx, line)
		if err != nil {
			return nil, err
		}
		if ok {
			boundedChatCache.put(r.cacheKey, &boundedChatCachedRecord{
				snapshot: r.info, stable: stable, start: start, end: end, digest: sha256.Sum256(line), projection: cached,
			}, weight)
		}
	}
	return projection, err
}

// Only index visible Claude blocks. Shared identifiers can be much larger
// than a block and must not be expanded across the whole record.
type boundedChatRecord struct {
	single   []BoundedChatItem
	role     string
	indices  []int              // native positions of visible blocks
	raw      []any              // request-local decoded content
	blocks   []boundedChatBlock // compact visible blocks for a cached record
	shared   providers.ChatItem
	nativeID string
	toolKey  messageKey
	cut      []string
	prepared bool
	// Reuse a single-block provider envelope within this request only.
	record, textBlock map[string]any
	content           []any
}

type boundedChatBlock struct {
	text               string
	encoded            []byte // a small tool's native JSON
	image              *providers.ChatImage
	toolStart, toolEnd uint32 // relative to the at-most-maxChatImageRecord line
	thinking           bool
}

func (r *boundedChatRecord) cacheable(size int64) bool {
	if size <= maxRecord && len(r.indices) > 1 {
		return true
	}
	for _, i := range r.indices {
		if _, ok := r.raw[i].(*providers.ChatImage); ok {
			return true
		}
	}
	return false
}

// Match the decoded map's exact keys and last occurrence, including escapes.
func chatFieldStart(line []byte, object int, field string) int {
	var start int
	chatFields(line, object, func(key []byte, value int) {
		if string(key) == field {
			start = value
		}
	})
	return start
}

var (
	boundedChatCachedRecordSize = int(reflect.TypeFor[boundedChatCachedRecord]().Size())
	boundedChatImageSize        = int(reflect.TypeFor[providers.ChatImage]().Size())
	boundedChatBlockSize        = int(reflect.TypeFor[boundedChatBlock]().Size())
	boundedChatIntSize          = int(reflect.TypeFor[int]().Size())
)

// Keep scalar fields, validated image metadata and tool ranges. Neither the
// raw line nor the decoded tool graph survives the request. weight estimates
// the bytes retained by the compact projection for cache accounting.
func (r *boundedChatRecord) compactForCache(ctx context.Context, line []byte) (weight int, ok bool, err error) {
	size := boundedChatCachedRecordSize + len(r.role) + len(r.shared.ID) + len(r.shared.At) + len(r.shared.Cwd) +
		len(r.toolKey.kind) + len(r.toolKey.id) + len(r.toolKey.call) + len(r.toolKey.session) + len(r.toolKey.parent) +
		cap(r.indices)*boundedChatIntSize + len(r.indices)*boundedChatBlockSize
	if size > maxRecord {
		return 0, false, nil
	}
	blocks := make([]boundedChatBlock, len(r.indices))
	var next, pos, toolBytes int
	for i, native := range r.indices {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		b := &blocks[i]
		switch raw := r.raw[native].(type) {
		case *providers.ChatImage:
			b.image = raw
			size += boundedChatImageSize + len(raw.Type) + len(raw.Path)
		case map[string]any:
			kind := str(raw["type"])
			if kind == "text" || kind == "thinking" {
				b.thinking, b.text = kind == "thinking", str(raw[kind])
				size += len(b.text)
			} else {
				// Walk the native array only when a tool needs a range, including
				// skipped blocks in the native position count.
				if pos == 0 {
					msg := chatFieldStart(line, navSkipSpace(line, 0), "message")
					pos = chatFieldStart(line, msg, "content") + 1
				}
				for next < native {
					pos = chatValueEnd(line, pos) + 1
					next++
				}
				start := navSkipSpace(line, pos)
				end := chatValueEnd(line, start)
				b.toolStart, b.toolEnd = uint32(start), uint32(end)
				if n := end - start; n <= pageChunk-toolBytes {
					toolBytes += n
				}
				next, pos = native+1, end+1
			}
		}
		if size > maxRecord {
			return 0, false, nil
		}
	}
	packChatText(blocks)
	// A single chunk of small tools avoids a ReadAt per item, only when
	// it fits alongside the index and all scalar fields.
	if toolBytes > 0 && toolBytes <= maxRecord-size {
		tools := make([]byte, toolBytes)
		for i := range blocks {
			b := &blocks[i]
			if n := int(b.toolEnd - b.toolStart); n > 0 && n <= len(tools) {
				b.encoded, tools = tools[:n:n], tools[n:]
				copy(b.encoded, line[b.toolStart:b.toolEnd])
			}
		}
		size += toolBytes
	}
	r.blocks, r.raw = blocks, nil
	return size, true, nil
}

// Pack short strings without retaining separate decoder allocations or
// copying them on every page. One returned text pins at most one chunk of
// neighbours. A larger string already owns its storage.
func packChatText(blocks []boundedChatBlock) {
	for len(blocks) > 0 {
		n, size := 1, len(blocks[0].text)
		for n < len(blocks) && size+len(blocks[n].text) <= pageChunk {
			size += len(blocks[n].text)
			n++
		}
		if n > 1 && size > 0 {
			var texts strings.Builder
			texts.Grow(size)
			for i := range n {
				start := texts.Len()
				texts.WriteString(blocks[i].text)
				blocks[i].text = texts.String()[start:]
			}
		}
		blocks = blocks[n:]
	}
}

// boundedClaudeEnvelopeKeys are the envelope fields providers.ChatRecord
// reads beyond type, message and the shared identity fields.
var boundedClaudeEnvelopeKeys = [...]string{
	"subtype", "compactMetadata", "content",
	"parent_tool_use_id", "is_error", "toolUseResult", "tool_use_result",
}

// boundedClaudeEnvelopeWanted matches providers.ChatRecord's Claude envelope
// filter for a synthetic visible block, without cloning the envelope or
// building a projected item: user and assistant messages pass unless they
// are sidechain/compact-summary/task-notification records, and system records
// pass only for the compact-boundary and local-command events.
func boundedClaudeEnvelopeWanted(role string, object map[string]any) bool {
	if object["isMeta"] == true || object["isSidechain"] == true || object["isCompactSummary"] == true {
		return false
	}
	switch role {
	case "user":
		if str(nested(object, "origin", "kind")) == "task-notification" &&
			str(object["promptSource"]) == "system" && str(object["turnOrigin"]) == "task_notification" {
			return false
		}
		return true
	case "assistant":
		return true
	case "system":
		subtype := str(object["subtype"])
		switch subtype {
		case "compact_boundary":
			return true
		case "local_command":
			probe := map[string]any{"type": "system", "subtype": subtype, "content": object["content"]}
			return len(providers.ChatRecord("claude", probe)) > 0
		}
	}
	return false
}

func newBoundedChatRecord(ctx context.Context, engine string, object map[string]any) (*boundedChatRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if engine != "claude" || object["isMeta"] == true || providers.ClaudePeerOrigin(object) || providers.ClaudeAttachmentPeerOrigin(object) {
		return &boundedChatRecord{single: boundedChatRecordItems(engine, object)}, ctx.Err()
	}
	if str(object["type"]) == "attachment" {
		att, _ := object["attachment"].(map[string]any)
		blocks, array := att["prompt"].([]any)
		if !array {
			return &boundedChatRecord{single: boundedChatRecordItems(engine, object)}, ctx.Err()
		}
		if !providers.ClaudeHumanQueued(object) {
			return &boundedChatRecord{}, ctx.Err()
		}
		id := providers.ClaudePromptID(object)
		at := str(object["timestamp"])
		if at == "" {
			at = str(att["timestamp"])
		}
		r := &boundedChatRecord{role: "attachment", raw: blocks,
			shared: providers.ChatItem{ID: id, At: at, Cwd: str(object["cwd"])}}
		for i, raw := range blocks {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			block, _ := raw.(map[string]any)
			switch str(block["type"]) {
			case "text":
				text := str(block["text"])
				if text != "" && providers.ChatUserTextWanted(text) {
					r.indices = append(r.indices, i)
				}
			case "image":
				if image, ok := providers.ChatClaudeImage(block); ok {
					blocks[i] = &image
					r.indices = append(r.indices, i)
				}
			}
		}
		return r, ctx.Err()
	}
	message, _ := object["message"].(map[string]any)
	blocks, array := message["content"].([]any)
	if !array {
		return &boundedChatRecord{single: boundedChatRecordItems(engine, object)}, ctx.Err()
	}
	id := str(object["uuid"])
	if id == "" {
		id = str(message["id"])
	}
	role := str(object["type"])
	r := &boundedChatRecord{role: role, raw: blocks,
		toolKey: claudeToolKey(object),
		shared:  providers.ChatItem{ID: id, At: str(object["timestamp"]), Cwd: str(object["cwd"])}}
	if !boundedClaudeEnvelopeWanted(role, object) {
		return &boundedChatRecord{}, ctx.Err()
	}
	// Only an unsplit tool_result owns the record's dispatch or edit receipt.
	// Keep just the envelope fields the provider reads, without retaining the
	// shared identity fields or cloning unrelated envelope values.
	if len(blocks) == 1 && obj(blocks[0])["type"] == "tool_result" {
		record := make(map[string]any, len(boundedClaudeEnvelopeKeys)+2)
		record["type"] = role
		for _, key := range boundedClaudeEnvelopeKeys {
			if value, ok := object[key]; ok {
				record[key] = value
			}
		}
		record["message"] = message
		r.record = record
	}
	for i, raw := range blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		block, _ := raw.(map[string]any)
		switch str(block["type"]) {
		case "text":
			text := str(block["text"])
			if text == "" || r.role == "user" && !providers.ChatUserTextWanted(text) && !providers.ChatClaudeLocalCommandWanted(text) {
				continue
			}
		case "image":
			if r.role != "user" {
				continue
			}
			image, ok := providers.ChatClaudeImage(block)
			if !ok {
				continue
			}
			blocks[i] = &image
		case "thinking":
			if str(block["thinking"]) == "" {
				continue
			}
		case "tool_use", "tool_result":
			// Tool input is JSON text. Results retain even empty output.
		default:
			continue
		}
		r.indices = append(r.indices, i)
	}
	return r, ctx.Err()
}

func (r *boundedChatRecord) count() int {
	if r.role == "" {
		return len(r.single)
	}
	return len(r.indices)
}

func (r *boundedChatRecord) item(ctx context.Context, f *os.File, engine string, offset int64, index int) (BoundedChatItem, error) {
	if err := ctx.Err(); err != nil {
		return BoundedChatItem{}, err
	}
	var item BoundedChatItem
	if r.role == "" {
		item = r.single[index]
	} else {
		if !r.prepared {
			r.nativeID = r.shared.ID
			if filepath.IsAbs(r.shared.Cwd) {
				r.shared.Cwd = filepath.Clean(r.shared.Cwd)
			} else {
				r.shared.Cwd = ""
			}
			// Native shared IDs are identifiers, not body text: keep a small
			// prefix plus the native block suffix. The cursor is lossless.
			for _, field := range []struct {
				name  string
				value *string
				limit int
			}{{"id", &r.shared.ID, 1024}, {"at", &r.shared.At, boundedChatStringBytes}, {"cwd", &r.shared.Cwd, boundedChatStringBytes}} {
				if err := ctx.Err(); err != nil {
					return BoundedChatItem{}, err
				}
				if value, cut := boundedChatString(*field.value, field.limit); cut {
					*field.value = value
					r.cut = append(r.cut, field.name)
				}
			}
			r.prepared = true
		}
		native := r.indices[index]
		var b boundedChatBlock
		var block map[string]any
		if r.raw != nil {
			block, _ = r.raw[native].(map[string]any)
			b.image, _ = r.raw[native].(*providers.ChatImage)
		} else {
			b = r.blocks[index]
		}
		if b.image != nil {
			item.ChatItem = providers.ChatItem{Type: "message", Role: "user", Images: []providers.ChatImage{*b.image}}
		} else {
			if r.record == nil {
				r.content = make([]any, 1)
				r.record = map[string]any{"type": r.role}
				if r.role == "attachment" {
					r.record["attachment"] = map[string]any{
						"type": "queued_command", "commandMode": "prompt",
						"origin": map[string]any{"kind": "human"}, "prompt": r.content,
					}
				} else {
					r.record["message"] = map[string]any{"content": r.content}
				}
			}
			if b.toolEnd != 0 {
				data := b.encoded
				if data == nil {
					var err error
					data, err = readChatSpan(ctx, f, offset+int64(b.toolStart), offset+int64(b.toolEnd))
					if err != nil {
						return BoundedChatItem{}, err
					}
				}
				if err := json.Unmarshal(data, &block); err != nil {
					return BoundedChatItem{}, err
				}
			} else if block == nil {
				if r.textBlock == nil {
					r.textBlock = map[string]any{}
				}
				clear(r.textBlock)
				kind := "text"
				if b.thinking {
					kind = "thinking"
				}
				r.textBlock["type"], r.textBlock[kind] = kind, b.text
				block = r.textBlock
			}
			if r.content != nil {
				r.content[0] = block
			}
			if projected := boundedChatRecordItems("claude", r.record); len(projected) > 0 {
				item = projected[0]
			}
		}
		if item.Type == "message" {
			item.key = messageKey{kind: item.Role, id: r.nativeID}
		} else if r.toolKey.call != "" {
			item.key = r.toolKey
		}
		item.ID = fmt.Sprintf("%s:%d", r.shared.ID, native)
		item.At = r.shared.At
		for _, field := range r.cut {
			if field != "cwd" || item.Type == "tool" || item.Type == "message" {
				item.TruncatedFields = append(item.TruncatedFields, field)
			}
		}
		item.Truncated = len(item.TruncatedFields) > 0
		if item.Type == "tool" || item.Type == "message" {
			item.Cwd = r.shared.Cwd
		}
	}
	item.ID = providers.ChatItemID(engine, item.ID, offset)
	item.Offset = offset
	return item, ctx.Err()
}

func boundedChatRecordItems(engine string, object map[string]any) []BoundedChatItem {
	sources := map[int]*chatReferenceSources{}
	items := providers.ChatPageRecord(engine, object, func(index int, text string) [][2]int {
		sources[index] = chatFileReferenceSources(text)
		return sources[index].spans
	})
	result := make([]BoundedChatItem, len(items))
	for i, item := range items {
		result[i] = BoundedChatItem{ChatItem: item, referenceSources: sources[i], key: chatKey(engine, object, item)}
	}
	return result
}

type chatContextReader struct {
	ctx context.Context
	io.Reader
}

func (r chatContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
