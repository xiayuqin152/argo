package usagestats

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestWarmScanReusesFileStatePointersAndNeverMutatesPrev(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("p", 2*headBytes)}})
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)

	activePath := filepath.Join(claude, "projects", "-work-proj-a", "active.jsonl")
	expiredPath := filepath.Join(claude, "projects", "-work-proj-a", "expired.jsonl")
	zeroExpiredPath := filepath.Join(claude, "projects", "-work-proj-a", "zero-expired.jsonl")

	writeFile(t, activePath, pad+
		claudeRecord("m1", stamp, "/work/proj-a", "vendor/model-a", 10, 20, 30, 40)+
		claudeUpstreamError("e1", stamp, "vendor/model-a", "API Error: Request rejected (429) · upstream account quota usage limit has been reached"))
	writeFile(t, expiredPath, claudeRecord("old", "2026-09-01T12:00:00+08:00", "/work/proj-a", "vendor/model-a", 1, 2, 3, 4))
	writeFile(t, zeroExpiredPath, "")
	oldTime := time.Date(2026, 9, 1, 12, 0, 0, 0, fixedNow().Location())
	for _, p := range []string{expiredPath, zeroExpiredPath} {
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
	}

	svc := newTestService(t, claude, codex, "")
	scan(t, svc)

	activePtr1 := svc.files[activePath]
	expiredPtr1 := svc.files[expiredPath]
	zeroExpiredPtr1 := svc.files[zeroExpiredPath]
	if activePtr1 == nil || expiredPtr1 == nil || zeroExpiredPtr1 == nil {
		t.Fatalf("missing fileStates after first scan: %+v", svc.files)
	}

	// Second warm scan with no changes must reuse the exact same *fileState pointers.
	scan(t, svc)
	if svc.files[activePath] != activePtr1 {
		t.Fatal("warm scan allocated a new *fileState for unchanged actionKeep file")
	}
	if svc.files[expiredPath] != expiredPtr1 {
		t.Fatal("warm scan allocated a new *fileState for unchanged actionExpired file")
	}
	if svc.files[zeroExpiredPath] != zeroExpiredPtr1 {
		t.Fatal("warm scan allocated a new *fileState for unchanged 0-byte actionExpired file")
	}

	// Verify actionExpired is NOT reused when any of the 15 fields differs (e.g. non-empty Model).
	mutatedPrev := *expiredPtr1
	mutatedPrev.Model = "stale-model"
	info, err := os.Stat(expiredPath)
	if err != nil {
		t.Fatal(err)
	}
	if canReuseExpired(scanItem{
		home: Home{Path: claude, Engine: "claude", Label: "Claude Code"},
		path: expiredPath,
		info: info,
		prev: &mutatedPrev,
	}) {
		t.Fatal("canReuseExpired returned true despite non-empty Model field")
	}

	// Appending to activePath must NOT mutate activePtr1 or its slice backing arrays.
	oldIDsLen := len(activePtr1.IDs)
	oldErrsLen := len(activePtr1.Errors)
	oldBuckets := append([]aggregate(nil), activePtr1.Buckets...)
	oldIDs := append([]fileID(nil), activePtr1.IDs...)
	oldErrs := append([]UpstreamError(nil), activePtr1.Errors...)
	// Force extra spare capacity on prev slices to ensure append without clone would have overwritten them.
	activePtr1.IDs = append(make([]fileID, 0, oldIDsLen+4), oldIDs...)
	activePtr1.Errors = append(make([]UpstreamError, 0, oldErrsLen+4), oldErrs...)
	sentinelID := fileID{Day: 99999, Hash: 0xdeadbeef}
	sentinelErr := UpstreamError{Kind: "sentinel"}
	activePtr1.IDs[:cap(activePtr1.IDs)][oldIDsLen] = sentinelID
	activePtr1.Errors[:cap(activePtr1.Errors)][oldErrsLen] = sentinelErr

	appendFile(t, activePath,
		claudeRecord("m2", stamp, "/work/proj-a", "vendor/model-a", 5, 6, 7, 8)+
			claudeUpstreamError("e2", stamp, "vendor/model-a", "API Error: Request rejected (429) · upstream account quota usage limit has been reached"))
	scan(t, svc)

	if svc.files[activePath] == activePtr1 {
		t.Fatal("append scan reused old *fileState pointer instead of allocating fresh state")
	}
	if len(activePtr1.IDs) != oldIDsLen || activePtr1.IDs[:cap(activePtr1.IDs)][oldIDsLen] != sentinelID {
		t.Fatalf("append mutated previous *fileState.IDs backing array: %+v", activePtr1.IDs[:cap(activePtr1.IDs)])
	}
	if len(activePtr1.Errors) != oldErrsLen || activePtr1.Errors[:cap(activePtr1.Errors)][oldErrsLen] != sentinelErr {
		t.Fatalf("append mutated previous *fileState.Errors backing array: %+v", activePtr1.Errors[:cap(activePtr1.Errors)])
	}
	if len(activePtr1.Buckets) != len(oldBuckets) || activePtr1.Buckets[0] != oldBuckets[0] {
		t.Fatalf("append mutated previous *fileState.Buckets: got %+v want %+v", activePtr1.Buckets, oldBuckets)
	}

	// Verify Flush (json.NewEncoder) and loadCache round-trip.
	if err := svc.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	rawCache, err := os.ReadFile(svc.statePath)
	if err != nil || len(rawCache) == 0 || rawCache[len(rawCache)-1] != '\n' {
		t.Fatalf("saved cache missing trailing newline: len=%d err=%v", len(rawCache), err)
	}
	svc2, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	scan(t, svc2)
	s1, s2 := svc.Summary(7).Today, svc2.Summary(7).Today
	if s1 != s2 {
		t.Fatalf("cache round-trip mismatch: %+v != %+v", s1, s2)
	}
}

func TestWarmScanImmutabilityUnderRace(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("r", 2*headBytes)}})
	stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)

	p1 := filepath.Join(claude, "projects", "-work-proj-a", "s1.jsonl")
	p2 := filepath.Join(claude, "projects", "-work-proj-a", "s2.jsonl")
	writeFile(t, p1, pad+claudeRecord("r1", stamp, "/work/proj-a", "vendor/model-a", 10, 10, 0, 0))
	writeFile(t, p2, pad+claudeRecord("r2", stamp, "/work/proj-a", "vendor/model-a", 20, 20, 0, 0))

	svc := newTestService(t, claude, codex, "")
	scan(t, svc)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	// Concurrent readers (Summary, UpstreamStatus, Flush) exercising lock-free reads of published *fileState.
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				_ = svc.Summary(7)
				_ = svc.UpstreamStatus(7)
				_ = svc.Flush()
			}
		}()
	}

	for i := range 15 {
		if i%3 == 0 {
			appendFile(t, p1, claudeRecord("r-app-"+string(rune('a'+i)), stamp, "/work/proj-a", "vendor/model-a", 1, 2, 3, 4))
		}
		scan(t, svc)
	}
	cancel()
	wg.Wait()
}

func TestLazyDedupeParityAcrossForksDeltasAndResets(t *testing.T) {
	base := t.TempDir()
	claude, codex := filepath.Join(base, "claude"), filepath.Join(base, "codex")
	pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("d", 2*headBytes)}})
	stamp1 := "2026-11-02T10:00:00+08:00"
	stamp2 := "2026-11-02T10:00:05+08:00"

	mainPath := filepath.Join(claude, "projects", "-work-proj-a", "01-main.jsonl")
	forkPath := filepath.Join(claude, "projects", "-work-proj-a", "02-fork.jsonl")
	const model = "kiro/claude-sonnet-4-5"

	writeFile(t, mainPath, pad+
		claudeRecord("k1", stamp1, "/work/proj-a", model, 10, 0, 100, 0)+
		claudeUpstreamError("err-dup", stamp1, model, "API Error: Request rejected (429) · upstream account quota usage limit has been reached"))
	writeFile(t, forkPath, pad+
		claudeRecord("k1", stamp1, "/work/proj-a", model, 10, 0, 100, 0)+
		claudeUpstreamError("err-dup", stamp1, model, "API Error: Request rejected (429) · upstream account quota usage limit has been reached"))

	svc := newTestService(t, claude, codex, "")
	scan(t, svc)

	// Append split-message delta (r.Delta == true) to BOTH main and fork.
	// Only main owns k1, so only main's increase (output +250) must be counted.
	appendFile(t, mainPath, claudeRecord("k1", stamp2, "/work/proj-a", model, 10, 250, 100, 0))
	appendFile(t, forkPath, claudeRecord("k1", stamp2, "/work/proj-a", model, 10, 999, 100, 0))
	scan(t, svc)

	got := svc.Summary(1).Today
	if got.Requests != 1 || got.Input != 10 || got.Output != 250 || got.CacheRead != 100 {
		t.Fatalf("delta dedupe mismatch: got %+v, want req=1 in=10 out=250 read=100", got)
	}
	if up := svc.UpstreamStatus(1); up.Errors != 1 {
		t.Fatalf("error dedupe mismatch: got %d, want 1", up.Errors)
	}

	// Simulate mid-read reset (res.reset == true) on mainPath yielding 0 records:
	// mergeItem must drop mainPath's old ownership from lazy scanDedupe immediately
	// so a subsequent file in the same scan can claim k1 and err-dup.
	loc := fixedNow().Location()
	todayDay := dayNumber(fixedNow(), loc)
	cutoffDay := todayDay - (historyDays - 1)
	mainInfo, err := os.Stat(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	forkInfo, err := os.Stat(forkPath)
	if err != nil {
		t.Fatal(err)
	}
	home := Home{Path: claude, Engine: "claude", Label: "Claude Code"}
	items := []scanItem{
		{home: home, path: mainPath, info: mainInfo, prev: svc.files[mainPath], action: actionAppend},
		{home: home, path: forkPath, info: forkInfo, prev: nil, action: actionReset},
	}
	dedupe := scanDedupe{items: items, cutoffDay: cutoffDay, loc: loc}

	// Item 0: mainPath hit ErrNativeUsageReset and now has 0 records/errors.
	st0, changed0, err := mergeItem(items[0], scanReadResult{reset: true, hasHead: true}, &dedupe, cutoffDay, todayDay, loc)
	if err != nil || !changed0 || len(st0.IDs) != 0 || len(st0.Errors) != 0 {
		t.Fatalf("reset mergeItem: st=%+v changed=%v err=%v", st0, changed0, err)
	}
	// Item 1: forkPath is read fresh and claims k1 and err-dup because mainPath released them!
	res1 := readItem(items[1])
	st1, _, err := mergeItem(items[1], res1, &dedupe, cutoffDay, todayDay, loc)
	if err != nil {
		t.Fatalf("fork mergeItem: %v", err)
	}
	if len(st1.IDs) != 1 || len(st1.Buckets) != 1 || st1.Buckets[0].Output != 999 {
		t.Fatalf("fork did not claim released k1 after main reset: ids=%+v buckets=%+v", st1.IDs, st1.Buckets)
	}
	if len(st1.Errors) != 1 || st1.Errors[0].Kind != providers.UpstreamQuota {
		t.Fatalf("fork did not claim released error after main reset: %+v", st1.Errors)
	}
}

func TestPruneHelpersZeroAllocWhenNothingExpired(t *testing.T) {
	loc := fixedNow().Location()
	today := dayNumber(fixedNow(), loc)
	cutoff := today - 30

	buckets := []aggregate{{Day: today, Model: "m", CWD: "/w", Input: 10, Requests: 1}}
	ids := []fileID{{Day: today, Hash: 12345}}
	errs := []UpstreamError{
		{At: fixedNow(), Kind: providers.UpstreamQuota, Model: "m", Key: "k1"},
		{At: fixedNow().Add(-24 * time.Hour), Kind: providers.UpstreamQuota, Model: "m", Key: "k2"},
	}

	if got, changed := pruneBuckets(buckets, cutoff); changed || len(got) != 1 {
		t.Fatalf("pruneBuckets unexpected change: %v %+v", changed, got)
	}
	if got, changed := pruneIDs(ids, cutoff); changed || len(got) != 1 {
		t.Fatalf("pruneIDs unexpected change: %v %+v", changed, got)
	}
	if got, changed := pruneUpstreamErrors(errs, cutoff, loc); changed || len(got) != 2 {
		t.Fatalf("pruneUpstreamErrors unexpected change: %v %+v", changed, got)
	}

	allocs := testing.AllocsPerRun(100, func() {
		_, _ = pruneBuckets(buckets, cutoff)
		_, _ = pruneIDs(ids, cutoff)
		_, _ = pruneUpstreamErrors(errs, cutoff, loc)
	})
	if allocs != 0 {
		t.Fatalf("prune helpers allocated %.1f times when nothing expired, want 0", allocs)
	}

	// Verify pruning removes expired entries without mutating the input slice.
	oldErr := UpstreamError{At: fixedNow().AddDate(0, 0, -40), Kind: providers.UpstreamQuota, Key: "expired"}
	mixed := []UpstreamError{errs[0], oldErr, errs[1]}
	mixedOrig := append([]UpstreamError(nil), mixed...)
	kept, changed := pruneUpstreamErrors(mixed, cutoff, loc)
	if !changed || len(kept) != 2 || kept[0].Key != "k1" || kept[1].Key != "k2" {
		t.Fatalf("pruneUpstreamErrors mixed: changed=%v kept=%+v", changed, kept)
	}
	for i := range mixedOrig {
		if mixed[i] != mixedOrig[i] {
			t.Fatalf("pruneUpstreamErrors mutated input slice at %d: %+v != %+v", i, mixed[i], mixedOrig[i])
		}
	}
}
