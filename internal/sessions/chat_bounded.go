package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// BoundedChatBytes includes the complete JSON envelope and Encoder's newline.
const BoundedChatBytes = 1 << 20

const boundedChatStringBytes = 64 << 10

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
	Truncated        bool                `json:"truncated,omitempty"`
	TruncatedFields  []string            `json:"truncatedFields,omitempty"`
	FileRefs         []ChatFileReference `json:"fileRefs,omitempty"`
	referenceSources *chatReferenceSources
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

// openBoundedTranscript keeps the legacy whole-record reader unchanged while
// making an unfinished native tail cancellable one chunk at a time.
func openBoundedTranscript(ctx context.Context, path string) (*os.File, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	size := info.Size()
	if size == 0 {
		return f, 0, nil
	}
	if err := ctx.Err(); err != nil {
		f.Close()
		return nil, 0, err
	}
	var last [1]byte
	if n, err := f.ReadAt(last[:], size-1); err != nil && !errors.Is(err, io.EOF) {
		f.Close()
		return nil, 0, err
	} else if n == 1 && last[0] == '\n' {
		return f, size, nil
	}
	bufPtr := boundedChunkPool.Get().(*[]byte)
	defer boundedChunkPool.Put(bufPtr)
	buf := *bufPtr
	for size > 0 {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, 0, err
		}
		n := min(int64(len(buf)), size)
		read, err := f.ReadAt(buf[:n], size-n)
		if err != nil && !errors.Is(err, io.EOF) {
			f.Close()
			return nil, 0, err
		}
		if i := bytes.LastIndexByte(buf[:read], '\n'); i >= 0 {
			return f, size - n + int64(i) + 1, nil
		}
		size -= n
	}
	return f, 0, nil
}

// ReadBoundedChatPage reads locally from a block cursor, retaining at most one
// native record and one response page. direction is before, after, or around;
// an absent cursor opens the tail. around starts at the named block (EOF opens
// the tail). The legacy readers and their size/whole-record contracts are intact.
func ReadBoundedChatPage(ctx context.Context, engine, path, raw, direction string, identity model.TerminalAgentIdentity) (BoundedChatPage, error) {
	return ReadBoundedChatPageWithLifecycle(ctx, engine, path, raw, direction, identity, ChatLifecycle{})
}

// ReadBoundedChatPageWithLifecycle is ReadBoundedChatPage with lifecycle fields
// populated before baseWire JSON sizing so the serialized response strictly
// stays within BoundedChatBytes.
func ReadBoundedChatPageWithLifecycle(ctx context.Context, engine, path, raw, direction string, identity model.TerminalAgentIdentity, lc ChatLifecycle) (BoundedChatPage, error) {
	if err := ctx.Err(); err != nil {
		return BoundedChatPage{}, err
	}
	f, size, err := openBoundedTranscript(ctx, path)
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
	reader := boundedChatReader{ctx: ctx, f: f, size: size, engine: engine, recordStart: -1}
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
			rawItem, err := blocks.item(ctx, start, i)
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
					return p.finish(items, forward, encodedBytes)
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
			return p.finish(items, forward, encodedBytes)
		}
		p = candidate
		encodedBytes = n
		if scanned >= pageScanBytes {
			break
		}
	}
	return p.finish(items, forward, encodedBytes)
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

func (p BoundedChatPage) finish(items []BoundedChatItem, forward bool, encodedBytes int) (BoundedChatPage, error) {
	if !forward {
		slices.Reverse(items)
	}
	// Deduplicate in transcript order after sizing, leaving native block
	// cursors and the scanned span intact in either direction.
	relays := map[string]bool{}
	n := 0
	for i := range items {
		item := &items[i]
		if item.IsPersonaRelay() && !slices.Contains(item.TruncatedFields, "id") {
			if relays[item.ID] {
				continue
			}
			relays[item.ID] = true
		}
		if n != i {
			items[n] = *item
		}
		n++
	}
	clear(items[n:])
	p.Items = items[:n]
	if encodedBytes > BoundedChatBytes {
		return BoundedChatPage{}, errChatIdentityTooLarge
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
		if field.name == "text" && item.referenceSources != nil {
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
// Decoding the record slices directly from the cached chunk when it fits, or
// falls back to ReadAt through a SectionReader so it doesn't disturb the
// boundary scan or read any other history into memory.
type boundedChatReader struct {
	ctx                    context.Context
	f                      *os.File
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

func (r *boundedChatReader) boundary(at int64, forward bool) (int64, error) {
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
	if r.used > 0 && start >= r.base && end <= r.base+int64(r.used) {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(r.buf[start-r.base:end-r.base], &object); err != nil {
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
	return projection, err
}

// Claude arrays can share a very large uuid/cwd/timestamp. Keep native block
// indices, not a vector of ChatItems with copied shared IDs. Only blocks visited
// by the current page are projected; the native JSON decoding remains O(record).
type boundedChatRecord struct {
	single     []BoundedChatItem
	record     map[string]any
	message    map[string]any
	attachment map[string]any
	blocks     []any
	indices    []int
	shared     providers.ChatItem
	cut        []string
	prepared   bool
}

func newBoundedChatRecord(ctx context.Context, engine string, object map[string]any) (*boundedChatRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if engine != "claude" || object["isMeta"] == true || providers.ClaudePeerOrigin(object) || providers.ClaudeAttachmentPeerOrigin(object) {
		return &boundedChatRecord{single: boundedChatRecordItems(engine, object)}, ctx.Err()
	}
	str := func(v any) string { s, _ := v.(string); return s }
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
		r := &boundedChatRecord{record: maps.Clone(object), attachment: maps.Clone(att), blocks: blocks,
			shared: providers.ChatItem{ID: id, At: at, Cwd: str(object["cwd"])}}
		r.record["uuid"], r.record["timestamp"], r.record["cwd"] = "", "", ""
		r.attachment["source_uuid"], r.attachment["delivery_id"], r.attachment["timestamp"], r.attachment["prompt"] = "", "", "", "bounded envelope probe"
		r.attachment["origin"] = map[string]any{"kind": "human"}
		r.record["attachment"] = r.attachment
		if len(providers.ChatRecord("claude", r.record)) == 0 {
			return &boundedChatRecord{}, ctx.Err()
		}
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
				if providers.ChatClaudeImageWanted(block) {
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
	r := &boundedChatRecord{record: maps.Clone(object), message: maps.Clone(message), blocks: blocks,
		shared: providers.ChatItem{ID: id, At: str(object["timestamp"]), Cwd: str(object["cwd"])}}
	// Shared metadata is never passed through the multi-block provider path.
	// A small envelope probe reuses the provider's sidechain/meta/role filters.
	r.record["uuid"], r.record["timestamp"], r.record["cwd"] = "", "", ""
	r.message["id"], r.message["content"] = "", "bounded envelope probe"
	r.record["message"] = r.message
	if len(providers.ChatRecord("claude", r.record)) == 0 {
		return &boundedChatRecord{}, ctx.Err()
	}
	for i, raw := range blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		block, _ := raw.(map[string]any)
		switch str(block["type"]) {
		case "text":
			text := str(block["text"])
			if text == "" {
				continue
			}
			if str(object["type"]) == "user" && !providers.ChatUserTextWanted(text) && !providers.ChatClaudeLocalCommandWanted(text) {
				continue
			}
		case "image":
			if str(object["type"]) != "user" || !providers.ChatClaudeImageWanted(block) {
				continue
			}
		case "thinking":
			if str(block["thinking"]) == "" {
				continue
			}
		case "tool_use", "tool_result":
			// Tool input is always JSON text; results retain even empty output.
		default:
			continue
		}
		r.indices = append(r.indices, i)
	}
	return r, ctx.Err()
}

func (r *boundedChatRecord) count() int {
	if r.record == nil {
		return len(r.single)
	}
	return len(r.indices)
}

func (r *boundedChatRecord) item(ctx context.Context, offset int64, index int) (BoundedChatItem, error) {
	if err := ctx.Err(); err != nil {
		return BoundedChatItem{}, err
	}
	var item BoundedChatItem
	if r.record == nil {
		item = r.single[index]
	} else {
		if !r.prepared {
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
		if r.attachment != nil {
			r.attachment["prompt"] = []any{r.blocks[native]}
		} else {
			r.message["content"] = []any{r.blocks[native]}
		}
		if projected := boundedChatRecordItems("claude", r.record); len(projected) > 0 {
			item = projected[0]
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
	item.ID = recordItemID(item.ID, offset)
	item.Offset = offset
	return item, ctx.Err()
}

func boundedChatRecordItems(engine string, object map[string]any) []BoundedChatItem {
	sources := map[int]*chatReferenceSources{}
	items := providers.ChatRecordWithSource(engine, object, func(index int, text string) [][2]int {
		sources[index] = chatFileReferenceSources(text)
		return sources[index].spans
	})
	result := make([]BoundedChatItem, len(items))
	for i, item := range items {
		result[i] = BoundedChatItem{ChatItem: item, referenceSources: sources[i]}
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
