package watch

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type wtRecorder struct {
	mu    sync.Mutex
	calls map[string]int
}

func (r *wtRecorder) on(common string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls[common]++
}

func (r *wtRecorder) n(common string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls[common]
}

func newRepo(t *testing.T) (repo, common string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo = filepath.Join(base, "repo")
	os.MkdirAll(repo, 0755)
	git(t, repo, "init", "-q")
	write(t, filepath.Join(repo, "a.txt"), "a\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "a")
	return repo, filepath.Join(repo, ".git")
}

func waitEvent(t *testing.T, s *Sub, typ, root string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev := <-s.C:
			if ev.Type == typ && ev.Root == root {
				return
			}
		case <-timeout:
			t.Fatalf("no %s event for %s", typ, root)
		}
	}
}

// A repository without linked worktrees has no <common>/worktrees yet: the
// first `git worktree add` must still be seen, and prune of the last one
// falls back to watching the common directory. One watch per repository.
func TestWorktreeListWatchFollowsAddAndPrune(t *testing.T) {
	repo, common := newRepo(t)
	rec := &wtRecorder{calls: map[string]int{}}
	h := NewHub()
	h.OnWorktrees = rec.on
	defer h.Close()
	if err := h.WatchWorktrees([]string{common}); err != nil {
		t.Fatal(err)
	}
	if got := h.WorktreeWatches()[common]; got != common {
		t.Fatalf("before the first worktree the common dir is watched, got %q", got)
	}
	if n := h.Watched(); n != 1 {
		t.Fatalf("one watch per repository, got %d", n)
	}
	sub, err := h.Subscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()

	wt := filepath.Join(filepath.Dir(repo), "wt1")
	git(t, repo, "worktree", "add", "-q", "-b", "wt1", wt)
	waitEvent(t, sub, "worktrees", common)
	if rec.n(common) == 0 {
		t.Fatal("OnWorktrees runs before the page is told")
	}
	if got := h.WorktreeWatches()[common]; got != filepath.Join(common, "worktrees") {
		t.Fatalf("after the first worktree the list dir is watched, got %q", got)
	}
	if n := h.Watched(); n != 1 {
		t.Fatalf("still one watch, got %d", n)
	}

	wt2 := filepath.Join(filepath.Dir(repo), "wt2")
	git(t, repo, "worktree", "add", "-q", "-b", "wt2", wt2)
	waitEvent(t, sub, "worktrees", common)

	git(t, repo, "worktree", "remove", wt)
	waitEvent(t, sub, "worktrees", common)
	os.RemoveAll(wt2)
	git(t, repo, "worktree", "prune")
	waitEvent(t, sub, "worktrees", common)
	eventually(t, "fallback to the common dir after the last prune", func() bool { return h.WorktreeWatches()[common] == common })

	// And the next first worktree is seen again.
	git(t, repo, "worktree", "add", "-q", "-b", "wt3", filepath.Join(filepath.Dir(repo), "wt3"))
	waitEvent(t, sub, "worktrees", common)
}

// A burst of creations is one notification, GitDebounce after the first.
// The burst must fit in one batch on a loaded machine, so the interval is
// the product's, whatever another test set.
func TestWorktreeListWatchCoalesces(t *testing.T) {
	debounce(t, FileDebounce, 300*time.Millisecond)
	repo, common := newRepo(t)
	git(t, repo, "worktree", "add", "-q", "-b", "first", filepath.Join(filepath.Dir(repo), "first"))
	rec := &wtRecorder{calls: map[string]int{}}
	h := NewHub()
	h.OnWorktrees = rec.on
	defer h.Close()
	if err := h.WatchWorktrees([]string{common}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for _, n := range []string{"x1", "x2", "x3", "x4"} {
		os.Mkdir(filepath.Join(common, "worktrees", n), 0755)
	}
	eventually(t, "one notification", func() bool { return rec.n(common) > 0 })
	if d := time.Since(start); d < GitDebounce {
		t.Fatalf("notified after %v, before the %v debounce", d, GitDebounce)
	}
	time.Sleep(2 * GitDebounce)
	if n := rec.n(common); n != 1 {
		t.Fatalf("a burst of 4 creations gave %d notifications", n)
	}
}

// A root subscription may own the same common directory as a git watch
// (packed-refs); closing it must not drop the worktree list watch, and
// dropping the repository must release its watch.
func TestWorktreeListWatchSharedWithGitWatch(t *testing.T) {
	repo, common := newRepo(t)
	rec := &wtRecorder{calls: map[string]int{}}
	h := NewHub()
	h.OnWorktrees = rec.on
	defer h.Close()
	sub, err := h.Subscribe([]string{repo})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := sub.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.WatchWorktrees([]string{common}); err != nil {
		t.Fatal(err)
	}
	sub.Close()
	git(t, repo, "worktree", "add", "-q", "-b", "late", filepath.Join(filepath.Dir(repo), "late"))
	eventually(t, "worktree list watch survives the root's release", func() bool { return rec.n(common) > 0 })

	if err := h.WatchWorktrees(nil); err != nil {
		t.Fatal(err)
	}
	if n := h.Watched(); n != 0 {
		t.Fatalf("dropped repository keeps %d watches", n)
	}
	before := rec.n(common)
	git(t, repo, "worktree", "add", "-q", "-b", "after", filepath.Join(filepath.Dir(repo), "after"))
	time.Sleep(3 * GitDebounce)
	if n := rec.n(common); n != before {
		t.Fatalf("dropped repository still notified (%d → %d)", before, n)
	}
}
