package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/gitx"
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-c", "user.email=a@b", "-c", "user.name=a"}, args...)...)
	c.Dir = dir
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// 审计 #4：git 失败不能被当作“不是仓库”：坏仓库带 error 返回，普通目录没有条目。
func TestGitStatusReportsErrorsPerRepo(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	good, broken, plain := t.TempDir(), t.TempDir(), t.TempDir()
	for _, d := range []string{good, broken} {
		gitIn(t, d, "init", "-q")
		os.WriteFile(filepath.Join(d, "f"), []byte("x"), 0644)
	}
	f, err := os.OpenFile(filepath.Join(broken, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("[core\n garbage")
	f.Close()
	ws := e.workspace(good, broken, plain)
	var list []struct {
		Root     string     `json:"root"`
		Error    string     `json:"error"`
		TimedOut bool       `json:"timedOut"`
		Files    []struct{} `json:"files"`
	}
	q := url.Values{"roots": {good, broken, plain}}.Encode()
	e.api(http.MethodGet, "/api/git/status?ws="+ws+"&"+q, nil, &list)
	if len(list) != 2 {
		t.Fatalf("want entries for the two repositories only: %+v", list)
	}
	if list[0].Root != good || list[0].Error != "" || len(list[0].Files) != 1 {
		t.Fatalf("good repo: %+v", list[0])
	}
	if list[1].Root != broken || list[1].Error == "" || list[1].TimedOut || list[1].Files == nil {
		t.Fatalf("broken repo must carry its error: %+v", list[1])
	}
}

// fakeWorkTree makes root look like a work tree root to the stat-only stamp:
// a git directory with HEAD and an index. No git process is needed.
func fakeWorkTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	gitDir := filepath.Join(root, ".git")
	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "index"), []byte("v1"), 0644); err != nil {
		t.Fatal(err)
	}
	return root
}

// S2: one git process group per root at a time, and a cached answer that a
// watch event invalidates.
func TestGitStatusCacheCoalescesAndInvalidates(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	compute := func(context.Context) gitStatusResult {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "main"}}
	}

	const n = 8
	out := make(chan gitStatusResult, n)
	for i := 0; i < n; i++ {
		go func() { out <- c.get(context.Background(), root, true, compute) }()
	}
	<-started
	// Let the other callers join the in-flight read, then release it.
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() != 1 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	close(release)
	for i := 0; i < n; i++ {
		res := <-out
		if res.err != nil || !res.found || res.status.Branch != "main" {
			t.Fatalf("get = %+v", res)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent reads ran %d git computations, want 1", got)
	}
	// A cached answer costs no process.
	c.get(context.Background(), root, true, compute)
	if got := calls.Load(); got != 1 {
		t.Fatalf("cached read ran git again: %d", got)
	}
	// A watch event drops it.
	c.invalidate(root)
	c.get(context.Background(), root, true, compute)
	if got := calls.Load(); got != 2 {
		t.Fatalf("after invalidation reads ran %d computations, want 2", got)
	}
}

// The fingerprint invalidates without any watch event: metadata a watcher may
// not report (index, HEAD, the branch ref, its upstream, packed-refs,
// FETCH_HEAD) all change the answer.
func TestGitStatusCacheNoticesGitMetadataChanges(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	gitDir := filepath.Join(root, ".git")
	index := filepath.Join(gitDir, "index")
	var calls atomic.Int32
	compute := func(context.Context) gitStatusResult {
		calls.Add(1)
		return gitStatusResult{found: true, status: &repoStatus{Root: root}}
	}
	run := func() {
		c.get(context.Background(), root, true, compute)
	}
	run()
	run()
	if got := calls.Load(); got != 1 {
		t.Fatalf("cached reads ran %d computations, want 1", got)
	}
	touch := func(path string) {
		t.Helper()
		later := time.Now().Add(time.Duration(calls.Load()+1) * time.Second)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
	}
	// Each of these is a change git status reports; every one must invalidate.
	for name, path := range map[string]string{
		"index":       index,
		"HEAD":        filepath.Join(gitDir, "HEAD"),
		"branch ref":  filepath.Join(gitDir, "refs", "heads", "main"),
		"packed-refs": filepath.Join(gitDir, "packed-refs"),
		"FETCH_HEAD":  filepath.Join(gitDir, "FETCH_HEAD"),
	} {
		if _, err := os.Stat(path); err != nil {
			if err := os.WriteFile(path, []byte("x"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		before := calls.Load()
		touch(path)
		run()
		if calls.Load() == before {
			t.Errorf("%s change did not invalidate the cached status", name)
		}
	}
	// FT30-01: a rebase step and `git rebase --quit` touch none of the above.
	rebase := filepath.Join(gitDir, "rebase-merge")
	for _, c := range []struct {
		name string
		do   func() error
	}{
		{"rebase starts", func() error { return os.MkdirAll(rebase, 0755) }},
		{"rebase step", func() error { return os.WriteFile(filepath.Join(rebase, "msgnum"), []byte("2"), 0644) }},
		{"rebase --quit", func() error { return os.RemoveAll(rebase) }},
	} {
		if err := c.do(); err != nil {
			t.Fatal(err)
		}
		before := calls.Load()
		run()
		if calls.Load() == before {
			t.Errorf("%s did not invalidate the cached status", c.name)
		}
	}
}

// A ref-only change outside the current branch (push/fetch updating the
// upstream) must invalidate too: the stamp stats refs/remotes/<remote>/<branch>.
func TestGitStatusStampCoversUpstreamRef(t *testing.T) {
	root := fakeWorkTree(t)
	gitDir := filepath.Join(root, ".git")
	config := "[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n"
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0644); err != nil {
		t.Fatal(err)
	}
	upstream := filepath.Join(gitDir, "refs", "remotes", "origin", "main")
	if err := os.MkdirAll(filepath.Dir(upstream), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upstream, []byte("abc"), 0644); err != nil {
		t.Fatal(err)
	}
	before := stampOf(root)
	if !before.upstream.ok {
		t.Fatalf("upstream ref was not stamped: %+v", before)
	}
	later := time.Now().Add(3 * time.Second)
	if err := os.Chtimes(upstream, later, later); err != nil {
		t.Fatal(err)
	}
	if after := stampOf(root); after == before {
		t.Fatal("a push/fetch-only upstream ref change did not change the stamp")
	}
}

// A root without event coverage is coalesced but never cached.
func TestGitStatusCacheSkipsUncacheableRoots(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	var calls atomic.Int32
	compute := func(context.Context) gitStatusResult {
		calls.Add(1)
		return gitStatusResult{found: true, status: &repoStatus{Root: root}}
	}
	c.get(context.Background(), root, false, compute)
	c.get(context.Background(), root, false, compute)
	if got := calls.Load(); got != 2 {
		t.Fatalf("uncacheable root was cached: %d computations, want 2", got)
	}
	// A root with no .git has no stamp, so even a caller that says cacheable
	// cannot make it cacheable.
	plain := t.TempDir()
	c.get(context.Background(), plain, true, compute)
	c.get(context.Background(), plain, true, compute)
	if got := calls.Load(); got != 4 {
		t.Fatalf("a root without a work tree stamp was cached: %d computations, want 4", got)
	}
}

// A failed read is shared by everyone waiting on it but not cached; the next
// caller after it finishes tries again.
func TestGitStatusCacheDoesNotCacheErrors(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	var calls atomic.Int32
	fail := func(context.Context) gitStatusResult {
		calls.Add(1)
		return gitStatusResult{err: errors.New("boom")}
	}
	if res := c.get(context.Background(), root, true, fail); res.err == nil {
		t.Fatal("expected the error")
	}
	c.get(context.Background(), root, true, fail)
	if got := calls.Load(); got != 2 {
		t.Fatalf("an error was cached: %d computations", got)
	}
}

// A panicking compute must release the flight instead of leaving every later
// caller blocked (F8).
func TestGitStatusCacheRecoversPanicAndReleasesFlight(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	var calls atomic.Int32
	compute := func(context.Context) (res gitStatusResult) {
		if calls.Add(1) == 1 {
			panic("boom")
		}
		return gitStatusResult{found: true, status: &repoStatus{Root: root}}
	}
	if res := c.get(context.Background(), root, true, compute); res.err == nil || !strings.Contains(res.err.Error(), "panic") {
		t.Fatalf("panic was not reported as an error: %+v", res)
	}
	done := make(chan gitStatusResult, 1)
	go func() { done <- c.get(context.Background(), root, true, compute) }()
	select {
	case res := <-done:
		if res.err != nil || !res.found {
			t.Fatalf("read after panic: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the flight was not released after a panic")
	}
}

// A waiter whose request is cancelled stops waiting (F8).
func TestGitStatusCacheWaiterHonoursContext(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	started := make(chan struct{})
	release := make(chan struct{})
	compute := func(context.Context) gitStatusResult {
		close(started)
		<-release
		return gitStatusResult{found: true, status: &repoStatus{Root: root}}
	}
	go c.get(context.Background(), root, true, compute)
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan gitStatusResult, 1)
	go func() { done <- c.get(ctx, root, true, compute) }()
	cancel()
	select {
	case res := <-done:
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("waiter result = %+v, want context.Canceled", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter ignored its cancelled context")
	}
	close(release)
}

// F3: the cache is only used where the watcher covers the root and the
// repository has no submodules (nested checkouts the hub skips).
func TestGitStatusCacheableConditions(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	if e.s.gitStatusCacheable(root) {
		t.Fatal("an unwatched root must not be cacheable")
	}
	sub, err := e.s.watches.Subscribe([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !e.s.gitStatusCacheable(root) {
		t.Fatal("a watched work tree root must be cacheable")
	}
	if err := os.WriteFile(filepath.Join(root, ".gitmodules"), []byte("[submodule \"x\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if e.s.gitStatusCacheable(root) {
		t.Fatal("a repository with submodules must not be cacheable")
	}
}

// F8: callers already waiting when a compute panics are woken with its error
// (the flight is closed in the recovery path), not left blocked.
func TestGitStatusCacheWakesWaitersAfterPanic(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	started := make(chan struct{})
	panicNow := make(chan struct{})
	var once atomic.Bool
	compute := func(context.Context) gitStatusResult {
		if once.CompareAndSwap(false, true) {
			close(started)
			<-panicNow
			panic("boom")
		}
		return gitStatusResult{found: true, status: &repoStatus{Root: root}}
	}
	leader := make(chan gitStatusResult, 1)
	go func() { leader <- c.get(context.Background(), root, true, compute) }()
	<-started
	waiter := make(chan gitStatusResult, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { waiter <- c.get(ctx, root, true, compute) }()
	// Give the waiter time to join the in-flight read.
	time.Sleep(50 * time.Millisecond)
	close(panicNow)
	select {
	case res := <-leader:
		if res.err == nil || !strings.Contains(res.err.Error(), "panic") {
			t.Fatalf("leader result = %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("the panicking leader did not return")
	}
	select {
	case res := <-waiter:
		if res.err == nil || !strings.Contains(res.err.Error(), "panic") {
			t.Fatalf("waiter result = %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a waiter was not woken after the compute panicked")
	}
}

// F3: a ref-only change (push/fetch) while a read is in flight must not hand a
// waiter the pre-change ahead/behind: the waiter re-checks the stamp after the
// flight and recomputes.
func TestGitStatusCacheWaiterRechecksStamp(t *testing.T) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	index := filepath.Join(root, ".git", "index")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	compute := func(context.Context) gitStatusResult {
		n := calls.Add(1)
		if n == 1 {
			close(started)
			<-release
			return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "old"}}
		}
		return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "new"}}
	}
	leader := make(chan gitStatusResult, 1)
	go func() { leader <- c.get(context.Background(), root, true, compute) }()
	<-started
	// The waiter joins the in-flight read (the stamp it sees is the old one).
	waiter := make(chan gitStatusResult, 1)
	go func() { waiter <- c.get(context.Background(), root, true, compute) }()
	time.Sleep(50 * time.Millisecond)
	// A ref-only change with no watch event: the stamp moves while the read runs.
	later := time.Now().Add(3 * time.Second)
	if err := os.Chtimes(index, later, later); err != nil {
		t.Fatal(err)
	}
	close(release)
	if res := <-leader; res.status.Branch != "old" {
		t.Fatalf("leader = %+v", res)
	}
	select {
	case res := <-waiter:
		if res.status == nil || res.status.Branch != "new" {
			t.Fatalf("waiter got %+v, want a recomputed %q", res, "new")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not finish")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("waiter did not recompute after the stamp changed: %d calls", got)
	}
}

// WF-18: unpushed is ahead with an upstream, and the branch's own commits on
// no remote-tracking branch when it was never pushed; 0 without remotes.
func TestGitStatusReportsUnpushedCommits(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	base := t.TempDir()
	tracked, fresh, local := filepath.Join(base, "tracked"), filepath.Join(base, "fresh"), filepath.Join(base, "local")
	os.MkdirAll(local, 0755)
	gitIn(t, local, "init", "-q")
	gitIn(t, local, "commit", "-q", "--allow-empty", "-m", "a")
	origin := filepath.Join(base, "o.git")
	gitIn(t, base, "clone", "-q", "--bare", local, origin)
	gitIn(t, base, "clone", "-q", origin, tracked)
	gitIn(t, tracked, "commit", "-q", "--allow-empty", "-m", "b")
	gitIn(t, base, "clone", "-q", origin, fresh)
	gitIn(t, fresh, "checkout", "-q", "-b", "task")
	for _, m := range []string{"c", "d", "e"} {
		gitIn(t, fresh, "commit", "-q", "--allow-empty", "-m", m)
	}
	gitIn(t, local, "commit", "-q", "--allow-empty", "-m", "f")
	ws := e.workspace(tracked, fresh, local)
	var list []struct {
		Root     string `json:"root"`
		Ahead    int    `json:"ahead"`
		Unpushed int    `json:"unpushed"`
	}
	q := url.Values{"roots": {tracked, fresh, local}}.Encode()
	e.api(http.MethodGet, "/api/git/status?ws="+ws+"&"+q, nil, &list)
	got := map[string][2]int{}
	for _, r := range list {
		got[r.Root] = [2]int{r.Ahead, r.Unpushed}
	}
	if got[tracked] != [2]int{1, 1} || got[fresh] != [2]int{0, 3} || got[local] != [2]int{0, 0} {
		t.Fatalf("ahead/unpushed: %v", got)
	}
	// After the first push (no -u, only refs/remotes/origin/task is new)
	// nothing is unpushed. A watched root is told by the watch
	// (TestFirstPushOfABranchPushesGit); this read is uncached.
	gitIn(t, fresh, "push", "-q", "origin", "task")
	e.api(http.MethodGet, "/api/git/status?ws="+ws+"&"+url.Values{"roots": {fresh}}.Encode(), nil, &list)
	if len(list) != 1 || list[0].Unpushed != 0 {
		t.Fatalf("after the first push: %+v", list)
	}
}

// FT30-01: a rebase stopped at its 2nd of 3 commits with 2 conflicts (one
// file named with glob characters, the work tree reached through a symlink)
// is reported with its progress and conflict count. Abort refuses a kind the
// work tree is no longer in (the state changed after the confirm), leaves the
// rebase retryable after a failed attempt, and then restores the branch.
func TestGitStatusAndAbortOfAStoppedRebase(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	real := filepath.Join(t.TempDir(), "re[po]*?")
	odd := "b*[?].go"
	write(t, filepath.Join(real, "a.go"), "base\n")
	write(t, filepath.Join(real, odd), "base\n")
	git(t, real, "init", "-q")
	git(t, real, "add", ".")
	git(t, real, "commit", "-qm", "base")
	git(t, real, "checkout", "-qb", "topic")
	for i, files := range [][]string{{"c1"}, {"a.go", odd}, {"c3"}} {
		for _, f := range files {
			write(t, filepath.Join(real, f), "topic\n")
		}
		git(t, real, "add", ".")
		git(t, real, "commit", "-qm", fmt.Sprint("topic ", i+1))
	}
	before := git(t, real, "rev-parse", "HEAD")
	git(t, real, "checkout", "-q", "master")
	write(t, filepath.Join(real, "a.go"), "master\n")
	write(t, filepath.Join(real, odd), "master\n")
	git(t, real, "commit", "-qam", "master")
	git(t, real, "checkout", "-q", "topic")
	rebase := exec.Command("git", "-c", "user.email=t@example.com", "-c", "user.name=t", "rebase", "master")
	rebase.Dir = real
	if out, err := rebase.CombinedOutput(); err == nil {
		t.Fatalf("rebase should stop on the conflict: %s", out)
	}
	root := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	status := func() repoStatus {
		var list []repoStatus
		e.api(http.MethodGet, "/api/git/status?ws="+ws, nil, &list)
		if len(list) != 1 {
			t.Fatalf("status: %+v", list)
		}
		return list[0]
	}
	st := status()
	if st.Operation == nil || *st.Operation != (gitx.Operation{Kind: "rebase", Step: 2, Total: 3}) || st.Conflicts != 2 {
		t.Fatalf("operation/conflicts: %+v %d", st.Operation, st.Conflicts)
	}
	if !slices.ContainsFunc(st.Files, func(f gitx.FileStatus) bool { return f.Path == filepath.Join(root, odd) && f.Status == "U" }) {
		t.Fatalf("conflict file under the root as named: %+v", st.Files)
	}
	abort := func(kind string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/api/git/abort", map[string]any{"ws": ws, "root": root, "kind": kind, "backup": []string{}}, bearer)
	}
	if w := abort("merge"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"operation_changed"`) {
		t.Fatalf("a kind the tree is not in: %d %s", w.Code, w.Body)
	}
	lock := filepath.Join(real, ".git", "index.lock")
	write(t, lock, "")
	if w := abort("rebase"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "中止失败") {
		t.Fatalf("abort under a held index.lock: %d %s", w.Code, w.Body)
	}
	if st := status(); st.Operation == nil || st.Operation.Kind != "rebase" {
		t.Fatalf("a failed abort keeps the rebase to retry: %+v", st.Operation)
	}
	os.Remove(lock)
	if w := abort("rebase"); w.Code != http.StatusOK {
		t.Fatalf("abort: %d %s", w.Code, w.Body)
	}
	if st := status(); st.Operation != nil || st.Conflicts != 0 || st.Branch != "topic" || git(t, real, "rev-parse", "HEAD") != before {
		t.Fatalf("after abort: %+v", st)
	}
	if w := abort("rebase"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"operation_changed"`) {
		t.Fatalf("abort after the rebase ended: %d %s", w.Code, w.Body)
	}
}

// BG35-01: a merge stopped on c.txt; the user edits notes.txt and the Agent
// resolves with `git add -A`. The abort plan names notes.txt; an abort
// confirmed with a stale list, or whose backup cannot be written, aborts
// nothing; the real abort backs notes.txt up first, and the restore refuses
// while notes.txt has changed again, then brings the edit back unstaged.
func TestGitAbortBacksUpUnrelatedStagedChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	real := t.TempDir()
	write(t, filepath.Join(real, "c.txt"), "base\n")
	write(t, filepath.Join(real, "notes.txt"), "keep\n")
	git(t, real, "init", "-q")
	git(t, real, "add", ".")
	git(t, real, "commit", "-qm", "base")
	git(t, real, "checkout", "-qb", "other")
	write(t, filepath.Join(real, "c.txt"), "other\n")
	git(t, real, "commit", "-qam", "other")
	git(t, real, "checkout", "-q", "master")
	write(t, filepath.Join(real, "c.txt"), "master\n")
	git(t, real, "commit", "-qam", "master")
	merge := exec.Command("git", "-c", "user.email=t@example.com", "-c", "user.name=t", "merge", "other")
	merge.Dir = real
	if out, err := merge.CombinedOutput(); err == nil {
		t.Fatalf("merge should stop on the conflict: %s", out)
	}
	write(t, filepath.Join(real, "notes.txt"), "keep\nnote\n")
	write(t, filepath.Join(real, "c.txt"), "resolved\n")
	git(t, real, "add", "-A")
	root := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}
	ws := e.workspace(root)
	var plan struct {
		Backup   []string `json:"backup"`
		Unstaged bool     `json:"unstaged"`
	}
	e.api(http.MethodGet, "/api/git/abort?"+url.Values{"ws": {ws}, "root": {root}, "kind": {"merge"}}.Encode(), nil, &plan)
	if !slices.Equal(plan.Backup, []string{"notes.txt"}) || plan.Unstaged {
		t.Fatalf("plan: %+v", plan)
	}
	abort := func(backup []string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/api/git/abort", map[string]any{"ws": ws, "root": root, "kind": "merge", "backup": backup}, bearer)
	}
	inMerge := func() bool { _, err := os.Stat(filepath.Join(real, ".git", "MERGE_HEAD")); return err == nil }
	if w := abort(nil); w.Code != http.StatusBadRequest || !inMerge() {
		t.Fatalf("an abort that never read the plan (the old request): %d %s", w.Code, w.Body)
	}
	if w := abort([]string{}); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"plan_changed"`) || !inMerge() {
		t.Fatalf("a confirm that did not list notes.txt: %d %s", w.Code, w.Body)
	}
	// The backup ref cannot be created: nothing may be aborted.
	block := filepath.Join(real, ".git", "refs", "argo", "abort-backup")
	write(t, block, "")
	if w := abort([]string{"notes.txt"}); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "备份失败") || !inMerge() || git(t, real, "show", ":notes.txt") != "keep\nnote" {
		t.Fatalf("a failed backup must leave the merge alone: %d %s", w.Code, w.Body)
	}
	os.Remove(block)
	w := abort([]string{"notes.txt"})
	var res struct {
		Backup struct {
			Ref   string   `json:"ref"`
			Paths []string `json:"paths"`
		} `json:"backup"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Backup.Ref == "" || inMerge() {
		t.Fatalf("abort: %d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(filepath.Join(real, "notes.txt")); string(b) != "keep\n" {
		t.Fatalf("the abort resets notes.txt: %q", b)
	}
	restore := func() *httptest.ResponseRecorder {
		return e.do(http.MethodPost, "/api/git/abort/restore", map[string]string{"ws": ws, "root": root, "ref": res.Backup.Ref}, bearer)
	}
	write(t, filepath.Join(real, "notes.txt"), "typed since\n")
	if w := restore(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"restore_conflict"`) {
		t.Fatalf("restore over a changed file: %d %s", w.Code, w.Body)
	}
	git(t, real, "checkout", "--", "notes.txt")
	if w := restore(); w.Code != http.StatusOK {
		t.Fatalf("restore: %d %s", w.Code, w.Body)
	}
	if b, _ := os.ReadFile(filepath.Join(real, "notes.txt")); string(b) != "keep\nnote\n" || git(t, real, "status", "--porcelain") != "M notes.txt" {
		t.Fatalf("restored notes.txt %q, status %q", b, git(t, real, "status", "--porcelain"))
	}
}
