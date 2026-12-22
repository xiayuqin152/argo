package watch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "init.defaultBranch=master"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0755)
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

type recorder struct {
	mu    sync.Mutex
	files map[string][]string
	git   map[string]int
}

func (r *recorder) onFiles(root string, paths []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files[root] = append(r.files[root], paths...)
}

func (r *recorder) onGit(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.git[root]++
}

func (r *recorder) has(root, path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.files[root] {
		if p == path {
			return true
		}
	}
	return false
}

func (r *recorder) any(root, part string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.files[root] {
		if strings.Contains(p, part) {
			return true
		}
	}
	return false
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

// debounce sets the batch intervals for one test and restores them after,
// so a short interval never leaks into another test (int44: a 40 ms
// GitDebounce left by setup split TestWorktreeListWatchCoalesces' burst).
func debounce(t *testing.T, file, git time.Duration) {
	t.Helper()
	oldFile, oldGit := FileDebounce, GitDebounce
	FileDebounce, GitDebounce = file, git
	t.Cleanup(func() { FileDebounce, GitDebounce = oldFile, oldGit })
}

func setup(t *testing.T) (*Hub, *recorder) {
	debounce(t, 20*time.Millisecond, 40*time.Millisecond)
	rec := &recorder{files: map[string][]string{}, git: map[string]int{}}
	h := NewHub()
	h.OnFiles, h.OnGit = rec.onFiles, rec.onGit
	t.Cleanup(func() { h.Close() })
	return h, rec
}

func subscribeReady(t *testing.T, subscribe func([]string) (*Sub, error), roots ...string) *Sub {
	t.Helper()
	sub, err := subscribe(roots)
	return watchReady(t, sub, err)
}

func inotifyInstances(t *testing.T) int {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc")
	}
	n := 0
	for _, e := range entries {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && strings.Contains(target, "inotify") {
			n++
		}
	}
	return n
}

func TestOneInotifyInstanceAndRootsAreRefCounted(t *testing.T) {
	before := inotifyInstances(t)
	h, rec := setup(t)
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	write(t, filepath.Join(a, "x", "f.txt"), "1")
	write(t, filepath.Join(b, "y", "g.txt"), "1")
	s1, err := h.Subscribe([]string{a})
	if err != nil {
		t.Fatal(err)
	}
	s2, _ := h.Subscribe([]string{a, b})
	s3, _ := h.Subscribe([]string{b})
	for _, s := range []*Sub{s1, s2, s3} {
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := inotifyInstances(t) - before; n != 1 {
		t.Fatalf("%d inotify instances for three subscriptions, want 1", n)
	}
	if n := h.Watched(); n != 4 { // a, a/x, b, b/y
		t.Fatalf("watched %d directories, want 4", n)
	}
	s1.Close()
	s2.Close()
	if n := h.Watched(); n != 2 {
		t.Fatalf("after releasing a: %d watched, want 2", n)
	}
	write(t, filepath.Join(a, "x", "f.txt"), "2")
	write(t, filepath.Join(b, "y", "g.txt"), "2")
	eventually(t, "change in b", func() bool { return rec.has(b, filepath.Join(b, "y", "g.txt")) })
	time.Sleep(60 * time.Millisecond)
	if rec.any(a, "f.txt") {
		t.Fatal("a released root still reports changes")
	}
	s3.Close()
	if n := h.Watched(); n != 0 {
		t.Fatalf("after closing all: %d watched", n)
	}
	if _, ok := <-s3.C; ok {
		t.Fatal("closed subscription's channel is open")
	}
	h.Close()
	if n := inotifyInstances(t) - before; n != 0 {
		t.Fatalf("%d inotify instances after Close", n)
	}
}

func TestFilesGoToTheIndexAndGitEventsToSubscribers(t *testing.T) {
	h, rec := setup(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repos", "r", "main")
	write(t, filepath.Join(repo, "src", "a.go"), "package a\n")
	write(t, filepath.Join(repo, ".gitignore"), "build/\n")
	write(t, filepath.Join(repo, "build", "out.txt"), "x")
	write(t, filepath.Join(repo, "node_modules", "m", "i.js"), "x")
	write(t, filepath.Join(repo, "nested", "README"), "x")
	git(t, repo, "init", "-q")
	git(t, repo, "add", "src", ".gitignore")
	git(t, repo, "commit", "-qm", "init")
	git(t, filepath.Join(repo, "nested"), "init", "-q") // a checkout of its own
	wt := filepath.Join(base, "repos", "r", "worktrees", "feat")
	git(t, repo, "worktree", "add", "-q", "-b", "feat", wt)
	// A root named through a symlink reports paths under that name.
	alias := filepath.Join(base, "alias")
	os.Symlink(repo, alias)

	s, err := h.Subscribe([]string{alias, wt})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(repo, "src", "b.go"), "package a\n")
	eventually(t, "new file", func() bool { return rec.has(alias, filepath.Join(alias, "src", "b.go")) })
	os.MkdirAll(filepath.Join(repo, "fresh"), 0755)
	eventually(t, "new dir", func() bool { return rec.has(alias, filepath.Join(alias, "fresh")) })
	time.Sleep(50 * time.Millisecond)
	write(t, filepath.Join(repo, "fresh", "deep.txt"), "x")
	eventually(t, "file in new dir", func() bool { return rec.has(alias, filepath.Join(alias, "fresh", "deep.txt")) })
	write(t, filepath.Join(repo, "build", "out.txt"), "y")
	write(t, filepath.Join(repo, "node_modules", "m", "i.js"), "y")
	write(t, filepath.Join(repo, "nested", "README"), "y")
	write(t, filepath.Join(repo, "src", "a.go"), "package a // marker\n")
	eventually(t, "change", func() bool { return rec.has(alias, filepath.Join(alias, "src", "a.go")) })
	time.Sleep(60 * time.Millisecond)
	for _, part := range []string{"build", "node_modules", "nested", ".git"} {
		if rec.any(alias, part) {
			t.Errorf("%s reported: %v", part, rec.files[alias])
		}
	}

	next := func(root string) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case ev := <-s.C:
				if ev.Type == "git" && ev.Root == root {
					return
				}
			case <-timeout:
				t.Fatalf("no git event for %s", root)
			}
		}
	}
	git(t, repo, "add", "src/b.go")
	next(alias)
	// The worktree's HEAD and index live in .git/worktrees/feat.
	write(t, filepath.Join(wt, "w.txt"), "w")
	git(t, wt, "add", "w.txt")
	next(wt)
	git(t, wt, "checkout", "-q", "-b", "feat2")
	next(wt)
	rec.mu.Lock()
	gitCalls := rec.git[wt]
	rec.mu.Unlock()
	if gitCalls == 0 {
		t.Fatal("OnGit not called")
	}
}

// Watching gates the git status cache (F3): only a root the hub is actively
// watching, and that is itself a work tree root, has an event stream covering
// its git metadata.
func TestWatchingRequiresActiveWorkTreeRoot(t *testing.T) {
	h, _ := setup(t)
	defer h.Close()
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	plain := t.TempDir()
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	s, err := h.Subscribe([]string{repo, plain, sub})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !h.Watching(repo) {
		t.Error("a watched work tree root must be cacheable")
	}
	if h.Watching(plain) {
		t.Error("a directory that is not a work tree root must not be cacheable")
	}
	if h.Watching(sub) {
		t.Error("a sub-directory root must not be cacheable")
	}
	s.Close()
	if h.Watching(repo) {
		t.Error("a released root must not be cacheable")
	}
}

// F3: the cache is invalidated before the page is told to refresh, so a
// ref-only change (whose stat stamp may look unchanged to an event-less read)
// cannot answer that refresh from the old cache. OnGit blocks here: with the
// correct order no git event can arrive while it is blocked; with the old
// broadcast-then-invalidate order the event arrives first.
func TestGitEventInvalidatesBeforeItIsBroadcast(t *testing.T) {
	h, rec := setup(t)
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.OnGit = func(string) {
		once.Do(func() { close(entered) })
		<-release
	}
	sub, err := h.Subscribe([]string{repo})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "change")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatalf("OnGit never ran; files=%v git=%v", rec.files, rec.git)
	}
	// OnGit is now blocked. The page must not have been told to refresh yet.
	for deadline := time.After(150 * time.Millisecond); ; {
		select {
		case ev := <-sub.C:
			if ev.Type == "git" {
				t.Fatal("the git event was broadcast before the cache was invalidated")
			}
		case <-deadline:
			goto released
		}
	}
released:
	close(release)
	for deadline := time.After(5 * time.Second); ; {
		select {
		case ev := <-sub.C:
			if ev.Type == "git" {
				return // invalidated first, then broadcast: the fix
			}
		case <-deadline:
			t.Fatalf("no git event after invalidation; files=%v git=%v", rec.files, rec.git)
		}
	}
}

func TestOverlappingContextsShareCatchUpInReadyOrder(t *testing.T) {
	h, _ := setup(t)
	shared := t.TempDir()
	both, err := h.SubscribeContext([]string{shared, t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer both.Close()
	single := subscribeReady(t, h.SubscribeContext, shared)
	defer single.Close()
	// The second context can become ready before the first has finished
	// waiting for its unrelated root.
	if single.ContinuouslyCovered(shared) {
		t.Fatal("an earlier subscription has not scheduled a refresh yet")
	}
	var calls int
	refresh := func() { calls++ }
	single.CatchUp(t.Context(), shared, refresh)
	watchReady(t, both, nil)
	both.CatchUp(t.Context(), shared, refresh)
	if calls != 1 || !both.ContinuouslyCovered(shared) {
		t.Fatalf("shared root refreshes = %d, want one and continuous coverage", calls)
	}
}

func TestFileSubscriptionsLeaveRecentContextsIntact(t *testing.T) {
	h, rec := setup(t)
	root := t.TempDir()
	roots := []string{root}
	for _, active := range []bool{false, true} {
		s := subscribeReady(t, h.SubscribeContext, roots...)
		if !active {
			s.Close()
		}
		files := subscribeReady(t, h.SubscribeFiles, roots...)
		s.Close()
		files.Close()
		if h.Status(root).Watched == 0 {
			t.Fatalf("file subscription evicted a retained context (active=%v)", active)
		}
	}
	file := filepath.Join(root, "later.go")
	write(t, file, "package p")
	eventually(t, "retained edits after a file subscriber leaves", func() bool { return rec.has(root, file) })
}

func TestFileEventInvalidatesBeforeItIsBroadcast(t *testing.T) {
	h, _ := setup(t)
	root := t.TempDir()
	git(t, root, "init", "-q", "--template=")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	h.OnFiles = func(string, []string) {
		entered <- struct{}{}
		<-release
	}
	sub := subscribeReady(t, h.SubscribeFiles, root)
	defer sub.Close()
	window, err := h.SubscribeContext([]string{root})
	window = watchReady(t, window, err)
	defer window.Close()
	window.CatchUp(t.Context(), root, func() {})
	write(t, filepath.Join(root, "file.go"), "package p\n")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("OnFiles never ran")
	}
	if h.CoversGitStatus(root) || window.ContinuouslyCovered(root) {
		t.Fatal("a second window could reuse status from before the edit")
	}
	select {
	case ev := <-sub.C:
		t.Fatalf("event delivered before file invalidation: %+v", ev)
	default:
	}
	unblock()
	waitEvent(t, sub, "files", root)
	eventually(t, "status reusable after invalidation", func() bool {
		return h.CoversGitStatus(root) && window.ContinuouslyCovered(root)
	})
}

// WF-06: the review view asks for working-tree changes of its repositories.
// A file subscription gets one {type:"files"} per batch (also with no OnFiles
// hook installed), an ordinary or context subscription of the same root does
// not, ignored directories stay silent, and no second inotify instance opens.
func TestFileSubscriptionsGetFileEvents(t *testing.T) {
	// A batch is FileDebounce from its first change, so the burst below must
	// fit in it even on a loaded machine; the "no second event" waits are
	// longer than one batch so a split burst would be seen.
	debounce(t, 250*time.Millisecond, 40*time.Millisecond)
	h := NewHub() // no OnFiles: the server always sets one, the event must not depend on it
	t.Cleanup(func() { h.Close() })
	repo := t.TempDir()
	write(t, filepath.Join(repo, "src", "a.go"), "package a\n")
	write(t, filepath.Join(repo, ".gitignore"), "build/\n")
	write(t, filepath.Join(repo, "build", "out.txt"), "x")
	git(t, repo, "init", "-q")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "init")
	before := inotifyInstances(t)
	plain, err := h.SubscribeContext([]string{repo})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	files, err := h.SubscribeFiles([]string{repo})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	for _, s := range []*Sub{plain, files} {
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := inotifyInstances(t); n > before+1 || n < 1 {
		t.Fatalf("inotify instances %d → %d", before, n)
	}
	drain := func(s *Sub) {
		for {
			select {
			case <-s.C:
			case <-time.After(80 * time.Millisecond):
				return
			}
		}
	}
	drain(plain)
	drain(files)
	wait := func(s *Sub, kind string, d time.Duration) bool {
		timeout := time.After(d)
		for {
			select {
			case ev := <-s.C:
				if ev.Type == kind && ev.Root == repo {
					return true
				}
			case <-timeout:
				return false
			}
		}
	}
	// A burst is one batch: the debounce merges it.
	for i := range 5 {
		write(t, filepath.Join(repo, "src", "a.go"), strings.Repeat("x", i))
	}
	if !wait(files, "files", 5*time.Second) {
		t.Fatal("file subscription got no files event")
	}
	if wait(files, "files", 2*FileDebounce) {
		t.Fatal("one burst produced two files events")
	}
	if wait(plain, "files", 100*time.Millisecond) {
		t.Fatal("a context subscription got a files event")
	}
	write(t, filepath.Join(repo, "build", "out.txt"), "y") // ignored directory
	if wait(files, "files", 2*FileDebounce) {
		t.Fatal("an ignored directory produced a files event")
	}
	git(t, repo, "add", "src/a.go")
	if !wait(files, "git", 5*time.Second) {
		t.Fatal("file subscription lost git events")
	}
	// After the file subscription closes the root no longer collects batches
	// for it (the context subscription keeps the root watched).
	files.Close()
	h.mu.Lock()
	n := h.roots[repo].fileSubs
	h.mu.Unlock()
	if n != 0 {
		t.Fatalf("fileSubs = %d after Close", n)
	}
}

// SubscribePaths reports which files changed, as subscribed, on the hub's
// one watcher, including files in a directory created after the start; after
// Close it reports nothing.
func TestSubscribePathsReportsChangedFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "p1"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := NewHub()
	defer h.Close()
	got := make(chan []string, 16)
	sub, err := h.SubscribePaths([]string{dir}, func(root string, paths []string) {
		if root == dir {
			got <- paths
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := sub.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitPath := func(want string) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case paths := <-got:
				for _, p := range paths {
					if p == want {
						return
					}
				}
			case <-timeout:
				t.Fatalf("no change reported for %s", want)
			}
		}
	}
	a := filepath.Join(dir, "p1", "a.jsonl")
	write(t, a, "x")
	waitPath(a)
	if err := os.MkdirAll(filepath.Join(dir, "p2"), 0o755); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the new directory's watch
	b := filepath.Join(dir, "p2", "b.jsonl")
	write(t, b, "y")
	waitPath(b)
	sub.Close()
	if h.Watched() != 0 {
		t.Fatalf("%d directories still watched", h.Watched())
	}
	write(t, a, "z")
	select {
	case paths := <-got:
		t.Fatalf("change reported after Close: %v", paths)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestRecreatedDirectoryUsesCurrentIgnoreRules(t *testing.T) {
	old := MaxWatches
	t.Cleanup(func() { MaxWatches = old })
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	rules := filepath.Join(repo, ".gitignore")
	write(t, rules, "rebuilt/src/\nempty/ignored/\n")
	// Git may report the allowed parent as well as the ignored child
	// when no other files exist in the parent.
	write(t, filepath.Join(repo, "empty", "ignored", "file.go"), "package ignored\n")
	rebuilt := filepath.Join(repo, "rebuilt")
	write(t, filepath.Join(rebuilt, "keep.go"), "package keep\n")
	write(t, filepath.Join(rebuilt, "src", "old.go"), "package old\n")

	h, rec := setup(t)
	sub := subscribeReady(t, h.Subscribe, repo)
	defer sub.Close()
	r := sub.roots[repo]
	watches := func(path string) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		_, ok := r.dirs[filepath.Join(r.real, path)]
		return ok
	}
	if !watches("rebuilt") || watches("rebuilt/src") {
		t.Fatal("initial watches did not apply the original ignore rules")
	}
	if !watches("empty") || watches("empty/ignored") {
		t.Fatal("initial listing confused an allowed parent with its ignored child")
	}
	visible := filepath.Join(repo, "empty", "new.go")
	write(t, visible, "package visible\n")
	eventually(t, "new file below allowed parent", func() bool { return rec.has(repo, visible) })
	if err := os.RemoveAll(rebuilt); err != nil {
		t.Fatal(err)
	}
	eventually(t, "removed directory watch released", func() bool { return !watches("rebuilt") })
	write(t, rules, "rebuilt/discard/\n")
	staged := filepath.Join(t.TempDir(), "rebuilt")
	write(t, filepath.Join(staged, "src", "first.go"), "package visible\n")
	write(t, filepath.Join(staged, "discard", "first.go"), "package ignored\n")
	if err := os.Rename(staged, rebuilt); err != nil {
		t.Fatal(err)
	}
	first := filepath.Join(rebuilt, "src", "first.go")
	eventually(t, "existing file reported after directory recreation", func() bool { return rec.has(repo, first) })
	if !watches("rebuilt/src") || watches("rebuilt/discard") {
		t.Fatal("recreated tree did not apply the current ignore rules")
	}
	later := filepath.Join(rebuilt, "src", "later.go")
	write(t, later, "package visible\n")
	eventually(t, "later write in formerly ignored directory", func() bool { return rec.has(repo, later) })

	// A rule change may also reveal a directory without recreating it.
	eventually(t, "previously ignored child now watched", func() bool { return watches("empty/ignored") })
	revealed := filepath.Join(repo, "empty", "ignored", "revealed.go")
	write(t, revealed, "package visible\n")
	eventually(t, "edit after rules changed", func() bool { return rec.has(repo, revealed) })
	// At capacity the tree that became ignored must free its slot first.
	h.mu.Lock()
	MaxWatches = h.watchedLocked()
	h.mu.Unlock()
	write(t, rules, "empty/ignored/\n")
	eventually(t, "watch moved to the newly visible child", func() bool {
		return watches("rebuilt/discard") && !watches("empty/ignored")
	})
	if st := h.Status(repo); st.Truncated {
		t.Fatalf("switching ignore rules exhausted the watch budget: %+v", st)
	}
}

func TestBulkDirCreateBatchesCheckIgnoreAndDeliversRapidFiles(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	write(t, filepath.Join(repo, ".gitignore"), "ignored_bulk/\n")
	write(t, filepath.Join(repo, "seed.txt"), "seed\n")
	git(t, repo, "init", "-q")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "init")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(base, "bin")
	logPath := filepath.Join(base, "git-calls.log")
	write(t, filepath.Join(binDir, "git"), fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", logPath, realGit))
	if err := os.Chmod(filepath.Join(binDir, "git"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	h, rec := setup(t)

	sub, err := h.Subscribe([]string{repo})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Reset git log after initial activate.
	_ = os.WriteFile(logPath, nil, 0600)

	// Create 120 top-level directories in a tight burst and immediately write files inside them
	// (no sleep between MkdirAll and WriteFile) plus an ignored directory.
	const dirCount = 120
	for i := 0; i < dirCount; i++ {
		d := filepath.Join(repo, fmt.Sprintf("bulk_%03d", i))
		if err := os.Mkdir(d, 0755); err != nil {
			t.Fatal(err)
		}
		if i == 0 || i == dirCount-1 {
			if err := os.WriteFile(filepath.Join(d, "rapid.txt"), []byte("fast\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.MkdirAll(filepath.Join(repo, "ignored_bulk", "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ignored_bulk", "sub", "skip.txt"), []byte("no\n"), 0644); err != nil {
		t.Fatal(err)
	}

	firstRapid := filepath.Join(repo, "bulk_000", "rapid.txt")
	lastRapid := filepath.Join(repo, fmt.Sprintf("bulk_%03d", dirCount-1), "rapid.txt")
	eventually(t, "rapid file in first dir", func() bool { return rec.has(repo, firstRapid) })
	eventually(t, "rapid file in last dir", func() bool { return rec.has(repo, lastRapid) })

	// Also verify the newly watched leaf dir receives subsequent writes.
	later := filepath.Join(repo, fmt.Sprintf("bulk_%03d", dirCount-1), "later.txt")
	write(t, later, "later\n")
	eventually(t, "later write in new dir", func() bool { return rec.has(repo, later) })

	if st := h.Status(repo); st.Truncated {
		t.Fatalf("hub truncated during bulk dir create: %+v", st)
	}
	if rec.has(repo, filepath.Join(repo, "ignored_bulk", "sub", "skip.txt")) {
		t.Fatal("ignored directory file was reported")
	}
	rawLog, _ := os.ReadFile(logPath)
	ignoreQueries := 0
	for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		if strings.Contains(line, "ls-files") {
			t.Fatalf("new directories triggered another checkout listing: %s", line)
		}
		if strings.Contains(line, "check-ignore") {
			ignoreQueries++
		}
	}
	t.Logf("%d new directories, %d batched ignore checks, no checkout listings", dirCount, ignoreQueries)
	if ignoreQueries == 0 || ignoreQueries >= dirCount/2 {
		t.Fatalf("expected batched Git ignore queries for %d dirs, got %d", dirCount, ignoreQueries)
	}
}

func TestReleaseLockedScalesWithReleasedRoot(t *testing.T) {
	h := NewHub()
	defer h.Close()

	big := &root{path: "/big", real: "/big", refs: 1, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
	small := &root{path: "/small", real: "/small", refs: 1, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
	h.roots[big.path] = big
	h.roots[small.path] = small

	const bigN = 20000
	for i := 0; i < bigN; i++ {
		d := fmt.Sprintf("/big/d%05d", i)
		h.attachOwnerLocked(false, d, big)
	}
	for i := 0; i < 3; i++ {
		d := fmt.Sprintf("/small/s%d", i)
		h.attachOwnerLocked(false, d, small)
	}
	if got := h.Status(big.path).Watched; got != bigN {
		t.Fatalf("big watched = %d, want %d", got, bigN)
	}
	if got := h.Status(small.path).Watched; got != 3 {
		t.Fatalf("small watched = %d, want 3", got)
	}

	var toRemove []string
	start := time.Now()
	h.releaseLocked(small, &toRemove)
	elapsed := time.Since(start)
	if len(toRemove) != 3 {
		t.Fatalf("toRemove = %v, want 3 small dirs", toRemove)
	}
	if len(h.dirs) != bigN {
		t.Fatalf("h.dirs = %d, want %d", len(h.dirs), bigN)
	}
	if elapsed > 20*time.Millisecond {
		t.Fatalf("releaseLocked took %v for 3-dir root (scanned global dirs?)", elapsed)
	}
}

func TestWorktreeGitEventIsolationAndRefTargets(t *testing.T) {
	h, rec := setup(t)
	base := t.TempDir()
	remote := filepath.Join(base, "origin.git")
	if err := os.MkdirAll(remote, 0755); err != nil {
		t.Fatal(err)
	}
	git(t, remote, "init", "--bare", "-q")

	mainRepo := filepath.Join(base, "main")
	write(t, filepath.Join(mainRepo, "a.txt"), "base\n")
	git(t, mainRepo, "init", "-q")
	git(t, mainRepo, "add", ".")
	git(t, mainRepo, "commit", "-qm", "init")
	git(t, mainRepo, "remote", "add", "origin", remote)
	git(t, mainRepo, "push", "-qu", "origin", "master")

	wt1 := filepath.Join(base, "wt1")
	wt2 := filepath.Join(base, "wt2")
	wtSlash := filepath.Join(base, "wt-slash")
	wtTracked := filepath.Join(base, "wt-tracked")
	git(t, mainRepo, "worktree", "add", "-q", "-b", "feat1", wt1)
	git(t, mainRepo, "worktree", "add", "-q", "-b", "feat2", wt2)
	git(t, mainRepo, "worktree", "add", "-q", "-b", "feat/a/b", wtSlash)
	git(t, mainRepo, "worktree", "add", "-q", "-b", "custom-track", wtTracked)
	// Custom tracked upstream: custom-track -> origin/master.
	git(t, wtTracked, "branch", "--set-upstream-to=origin/master", "custom-track")
	// Push feat1 and feat2 so refs/remotes/origin/ exists and has sibling loose refs.
	git(t, wt1, "push", "-qu", "origin", "feat1")
	git(t, wt2, "push", "-qu", "origin", "feat2")

	sub, err := h.Subscribe([]string{mainRepo, wt1, wt2, wtSlash, wtTracked})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}

	gitCount := func(root string) int {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[root]
	}
	resetCounts := func() {
		time.Sleep(100 * time.Millisecond)
		rec.mu.Lock()
		clear(rec.git)
		rec.mu.Unlock()
	}

	// 1. Main-repo git add/commit + MERGE_HEAD/FETCH_HEAD must notify mainRepo
	//    only, NOT linked worktrees.
	resetCounts()
	write(t, filepath.Join(mainRepo, "a.txt"), "main-edit\n")
	git(t, mainRepo, "add", "a.txt")
	git(t, mainRepo, "commit", "-qm", "main commit")
	write(t, filepath.Join(mainRepo, ".git", "MERGE_HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
	write(t, filepath.Join(mainRepo, ".git", "FETCH_HEAD"), "0123456789abcdef0123456789abcdef01234567\n")
	_ = os.Remove(filepath.Join(mainRepo, ".git", "MERGE_HEAD"))
	_ = os.Remove(filepath.Join(mainRepo, ".git", "FETCH_HEAD"))
	eventually(t, "mainRepo git event", func() bool { return gitCount(mainRepo) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, wt := range []string{wt1, wt2, wtSlash, wtTracked} {
		if n := gitCount(wt); n != 0 {
			t.Errorf("main-repo activity cross-fired on %s (%d events)", filepath.Base(wt), n)
		}
	}

	// 2. Sibling worktrees must not cross-fire on commits or pushes.
	resetCounts()
	write(t, filepath.Join(wt1, "f1.txt"), "one\n")
	git(t, wt1, "add", "f1.txt")
	git(t, wt1, "commit", "-qm", "wt1 commit")
	git(t, wt1, "push", "-q", "origin", "feat1")
	eventually(t, "wt1 git event", func() bool { return gitCount(wt1) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{mainRepo, wt2, wtSlash, wtTracked} {
		if n := gitCount(other); n != 0 {
			t.Errorf("wt1 commit+push cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}

	// 3. Slashed branch (feat/a/b) fires on first push (creating nested remote
	//    ref directories under existing refs/remotes/origin/) and subsequent push,
	//    without cross-firing on mainRepo/wt1/wt2/wtTracked.
	resetCounts()
	write(t, filepath.Join(wtSlash, "s.txt"), "slash1\n")
	git(t, wtSlash, "add", "s.txt")
	git(t, wtSlash, "commit", "-qm", "slash commit 1")
	eventually(t, "wtSlash commit event", func() bool { return gitCount(wtSlash) > 0 })
	resetCounts()
	git(t, wtSlash, "push", "-q", "origin", "feat/a/b")
	eventually(t, "wtSlash first push event", func() bool { return gitCount(wtSlash) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{mainRepo, wt1, wt2, wtTracked} {
		if n := gitCount(other); n != 0 {
			t.Errorf("wtSlash first push cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}
	// Second push updates refs/remotes/origin/feat/a/b directly (after refreshGitWatches).
	resetCounts()
	git(t, wtSlash, "commit", "-q", "--allow-empty", "-m", "slash commit 2")
	eventually(t, "wtSlash commit 2", func() bool { return gitCount(wtSlash) > 0 })
	resetCounts()
	git(t, wtSlash, "push", "-q", "origin", "feat/a/b")
	eventually(t, "wtSlash second push event", func() bool { return gitCount(wtSlash) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{mainRepo, wt1, wt2, wtTracked} {
		if n := gitCount(other); n != 0 {
			t.Errorf("wtSlash second push cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}

	// 4. Custom tracked upstream (custom-track -> origin/master) fires when
	//    origin/master updates (e.g. mainRepo pushes master), without firing wt1/wt2/wtSlash.
	resetCounts()
	git(t, mainRepo, "commit", "-q", "--allow-empty", "-m", "advance master")
	git(t, mainRepo, "push", "-q", "origin", "master")
	eventually(t, "wtTracked notified on origin/master update", func() bool { return gitCount(wtTracked) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{wt1, wt2, wtSlash} {
		if n := gitCount(other); n != 0 {
			t.Errorf("origin/master push cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}

	// 5. packed-refs still notifies linked worktrees.
	resetCounts()
	git(t, mainRepo, "pack-refs", "--all")
	for _, root := range []string{mainRepo, wt1, wt2, wtSlash, wtTracked} {
		eventually(t, "packed-refs event for "+filepath.Base(root), func() bool { return gitCount(root) > 0 })
	}
}

func TestGitRefWatchRecoversAfterPackRefsDeletesAndRecreatesBranchDir(t *testing.T) {
	h, rec := setup(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainRepo := filepath.Join(base, "main")
	write(t, filepath.Join(mainRepo, "a.txt"), "base\n")
	git(t, mainRepo, "init", "-q")
	git(t, mainRepo, "add", ".")
	git(t, mainRepo, "commit", "-qm", "init")
	git(t, mainRepo, "checkout", "-q", "-b", "feat/a")
	wtB := filepath.Join(base, "wt-b")
	git(t, mainRepo, "worktree", "add", "-q", "-b", "feat/b", wtB)

	sub, err := h.Subscribe([]string{mainRepo, wtB})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}

	gitCount := func(root string) int {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[root]
	}
	resetCounts := func() {
		time.Sleep(120 * time.Millisecond)
		rec.mu.Lock()
		clear(rec.git)
		rec.mu.Unlock()
	}

	// 1. pack-refs --all deletes empty .git/refs/heads/feat, then an immediate
	//    commit on feat/a recreates .git/refs/heads/feat on a new inode.
	git(t, mainRepo, "pack-refs", "--all")
	git(t, mainRepo, "commit", "-q", "--allow-empty", "-m", "recreate-dir")
	eventually(t, "git event after pack-refs+commit", func() bool {
		return gitCount(mainRepo) > 0 && gitCount(wtB) > 0
	})
	resetCounts()

	// Subsequent ref-only commits on both feat/a and feat/b must still be observed.
	git(t, mainRepo, "commit", "-q", "--allow-empty", "-m", "after-recreate-a")
	eventually(t, "mainRepo commit observed after ref dir recreate", func() bool {
		return gitCount(mainRepo) > 0
	})
	resetCounts()
	git(t, wtB, "commit", "-q", "--allow-empty", "-m", "after-recreate-b")
	eventually(t, "wtB commit observed after ref dir recreate", func() bool {
		return gitCount(wtB) > 0
	})

	// 2. pack-refs --all WITHOUT immediate commit must fall back to watching
	//    refs/heads so a later commit recreating refs/heads/feat is observed.
	git(t, mainRepo, "pack-refs", "--all")
	featDir := filepath.Join(mainRepo, ".git", "refs", "heads", "feat")
	headsDir := filepath.Join(mainRepo, ".git", "refs", "heads")
	eventually(t, "deleted feat dir unowned and refs/heads watched", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.gitDirs[featDir] == nil && h.gitDirs[headsDir] != nil
	})
	resetCounts()
	git(t, wtB, "commit", "-q", "--allow-empty", "-m", "late-recreate-b")
	eventually(t, "wtB commit observed via fallback refs/heads watch", func() bool {
		return gitCount(wtB) > 0
	})
}

func TestConcurrentRefreshGitWatchesDoesNotUnownCurrentBranch(t *testing.T) {
	h, rec := setup(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	write(t, filepath.Join(repo, "a.txt"), "base\n")
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")
	git(t, repo, "branch", "alpha/x")
	git(t, repo, "branch", "beta/y")

	sub, err := h.Subscribe([]string{repo})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}

	h.mu.Lock()
	r := h.roots[repo]
	h.mu.Unlock()
	if r == nil {
		t.Fatal("root missing")
	}
	alphaDir := filepath.Join(repo, ".git", "refs", "heads", "alpha")
	betaDir := filepath.Join(repo, ".git", "refs", "heads", "beta")

	// Point HEAD to alpha/x while holding fsMu so call #1 reads alpha/x and
	// pauses inside h.own(true, alphaDir, r) waiting on fsMu.
	headPath := filepath.Join(repo, ".git", "HEAD")
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/alpha/x\n"), 0644); err != nil {
		t.Fatal(err)
	}

	h.fsMu.Lock()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		h.refreshGitWatches(r)
	}()

	eventually(t, "call #1 entered refresh with alpha/x targets", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return r.gitRefreshing && r.gitRefTargets[alphaDir]["x"]
	})

	// Switch HEAD to beta/y and invoke a concurrent refreshGitWatches(r).
	// Call #2 must coalesce (setting gitRefreshPending) and return immediately
	// rather than racing call #1.
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/beta/y\n"), 0644); err != nil {
		h.fsMu.Unlock()
		t.Fatal(err)
	}
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		h.refreshGitWatches(r)
	}()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		h.fsMu.Unlock()
		t.Fatal("concurrent refreshGitWatches blocked instead of coalescing")
	}
	h.mu.Lock()
	pending := r.gitRefreshPending
	h.mu.Unlock()
	if !pending {
		h.fsMu.Unlock()
		t.Fatal("expected gitRefreshPending to be set by coalesced call")
	}

	h.fsMu.Unlock()
	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("call #1 did not finish after releasing fsMu")
	}

	// Final state must own betaDir (current branch) and NOT stale alphaDir.
	h.mu.Lock()
	_, ownsBeta := r.gitDirs[betaDir]
	_, ownsAlpha := r.gitDirs[alphaDir]
	betaTarget := r.gitRefTargets[betaDir]["y"]
	stillRefreshing := r.gitRefreshing
	h.mu.Unlock()
	if !ownsBeta || ownsAlpha || !betaTarget || stillRefreshing {
		t.Fatalf("post-race watch state: ownsBeta=%v ownsAlpha=%v betaTarget=%v refreshing=%v", ownsBeta, ownsAlpha, betaTarget, stillRefreshing)
	}

	// A commit on beta/y (ref-only update, HEAD unchanged) must deliver OnGit.
	time.Sleep(120 * time.Millisecond)
	rec.mu.Lock()
	clear(rec.git)
	rec.mu.Unlock()
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "beta-commit")
	eventually(t, "commit on beta/y observed after concurrent refresh", func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[repo] > 0
	})
}

func TestInvalidDotGitWatchesPlainFolderWithoutTruncation(t *testing.T) {
	base := t.TempDir()
	// Parent git repo ignores sub/ and fresh/ so climbing would silence watches.
	parent := filepath.Join(base, "parent")
	write(t, filepath.Join(parent, ".gitignore"), "sub/\nfresh/\n")
	write(t, filepath.Join(parent, "seed.txt"), "seed\n")
	git(t, parent, "init", "-q")
	git(t, parent, "add", ".gitignore", "seed.txt")
	git(t, parent, "commit", "-qm", "init")

	cases := []struct {
		name  string
		root  string
		setup func(root string)
	}{
		{
			name: "standalone empty .git dir",
			root: filepath.Join(base, "empty-standalone"),
			setup: func(root string) {
				if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "nested empty .git dir inside parent repo",
			root: filepath.Join(parent, "empty-nested"),
			setup: func(root string) {
				if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "corrupt HEAD inside parent repo",
			root: filepath.Join(parent, "corrupt-head"),
			setup: func(root string) {
				if err := os.MkdirAll(filepath.Join(root, ".git", "objects"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(root, ".git", "refs"), 0o755); err != nil {
					t.Fatal(err)
				}
				write(t, filepath.Join(root, ".git", "HEAD"), "garbage\n")
			},
		},
		{
			name: "broken .git file inside parent repo",
			root: filepath.Join(parent, "dangling-gitfile"),
			setup: func(root string) {
				write(t, filepath.Join(root, ".git"), "gitdir: ./missing\n")
			},
		},
		{
			name: "core.bare=true inside parent repo",
			root: filepath.Join(parent, "bare-root"),
			setup: func(root string) {
				git(t, root, "init", "-q")
				git(t, root, "config", "core.bare", "true")
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, rec := setup(t)
			write(t, filepath.Join(tc.root, "sub", "a.go"), "package p\n")
			tc.setup(tc.root)

			s, err := h.SubscribeContext([]string{tc.root})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Ready(context.Background()); err != nil {
				t.Fatal(err)
			}

			st := h.Status(tc.root)
			if st.Truncated || st.Reason != "" || st.Error != "" || st.GitError == "" || st.Watched != 2 {
				t.Fatalf("status = %+v, want non-truncated with GitError and 2 watched dirs", st)
			}
			if h.Watching(tc.root) {
				t.Fatal("invalid .git root must not report git metadata Watching=true")
			}

			// File changes inside sub/ are watched normally.
			target := filepath.Join(tc.root, "sub", "a.go")
			write(t, target, "package p // edited\n")
			eventually(t, "file edit in invalid-.git root", func() bool { return rec.has(tc.root, target) })

			// Newly created directory (even one ignored by parent's .gitignore) is watched without climbing.
			freshFile := filepath.Join(tc.root, "fresh", "b.go")
			if err := os.MkdirAll(filepath.Dir(freshFile), 0o755); err != nil {
				t.Fatal(err)
			}
			write(t, freshFile, "package fresh\n")
			eventually(t, "new dir file in invalid-.git root", func() bool { return rec.has(tc.root, freshFile) })
			if st2 := h.Status(tc.root); st2.Truncated || st2.Error != "" || st2.GitError == "" {
				t.Fatalf("status after new dir = %+v", st2)
			}
		})
	}
}

func TestRuntimeDotGitRemovalDoesNotClimbParentGitignore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, child string)
	}{
		{
			name: "remove .git directory at runtime",
			mutate: func(t *testing.T, child string) {
				if err := os.RemoveAll(filepath.Join(child, ".git")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "corrupt HEAD at runtime",
			mutate: func(t *testing.T, child string) {
				write(t, filepath.Join(child, ".git", "HEAD"), "ref: foo\n")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			parent := filepath.Join(base, "parent")
			write(t, filepath.Join(parent, ".gitignore"), "fresh/\n")
			write(t, filepath.Join(parent, "seed.txt"), "seed\n")
			git(t, parent, "init", "-q")
			git(t, parent, "add", ".gitignore", "seed.txt")
			git(t, parent, "commit", "-qm", "init")

			child := filepath.Join(parent, "child")
			write(t, filepath.Join(child, "a.go"), "package child\n")
			git(t, child, "init", "-q")

			h, rec := setup(t)
			s, err := h.SubscribeContext([]string{child})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if err := s.Ready(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !h.Watching(child) {
				t.Fatal("expected valid child repo to report Watching=true")
			}

			tc.mutate(t, child)

			// Creating a directory named "fresh" (ignored by parent's .gitignore)
			// must still be watched rather than climbing to parent.
			freshDir := filepath.Join(child, "fresh")
			if err := os.MkdirAll(freshDir, 0o755); err != nil {
				t.Fatal(err)
			}
			freshFile := filepath.Join(freshDir, "added.go")
			write(t, freshFile, "package fresh\n")
			eventually(t, "file in fresh/ after runtime .git mutation", func() bool {
				return rec.has(child, freshFile)
			})
		})
	}
}

func TestTrailingSpaceRepoWatchesWithoutGitError(t *testing.T) {
	base := t.TempDir()
	endSpace := filepath.Join(base, "end ")
	write(t, filepath.Join(endSpace, "a.go"), "package p\n")
	git(t, endSpace, "init", "-q")

	h, _ := setup(t)
	s, err := h.SubscribeContext([]string{endSpace})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := h.Status(endSpace)
	if st.Truncated || st.Error != "" || st.GitError != "" {
		t.Fatalf("trailing-space repo status = %+v, want clean without GitError", st)
	}
	if !h.Watching(endSpace) {
		t.Fatal("trailing-space git repo must report Watching=true")
	}
}

func TestActivateRetriesSynchronouslyOnConcurrentIgnoreRevChange(t *testing.T) {
	blockDirWorkers := func(t *testing.T, h *Hub) func() {
		t.Helper()
		for range cap(h.dirSlots) {
			h.dirSlots <- struct{}{}
		}
		var once sync.Once
		release := func() {
			once.Do(func() {
				for range cap(h.dirSlots) {
					<-h.dirSlots
				}
			})
		}
		t.Cleanup(release)
		return release
	}

	assertOwned := func(t *testing.T, h *Hub, repo string, wantOwned, wantAbsent []string) {
		t.Helper()
		h.mu.Lock()
		defer h.mu.Unlock()
		r := h.roots[repo]
		if r == nil {
			t.Fatalf("root %s missing", repo)
		}
		for _, rel := range wantOwned {
			dir := r.real
			if rel != "" {
				dir = filepath.Join(r.real, rel)
			}
			if _, ok := r.dirs[dir]; !ok {
				t.Fatalf("expected %s to be watched on Ready; owned=%v", dir, r.dirs)
			}
		}
		for _, rel := range wantAbsent {
			dir := filepath.Join(r.real, rel)
			if _, ok := r.dirs[dir]; ok {
				t.Fatalf("expected %s not to be watched on Ready", dir)
			}
		}
	}

	t.Run("git index update during activate", func(t *testing.T) {
		h, rec := setup(t)
		repo := t.TempDir()
		write(t, filepath.Join(repo, ".gitignore"), "ignored/\n")
		write(t, filepath.Join(repo, "ignored", "skip.txt"), "skip\n")
		write(t, filepath.Join(repo, "src", "deep", "existing.go"), "package deep\n")
		write(t, filepath.Join(repo, "pkg", "untouched.go"), "package pkg\n")
		git(t, repo, "init", "-q", "--template=")
		git(t, repo, "add", ".gitignore")
		git(t, repo, "commit", "-qm", "init")

		releaseSlots := blockDirWorkers(t, h)

		var hookOnce sync.Once
		triggered := false
		h.IncludeIgnored = func(rel string) bool {
			if rel != "ignored" {
				return false
			}
			hookOnce.Do(func() {
				triggered = true
				if h.CoversGitStatus(repo) {
					t.Errorf("CoversGitStatus reported true before subdirectories were watched")
				}
				h.mu.Lock()
				r := h.roots[repo]
				beforeRev := r.ignoreRev
				h.mu.Unlock()
				git(t, repo, "add", "pkg/untouched.go")
				eventually(t, "index change increments ignoreRev during activate", func() bool {
					h.mu.Lock()
					defer h.mu.Unlock()
					return r.ignoreRev > beforeRev
				})
				if h.CoversGitStatus(repo) {
					t.Errorf("CoversGitStatus reported true after ignoreRev bump while subdirectories were still unwatched")
				}
			})
			return false
		}

		s, err := h.SubscribeContext([]string{repo})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !triggered {
			t.Fatal("IncludeIgnored hook never fired during activate")
		}

		// Subdirectories must already be watched before dirWorker can even run.
		assertOwned(t, h, repo, []string{"", "src", filepath.Join("src", "deep"), "pkg"}, []string{"ignored"})

		target := filepath.Join(repo, "src", "deep", "existing.go")
		untouched := filepath.Join(repo, "pkg", "untouched.go")
		write(t, target, "package deep // edited\n")
		eventually(t, "subdirectory edit delivered immediately after Ready", func() bool {
			return rec.has(repo, target)
		})
		if rec.has(repo, untouched) {
			t.Fatalf("OnFiles flooded with pre-existing untouched file %s", untouched)
		}

		releaseSlots()
		eventually(t, "CoversGitStatus settles true", func() bool {
			return h.CoversGitStatus(repo)
		})
		time.Sleep(60 * time.Millisecond)
		if rec.has(repo, untouched) {
			t.Fatalf("OnFiles flooded with pre-existing untouched file %s after dirWorker release", untouched)
		}
	})

	t.Run("gitignore un-ignore during activate restarts check-ignore", func(t *testing.T) {
		h, rec := setup(t)
		repo := t.TempDir()
		write(t, filepath.Join(repo, ".gitignore"), "ignored/\n")
		write(t, filepath.Join(repo, "ignored", "sub", "kept.go"), "package kept\n")
		write(t, filepath.Join(repo, "src", "deep", "existing.go"), "package deep\n")
		write(t, filepath.Join(repo, "pkg", "untouched.go"), "package pkg\n")
		git(t, repo, "init", "-q", "--template=")
		git(t, repo, "add", ".gitignore")
		git(t, repo, "commit", "-qm", "init")

		releaseSlots := blockDirWorkers(t, h)

		var hookOnce sync.Once
		triggered := false
		h.IncludeIgnored = func(rel string) bool {
			if rel != "ignored" {
				return false
			}
			hookOnce.Do(func() {
				triggered = true
				if h.CoversGitStatus(repo) {
					t.Errorf("CoversGitStatus reported true before subdirectories were watched")
				}
				h.mu.Lock()
				r := h.roots[repo]
				beforeRev := r.ignoreRev
				h.mu.Unlock()
				write(t, filepath.Join(repo, ".gitignore"), "")
				eventually(t, "gitignore change increments ignoreRev during activate", func() bool {
					h.mu.Lock()
					defer h.mu.Unlock()
					return r.ignoreRev > beforeRev
				})
				if h.CoversGitStatus(repo) {
					t.Errorf("CoversGitStatus reported true while subdirectories were unwatched")
				}
			})
			return false
		}

		s, err := h.SubscribeContext([]string{repo})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !triggered {
			t.Fatal("IncludeIgnored hook never fired during activate")
		}

		// Fresh check-ignore must observe the updated .gitignore and watch ignored/sub too.
		assertOwned(t, h, repo, []string{"", "src", filepath.Join("src", "deep"), "pkg", "ignored", filepath.Join("ignored", "sub")}, nil)

		edited := filepath.Join(repo, "ignored", "sub", "kept.go")
		untouched := filepath.Join(repo, "pkg", "untouched.go")
		write(t, edited, "package kept // edited\n")
		eventually(t, "newly un-ignored subtree edit delivered after Ready", func() bool {
			return rec.has(repo, edited)
		})

		releaseSlots()
		eventually(t, "CoversGitStatus settles true", func() bool {
			return h.CoversGitStatus(repo)
		})
		time.Sleep(60 * time.Millisecond)
		if rec.has(repo, untouched) || rec.has(repo, filepath.Join(repo, "src", "deep", "existing.go")) {
			t.Fatalf("OnFiles flooded with pre-existing untouched files: %v", rec.files[repo])
		}
	})

	t.Run("deeper level gitignore swap reconciles earlier watched and ignored dirs", func(t *testing.T) {
		h, rec := setup(t)
		repo := t.TempDir()
		write(t, filepath.Join(repo, ".gitignore"), "early_ignored/\n")
		write(t, filepath.Join(repo, "early_ignored", "a.txt"), "a\n")
		write(t, filepath.Join(repo, "early_watched", "keep.txt"), "keep\n")
		write(t, filepath.Join(repo, "src", "deep", ".gitignore"), "nested_ignored/\n")
		write(t, filepath.Join(repo, "src", "deep", "nested_ignored", "skip.txt"), "skip\n")
		write(t, filepath.Join(repo, "src", "deep", "sub", "leaf.go"), "package sub\n")
		git(t, repo, "init", "-q", "--template=")
		git(t, repo, "add", ".gitignore", "src/deep/.gitignore")
		git(t, repo, "commit", "-qm", "init")

		releaseSlots := blockDirWorkers(t, h)

		var hookOnce sync.Once
		triggered := false
		h.IncludeIgnored = func(rel string) bool {
			if rel != "src/deep/nested_ignored" {
				return false
			}
			hookOnce.Do(func() {
				triggered = true
				h.mu.Lock()
				r := h.roots[repo]
				beforeRev := r.ignoreRev
				h.mu.Unlock()
				write(t, filepath.Join(repo, ".gitignore"), "early_watched/\n")
				eventually(t, "root gitignore swap increments ignoreRev", func() bool {
					h.mu.Lock()
					defer h.mu.Unlock()
					return r.ignoreRev > beforeRev
				})
			})
			return false
		}

		s, err := h.SubscribeContext([]string{repo})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !triggered {
			t.Fatal("IncludeIgnored hook never fired for deeper directory")
		}

		assertOwned(t, h, repo,
			[]string{"", "early_ignored", "src", filepath.Join("src", "deep"), filepath.Join("src", "deep", "sub")},
			[]string{"early_watched", filepath.Join("src", "deep", "nested_ignored")},
		)

		leaf := filepath.Join(repo, "src", "deep", "sub", "leaf.go")
		unignored := filepath.Join(repo, "early_ignored", "a.txt")
		write(t, leaf, "package sub // edited\n")
		write(t, unignored, "a edited\n")
		eventually(t, "leaf edit delivered", func() bool { return rec.has(repo, leaf) })
		eventually(t, "un-ignored dir edit delivered", func() bool { return rec.has(repo, unignored) })

		releaseSlots()
		eventually(t, "CoversGitStatus settles true", func() bool { return h.CoversGitStatus(repo) })
		time.Sleep(60 * time.Millisecond)
		if rec.has(repo, filepath.Join(repo, "early_watched", "keep.txt")) {
			t.Fatalf("newly ignored directory file should not be reported: %v", rec.files[repo])
		}
	})

	t.Run("unblocked dirWorker does not steal ruleScopes or flood OnFiles during activate", func(t *testing.T) {
		h, rec := setup(t)
		repo := t.TempDir()
		write(t, filepath.Join(repo, ".gitignore"), "early_ignored/\n")
		write(t, filepath.Join(repo, "early_ignored", "a.txt"), "a\n")
		write(t, filepath.Join(repo, "early_ignored", "preexisting.txt"), "preexisting\n")
		write(t, filepath.Join(repo, "early_watched", "keep.txt"), "keep\n")
		write(t, filepath.Join(repo, "src", "deep", ".gitignore"), "nested_ignored/\n")
		write(t, filepath.Join(repo, "src", "deep", "nested_ignored", "skip.txt"), "skip\n")
		write(t, filepath.Join(repo, "src", "deep", "sub", "leaf.go"), "package sub\n")
		git(t, repo, "init", "-q", "--template=")
		git(t, repo, "add", ".gitignore", "src/deep/.gitignore")
		git(t, repo, "commit", "-qm", "init")

		gitignore := filepath.Join(repo, ".gitignore")
		var hookOnce sync.Once
		triggered := false
		h.IncludeIgnored = func(rel string) bool {
			if rel != "src/deep/nested_ignored" {
				return false
			}
			hookOnce.Do(func() {
				triggered = true
				h.mu.Lock()
				r := h.roots[repo]
				beforeRev := r.ignoreRev
				h.mu.Unlock()
				write(t, gitignore, "early_watched/\n")
				eventually(t, "root gitignore swap increments ignoreRev", func() bool {
					h.mu.Lock()
					defer h.mu.Unlock()
					return r.ignoreRev > beforeRev
				})
				// Wait past FileDebounce so flushFiles actually fires mid-activation
				// and enqueues recheckRules while activate() is still running.
				eventually(t, "flushFiles fires mid-activation", func() bool {
					return rec.has(repo, gitignore)
				})
				time.Sleep(2 * FileDebounce)
				h.mu.Lock()
				scopesStolen := len(r.ruleScopes) == 0
				h.mu.Unlock()
				if scopesStolen {
					t.Errorf("dirWorker stole r.ruleScopes before activate() finished")
				}
			})
			return false
		}

		s, err := h.SubscribeContext([]string{repo})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !triggered {
			t.Fatal("IncludeIgnored hook never fired for deeper directory")
		}

		assertOwned(t, h, repo,
			[]string{"", "early_ignored", "src", filepath.Join("src", "deep"), filepath.Join("src", "deep", "sub")},
			[]string{"early_watched", filepath.Join("src", "deep", "nested_ignored")},
		)

		preexisting := filepath.Join(repo, "early_ignored", "preexisting.txt")
		earlyA := filepath.Join(repo, "early_ignored", "a.txt")
		earlyKeep := filepath.Join(repo, "early_watched", "keep.txt")
		leaf := filepath.Join(repo, "src", "deep", "sub", "leaf.go")

		eventually(t, "CoversGitStatus settles true", func() bool { return h.CoversGitStatus(repo) })
		time.Sleep(3 * FileDebounce)
		for _, untouched := range []string{preexisting, earlyA, earlyKeep, leaf} {
			if rec.has(repo, untouched) {
				rec.mu.Lock()
				got := append([]string(nil), rec.files[repo]...)
				rec.mu.Unlock()
				t.Fatalf("OnFiles flooded with pre-existing untouched file %s; files=%v", untouched, got)
			}
		}

		write(t, earlyA, "a edited\n")
		write(t, leaf, "package sub // edited\n")
		write(t, earlyKeep, "keep edited\n")
		eventually(t, "un-ignored dir edit delivered", func() bool { return rec.has(repo, earlyA) })
		eventually(t, "leaf edit delivered", func() bool { return rec.has(repo, leaf) })
		time.Sleep(3 * FileDebounce)
		if rec.has(repo, earlyKeep) {
			rec.mu.Lock()
			got := append([]string(nil), rec.files[repo]...)
			rec.mu.Unlock()
			t.Fatalf("newly ignored directory file should not be reported: %v", got)
		}
	})

	t.Run("sync filterIgnoredDirs and checkBoundaries do not defer stale replies", func(t *testing.T) {
		h, _ := setup(t)
		repo := t.TempDir()
		write(t, filepath.Join(repo, "sub", "a.go"), "package sub\n")
		write(t, filepath.Join(repo, "nested", "b.go"), "package nested\n")
		git(t, repo, "init", "-q", "--template=")
		git(t, filepath.Join(repo, "nested"), "init", "-q", "--template=")

		s, err := h.SubscribeContext([]string{repo})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		r := s.roots[repo]
		h.mu.Lock()
		staleRev := r.ignoreRev
		r.ignoreRev++
		h.mu.Unlock()

		sub := filepath.Join(r.real, "sub")
		nested := filepath.Join(r.real, "nested")
		if visible, stale := h.filterIgnoredDirs(r, []string{sub}, map[string]bool{sub: true}, staleRev, 1, false); !stale || len(visible) != 0 {
			t.Fatalf("filterIgnoredDirs(..., deferStale=false) = (%v, %v), want (nil, true)", visible, stale)
		}
		if scan, stale := h.checkBoundaries(r, []string{nested}, true, staleRev, false); !stale || len(scan) != 0 {
			t.Fatalf("checkBoundaries(..., deferStale=false) = (%v, %v), want (nil, true)", scan, stale)
		}
		h.mu.Lock()
		queued := len(r.dirQ)
		_, stillWatched := r.dirs[sub]
		h.mu.Unlock()
		if queued != 0 || !stillWatched {
			t.Fatalf("non-deferred stale calls mutated state: queued=%d stillWatched=%v", queued, stillWatched)
		}
	})

	t.Run("plain folder checkBoundaries re-probes isCheckout when nested .git is removed", func(t *testing.T) {
		h, _ := setup(t)
		folder := t.TempDir()
		write(t, filepath.Join(folder, "nested", "inner", "c.txt"), "hello\n")
		git(t, filepath.Join(folder, "nested"), "init", "-q", "--template=")

		s, err := h.SubscribeContext([]string{folder})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if err := s.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}
		r := s.roots[folder]
		nested := filepath.Join(r.real, "nested")
		if err := os.RemoveAll(filepath.Join(nested, ".git")); err != nil {
			t.Fatal(err)
		}
		var scan []string
		var stale bool
		for range 16 {
			h.mu.Lock()
			delete(r.nested, nested)
			rev := r.ignoreRev
			h.mu.Unlock()
			scan, stale = h.checkBoundaries(r, []string{nested}, false, rev, false)
			if !stale {
				break
			}
		}
		if stale || len(scan) != 1 || scan[0] != nested {
			t.Fatalf("checkBoundaries(plain, removed .git) = (%v, %v), want ([%s], false)", scan, stale, nested)
		}
		h.mu.Lock()
		_, markedNested := r.nested[nested]
		canDescend := r.canDescendLocked(nested)
		h.mu.Unlock()
		if markedNested || !canDescend {
			t.Fatalf("plain folder nested state poisoned after .git removal: markedNested=%v canDescend=%v", markedNested, canDescend)
		}
	})
}

func BenchmarkReleaseSmallRootAmong50kDirs(b *testing.B) {
	h := NewHub()
	defer h.Close()
	big := &root{path: "/big", real: "/big", refs: 1, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
	h.roots[big.path] = big
	for i := 0; i < 50000; i++ {
		h.attachOwnerLocked(false, fmt.Sprintf("/big/d%05d", i), big)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		small := &root{path: "/small", real: "/small", refs: 1, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
		h.roots[small.path] = small
		h.attachOwnerLocked(false, "/small/a", small)
		h.attachOwnerLocked(false, "/small/b", small)
		var toRemove []string
		h.releaseLocked(small, &toRemove)
	}
}

func BenchmarkDirectoryBurst(b *testing.B) {
	rootPath := b.TempDir()
	dirs := make([]string, 1024)
	for i := range dirs {
		dirs[i] = filepath.Join(rootPath, fmt.Sprintf("pkg%05d", i))
		if err := os.Mkdir(dirs[i], 0700); err != nil {
			b.Fatal(err)
		}
	}
	h := NewHub()
	defer h.Close()
	sub, err := h.Subscribe([]string{rootPath})
	if err != nil {
		b.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(b.Context()); err != nil {
		b.Fatal(err)
	}
	if n := h.Watched(); n != len(dirs)+1 {
		b.Fatalf("warm-up watched %d paths", n)
	}
	jobs := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		jobs[dir] = true
	}
	b.ReportAllocs()
	for b.Loop() {
		h.processDirs(sub.roots[rootPath], jobs)
	}
	if n := h.Watched(); n != len(dirs)+1 {
		b.Fatalf("after repeated batches watched %d paths", n)
	}
}

func TestGitTimerWaitsForActiveRefreshAndBlocksCoversGitStatus(t *testing.T) {
	h, rec := setup(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	write(t, filepath.Join(repo, "a.txt"), "base\n")
	git(t, repo, "init", "-q")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-qm", "init")
	git(t, repo, "branch", "beta/y")

	sub, err := h.SubscribeContext([]string{repo})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}
	sub.CatchUp(context.Background(), repo, func() {})
	eventually(t, "initial CoversGitStatus true", func() bool {
		return h.CoversGitStatus(repo) && sub.ContinuouslyCovered(repo)
	})

	// Drain initial watch event.
drainInit:
	for {
		select {
		case <-sub.C:
		default:
			break drainInit
		}
	}
	rec.mu.Lock()
	clear(rec.git)
	rec.mu.Unlock()

	h.mu.Lock()
	r := h.roots[repo]
	h.mu.Unlock()
	if r == nil {
		t.Fatal("root missing")
	}

	// Unown refs/heads while keeping r.gitDir owned (mirroring a loose ref
	// directory removal handled by handle()) so refreshGitWatches blocks on
	// fsMu without needing an unrelated HEAD event first.
	refsHeadsDir := filepath.Join(repo, ".git", "refs", "heads")
	betaDir := filepath.Join(refsHeadsDir, "beta")
	var toRemove []string
	h.mu.Lock()
	h.unownLocked(true, refsHeadsDir, r, &toRemove)
	h.mu.Unlock()
	h.removeWatches(toRemove)

	h.fsMu.Lock()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		h.refreshGitWatches(r)
	}()

	eventually(t, "refreshGitWatches active while holding fsMu", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return r.gitRefreshing && r.gitRefreshDone != nil
	})

	// With r.gitTimer == nil and r.gitDir still owned, active r.gitRefreshing
	// alone must prevent CoversGitStatus / ContinuouslyCovered from returning true.
	if h.CoversGitStatus(repo) || sub.ContinuouslyCovered(repo) {
		h.fsMu.Unlock()
		<-done1
		t.Fatal("CoversGitStatus/ContinuouslyCovered returned true during active refreshGitWatches")
	}

	// Switch HEAD to beta/y and trigger the git debounce timer while goroutine #1
	// is still blocked in refreshGitWatches.
	headPath := filepath.Join(repo, ".git", "HEAD")
	if err := os.WriteFile(headPath, []byte("ref: refs/heads/beta/y\n"), 0644); err != nil {
		h.fsMu.Unlock()
		<-done1
		t.Fatal(err)
	}
	h.mu.Lock()
	h.gitChangedLocked(r)
	h.mu.Unlock()

	eventually(t, "gitTimer fired and waiting on active refresh", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return r.gitTimer != nil && r.gitTimerFiring && r.gitRefreshPending
	})

	// Give the timer extra time while fsMu is held: flushGit must NOT clear
	// r.gitTimer, call OnGit, broadcast {type:"git"}, or allow CoversGitStatus.
	time.Sleep(2 * GitDebounce)
	h.mu.Lock()
	timerPresent := r.gitTimer != nil
	timerFiring := r.gitTimerFiring
	h.mu.Unlock()
	rec.mu.Lock()
	earlyOnGit := rec.git[repo]
	rec.mu.Unlock()
	if !timerPresent || !timerFiring || earlyOnGit != 0 || h.CoversGitStatus(repo) || sub.ContinuouslyCovered(repo) {
		h.fsMu.Unlock()
		<-done1
		t.Fatalf("premature completion while refresh in flight: timer=%v firing=%v onGit=%d covers=%v cont=%v",
			timerPresent, timerFiring, earlyOnGit, h.CoversGitStatus(repo), sub.ContinuouslyCovered(repo))
	}
	select {
	case ev := <-sub.C:
		if ev.Type == "git" {
			h.fsMu.Unlock()
			<-done1
			t.Fatalf("premature git broadcast while refresh in flight: %+v", ev)
		}
	default:
	}

	// Release fsMu: goroutine #1 completes the coalesced beta/y pass, then
	// flushGit clears r.gitTimer, invokes OnGit, and broadcasts {type:"git"}.
	h.fsMu.Unlock()
	select {
	case <-done1:
	case <-time.After(5 * time.Second):
		t.Fatal("refreshGitWatches did not finish after releasing fsMu")
	}

	eventually(t, "OnGit invoked after refresh installed watches", func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[repo] > 0
	})
	gotGitEvent := false
	for deadline := time.After(5 * time.Second); !gotGitEvent; {
		select {
		case ev := <-sub.C:
			if ev.Type == "git" && ev.Root == repo {
				gotGitEvent = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for git broadcast after refresh completed")
		}
	}

	eventually(t, "git watch state settled on beta/y and covered", func() bool {
		h.mu.Lock()
		_, ownsBeta := r.gitDirs[betaDir]
		betaTarget := r.gitRefTargets[betaDir]["y"]
		settled := ownsBeta && betaTarget && r.gitTimer == nil && !r.gitTimerFiring && !r.gitRefreshing && r.gitRefreshDone == nil
		h.mu.Unlock()
		return settled && h.CoversGitStatus(repo) && sub.ContinuouslyCovered(repo)
	})

	// Ref-only commit on beta/y must still deliver OnGit.
	rec.mu.Lock()
	clear(rec.git)
	rec.mu.Unlock()
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "beta-after-wait")
	eventually(t, "commit on beta/y observed after waited refresh", func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[repo] > 0
	})
}

func TestGitTimerSplitLockOverflowAndHeadSwitchRecovery(t *testing.T) {
	t.Run("overflow in split-lock window repopulates gitDirs", func(t *testing.T) {
		h, rec := setup(t)
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(base, "repo")
		write(t, filepath.Join(repo, "a.txt"), "base\n")
		git(t, repo, "init", "-q")
		git(t, repo, "add", ".")
		git(t, repo, "commit", "-qm", "init")

		sub, err := h.Subscribe([]string{repo})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		if err := sub.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}

		h.mu.Lock()
		r := h.roots[repo]
		h.mu.Unlock()

		// Pause flushGit on a synthetic refresh channel so we can deterministically
		// hit the exact window after finishGitRefreshLocked releases gitRefreshing
		// and before flushGit re-acquires h.mu to clear r.gitTimer.
		waitCh := make(chan struct{})
		h.mu.Lock()
		r.gitRefreshing = true
		r.gitRefreshPending = false
		r.gitRefreshDone = waitCh
		h.gitChangedLocked(r)
		h.mu.Unlock()

		eventually(t, "flushGit entered waiting loop", func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return r.gitTimer != nil && r.gitTimerFiring && r.gitRefreshPending
		})

		// End the synthetic refresh AND simulate ErrEventOverflow's detach +
		// gitChangedLocked atomically before flushGit can acquire h.mu.
		var remove []string
		h.mu.Lock()
		h.finishGitRefreshLocked(r, waitCh)
		h.detachRootLocked(r, &remove)
		h.gitChangedLocked(r)
		pendingSet := r.gitRefreshPending
		dirsEmpty := len(r.gitDirs) == 0
		h.mu.Unlock()
		h.removeWatches(remove)

		if !pendingSet || !dirsEmpty {
			t.Fatalf("expected split-lock overflow to detach and mark pending: pending=%v dirsEmpty=%v", pendingSet, dirsEmpty)
		}

		eventually(t, "flushGit re-populated gitDirs after split-lock overflow", func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			_, ownsGit := r.gitDirs[r.gitDir]
			return ownsGit && r.commonDir != "" && r.gitTimer == nil && !r.gitTimerFiring && !r.gitRefreshing
		})

		// Also exercise real watchError(ErrEventOverflow) directly and ensure
		// git watches recover and deliver subsequent commits.
		h.watchError(fsnotify.ErrEventOverflow)
		eventually(t, "watchError overflow repopulated gitDirs", func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			_, ownsGit := r.gitDirs[r.gitDir]
			return ownsGit && r.gitTimer == nil && !r.gitTimerFiring && !r.gitRefreshing
		})

		rec.mu.Lock()
		clear(rec.git)
		rec.mu.Unlock()
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "after-overflow")
		eventually(t, "OnGit delivered after overflow recovery", func() bool {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			return rec.git[repo] > 0
		})
	})

	t.Run("HEAD branch switch in split-lock window installs new branch watch", func(t *testing.T) {
		h, rec := setup(t)
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		repo := filepath.Join(base, "repo")
		write(t, filepath.Join(repo, "a.txt"), "base\n")
		git(t, repo, "init", "-q")
		git(t, repo, "add", ".")
		git(t, repo, "commit", "-qm", "init")
		git(t, repo, "branch", "alpha/x")
		git(t, repo, "branch", "beta/y")
		git(t, repo, "checkout", "-q", "alpha/x")

		sub, err := h.Subscribe([]string{repo})
		if err != nil {
			t.Fatal(err)
		}
		defer sub.Close()
		if err := sub.Ready(context.Background()); err != nil {
			t.Fatal(err)
		}

		h.mu.Lock()
		r := h.roots[repo]
		h.mu.Unlock()
		betaDir := filepath.Join(repo, ".git", "refs", "heads", "beta")

		waitCh := make(chan struct{})
		h.mu.Lock()
		r.gitRefreshing = true
		r.gitRefreshPending = false
		r.gitRefreshDone = waitCh
		h.gitChangedLocked(r)
		h.mu.Unlock()

		eventually(t, "flushGit entered waiting loop", func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return r.gitTimer != nil && r.gitTimerFiring && r.gitRefreshPending
		})

		headPath := filepath.Join(repo, ".git", "HEAD")
		h.mu.Lock()
		h.finishGitRefreshLocked(r, waitCh)
		// Write HEAD and invoke gitChangedLocked strictly inside the split-lock
		// window (r.gitTimer != nil, r.gitTimerFiring == true, !r.gitRefreshing).
		writeErr := os.WriteFile(headPath, []byte("ref: refs/heads/beta/y\n"), 0644)
		h.gitChangedLocked(r)
		pendingSet := r.gitRefreshPending
		h.mu.Unlock()
		if writeErr != nil {
			t.Fatal(writeErr)
		}
		if !pendingSet {
			t.Fatal("expected split-lock gitChangedLocked to set gitRefreshPending")
		}

		eventually(t, "flushGit installed beta/y watch after split-lock HEAD switch", func() bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			_, ownsBeta := r.gitDirs[betaDir]
			return ownsBeta && r.gitRefTargets[betaDir]["y"] && r.gitTimer == nil && !r.gitTimerFiring && !r.gitRefreshing
		})

		rec.mu.Lock()
		clear(rec.git)
		rec.mu.Unlock()
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "beta-commit-after-split-lock")
		eventually(t, "OnGit delivered for new branch after split-lock HEAD switch", func() bool {
			rec.mu.Lock()
			defer rec.mu.Unlock()
			return rec.git[repo] > 0
		})
	})
}

func TestWatchSparseCheckoutAndWorktreeConfigEvents(t *testing.T) {
	h, rec := setup(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mainRepo := filepath.Join(base, "main")
	write(t, filepath.Join(mainRepo, "src", "a.go"), "package src\n")
	write(t, filepath.Join(mainRepo, "docs", "b.md"), "# docs\n")
	git(t, mainRepo, "init", "-q")
	git(t, mainRepo, "add", ".")
	git(t, mainRepo, "commit", "-qm", "init")

	wtSparse := filepath.Join(base, "wt-sparse")
	git(t, mainRepo, "worktree", "add", "-q", "--no-checkout", "-b", "feat-sparse", wtSparse)
	git(t, wtSparse, "sparse-checkout", "set", "--cone", "--", "src")
	git(t, wtSparse, "checkout", "-q")

	wtPlain := filepath.Join(base, "wt-plain")
	git(t, mainRepo, "worktree", "add", "-q", "-b", "feat-plain", wtPlain)

	sub, err := h.Subscribe([]string{mainRepo, wtSparse, wtPlain})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(context.Background()); err != nil {
		t.Fatal(err)
	}

	gitCount := func(root string) int {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[root]
	}
	resetCounts := func() {
		time.Sleep(100 * time.Millisecond)
		rec.mu.Lock()
		clear(rec.git)
		rec.mu.Unlock()
	}

	h.mu.Lock()
	rMain := h.roots[mainRepo]
	rSparse := h.roots[wtSparse]
	rPlain := h.roots[wtPlain]
	mainGitDir := rMain.gitDir
	sparseGitDir := rSparse.gitDir
	plainGitDir := rPlain.gitDir
	h.mu.Unlock()

	// 1. Modifying config.worktree on wtSparse fires OnGit for wtSparse only.
	resetCounts()
	git(t, wtSparse, "config", "--worktree", "core.sparseCheckout", "false")
	eventually(t, "wtSparse config.worktree triggers OnGit", func() bool { return gitCount(wtSparse) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{mainRepo, wtPlain} {
		if n := gitCount(other); n != 0 {
			t.Errorf("wtSparse config.worktree cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}

	// 2. Modifying <gitDir>/info/sparse-checkout on wtSparse fires OnGit for wtSparse only.
	resetCounts()
	sparseFile := filepath.Join(sparseGitDir, "info", "sparse-checkout")
	write(t, sparseFile, "/*\n!/*/\n/src/\n/docs/\n")
	eventually(t, "wtSparse info/sparse-checkout triggers OnGit", func() bool { return gitCount(wtSparse) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{mainRepo, wtPlain} {
		if n := gitCount(other); n != 0 {
			t.Errorf("wtSparse info/sparse-checkout cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}

	// 3. Creating <gitDir>/info after watch activation on wtPlain installs the watch
	//    on <gitDir>/info and fires OnGit on subsequent sparse-checkout edits.
	plainInfoDir := filepath.Join(plainGitDir, "info")
	if _, err := os.Stat(plainInfoDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s to not exist before sparse setup, err=%v", plainInfoDir, err)
	}
	resetCounts()
	plainSparseFile := filepath.Join(plainInfoDir, "sparse-checkout")
	write(t, plainSparseFile, "/*\n!/*/\n/src/\n")
	eventually(t, "wtPlain newly created info triggers OnGit and installs watch", func() bool {
		h.mu.Lock()
		_, ownsInfo := rPlain.gitDirs[plainInfoDir]
		targetSet := rPlain.gitRefTargets[plainInfoDir]["sparse-checkout"]
		h.mu.Unlock()
		return ownsInfo && targetSet && gitCount(wtPlain) > 0
	})
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{mainRepo, wtSparse} {
		if n := gitCount(other); n != 0 {
			t.Errorf("wtPlain info creation cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}
	resetCounts()
	write(t, plainSparseFile, "/*\n!/*/\n/src/\n/docs/\n")
	eventually(t, "wtPlain subsequent sparse-checkout edit triggers OnGit", func() bool { return gitCount(wtPlain) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{mainRepo, wtSparse} {
		if n := gitCount(other); n != 0 {
			t.Errorf("wtPlain sparse-checkout edit cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}

	// 4. Main checkout config.worktree and info/sparse-checkout fire OnGit for
	//    mainRepo only, never cross-firing on linked worktrees sharing commonDir.
	resetCounts()
	git(t, mainRepo, "config", "--worktree", "status.showUntrackedFiles", "no")
	eventually(t, "mainRepo config.worktree triggers OnGit", func() bool { return gitCount(mainRepo) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{wtSparse, wtPlain} {
		if n := gitCount(other); n != 0 {
			t.Errorf("mainRepo config.worktree cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}

	resetCounts()
	write(t, filepath.Join(mainGitDir, "info", "sparse-checkout"), "/*\n!/*/\n/src/\n")
	eventually(t, "mainRepo info/sparse-checkout triggers OnGit", func() bool { return gitCount(mainRepo) > 0 })
	time.Sleep(150 * time.Millisecond)
	for _, other := range []string{wtSparse, wtPlain} {
		if n := gitCount(other); n != 0 {
			t.Errorf("mainRepo info/sparse-checkout cross-fired on %s (%d events)", filepath.Base(other), n)
		}
	}
}
