package sessions

import (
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

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// BoundedChatBytes includes the complete JSON envelope and Encoder's newline.
const BoundedChatBytes = 1 << 20

const boundedChatStringBytes = 64 << 10

var errChatIdentityTooLarge = errors.New("原生会话身份超出聊天响应字节上限")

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

// BoundedChatPage uses block boundaries, unlike the legacy complete-record Page.
type BoundedChatPage struct {
	Bounded   bool                        `json:"bounded"`
	ByteLimit int                         `json:"byteLimit"`
	Identity  model.TerminalAgentIdentity `json:"identity"`
	Items     []BoundedChatItem           `json:"items"`
	Start     string                      `json:"start"`
	End       string                      `json:"end"`
	Size      int64                       `json:"size"`
	Older     bool                        `json:"older"`
	Newer     bool                        `json:"newer"`
	Skipped   int                         `json:"skipped"`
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
	buf := make([]byte, pageChunk)
	for size > 0 {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, 0, err
		}
		n := min(int64(len(buf)), size)
		if _, err := f.ReadAt(buf[:n], size-n); err != nil && !errors.Is(err, io.EOF) {
			f.Close()
			return nil, 0, err
		}
		if i := bytes.LastIndexByte(buf[:n], '\n'); i >= 0 {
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
	reader := boundedChatReader{ctx: ctx, f: f, size: size, engine: engine, buf: make([]byte, pageChunk), recordStart: -1}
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
	p := BoundedChatPage{Bounded: true, ByteLimit: BoundedChatBytes, Identity: identity, Items: []BoundedChatItem{}, Size: size}
	p.move(cursor, true)
	p.move(cursor, false)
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
				encoded, err := json.Marshal(item)
				if err != nil {
					return BoundedChatPage{}, err
				}
				n, err := candidate.encodedSize(itemBytes+len(encoded), len(items)+1)
				if err != nil {
					return BoundedChatPage{}, err
				}
				if n <= BoundedChatBytes {
					items = append(items, item)
					itemBytes += len(encoded)
					p, cursor = candidate, next
					break
				}
				if len(items) > 0 {
					return p.finish(items, forward)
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
		n, err := candidate.encodedSize(itemBytes, len(items))
		if err != nil {
			return BoundedChatPage{}, err
		}
		if n > BoundedChatBytes {
			if len(items) == 0 {
				return BoundedChatPage{}, errChatIdentityTooLarge
			}
			return p.finish(items, forward)
		}
		p = candidate
		if scanned >= pageScanBytes {
			break
		}
	}
	return p.finish(items, forward)
}

func (p *BoundedChatPage) move(c chatCursor, forward bool) {
	if forward {
		p.End, p.Newer = c.String(), c.offset < p.Size
	} else {
		p.Start, p.Older = c.String(), c != (chatCursor{})
	}
}

// Items is empty while collecting. Its encoded [] is replaced by the sum of
// each actual item encoding and its commas; envelope escaping is counted too.
func (p BoundedChatPage) encodedSize(itemBytes, count int) (int, error) {
	b, err := json.Marshal(p)
	return len(b) + 1 + itemBytes + max(0, count-1), err
}

func (p BoundedChatPage) finish(items []BoundedChatItem, forward bool) (BoundedChatPage, error) {
	if !forward {
		slices.Reverse(items)
	}
	p.Items = items
	encoded, err := json.Marshal(p)
	if err != nil {
		return BoundedChatPage{}, err
	}
	if len(encoded)+1 > BoundedChatBytes {
		return BoundedChatPage{}, errChatIdentityTooLarge
	}
	return p, nil
}

func boundedChatItem(raw BoundedChatItem, at chatCursor, cap int) BoundedChatItem {
	item := raw
	item.Cursor = at.String()
	item.TruncatedFields = slices.Clone(raw.TruncatedFields)
	if raw.referenceSources != nil {
		source := *raw.referenceSources
		source.spans = slices.Clone(source.spans)
		item.referenceSources = &source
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
	// References share the text field's encoded budget. Derive them again
	// after every cut: a hidden suffix or half a path must never become a card.
	for textCap := cap; ; textCap /= 2 {
		item.FileRefs = nil
		if item.Type == "message" {
			item.FileRefs = item.referenceSources.visible(item.Text, slices.Contains(item.TruncatedFields, "text"))
		}
		textJSON, _ := json.Marshal(item.Text)
		refBytes := 0
		if len(item.FileRefs) > 0 {
			refsJSON, _ := json.Marshal(item.FileRefs)
			refBytes = len(`,"fileRefs":`) + len(refsJSON)
		}
		if len(textJSON)+refBytes <= cap {
			break
		}
		if item.referenceSources != nil {
			item.Text, _, item.referenceSources.spans = boundedChatStringWithSpans(item.Text, textCap/2, item.referenceSources.spans)
		} else {
			item.Text, _ = boundedChatString(item.Text, textCap/2)
		}
		item.Truncated = true
		if !slices.Contains(item.TruncatedFields, "text") {
			item.TruncatedFields = append(item.TruncatedFields, "text")
		}
	}
	item.referenceSources = nil
	return item
}

// A single cached chunk finds adjacent JSONL boundaries in either direction.
// Decoding the record uses ReadAt through a SectionReader, so it doesn't disturb
// the boundary scan or read any other history into memory.
type boundedChatReader struct {
	ctx                    context.Context
	f                      *os.File
	size                   int64
	engine                 string
	buf                    []byte
	base                   int64
	used                   int
	recordStart, recordEnd int64
	projection             *boundedChatRecord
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
			r.base = pos
			if !forward {
				r.base = max(0, pos-int64(len(r.buf)))
			}
			n := min(int64(len(r.buf)), r.size-r.base)
			if !forward {
				n = pos - r.base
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
	head := make([]byte, min(end-start, pageHead))
	if _, err := r.f.ReadAt(head, start); err != nil {
		return nil, err
	}
	if !providers.ChatRecordWanted(r.engine, head) {
		return r.projection, nil
	}
	// Unlike pageRecord, this opt-in reader does not discard records over
	// maxRecord. It decodes one record, then bounds every outgoing field.
	decoder := json.NewDecoder(chatContextReader{r.ctx, io.NewSectionReader(r.f, start, end-start)})
	var object map[string]any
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
			if str(block["type"]) == "text" {
				text := str(block["text"])
				if text != "" && providers.ChatUserTextWanted(text) {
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
			if str(object["type"]) == "user" && !providers.ChatUserTextWanted(text) {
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
	if item.ID == "" || strings.HasPrefix(item.ID, ":") {
		item.ID = fmt.Sprintf("record:%d:%s", offset, item.ID)
	}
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
