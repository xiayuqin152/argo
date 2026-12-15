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
	dedupe := scanDedupe{items: items, cutoffDay: cutoffDay}

	// Item 0: mainPath hit ErrNativeUsageReset and now has 0 records/errors.
	st0, changed0, err := mergeItem(items[0], scanReadResult{reset: true, hasHead: true}, &dedupe, cutoffDay, todayDay, loc)
	if err != nil || !changed0 || len(st0.IDs) != 0 || len(st0.Errors) != 0 {
		t.Fatalf("reset mergeItem: st=%+v changed=%v err=%v", st0, changed0, err)
	}
	// Item 1: forkPath is read fresh and claims k1 and err-dup because mainPath released them!
	res1 := readItem(t.Context(), items[1])
	st1, _, err := mergeItem(items[1], res1, &dedupe, cutoffDay, todayDay, loc)
	if err != nil {
		t.Fatalf("fork mergeItem: %v", err)
	}
	if len(st1.IDs) != 2 || len(st1.Buckets) != 1 || st1.Buckets[0].Output != 999 {
		t.Fatalf("fork did not claim released k1 after main reset: ids=%+v buckets=%+v", st1.IDs, st1.Buckets)
	}
	if len(st1.Errors) != 1 || st1.Errors[0].Kind != providers.UpstreamQuota {
		t.Fatalf("fork did not claim released error after main reset: %+v", st1.Errors)
	}
}

func TestScanCountsSurvivingClaudeFork(t *testing.T) {
	for _, mode := range []string{"warm", "restart", "bad-line", "replace"} {
		t.Run(mode, func(t *testing.T) {
			base := t.TempDir()
			claude := filepath.Join(base, "claude")
			dir := filepath.Join(claude, "projects", "-work-proj-a")
			original := filepath.Join(dir, "01-original.jsonl")
			fork := filepath.Join(dir, "02-fork.jsonl")
			unrelated := filepath.Join(dir, "03-unrelated.jsonl")
			stamp := fixedNow().Add(-time.Minute).Format(time.RFC3339)
			const model, cwd = "vendor/model-a", "/work/proj-a"
			pad := line(map[string]any{"type": "user", "message": map[string]any{"content": strings.Repeat("x", headBytes)}})
			shared := claudeRecord("shared", stamp, cwd, model, 100, 0, 8, 4)
			writeFile(t, original, pad+shared+claudeRecord("shared", stamp, cwd, model, 100, 20, 8, 4))
			if mode == "bad-line" {
				pad += `{"type":"assistant","message":{"usage":broken}}` + "\n"
			}
			writeFile(t, fork, pad+shared)
			writeFile(t, unrelated, claudeRecord("unrelated", stamp, cwd, model, 7, 2, 0, 0))
			svc := newTestService(t, claude, filepath.Join(base, "codex"), "")
			scan(t, svc)
			appendFile(t, fork, claudeRecord("shared", stamp, cwd, model, 100, 30, 8, 4))
			scan(t, svc)
			if got := svc.Summary(1).Today; got.Input != 107 || got.Output != 22 || got.Requests != 2 {
				t.Fatalf("while both copies exist: %+v", got)
			}
			reopen := func() {
				t.Helper()
				if err := svc.Flush(); err != nil {
					t.Fatal(err)
				}
				var err error
				svc, err = New(svc.opts)
				if err != nil {
					t.Fatal(err)
				}
			}
			unrelatedState := svc.files[unrelated]
			if mode == "restart" {
				reopen()
			}
			want := Bucket{Input: 107, Output: 32, CacheRead: 8, CacheWrite: 4, Requests: 2, Total: 151}
			if mode == "replace" {
				writeFile(t, original, claudeRecord("replacement", stamp, cwd, model, 6, 0, 0, 0))
				want.Input += 6
				want.Requests++
				want.Total += 6
			} else if err := os.Remove(original); err != nil {
				t.Fatal(err)
			}
			scan(t, svc)
			got := svc.Summary(1)
			if got.Today != want {
				t.Fatalf("after original deletion: surviving fork usage: got %+v, want %+v", got.Today, want)
			}
			if mode == "bad-line" && (len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], filepath.Base(fork))) {
				t.Fatalf("missing malformed line warning: %v", got.Warnings)
			}
			if mode != "restart" && svc.files[unrelated] != unrelatedState {
				t.Fatal("owner deletion rebuilt an unrelated transcript")
			}
			reopen()
			scan(t, svc)
			if got := svc.Summary(1).Today; got != want {
				t.Fatalf("after flushing and reopening: got %+v, want %+v", got, want)
			}
		})
	}
}

func TestScanSuccessiveForkOwners(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "claude")
	dir := filepath.Join(home, "projects", "-work")
	a, b, c := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl"), filepath.Join(dir, "c.jsonl")
	record := func(id string, in, out int64) string {
		return claudeRecord(id, fixedNow().Format(time.RFC3339), "/work", "A", in, out, 0, 0)
	}
	shared := record("shared", 100, 10)
	pad := line(map[string]any{"type": "user", "text": strings.Repeat("x", headBytes)})
	writeFile(t, a, shared)
	writeFile(t, b, pad+shared+record("b-only", 5, 1))
	writeFile(t, c, shared+record("shared", 100, 60))
	svc := newTestService(t, home, filepath.Join(base, "codex"), "")
	check := func(want Bucket) {
		t.Helper()
		scan(t, svc)
		if got := svc.Summary(1).Today; got != want {
			t.Fatalf("surviving copies: got %+v, want %+v", got, want)
		}
	}
	initial := Bucket{Input: 105, Output: 11, Requests: 2, Total: 116}
	check(initial)
	appendFile(t, b, shared+record("b-only", 5, 1))
	check(initial)
	if n := len(svc.files[b].Duplicates); n != 1 {
		t.Fatalf("repeated copy stored %d times, want 1", n)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	// A split line for an earlier message arrives on B just as A vanishes.
	// The append alone lacks the original input and cannot replace it.
	appendFile(t, b, record("shared", 0, 40))
	check(Bucket{Input: 105, Output: 41, Requests: 2, Total: 146})
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	check(Bucket{Input: 100, Output: 60, Requests: 1, Total: 160})
	if err := os.Remove(c); err != nil {
		t.Fatal(err)
	}
	check(Bucket{})
}

func TestPruneHelpersZeroAllocWhenNothingExpired(t *testing.T) {
	loc := fixedNow().Location()
	today := dayNumber(fixedNow(), loc)
	cutoff := today - 30

	buckets := []aggregate{{Day: today, Model: "m", CWD: "/w", Input: 10, Requests: 1}}
	ids := []fileID{{Day: today, Hash: 12345}}
	errs := []UpstreamError{
		{At: fixedNow(), Kind: providers.UpstreamQuota, Model: "m"},
		{At: fixedNow().Add(-24 * time.Hour), Kind: providers.UpstreamQuota, Model: "m"},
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
	oldErr := UpstreamError{At: fixedNow().AddDate(0, 0, -40), Kind: providers.UpstreamQuota}
	mixed := []UpstreamError{errs[0], oldErr, errs[1]}
	mixedOrig := append([]UpstreamError(nil), mixed...)
	kept, changed := pruneUpstreamErrors(mixed, cutoff, loc)
	if !changed || len(kept) != 2 || kept[0] != errs[0] || kept[1] != errs[1] {
		t.Fatalf("pruneUpstreamErrors mixed: changed=%v kept=%+v", changed, kept)
	}
	for i := range mixedOrig {
		if mixed[i] != mixedOrig[i] {
			t.Fatalf("pruneUpstreamErrors mutated input slice at %d: %+v != %+v", i, mixed[i], mixedOrig[i])
		}
	}
}

func TestWarmScanModelOnlyAppendAndIncompleteTail(t *testing.T) {
	codex := t.TempDir()
	path := filepath.Join(codex, "sessions", "rollout.jsonl")
	stamp := fixedNow().Format(time.RFC3339)
	padding := line(map[string]string{"type": "response_item", "data": strings.Repeat("x", headBytes)})
	writeFile(t, path, padding+codexTurn(stamp, "/work", "A"))
	svc := newTestService(t, t.TempDir(), codex, "")
	scan(t, svc)
	last := codexTokens(stamp, 50, 10, 5)
	appendFile(t, path, codexTurn(stamp, "/work", "B")+strings.TrimSuffix(last, "\n"))
	scan(t, svc)
	if err := svc.Flush(); err != nil {
		t.Fatal(err)
	}
	st := svc.files[path]
	if saved := readCacheFile(t, svc.statePath).Files[path]; saved.Model != "B" || saved.Offset != st.Offset || saved.Offset >= st.Size {
		t.Errorf("model-only append lost its cursor: saved=%+v in-memory=%+v", saved, st)
	}
	scan(t, svc)
	if svc.files[path] != st {
		t.Error("unchanged partial line re-read")
	}
	appendFile(t, path, "\n")
	scan(t, svc)
	if got := svc.Summary(1).ByModel; len(got) != 1 || got[0].Name != "B" || got[0].Requests != 1 || got[0].Total != 55 {
		t.Fatalf("completed tail: %+v", got)
	}
}

func TestWarmScanReplacementAfterDiscovery(t *testing.T) {
	codex := t.TempDir()
	path := filepath.Join(codex, "sessions", "rollout.jsonl")
	stamp := fixedNow().Format(time.RFC3339)
	pad := line(map[string]string{"type": "progress", "data": strings.Repeat("x", headBytes)})
	writeFile(t, path, pad+codexTokens(stamp, 1, 0, 7))
	svc := newTestService(t, t.TempDir(), codex, "")
	defer svc.Close()
	scan(t, svc)
	appendFile(t, path, codexTokens(stamp, 1, 0, 3))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	it := scanItem{home: svc.opts.Homes[1], path: path, info: info, prev: svc.files[path]}
	it.action = classify(path, it.prev, info, time.Time{})
	if it.action != actionAppend {
		t.Fatal("expected a normal append before replacement")
	}
	legacy := *it.prev
	legacy.Identity = fileIdentity{}
	if classify(path, &legacy, info, time.Time{}) != actionReset {
		t.Fatal("resumed from an index without file identity")
	}
	// The directory entry changes after classification but before open.
	writeFile(t, path+".new", pad+codexTokens(stamp, 1, 0, 2)+codexTokens(stamp, 1, 0, 3))
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
	got := readItem(t.Context(), it)
	if got.readErr != nil || !got.reset || len(got.records) != 2 || got.records[0].Output != 2 || got.records[1].Output != 3 {
		t.Fatalf("used a cursor from another file: %+v", got)
	}
	day := dayNumber(fixedNow(), svc.loc)
	st, _, err := mergeItem(it, got, &scanDedupe{}, day, day, svc.loc)
	if err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat(path)
	if err != nil || classify(path, st, current, time.Time{}) != actionKeep {
		t.Fatalf("replacement cursor did not retain the opened file identity: %v", err)
	}
}

func TestWarmScanRebuildsCumulativeOnlyCursor(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "sessions", "rollout.jsonl")
	stamp := fixedNow().Format(time.RFC3339)
	writeFile(t, path, codexTokensCumulative(stamp, 10, 5, 7, 10, 5, 7))
	svc := newTestService(t, t.TempDir(), home, "")
	scan(t, svc)
	svc.Close()
	// The previous v6 index kept the balance but no per-call split.
	old := readCacheFile(t, svc.statePath)
	old.Files[path].Codex = &providers.CodexTotal{Total: 17}
	old.Files[path].Buckets[0].Input += 17
	old.Files[path].Buckets[0].Requests++
	writeFile(t, svc.statePath, line(old))
	resumed, err := New(svc.opts)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	scan(t, resumed)
	if got := resumed.Summary(1).Today; got.Input != 5 || got.Output != 7 || got.CacheRead != 5 || got.Requests != 1 {
		t.Fatalf("stale charge reused without a per-call split: %+v", got)
	}
}

func TestScanRetriesUnreadableSurvivingFork(t *testing.T) {
	home := t.TempDir()
	owner := filepath.Join(home, "projects", "-w", "a.jsonl")
	fork := filepath.Join(home, "projects", "-w", "b.jsonl")
	stamp := fixedNow().Format(time.RFC3339)
	shared := claudeRecord("copied", stamp, "/work", "A", 10, 0, 0, 0)
	writeFile(t, owner, shared)
	writeFile(t, fork, shared+claudeRecord("unique", stamp, "/work", "A", 20, 0, 0, 0))
	svc := newTestService(t, home, t.TempDir(), "")
	scan(t, svc)
	if err := os.Remove(owner); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(fork, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(fork); err == nil {
		f.Close()
		t.Skip("user can still read mode 000")
	}
	scan(t, svc)
	if got := svc.Summary(1); len(got.Warnings) != 1 || got.Today.Input != 20 || got.Today.Requests != 1 {
		t.Errorf("failed fork read lost independent calls: %+v warnings=%v", got.Today, got.Warnings)
	}
	if err := os.Chmod(fork, 0600); err != nil {
		t.Fatal(err)
	}
	scan(t, svc)
	if got := svc.Summary(1); len(got.Warnings) != 0 || got.Today.Input != 30 || got.Today.Requests != 2 {
		t.Fatalf("fork retry: %+v warnings=%v", got.Today, got.Warnings)
	}
}
