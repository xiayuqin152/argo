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
	nav        bool
	navRole    string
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
	p.dedupChatUserPromptsAt(-1)
}

func (p *Page) dedupChatUserPromptsAt(preserveOffset int64) {
	if !p.chat || len(p.Records) < 2 {
		return
	}
	var targetIDs map[string]bool
	if preserveOffset >= 0 {
		for _, rec := range p.Records {
			if rec.Offset != preserveOffset {
				continue
			}
			for _, it := range rec.Chat {
				if base := chatUserPromptBaseID(it); base != "" {
					if targetIDs == nil {
						targetIDs = map[string]bool{}
					}
					targetIDs[base] = true
				}
			}
			break
		}
	}
	seen := map[string]bool{}
	out := p.Records[:0]
	for _, rec := range p.Records {
		var recordIDs []string
		kept := rec.Chat[:0]
		for _, it := range rec.Chat {
			if base := chatUserPromptBaseID(it); base != "" {
				if seen[base] || (rec.Offset != preserveOffset && targetIDs[base]) {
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
// It keeps the legacy pageSteps window size so existing unbounded chat clients
// keep their page boundary contract while bounded/around paths pass narrower limits.
func ReadChatPage(ctx context.Context, engine, path string, before int64) (Page, error) {
	return readPage(ctx, engine, path, before, pageSteps, true)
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
	return readPageAfter(ctx, engine, path, after, pageSteps, true)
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
	f, size, err := openTranscript(path)
	if err != nil {
		return Page{}, err
	}
	defer f.Close()
	if err := checkCursor(f, offset, size); err != nil {
		return Page{}, err
	}
	before := Page{Start: offset, End: offset, Size: size, chat: chat, scanLimit: pageScanBytes}
	if err := readBackward(ctx, f, engine, &before, 6); err != nil {
		return Page{}, err
	}
	if offset == before.Size {
		before.dedupChatUserPrompts()
		return before, nil
	}
	after := Page{Start: offset, End: offset, Size: size, chat: chat, scanLimit: pageScanBytes}
	if err := readForward(ctx, f, engine, &after, PageMessages); err != nil {
		return Page{}, err
	}
	before.Records = append(before.Records, after.Records...)
	before.End = after.End
	before.Size = after.Size
	before.Skipped += after.Skipped
	before.SkippedEnd = max(before.SkippedEnd, after.SkippedEnd)
	before.dedupChatUserPromptsAt(offset)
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
	if size <= 0 {
		return f, 0, nil
	}
	var tail [1]byte
	if _, err := f.ReadAt(tail[:], size-1); err != nil {
		f.Close()
		return nil, 0, err
	}
	if tail[0] == '\n' {
		return f, size, nil
	}
	rem := size - 1
	if rem == 0 {
		return f, 0, nil
	}
	buf := make([]byte, min(rem, pageChunk))
	for rem > 0 {
		n := int64(len(buf))
		if n > rem {
			n = rem
		}
		read, err := f.ReadAt(buf[:n], rem-n)
		if err != nil {
			f.Close()
			return nil, 0, err
		}
		if i := bytes.LastIndexByte(buf[:read], '\n'); i >= 0 {
			return f, rem - n + int64(i) + 1, nil
		}
		rem -= n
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
	if p.nav {
		return decodeNavPageRecord(engine, p.navRole, start, line)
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
	if n > maxRecord {
		p.Skipped++
		p.SkippedEnd = max(p.SkippedEnd, start+n)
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
		if head[len(head)-1] != '\n' {
			return PageRecord{}, false, io.ErrUnexpectedEOF
		}
		if !recordWanted(engine, p, head) {
			return PageRecord{}, false, nil
		}
		if n > maxRecord {
			p.Skipped++
			p.SkippedEnd = max(p.SkippedEnd, end)
			return PageRecord{}, false, nil
		}
		line := make([]byte, n)
		copy(line, head)
		return decodePageRecord(engine, start, line, p)
	}
	wanted := recordWanted(engine, p, head)
	if !wanted || n > maxRecord {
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
		p.Skipped++
		p.SkippedEnd = max(p.SkippedEnd, end)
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

func chatMessageCount(items []providers.ChatItem) int {
	n := 0
	for _, it := range items {
		if it.Type == "message" {
			n++
		}
	}
	return n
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
			if p.chat {
				found += chatMessageCount(r.Chat)
				steps += len(r.Chat)
			} else {
				found += len(r.Entries)
				steps += len(r.Steps)
			}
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
			if p.chat {
				found += chatMessageCount(rec.Chat)
				steps += len(rec.Chat)
			} else {
				found += len(rec.Entries)
				steps += len(rec.Steps)
			}
		}
		p.End += n
	}
	return nil
}
