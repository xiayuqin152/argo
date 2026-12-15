package tpsmeter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"time"

	"loom/internal/agent/providers"
)

const (
	// Stop narrowing once a normal forward read can cover the window.
	backfillWindow = 256 << 10
	probeSize      = 64 << 10
	// contextSearch bounds the backward search for Codex model context.
	contextSearch = 4 << 20
)

// backfillOffset finds an old record from which to read the recent tail.
// Only a complete, dated line can move the start forward. A probe landing
// inside a giant line narrows toward the older side, leaving the full record
// to RateScanner's streaming reader. Transcripts are in timestamp order.
func backfillOffset(ctx context.Context, path, engine string, size int64, cutoff time.Time) (offset, read int64, err error) {
	if err := ctx.Err(); err != nil || size <= backfillWindow {
		return 0, 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	offset, read, err = recentOffset(ctx, f, size, cutoff)
	if err != nil || offset == 0 || engine != "codex" {
		return offset, read, err
	}
	model, n, err := lastCodexModelBefore(ctx, f, offset)
	read += n
	if err != nil {
		return 0, read, err
	}
	if model >= 0 {
		offset = model
	}
	return offset, read, nil
}

func recentOffset(ctx context.Context, f io.ReaderAt, size int64, cutoff time.Time) (offset, read int64, err error) {
	buf := make([]byte, probeSize)
	for lo, hi := int64(0), size; hi-lo > backfillWindow; {
		if err := ctx.Err(); err != nil {
			return 0, read, err
		}
		// Start near the tail so an old image in the middle cannot force
		// a long forward scan. Double the distance, then bisect the gap.
		distance := max(backfillWindow, size-hi)
		mid := hi - min(distance, (hi-lo)/2)
		n, err := f.ReadAt(buf, mid)
		read += int64(n)
		if err != nil {
			return 0, read, err
		}
		if err := ctx.Err(); err != nil {
			return 0, read, err
		}
		start, at := probe(buf[:n])
		if start < 0 || !at.Before(cutoff) {
			hi = mid
			continue
		}
		offset = mid + int64(start)
		lo = offset + 1
	}
	return offset, read, nil
}

// probe skips both fragments at the edges of a sample. Never assemble a
// large line just to look up its timestamp.
func probe(b []byte) (int, time.Time) {
	start := bytes.IndexByte(b, '\n') + 1
	for start > 0 {
		n := bytes.IndexByte(b[start:], '\n')
		if n < 0 {
			break
		}
		if at, ok := lineTime(b[start : start+n]); ok {
			return start, at
		}
		start += n + 1
	}
	return -1, time.Time{}
}

func ignoreEOF(err error) error {
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// lastCodexModelBefore walks complete lines backwards from a record
// boundary. Carry a split line to the next block, growing the read for
// long lines so the same fragment isn't copied once per 64 KiB.
func lastCodexModelBefore(ctx context.Context, f io.ReaderAt, end int64) (int64, int64, error) {
	stop := max(end-contextSearch, 0)
	var buf []byte
	var read int64
	for end > stop {
		if err := ctx.Err(); err != nil {
			return -1, read, err
		}
		n := min(end-stop, max(64<<10, int64(len(buf))))
		end -= n
		buf = slices.Grow(buf, int(n))
		buf = buf[:int(n)+len(buf)]
		copy(buf[n:], buf)
		got, err := f.ReadAt(buf[:n], end)
		read += int64(got)
		if err != nil {
			return -1, read, ignoreEOF(err)
		}
		for len(buf) > 0 {
			if err := ctx.Err(); err != nil {
				return -1, read, err
			}
			// buf ends at a newline. The previous one starts our record.
			i := bytes.LastIndexByte(buf[:len(buf)-1], '\n') + 1
			if i == 0 && end > 0 {
				break
			}
			if providers.HasCodexModelContext(buf[i:]) {
				return end + int64(i), read, nil
			}
			buf = buf[:i]
		}
	}
	return -1, read, nil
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
