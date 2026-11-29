package usagestats

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func readCacheFile(t *testing.T, path string) cacheFile {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c cacheFile
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRetentionSkipsExpiredFilesAndKeepsWindow(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	oldPath := filepath.Join(claude, "projects", "-work", "old.jsonl")
	// Invalid JSON proves the file was never decoded: an expired file must
	// only be stat'ed, not read.
	writeFile(t, oldPath, "this would be a corrupt transcript\n")
	oldStamp := time.Date(2026, 10, 1, 12, 0, 0, 0, fixedNow().Location())
	if err := os.Chtimes(oldPath, oldStamp, oldStamp); err != nil {
		t.Fatal(err)
	}
	boundary := filepath.Join(claude, "projects", "-work", "current.jsonl")
	writeFile(t, boundary,
		claudeRecord("edge-in", "2026-10-03T12:00:00+08:00", "/work/proj-a", "m1", 1, 0, 0, 0)+
			claudeRecord("edge-out", "2026-10-02T12:00:00+08:00", "/work/proj-a", "m1", 9, 0, 0, 0)+
			claudeRecord("today", "2026-11-02T12:00:00+08:00", "/work/proj-a", "m1", 2, 0, 0, 0),
	)
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)

	if st := svc.files[oldPath]; st == nil || st.Offset != int64(len("this would be a corrupt transcript\n")) || len(st.Buckets) != 0 || len(st.IDs) != 0 {
		t.Fatalf("expired file state: %+v", st)
	}
	got := svc.Summary(31)
	if got.FirstDay != "2026-10-03" {
		t.Fatalf("first day: %s", got.FirstDay)
	}
	if got.Totals.Input != 3 || got.Today.Input != 2 {
		t.Fatalf("window totals: %+v today %+v", got.Totals, got.Today)
	}
	for _, w := range got.Warnings {
		t.Fatalf("expired file was decoded: %s", w)
	}
}

func TestCacheWriteThrottleFlushAndClose(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s.jsonl")
	writeFile(t, cf, claudeRecord("a", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 10, 0, 0, 0))
	state := filepath.Join(base, "state", "usage-stats.json")
	svc, err := New(Options{
		StateFile: state, Location: fixedNow().Location(), Now: fixedNow,
		CacheWriteInterval: time.Hour,
		Homes:              []Home{{Path: claude, Engine: "claude", Label: "Claude Code"}, {Path: codex, Engine: "codex", Label: "Codex"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	first := readCacheFile(t, state)
	firstOffset := first.Files[cf].Offset
	if firstOffset == 0 {
		t.Fatal("first scan did not write the cache")
	}

	appendFile(t, cf, claudeRecord("b", "2026-11-02T11:00:00+08:00", "/work/proj-a", "m1", 20, 0, 0, 0))
	scan(t, svc)
	if got := readCacheFile(t, state).Files[cf].Offset; got != firstOffset {
		t.Fatalf("cache was rewritten inside the throttle: %d != %d", got, firstOffset)
	}
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	flushed := readCacheFile(t, state).Files[cf].Offset
	if flushed == firstOffset {
		t.Fatal("Flush did not write the new offset")
	}

	appendFile(t, cf, claudeRecord("c", "2026-11-02T12:00:00+08:00", "/work/proj-a", "m1", 30, 0, 0, 0))
	scan(t, svc)
	svc.Close()
	if got := readCacheFile(t, state).Files[cf].Offset; got == flushed {
		t.Fatal("Close did not flush the final change")
	}
}

func TestNewForkBeforeOriginalDoesNotDoubleCount(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	original := filepath.Join(claude, "projects", "-work", "b.jsonl")
	record := claudeRecord("shared", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 100, 0, 0, 0)
	writeFile(t, original, record)
	svc := newTestService(t, claude, codex, "")
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Input != 100 || got.Requests != 1 {
		t.Fatalf("original: %+v", got)
	}
	// The fork sorts before the original; stable ownership keeps the already
	// counted message with the original file instead of double counting.
	fork := filepath.Join(claude, "projects", "-work", "a.jsonl")
	writeFile(t, fork, record)
	scan(t, svc)
	if got := svc.Summary(1).Today; got.Input != 100 || got.Requests != 1 {
		t.Fatalf("fork doubled: %+v", got)
	}
	if st := svc.files[fork]; st == nil || len(st.Buckets) != 0 {
		t.Fatalf("duplicate fork contribution: %+v", st)
	}
}

func TestCacheIsAggregatedNotPerEvent(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	cf := filepath.Join(claude, "projects", "-work", "s.jsonl")
	writeFile(t, cf,
		claudeRecord("a", "2026-11-02T10:00:00+08:00", "/work/proj-a", "m1", 10, 0, 0, 0)+
			claudeRecord("b", "2026-11-02T11:00:00+08:00", "/work/proj-a", "m1", 20, 0, 0, 0),
	)
	state := filepath.Join(base, "state", "usage-stats.json")
	svc := newTestService(t, claude, codex, "")
	svc.statePath = state
	scan(t, svc)
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(`"events"`)) {
		t.Fatalf("cache still stores events: %s", b)
	}
	st := readCacheFile(t, state).Files[cf]
	if st == nil || len(st.Buckets) != 1 || st.Buckets[0].Requests != 2 || st.Buckets[0].Input != 30 || len(st.IDs) != 2 {
		t.Fatalf("aggregate: %+v", st)
	}
}
