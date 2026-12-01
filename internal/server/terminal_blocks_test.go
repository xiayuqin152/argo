package server

import (
	"testing"

	"loom/internal/ptyd"
)

// The page's command-block contract (docs/api.md v1.22): a block event passes
// the ptyd Block through unchanged, and a snapshot always carries "blocks",
// as an empty array when the terminal has none.
func TestPageEventCommandBlocks(t *testing.T) {
	t.Parallel()
	code := 7
	ev := ptyd.Event{Type: "block", Block: &ptyd.Block{Seq: 3, State: "done", Command: "ls", Exit: &code}}
	m, ok := pageEvent(&ev).(pageBlockEvent)
	if !ok || m.Type != "block" {
		t.Fatalf("block event: %#v", pageEvent(&ev))
	}
	b := m.Block
	if b == nil || b.Seq != 3 || b.State != "done" || b.Command != "ls" || b.Exit == nil || *b.Exit != 7 {
		t.Fatalf("block payload: %#v", m.Block)
	}
	if got := pageEvent(&ptyd.Event{Type: "block"}); got != nil {
		t.Fatalf("block event without a block: %#v", got)
	}

	snap, ok := pageEvent(&ptyd.Event{Type: "snapshot", Offset: 12, Blocks: []ptyd.Block{{Seq: 1, State: "prompt", Prompt: 10}}}).(pageSnapshotEvent)
	if !ok || snap.Type != "snapshot" || snap.Offset != int64(12) {
		t.Fatalf("snapshot: %#v", snap)
	}
	blocks := snap.Blocks
	if len(blocks) != 1 || blocks[0].Seq != 1 || blocks[0].Prompt != 10 {
		t.Fatalf("snapshot blocks: %#v", snap.Blocks)
	}
	emptySnap, ok := pageEvent(&ptyd.Event{Type: "snapshot"}).(pageSnapshotEvent)
	if !ok || emptySnap.Blocks == nil || len(emptySnap.Blocks) != 0 {
		t.Fatalf("a snapshot without blocks must carry []: %#v", emptySnap.Blocks)
	}
}
