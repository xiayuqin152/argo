package ptyd

import "unicode/utf8"

// ring keeps the most recent output of a terminal for replay. Positions are
// absolute stream offsets: End is how many bytes were ever written, Start
// the oldest one still held.
type ring struct {
	buf  []byte
	next int  // where the next byte goes
	full bool // buf has wrapped at least once
	end  int64
}

func newRing(size int) *ring { return &ring{buf: make([]byte, size)} }

func (r *ring) Write(p []byte) {
	r.end += int64(len(p))
	if len(p) >= len(r.buf) {
		copy(r.buf, p[len(p)-len(r.buf):])
		r.next, r.full = 0, true
		return
	}
	n := copy(r.buf[r.next:], p)
	if n < len(p) {
		copy(r.buf, p[n:])
		r.next = len(p) - n
		r.full = true
		return
	}
	r.next += n
	if r.next == len(r.buf) {
		r.next, r.full = 0, true
	}
}

// End is the stream offset after the newest byte.
func (r *ring) End() int64 { return r.end }

// Start is the stream offset of the oldest byte held.
func (r *ring) Start() int64 {
	if !r.full {
		return r.end - int64(r.next)
	}
	return r.end - int64(len(r.buf))
}

// Bytes returns a copy of the buffered output, oldest first.
func (r *ring) Bytes() []byte { return r.ReadAt(r.Start(), len(r.buf)) }

// ReadInto copies up to min(len(dst), End-off) bytes from stream offset off,
// which must lie in [Start, End], into dst and returns the number of bytes
// copied.
func (r *ring) ReadInto(dst []byte, off int64) int {
	n := int(min(int64(len(dst)), r.end-off))
	if n <= 0 || off < r.Start() {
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

// ReadAt copies up to max bytes from stream offset off, which must lie in
// [Start, End].
func (r *ring) ReadAt(off int64, max int) []byte {
	n := int(min(int64(max), r.end-off))
	if n <= 0 || off < r.Start() {
		return nil
	}
	out := make([]byte, n)
	r.ReadInto(out, off)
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

// incompleteUTF8Suffix is the byte count of an unfinished rune at the end of
// an otherwise valid standalone window. Invalid bytes elsewhere are preserved.
func incompleteUTF8Suffix(p []byte) int {
	for n := 0; n <= min(3, len(p)); n++ {
		if utf8.Valid(p[:len(p)-n]) {
			return n
		}
	}
	return 0
}
