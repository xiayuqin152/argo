package ptyd

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"
)

func feedReference(v *vt, p []byte) {
	v.hasTitle, v.title, v.cwd, v.marks = false, "", "", v.marks[:0]
	v.hasNotify, v.notifyText, v.hasBell = false, "", false
	for _, c := range p {
		v.step(c)
		v.pos++
		if v.pos-v.lastCP >= checkpointEvery && v.Safe() {
			v.cps = append(v.cps, checkpoint{v.pos, v.modes})
			v.lastCP = v.pos
		}
	}
}

func assertVTParity(t *testing.T, label string, got, want *vt) {
	t.Helper()
	if got.state != want.state || got.utf8 != want.utf8 || got.modes != want.modes ||
		got.pos != want.pos || got.lastCP != want.lastCP ||
		got.hasTitle != want.hasTitle || got.title != want.title || got.titleEnd != want.titleEnd ||
		got.cwd != want.cwd || got.lastCwd != want.lastCwd ||
		got.hasNotify != want.hasNotify || got.notifyText != want.notifyText ||
		got.hasBell != want.hasBell ||
		!reflect.DeepEqual(got.cps, want.cps) ||
		!reflect.DeepEqual(got.modePoints, want.modePoints) ||
		!reflect.DeepEqual(got.marks, want.marks) {
		t.Fatalf("%s: parity mismatch\ngot:  state=%d utf8=%d modes=%x pos=%d lastCP=%d cps=%v title=(%v,%q,%d) cwd=%q notify=(%v,%q) bell=%v marks=%v\nwant: state=%d utf8=%d modes=%x pos=%d lastCP=%d cps=%v title=(%v,%q,%d) cwd=%q notify=(%v,%q) bell=%v marks=%v",
			label,
			got.state, got.utf8, got.modes, got.pos, got.lastCP, got.cps, got.hasTitle, got.title, got.titleEnd, got.cwd, got.hasNotify, got.notifyText, got.hasBell, got.marks,
			want.state, want.utf8, want.modes, want.pos, want.lastCP, want.cps, want.hasTitle, want.title, want.titleEnd, want.cwd, want.hasNotify, want.notifyText, want.hasBell, want.marks)
	}
}

func TestVTFeedSWARAlignmentAndBytesParity(t *testing.T) {
	t.Parallel()
	specials := []byte{0x00, 0x07, 0x1b, 0x7f, 0x80, 0x9b, 0xc2, 0xe4, 0xf0, 0xff}
	for _, b := range specials {
		for align := 0; align < 8; align++ {
			for tail := 0; tail < 10; tail++ {
				chunk := make([]byte, 0, align+1+tail)
				chunk = append(chunk, bytes.Repeat([]byte("a"), align)...)
				chunk = append(chunk, b)
				chunk = append(chunk, bytes.Repeat([]byte("z"), tail)...)
				got, want := newVT(), newVT()
				got.Feed(chunk)
				feedReference(want, chunk)
				assertVTParity(t, "special-byte", got, want)
			}
		}
	}
	// Test all 256 byte values at every 8-byte lane position.
	for lane := 0; lane < 8; lane++ {
		for val := 0; val < 256; val++ {
			var word [16]byte
			for i := range word {
				word[i] = 'A'
			}
			word[lane] = byte(val)
			got, want := newVT(), newVT()
			got.Feed(word[:])
			feedReference(want, word[:])
			assertVTParity(t, "all-256", got, want)
		}
	}
}

func TestVTFeedCheckpointBoundariesParity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		chunks [][]byte
	}{
		{
			name:   "exact-and-multi-checkpoint",
			chunks: [][]byte{bytes.Repeat([]byte("x"), checkpointEvery*3+5)},
		},
		{
			name: "esc-at-boundary-minus-1",
			chunks: [][]byte{
				append(bytes.Repeat([]byte("x"), checkpointEvery-1), "\x1b[?1049h"...),
				bytes.Repeat([]byte("y"), checkpointEvery+3),
			},
		},
		{
			name: "bel-at-exact-boundary",
			chunks: [][]byte{
				append(bytes.Repeat([]byte("x"), checkpointEvery-1), 0x07),
				bytes.Repeat([]byte("z"), checkpointEvery),
			},
		},
		{
			name: "utf8-spanning-boundary",
			chunks: [][]byte{
				append(bytes.Repeat([]byte("x"), checkpointEvery-1), 0xe4, 0xb8),
				append([]byte{0xad}, bytes.Repeat([]byte("w"), checkpointEvery)...),
			},
		},
		{
			name: "chunk-split-around-boundary",
			chunks: [][]byte{
				bytes.Repeat([]byte("a"), checkpointEvery-3),
				bytes.Repeat([]byte("b"), 7),
				bytes.Repeat([]byte("c"), checkpointEvery-4),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, want := newVT(), newVT()
			for _, ch := range tc.chunks {
				got.Feed(ch)
				feedReference(want, ch)
				assertVTParity(t, tc.name, got, want)
			}
		})
	}
}

func TestVTFeedCSIAndOSCEdgeCases(t *testing.T) {
	t.Parallel()
	v := newVT()
	// Empty fields, subparam colon, leading zeros, huge overflowing param, valid modes.
	v.Feed([]byte("\x1b[?h\x1b[?;25:1;00025;99999999999999999999999999;1049;l"))
	if v.modes&modeBit(25) != 0 {
		t.Fatalf("expected mode 25 cleared via leading zeros")
	}
	if v.modes&modeBit(1049) != 0 {
		t.Fatalf("expected mode 1049 cleared")
	}
	v.Feed([]byte("\x1b[?001049;2004;25:99h"))
	if v.modes&modeBit(1049) == 0 || v.modes&modeBit(2004) == 0 {
		t.Fatalf("expected 1049 and 2004 set: modes=%x", v.modes)
	}
	if v.modes&modeBit(25) != 0 {
		t.Fatalf("subparam 25:99 must be ignored")
	}

	// OSC 0/2 title copy safety (must not alias v.osc when overwritten).
	v.Feed([]byte("\x1b]0;first-title\x07"))
	savedTitle := v.title
	v.Feed([]byte("\x1b]8;;https://example.com\x07"))
	if savedTitle != "first-title" {
		t.Fatalf("saved title mutated/aliased: %q", savedTitle)
	}

	// OSC 0 exceeding maxTitle is ignored.
	over := "\x1b]0;" + strings.Repeat("t", maxTitle+1) + "\x07"
	v.Feed([]byte(over))
	if v.hasTitle {
		t.Fatalf("over-length title should be ignored")
	}

	// OSC 9 progress vs notification.
	v.Feed([]byte("\x1b]9;4\x07\x1b]9;4;1;50\x07"))
	if v.hasNotify {
		t.Fatalf("OSC 9 progress should not trigger notify")
	}
	v.Feed([]byte("\x1b]9;hello world\x07"))
	if !v.hasNotify || v.notifyText != "hello world" {
		t.Fatalf("OSC 9 notify: has=%v text=%q", v.hasNotify, v.notifyText)
	}
	savedNotify := v.notifyText
	v.Feed([]byte("\x1b]99;i=1:p=body;alert\x1b\\"))
	if savedNotify != "hello world" {
		t.Fatalf("saved notify aliased v.osc: %q", savedNotify)
	}
	if !v.hasNotify || v.notifyText != "i=1:p=body;alert" {
		t.Fatalf("OSC 99 notify: has=%v text=%q", v.hasNotify, v.notifyText)
	}

	// OSC 777 notify vs non-notify.
	v.Feed([]byte("\x1b]777;other;foo\x07"))
	if v.hasNotify {
		t.Fatalf("non-notify OSC 777 should be ignored")
	}
	v.Feed([]byte("\x1b]777;notify\x07"))
	if !v.hasNotify || v.notifyText != "notify" {
		t.Fatalf("OSC 777 bare notify: has=%v text=%q", v.hasNotify, v.notifyText)
	}
	v.Feed([]byte("\x1b]777;notify;title;body\x07"))
	if !v.hasNotify || v.notifyText != "notify;title;body" {
		t.Fatalf("OSC 777 notify: has=%v text=%q", v.hasNotify, v.notifyText)
	}

	// Discarded long OSC 133;E and 133;LoomCommandTextState;
	longE := "\x1b]133;E;" + strings.Repeat("x", maxOSC+32) + "\x07"
	v.Feed([]byte(longE))
	if len(v.marks) != 1 || v.marks[0].kind != 'E' {
		t.Fatalf("discarded long 133;E marks: %+v", v.marks)
	}
	longS := "\x1b]133;LoomCommandTextState;" + strings.Repeat("y", maxOSC+32) + "\x1bX"
	v.Feed([]byte(longS))
	if len(v.marks) != 1 || v.marks[0].kind != 'S' {
		t.Fatalf("discarded long 133;LoomCommandTextState marks: %+v", v.marks)
	}
}

func TestVTPruneCompactsSizes(t *testing.T) {
	t.Parallel()
	v := newVT()
	for i := 1; i <= 200; i++ {
		v.Feed([]byte("hello"))
		v.Resize(80+i%40, 24+i%10)
		v.Prune(v.pos)
	}
	if len(v.sizes) != 1 {
		t.Fatalf("len(v.sizes) = %d, want 1", len(v.sizes))
	}
	if cap(v.sizes) > 16 {
		t.Fatalf("v.sizes backing array grew without compaction: cap=%d", cap(v.sizes))
	}
	g, rest := v.GeometryFrom(v.pos)
	if len(rest) != 0 || g.Offset != v.pos {
		t.Fatalf("GeometryFrom(%d) = %+v, %+v", v.pos, g, rest)
	}
}

func TestVTFeedZeroAllocs(t *testing.T) {
	v := newVT()
	plain := bytes.Repeat([]byte("hello world 1234567890\r\n"), 64)
	csi := []byte("\x1b[?2026h\x1b[?25l\x1b[?25h\x1b[?2026l")
	oscProg := []byte("\x1b]9;4;1;50\x07\x1b]8;;https://example.com\x07")
	// Warm internal slices.
	v.Feed(plain)
	v.Feed(csi)
	v.Feed(oscProg)
	v.Prune(v.pos)

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"plain", plain},
		{"csi", csi},
		{"osc_ignored", oscProg},
	} {
		allocs := testing.AllocsPerRun(100, func() {
			v.Feed(tc.data)
			v.Prune(v.pos)
		})
		if allocs != 0 {
			t.Errorf("%s: got %.1f allocs/run, want 0", tc.name, allocs)
		}
	}
}

var yesChunk = bytes.Repeat([]byte("y\r\n"), 32<<10/3)

func BenchmarkVTFeedYes(b *testing.B) {
	v := newVT()
	b.ReportAllocs()
	b.SetBytes(int64(len(yesChunk)))
	for i := 0; i < b.N; i++ {
		v.Feed(yesChunk)
		v.Prune(v.pos)
	}
}

var smallChunk = bytes.Repeat([]byte("y\r\n"), 47)

func BenchmarkVTFeedSmall(b *testing.B) {
	v := newVT()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		v.Feed(smallChunk)
		v.Prune(int64(i))
	}
}

func BenchmarkVTFeedCSIAndOSC(b *testing.B) {
	v := newVT()
	chunk := []byte("\x1b[?2026h\x1b[?25lhello world\x1b]9;4;1;50\x07\x1b[?25h\x1b[?2026l")
	v.Feed(chunk)
	v.Prune(v.pos)
	b.ReportAllocs()
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v.Feed(chunk)
		v.Prune(v.pos)
	}
}

func BenchmarkOutputTimesSmall(b *testing.B) {
	var ts outputTimes
	now := time.Now()
	for i := 0; i < b.N; i++ {
		ts.record(int64(i*141), int64(i*141+141), now)
	}
}
