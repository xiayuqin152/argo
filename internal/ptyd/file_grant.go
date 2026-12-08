package ptyd

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Output grants are checked in ptyd, where output is timestamped even when
// no page is attached. Only offsets/times are kept; bytes use the replay ring.
const fileGrantTTL = 10 * time.Minute

var fileGrantBufPool = sync.Pool{}

type outputStamp struct {
	start int64
	end   int64
	at    time.Time
}

type outputTimes []outputStamp

func (ts *outputTimes) record(start, end int64, now time.Time) {
	i := 0
	for i < len(*ts) && ((*ts)[i].end <= end-int64(ReplaySize) || now.Sub((*ts)[i].at) >= fileGrantTTL) {
		i++
	}
	if i > 0 {
		*ts = append((*ts)[:0], (*ts)[i:]...)
	}
	// One stamp per second bounds metadata to 601 entries per terminal.
	if n := len(*ts); n > 0 && (*ts)[n-1].at.Unix() == now.Unix() {
		(*ts)[n-1].end = end
		return
	}
	*ts = append(*ts, outputStamp{start, end, now})
}

func (ts outputTimes) contains(r *ring, path string, now time.Time) bool {
	if !filepath.IsAbs(path) || len(path) > 4096 || strings.ContainsAny(path, "\x00\r\n\x1b") {
		return false
	}
	r.RLock()
	start := r.startLocked()
	bufLen := r.bufferedLenLocked()
	if bufLen <= 0 {
		r.RUnlock()
		return false
	}
	var bp *[]byte
	var data []byte
	if pooled, ok := fileGrantBufPool.Get().(*[]byte); ok && cap(*pooled) >= bufLen {
		bp = pooled
		data = (*bp)[:bufLen]
	} else {
		b := make([]byte, bufLen)
		bp = &b
		data = b
	}
	n := r.readIntoLocked(data, start)
	r.RUnlock()
	defer func() {
		if cap(*bp) <= ReplaySize {
			fileGrantBufPool.Put(bp)
		}
	}()
	return ts.containsData(data[:n], start, path, now)
}

func (ts outputTimes) containsData(data []byte, ringStart int64, path string, now time.Time) bool {
	needle := []byte(path)
	for from := 0; from < len(data); {
		i := bytes.Index(data[from:], needle)
		if i < 0 {
			break
		}
		i += from
		end := i + len(needle)
		left, right := withoutEdgeSGR(data, i, end)
		before := left == 0 && ringStart == 0 || left > 0 && strings.ContainsRune(" \t\r\n\"'`(<[=:>", rune(data[left-1]))
		after := right == len(data) || strings.ContainsRune(" \t\r\n\"'`)>],:;", rune(data[right]))
		if before && after {
			// Use the time of the FIRST byte: a split path cannot renew an
			// expired grant by printing its last bytes much later.
			offset := ringStart + int64(i)
			for _, stamp := range ts {
				if stamp.start <= offset && stamp.end > offset {
					if now.Sub(stamp.at) < fileGrantTTL {
						return true
					}
					break
				}
			}
		}
		from = end
	}
	return false
}

// Colors around a printed path are not filename characters. Look through
// SGR on both edges, so a colored prefix of a longer filename grants nothing.
func withoutEdgeSGR(data []byte, left, right int) (int, int) {
	param := func(c byte) bool { return c >= '0' && c <= '9' || c == ';' || c == ':' }
	for left >= 3 && data[left-1] == 'm' {
		j := left - 2
		for j >= 0 && param(data[j]) {
			j--
		}
		if j < 1 || data[j] != '[' || data[j-1] != '\x1b' {
			break
		}
		left = j - 1
	}
	for right+2 < len(data) && data[right] == '\x1b' && data[right+1] == '[' {
		j := right + 2
		for j < len(data) && param(data[j]) {
			j++
		}
		if j == len(data) || data[j] != 'm' {
			break
		}
		right = j + 1
	}
	return left, right
}

func (s *Server) fileGrant(req Request) Response {
	t, err := s.lookup(req.ID)
	if err != nil {
		return errResponse(err)
	}
	if !filepath.IsAbs(req.Path) || len(req.Path) > 4096 || strings.ContainsAny(req.Path, "\x00\r\n\x1b") {
		return Response{OK: true, Allowed: false}
	}
	t.mu.Lock()
	stamps := slices.Clone(t.outputTimes)
	t.replay.RLock()
	t.mu.Unlock()

	start := t.replay.startLocked()
	bufLen := t.replay.bufferedLenLocked()
	if bufLen <= 0 || len(stamps) == 0 {
		t.replay.RUnlock()
		return Response{OK: true, Allowed: false}
	}
	var bp *[]byte
	var data []byte
	if pooled, ok := fileGrantBufPool.Get().(*[]byte); ok && cap(*pooled) >= bufLen {
		bp = pooled
		data = (*bp)[:bufLen]
	} else {
		b := make([]byte, bufLen)
		bp = &b
		data = b
	}
	n := t.replay.readIntoLocked(data, start)
	t.replay.RUnlock()
	allowed := stamps.containsData(data[:n], start, req.Path, time.Now())
	if cap(*bp) <= ReplaySize {
		fileGrantBufPool.Put(bp)
	}
	return Response{OK: true, Allowed: allowed}
}

// FileInRecentOutput is read-only and never takes input from a page's claim
// about what it saw. Old ptyd versions reject the op, so authorization fails.
func (c *Client) FileInRecentOutput(id, path string) (bool, error) {
	resp, err := c.call(Request{Op: "file-grant", ID: id, Path: path})
	return resp.Allowed, err
}
