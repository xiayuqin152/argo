package providers

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/perfmode"
)

func ecoCodexManualSessions(tb testing.TB, count int) []ManualSession {
	tb.Helper()
	tb.Cleanup(func() { perfmode.Refresh() })
	tb.Setenv(perfmode.EnvVar, string(perfmode.Eco))
	perfmode.Refresh()

	dir := tb.TempDir()
	// Keep the pending question after substantial output, as in a long rollout.
	output := encoded0(native("response_item", object{
		"type": "function_call_output", "call_id": "unused", "output": strings.Repeat("x", 8<<10),
	}, 1))
	history := strings.Repeat(output, 16)
	list := make([]ManualSession, 0, count)
	for i := range count {
		id := fmt.Sprintf("codex-%02d", i)
		path := filepath.Join(dir, id+".jsonl")
		question := call("ask-"+id, "request_user_input", object{"questions": []any{object{"question": "Continue?"}}}, 2)
		records := encoded0(codexMeta(id, "", "")) + history + encoded0(question)
		if err := os.WriteFile(path, []byte(records), 0600); err != nil {
			tb.Fatal(err)
		}
		list = append(list, ManualSession{Engine: "codex", ID: id, Transcript: path})
	}
	return list
}

func refreshEcoCodexManualSessions(tails *ManualTails, list []ManualSession, seen map[string]bool) int {
	waiting := 0
	for _, session := range list {
		snap, ok := tails.Snapshot(session)
		if ok && len(snap.Agents) == 1 && snap.Agents[0].ID == session.ID {
			ask := snap.Agents[0].Ask
			if ask != nil && ask.ID == "ask-"+session.ID {
				waiting++
				if seen != nil {
					seen[session.ID] = true
				}
			}
		}
	}
	tails.workers.Wait()
	return waiting
}

func TestManualTailsEcoCodexOverflow(t *testing.T) {
	list := ecoCodexManualSessions(t, ecoMaxManualTails+1)
	var scans atomic.Int64
	release := make(chan struct{})
	tails := ManualTails{reader: func(ctx context.Context, f *os.File) io.Reader {
		scans.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return f
	}}
	t.Cleanup(tails.Close)
	for _, session := range list {
		tails.Snapshot(session)
	}
	close(release)
	tails.workers.Wait()
	if got := scans.Load(); got != ecoMaxManualTails {
		t.Fatalf("started %d cold reads concurrently, want %d", got, ecoMaxManualTails)
	}
	if got := refreshEcoCodexManualSessions(&tails, list, nil); got != ecoMaxManualTails {
		t.Fatalf("overflow warmup: %d/%d questions visible", got, ecoMaxManualTails)
	}
	for round := range 3 {
		if got := refreshEcoCodexManualSessions(&tails, list, nil); got != len(list) {
			t.Fatalf("refresh %d: %d/%d questions visible", round+1, got, len(list))
		}
	}
	if got := scans.Load(); got != int64(len(list)) {
		t.Fatalf("unchanged transcripts read %d times, want %d", got, len(list))
	}

	overflow := list[len(list)-1]
	appendFile(t, overflow.Transcript, encoded(t, native("response_item", object{
		"type": "function_call_output", "call_id": "ask-" + overflow.ID, "output": "answered",
	}, 3)))
	if snap, ok := tails.Snapshot(overflow); !ok || len(snap.Agents) != 1 || snap.Agents[0].Ask != nil {
		t.Fatalf("overflow question was not cleared on answer: ok=%v, agents=%+v", ok, snap.Agents)
	}
}

func TestManualTailsEcoCodexEviction(t *testing.T) {
	list := ecoCodexManualSessions(t, ecoMaxManualTails+2)
	var scans atomic.Int64
	tails := ManualTails{reader: func(_ context.Context, f *os.File) io.Reader {
		scans.Add(1)
		return f
	}}
	t.Cleanup(tails.Close)
	refreshEcoCodexManualSessions(&tails, list[:ecoMaxManualTails], nil)
	refreshEcoCodexManualSessions(&tails, list[:ecoMaxManualTails+1], nil)
	seen := make(map[string]bool)
	before := scans.Load()
	for round := range 4 {
		if got := refreshEcoCodexManualSessions(&tails, list, seen); got < ecoMaxManualTails {
			t.Fatalf("refresh %d: %d/%d questions visible", round+1, got, len(list))
		}
	}
	if len(seen) != len(list) || scans.Load()-before > 4 {
		t.Fatalf("overflow eviction: %d/%d questions observed, %d cold scans over 4 rounds", len(seen), len(list), scans.Load()-before)
	}
	if got := len(tails.tails); got != ecoMaxManualTails+1 {
		t.Fatalf("retained %d tails, want %d", got, ecoMaxManualTails+1)
	}
}

func TestManualTailsEcoOrderedBatches(t *testing.T) {
	list := ecoCodexManualSessions(t, 2*ecoMaxManualTails+1)
	var release chan struct{}
	tails := ManualTails{reader: func(ctx context.Context, f *os.File) io.Reader {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return f
	}}
	t.Cleanup(tails.Close)
	// Every cold read takes longer than one pass over the list. An earlier
	// miss must not discard the next batch before its callers get to see it.
	seen := make(map[string]bool)
	for range 4 {
		release = make(chan struct{})
		for _, session := range list {
			snap, ok := tails.Snapshot(session)
			if ok && len(snap.Agents) == 1 && snap.Agents[0].Ask != nil && snap.Agents[0].Ask.ID == "ask-"+session.ID {
				seen[session.ID] = true
			}
		}
		close(release)
		tails.workers.Wait()
		if len(tails.tails) > ecoMaxManualTails+1 {
			t.Fatalf("eco retained %d tails", len(tails.tails))
		}
	}
	if len(seen) != len(list) {
		t.Fatalf("observed %d/%d pending questions across four ordered passes", len(seen), len(list))
	}
}

func BenchmarkManualTailsEcoCodexRefresh(b *testing.B) {
	for _, count := range []int{ecoMaxManualTails, ecoMaxManualTails + 1} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			list := ecoCodexManualSessions(b, count)
			var scans atomic.Int64
			tails := ManualTails{reader: func(_ context.Context, f *os.File) io.Reader {
				scans.Add(1)
				return f
			}}
			b.Cleanup(tails.Close)
			refreshEcoCodexManualSessions(&tails, list[:ecoMaxManualTails], nil)
			refreshEcoCodexManualSessions(&tails, list, nil)
			before := scans.Load()
			waiting := 0
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				waiting += refreshEcoCodexManualSessions(&tails, list, nil)
			}
			b.StopTimer()
			b.ReportMetric(float64(scans.Load()-before)/float64(b.N), "cold-scans/round")
			b.ReportMetric(float64(waiting)/float64(b.N), "questions/round")
		})
	}
}
