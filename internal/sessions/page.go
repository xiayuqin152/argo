package sessions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// The read-only session page (sessions_ux S1/S9) reads a transcript in
// windows of whole records, newest first, so a 1.78 GB rollout opens as fast
// as a small one: nothing before the window is read.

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
)

// ErrBadCursor reports a page cursor that is not a record boundary.
var ErrBadCursor = errors.New("会话位置无效")

// PageRecord is what one native record adds to the page.
type PageRecord struct {
	Offset  int64
	Entries []model.Entry
	Steps   []model.Entry
	Chat    []providers.ChatItem
}

// Page is a window [Start, End) of complete records, oldest first. Size is
// the end of the last complete record when the file was read; End < Size
// means newer records follow, Start > 0 that older ones exist.
type Page struct {
	Records []PageRecord
	Start   int64
	End     int64
	Size    int64
	// Skipped counts records too large to decode (over 8 MiB).
	Skipped int
	// SkippedEnd is the latest skipped record's byte end, or zero. A
	// readable prompt before it is not proven to be the latest prompt.
	SkippedEnd int64
	chat       bool
	scanLimit  int64
}

// Entries flattens the page's messages and steps, dropping a message the
// CLI recorded twice under the same native id.
func (p Page) Entries() (entries, steps []model.Entry) {
	seen := map[string]bool{}
	seenUserRecord := map[string]bool{}
	for _, r := range p.Records {
		var recordUserIDs []string
		for _, e := range r.Entries {
			if e.NativeID != "" {
				if e.Role == "user" {
					if seenUserRecord[e.NativeID] {
						continue
					}
					recordUserIDs = append(recordUserIDs, e.NativeID)
				}
				key := e.Role + "\x00" + e.NativeID + "\x00" + e.Text
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			entries = append(entries, e)
		}
		for _, id := range recordUserIDs {
			seenUserRecord[id] = true
		}
		steps = append(steps, r.Steps...)
	}
	return entries, steps
}

func (p *Page) dedupChatUserPrompts() {
	if !p.chat || len(p.Records) < 2 {
		return
	}
	seen := map[string]bool{}
	out := p.Records[:0]
	for _, rec := range p.Records {
		var recordIDs []string
		kept := rec.Chat[:0]
		for _, it := range rec.Chat {
			if base := chatUserPromptBaseID(it); base != "" {
				if seen[base] {
					continue
				}
				recordIDs = append(recordIDs, base)
			}
			kept = append(kept, it)
		}
		for _, base := range recordIDs {
			seen[base] = true
		}
		if len(kept) > 0 {
			rec.Chat = kept
			out = append(out, rec)
		}
	}
	p.Records = out
}

func chatUserPromptBaseID(it providers.ChatItem) string {
	if it.Type != "message" || it.Role != "user" || it.ID == "" || strings.HasPrefix(it.ID, "record:") {
		return ""
	}
	base, _, _ := strings.Cut(it.ID, ":")
	return base
}

// ReadPage reads the page that ends at before (0: the end of the file),
// going back until about messages messages were found.
func ReadPage(ctx context.Context, engine, path string, before int64, messages int) (Page, error) {
	return readPage(ctx, engine, path, before, messages, false)
}

// ReadChatPage reuses the complete-record pagination with rich native blocks.
func ReadChatPage(ctx context.Context, engine, path string, before int64) (Page, error) {
	return readPage(ctx, engine, path, before, PageMessages, true)
}
func readPage(ctx context.Context, engine, path string, before int64, messages int, chat bool) (Page, error) {
	return readPageBudget(ctx, engine, path, before, messages, chat, pageScanBytes)
}
func readPageBudget(ctx context.Context, engine, path string, before int64, messages int, chat bool, budget int64) (Page, error) {
	f, size, err := openTranscript(path)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	if before == 0 {
		before = size
	}
	if err := checkCursor(f, before, size); err != nil {
		return Page{}, err
	}
	p := Page{Start: before, End: before, Size: size, chat: chat, scanLimit: budget}
	if err := readBackward(ctx, f, engine, &p, messages); err != nil {
		return Page{}, err
	}
	p.dedupChatUserPrompts()
	return p, nil
}

// ReadPageAfter reads the page that starts at after, going forward.
func ReadPageAfter(ctx context.Context, engine, path string, after int64, messages int) (Page, error) {
	return readPageAfter(ctx, engine, path, after, messages, false)
}
func ReadChatPageAfter(ctx context.Context, engine, path string, after int64) (Page, error) {
	return readPageAfter(ctx, engine, path, after, PageMessages, true)
}
func readPageAfter(ctx context.Context, engine, path string, after int64, messages int, chat bool) (Page, error) {
	return readPageAfterBudget(ctx, engine, path, after, messages, chat, pageScanBytes)
}
func readPageAfterBudget(ctx context.Context, engine, path string, after int64, messages int, chat bool, budget int64) (Page, error) {
	f, size, err := openTranscript(path)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	if err := checkCursor(f, after, size); err != nil {
		return Page{}, err
	}
	p := Page{Start: after, End: after, Size: size, chat: chat, scanLimit: budget}
	if err := readForward(ctx, f, engine, &p, messages); err != nil {
		return Page{}, err
	}
	p.dedupChatUserPrompts()
	return p, nil
}

// ReadPageAround reads a page around the record at offset (a full-text hit):
// a few messages before it and a page after it, so the hit is near the top.
func ReadPageAround(ctx context.Context, engine, path string, offset int64) (Page, error) {
	return readPageAround(ctx, engine, path, offset, false)
}

func ReadChatPageAround(ctx context.Context, engine, path string, offset int64) (Page, error) {
	return readPageAround(ctx, engine, path, offset, true)
}

func readPageAround(ctx context.Context, engine, path string, offset int64, chat bool) (Page, error) {
	// Zero names the first record here; backward paging uses zero for EOF.
	if offset == 0 {
		return readPageAfter(ctx, engine, path, 0, PageMessages, chat)
	}
	before, err := readPage(ctx, engine, path, offset, 6, chat)
	if err != nil {
		return Page{}, err
	}
	if offset == before.Size {
		return before, nil
	}
	after, err := readPageAfter(ctx, engine, path, offset, PageMessages, chat)
	if err != nil {
		return Page{}, err
	}
	before.Records = append(before.Records, after.Records...)
	before.End = after.End
	before.Skipped += after.Skipped
	before.SkippedEnd = max(before.SkippedEnd, after.SkippedEnd)
	before.dedupChatUserPrompts()
	return before, nil
}

// openTranscript opens the file and returns the end of its last complete
// record: a record the CLI is still writing is not part of any page.
func openTranscript(path string) (*os.File, int64, error) {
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
		n := int64(len(buf))
		if n > size {
			n = size
		}
		read, err := f.ReadAt(buf[:n], size-n)
		if err != nil {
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

// checkCursor accepts 0, the end, or an offset right after a newline: a
// client cursor must never make the page decode half a record.
func checkCursor(f *os.File, at, size int64) error {
	if at < 0 || at > size {
		return ErrBadCursor
	}
	if at == 0 || at == size {
		return nil
	}
	b := make([]byte, 1)
	if _, err := f.ReadAt(b, at-1); err != nil || b[0] != '\n' {
		return ErrBadCursor
	}
	return nil
}

// pageRecord classifies and decodes the record [start, end). It reads the head
// first, so tool output is never read in full.
func pageRecord(f *os.File, engine string, start, end int64, p *Page) (PageRecord, bool, error) {
	n := end - start
	if n <= 0 {
		return PageRecord{}, false, nil
	}
	head := make([]byte, min(n, pageHead))
	read, err := f.ReadAt(head, start)
	if err != nil {
		return PageRecord{}, false, err
	}
	head = head[:read]
	last := head[len(head)-1]
	if int64(len(head)) < n {
		// Even an undecoded tool/oversized record must still end at a real LF.
		var tail [1]byte
		read, err := f.ReadAt(tail[:], end-1)
		if err != nil {
			return PageRecord{}, false, err
		}
		last = tail[read-1]
	}
	if last != '\n' {
		return PageRecord{}, false, io.ErrUnexpectedEOF
	}
	if (!p.chat && !providers.SessionRecordWanted(engine, head)) || (p.chat && !providers.ChatRecordWanted(engine, head)) {
		return PageRecord{}, false, nil
	}
	if n > maxRecord {
		p.Skipped++
		p.SkippedEnd = max(p.SkippedEnd, end)
		return PageRecord{}, false, nil
	}
	line := head
	if int64(len(head)) < n {
		line = make([]byte, n)
		read, err := f.ReadAt(line, start)
		if err != nil {
			return PageRecord{}, false, err
		}
		line = line[:read]
		if line[len(line)-1] != '\n' {
			return PageRecord{}, false, io.ErrUnexpectedEOF
		}
	}
	var o map[string]any
	if json.Unmarshal(line, &o) != nil {
		return PageRecord{}, false, nil
	}
	if p.chat {
		items := providers.ChatRecord(engine, o)
		if len(items) == 0 {
			return PageRecord{}, false, nil
		}
		for i := range items {
			if items[i].ID == "" || strings.HasPrefix(items[i].ID, ":") {
				items[i].ID = fmt.Sprintf("record:%d:%s", start, items[i].ID)
			}
			items[i].Offset = start
		}
		return PageRecord{Offset: start, Chat: items}, true, nil
	}
	entries, steps := providers.SessionRecord(engine, o)
	if len(entries) == 0 && len(steps) == 0 {
		return PageRecord{}, false, nil
	}
	for i := range entries {
		entries[i].Images = nil // image data stays in the transcript
	}
	return PageRecord{Offset: start, Entries: entries, Steps: steps}, true, nil
}

func pageFull(found, steps, messages int, scanned, budget int64) bool {
	return found >= messages || steps >= pageSteps || scanned >= budget
}

// readBackward walks the record boundaries back from p.Start. The scan
// budget counts bytes read, so one huge tool output ends a page early; a page
// always moves past at least one record boundary, so paging makes progress.
func readBackward(ctx context.Context, f *os.File, engine string, p *Page, messages int) error {
	var rev []PageRecord
	found, steps := 0, 0
	end := p.Start // the record being looked for ends here
	pos := end - 1 // its own newline is at end-1; search [lo, pos)
	full := func() bool { return end < p.Start && pageFull(found, steps, messages, p.End-end, p.scanLimit) }
	take := func(start int64) error {
		r, ok, err := pageRecord(f, engine, start, end, p)
		if err != nil {
			return err
		}
		if ok {
			rev = append(rev, r)
			found += len(r.Entries)
			steps += len(r.Chat)
			steps += len(r.Steps)
		}
		end = start
		return nil
	}
	buf := make([]byte, pageChunk)
	for end > 0 && !full() {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := int64(len(buf))
		// Do not repeatedly prefetch a whole chunk when navigation has only
		// a small budget left. A record crossing the budget is still finished.
		if remaining := p.scanLimit - (p.End - pos) + 1; remaining > 0 {
			n = min(n, remaining)
		}
		lo := max(pos-n, 0)
		chunk := buf[:pos-lo]
		read, err := f.ReadAt(chunk, lo)
		if err != nil {
			return err
		}
		chunk = chunk[:read]
		pos = lo
		for !full() {
			i := bytes.LastIndexByte(chunk, '\n')
			if i < 0 {
				break
			}
			if err := take(lo + int64(i) + 1); err != nil {
				return err
			}
			chunk = chunk[:i]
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
	if _, err := f.Seek(p.End, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, pageChunk)
	found, steps := 0, 0
	for p.End < p.Size && !pageFull(found, steps, messages, p.End-p.Start, p.scanLimit) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Find the record's end without keeping its bytes; pageRecord reads
		// what it needs by offset.
		n, err := readRecordLength(r)
		if errors.Is(err, io.EOF) {
			// A truncated or still-incomplete tail is outside the complete page.
			p.Size = p.End
			return nil
		}
		if err != nil {
			return err
		}
		if n == 0 || p.End+n > p.Size {
			break
		}
		rec, ok, err := pageRecord(f, engine, p.End, p.End+n, p)
		if err != nil {
			return err
		}
		if ok {
			p.Records = append(p.Records, rec)
			found += len(rec.Entries)
			steps += len(rec.Chat)
			steps += len(rec.Steps)
		}
		p.End += n
	}
	return nil
}
