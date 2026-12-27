package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// The read-only session page (sessions_ux S1/S9) reads a transcript in
// windows of whole records, newest first, so a 1.78 GB rollout opens as fast
// as a small one. Replay checks use a bounded native window around the page.

const (
	// PageMessages is the number of messages one page aims for.
	PageMessages = 40
	// pageSteps ends a page of mostly tool calls early.
	pageSteps = 300
	// pageScanBytes bounds the bytes one page reads, tool output included.
	pageScanBytes = 64 << 20
	// pageChunk is the backward read size.
	pageChunk = 256 << 10
	// pageHead is enough of a record to classify it without decoding.
	pageHead = 4096
	// maxChatImageRecord bounds a single chat record carrying embedded raster
	// base64 image blocks (up to 20 MiB raw ≈ 26.7 MiB base64 + JSON envelope).
	// Plain-text records keep the stricter maxRecord (8 MiB) ceiling.
	maxChatImageRecord = 28 << 20
)

// ErrBadCursor reports a page cursor that is not a record boundary.
var ErrBadCursor = errors.New("会话位置无效")

// ErrRecordTooLarge reports a single record exceeding the bounded read ceiling.
var ErrRecordTooLarge = errors.New("单条会话记录超过大小上限")

var (
	chatImageMarker      = []byte(`"image"`)
	chatInputImageMarker = []byte(`"input_image"`)
	chatDataImageMarker  = []byte(`data:image/`)
)

func hasEmbeddedImageMarker(b []byte) bool {
	return bytes.Contains(b, chatImageMarker) || bytes.Contains(b, chatInputImageMarker) || bytes.Contains(b, chatDataImageMarker)
}

// DecodeChatRecord decodes a JSONL record without passing a dominant,
// unescaped image string through encoding/json's scanner twice. Keep both
// quotes, validate the envelope normally and restore the exact field. The
// provider still validates the complete image. Other shapes decode as usual.
func DecodeChatRecord(line []byte) (map[string]any, error) {
	if img, _ := decodeImageEnvelope(line); img != nil {
		return img.record, nil
	}
	var o map[string]any
	err := json.Unmarshal(line, &o)
	return o, err
}

type chatImageEnvelope struct {
	record map[string]any
	// sessionRawJSON aliases the input. Match the exact Claude source
	// object, even with duplicate keys or unrelated images in this row.
	sourceStart *byte
	source      map[string]any
}

// Typed readers use the small envelope for metadata. The full object
// goes to the provider for the original image validation and projection.
func decodeImageEnvelope(line []byte) (*chatImageEnvelope, []byte) {
	if len(line) <= 2*pageChunk || len(line) > maxChatImageRecord {
		return nil, line
	}
	// An image larger than the rest of the record spans the midpoint.
	mid := len(line) / 2
	start := bytes.LastIndexByte(line[:mid], '"')
	end := bytes.IndexByte(line[mid:], '"')
	if start < 0 || end < 0 {
		return nil, line
	}
	end += mid
	body := line[start+1 : end]
	if len(line)-len(body) > pageChunk {
		return nil, line
	}
	prefix := line[:start]
	if !bytes.Contains(prefix, []byte(`"source"`)) && !bytes.Contains(prefix, []byte(`"image_url"`)) && !bytes.Contains(prefix, []byte(`\u`)) {
		return nil, line
	}
	for _, b := range body {
		if b < ' ' || b >= 0x80 || b == '\\' {
			return nil, line
		}
	}
	small := append(line[:start+1:start+1], line[end:]...)
	var record map[string]any
	if json.Unmarshal(small, &record) != nil {
		return nil, line
	}
	outer, key := "message", "data"
	if record["type"] == "response_item" {
		outer, key = "payload", "image_url"
	}
	blocks, _ := obj(record[outer])["content"].([]any)
	parent := chatFieldStart(small, navSkipSpace(small, 0), outer)
	pos := chatFieldStart(small, parent, "content") + 1
	for _, raw := range blocks {
		pos = navSkipSpace(small, pos)
		block := obj(raw)
		field := pos
		if outer == "message" {
			field = chatFieldStart(small, pos, "source")
			block = obj(block["source"])
		}
		if block[key] == "" && chatFieldStart(small, field, key) == start {
			block[key] = string(body)
			return &chatImageEnvelope{record, &small[field], block}, small
		}
		pos = chatValueEnd(small, pos) + 1
	}
	return nil, line
}

func chatRecordHasEmbeddedImage(items []providers.ChatItem) bool {
	for _, it := range items {
		for _, img := range it.Images {
			// Only validated raster payloads have a MIME type. A local
			// path does not account for a multi-megabyte record.
			if img.Type != "" {
				return true
			}
		}
	}
	return false
}

// fileHasEmbeddedImageMarker scans [start, end) in bounded 64 KiB chunks for
// embedded image markers so oversized plain-text records are skipped without
// allocating a multi-megabyte buffer.
func fileHasEmbeddedImageMarker(f *os.File, start, end int64, head []byte) (bool, error) {
	if hasEmbeddedImageMarker(head) {
		return true, nil
	}
	const (
		scanChunk = 64 << 10
		overlap   = 16
	)
	var buf [scanChunk + overlap]byte
	pos := start + int64(len(head))
	prev := min(len(head), overlap)
	copy(buf[:prev], head[len(head)-prev:])
	for pos < end {
		want := min(int64(scanChunk), end-pos)
		n, err := f.ReadAt(buf[prev:prev+int(want)], pos)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		if n == 0 {
			break
		}
		window := buf[:prev+n]
		if hasEmbeddedImageMarker(window) {
			return true, nil
		}
		keep := min(len(window), overlap)
		copy(buf[:keep], window[len(window)-keep:])
		prev = keep
		pos += int64(n)
	}
	return false, nil
}

// PageRecord is what one native record adds to the page.
type PageRecord struct {
	Offset  int64
	Entries []model.Entry
	Steps   []model.Entry
	Chat    []providers.ChatItem
	key     messageKey
}

// Page is a window [Start, End) of complete records, oldest first. Size is
// the end of the last complete record when the file was read; End < Size
// means newer records follow, Start > 0 that older ones exist.
type Page struct {
	Records []PageRecord
	Start   int64
	End     int64
	Size    int64
	// Stamp identifies the opened transcript for latest and incremental reads.
	// Its physical size can include an incomplete line beyond Size.
	Stamp providers.TranscriptStamp `json:"-"`
	// Skipped counts records too large to decode (over 8 MiB).
	Skipped int
	// SkippedEnd is the latest skipped record's byte end, or zero. A
	// readable prompt before it is not proven to be the latest prompt.
	SkippedEnd int64
	chat       bool
	nav        bool
	navRole    string
	navSearch  bool
	scanLimit  int64
}

// Entries flattens the records selected by the page reader. A single
// native record may contain multiple identical, independently visible blocks.
func (p Page) Entries() (entries, steps []model.Entry) {
	for _, r := range p.Records {
		entries = append(entries, r.Entries...)
		steps = append(steps, r.Steps...)
	}
	return entries, steps
}

// Resolve identities only after the physical page boundaries are fixed.
func (p *Page) resolveReplays(ctx context.Context, f *os.File, engine string, preserve int64) error {
	keys := pageKeys{}
	for _, r := range p.Records {
		if r.key.kind != "" {
			keys[r.Offset] = r.key
		}
	}
	if err := keys.resolvePage(ctx, f, replayWindow{p.Stamp, engine, p.chat, p.Size, preserve}); err != nil {
		return err
	}
	p.filterReplays(keys)
	return checkSnapshot(f, p.Stamp)
}

func (p *Page) filterReplays(replays pageKeys) {
	out := p.Records[:0]
	for _, rec := range p.Records {
		if key, replayed := replays[rec.Offset]; replayed {
			if key.call != "" {
				continue
			}
			// A text replay does not consume independent tool blocks.
			rec.Entries = nil
			rec.Chat = slices.DeleteFunc(rec.Chat, func(it providers.ChatItem) bool {
				return it.Type == "message" || it.IsPersonaRelay() || key.kind == "notice"
			})
			if len(rec.Chat)+len(rec.Steps) == 0 {
				continue
			}
		}
		rec.key = messageKey{}
		out = append(out, rec)
	}
	clear(p.Records[len(out):])
	p.Records = out
}

// ReadPage reads the page that ends at before (0: the end of the file),
// going back until about messages messages were found.
func ReadPage(ctx context.Context, engine, path string, before int64, messages int) (Page, error) {
	return Session{Engine: engine, Transcript: path}.ReadPage(ctx, before, messages)
}

func (s Session) ReadPage(ctx context.Context, before int64, messages int) (Page, error) {
	return s.readPage(ctx, before, messages, false, pageScanBytes)
}

// ReadChatPage reuses the complete-record pagination with rich native blocks.
// It keeps the legacy pageSteps window size so existing unbounded chat clients
// keep their page boundary contract while bounded/around paths pass narrower limits.
func ReadChatPage(ctx context.Context, engine, path string, before int64) (Page, error) {
	return readPageBudget(ctx, engine, path, before, pageSteps, true, pageScanBytes)
}

func readPageBudget(ctx context.Context, engine, path string, before int64, messages int, chat bool, budget int64) (Page, error) {
	return Session{Engine: engine, Transcript: path}.readPage(ctx, before, messages, chat, budget)
}

func (s Session) readPage(ctx context.Context, before int64, messages int, chat bool, budget int64) (Page, error) {
	f, stamp, size, err := s.openTranscript(ctx)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	engine := s.Engine
	if before == 0 {
		before = size
	}
	if err := checkCursor(f, before, size); err != nil {
		return Page{}, err
	}
	p := Page{Start: before, End: before, Size: size, Stamp: stamp, chat: chat, scanLimit: budget}
	if err := readBackward(ctx, f, engine, &p, messages); err != nil {
		return Page{}, err
	}
	if err := p.resolveReplays(ctx, f, engine, -1); err != nil {
		return Page{}, err
	}
	return p, nil
}

// ReadPageAfter reads the page that starts at after, going forward.
func ReadPageAfter(ctx context.Context, engine, path string, after int64, messages int) (Page, error) {
	return Session{Engine: engine, Transcript: path}.ReadPageAfter(ctx, after, messages)
}

func (s Session) ReadPageAfter(ctx context.Context, after int64, messages int) (Page, error) {
	return s.readPageAfter(ctx, after, messages, false, pageScanBytes)
}

func ReadChatPageAfter(ctx context.Context, engine, path string, after int64) (Page, error) {
	return readPageAfterBudget(ctx, engine, path, after, pageSteps, true, pageScanBytes)
}

func readPageAfterBudget(ctx context.Context, engine, path string, after int64, messages int, chat bool, budget int64) (Page, error) {
	return Session{Engine: engine, Transcript: path}.readPageAfter(ctx, after, messages, chat, budget)
}

func (s Session) readPageAfter(ctx context.Context, after int64, messages int, chat bool, budget int64) (Page, error) {
	f, stamp, size, err := s.openTranscript(ctx)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	engine := s.Engine
	if err := checkCursor(f, after, size); err != nil {
		return Page{}, err
	}
	p := Page{Start: after, End: after, Size: size, Stamp: stamp, chat: chat, scanLimit: budget}
	if err := readForward(ctx, f, engine, &p, messages); err != nil {
		return Page{}, err
	}
	if err := p.resolveReplays(ctx, f, engine, -1); err != nil {
		return Page{}, err
	}
	return p, nil
}

// ReadPageAround reads a page around the record at offset (a full-text hit):
// a few messages before it and a page after it, so the hit is near the top.
func ReadPageAround(ctx context.Context, engine, path string, offset int64) (Page, error) {
	return Session{Engine: engine, Transcript: path}.ReadPageAround(ctx, offset)
}

func (s Session) ReadPageAround(ctx context.Context, offset int64) (Page, error) {
	return s.readPageAround(ctx, offset, false)
}

func ReadChatPageAround(ctx context.Context, engine, path string, offset int64) (Page, error) {
	return Session{Engine: engine, Transcript: path}.readPageAround(ctx, offset, true)
}

func (s Session) readPageAround(ctx context.Context, offset int64, chat bool) (Page, error) {
	f, stamp, size, err := s.openTranscript(ctx)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	engine := s.Engine
	if err := checkCursor(f, offset, size); err != nil {
		return Page{}, err
	}
	before := Page{Start: offset, End: offset, Size: size, Stamp: stamp, chat: chat, scanLimit: pageScanBytes}
	if err := readBackward(ctx, f, engine, &before, 6); err != nil {
		return Page{}, err
	}
	after := Page{Start: offset, End: offset, Size: size, chat: chat, scanLimit: pageScanBytes}
	if err := readForward(ctx, f, engine, &after, PageMessages); err != nil {
		return Page{}, err
	}
	// A search can land on a valid JSON object at physical EOF. Only the
	// explicit jump reads it. Live cursors still wait for the newline, so
	// End/Size stay on the last newline boundary: once the writer adds the
	// newline, End remains a valid cursor for ReadPageAfter.
	if offset == size && stamp.Size > size && stamp.Size-size <= maxSearchLine {
		line, err := readChatSpan(ctx, f, size, stamp.Size)
		if err != nil {
			return Page{}, err
		}
		if rec, ok, err := decodePageRecord(engine, size, line, &after); err != nil {
			return Page{}, err
		} else if ok {
			after.Records = append(after.Records, rec)
		}
	}
	before.Records = append(before.Records, after.Records...)
	before.End = after.End
	before.Size = after.Size
	before.Skipped += after.Skipped
	before.SkippedEnd = max(before.SkippedEnd, after.SkippedEnd)
	if err := before.resolveReplays(ctx, f, engine, offset); err != nil {
		return Page{}, err
	}
	return before, nil
}

func openTranscript(path string) (*os.File, int64, error) {
	f, _, size, err := openTranscriptContext(context.Background(), path)
	return f, size, err
}

// Every page and navigation cursor ends at a complete line. Scan an
// unfinished tail in cancellable chunks, using the opened file's stamp.
func openTranscriptContext(ctx context.Context, path string) (*os.File, providers.TranscriptStamp, int64, error) {
	return Session{Transcript: path}.openTranscript(ctx)
}

// A live transcript can grow during a read. A replacement, truncation or
// same-size edit invalidates the offsets captured at open.
func checkSnapshot(f *os.File, before providers.TranscriptStamp) error {
	info, err := os.Stat(f.Name())
	if err != nil {
		return err
	}
	after := providers.StampTranscript(info)
	if after != before && (after.Identity != before.Identity || after.Size <= before.Size) {
		return ErrSourceChanged
	}
	return nil
}

// Recheck the path: a rename can leave an open descriptor readable.
func (s Session) checkSource(f *os.File) error {
	if s.record.stamp == (providers.TranscriptStamp{}) {
		return nil
	}
	info, err := os.Stat(s.Transcript)
	if err != nil {
		return err
	}
	return s.CheckRecord(f, info)
}

// CheckRecord ties a read to the file in the published index. A live CLI
// can append while a page is open. Reuse the index's bounded samples.
func (s Session) CheckRecord(f *os.File, info os.FileInfo) error {
	stamp := providers.StampTranscript(info)
	if s.record.stamp == (providers.TranscriptStamp{}) || stamp == s.record.stamp {
		return nil
	}
	// A full handoff has already closed its descriptor. Only growth on
	// that same file needs a second look at the prefix.
	if stamp.Identity != s.record.stamp.Identity || stamp.Size <= s.record.stamp.Size {
		return ErrSourceChanged
	}
	if f == nil {
		var err error
		f, err = os.Open(s.Transcript)
		if err != nil {
			return err
		}
		defer f.Close()
		current, err := f.Stat()
		if err != nil {
			return err
		}
		if !os.SameFile(current, info) {
			return ErrSourceChanged
		}
	}
	head, err := s.record.appendedHead(f, stamp)
	if err != nil {
		return err
	}
	if head == "" {
		return ErrSourceChanged
	}
	return nil
}

func (s Session) openRecord(ctx context.Context) (*os.File, providers.TranscriptStamp, error) {
	var stamp providers.TranscriptStamp
	if err := ctx.Err(); err != nil {
		return nil, stamp, err
	}
	f, info, err := providers.OpenChangedTranscript(s.Transcript, stamp)
	if err != nil {
		return nil, stamp, err
	}
	if err := s.CheckRecord(f, info); err != nil {
		f.Close()
		return nil, stamp, err
	}
	return f, providers.StampTranscript(info), nil
}

func (s Session) openTranscript(ctx context.Context) (*os.File, providers.TranscriptStamp, int64, error) {
	f, stamp, err := s.openRecord(ctx)
	if err != nil {
		return nil, stamp, 0, err
	}
	size := stamp.Size
	if size == 0 {
		return f, stamp, 0, nil
	}
	var last [1]byte
	if _, err := f.ReadAt(last[:], size-1); err != nil {
		f.Close()
		return nil, stamp, 0, err
	}
	if last[0] == '\n' {
		return f, stamp, size, nil
	}
	buf := boundedChunkPool.Get().(*[]byte)
	defer boundedChunkPool.Put(buf)
	for pos := size - 1; pos > 0; {
		if err := ctx.Err(); err != nil {
			f.Close()
			return nil, stamp, 0, err
		}
		chunk := (*buf)[:min(pos, pageChunk)]
		pos -= int64(len(chunk))
		if _, err := f.ReadAt(chunk, pos); err != nil {
			f.Close()
			return nil, stamp, 0, err
		}
		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return f, stamp, pos + int64(i) + 1, nil
		}
	}
	return f, stamp, 0, nil
}

// CheckCursor verifies that offset is a valid record boundary (or EOF) of path.
func CheckCursor(path string, offset int64) error {
	f, size, err := openTranscript(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return checkCursor(f, offset, size)
}

// ReadRecordAt verifies that offset is a valid record start boundary in path
// and reads only that single JSONL line, bounded to maxBytes. A path can
// switch targets and back during a read, so return the opened file's version.
func ReadRecordAt(ctx context.Context, path string, offset int64, maxBytes int64) ([]byte, providers.TranscriptStamp, error) {
	f, stamp, size, err := openTranscriptContext(ctx, path)
	if err != nil {
		return nil, stamp, err
	}
	defer f.Close()
	line, err := readRecordLine(ctx, f, size, offset, maxBytes)
	return line, stamp, err
}

func readRecordLine(ctx context.Context, f *os.File, size, offset, maxBytes int64) ([]byte, error) {
	if err := checkCursor(f, offset, size); err != nil {
		return nil, err
	}
	if offset >= size {
		return nil, ErrBadCursor
	}
	if maxBytes <= 0 {
		maxBytes = maxChatImageRecord
	}
	// Find the end before allocating a large image record. Small records
	// are already entirely in the boundary reader's buffer.
	if size-offset > maxBytes {
		size = offset + maxBytes + 1
	}
	r := boundedChatReader{ctx: ctx, f: f, size: size, recordStart: -1}
	defer r.release()
	end, err := r.boundary(offset, true)
	if err != nil {
		return nil, err
	}
	if end-offset > maxBytes {
		return nil, ErrRecordTooLarge
	}
	if offset == r.base {
		if r.buf[end-offset-1] != '\n' {
			return nil, ErrBadCursor
		}
		return bytes.Clone(r.buf[:end-offset]), nil
	}
	line, err := readChatSpan(ctx, f, offset, end)
	if err != nil {
		return nil, err
	}
	// A concurrent rewrite may have moved the boundary between the two reads.
	if bytes.IndexByte(line, '\n') != len(line)-1 {
		return nil, ErrBadCursor
	}
	return line, nil
}

// checkCursor accepts 0, the end, or an offset right after a newline: a
// client cursor must never make the page decode half a record.
func checkCursor(f *os.File, at, size int64) error {
	if at < 0 || at > size {
		return ErrBadCursor
	}
	if at == 0 || at == size {
		return nil
	}
	var b [1]byte
	if _, err := f.ReadAt(b[:], at-1); err != nil || b[0] != '\n' {
		return ErrBadCursor
	}
	return nil
}

func recordWanted(engine string, p *Page, head []byte) bool {
	if p.nav {
		return navRecordWanted(engine, p.navRole, head)
	}
	if p.chat {
		return providers.ChatRecordWanted(engine, head)
	}
	return providers.SessionRecordWanted(engine, head)
}

func decodePageRecord(engine string, start int64, line []byte, p *Page) (PageRecord, bool, error) {
	if p.nav && len(line) <= maxRecord {
		return decodeNavPageRecord(engine, p.navRole, start, line, p.navSearch)
	}
	o, err := DecodeChatRecord(line)
	if p.chat {
		var items []providers.ChatItem
		if err == nil {
			items = providers.ChatRecord(engine, o)
		}
		// Oversized lines must carry a validated image. A marker in
		// plain text is insufficient, including during navigation.
		if len(line) > maxRecord && !chatRecordHasEmbeddedImage(items) {
			p.skipRecord(start + int64(len(line)))
			return PageRecord{}, false, nil
		}
		if p.nav {
			items = filterNavMessages(items)
		}
		if len(items) == 0 {
			return PageRecord{}, false, nil
		}
		rec := PageRecord{Offset: start, Chat: items}
		for i := range items {
			if rec.key.id == "" {
				rec.key = chatKey(engine, o, items[i])
			}
			items[i].ID = providers.ChatItemID(engine, items[i].ID, start)
			items[i].Offset = start
		}
		return rec, true, nil
	}
	if err != nil {
		return PageRecord{}, false, nil
	}
	entries, steps := providers.SessionRecord(engine, o)
	if len(entries) == 0 && len(steps) == 0 {
		return PageRecord{}, false, nil
	}
	for i := range entries {
		entries[i].Images = nil // image data stays in the transcript
		if entries[i].Origin == model.EntryPersonaRelay {
			entries[i].NativeID = providers.ChatItemID(engine, entries[i].NativeID, start)
		}
	}
	rec := PageRecord{Offset: start, Entries: entries, Steps: steps, key: historyKey(engine, o, entries, steps)}
	return rec, true, nil
}

func (p *Page) skipRecord(end int64) {
	p.Skipped++
	p.SkippedEnd = max(p.SkippedEnd, end)
}

// pageRecordBytes classifies and decodes one complete record already in memory.
func pageRecordBytes(engine string, start int64, line []byte, p *Page) (PageRecord, bool, error) {
	n := int64(len(line))
	if n <= 0 {
		return PageRecord{}, false, nil
	}
	if line[len(line)-1] != '\n' {
		return PageRecord{}, false, io.ErrUnexpectedEOF
	}
	head := line[:min(len(line), pageHead)]
	if !recordWanted(engine, p, head) {
		return PageRecord{}, false, nil
	}
	if n > maxRecord && (!p.chat || n > maxChatImageRecord || !hasEmbeddedImageMarker(line)) {
		p.skipRecord(start + n)
		return PageRecord{}, false, nil
	}
	return decodePageRecord(engine, start, line, p)
}

// pageRecord classifies and decodes the record [start, end). It reads the head
// first, so tool output is never read in full.
func pageRecord(f *os.File, engine string, start, end int64, p *Page) (PageRecord, bool, error) {
	n := end - start
	if n <= 0 {
		return PageRecord{}, false, nil
	}
	var headBuf [pageHead]byte
	head := headBuf[:min(n, pageHead)]
	read, err := f.ReadAt(head, start)
	if err != nil {
		return PageRecord{}, false, err
	}
	head = head[:read]
	if int64(len(head)) == n {
		return pageRecordBytes(engine, start, head, p)
	}
	wanted := recordWanted(engine, p, head)
	oversized := n > maxRecord
	if wanted && oversized && p.chat && n <= maxChatImageRecord {
		hasImg, err := fileHasEmbeddedImageMarker(f, start, end, head)
		if err != nil {
			return PageRecord{}, false, err
		}
		if hasImg {
			oversized = false
		}
	}
	if !wanted || oversized {
		// Even an undecoded tool/oversized record must still end at a real LF.
		var tail [1]byte
		if _, err := f.ReadAt(tail[:], end-1); err != nil {
			return PageRecord{}, false, err
		}
		if tail[0] != '\n' {
			return PageRecord{}, false, io.ErrUnexpectedEOF
		}
		if !wanted {
			return PageRecord{}, false, nil
		}
		p.skipRecord(end)
		return PageRecord{}, false, nil
	}
	line := make([]byte, n)
	copy(line, head)
	if _, err := f.ReadAt(line[len(head):], start+int64(len(head))); err != nil {
		return PageRecord{}, false, err
	}
	if line[len(line)-1] != '\n' {
		return PageRecord{}, false, io.ErrUnexpectedEOF
	}
	return decodePageRecord(engine, start, line, p)
}

func (r *PageRecord) counts() (messages, steps int) {
	if len(r.Chat) > 0 {
		for _, it := range r.Chat {
			if it.Type == "message" {
				messages++
			}
		}
		return messages, len(r.Chat)
	}
	// Charge Persona controls to the auxiliary budget so a leading Stop
	// or relay leaves room for the first prompt in session details.
	if len(r.Entries) == 1 && (r.Entries[0].Origin == model.EntryPersonaRelay || r.Entries[0].Origin == model.EntryPersonaStop) {
		return 0, 1
	}
	return len(r.Entries), len(r.Steps)
}

func pageFull(found, steps, messages int, scanned, budget int64) bool {
	return found >= messages || steps >= pageSteps || scanned >= budget
}

// readBackward walks the record boundaries back from p.Start. The scan
// budget counts bytes read, so one huge tool output ends a page early; a page
// always moves past at least one record boundary, so paging makes progress.
func readBackward(ctx context.Context, f *os.File, engine string, p *Page, messages int) error {
	return readBackwardBuf(ctx, f, engine, p, messages, nil)
}

func readBackwardBuf(ctx context.Context, f *os.File, engine string, p *Page, messages int, buf []byte) error {
	var rev []PageRecord
	found, steps := 0, 0
	end := p.Start // the record being looked for ends here
	pos := p.Start // unread tail ends here; first chunk includes the final LF
	if pos <= 0 {
		return nil
	}
	full := func() bool { return end < p.Start && pageFull(found, steps, messages, p.End-end, p.scanLimit) }
	var chunkLo int64
	var fullChunk []byte
	take := func(start int64) error {
		var r PageRecord
		var ok bool
		var err error
		if start >= chunkLo && end <= chunkLo+int64(len(fullChunk)) {
			r, ok, err = pageRecordBytes(engine, start, fullChunk[start-chunkLo:end-chunkLo], p)
		} else {
			r, ok, err = pageRecord(f, engine, start, end, p)
		}
		if err != nil {
			return err
		}
		if ok {
			rev = append(rev, r)
			m, s := r.counts()
			found += m
			steps += s
		}
		end = start
		return nil
	}
	wantBuf := min(pos, pageChunk)
	if int64(len(buf)) < wantBuf {
		buf = make([]byte, wantBuf)
	} else {
		buf = buf[:wantBuf]
	}
	for end > 0 && !full() {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := int64(len(buf))
		// Do not repeatedly prefetch a whole chunk when navigation has only
		// a small budget left. A record crossing the budget is still finished.
		if remaining := p.scanLimit - (p.End - pos) + 1; remaining > 0 {
			if pos == p.Start {
				remaining++
			}
			n = min(n, remaining)
		}
		lo := max(pos-n, 0)
		fullChunk = buf[:pos-lo]
		read, err := f.ReadAt(fullChunk, lo)
		if err != nil {
			return err
		}
		fullChunk = fullChunk[:read]
		chunkLo = lo
		search := fullChunk
		if pos == p.Start && len(search) > 0 {
			search = search[:len(search)-1]
		}
		pos = lo
		for !full() {
			i := bytes.LastIndexByte(search, '\n')
			if i < 0 {
				break
			}
			if err := take(lo + int64(i) + 1); err != nil {
				return err
			}
			search = search[:i]
		}
		if lo == 0 && !full() {
			if err := take(0); err != nil { // the first record has no newline before it
				return err
			}
		}
	}
	p.Start = end
	for i := len(rev) - 1; i >= 0; i-- {
		p.Records = append(p.Records, rev[i])
	}
	return nil
}

// readRecordLength keeps the terminal error across buffer-sized fragments.
// An EOF can carry bytes from an incomplete record; only nil confirms its LF.
func readRecordLength(r *bufio.Reader) (int64, error) {
	var n int64
	for {
		chunk, err := r.ReadSlice('\n')
		n += int64(len(chunk))
		if !errors.Is(err, bufio.ErrBufferFull) {
			return n, err
		}
	}
}

// readForward walks the records from p.End on.
func readForward(ctx context.Context, f *os.File, engine string, p *Page, messages int) error {
	return readForwardReader(ctx, f, engine, p, messages, nil)
}

func readForwardReader(ctx context.Context, f *os.File, engine string, p *Page, messages int, r *bufio.Reader) error {
	found, steps := 0, 0
	if p.End >= p.Size || pageFull(found, steps, messages, p.End-p.Start, p.scanLimit) {
		return nil
	}
	if r == nil {
		if _, err := f.Seek(p.End, io.SeekStart); err != nil {
			return err
		}
		r = bufio.NewReaderSize(f, int(min(p.Size-p.End, pageChunk)))
	}
	for p.End < p.Size && !pageFull(found, steps, messages, p.End-p.Start, p.scanLimit) {
		if err := ctx.Err(); err != nil {
			return err
		}
		first, err := r.ReadSlice('\n')
		var rec PageRecord
		var ok bool
		var n int64
		if err == nil {
			n = int64(len(first))
			if n == 0 || p.End+n > p.Size {
				break
			}
			rec, ok, err = pageRecordBytes(engine, p.End, first, p)
			if err != nil {
				return err
			}
		} else if errors.Is(err, bufio.ErrBufferFull) {
			rest, restErr := readRecordLength(r)
			n = int64(len(first)) + rest
			if errors.Is(restErr, io.EOF) {
				// A truncated or still-incomplete tail is outside the complete page.
				p.Size = p.End
				return nil
			}
			if restErr != nil {
				return restErr
			}
			if n == 0 || p.End+n > p.Size {
				break
			}
			rec, ok, err = pageRecord(f, engine, p.End, p.End+n, p)
			if err != nil {
				return err
			}
		} else if errors.Is(err, io.EOF) {
			// A truncated or still-incomplete tail is outside the complete page.
			p.Size = p.End
			return nil
		} else {
			return err
		}
		if ok {
			p.Records = append(p.Records, rec)
			m, s := rec.counts()
			found += m
			steps += s
		}
		p.End += n
	}
	return nil
}
