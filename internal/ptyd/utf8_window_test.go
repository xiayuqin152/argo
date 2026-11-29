package ptyd

import (
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func TestScreenDropsIncompleteFirstRune(t *testing.T) {
	t.Parallel()
	r := newRing(4)
	r.Write([]byte{0xd8, 0x9b, 'A', 'x', 'x'}) // retains 9b 41 78 78
	term := &terminal{replay: r, meta: Info{Cols: 20, Rows: 2}}
	got := term.screen()
	if lines := strings.Join(got.Lines, "\n"); !strings.Contains(lines, "Axx") {
		t.Fatalf("continuation byte became a control sequence instead of text: %q", lines)
	}
}

func TestSearchSnapshotAlignsFirstRuneAndOffsets(t *testing.T) {
	t.Parallel()
	r := newRing(16)
	raw := append([]byte(strings.Repeat("x", 10)), 0xd8, 0x9b)
	raw = append(raw, []byte("NEEDLE"+strings.Repeat("y", 9))...)
	r.Write(raw)
	term := &terminal{replay: r, vt: newVT()}
	raw, start, modes := term.searchSnapshot()
	matches, total, err := searchReplay(raw, start, modes, SearchOptions{Query: "NEEDLE", CaseSensitive: true}, 1)
	if err != nil || total != 1 || len(matches) != 1 {
		t.Fatalf("search: matches=%+v total=%d err=%v", matches, total, err)
	}
	if !utf8.Valid(raw) || matches[0].Text != "NEEDLE"+strings.Repeat("y", 9) || matches[0].Offset != 12 {
		t.Fatalf("misaligned search window: raw=%q start=%d match=%+v", raw, start, matches[0])
	}
}

func TestSearchSnapshotDropsIncompleteTrailingRune(t *testing.T) {
	t.Parallel()
	term := &terminal{replay: newRing(32), vt: newVT()}
	term.replay.Write(append([]byte("NEEDLE"), 0xe4)) // first byte of 中
	raw, start, modes := term.searchSnapshot()
	matches, total, err := searchReplay(raw, start, modes, SearchOptions{Query: "NEEDLE", CaseSensitive: true}, 1)
	if err != nil || total != 1 || len(matches) != 1 {
		t.Fatalf("search: matches=%+v total=%d err=%v", matches, total, err)
	}
	if !utf8.Valid(raw) || matches[0].Text != "NEEDLE" || matches[0].Offset != 0 {
		t.Fatalf("partial rune reached search context: raw=%q match=%+v", raw, matches[0])
	}
}

func TestFailedBlockTailDoesNotCutInitialRune(t *testing.T) {
	t.Parallel()
	const markC = "\x1b]133;C\x07"
	const markD = "\x1b]133;D;1\x07"
	output := strings.Repeat("A", 9) + "中" + strings.Repeat("B", 65524)
	stream := markC + output + markD
	term := &terminal{replay: newRing(len(stream) + 1), vt: newVT(), clients: map[*client]struct{}{}}
	term.cond = sync.NewCond(&term.mu)
	term.replay.Write([]byte(stream))
	term.vt.Feed([]byte(stream))
	failures := term.applyMarksLocked(term.vt.marks)
	if len(failures) != 1 {
		t.Fatalf("failures = %d, want 1", len(failures))
	}
	got := failures[0].Output
	if !utf8.ValidString(got) || strings.HasPrefix(got, "中") || !strings.HasPrefix(got, "B") || len(got) > 64<<10 {
		t.Fatalf("invalid 64 KiB failure tail: valid=%v len=%d prefix=%q", utf8.ValidString(got), len(got), got[:min(len(got), 8)])
	}
}
