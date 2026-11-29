package usagestats

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestScanManyTranscripts is the performance guard for the first scan: with a
// thousand files the call that starts the scanner must return immediately and
// the scan itself must finish in reasonable time. The measured durations are
// printed for the feature report.
func TestScanManyTranscripts(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	for i := 0; i < 600; i++ {
		path := filepath.Join(claude, "projects", fmt.Sprintf("-work-%d", i%20), fmt.Sprintf("s%d.jsonl", i))
		text := claudeRecord(fmt.Sprintf("m-%d", i), "2026-11-02T10:00:00+08:00", fmt.Sprintf("/work/proj-%d", i%20), "claude-sonnet-4-5-20250929", 100, 20, 10, 5) +
			claudeRecord(fmt.Sprintf("m-%d-b", i), "2026-11-01T10:00:00+08:00", fmt.Sprintf("/work/proj-%d", i%20), "claude-sonnet-4-5-20250929", 50, 10, 0, 0) +
			claudeRecord(fmt.Sprintf("m-%d-c", i), "2026-11-02T11:00:00+08:00", fmt.Sprintf("/work/proj-%d", i%20), "claude-sonnet-4-5-20250929", 30, 5, 0, 0) +
			line(map[string]any{"type": "user", "timestamp": "2026-11-02T09:00:00+08:00", "message": map[string]any{"role": "user", "content": "hello"}})
		writeFile(t, path, text)
	}
	for i := 0; i < 600; i++ {
		path := filepath.Join(codex, "sessions", "2026", "11", "02", fmt.Sprintf("rollout-%d.jsonl", i))
		text := codexMeta("2026-11-02T10:00:00+08:00", fmt.Sprintf("/work/proj-%d", i%20), "gpt-5-codex") +
			codexTurn("2026-11-02T10:00:00+08:00", fmt.Sprintf("/work/proj-%d", i%20), "gpt-5-codex") +
			codexTokens("2026-11-02T10:10:00+08:00", 1000, 200, 100) +
			codexTokens("2026-11-01T10:10:00+08:00", 1000, 200, 100)
		writeFile(t, path, text)
	}
	svc, err := New(Options{
		StateFile: filepath.Join(base, "state", "usage-stats.json"),
		Location:  fixedNow().Location(), Now: fixedNow,
		Homes: []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	svc.Start(t.Context())
	started := time.Since(start)
	if started > 250*time.Millisecond {
		t.Fatalf("Start blocked for %v", started)
	}
	deadline := time.Now().Add(30 * time.Second)
	for svc.Summary(7).Scanning {
		if time.Now().After(deadline) {
			t.Fatal("first scan did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
	elapsed := time.Since(start)
	svc.Close()
	sum := svc.Summary(7)
	cacheBytes, buckets, ids := int64(0), 0, 0
	if info, err := os.Stat(filepath.Join(base, "state", "usage-stats.json")); err == nil {
		cacheBytes = info.Size()
	}
	svc.mu.RLock()
	for _, st := range svc.files {
		buckets += len(st.Buckets)
		ids += len(st.IDs)
	}
	svc.mu.RUnlock()
	t.Logf("Start returned in %v; first scan of 1200 transcripts: %v; %d events, %d buckets, %d ids, cache %d bytes, %d tokens",
		started, elapsed, sum.Totals.Requests, buckets, ids, cacheBytes, sum.Totals.Total)
	if elapsed > 30*time.Second {
		t.Fatalf("first scan took %v", elapsed)
	}
	if sum.Totals.Requests != 3000 {
		t.Fatalf("requests: %d", sum.Totals.Requests)
	}
}
