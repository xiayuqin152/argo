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
	for off < hi {
		line, err := r.ReadBytes('\n')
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
// there is none.
func lastLineBefore(f *os.File, end, limit int64, marker []byte) (int64, int64, error) {
	stop := max(end-limit, 0)
	buf := make([]byte, end-stop)
	if _, err := f.ReadAt(buf, stop); err != nil && !errors.Is(err, io.EOF) {
		return -1, int64(len(buf)), err
	}
	i := bytes.LastIndex(buf, marker)
	if i < 0 {
		return -1, int64(len(buf)), nil
	}
	lineStart := bytes.LastIndexByte(buf[:i], '\n') + 1
	if lineStart == 0 && stop > 0 {
		// The line began before the searched range.
		return -1, int64(len(buf)), nil
	}
	return stop + int64(lineStart), int64(len(buf)), nil
}

// lineTime reads a record's top-level timestamp.
func lineTime(line []byte) (time.Time, bool) {
	var r struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &r) != nil || r.Timestamp == "" {
		return time.Time{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, r.Timestamp)
	return at, err == nil
}
