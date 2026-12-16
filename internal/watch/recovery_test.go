package watch

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fsnotify/fsnotify"
)

func TestMovedTreeKeepsGitExceptionsAndBatchesCoverage(t *testing.T) {
	h, rec := setup(t)
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--template=")
	write(t, filepath.Join(dir, ".gitignore"), "new/build/*\n!new/build/keep.go\nnew/deep/**\n!new/deep/keep.go\nignored/\n")
	s, err := h.SubscribeContext([]string{dir})
	s = watchReady(t, s, err)
	defer s.Close()
	waitEvent(t, s, "watch", dir)

	stage := t.TempDir()
	for _, sub := range []string{"build", "deep", "ignored"} {
		write(t, filepath.Join(stage, sub, "drop.txt"), "x")
	}
	marker := strings.Repeat("d/", 70) + "marker"
	write(t, filepath.Join(stage, marker), "x")
	dest := filepath.Join(dir, "new")
	if err := os.Rename(stage, dest); err != nil {
		t.Fatal(err)
	}
	eventually(t, "moved tree", func() bool { return rec.has(dir, filepath.Join(dest, marker)) })
	if len(s.C) != 1 || rec.has(dir, filepath.Join(dest, "ignored", "drop.txt")) {
		t.Fatalf("coverage events=%d, ignored file reported=%v", len(s.C), rec.has(dir, filepath.Join(dest, "ignored", "drop.txt")))
	}
	for _, sub := range []string{"build", "deep"} {
		path := filepath.Join(dest, sub, "keep.go")
		write(t, path, "package p")
		eventually(t, "later edit under "+sub, func() bool { return rec.has(dir, path) })
	}
}

func TestGitStatusSkipsOnlyVisibleUnwatchedDirectories(t *testing.T) {
	h, _ := setup(t)
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--template=")
	pkg := filepath.Join(dir, "pkg")
	write(t, filepath.Join(pkg, "node_modules", "visible.js"), "x")
	s, err := h.Subscribe([]string{dir})
	s = watchReady(t, s, err)
	defer s.Close()
	if h.CoversGitStatus(dir) {
		t.Fatal("cache enabled for a Git-visible directory without a watch")
	}
	rules := filepath.Join(dir, ".gitignore")
	write(t, rules, "node_modules/\n")
	eventually(t, "Git ignores the skipped tree", func() bool { return h.CoversGitStatus(dir) })
	write(t, rules, "")
	eventually(t, "Git sees the skipped tree again", func() bool { return !h.CoversGitStatus(dir) })
	if err := os.Rename(pkg, filepath.Join(t.TempDir(), "away")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "skipped tree removed", func() bool { return h.CoversGitStatus(dir) })
}

func TestIgnoredDirectoryBecomesTracked(t *testing.T) {
	h, rec := setup(t)
	root := t.TempDir()
	git(t, root, "init", "-q", "--template=")
	write(t, filepath.Join(root, ".gitignore"), ".venv/\n")
	file := filepath.Join(root, ".venv", "tracked.go")
	write(t, file, "package p\n")
	sub, err := h.SubscribeContext([]string{root})
	sub = watchReady(t, sub, err)
	defer sub.Close()
	git(t, root, "add", "-f", ".venv/tracked.go")
	eventually(t, "watch after forced add", func() bool { return rec.has(root, file) })
	rec.mu.Lock()
	delete(rec.files, root)
	rec.mu.Unlock()
	write(t, file, "package p\nfunc Edited() {}\n")
	eventually(t, "edit of force-added file", func() bool { return rec.has(root, file) })
}

func TestRebindDropsOldPathsAndHandsOffHEAD(t *testing.T) {
	h, rec := setup(t)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q", "--template=")
	base := t.TempDir()
	common, link := filepath.Join(repo, ".git"), filepath.Join(base, "common")
	admin := filepath.Join(common, "worktrees", "peer")
	peer, alias := filepath.Join(base, "peer"), filepath.Join(base, "current")
	for name, target := range map[string]string{alias: peer, link: common, alias + ".next": repo} {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(peer, ".git"), "gitdir: "+admin+"\n")
	write(t, filepath.Join(admin, "commondir"), link+"\n")
	write(t, filepath.Join(admin, "gitdir"), filepath.Join(peer, ".git")+"\n")
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/peer\n")
	if err := h.WatchWorktrees([]string{common}); err != nil {
		t.Fatal(err)
	}
	h.WatchWorktreeMetadata(common)
	// Switch the live reader between invalidation and path delivery.
	h.OnFiles = func(string, []string) {
		if err := os.Rename(alias+".next", alias); err != nil {
			t.Fatal(err)
		}
		sub, err := h.Subscribe([]string{alias})
		watchReady(t, sub, err).Close()
	}
	main, err := h.Subscribe([]string{repo})
	main = watchReady(t, main, err)
	reader, err := h.SubscribePaths([]string{alias}, rec.onFiles)
	reader = watchReady(t, reader, err)
	defer reader.Close()
	main.Close()
	// The common directory is spelled through a symlink in the checkout.
	write(t, filepath.Join(common, "refs", "heads", "peer"), strings.Repeat("1", 40)+"\n")
	waitEvent(t, reader, "git", alias)
	h.handle(fsnotify.Event{Name: filepath.Join(admin, "HEAD"), Op: fsnotify.Write})
	h.mu.Lock()
	r := reader.roots[alias]
	r.files[filepath.Join(r.real, "old.go")] = struct{}{}
	h.mu.Unlock()
	h.flushFiles(r)
	if rec.has(alias, filepath.Join(alias, "old.go")) {
		t.Fatal("old path delivered to the replacement checkout")
	}
	waitEvent(t, reader, "worktrees", common)
}

func TestStaleIgnoreReplyIsRechecked(t *testing.T) {
	h, rec := setup(t)
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--template=")
	file := filepath.Join(dir, "late", "keep.go")
	write(t, file, "package p")
	s, err := h.Subscribe([]string{dir})
	s = watchReady(t, s, err)
	defer s.Close()
	r := s.roots[dir]
	h.mu.Lock()
	rev := r.ignoreRev
	h.mu.Unlock()
	rules := filepath.Join(dir, ".gitignore")
	write(t, rules, "other/\n")
	eventually(t, "new rules processed", func() bool { return rec.has(dir, rules) })

	// Deliver an old reply after the rule callback saw no skipped children.
	late := filepath.Join(r.real, "late")
	h.filterIgnored(r, []string{late}, map[string]bool{late: true}, rev, 1)
	eventually(t, "rechecked against current Git rules", func() bool { return rec.has(dir, file) })
}

func TestFullSubscriptionDeliversPendingRefreshes(t *testing.T) {
	h, s := syntheticHubSub()
	defer h.Close()
	for i := range cap(s.C) {
		h.NotifyWorktrees(fmt.Sprint(i))
	}
	h.NotifyWorktrees("target")
	h.mu.Lock()
	for range 100 {
		h.broadcastLocked(s.roots["/r"], "git")
	}
	h.mu.Unlock()
	waitEvent(t, s, "worktrees", "target")
	waitEvent(t, s, "git", "/r")
}

func TestRetainedRootRecoversAfterQuotaIsReleased(t *testing.T) {
	old := MaxWatches
	MaxWatches = 2
	t.Cleanup(func() { MaxWatches = old })
	h, rec := setup(t)
	busy, err := h.SubscribeFiles([]string{t.TempDir()})
	busy = watchReady(t, busy, err)
	root := t.TempDir()
	file := filepath.Join(root, "src", "a.go")
	write(t, file, "package p")
	first, err := h.SubscribeContext([]string{root})
	first = watchReady(t, first, err)
	first.Close()
	if st := h.Status(root); st.Reason != ReasonQuota || st.Watched != 1 {
		t.Fatalf("retained coverage = %+v", st)
	}
	busy.Close()
	second, err := h.SubscribeContext([]string{root})
	second = watchReady(t, second, err)
	defer second.Close()
	if st := h.Status(root); st.Truncated || st.Watched != 2 {
		t.Fatalf("coverage after freeing quota = %+v", st)
	}
	write(t, file, "package p\nfunc Recovered() {}")
	eventually(t, "edit under previously unwatched directory", func() bool { return rec.has(root, file) })
}

func TestWarmOpenChecksNestedBeforeDirectoryEvent(t *testing.T) {
	h, rec := setup(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "pkg")
	file := filepath.Join(dir, "a.go")
	write(t, file, "package p")
	open := func(wantNested bool) {
		t.Helper()
		s, err := h.SubscribeContext([]string{root})
		s = watchReady(t, s, err)
		defer s.Close()
		refreshed := false
		s.CatchUp(t.Context(), root, func() { refreshed = true })
		h.mu.Lock()
		nested := s.roots[root].nested[dir]
		h.mu.Unlock()
		if !refreshed || nested != wantNested {
			t.Fatalf("refresh=%v nested=%v, want refresh and nested=%v", refreshed, nested, wantNested)
		}
	}
	open(false)
	// Suppress delivery so each reopen sees the filesystem change first.
	if err := h.fs.Remove(dir); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "--template=")
	open(true)
	git(t, root, "init", "-q", "--template=")
	// Git still lists the contents of a nested checkout if the parent
	// already tracks files there. The independent checkout stays opaque.
	shared := filepath.Join(root, "shared")
	write(t, filepath.Join(shared, "src", "tracked.go"), "package p")
	git(t, root, "add", "shared")
	git(t, shared, "init", "-q", "--template=")
	open(true)
	later := filepath.Join(shared, "src", "later.go")
	write(t, later, "package p")
	eventually(t, "edit below parent-tracked checkout", func() bool { return rec.has(root, later) })
	// A Git parent only rechecks its known boundaries on warm opens.
	if err := h.fs.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(t.TempDir(), "old")); err != nil {
		t.Fatal(err)
	}
	open(false)
	write(t, file, "package p\nfunc Back() {}")
	eventually(t, "watch restored", func() bool { return rec.has(root, file) })
}

func TestOverflowRechecksActiveRootsAndWorktrees(t *testing.T) {
	h, rec := setup(t)
	wt := &wtRecorder{calls: map[string]int{}}
	h.OnWorktrees = func(common string) {
		h.WatchWorktreeMetadata(common)
		wt.on(common)
	}
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--template=")
	common := filepath.Join(dir, ".git")
	admin := filepath.Join(common, "worktrees", "other")
	write(t, filepath.Join(admin, "gitdir"), "pending")
	child := filepath.Join(dir, "child")
	write(t, filepath.Join(child, "first"), "x")
	s, err := h.SubscribeContext([]string{dir})
	s = watchReady(t, s, err)
	defer s.Close()
	if err := h.WatchWorktrees([]string{common}); err != nil {
		t.Fatal(err)
	}

	h.WatchWorktreeMetadata(common)
	before := h.Watched()
	// Simulate watches lost with a missed delete/recreate. The hub still
	// knows the names, so just discovering new directories is insufficient.
	heads := filepath.Join(common, "refs", "heads")
	for _, path := range []string{child, heads, filepath.Dir(admin), admin} {
		if err := h.fs.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	h.watchError(fsnotify.ErrEventOverflow)
	eventually(t, "root invalidation", func() bool { return rec.has(dir, dir) })
	eventually(t, "git and worktree refresh", func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[dir] == 1 && wt.n(common) == 1 && h.Watched() == before
	})
	if h.CoversGitStatus(dir) || h.Status(dir).Reason != ReasonGap {
		t.Fatal("overflow lost the coverage gap")
	}
	file := filepath.Join(child, "later")
	write(t, file, "x")
	write(t, filepath.Join(heads, "master"), strings.Repeat("a", 40)+"\n")
	write(t, filepath.Join(admin, "gitdir"), "complete")
	eventually(t, "reattached child", func() bool { return rec.has(dir, file) })
	eventually(t, "reattached ref and registration", func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.git[dir] == 2 && wt.n(common) == 2
	})
	write(t, filepath.Join(common, "worktrees", "new", "gitdir"), "new")
	eventually(t, "reattached list", func() bool { return wt.n(common) > 2 })
}
