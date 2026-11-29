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
	m, ok := pageEvent(&ev).(map[string]any)
	if !ok || m["type"] != "block" {
		t.Fatalf("block event: %#v", pageEvent(&ev))
	}
	b, ok := m["block"].(*ptyd.Block)
	if !ok || b.Seq != 3 || b.State != "done" || b.Command != "ls" || b.Exit == nil || *b.Exit != 7 {
		t.Fatalf("block payload: %#v", m["block"])
	}
	if got := pageEvent(&ptyd.Event{Type: "block"}); got != nil {
		t.Fatalf("block event without a block: %#v", got)
	}

	snap, ok := pageEvent(&ptyd.Event{Type: "snapshot", Offset: 12, Blocks: []ptyd.Block{{Seq: 1, State: "prompt", Prompt: 10}}}).(map[string]any)
	if !ok || snap["type"] != "snapshot" || snap["offset"] != int64(12) {
		t.Fatalf("snapshot: %#v", snap)
	}
	blocks, ok := snap["blocks"].([]ptyd.Block)
	if !ok || len(blocks) != 1 || blocks[0].Seq != 1 || blocks[0].Prompt != 10 {
		t.Fatalf("snapshot blocks: %#v", snap["blocks"])
	}
	empty, ok := pageEvent(&ptyd.Event{Type: "snapshot"}).(map[string]any)["blocks"].([]ptyd.Block)
	if !ok || empty == nil || len(empty) != 0 {
		t.Fatalf("a snapshot without blocks must carry []: %#v", empty)
	}
}
