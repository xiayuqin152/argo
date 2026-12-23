package providers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"syscall"
	"time"
)

const (
	jsonlBufSmall  = 4 << 10
	jsonlBufMedium = 32 << 10
	jsonlBufLarge  = 256 << 10
)

var (
	jsonlReaderPoolSmall = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, jsonlBufSmall) },
	}
	jsonlReaderPoolMedium = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, jsonlBufMedium) },
	}
	jsonlReaderPoolLarge = sync.Pool{
		New: func() any { return bufio.NewReaderSize(nil, jsonlBufLarge) },
	}
)

func jsonlReaderPool(hint int64) *sync.Pool {
	switch {
	case hint <= jsonlBufSmall:
		return &jsonlReaderPoolSmall
	case hint <= jsonlBufMedium:
		return &jsonlReaderPoolMedium
	default:
		return &jsonlReaderPoolLarge
	}
}

func acquireJSONLReader(src io.Reader, hint int64) *bufio.Reader {
	r := jsonlReaderPool(hint).Get().(*bufio.Reader)
	r.Reset(src)
	return r
}

func releaseJSONLReader(r *bufio.Reader) {
	if r == nil {
		return
	}
	size := r.Size()
	r.Reset(nil)
	switch size {
	case jsonlBufSmall:
		jsonlReaderPoolSmall.Put(r)
	case jsonlBufMedium:
		jsonlReaderPoolMedium.Put(r)
	case jsonlBufLarge:
		jsonlReaderPoolLarge.Put(r)
	}
}

// TranscriptStamp binds cached native records to the file we opened. The
// change time detects in-place edits even when the writer restores mtime.
type TranscriptStamp struct {
	Identity transcriptIdentity `json:"identity,omitzero"`
	Size     int64              `json:"size,omitempty"`
	ModTime  time.Time          `json:"mtime,omitzero"`
	CTime    int64              `json:"ctime,omitempty"`
}

type transcriptIdentity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// StampTranscript captures the file identity and version in one stat.
func StampTranscript(info os.FileInfo) TranscriptStamp {
	st := info.Sys().(*syscall.Stat_t)
	return TranscriptStamp{
		Identity: transcriptIdentity{Device: uint64(st.Dev), Inode: uint64(st.Ino)},
		Size:     info.Size(),
		ModTime:  info.ModTime().UTC(),
		CTime:    taskMetaCtime(info).UnixNano(),
	}
}

// TranscriptCheckpoint samples the header and the last consumed bytes.
// A truncate followed by growth can retain both the inode and the header.
func TranscriptCheckpoint(f *os.File, offset int64) (string, error) {
	if offset <= 0 {
		return "", nil
	}
	const head, tail = 4096, 512
	var buf [head + tail]byte
	n := min(offset, head)
	if _, err := f.ReadAt(buf[:n], 0); err != nil {
		return "", err
	}
	if m := min(offset-n, tail); m > 0 {
		if _, err := f.ReadAt(buf[n:n+m], offset-m); err != nil {
			return "", err
		}
		n += m
	}
	sum := sha256.Sum256(buf[:n])
	return hex.EncodeToString(sum[:]), nil
}

// OpenChangedTranscript returns a nil file on a cache hit. A missing stamp
// goes straight to Open. A rename can replace the path after
// Stat, so all read decisions use the descriptor's own metadata.
func OpenChangedTranscript(path string, cached TranscriptStamp) (*os.File, os.FileInfo, error) {
	if cached != (TranscriptStamp{}) {
		info, err := os.Stat(path)
		if err != nil || cached == StampTranscript(info) {
			return nil, info, err
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil || cached == StampTranscript(info) {
		f.Close()
		return nil, info, err
	}
	return f, info, nil
}

type object map[string]any

func obj(v any) object {
	switch m := v.(type) {
	case object:
		return m
	case map[string]any:
		return m
	default:
		return nil
	}
}
func str(v any) string { s, _ := v.(string); return s }
func arr(v any) []any  { a, _ := v.([]any); return a }
func nested(v any, keys ...string) any {
	for _, k := range keys {
		v = obj(v)[k]
	}
	return v
}
func when(v any) time.Time { t, _ := time.Parse(time.RFC3339Nano, str(v)); return t }

const maxRecord = 8 * 1024 * 1024

var errTruncated = errors.New("原生记录被截断或替换")

// errStopScan lets a visitor stop reading at the current record (e.g. a
// post-exit cutoff) without counting it as malformed and rewinding offset so
// the stopped record is never consumed.
var errStopScan = errors.New("stop scan")

// jsonlFile reads a growing native JSONL file incrementally. Only
// newline-terminated records are consumed; a partially written tail is read
// again by the next call. Problems stay reported for the file's lifetime. No
// native session file is changed or repaired.
type jsonlFile struct {
	ctx         context.Context
	reader      func(context.Context, *os.File) io.Reader
	maxSize     int               // zero uses maxRecord; Claude image records allow 32 MiB
	acceptLarge func(object) bool // only validated image records exceed the generic cap
	// meterImage enables streaming compaction for metadata readers. It
	// accepts a projected record beyond maxRecord and its original end.
	meterImage func(line []byte, end int64) bool
	// trim, when set, may cut a kept record before it is decoded (a Codex
	// command's output, FT48-02).
	trim           func([]byte) []byte
	path           string
	offset         int64
	recordStart    int64 // start of the complete line currently being visited
	checkAppend    bool
	checkpoint     string
	bad, oversized int
	identity       os.FileInfo // the file read so far; a replaced file is read again
	// eof is independent of parse warnings: a completed scan can retain bad
	// or oversized-record warnings without becoming unfinished work.
	eof bool
	// deadline, when positive, bounds one readRecords call. Complete lines
	// already advanced offset, so a later call continues where it stopped;
	// the caller gets errScanDeadline alongside the records read so far.
	deadline time.Duration
	// maxOffset, when positive, bounds how far one readRecords call reaches.
	// Same stop semantics as deadline: the offset stays at a complete line.
	maxOffset int64
}

// errScanDeadline marks a time-bounded read that stopped at a complete line
// before EOF. It is not a parse failure: the offset is usable and the next
// call reads the rest.
var errScanDeadline = errors.New("原生记录扫描达到时间上限")

// errScanLimit is the byte-bounded counterpart of errScanDeadline.
var errScanLimit = errors.New("原生记录扫描达到大小上限")

// read visits the records appended since the previous call. keep, when set,
// sees the leading bytes of each record and can skip it without decoding.
func (f *jsonlFile) read(keep func([]byte) bool, visit func(object)) error {
	return f.readRecords(keep, func(line []byte) error {
		if f.trim != nil {
			line = f.trim(line)
		}
		var record object
		if err := json.Unmarshal(line, &record); err != nil {
			return err
		}
		if int64(len(line)) > maxRecord && f.acceptLarge != nil && !f.acceptLarge(record) {
			f.oversized++
			return nil
		}
		visit(record)
		return nil
	})
}

// readRecords also permits typed JSON decoding, preserving 64-bit OTLP token
// counters instead of rounding them through map[string]any's float64 values.
func (f *jsonlFile) readRecords(keep func([]byte) bool, visit func([]byte) error) (err error) {
	f.eof = false
	ctx := f.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	limit := f.maxSize
	if limit == 0 {
		limit = maxRecord
	}
	// Only a fully consumed stamp can answer a poll without opening the
	// file. A partial final record has to be visited again from its start.
	var prev, cached TranscriptStamp
	if f.identity != nil {
		prev = StampTranscript(f.identity)
		if prev.Size == f.offset {
			cached = prev
		}
	}
	file, info, err := OpenChangedTranscript(f.path, cached)
	if err != nil {
		return err
	}
	if file == nil {
		f.eof = true
		return f.err()
	}
	defer file.Close()
	stamp := StampTranscript(info)
	if stamp.Size < f.offset || f.identity != nil && (stamp.Identity != prev.Identity || stamp.Size == prev.Size && stamp != prev) {
		return errTruncated
	}
	if stamp.Size > 0 {
		if err := stamp.WaitStable(ctx); err != nil {
			return err
		}
	}
	if f.checkAppend {
		if f.checkpoint != "" && stamp != prev {
			checkpoint, err := TranscriptCheckpoint(file, f.offset)
			if err != nil {
				return err
			}
			if checkpoint != f.checkpoint {
				return errTruncated
			}
		}
		start := f.offset
		defer func() {
			if f.offset > start {
				var readErr error
				f.checkpoint, readErr = TranscriptCheckpoint(file, f.offset)
				if readErr != nil {
					f.eof = false
					err = errors.Join(err, readErr)
				}
			}
		}()
	}
	f.identity = info
	if info.Size() == f.offset {
		f.eof = true
		return f.err()
	}
	if _, err := file.Seek(f.offset, io.SeekStart); err != nil {
		return err
	}
	// A poll usually finds a few KiB appended; the buffer follows that
	// instead of allocating 256 KiB per read (longer records take the
	// ErrBufferFull path below at any buffer size).
	var source io.Reader = file
	if f.reader != nil {
		source = f.reader(f.ctx, file) // background loads have no request context
	}
	r := acquireJSONLReader(source, info.Size()-f.offset)
	defer releaseJSONLReader(r)
	var long bytes.Buffer
	started := time.Now()
	limitOffset := int64(-1)
	if f.maxOffset > 0 {
		limitOffset = f.offset + f.maxOffset
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, readErr := r.ReadSlice('\n')
		if err := ctx.Err(); err != nil {
			return err
		}
		if readErr == io.EOF {
			f.eof = true
			return f.err()
		}
		if readErr != nil && readErr != bufio.ErrBufferFull {
			return readErr
		}
		size := int64(len(line))
		skip := keep != nil && !keep(line)
		oversized := false
		if readErr == bufio.ErrBufferFull {
			long.Reset()
			var image meterImageData
			for {
				if !skip && !oversized {
					switch {
					case f.meterImage != nil:
						oversized = size > maxImageRecord || !image.write(&long, line)
					case long.Len()+len(line) > limit:
						oversized = true
					default:
						long.Write(line)
					}
					if oversized && long.Cap() > jsonlBufLarge {
						long = bytes.Buffer{}
					}
				}
				if readErr != bufio.ErrBufferFull {
					break
				}
				if err := ctx.Err(); err != nil {
					return err
				}
				line, readErr = r.ReadSlice('\n')
				if err := ctx.Err(); err != nil {
					return err
				}
				size += int64(len(line))
			}
			if readErr == io.EOF {
				f.eof = true
				return f.err()
			}
			if readErr != nil {
				return readErr
			}
			line = long.Bytes()
			if f.meterImage != nil && !skip && !oversized && size > maxRecord {
				oversized = !f.meterImage(line, f.offset+size)
			}
			// Re-run keep on the complete assembled line so prefix-safe
			// prefilters can drop long irrelevant records before visit/Unmarshal.
			if !skip && !oversized && keep != nil && !keep(line) {
				skip = true
			}
		}
		f.offset += size
		switch {
		case skip:
		case oversized:
			f.oversized++
		case len(bytes.TrimSpace(line)) > 0:
			f.recordStart = f.offset - size
			if err := visit(line); err != nil {
				if errors.Is(err, errTruncated) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					f.offset -= size
					return err
				}
				if errors.Is(err, errStopScan) {
					f.offset -= size
					return f.err()
				}
				f.bad++
			}
		}
		if long.Cap() > jsonlBufLarge {
			long = bytes.Buffer{}
		}
		if f.maxOffset > 0 && f.offset >= limitOffset && f.offset < info.Size() {
			return errScanLimit
		}
		if f.deadline > 0 && time.Since(started) >= f.deadline && f.offset < info.Size() {
			return errScanDeadline
		}
	}
}

func (f *jsonlFile) err() error {
	if f.oversized > 0 {
		return fmt.Errorf("原生记录中有 %d 条超过 8 MiB，已跳过", f.oversized)
	}
	if f.bad > 0 {
		return fmt.Errorf("原生记录中有 %d 条格式损坏，已跳过", f.bad)
	}
	return nil
}

// leadingTypes returns a record's "type" and the types of nested objects,
// reading only the scalar fields that precede them. descend names the object
// holding the next type once the current one is known, or "" to stop. A level
// that cannot be reached this way is missing, so callers decode the record.
func leadingTypes(b []byte, descend func(types []string) string) []string {
	types := []string{""}
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return types
	}
	i++
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return types
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return types
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return types
		}
		switch b[i] {
		case '"':
			value, next, ok := plainString(b, i)
			if !ok {
				return types
			}
			if string(key) == "type" {
				types[len(types)-1] = string(value)
				if descend(types) == "" {
					return types
				}
			}
			i = next
		case '{':
			if types[len(types)-1] == "" || string(key) != descend(types) {
				return types
			}
			types = append(types, "")
			i++
		case '[':
			return types
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return types
			}
			i = j
		}
	}
}

// plainString reads a JSON string without escapes starting at b[i].
func plainString(b []byte, i int) ([]byte, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return nil, i, false
	}
	j := bytes.IndexAny(b[i+1:], "\"\\")
	if j < 0 || b[i+1+j] != '"' {
		return nil, i, false
	}
	return b[i+1 : i+1+j], i + 2 + j, true
}

func isSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }

func skipSpace(b []byte, i int) int {
	for i < len(b) && isSpace(b[i]) {
		i++
	}
	return i
}

// claudeLeadingMeta extracts leading top-level "type", "subtype", and (when a
// nested "message" object precedes "type") message's leading "role" from a
// Claude JSONL prefix without allocating. Empty slices indicate a field was not
// reached before a nested container, array, or prefix truncation.
func claudeLeadingMeta(b []byte) (topType, subtype, msgRole []byte) {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil, nil, nil
	}
	i++
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return topType, subtype, msgRole
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return topType, subtype, msgRole
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return topType, subtype, msgRole
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return topType, subtype, msgRole
		}
		switch b[i] {
		case '"':
			switch string(key) {
			case "type":
				val, next, ok := plainString(b, i)
				if !ok {
					return topType, subtype, msgRole
				}
				topType = val
				i = next
			case "subtype":
				val, next, ok := plainString(b, i)
				if !ok {
					return topType, subtype, msgRole
				}
				subtype = val
				i = next
			default:
				next, ok := skipJSONString(b, i)
				if !ok {
					return topType, subtype, msgRole
				}
				i = next
			}
		case '{':
			if string(key) == "message" && len(msgRole) == 0 {
				msgRole = leadingStringField(b[i:], "role")
			}
			return topType, subtype, msgRole
		case '[':
			return topType, subtype, msgRole
		default: // number, true, false or null
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return topType, subtype, msgRole
			}
			i = j
		}
	}
}

func leadingStringField(b []byte, want string) []byte {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return nil
	}
	i++
	for {
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
		}
		if i < len(b) && b[i] == '}' {
			return nil
		}
		key, next, ok := plainString(b, i)
		if !ok {
			return nil
		}
		i = skipSpace(b, next)
		if i >= len(b) || b[i] != ':' {
			return nil
		}
		i = skipSpace(b, i+1)
		if i >= len(b) {
			return nil
		}
		switch b[i] {
		case '"':
			if string(key) == want {
				val, _, ok := plainString(b, i)
				if !ok {
					return nil
				}
				return val
			}
			next, ok := skipJSONString(b, i)
			if !ok {
				return nil
			}
			i = next
		case '{', '[':
			return nil
		default:
			j := i
			for j < len(b) && b[j] != ',' && b[j] != '}' && !isSpace(b[j]) {
				j++
			}
			if j == i || j >= len(b) {
				return nil
			}
			i = j
		}
	}
}
