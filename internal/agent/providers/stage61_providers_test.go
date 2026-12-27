//go:build linux || darwin

package providers

import (
	"context"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func stage61ResetTaskUsageCache() {
	invalidateTaskUsageCache()
}

func TestStage61TaskUsageCacheAndWarmup(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	oldUsage, oldHost := readTaskUsage, sampleHostTaskUsage
	t.Cleanup(func() {
		readTaskUsage, sampleHostTaskUsage = oldUsage, oldHost
		stage61ResetTaskUsageCache()
	})
	writeTaskFixture(t, TaskMeta{ID: "stage61-queued", CLI: "claude", Engine: "claude", Status: TaskQueued, Created: time.Now(), Workdir: dir}, "queued")

	limits := TaskLimits{Total: 10, MaxCPU: 0.75, MaxMem: 0.50}

	// Without an admission, concurrent and sequential callers share one
	// 500ms cached sample through the singleflight gate.
	var mu sync.Mutex
	calls := 0
	sampleHostTaskUsage = func(context.Context) (TaskUsage, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		return TaskUsage{CPU: 10 + float64(n-1)*50, Mem: 20}, nil
	}
	readTaskUsage = defaultReadTaskUsage
	stage61ResetTaskUsageCache()

	const workers = 8
	start := make(chan struct{})
	var wg sync.WaitGroup
	results := make([]TaskUsage, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = defaultReadTaskUsage(context.Background())
		}(i)
	}
	close(start)
	wg.Wait()
	if calls != 1 {
		t.Fatalf("concurrent readers sampled host %d times, want 1", calls)
	}
	for i := range results {
		if errs[i] != nil || results[i] != (TaskUsage{CPU: 10, Mem: 20}) {
			t.Fatalf("reader %d = %+v, %v", i, results[i], errs[i])
		}
	}
	again, err := defaultReadTaskUsage(context.Background())
	if err != nil || again != results[0] || calls != 1 {
		t.Fatalf("sequential reuse = %+v, %v (sample calls %d)", again, err, calls)
	}

	// admitted() invalidates the 500ms cache, so the next task is gate-checked
	// on a fresh reading and cannot start on the pre-admission sample.
	mu.Lock()
	calls = 0
	mu.Unlock()
	sampleHostTaskUsage = func(context.Context) (TaskUsage, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return TaskUsage{CPU: 10, Mem: 20}, nil
		}
		return TaskUsage{CPU: 95, Mem: 80}, nil
	}
	stage61ResetTaskUsageCache()
	a := admission{limits: limits}
	if r, msg, err := a.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("first gate = %q %q %v", r, msg, err)
	}
	a.admitted()
	r, msg, err := a.gate(context.Background())
	if err != nil || r != QueueCPU || !strings.Contains(msg, "CPU 占用 95.0% 超过派活上限 75%") {
		t.Fatalf("gate after admission = %q %q %v", r, msg, err)
	}
	if calls != 2 {
		t.Fatalf("host sampled %d times across an admission, want 2", calls)
	}

	// Only a repeated read-only inquiry inside the window reuses the sample;
	// after the window expires a new sample is taken.
	mu.Lock()
	calls = 0
	mu.Unlock()
	sampleHostTaskUsage = func(context.Context) (TaskUsage, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		return TaskUsage{CPU: float64(n), Mem: 10}, nil
	}
	stage61ResetTaskUsageCache()
	a3 := admission{limits: limits}
	if r, msg, err := a3.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("window first gate = %q %q %v", r, msg, err)
	}
	if r, msg, err := a3.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("window second gate = %q %q %v", r, msg, err)
	}
	if calls != 1 {
		t.Fatalf("repeated gate sampled host %d times, want 1", calls)
	}
	stage61ResetTaskUsageCache()
	a4 := admission{limits: limits}
	if r, msg, err := a4.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("invalidated gate = %q %q %v", r, msg, err)
	}
	if calls != 2 {
		t.Fatalf("invalidated cache sampled host %d times, want 2", calls)
	}

	// The cold warmup samples hostres before .queue.lock is taken. Restore
	// the production hooks so hostres's cold 500ms baseline really runs.
	readTaskUsage, sampleHostTaskUsage = defaultReadTaskUsage, defaultSampleHostTaskUsage
	stage61ResetTaskUsageCache()
	warmDone := make(chan struct{})
	go func() {
		warmTaskUsage(context.Background(), drainCallerScope{})
		close(warmDone)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case taskUsageGate <- struct{}{}:
			<-taskUsageGate
			if time.Now().After(deadline) {
				t.Fatal("warmup never entered the host sample")
			}
			time.Sleep(time.Millisecond)
			continue
		default:
			goto sampling
		}
	}
sampling:
	locked := make(chan error, 1)
	go func() { locked <- withQueueLock(func() error { return nil }) }()
	select {
	case err := <-locked:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(100 * time.Millisecond):
		close(warmDone)
		t.Fatal("warmup held .queue.lock while sampling")
	}
	select {
	case <-warmDone:
		t.Fatal("warmup finished before the lock check; host baseline was not cold")
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case <-warmDone:
	case <-time.After(3 * time.Second):
		t.Fatal("warmup did not finish")
	}
	taskUsageCache.mu.Lock()
	warmed := !taskUsageCache.at.IsZero()
	taskUsageCache.mu.Unlock()
	if !warmed {
		t.Fatal("warmup did not store a sample")
	}

	// Replacing readTaskUsage keeps the test contract: warmup never calls the
	// hook and admission resamples after each admission.
	stage61ResetTaskUsageCache()
	hookReads := 0
	readTaskUsage = func(context.Context) (TaskUsage, error) {
		hookReads++
		return TaskUsage{CPU: 2, Mem: 2}, nil
	}
	warmTaskUsage(context.Background(), drainCallerScope{})
	if hookReads != 0 {
		t.Fatalf("warmup called a replaced readTaskUsage %d times", hookReads)
	}
	hookAdmit := admission{limits: limits}
	if r, msg, err := hookAdmit.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("hook gate = %q %q %v", r, msg, err)
	}
	hookAdmit.admitted()
	if r, msg, err := hookAdmit.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("hook gate after admission = %q %q %v", r, msg, err)
	}
	if hookReads != 2 {
		t.Fatalf("replaced readTaskUsage reads = %d, want 2", hookReads)
	}

	// Replacing only sampleHostTaskUsage also skips warmup.
	readTaskUsage = defaultReadTaskUsage
	hostReads := 0
	sampleHostTaskUsage = func(context.Context) (TaskUsage, error) {
		hostReads++
		return TaskUsage{CPU: 3, Mem: 3}, nil
	}
	stage61ResetTaskUsageCache()
	warmTaskUsage(context.Background(), drainCallerScope{})
	if hostReads != 0 {
		t.Fatalf("warmup called a replaced sampleHostTaskUsage %d times", hostReads)
	}
}

func stage61WriteRaw(t *testing.T, path, data string) int64 {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return int64(len(data))
}

func stage61AppendRaw(t *testing.T, path, data string) int64 {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(data); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func stage61CodexTitleEntry(home string) (codexTitleEntry, bool) {
	path := filepath.Join(home, "session_index.jsonl")
	codexTitleCache.Lock()
	ent, ok := codexTitleCache.byPath[path]
	codexTitleCache.Unlock()
	return ent, ok
}

func stage61WaitCodexTitles(t *testing.T, home string, wantSize int64) (map[string]string, codexTitleEntry) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		titles := CodexThreadTitles(home)
		if ent, ok := stage61CodexTitleEntry(home); ok && ent.stamp.Size == wantSize && ent.names != nil {
			return titles, ent
		}
		if time.Now().After(deadline) {
			ent, _ := stage61CodexTitleEntry(home)
			t.Fatalf("title cache did not settle at size %d (stamp size %d, offset %d)", wantSize, ent.stamp.Size, ent.offset)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func stage61TitleHashes(content []byte) ([32]byte, [32]byte) {
	var head, tail [32]byte
	n := min(len(content), codexTitleHashSpan)
	head = sha256.Sum256(content[:n])
	tail = sha256.Sum256(content[len(content)-n:])
	return head, tail
}

func TestStage61CodexThreadTitlesIncremental(t *testing.T) {
	line := func(id, title string) string {
		return `{"id":"` + id + `","thread_name":"` + title + `"}` + "\n"
	}

	home := t.TempDir()
	path := filepath.Join(home, "session_index.jsonl")
	initial := line("a", "Alpha") + line("b", "Beta")
	size := stage61WriteRaw(t, path, initial)
	first, ent := stage61WaitCodexTitles(t, home, size)
	if first["a"] != "Alpha" || first["b"] != "Beta" || len(first) != 2 {
		t.Fatalf("initial titles = %v", first)
	}
	if ent.offset != size {
		t.Fatalf("initial offset = %d, want %d", ent.offset, size)
	}
	if !ent.stable {
		t.Fatal("cached title entry was not marked stable")
	}
	wantHead, wantTail := stage61TitleHashes([]byte(initial))
	if ent.headHash != wantHead || ent.tailHash != wantTail {
		t.Fatalf("initial hashes = %x/%x, want %x/%x", ent.headHash, ent.tailHash, wantHead, wantTail)
	}

	// Appending a complete row merges into a fresh snapshot; the map returned
	// before the append must not change.
	appended := line("c", "Gamma")
	size = stage61AppendRaw(t, path, appended)
	second, ent := stage61WaitCodexTitles(t, home, size)
	if second["a"] != "Alpha" || second["b"] != "Beta" || second["c"] != "Gamma" || len(second) != 3 {
		t.Fatalf("appended titles = %v", second)
	}
	if len(first) != 2 {
		t.Fatalf("previous snapshot was mutated: %v", first)
	}
	if ent.offset != size {
		t.Fatalf("appended offset = %d, want %d", ent.offset, size)
	}
	wantHead, wantTail = stage61TitleHashes([]byte(initial + appended))
	if ent.headHash != wantHead || ent.tailHash != wantTail {
		t.Fatalf("appended hashes = %x/%x, want %x/%x", ent.headHash, ent.tailHash, wantHead, wantTail)
	}

	// A changed tail with the same 4 KiB head and a larger size must fall
	// back to a full read rather than merge onto the stale cached titles.
	home2 := t.TempDir()
	path2 := filepath.Join(home2, "session_index.jsonl")
	headLine := `{"id":"head","thread_name":"` + strings.Repeat("h", 3000) + `"}` + "\n"
	const tailPrefix = `{"id":"tail","thread_name":"`
	oldTailTitle := strings.Repeat("y", 2000)
	oldContent := headLine + tailPrefix + oldTailTitle + `"}` + "\n"
	oldSize := stage61WriteRaw(t, path2, oldContent)
	titles, ent := stage61WaitCodexTitles(t, home2, oldSize)
	if titles["tail"] != oldTailTitle || len(titles) != 2 {
		t.Fatalf("large initial titles = %v", titles)
	}
	keep := codexTitleHashSpan - (len(headLine) + len(tailPrefix))
	if keep <= 0 || keep >= len(oldTailTitle) {
		t.Fatalf("bad fixture split keep=%d", keep)
	}
	newTailTitle := strings.Repeat("y", keep) + strings.Repeat("z", len(oldTailTitle)-keep)
	newContent := headLine + tailPrefix + newTailTitle + `"}` + "\n" + line("extra", "Epsilon")
	newSize := stage61WriteRaw(t, path2, newContent)
	if newSize <= oldSize {
		t.Fatalf("rewrite size %d must exceed old offset %d", newSize, oldSize)
	}
	titles, _ = stage61WaitCodexTitles(t, home2, newSize)
	if titles["head"] != strings.Repeat("h", 3000) || titles["tail"] != newTailTitle || titles["extra"] != "Epsilon" || len(titles) != 3 {
		t.Fatalf("tail-rewrite titles = %v", titles)
	}

	// Truncation falls back to reading from 0.
	truncated := line("only", "Only")
	smallSize := stage61WriteRaw(t, path2, truncated)
	titles, _ = stage61WaitCodexTitles(t, home2, smallSize)
	if titles["only"] != "Only" || len(titles) != 1 {
		t.Fatalf("truncated titles = %v", titles)
	}

	// Replacement by rename (new inode) reads the new file from its start.
	replacePath := path2 + ".new"
	replacement := line("new", "New")
	if err := os.WriteFile(replacePath, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacePath, path2); err != nil {
		t.Fatal(err)
	}
	titles, _ = stage61WaitCodexTitles(t, home2, int64(len(replacement)))
	if titles["new"] != "New" || len(titles) != 1 {
		t.Fatalf("replaced titles = %v", titles)
	}

	// An unterminated final row is returned like the whole-file reader, and
	// completing it plus a new row reads from the last complete newline.
	home3 := t.TempDir()
	path3 := filepath.Join(home3, "session_index.jsonl")
	firstLine := line("a", "Alpha")
	partial := firstLine + `{"id":"b","thread_name":"Beta"}`
	partialSize := stage61WriteRaw(t, path3, partial)
	titles, ent = stage61WaitCodexTitles(t, home3, partialSize)
	if titles["a"] != "Alpha" || titles["b"] != "Beta" || len(titles) != 2 {
		t.Fatalf("partial titles = %v", titles)
	}
	if ent.offset != int64(len(firstLine)) {
		t.Fatalf("partial offset = %d, want %d", ent.offset, len(firstLine))
	}
	newSize = stage61AppendRaw(t, path3, "\n"+line("c", "Gamma"))
	titles, ent = stage61WaitCodexTitles(t, home3, newSize)
	if titles["a"] != "Alpha" || titles["b"] != "Beta" || titles["c"] != "Gamma" || len(titles) != 3 {
		t.Fatalf("completed partial titles = %v", titles)
	}
	if ent.offset != newSize {
		t.Fatalf("completed offset = %d, want %d", ent.offset, newSize)
	}

	// An unstable current stamp or a cache entry not written under a stable
	// stamp must re-read from 0 rather than merge onto cached titles.
	home4 := t.TempDir()
	path4 := filepath.Join(home4, "session_index.jsonl")
	prefix := line("a", "Alpha")
	full := prefix + line("b", "Beta")
	fullSize := stage61WriteRaw(t, path4, full)
	f, err := os.Open(path4)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	stamp := StampTranscript(info)
	prefixStamp := stamp
	prefixStamp.Size = int64(len(prefix))
	head, tail := stage61TitleHashes([]byte(prefix))
	for _, tc := range []struct {
		name         string
		stable       bool
		cachedStable bool
	}{
		{"unstable current stamp", false, true},
		{"unstable cached entry", true, false},
	} {
		cached := codexTitleEntry{
			stable: tc.cachedStable, stamp: prefixStamp, offset: int64(len(prefix)),
			headHash: head, tailHash: tail, names: map[string]string{"a": "Alpha", "stale": "Stale"},
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		names, offset, _, _, err := codexThreadTitlesRead(f, fullSize, cached, stamp, tc.stable)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if names["a"] != "Alpha" || names["b"] != "Beta" || names["stale"] != "" || len(names) != 2 || offset != fullSize {
			t.Fatalf("%s: titles=%v offset=%d, want full read of %d", tc.name, names, offset, fullSize)
		}
	}
}

func TestStage61CodexUnboundDiscoveryInterval(t *testing.T) {
	if codexUnboundDiscoverEvery != time.Second {
		t.Fatalf("codexUnboundDiscoverEvery = %v, want 1s", codexUnboundDiscoverEvery)
	}
	if codexUnboundFreshWindow != 15*time.Second {
		t.Fatalf("codexUnboundFreshWindow = %v, want 15s", codexUnboundFreshWindow)
	}
}

func TestStage61CodexUnboundDiscoveryThrottle(t *testing.T) {
	if isolate(t) {
		return
	}
	oldInterval := codexUnboundDiscoverEvery
	oldRebind := codexRebindEvery
	t.Cleanup(func() {
		codexUnboundDiscoverEvery = oldInterval
		codexRebindEvery = oldRebind
	})
	codexUnboundDiscoverEvery = time.Hour
	codexRebindEvery = time.Hour

	m, home := codexRebindRun(t, "stage61-unbound")
	m.Created = time.Now().Add(-codexUnboundFreshWindow - time.Second)
	const unboundSource = "Send the first message in Codex to begin observing native activity"
	var loader Loader
	first := loader.Load(m)
	if first.Source != unboundSource {
		t.Fatalf("initial unbound source = %q", first.Source)
	}
	if !loader.state.rebound.IsZero() {
		t.Fatalf("unbound discovery polluted state.rebound: %v", loader.state.rebound)
	}
	if loader.state.unboundChecked.IsZero() {
		t.Fatal("successful empty discovery did not record unboundChecked")
	}

	// A rollout opened inside the unbound throttle window is not discovered
	// by a poll; the previous unbound result is kept.
	path, hold := codexRollout(t, home, "late")
	hold()
	second, ok := loader.Refresh(m)
	if !ok || second.Source != unboundSource {
		t.Fatalf("refresh inside throttle window: ok=%v source=%q", ok, second.Source)
	}
	if b := BindExplicit(m); b.SessionID != "" {
		t.Fatalf("discovery wrote a binding inside the throttle window: %+v", b)
	}

	// Once the interval elapses the same Loader discovers and binds the rollout.
	codexUnboundDiscoverEvery = 0
	want, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	third, ok := loader.Refresh(m)
	if !ok || third.Source != want || len(third.Agents) == 0 || third.Agents[0].ID != "late" {
		t.Fatalf("refresh after throttle window: ok=%v source=%q agents=%+v", ok, third.Source, third.Agents)
	}
	if b := BindExplicit(m); b.SessionID != "late" {
		t.Fatalf("binding after discovery = %+v", b)
	}
}

func TestStage61CodexUnboundFreshLaunchDiscoversImmediately(t *testing.T) {
	if isolate(t) {
		return
	}
	oldInterval := codexUnboundDiscoverEvery
	t.Cleanup(func() { codexUnboundDiscoverEvery = oldInterval })
	codexUnboundDiscoverEvery = time.Hour

	m, home := codexRebindRun(t, "stage61-fresh-unbound")
	m.Created = time.Now().Add(-14 * time.Second)
	const unboundSource = "Send the first message in Codex to begin observing native activity"
	var loader Loader
	first := loader.Load(m)
	if first.Source != unboundSource {
		t.Fatalf("initial unbound source = %q", first.Source)
	}
	if loader.state.unboundChecked.IsZero() {
		t.Fatal("empty discovery did not record unboundChecked")
	}

	// Even though unboundChecked was just set and the interval is an hour, a
	// run inside its 15s launch window discovers the newly opened rollout now.
	path, hold := codexRollout(t, home, "fresh")
	hold()
	want, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	second, ok := loader.Refresh(m)
	if !ok || second.Source != want || len(second.Agents) == 0 || second.Agents[0].ID != "fresh" {
		t.Fatalf("fresh launch refresh: ok=%v source=%q agents=%+v", ok, second.Source, second.Agents)
	}
	if b := BindExplicit(m); b.SessionID != "fresh" {
		t.Fatalf("binding after fresh discovery = %+v", b)
	}
}

func TestStage61CodexUnboundDiscoveryErrorRetriesImmediately(t *testing.T) {
	if isolate(t) {
		return
	}
	oldInterval := codexUnboundDiscoverEvery
	t.Cleanup(func() { codexUnboundDiscoverEvery = oldInterval })
	codexUnboundDiscoverEvery = time.Hour

	m, home := codexRebindRun(t, "stage61-unbound-error")
	m.Created = time.Now().Add(-codexUnboundFreshWindow - time.Second)
	const unboundSource = "Send the first message in Codex to begin observing native activity"
	path1, _ := codexRollout(t, home, "one")
	path2, _ := codexRollout(t, home, "two")
	f1, err := os.Open(path1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f1.Close() })
	f2, err := os.Open(path2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f2.Close() })

	var loader Loader
	first := loader.Load(m)
	if first.Source != unboundSource || len(first.Warnings) == 0 || !strings.Contains(strings.Join(first.Warnings, "\n"), "多个根会话") {
		t.Fatalf("ambiguous discovery: source=%q warnings=%v", first.Source, first.Warnings)
	}
	if !loader.state.unboundChecked.IsZero() {
		t.Fatalf("failed discovery armed the unbound throttle: %v", loader.state.unboundChecked)
	}

	// A failed discovery is retried on the very next poll even with a long
	// interval, and the warning stays visible.
	second, ok := loader.Refresh(m)
	if !ok || second.Source != unboundSource || len(second.Warnings) == 0 || !strings.Contains(strings.Join(second.Warnings, "\n"), "多个根会话") {
		t.Fatalf("error retry: ok=%v source=%q warnings=%v", ok, second.Source, second.Warnings)
	}
	if err := f2.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(path1)
	if err != nil {
		t.Fatal(err)
	}
	third, ok := loader.Refresh(m)
	if !ok || third.Source != want || len(third.Agents) == 0 || third.Agents[0].ID != "one" {
		t.Fatalf("recovery after closing duplicate root: ok=%v source=%q agents=%+v warnings=%v", ok, third.Source, third.Agents, third.Warnings)
	}
	if b := BindExplicit(m); b.SessionID != "one" {
		t.Fatalf("binding after error recovery = %+v", b)
	}
}

func TestStage61ClaudeStringContentErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		forceMap bool
		refusal  bool
		content  string
	}{
		{"api_error_wire", false, false, "5-hour limit reached ∙ resets 3pm (UTC)"},
		{"api_error_map", true, false, "5-hour limit reached ∙ resets 3pm (UTC)"},
		{"refusal_wire", false, true, "模型拒绝了这次请求：保留详情"},
		{"refusal_map", true, true, "模型拒绝了这次请求：保留详情"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, add := nativeTurnFixture(t, "claude")
			msg := map[string]any{"role": "assistant", "model": "claude-sonnet", "content": tc.content}
			if tc.refusal {
				msg["stop_reason"] = "refusal"
			}
			rec := map[string]any{
				"type":      "assistant",
				"sessionId": s.ID,
				"uuid":      "stage61-a",
				"timestamp": "2026-11-05T04:24:05Z",
				"message":   msg,
			}
			if !tc.refusal {
				rec["isApiErrorMessage"] = true
				rec["error"] = "rate_limit"
			}
			if tc.forceMap {
				rec["effort"] = 1 // forces the map decoder (applyRecord)
			}
			add(
				map[string]any{
					"type": "user", "sessionId": s.ID, "uuid": "stage61-u", "timestamp": "2026-11-05T04:24:00Z",
					"message": map[string]any{"role": "user", "content": "do it"},
				},
				rec,
			)
			var tails NativeTurns
			for i := 0; i < 2; i++ { // second call exercises the cached fast path
				a, err := tails.Snapshot(context.Background(), s)
				if err != nil {
					t.Fatal(err)
				}
				if a.Status != model.Failed {
					t.Fatalf("status = %s, want failed", a.Status)
				}
				got := ""
				for j := len(a.Entries) - 1; j >= 0; j-- {
					if a.Entries[j].Role == "error" {
						got = a.Entries[j].Text
						break
					}
				}
				if got != tc.content {
					t.Fatalf("error entry text = %q, want %q", got, tc.content)
				}
				if tc.refusal {
					if a.FailKind != "policy" || a.Quota {
						t.Fatalf("refusal failKind=%q quota=%v", a.FailKind, a.Quota)
					}
					continue
				}
				if !a.Quota || !a.Upstream {
					t.Fatalf("quota=%v upstream=%v, want both", a.Quota, a.Upstream)
				}
				want := time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)
				if !a.QuotaResetsAt.Equal(want) {
					t.Fatalf("QuotaResetsAt = %v, want %v", a.QuotaResetsAt, want)
				}
			}
		})
	}
}

func TestStage61ManualClaudeQuotaFromStringError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	writeLines(t, path,
		claudeRec("user", "2026-11-05T04:24:00Z", object{"role": "user", "content": "do it"}, nil),
		claudeRec("assistant", "2026-11-05T04:24:05Z", object{"role": "assistant", "model": "<synthetic>", "content": "5-hour limit reached ∙ resets 3pm (UTC)"},
			object{"isApiErrorMessage": true, "error": "rate_limit"}))
	var tails ManualTails
	t.Cleanup(tails.Close)
	s := ManualSession{Engine: "claude", ID: "stage61-manual", Transcript: path}
	for i := 0; i < 2; i++ {
		snap := waitManual(t, &tails, s)
		lead := snap.Agents[0]
		if lead.Status != model.Failed || !lead.Quota || !lead.Upstream {
			t.Fatalf("manual lead status=%s quota=%v upstream=%v", lead.Status, lead.Quota, lead.Upstream)
		}
		want := time.Date(2026, 11, 5, 15, 0, 0, 0, time.UTC)
		if !lead.QuotaResetsAt.Equal(want) {
			t.Fatalf("manual QuotaResetsAt = %v, want %v", lead.QuotaResetsAt, want)
		}
		got := ""
		for j := len(lead.Entries) - 1; j >= 0; j-- {
			if lead.Entries[j].Role == "error" {
				got = lead.Entries[j].Text
				break
			}
		}
		if got != "5-hour limit reached ∙ resets 3pm (UTC)" {
			t.Fatalf("manual error entry text = %q", got)
		}
	}
}
