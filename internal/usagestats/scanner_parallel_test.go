package usagestats

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestParallelScanDedupeParityWithSerial(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("x", 2*headBytes)}})
	stamp := fixedNow().Add(-5 * time.Minute).Format(time.RFC3339)
	oldTime := time.Date(2026, 9, 1, 12, 0, 0, 0, fixedNow().Location())

	// Create 24 transcripts spanning Claude (with shared/forked IDs + split deltas + duplicate errors),
	// Codex, and expired transcripts.
	var claudePaths []string
	for i := range 16 {
		p := filepath.Join(claude, "projects", "-work-proj-a", fmt.Sprintf("%02d-session.jsonl", i))
		claudePaths = append(claudePaths, p)
		var sb strings.Builder
		sb.WriteString(pad)
		// Unique message per file.
		sb.WriteString(claudeRecord(fmt.Sprintf("uniq-%02d", i), stamp, "/work/proj-a", "vendor/model-a", 10+int64(i), 20, 30, 40))
		// Shared message across every pair of files (even file owns it, odd file is a fork).
		sb.WriteString(claudeRecord(fmt.Sprintf("shared-%02d", i/2), stamp, "/work/proj-a", "vendor/model-a", 100, int64(50+i), 200, 0))
		// Split delta line for the shared message.
		sb.WriteString(claudeRecord(fmt.Sprintf("shared-%02d", i/2), fixedNow().Add(-4*time.Minute).Format(time.RFC3339), "/work/proj-a", "vendor/model-a", 100, int64(80+i), 200, 0))
		// Duplicate upstream error across every pair.
		sb.WriteString(claudeUpstreamError(fmt.Sprintf("err-%02d", i/2), stamp, "vendor/model-a", "API Error: Request rejected (429) · upstream account quota usage limit has been reached"))
		writeFile(t, p, sb.String())
	}
	for i := range 4 {
		p := filepath.Join(codex, "sessions", "2026", "11", "02", fmt.Sprintf("rollout-%02d.jsonl", i))
		writeFile(t, p, codexMeta(stamp, "/work/proj-b", "gpt-5")+codexTokens(stamp, 50, 10, 25))
	}
	for i := range 4 {
		p := filepath.Join(claude, "projects", "-work-proj-a", fmt.Sprintf("old-%02d.jsonl", i))
		writeFile(t, p, claudeRecord(fmt.Sprintf("old-%02d", i), "2026-09-01T12:00:00+08:00", "/work/proj-a", "vendor/model-a", 1, 1, 1, 1))
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	runWithProcs := func(procs int) (Summary, UpstreamStatus, map[string]*fileState) {
		prev := runtime.GOMAXPROCS(procs)
		defer runtime.GOMAXPROCS(prev)

		svc := newTestService(t, claude, codex, "")
		scan(t, svc)
		// Also test parallel needClassify + parallel append by appending to multiple transcripts.
		return svc.Summary(7), svc.UpstreamStatus(7), svc.files
	}

	serialSum, serialUp, serialFiles := runWithProcs(1)
	parallelSum, parallelUp, parallelFiles := runWithProcs(4)

	if serialSum.Today != parallelSum.Today {
		t.Fatalf("Today mismatch: serial=%+v parallel=%+v", serialSum.Today, parallelSum.Today)
	}
	if serialUp.Errors != parallelUp.Errors || len(serialUp.ByKind) != len(parallelUp.ByKind) {
		t.Fatalf("UpstreamStatus mismatch: serial=%+v parallel=%+v", serialUp, parallelUp)
	}
	if len(serialFiles) != len(parallelFiles) {
		t.Fatalf("file count mismatch: serial=%d parallel=%d", len(serialFiles), len(parallelFiles))
	}
	for p, sf := range serialFiles {
		pf := parallelFiles[p]
		if pf == nil {
			t.Fatalf("parallel missing file %s", p)
		}
		if len(sf.IDs) != len(pf.IDs) || len(sf.Buckets) != len(pf.Buckets) || len(sf.Errors) != len(pf.Errors) {
			t.Fatalf("file %s ownership mismatch: serial(ids=%d b=%d e=%d) parallel(ids=%d b=%d e=%d)",
				filepath.Base(p), len(sf.IDs), len(sf.Buckets), len(sf.Errors), len(pf.IDs), len(pf.Buckets), len(pf.Errors))
		}
		for i := range sf.Buckets {
			if sf.Buckets[i] != pf.Buckets[i] {
				t.Fatalf("file %s bucket[%d] mismatch: serial=%+v parallel=%+v", filepath.Base(p), i, sf.Buckets[i], pf.Buckets[i])
			}
		}
	}

	// Now verify multi-file incremental append parity (triggers parallel classifySlow + parallel readItem).
	prevProcs := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prevProcs)
	svcPar := newTestService(t, claude, codex, "")
	scan(t, svcPar)

	runtime.GOMAXPROCS(1)
	svcSer := newTestService(t, claude, codex, "")
	scan(t, svcSer)

	for i := range 8 {
		appendFile(t, claudePaths[i], claudeRecord(fmt.Sprintf("app-%02d", i), fixedNow().Format(time.RFC3339), "/work/proj-a", "vendor/model-a", 7, 11, 13, 17))
	}

	runtime.GOMAXPROCS(1)
	scan(t, svcSer)
	runtime.GOMAXPROCS(4)
	scan(t, svcPar)

	if svcSer.Summary(7).Today != svcPar.Summary(7).Today {
		t.Fatalf("append parity mismatch: serial=%+v parallel=%+v", svcSer.Summary(7).Today, svcPar.Summary(7).Today)
	}
}

func TestParallelScanCancellationNoGoroutineLeak(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
	pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("c", 2*headBytes)}})

	for i := range 40 {
		p := filepath.Join(claude, "projects", "-work-proj-a", fmt.Sprintf("cancel-%02d.jsonl", i))
		var sb strings.Builder
		sb.WriteString(pad)
		for j := range 20 {
			sb.WriteString(claudeRecord(fmt.Sprintf("m-%02d-%02d", i, j), stamp, "/work/proj-a", "vendor/model-a", 1, 2, 3, 4))
		}
		writeFile(t, p, sb.String())
	}

	svc := newTestService(t, claude, codex, "")
	runtime.GC()
	baseline := runtime.NumGoroutine()

	// 1. Pre-canceled context returns context.Canceled immediately.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if err := svc.Scan(cctx); err != context.Canceled {
		t.Fatalf("pre-canceled Scan = %v, want context.Canceled", err)
	}

	// 2. Mid-scan cancellation across repeated attempts must never deadlock or leak goroutines.
	for attempt := range 8 {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(attempt+1)*200*time.Microsecond)
		_ = svc.Scan(ctx)
		cancel()
	}

	// Give runtime a brief moment for any exiting goroutines to finish unwinding.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= baseline+2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > baseline+2 {
		t.Fatalf("goroutine leak after parallel scan cancellations: before=%d after=%d", baseline, after)
	}
}

func TestParallelScanNativeUsageResetHandoff(t *testing.T) {
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
	pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("z", 2*headBytes)}})

	// Create 4 files so parallel sliding window (len(ioIndices) > 1) is exercised.
	p0 := filepath.Join(claude, "projects", "-work-proj-a", "00-reset.jsonl")
	p1 := filepath.Join(claude, "projects", "-work-proj-a", "01-peer.jsonl")
	p2 := filepath.Join(claude, "projects", "-work-proj-a", "02-other.jsonl")
	p3 := filepath.Join(claude, "projects", "-work-proj-a", "03-other.jsonl")

	writeFile(t, p0, pad+claudeRecord("handoff-msg", stamp, "/work/proj-a", "vendor/model-a", 10, 20, 0, 0))
	writeFile(t, p1, pad+claudeRecord("peer-init", stamp, "/work/proj-a", "vendor/model-a", 5, 5, 0, 0))
	writeFile(t, p2, pad+claudeRecord("p2-init", stamp, "/work/proj-a", "vendor/model-a", 1, 1, 0, 0))
	writeFile(t, p3, pad+claudeRecord("p3-init", stamp, "/work/proj-a", "vendor/model-a", 1, 1, 0, 0))

	svc := newTestService(t, claude, codex, "")
	scan(t, svc)

	// Force p0 into a simulated mid-read truncation/reset:
	// First capture a stale os.FileInfo (larger than Offset so classify chooses actionAppend),
	// then truncate p0 on disk to empty before readItem runs, so providers.UsageScanner.Read()
	// returns ErrNativeUsageReset!
	appendFile(t, p0, claudeRecord("temp", stamp, "/work/proj-a", "vendor/model-a", 1, 1, 0, 0))
	appendFile(t, p1, claudeRecord("handoff-msg", stamp, "/work/proj-a", "vendor/model-a", 10, 20, 0, 0))
	appendFile(t, p2, claudeRecord("p2-more", stamp, "/work/proj-a", "vendor/model-a", 2, 2, 0, 0))
	appendFile(t, p3, claudeRecord("p3-more", stamp, "/work/proj-a", "vendor/model-a", 3, 3, 0, 0))

	info0, err := os.Stat(p0)
	if err != nil {
		t.Fatal(err)
	}
	info1, err := os.Stat(p1)
	if err != nil {
		t.Fatal(err)
	}
	// Truncate p0 on disk AFTER stat so readItem sees file size < offset -> ErrNativeUsageReset!
	writeFile(t, p0, "")

	home := Home{Path: claude, Engine: "claude", Label: "Claude Code"}
	loc := fixedNow().Location()
	todayDay := dayNumber(fixedNow(), loc)
	cutoffDay := todayDay - (historyDays - 1)

	it0 := scanItem{home: home, path: p0, info: info0, prev: svc.files[p0], action: actionAppend}
	it1 := scanItem{home: home, path: p1, info: info1, prev: svc.files[p1], action: actionAppend}
	items := []scanItem{it0, it1}
	dedupe := scanDedupe{items: items, cutoffDay: cutoffDay}

	// Simulate parallel readItem calls completing out-of-order (it1 read before it0),
	// then merged strictly in order (0 then 1).
	res1 := readItem(t.Context(), it1)
	res0 := readItem(t.Context(), it0)
	if !res0.reset {
		t.Fatalf("expected ErrNativeUsageReset on truncated p0, got res0=%+v", res0)
	}

	st0, _, err := mergeItem(it0, res0, &dedupe, cutoffDay, todayDay, loc)
	if err != nil {
		t.Fatalf("mergeItem p0: %v", err)
	}
	if len(st0.IDs) != 0 || len(st0.Buckets) != 0 {
		t.Fatalf("expected empty state for truncated p0, got ids=%+v buckets=%+v", st0.IDs, st0.Buckets)
	}

	st1, _, err := mergeItem(it1, res1, &dedupe, cutoffDay, todayDay, loc)
	if err != nil {
		t.Fatalf("mergeItem p1: %v", err)
	}
	// p1 must have claimed handoff-msg (input 5+10=15, output 5+20=25, requests 2)!
	if len(st1.Buckets) != 1 || st1.Buckets[0].Input != 15 || st1.Buckets[0].Output != 25 || st1.Buckets[0].Requests != 2 {
		t.Fatalf("p1 failed to claim handoff-msg after p0 ErrNativeUsageReset: %+v", st1.Buckets)
	}
}

func TestScanWorkerLimit(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(0))
	for _, tc := range []struct{ procs, want int }{{1, 1}, {3, 3}, {16, 8}} {
		runtime.GOMAXPROCS(tc.procs)
		if got := scanWorkerCount(); got != tc.want {
			t.Fatalf("GOMAXPROCS=%d: got %d workers, want %d", tc.procs, got, tc.want)
		}
	}
}
