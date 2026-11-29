package server

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/hostres"
)

// UD-09: a fork that ended within 30 s of its start, before a reply of its
// own, never started. Replies a native fork copied from its source are older
// than the launch and do not count.
func TestEarlyEndMarksAForkThatNeverStarted(t *testing.T) {
	start := time.Date(2026, 11, 1, 11, 35, 47, 0, time.UTC)
	fork := model.Manifest{ID: "f", ForkRunID: "src"}
	reply := func(at time.Time) []model.Agent {
		return []model.Agent{{Entries: []model.Entry{{Time: at, Role: "assistant", Text: "好"}}}}
	}
	for _, c := range []struct {
		name string
		m    model.Manifest
		snap model.Snapshot
		want int // seconds; -1 for nil
	}{
		{"fork ended at 4 s", fork, model.Snapshot{Launched: start, Ended: start.Add(4100 * time.Millisecond)}, 4},
		{"under a second", fork, model.Snapshot{Launched: start, Ended: start.Add(300 * time.Millisecond)}, 0},
		{"copied reply before the launch", fork, model.Snapshot{Launched: start, Ended: start.Add(10 * time.Second), Agents: reply(start.Add(-time.Hour))}, 10},
		{"replied", fork, model.Snapshot{Launched: start, Ended: start.Add(10 * time.Second), Agents: reply(start.Add(5 * time.Second))}, -1},
		{"ran 30 s", fork, model.Snapshot{Launched: start, Ended: start.Add(earlyEndWindow)}, -1},
		{"still running", fork, model.Snapshot{Launched: start}, -1},
		{"not a fork", model.Manifest{ID: "f"}, model.Snapshot{Launched: start, Ended: start.Add(4 * time.Second)}, -1},
	} {
		got := earlyEnd(c.m, c.snap)
		if c.want < 0 && got != nil || c.want >= 0 && (got == nil || got.Seconds != c.want) {
			t.Errorf("%s: %+v, want %d", c.name, got, c.want)
		}
	}
}

// FT74-01: the notice quotes the same sentence the page shows; both read one
// fixture.
func TestEndTextMatchesThePage(t *testing.T) {
	data, err := os.ReadFile("../../mac/Tests/LoomKitTests/Fixtures/end-texts.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Cases []struct {
			EndReason string              `json:"endReason"`
			ExitCode  *int                `json:"exitCode"`
			EndMemory *hostres.MemoryView `json:"endMemory"`
			Long      string              `json:"long"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &f); err != nil || len(f.Cases) == 0 {
		t.Fatal(err, len(f.Cases))
	}
	for _, c := range f.Cases {
		if got := endText(c.EndReason, c.ExitCode, c.EndMemory); got != c.Long {
			t.Errorf("%s/%v: %q, want %q", c.EndReason, c.ExitCode, got, c.Long)
		}
	}
}
