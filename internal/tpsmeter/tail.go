package tpsmeter

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

const (
	// backfillWindow is where the binary search stops narrowing: the start
	// it returns is at most this far before the first recent record.
	backfillWindow = 256 << 10
	// contextSearch bounds the backward search for the Codex turn_context
	// that names the model of the calls after the backfill start.
	contextSearch = 4 << 20
)

// backfillOffset finds where to start reading a transcript so the calls of
// the Retention before now are read without reading the older part: a
// binary search over the records' timestamps (a transcript is written in time
// order) for the last record older than cutoff, returning its offset (0 when
// the file starts recent). For Codex the start moves back to the
// turn_context naming the model in use, when one is within contextSearch.
// read counts the bytes the search read.
func backfillOffset(path, engine string, cutoff time.Time) (offset, read int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, 0, err
	}
	var lo, hi int64 = 0, info.Size()
	for hi-lo > backfillWindow {
		mid := lo + (hi-lo)/2
		start, at, n, err := probe(f, mid, hi)
		read += n
		if err != nil {
			return 0, read, err
		}
		if start < 0 || !at.Before(cutoff) {
			// No dated record in [mid, hi), or the first one is recent:
			// the boundary is before mid.
			hi = mid
			continue
		}
		offset, lo = start, start+1
	}
	if offset == 0 || engine != "codex" {
		return offset, read, nil
	}
	ctx, n, err := lastLineBefore(f, offset, contextSearch, []byte(`"type":"turn_context"`))
	read += n
	if err != nil {
		return 0, read, err
	}
	if ctx >= 0 {
		offset = ctx
	}
	return offset, read, nil
}

// probe returns the offset and time of the first dated record starting at or
// after pos and before hi (-1 when there is none). A record that begins
// before pos is skipped.
func probe(f *os.File, pos, hi int64) (start int64, at time.Time, read int64, err error) {
	c := &countReader{r: io.NewSectionReader(f, pos, hi-pos)}
	r := bufio.NewReaderSize(c, 64<<10)
	off := pos
	if pos > 0 {
		skipped, err := skipLine(r)
		off += skipped
		if err != nil {
			return -1, time.Time{}, c.n, ignoreEOF(err)
		}
	}
	var scratch []byte
	for off < hi {
		frag, err := r.ReadSlice('\n')
		var line []byte
		if err == bufio.ErrBufferFull {
			scratch = append(scratch[:0], frag...)
			for err == bufio.ErrBufferFull {
				frag, err = r.ReadSlice('\n')
				scratch = append(scratch, frag...)
			}
			line = scratch
		} else {
			line = frag
		}
		if err != nil {
			// A record cut at hi is the next probe's (or the reader's).
			return -1, time.Time{}, c.n, ignoreEOF(err)
		}
		if t, ok := lineTime(line); ok {
			return off, t, c.n, nil
		}
		off += int64(len(line))
	}
	return -1, time.Time{}, c.n, nil
}

func skipLine(r *bufio.Reader) (int64, error) {
	var n int64
	for {
		b, err := r.ReadSlice('\n')
		n += int64(len(b))
		if err != bufio.ErrBufferFull {
			return n, err
		}
	}
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// lastLineBefore returns the offset of the last complete line ending before
// end that contains marker, searching at most limit bytes back; -1 when
// there is none. Scans backwards in 64 KiB chunks so recent matches never
// allocate or read the full 4 MiB contextSearch window.
func lastLineBefore(f *os.File, end, limit int64, marker []byte) (int64, int64, error) {
	stop := max(end-limit, 0)
	if end <= stop || len(marker) == 0 {
		return -1, 0, nil
	}
	const chunkSize = 64 << 10
	buf := make([]byte, min(int64(chunkSize+len(marker)), end-stop))
	var totalRead int64
	cursor := end
	for cursor > stop {
		readStart := max(cursor-chunkSize, stop)
		readEnd := min(cursor+int64(len(marker))-1, end)
		want := int(readEnd - readStart)
		if cap(buf) < want {
			buf = make([]byte, want)
		}
		chunk := buf[:want]
		n, err := f.ReadAt(chunk, readStart)
		totalRead += int64(n)
		if err != nil && !errors.Is(err, io.EOF) {
			return -1, totalRead, err
		}
		chunk = chunk[:n]
		i := bytes.LastIndex(chunk, marker)
		if i >= 0 {
			matchOff := readStart + int64(i)
			if nl := bytes.LastIndexByte(chunk[:i], '\n'); nl >= 0 {
				return readStart + int64(nl) + 1, totalRead, nil
			}
			if readStart == 0 {
				return 0, totalRead, nil
			}
			// Marker matched near the start of chunk; walk backwards to find the
			// preceding newline within stop..matchOff.
			backCursor := readStart
			for backCursor > stop {
				bStart := max(backCursor-chunkSize, stop)
				bLen := int(backCursor - bStart)
				bChunk := buf[:bLen]
				bn, berr := f.ReadAt(bChunk, bStart)
				totalRead += int64(bn)
				if berr != nil && !errors.Is(berr, io.EOF) {
					return -1, totalRead, berr
				}
				if nl := bytes.LastIndexByte(bChunk[:bn], '\n'); nl >= 0 {
					return bStart + int64(nl) + 1, totalRead, nil
				}
				backCursor = bStart
			}
			_ = matchOff
			return -1, totalRead, nil
		}
		cursor = readStart
	}
	return -1, totalRead, nil
}

// lineTime reads a record's top-level timestamp without json.Unmarshal heap
// allocations on valid unescaped RFC3339 timestamps.
func lineTime(line []byte) (time.Time, bool) {
	if raw, ok := extractTopLevelTimestamp(line); ok {
		if at, err := time.Parse(time.RFC3339Nano, string(raw)); err == nil {
			return at, true
		}
	}
	var r struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &r) != nil || r.Timestamp == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, r.Timestamp)
	return at, err == nil
}

func extractTopLevelTimestamp(b []byte) ([]byte, bool) {
	i := 0
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
		i++
	}
	if i >= len(b) || b[i] != '{' {
		return nil, false
	}
	i++
	var matched []byte
	for i < len(b) {
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i >= len(b) || b[i] == '}' || b[i] != '"' {
			break
		}
		kStart := i + 1
		i++
		kEsc := false
		for i < len(b) {
			if b[i] == '\\' {
				kEsc = true
				i += 2
				continue
			}
			if b[i] == '"' {
				break
			}
			i++
		}
		if i >= len(b) {
			return nil, false
		}
		key := b[kStart:i]
		i++
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i >= len(b) || b[i] != ':' {
			return nil, false
		}
		i++
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i >= len(b) {
			return nil, false
		}
		if !kEsc && string(key) == "timestamp" && b[i] == '"' {
			vStart := i + 1
			i++
			vEsc := false
			for i < len(b) {
				if b[i] == '\\' {
					vEsc = true
					i += 2
					continue
				}
				if b[i] == '"' {
					break
				}
				i++
			}
			if i >= len(b) || vEsc {
				return nil, false
			}
			matched = b[vStart:i]
			i++
		} else {
			next, ok := skipJSONValBytes(b, i)
			if !ok {
				return nil, false
			}
			i = next
		}
		for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\r' || b[i] == '\n') {
			i++
		}
		if i < len(b) && b[i] == ',' {
			i++
			continue
		}
		if i < len(b) && b[i] == '}' {
			return matched, len(matched) > 0
		}
		return nil, false
	}
	return nil, false
}

func skipJSONValBytes(b []byte, i int) (int, bool) {
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		i++
		for i < len(b) {
			if b[i] == '\\' {
				i += 2
				continue
			}
			if b[i] == '"' {
				return i + 1, true
			}
			i++
		}
		return i, false
	case '{', '[':
		depth := 1
		i++
		for i < len(b) && depth > 0 {
			c := b[i]
			if c == '"' {
				i++
				for i < len(b) {
					if b[i] == '\\' {
						i += 2
						continue
					}
					if b[i] == '"' {
						i++
						break
					}
					i++
				}
				continue
			}
			if c == '{' || c == '[' {
				depth++
			} else if c == '}' || c == ']' {
				depth--
			}
			i++
		}
		return i, depth == 0
	default:
		for i < len(b) {
			c := b[i]
			if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				break
			}
			i++
		}
		return i, true
	}
}
