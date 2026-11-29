package server

import (
	"encoding/json"
	"testing"

	"loom/internal/ptyd"
)

func TestPageEventCommandTextState(t *testing.T) {
	for _, state := range []string{"", "complete", "normalized", "truncated"} {
		block := ptyd.Block{Seq: 7, State: "done", Command: "echo 中文", CommandTextState: state}
		for _, ev := range []ptyd.Event{
			{Type: "block", Block: &block},
			{Type: "snapshot", Blocks: []ptyd.Block{block}},
			{Type: "snapshot", Resume: true, Blocks: []ptyd.Block{block}},
		} {
			data, err := json.Marshal(pageEvent(&ev))
			if err != nil {
				t.Fatal(err)
			}
			var page struct {
				Block  ptyd.Block   `json:"block"`
				Blocks []ptyd.Block `json:"blocks"`
			}
			if err := json.Unmarshal(data, &page); err != nil {
				t.Fatal(err)
			}
			got := page.Block
			if ev.Type == "snapshot" {
				got = page.Blocks[0]
			}
			if got.Command != block.Command || got.CommandTextState != state {
				t.Fatalf("page %s lost state %q: %s", ev.Type, state, data)
			}
		}
	}
}
