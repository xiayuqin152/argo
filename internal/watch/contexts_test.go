package watch

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func watchReady(t *testing.T, s *Sub, err error) *Sub {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestWatchLimitIsReportedAndPushed(t *testing.T) {
	old := MaxWatches
	MaxWatches = 2
	t.Cleanup(func() { MaxWatches = old })
	h, _ := setup(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "x.go"), "package p")
	write(t, filepath.Join(root, "b", "x.go"), "package p")
	s, err := h.SubscribeContext([]string{root})
	s = watchReady(t, s, err)
	defer s.Close()
	st := h.Status(root)
	if st.Watched != 2 || st.Limit != 2 || !st.Truncated || st.Error == "" || h.Watched() != 2 {
		t.Fatalf("limit silently lost: %+v", st)
	}
	select {
	case ev := <-s.C:
		if ev.Type != "watch" || ev.Root != root {
			t.Fatalf("coverage notification: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("coverage change was not pushed")
	}
}

func TestNewDirectoryCanTruncateAReadyWatch(t *testing.T) {
	old := MaxWatches
	MaxWatches = 1
	t.Cleanup(func() { MaxWatches = old })
	h, _ := setup(t)
	root := t.TempDir()
	s, err := h.Subscribe([]string{root})
	s = watchReady(t, s, err)
	defer s.Close()
	if h.Status(root).Truncated {
		t.Fatal("exactly at the limit is complete")
	}
	write(t, filepath.Join(root, "new", "file.go"), "package p")
	eventually(t, "runtime truncation", func() bool { return h.Status(root).Truncated })
}

func TestContextRetainsOnlyThreeRecentScopes(t *testing.T) {
	h, _ := setup(t)
	base := t.TempDir()
	var roots []string
	for i := 0; i < 5; i++ {
		root := filepath.Join(base, fmt.Sprint(i))
		write(t, filepath.Join(root, "x.txt"), "x")
		roots = append(roots, root)
		s, err := h.SubscribeContext([]string{root})
		s = watchReady(t, s, err)
		if i >= 3 && h.Watched() != 4 {
			t.Fatalf("current + three recent: %d", h.Watched())
		}
		s.Close()
	}
	if h.Watched() != 3 || h.Status(roots[0]).Watched != 0 || h.Status(roots[1]).Watched != 0 {
		t.Fatalf("LRU did not release oldest scopes: %d", h.Watched())
	}
	// Revisiting retains ownership, without a duplicate slot or watch.
	s, err := h.SubscribeContext([]string{roots[2], roots[2]})
	s = watchReady(t, s, err)
	s.Close()
	if h.Watched() != 3 {
		t.Fatal("revisit changed the number of cached scopes")
	}
	h.Close()
	if h.Watched() != 0 {
		t.Fatal("Close kept recent watches alive")
	}
}

func TestContextLRUUsesOpeningOrderAndSharedRoots(t *testing.T) {
	h, _ := setup(t)
	base := t.TempDir()
	var subs []*Sub
	var roots []string
	for i := 0; i < 4; i++ {
		root := filepath.Join(base, fmt.Sprint(i))
		write(t, filepath.Join(root, "x"), "x")
		roots = append(roots, root)
		s, err := h.SubscribeContext([]string{root})
		subs = append(subs, watchReady(t, s, err))
	}
	for i := len(subs) - 1; i >= 0; i-- {
		subs[i].Close()
	}
	if h.Status(roots[0]).Watched != 0 || h.Status(roots[3]).Watched != 1 {
		t.Fatal("late socket close promoted an old scope")
	}
	first, err := h.SubscribeContext(roots[1:3])
	first = watchReady(t, first, err)
	second, err := h.SubscribeContext([]string{roots[2], roots[1]})
	second = watchReady(t, second, err)
	first.Close()
	second.Close()
	if h.Watched() != 3 {
		t.Fatal("overlapping contexts duplicated watches")
	}
}

func TestAliasRootsCountPhysicalWatchesOnce(t *testing.T) {
	h, _ := setup(t)
	root := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	write(t, filepath.Join(root, "a", "x"), "x")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	s, err := h.Subscribe([]string{root, alias})
	s = watchReady(t, s, err)
	defer s.Close()
	if h.Watched() != 2 || h.Status(root).Watched != 2 || h.Status(alias).Watched != 2 {
		t.Fatalf("shared ownership miscounted: %d", h.Watched())
	}
}

func TestCommitRefChangePushesGitWithoutIndexWrite(t *testing.T) {
	h, _ := setup(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "x.go"), "package p")
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "initial")
	s, err := h.Subscribe([]string{root})
	s = watchReady(t, s, err)
	defer s.Close()
	git(t, root, "commit", "--allow-empty", "-qm", "next")
	for {
		select {
		case ev := <-s.C:
			if ev.Type == "git" && ev.Root == root {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("branch ref change was missed")
		}
	}
}

// WF-18: pushing a branch that had no upstream creates its remote-tracking
// ref; that is a git event, so the 「未推送」 count is re-read.
func TestFirstPushOfABranchPushesGit(t *testing.T) {
	h, _ := setup(t)
	base := t.TempDir()
	root := filepath.Join(base, "r")
	write(t, filepath.Join(root, "x.go"), "package p")
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "initial")
	git(t, base, "init", "-q", "--bare", filepath.Join(base, "o.git"))
	git(t, root, "remote", "add", "origin", filepath.Join(base, "o.git"))
	git(t, root, "push", "-q", "origin", "HEAD:refs/heads/other") // refs/remotes/origin exists
	git(t, root, "fetch", "-q", "origin")
	git(t, root, "checkout", "-q", "-b", "task")
	git(t, root, "commit", "--allow-empty", "-qm", "work")
	s, err := h.Subscribe([]string{root})
	s = watchReady(t, s, err)
	defer s.Close()
	drain := time.After(700 * time.Millisecond) // the checkout/commit events settle first
	for done := false; !done; {
		select {
		case <-s.C:
		case <-drain:
			done = true
		}
	}
	git(t, root, "push", "-q", "origin", "task")
	for {
		select {
		case ev := <-s.C:
			if ev.Type == "git" && ev.Root == root {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the first push of the branch was missed")
		}
	}
}

// FT30-01: `git rebase --quit` removes rebase-merge and leaves HEAD and the
// index alone; the page must still hear that the operation ended.
func TestRebaseQuitPushesGit(t *testing.T) {
	h, _ := setup(t)
	root := t.TempDir()
	write(t, filepath.Join(root, "x.go"), "base")
	git(t, root, "init", "-q")
	git(t, root, "add", ".")
	git(t, root, "commit", "-qm", "base")
	git(t, root, "checkout", "-qb", "topic")
	write(t, filepath.Join(root, "x.go"), "topic")
	git(t, root, "commit", "-qam", "topic")
	git(t, root, "checkout", "-q", "-")
	write(t, filepath.Join(root, "x.go"), "main")
	git(t, root, "commit", "-qam", "main")
	git(t, root, "checkout", "-q", "topic")
	rebase := exec.Command("git", "-c", "user.email=t@example.com", "-c", "user.name=t", "rebase", "-", "--merge")
	rebase.Dir = root
	if out, err := rebase.CombinedOutput(); err == nil {
		t.Fatalf("rebase should stop on the conflict: %s", out)
	}
	s, err := h.Subscribe([]string{root})
	s = watchReady(t, s, err)
	defer s.Close()
	git(t, root, "rebase", "--quit")
	for {
		select {
		case ev := <-s.C:
			if ev.Type == "git" && ev.Root == root {
				return
			}
		case <-time.After(5 * time.Second):
			t.Fatal("rebase --quit was missed")
		}
	}
}
