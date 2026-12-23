package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/workspace"
)

func linkedProject(t *testing.T) (*Server, workspace.Project, string) {
	t.Helper()
	s := newWatchTestServer(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "main")
	git(t, base, "init", "-q", "--template=", root)
	p, _ := createTestProject(t, s.WS, "linked", root)
	return s, p, filepath.Join(root, ".git")
}

func TestLinkedNewestListWins(t *testing.T) {
	s, p, common := linkedProject(t)
	l := s.linked
	var calls, invalidations atomic.Int32
	l.onRefresh = func() { invalidations.Add(1) }
	entered, release := make(chan struct{}, 2), make(chan struct{})
	l.listFn = func(ctx context.Context, _ string) (*linkedRepo, error) {
		n := calls.Add(1)
		if n < 3 {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &linkedRepo{checkouts: []linkedCheckout{{root: workspace.Root{Path: fmt.Sprint(n)}}}}, nil
	}
	// Hold both the initial list and a subsequent directory callback until
	// a newer refresh has installed its result.
	done := make(chan struct{}, 2)
	for _, run := range []func(){func() { l.sync(t.Context()) }, func() { l.refresh(common) }} {
		go func() { run(); done <- struct{}{} }()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("list did not start")
		}
		if s.watches.WorktreeWatches()[common] != common {
			t.Fatal("first list started before the watch was installed")
		}
	}
	l.refresh(common)
	rev := l.Revision()
	close(release)
	<-done
	<-done
	seq, registered := l.projectSignal(p.ID, common)
	if roots := l.roots(p); len(roots) != 2 || roots[1].Path != "3" || !registered || seq != 1 {
		t.Fatalf("obsolete list published: roots=%+v full=%d", roots, seq)
	}
	if rev != l.Revision() || invalidations.Load() != 1 {
		t.Fatalf("stale read invalidated newer view: revision %d -> %d, invalidations %d", rev, l.Revision(), invalidations.Load())
	}
}

func TestLinkedCheckoutMetadataLifecycle(t *testing.T) {
	s, p, common := linkedProject(t)
	l := s.linked
	l.activityDelay = 20 * time.Millisecond
	l.sync(t.Context())
	admin := filepath.Join(common, "worktrees", "peer")
	peer := filepath.Join(filepath.Dir(p.Roots[0].Path), "peer")
	dotGit := filepath.Join(peer, ".git")
	rel, err := filepath.Rel(peer, admin)
	if err != nil {
		t.Fatal(err)
	}

	// Finish the metadata after the first directory event has already
	// refreshed an empty list, and the checkout after that second event.
	seq := func() uint64 {
		n, registered := l.projectSignal(p.ID, common)
		if !registered {
			t.Fatal("project did not register the common checkout")
		}
		return n
	}
	before := seq()
	if err := os.MkdirAll(admin, 0700); err != nil {
		t.Fatal(err)
	}
	eventually(t, "empty registration seen", func() bool { return seq() > before })
	before = seq()
	write(t, filepath.Join(admin, "gitdir"), dotGit+"\n")
	write(t, filepath.Join(admin, "commondir"), "../..\n")
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/peer\n")
	eventually(t, "incomplete checkout seen", func() bool { return seq() > before })
	if roots := l.roots(p); len(roots) != 1 {
		t.Fatalf("incomplete checkout was visible: %+v", roots)
	}
	write(t, dotGit, "gitdir: "+rel+"\n")
	visible := func(path string) bool {
		roots := l.roots(p)
		return len(roots) == 2 && roots[1].Path == path && roots[1].Linked == p.Roots[0].Path
	}
	eventually(t, "late checkout visible", func() bool { return visible(peer) })

	moved := filepath.Join(filepath.Dir(peer), "moved 中")
	git(t, p.Roots[0].Path, "worktree", "move", peer, moved)
	eventually(t, "new path after move", func() bool { return visible(moved) })
	// A live window shares HEAD with the registration watch. The Git
	// callback must still see a repair after the checkout disappeared.
	sub, err := s.watches.Subscribe([]string{moved})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	if err := sub.Ready(t.Context()); err != nil || !s.watches.Watching(moved) {
		t.Fatalf("metadata watch inactive: %v, %+v", err, s.watches.Status(moved))
	}
	write(t, filepath.Join(admin, "HEAD"), "incomplete\n")
	eventually(t, "invalid HEAD hidden", func() bool { return len(l.roots(p)) == 1 })
	// Isolate the HEAD event from the one-off retry for a late checkout.
	l.mu.Lock()
	l.stopActivityLocked(common)
	l.mu.Unlock()
	write(t, filepath.Join(admin, "HEAD"), "ref: refs/heads/peer\n")
	eventually(t, "repaired HEAD visible", func() bool { return visible(moved) })
	if err := os.Rename(moved, peer); err != nil {
		t.Fatal(err)
	}
	git(t, filepath.Dir(moved), "init", "-q", "--template=", moved)
	l.refresh(common)
	if roots := l.roots(p); len(roots) != 1 {
		t.Fatalf("an unrelated repository reused the old path: %+v", roots)
	}
}

func TestWatchProjectWorktreeSignals(t *testing.T) {
	s := newWatchTestServer(t)
	p, ws := createTestProject(t, s.WS, "scope", t.TempDir())
	const common = "/project/.git"
	const burst = 64 // the hub's queue capacity
	s.linked.projects[p.ID] = []linkedSource{{common: common}}
	sink := watchSnapshotSink{
		worktrees: make(chan string, burst+5),
		ended:     make(chan string, 1),
		onSnapshot: func() {
			// Fill the inner queue before the first frame returns.
			for i := range burst {
				s.watches.NotifyWorktrees(fmt.Sprintf("/other/%d", i))
			}
			s.linked.mu.Lock()
			s.linked.markFullSignalLocked(common)
			s.linked.mu.Unlock()
			s.watches.NotifyWorktrees(common)
			s.watches.NotifyWorktrees("")
		},
	}
	sub := subscribeWatchTestFeed(t, s, ws.ID, sink)
	defer sub.Close()
	for i, want := range []string{"", "", "", "files"} {
		if i == 2 {
			s.watches.NotifyWorktrees("/unrelated")
			s.watches.NotifyWorktrees("")
			s.watches.NotifyWorktrees(common)
		}
		select {
		case got := <-sink.worktrees:
			if got != want {
				t.Fatalf("frame %d scope=%q, want %q", i, got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing frame %d", i)
		}
	}
	sub.Close()
	select {
	case code := <-sink.ended:
		if code != events.CodeEnded {
			t.Fatalf("end code = %q, want %q", code, events.CodeEnded)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watch feed remained open after unsubscribe")
	}
}

func TestDeleteProjectKicksLinkedWorktreesAndCleansWatches(t *testing.T) {
	s := newWatchTestServer(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "main")
	git(t, base, "init", "-q", "--template=", root)
	git(t, root, "commit", "--allow-empty", "-qm", "base")
	common := filepath.Join(root, ".git")

	p, ws := createTestProject(t, s.WS, "delete-me", root)

	var evictMu sync.Mutex
	var evicted []string
	origEvict := s.linked.onEvict
	s.linked.onEvict = func(roots []string) {
		evictMu.Lock()
		evicted = append(evicted, roots...)
		evictMu.Unlock()
		if origEvict != nil {
			origEvict(roots)
		}
	}

	s.StartLinkedWorktrees()
	eventually(t, "project repo watched and listed", func() bool {
		if s.watches.WorktreeWatches()[common] != common {
			return false
		}
		s.linked.mu.Lock()
		defer s.linked.mu.Unlock()
		repo := s.linked.repos[common]
		return repo != nil && len(repo.checkouts) > 0 && len(s.linked.projects[p.ID]) == 1
	})

	if err := s.WS.Delete(ws.ID); err != nil {
		t.Fatalf("WS.Delete(%q): %v", ws.ID, err)
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/projects/"+p.ID, nil)
	req.SetPathValue("id", p.ID)
	rec := httptest.NewRecorder()
	s.deleteProject(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/projects/%s = %d %s", p.ID, rec.Code, rec.Body)
	}

	eventually(t, "deleted project unwatched and cleaned from linkedWorktrees", func() bool {
		if _, watched := s.watches.WorktreeWatches()[common]; watched {
			return false
		}
		s.linked.mu.Lock()
		_, inRepos := s.linked.repos[common]
		_, inProjects := s.linked.projects[p.ID]
		_, inSaved := s.linked.saved[p.ID]
		byPathLen := len(s.linked.byPath)
		s.linked.mu.Unlock()
		if inRepos || inProjects || inSaved || byPathLen != 0 {
			return false
		}
		evictMu.Lock()
		gotEvict := slices.Contains(evicted, root)
		evictMu.Unlock()
		return gotEvict
	})
}
