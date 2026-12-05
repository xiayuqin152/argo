package ptyd

import (
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// ring keeps the most recent output of a terminal for replay. Positions are
// absolute stream offsets: End is how many bytes were ever written, Start
// the oldest one still held. mu allows concurrent readers (writeClient,
// screen, search) to copy from the ring without holding terminal.mu; lock
// order is always terminal.mu -> ring.mu.
const minRingAlloc = 4 << 10

type ring struct {
	mu       sync.RWMutex
	buf      []byte
	maxSize  int
	next     int  // where the next byte goes
	full     bool // buf has wrapped at maxSize at least once
	end      int64
	startVal atomic.Int64
	endVal   atomic.Int64
}

func newRing(size int) *ring { return &ring{maxSize: size} }

func (r *ring) RLock()   { r.mu.RLock() }
func (r *ring) RUnlock() { r.mu.RUnlock() }

func (r *ring) growLocked(need int) {
	capTarget := max(minRingAlloc, len(r.buf)*2)
	for capTarget < need {
		capTarget *= 2
	}
	capTarget = min(capTarget, r.maxSize)
	nextBuf := make([]byte, capTarget)
	if r.next > 0 {
		copy(nextBuf, r.buf[:r.next])
	}
	r.buf = nextBuf
}

func (r *ring) Write(p []byte) {
	if len(p) == 0 || r.maxSize <= 0 {
		return
	}
	r.mu.Lock()
	r.end += int64(len(p))
	if len(p) >= r.maxSize {
		if len(r.buf) < r.maxSize {
			r.buf = make([]byte, r.maxSize)
		}
		copy(r.buf, p[len(p)-r.maxSize:])
		r.next, r.full = 0, true
	} else {
		if !r.full && r.next+len(p) > len(r.buf) && len(r.buf) < r.maxSize {
			r.growLocked(r.next + len(p))
		}
		n := copy(r.buf[r.next:], p)
		if n < len(p) {
			copy(r.buf, p[n:])
			r.next = len(p) - n
			r.full = true
		} else {
			r.next += n
			if r.next == len(r.buf) {
				if len(r.buf) == r.maxSize {
					r.next, r.full = 0, true
				}
			}
		}
	}
	r.startVal.Store(r.startLocked())
	r.endVal.Store(r.end)
	r.mu.Unlock()
}

// End is the stream offset after the newest byte.
func (r *ring) End() int64 { return r.endVal.Load() }

func (r *ring) startLocked() int64 {
	if !r.full {
		return r.end - int64(r.next)
	}
	return r.end - int64(len(r.buf))
}

// Start is the stream offset of the oldest byte held.
func (r *ring) Start() int64 { return r.startVal.Load() }

func (r *ring) bufferedLenLocked() int {
	if !r.full {
		return r.next
	}
	return len(r.buf)
}

func (r *ring) bytesLocked() []byte { return r.readAtLocked(r.startLocked(), r.bufferedLenLocked()) }

// Bytes returns a copy of the buffered output, oldest first.
func (r *ring) Bytes() []byte {
	r.mu.RLock()
	out := r.bytesLocked()
	r.mu.RUnlock()
	return out
}

func (r *ring) readIntoLocked(dst []byte, off int64) int {
	n := int(min(int64(len(dst)), r.end-off))
	if n <= 0 || off < r.startLocked() {
		return 0
	}
	// Index of off in buf: the newest byte sits just before next.
	i := (r.next - int(r.end-off)) % len(r.buf)
	if i < 0 {
		i += len(r.buf)
	}
	first := copy(dst[:n], r.buf[i:])
	if first < n {
		copy(dst[first:n], r.buf[:n-first])
	}
	return n
}

// ReadInto copies up to min(len(dst), End-off) bytes from stream offset off,
// which must lie in [Start, End], into dst and returns the number of bytes
// copied.
func (r *ring) ReadInto(dst []byte, off int64) int {
	r.mu.RLock()
	n := r.readIntoLocked(dst, off)
	r.mu.RUnlock()
	return n
}

func (r *ring) readAtLocked(off int64, max int) []byte {
	n := int(min(int64(max), r.end-off))
	if n <= 0 || off < r.startLocked() {
		return nil
	}
	out := make([]byte, n)
	r.readIntoLocked(out, off)
	return out
}

// ReadAt copies up to max bytes from stream offset off, which must lie in
// [Start, End].
func (r *ring) ReadAt(off int64, max int) []byte {
	r.mu.RLock()
	out := r.readAtLocked(off, max)
	r.mu.RUnlock()
	return out
}

// leadingUTF8Continuations aligns a standalone replay window to its first
// rune. Streaming readers must retain every byte and never use this helper;
// consumers that start a fresh decoder may otherwise turn a continuation into
// U+FFFD or, for bytes such as 0x9b, a C1 control sequence.
func leadingUTF8Continuations(p []byte) int {
	n := 0
	for n < len(p) && !utf8.RuneStart(p[n]) {
		n++
	}
	return n
}

// incompleteUTF8Suffix returns the byte count (0..3) of a valid unfinished
// UTF-8 rune at the end of p in O(1) time without scanning the entire buffer.
// Invalid bytes elsewhere and trailing non-UTF-8 garbage return 0.
func incompleteUTF8Suffix(p []byte) int {
	n := len(p)
	if n == 0 || p[n-1] < 0x80 {
		return 0
	}
	cont := 0
	for cont < 3 && cont < n && !utf8.RuneStart(p[n-1-cont]) {
		cont++
	}
	if cont == n {
		return 0
	}
	leadIdx := n - 1 - cont
	lead := p[leadIdx]
	tailLen := cont + 1

	var want int
	switch {
	case lead >= 0xC2 && lead <= 0xDF:
		want = 2
	case lead >= 0xE0 && lead <= 0xEF:
		want = 3
		if tailLen >= 2 {
			b1 := p[leadIdx+1]
			if (lead == 0xE0 && b1 < 0xA0) || (lead == 0xED && b1 >= 0xA0) {
				return 0
			}
		}
	case lead >= 0xF0 && lead <= 0xF4:
		want = 4
		if tailLen >= 2 {
			b1 := p[leadIdx+1]
			if (lead == 0xF0 && b1 < 0x90) || (lead == 0xF4 && b1 >= 0x90) {
				return 0
			}
		}
	default:
		return 0
	}
	if tailLen < want {
		return tailLen
	}
	return 0
}
