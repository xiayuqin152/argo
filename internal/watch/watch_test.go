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
	checkIgnores := 0
	for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		if strings.Contains(line, "check-ignore") {
			checkIgnores++
		}
	}
	if checkIgnores >= dirCount/2 {
		t.Fatalf("expected batched check-ignore calls << %d dirs, got %d", dirCount, checkIgnores)
	}
}

func TestReleaseLockedScalesWithReleasedRoot(t *testing.T) {
	h := NewHub()
	defer h.Close()

	big := &root{path: "/big", real: "/big", refs: 1, ignored: map[string]bool{}, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
	small := &root{path: "/small", real: "/small", refs: 1, ignored: map[string]bool{}, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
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

func BenchmarkReleaseSmallRootAmong50kDirs(b *testing.B) {
	h := NewHub()
	defer h.Close()
	big := &root{path: "/big", real: "/big", refs: 1, ignored: map[string]bool{}, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
	h.roots[big.path] = big
	for i := 0; i < 50000; i++ {
		h.attachOwnerLocked(false, fmt.Sprintf("/big/d%05d", i), big)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		small := &root{path: "/small", real: "/small", refs: 1, ignored: map[string]bool{}, dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{}, ready: make(chan struct{}), files: map[string]struct{}{}}
		h.roots[small.path] = small
		h.attachOwnerLocked(false, "/small/a", small)
		h.attachOwnerLocked(false, "/small/b", small)
		var toRemove []string
		h.releaseLocked(small, &toRemove)
	}
}
