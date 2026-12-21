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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/gitx"
	"loom/internal/watch"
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
	t.Run("full coverage", func(t *testing.T) { checkConcurrentGitStatus(t, true) })
	t.Run("incomplete coverage", func(t *testing.T) { checkConcurrentGitStatus(t, false) })
}

func checkConcurrentGitStatus(t *testing.T, cacheable bool) {
	c := newGitStatusCache()
	root := fakeWorkTree(t)
	var calls atomic.Int32
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	compute := func(context.Context) gitStatusResult {
		if calls.Add(1) == 1 {
			<-release
		}
		return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "main"}}
	}

	const n = 8
	out := make(chan gitStatusResult, n)
	for i := 0; i < n; i++ {
		go func() { out <- c.get(t.Context(), root, cacheable, compute) }()
	}
	// A cache hit could hide a failure to coalesce. Wait until every caller
	// has actually joined the shared read, including uncacheable requests.
	eventually(t, "all status callers in the same flight", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		f := c.entry(root).flight
		return f != nil && f.callers == n
	})
	unblock()
	for i := 0; i < n; i++ {
		res := <-out
		if res.err != nil || !res.found || res.status.Branch != "main" {
			t.Fatalf("get = %+v", res)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("concurrent reads ran %d git computations, want 1", got)
	}
	c.get(t.Context(), root, cacheable, compute)
	if !cacheable {
		if got := calls.Load(); got != 2 {
			t.Fatalf("uncacheable read reused a completed result: %d computations", got)
		}
		return
	}
	// A cached answer costs no process.
	if got := calls.Load(); got != 1 {
		t.Fatalf("cached read ran git again: %d", got)
	}
	// A watch event drops it.
	c.invalidate(root)
	c.get(t.Context(), root, cacheable, compute)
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

func TestGitStatusCacheSkipsUncacheableRoots(t *testing.T) {
	c := newGitStatusCache()
	root := t.TempDir()
	var calls atomic.Int32
	compute := func(context.Context) gitStatusResult {
		calls.Add(1)
		return gitStatusResult{found: true, status: &repoStatus{Root: root}}
	}
	// A root with no .git has no stamp, so even a caller that says cacheable
	// cannot make it cacheable.
	c.get(context.Background(), root, true, compute)
	c.get(context.Background(), root, true, compute)
	if got := calls.Load(); got != 2 {
		t.Fatalf("a root without a work tree stamp was cached: %d computations, want 2", got)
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
	s := &Server{watches: watch.NewHub()}
	defer s.watches.Close()
	root := t.TempDir()
	gitIn(t, root, "init", "-q")
	if s.gitStatusCacheable(root) {
		t.Fatal("an unwatched root must not be cacheable")
	}
	sub, err := s.watches.Subscribe([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !s.gitStatusCacheable(root) {
		t.Fatal("a watched work tree root must be cacheable")
	}
	if err := os.WriteFile(filepath.Join(root, ".gitmodules"), []byte("[submodule \"x\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if s.gitStatusCacheable(root) {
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

func TestGitStatusParseConfigUpstreamsSplitAndOverrides(t *testing.T) {
	cfg := strings.Join([]string{
		"# comment",
		"; semicolon comment",
		`[core]`,
		"\tbare = false",
		`[branch "main"]`,
		"\tremote = origin",
		"\tmerge = refs/heads/main",
		`[branch "split"]`,
		"\tremote = origin",
		`[remote "origin"]`,
		"\turl = https://example.com/repo.git",
		`[branch "split"]`,
		"\tmerge = refs/heads/split-target",
		`[branch "override"]`,
		"\tremote = origin",
		"\tmerge = refs/heads/old",
		`[branch "override"]`,
		"\tremote = upstream",
		"\tmerge = refs/heads/new",
		`[branch "cleared"]`,
		"\tremote = origin",
		"\tmerge = refs/heads/cleared",
		`[branch "cleared"]`,
		"\tremote = ",
		`[branch "local"]`,
		"\tremote = .",
		"\tmerge = refs/heads/base",
		`[BRANCH "upper"]`,
		"\tremote = origin",
		"\tmerge = refs/heads/upper",
		`[branch "nonhead"]`,
		"\tremote = origin",
		"\tmerge = refs/tags/v1",
		"",
	}, "\n")

	got := parseConfigUpstreams([]byte(cfg))
	want := map[string]string{
		"main":     "refs/remotes/origin/main",
		"split":    "refs/remotes/origin/split-target",
		"override": "refs/remotes/upstream/new",
		"local":    "refs/heads/base",
		"upper":    "refs/remotes/origin/upper",
	}
	if len(got) != len(want) {
		t.Fatalf("parseConfigUpstreams len=%d got=%v want=%v", len(got), got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("branch %q = %q, want %q", k, got[k], w)
		}
	}
	if _, ok := got["cleared"]; ok {
		t.Fatalf("cleared branch should have no upstream: %v", got)
	}
	if _, ok := got["nonhead"]; ok {
		t.Fatalf("non-refs/heads merge with non-local remote should have no upstream: %v", got)
	}
}

// Shared-commonDir sibling worktrees share one parsed config entry, coalesce
// concurrent cold reads via configFlights, and match stateless stampOf.
func TestGitStatusStampSharedCommonDirWorktreesAndCoalescing(t *testing.T) {
	base := t.TempDir()
	mainDir := filepath.Join(base, "main")
	if err := os.MkdirAll(mainDir, 0755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, mainDir, "init", "-q", "-b", "main")
	gitIn(t, mainDir, "commit", "-q", "--allow-empty", "-m", "init")

	worktrees := []string{mainDir}
	branches := []string{"main"}
	for _, br := range []string{"feat1", "feat2", "feat3"} {
		wt := filepath.Join(base, br)
		gitIn(t, mainDir, "worktree", "add", "-q", "-b", br, wt)
		worktrees = append(worktrees, wt)
		branches = append(branches, br)
	}

	commonDir := filepath.Join(mainDir, ".git")
	var cfgBuf strings.Builder
	cfgBuf.WriteString("[core]\n\trepositoryformatversion = 0\n")
	for _, br := range branches {
		fmt.Fprintf(&cfgBuf, "[branch %q]\n\tremote = origin\n\tmerge = refs/heads/%s\n", br, br)
		upPath := filepath.Join(commonDir, "refs", "remotes", "origin", br)
		if err := os.MkdirAll(filepath.Dir(upPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(upPath, []byte("0123456789abcdef0123456789abcdef01234567\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(commonDir, "config"), []byte(cfgBuf.String()), 0644); err != nil {
		t.Fatal(err)
	}

	c := newGitStatusCache()
	// Hammer all sibling worktrees concurrently on a cold cache.
	var wg sync.WaitGroup
	stamps := make([]gitStamp, len(worktrees))
	for i, wt := range worktrees {
		wg.Add(1)
		go func(i int, wt string) {
			defer wg.Done()
			stamps[i] = c.stampOf(wt)
		}(i, wt)
	}
	wg.Wait()

	for i, wt := range worktrees {
		want := stampOf(wt)
		if stamps[i] != want {
			t.Fatalf("wt %s stamp mismatch:\ngot:  %+v\nwant: %+v", wt, stamps[i], want)
		}
		if !stamps[i].known || !stamps[i].upstream.ok {
			t.Fatalf("wt %s missing upstream stamp: %+v", wt, stamps[i])
		}
		// Warm hit must return identical stamp.
		if warm := c.stampOf(wt); warm != want {
			t.Fatalf("wt %s warm stamp mismatch: %+v != %+v", wt, warm, want)
		}
	}

	c.mu.Lock()
	cfgCount := len(c.configs)
	flightCount := len(c.configFlights)
	c.mu.Unlock()
	if cfgCount != 1 || flightCount != 0 {
		t.Fatalf("shared commonDir should keep 1 config entry and 0 active flights: configs=%d flights=%d", cfgCount, flightCount)
	}

	// Deterministic coalescing check: waiters join an in-flight config read for
	// the same commonDir + stamp and wake up with its parsed map.
	c2 := newGitStatusCache()
	cfgStamp := statStamp(filepath.Join(commonDir, "config"))
	flight := &gitConfigFlight{done: make(chan struct{}), stamp: cfgStamp}
	c2.mu.Lock()
	c2.configFlights[commonDir] = flight
	c2.mu.Unlock()

	results := make(chan string, 4)
	for _, br := range branches {
		go func(br string) {
			up, ok := c2.upstreamRef(commonDir, cfgStamp, br)
			if !ok {
				results <- "ERR:" + br
				return
			}
			results <- br + "=" + up
		}(br)
	}
	select {
	case got := <-results:
		t.Fatalf("waiter returned before in-flight config read finished: %s", got)
	case <-time.After(20 * time.Millisecond):
	}
	c2.mu.Lock()
	delete(c2.configFlights, commonDir)
	flight.upstreams = map[string]string{
		"main":  "refs/remotes/origin/main",
		"feat1": "refs/remotes/origin/feat1",
		"feat2": "refs/remotes/origin/feat2",
		"feat3": "refs/remotes/origin/feat3",
	}
	flight.ok = true
	close(flight.done)
	c2.mu.Unlock()

	gotSet := map[string]bool{}
	for range branches {
		gotSet[<-results] = true
	}
	for _, br := range branches {
		key := br + "=refs/remotes/origin/" + br
		if !gotSet[key] {
			t.Fatalf("missing coalesced result %q in %v", key, gotSet)
		}
	}
}

// Branch switch, config atomic rename (same size & same mtime), and detached HEAD.
func TestGitStatusStampBranchSwitchAndConfigAtomicRename(t *testing.T) {
	root := fakeWorkTree(t)
	gitDir := filepath.Join(root, ".git")
	// Prepare two branch refs and two upstream refs.
	for _, p := range []string{
		filepath.Join(gitDir, "refs", "heads", "main"),
		filepath.Join(gitDir, "refs", "heads", "dev"),
		filepath.Join(gitDir, "refs", "remotes", "origin", "a1"),
		filepath.Join(gitDir, "refs", "remotes", "origin", "b2"),
		filepath.Join(gitDir, "refs", "remotes", "origin", "dev"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("sha-"+filepath.Base(p)+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(gitDir, "config")
	cfg1 := "[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/a1\n[branch \"dev\"]\n\tremote = origin\n\tmerge = refs/heads/dev\n"
	cfg2 := "[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/b2\n[branch \"dev\"]\n\tremote = origin\n\tmerge = refs/heads/dev\n"
	if len(cfg1) != len(cfg2) {
		t.Fatalf("test setup error: cfg lengths differ (%d vs %d)", len(cfg1), len(cfg2))
	}
	if err := os.WriteFile(cfgPath, []byte(cfg1), 0644); err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(cfgPath, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}

	c := newGitStatusCache()
	stMainA1 := c.stampOf(root)
	if stMainA1 != stampOf(root) || !stMainA1.upstream.ok {
		t.Fatalf("initial stamp: %+v", stMainA1)
	}
	if stMainA1.upstream != statStamp(filepath.Join(gitDir, "refs", "remotes", "origin", "a1")) {
		t.Fatalf("expected upstream a1, got %+v", stMainA1.upstream)
	}

	// Atomic rename of config with the EXACT SAME size and EXACT SAME mtime
	// (different inode/ctime) must invalidate config cache and pick up b2.
	tmpCfg := filepath.Join(gitDir, "config.tmp")
	if err := os.WriteFile(tmpCfg, []byte(cfg2), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmpCfg, fixedTime, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpCfg, cfgPath); err != nil {
		t.Fatal(err)
	}
	stMainB2 := c.stampOf(root)
	if stMainB2 == stMainA1 {
		t.Fatal("atomic config rename with identical size & mtime did not change stamp")
	}
	if stMainB2.upstream != statStamp(filepath.Join(gitDir, "refs", "remotes", "origin", "b2")) {
		t.Fatalf("expected upstream b2 after config rename, got %+v", stMainB2.upstream)
	}

	// Branch switch to dev updates headRef and upstream from the warm config cache.
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/dev\n"), 0644); err != nil {
		t.Fatal(err)
	}
	stDev := c.stampOf(root)
	if stDev != stampOf(root) {
		t.Fatalf("after branch switch:\ngot:  %+v\nwant: %+v", stDev, stampOf(root))
	}
	if stDev.upstream != statStamp(filepath.Join(gitDir, "refs", "remotes", "origin", "dev")) {
		t.Fatalf("expected upstream dev after branch switch, got %+v", stDev.upstream)
	}

	// Switch to detached HEAD clears branchRef and upstream.
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0644); err != nil {
		t.Fatal(err)
	}
	stDetached := c.stampOf(root)
	if stDetached != stampOf(root) || stDetached.branchRef.ok || stDetached.upstream.ok {
		t.Fatalf("detached HEAD stamp: %+v", stDetached)
	}
}

// Retargeting a .git symlink (both symlink-to-gitdir-file and symlink-to-dir)
// must be detected and update cached metadata.
func TestGitStatusStampDotGitSymlinkRetarget(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses symlinks")
	}
	t.Run("gitdir file symlink", func(t *testing.T) {
		dir := t.TempDir()
		repoA := fakeWorkTree(t)
		repoB := fakeWorkTree(t)
		if err := os.WriteFile(filepath.Join(repoB, ".git", "HEAD"), []byte("ref: refs/heads/other\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoB, ".git", "refs", "heads", "other"), []byte("b\n"), 0644); err != nil {
			t.Fatal(err)
		}

		ptrA := filepath.Join(dir, "ptrA")
		ptrB := filepath.Join(dir, "ptrB")
		if err := os.WriteFile(ptrA, []byte("gitdir: "+filepath.Join(repoA, ".git")+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ptrB, []byte("gitdir: "+filepath.Join(repoB, ".git")+"\n"), 0644); err != nil {
			t.Fatal(err)
		}

		wt := filepath.Join(dir, "wt")
		if err := os.MkdirAll(wt, 0755); err != nil {
			t.Fatal(err)
		}
		dotGit := filepath.Join(wt, ".git")
		if err := os.Symlink(ptrA, dotGit); err != nil {
			t.Fatal(err)
		}

		c := newGitStatusCache()
		stA := c.stampOf(wt)
		if !stA.known || stA != stampOf(wt) {
			t.Fatalf("stA: %+v", stA)
		}

		// Retarget .git symlink atomically from ptrA to ptrB.
		tmpLink := filepath.Join(wt, ".git.new")
		if err := os.Symlink(ptrB, tmpLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpLink, dotGit); err != nil {
			t.Fatal(err)
		}
		stB := c.stampOf(wt)
		if !stB.known || stB == stA || stB != stampOf(wt) {
			t.Fatalf("after file-symlink retarget:\nstA=%+v\nstB=%+v\nwant=%+v", stA, stB, stampOf(wt))
		}
		c.mu.Lock()
		gotGitDir := c.roots[wt].meta.gitDir
		c.mu.Unlock()
		if gotGitDir != filepath.Join(repoB, ".git") {
			t.Fatalf("cached gitDir = %q, want %q", gotGitDir, filepath.Join(repoB, ".git"))
		}
	})

	t.Run("git directory symlink", func(t *testing.T) {
		dir := t.TempDir()
		repoA := fakeWorkTree(t)
		repoB := fakeWorkTree(t)
		if err := os.WriteFile(filepath.Join(repoB, ".git", "HEAD"), []byte("ref: refs/heads/dev\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repoB, ".git", "refs", "heads", "dev"), []byte("dev\n"), 0644); err != nil {
			t.Fatal(err)
		}

		wt := filepath.Join(dir, "wt")
		if err := os.MkdirAll(wt, 0755); err != nil {
			t.Fatal(err)
		}
		dotGit := filepath.Join(wt, ".git")
		if err := os.Symlink(filepath.Join(repoA, ".git"), dotGit); err != nil {
			t.Fatal(err)
		}

		c := newGitStatusCache()
		stA := c.stampOf(wt)
		if !stA.known || stA != stampOf(wt) {
			t.Fatalf("stA: %+v", stA)
		}

		tmpLink := filepath.Join(wt, ".git.new")
		if err := os.Symlink(filepath.Join(repoB, ".git"), tmpLink); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmpLink, dotGit); err != nil {
			t.Fatal(err)
		}
		stB := c.stampOf(wt)
		if !stB.known || stB == stA || stB != stampOf(wt) {
			t.Fatalf("after dir-symlink retarget:\nstA=%+v\nstB=%+v\nwant=%+v", stA, stB, stampOf(wt))
		}
	})
}

// Unreadable config or HEAD (chmod 000) must never cache a negative/error result
// and must recover automatically once permissions are restored.
func TestGitStatusStampChmod000Recovery(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("chmod 000 test requires non-root POSIX user")
	}
	root := fakeWorkTree(t)
	gitDir := filepath.Join(root, ".git")
	cfgPath := filepath.Join(gitDir, "config")
	if err := os.WriteFile(cfgPath, []byte("[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	upPath := filepath.Join(gitDir, "refs", "remotes", "origin", "main")
	if err := os.MkdirAll(filepath.Dir(upPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upPath, []byte("abc\n"), 0644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(cfgPath, 0644)
		_ = os.Chmod(filepath.Join(gitDir, "HEAD"), 0644)
	})

	c := newGitStatusCache()
	// Make config unreadable before first read.
	if err := os.Chmod(cfgPath, 0000); err != nil {
		t.Fatal(err)
	}
	stDenied := c.stampOf(root)
	if !stDenied.known || stDenied.upstream.ok {
		t.Fatalf("chmod 000 config: expected known=true upstream.ok=false, got %+v", stDenied)
	}
	c.mu.Lock()
	_, cfgCached := c.configs[gitDir]
	upValid := c.roots[root].meta.upValid
	c.mu.Unlock()
	if cfgCached || upValid {
		t.Fatalf("read error on chmod 000 config was cached: cfgCached=%v upValid=%v", cfgCached, upValid)
	}

	// Restore read permission: next stampOf must recover upstream.
	if err := os.Chmod(cfgPath, 0644); err != nil {
		t.Fatal(err)
	}
	stRecovered := c.stampOf(root)
	if !stRecovered.known || !stRecovered.upstream.ok || stRecovered != stampOf(root) {
		t.Fatalf("after chmod 644 config recovery: got %+v want %+v", stRecovered, stampOf(root))
	}

	// Same check for HEAD chmod 000 -> chmod 644.
	headPath := filepath.Join(gitDir, "HEAD")
	if err := os.Chmod(headPath, 0000); err != nil {
		t.Fatal(err)
	}
	stHeadDenied := c.stampOf(root)
	if !stHeadDenied.known || stHeadDenied.upstream.ok {
		t.Fatalf("chmod 000 HEAD: %+v", stHeadDenied)
	}
	c.mu.Lock()
	headValid := c.roots[root].meta.headValid
	c.mu.Unlock()
	if headValid {
		t.Fatal("read error on chmod 000 HEAD was cached")
	}
	if err := os.Chmod(headPath, 0644); err != nil {
		t.Fatal(err)
	}
	stHeadRecovered := c.stampOf(root)
	if !stHeadRecovered.known || !stHeadRecovered.upstream.ok || stHeadRecovered != stampOf(root) {
		t.Fatalf("after chmod 644 HEAD recovery: got %+v want %+v", stHeadRecovered, stampOf(root))
	}
}

// invalidate resets only that root's meta; invalidateAll resets all roots' meta,
// clears configs, and bumps configGen; non-git roots never enter c.roots; config
// cache stays bounded at maxGitConfigCache; concurrent invalidations are race-free.
func TestGitStatusStampInvalidateBoundsAndConcurrency(t *testing.T) {
	c := newGitStatusCache()
	r1 := fakeWorkTree(t)
	r2 := fakeWorkTree(t)
	for _, r := range []string{r1, r2} {
		if err := os.WriteFile(filepath.Join(r, ".git", "config"), []byte("[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	// Non-git root must never insert into c.roots inside stampOf.
	plain := t.TempDir()
	if st := c.stampOf(plain); st.known {
		t.Fatalf("non-git root got known stamp: %+v", st)
	}
	c.mu.Lock()
	_, plainInserted := c.roots[plain]
	c.mu.Unlock()
	if plainInserted {
		t.Fatal("non-git root was inserted into c.roots by stampOf")
	}

	if st := c.stampOf(r1); !st.known {
		t.Fatal("r1 not known")
	}
	if st := c.stampOf(r2); !st.known {
		t.Fatal("r2 not known")
	}

	// invalidate(r1) resets r1.meta only.
	c.invalidate(r1)
	c.mu.Lock()
	r1Valid := c.roots[r1].meta.valid
	r2Valid := c.roots[r2].meta.valid
	c.mu.Unlock()
	if r1Valid || !r2Valid {
		t.Fatalf("invalidate(r1) meta state: r1Valid=%v r2Valid=%v", r1Valid, r2Valid)
	}

	// invalidateAll resets every root's meta, clears c.configs, and bumps c.configGen.
	c.mu.Lock()
	genBefore := c.configGen
	c.mu.Unlock()
	c.invalidateAll()
	c.mu.Lock()
	r2ValidAfterAll := c.roots[r2].meta.valid
	cfgLenAfterAll := len(c.configs)
	genAfterAll := c.configGen
	c.mu.Unlock()
	if r2ValidAfterAll || cfgLenAfterAll != 0 || genAfterAll != genBefore+1 {
		t.Fatalf("invalidateAll state: r2Valid=%v configs=%d gen=%d->%d", r2ValidAfterAll, cfgLenAfterAll, genBefore, genAfterAll)
	}

	// Config cache stays bounded at maxGitConfigCache.
	cBound := newGitStatusCache()
	for i := 0; i < maxGitConfigCache+20; i++ {
		rt := fakeWorkTree(t)
		if err := os.WriteFile(filepath.Join(rt, ".git", "config"), []byte("[branch \"main\"]\n\tremote = origin\n\tmerge = refs/heads/main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if st := cBound.stampOf(rt); !st.known {
			t.Fatalf("root %d not known", i)
		}
	}
	cBound.mu.Lock()
	gotConfigs := len(cBound.configs)
	cBound.mu.Unlock()
	if gotConfigs > maxGitConfigCache {
		t.Fatalf("config cache exceeded cap: %d > %d", gotConfigs, maxGitConfigCache)
	}

	// Concurrent stampOf + invalidate + invalidateAll race test.
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for _, r := range []string{r1, r2} {
		wg.Add(1)
		go func(root string) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if st := c.stampOf(root); !st.known {
						t.Errorf("concurrent stampOf(%s) not known", root)
						return
					}
				}
			}
		}(r)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 60; i++ {
			if i%5 == 0 {
				c.invalidateAll()
			} else {
				c.invalidate(r1)
			}
			runtime.Gosched()
		}
		close(stop)
	}()
	wg.Wait()
}

func TestGitStatusFlightStartStampPreventsStaleWaiter(t *testing.T) {
	t.Parallel()

	t.Run("waiter joining after ref-only stamp change recomputes instead of returning pre-push status", func(t *testing.T) {
		c := newGitStatusCache()
		root := fakeWorkTree(t)
		branchRef := filepath.Join(root, ".git", "refs", "heads", "main")
		if err := os.WriteFile(branchRef, []byte("1111111111111111111111111111111111111111\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		leaderStarted := make(chan struct{})
		leaderRelease := make(chan struct{})
		var calls atomic.Int32
		compute := func(context.Context) gitStatusResult {
			n := calls.Add(1)
			if n == 1 {
				close(leaderStarted)
				<-leaderRelease
				return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "pre-push"}}
			}
			return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "post-push"}}
		}

		leaderCh := make(chan gitStatusResult, 1)
		go func() {
			leaderCh <- c.get(context.Background(), root, true, compute)
		}()
		<-leaderStarted

		// Ref-only change lands BEFORE waiter arrives (no watch invalidation).
		if err := os.WriteFile(branchRef, []byte("2222222222222222222222222222222222222222\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		later := time.Now().Add(2 * time.Second)
		if err := os.Chtimes(branchRef, later, later); err != nil {
			t.Fatal(err)
		}

		waiterCh := make(chan gitStatusResult, 1)
		go func() {
			waiterCh <- c.get(context.Background(), root, true, compute)
		}()
		// Give waiter time to observe the in-flight leader and block on <-f.done.
		time.Sleep(25 * time.Millisecond)

		close(leaderRelease)
		leaderRes := <-leaderCh
		waiterRes := <-waiterCh
		if leaderRes.err != nil || leaderRes.status == nil || leaderRes.status.Branch != "pre-push" {
			t.Fatalf("leader result = %+v", leaderRes)
		}
		if waiterRes.err != nil || waiterRes.status == nil || waiterRes.status.Branch != "post-push" {
			t.Fatalf("waiter received stale pre-push status: %+v", waiterRes)
		}
		if calls.Load() != 2 {
			t.Fatalf("compute calls = %d, want 2", calls.Load())
		}
	})

	t.Run("cacheable waiter encountering in-flight uncacheable flight retries", func(t *testing.T) {
		c := newGitStatusCache()
		root := fakeWorkTree(t)

		leaderStarted := make(chan struct{})
		leaderRelease := make(chan struct{})
		var calls atomic.Int32
		compute := func(context.Context) gitStatusResult {
			n := calls.Add(1)
			if n == 1 {
				close(leaderStarted)
				<-leaderRelease
				return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "unstamped"}}
			}
			return gitStatusResult{found: true, status: &repoStatus{Root: root, Branch: "stamped"}}
		}

		leaderCh := make(chan gitStatusResult, 1)
		go func() {
			leaderCh <- c.get(context.Background(), root, false, compute)
		}()
		<-leaderStarted

		waiterCh := make(chan gitStatusResult, 1)
		go func() {
			waiterCh <- c.get(context.Background(), root, true, compute)
		}()
		time.Sleep(25 * time.Millisecond)

		close(leaderRelease)
		leaderRes := <-leaderCh
		waiterRes := <-waiterCh
		if leaderRes.err != nil || leaderRes.status == nil || leaderRes.status.Branch != "unstamped" {
			t.Fatalf("leader result = %+v", leaderRes)
		}
		if waiterRes.err != nil || waiterRes.status == nil || waiterRes.status.Branch != "stamped" {
			t.Fatalf("cacheable waiter accepted unstamped output: %+v", waiterRes)
		}
		if calls.Load() != 2 {
			t.Fatalf("compute calls = %d, want 2", calls.Load())
		}
	})
}
