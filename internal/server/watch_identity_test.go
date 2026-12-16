package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/index"
	"loom/internal/watch"
)

// Close as soon as the watches are ready. The retained root must finish
// scheduling its catch-up even when the page immediately switches away.
func reopenAndWait(t *testing.T, s *Server, ws string, roots ...string) {
	t.Helper()
	openWatchTestFeed(t, s, ws).Close()
	s.bg.Wait()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.index.Wait(ctx, roots...); err != nil {
		t.Fatal(err)
	}
}

func TestWatchRebindsReplacedRoot(t *testing.T) {
	for _, mode := range []string{"directory", "symlink", "released"} {
		t.Run(mode, func(t *testing.T) {
			s := newWatchTestServer(t)
			base := t.TempDir()
			a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
			// Two distinct checkouts can have a file with the same path,
			// size and mtime. Its symbols belong to the physical root.
			when := time.Unix(1700000000, 0)
			for dir, name := range map[string]string{a: "One", b: "Two"} {
				file := filepath.Join(dir, "same.go")
				write(t, file, "package p\nfunc "+name+"() {}\n")
				if err := os.Chtimes(file, when, when); err != nil {
					t.Fatal(err)
				}
			}
			root := a
			if mode == "symlink" {
				root = filepath.Join(base, "alias")
				if err := os.Symlink("a", root); err != nil {
					t.Fatal(err)
				}
			}
			_, ws, err := s.WS.CreateProject("replacement", root)
			if err != nil {
				t.Fatal(err)
			}
			has := func(name string) bool {
				_, n, err := s.index.Lookup(t.Context(), name, nil, []string{root})
				return err == nil && n == 1
			}
			reopenAndWait(t, s, ws.ID, root)
			if !has("One") {
				t.Fatal("initial file missing")
			}
			if mode == "released" {
				if err := s.index.Release(root); err != nil {
					t.Fatal(err)
				}
			}
			next := b
			if mode == "symlink" {
				next = filepath.Join(base, "next")
				if err := os.Symlink("b", next); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Rename(a, filepath.Join(base, "old")); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, root); err != nil {
				t.Fatal(err)
			}
			reopenAndWait(t, s, ws.ID, root)
			if has("One") || !has("Two") {
				t.Fatal("replacement reused symbols from a different root with matching file metadata")
			}
			write(t, filepath.Join(root, "same.go"), "package p\nfunc EditedAgain() {}\n")
			eventually(t, "edit on the new directory", func() bool { return has("EditedAgain") })
		})
	}
}

func TestWatchRechecksGitBoundaries(t *testing.T) {
	s := newWatchTestServer(t)
	root, sibling := t.TempDir(), t.TempDir()
	pkg := filepath.Join(root, "src", "pkg")
	write(t, filepath.Join(pkg, "file.go"), "package p\nfunc Visible() {}\n")
	write(t, filepath.Join(root, ".gitignore"), "src/\n")
	write(t, filepath.Join(sibling, "keep.go"), "package p\nfunc Keep() {}\n")
	rows, err := s.WS.CreateProjects("boundaries", []string{root, sibling}, false)
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{root, sibling}
	check := func(files int, gitWatch bool) time.Time {
		t.Helper()
		reopenAndWait(t, s, rows[0].Workspace.ID, roots...)
		st := s.index.Status(roots)
		if st[0].State != index.StateReady || st[0].Files != files || s.watches.Watching(root) != gitWatch {
			t.Fatalf("index %+v, Git watch %v, want %d files, Git watch %v", st[0], s.watches.Watching(root), files, gitWatch)
		}
		return st[1].Updated
	}
	before := check(1, false)
	git(t, pkg, "init", "-q", "--template=")
	check(0, false)
	if err := os.Rename(filepath.Join(pkg, ".git"), filepath.Join(t.TempDir(), "removed")); err != nil {
		t.Fatal(err)
	}
	check(1, false)
	git(t, root, "init", "-q", "--template=")
	if after := check(0, true); !before.Equal(after) {
		t.Fatal("unchanged sibling was rescanned")
	}
}

func TestWatchRebindKeepsOpenWindow(t *testing.T) {
	s := newWatchTestServer(t)
	root, sibling := t.TempDir(), t.TempDir()
	rows, err := s.WS.CreateProjects("two roots", []string{root, sibling}, false)
	if err != nil {
		t.Fatal(err)
	}
	gitFrames := make(chan struct{}, 4)
	sink := &watchSnapshotSink{onSnapshot: func() { gitFrames <- struct{}{} }, ended: make(chan string, 1)}
	window, err := (watchFeed{s}).Open(events.Request{WS: rows[0].Workspace.ID, Params: []byte("{}")}, sink)
	if err != nil {
		t.Fatal(err)
	}
	defer window.Close()
	eventually(t, "both initial Git frames", func() bool { return len(gitFrames) == 2 })
	<-gitFrames
	<-gitFrames
	eventually(t, "both roots caught up", func() bool {
		sub := window.(watchSub).sub
		return sub.ContinuouslyCovered(root) && sub.ContinuouslyCovered(sibling)
	})
	git(t, root, "init", "-q", "--template=")
	files, err := s.WatchFiles([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	defer files.Close()
	select {
	case <-gitFrames:
	case code := <-sink.ended:
		t.Fatalf("second subscription ended the open window: %s", code)
	case <-time.After(3 * time.Second):
		t.Fatal("open window did not receive Git refresh after rebind")
	}
	if s.watches.Status(sibling).Watched == 0 {
		t.Fatal("sibling lost coverage")
	}
}

func TestFileWatchReopensAfterGap(t *testing.T) {
	s := newWatchTestServer(t)
	root := t.TempDir()
	git(t, root, "init", "-q", "--template=")
	_, ws, err := s.WS.CreateProject("gap", root)
	if err != nil {
		t.Fatal(err)
	}
	status := func(want int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.gitStatus(w, httptest.NewRequest(http.MethodGet, "/api/git/status?ws="+ws.ID, nil))
		var repos []repoStatus
		if json.Unmarshal(w.Body.Bytes(), &repos) != nil || len(repos) != 1 || repos[0].Error != "" || len(repos[0].Files) != want {
			t.Fatalf("want %d changes, got %s", want, w.Body)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	open := func(sub *watch.Sub, err error) *watch.Sub {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(sub.Close)
		if err := sub.Ready(ctx); err != nil {
			t.Fatal(err)
		}
		return sub
	}
	roots := []string{root}
	first := open(s.WatchFiles(roots))
	status(0)
	first.Close()
	write(t, filepath.Join(root, "one.go"), "package p\n")
	second := open(s.WatchPaths([]string{root + "/.", root + "/"}, func(string, []string) {}))
	status(1)
	second.Close()
	write(t, filepath.Join(root, "two.go"), "package p\n")
	open(s.WatchFiles(roots))
	status(2)
	if n := s.index.Stats().Roots; n != 0 {
		t.Fatalf("file-only subscriptions started %d indexes", n)
	}
}

func TestWatchReadyRootCatchesUpIndependently(t *testing.T) {
	if isolate(t) {
		return
	}
	fast, slow, gate := t.TempDir(), t.TempDir(), t.TempDir()
	git(t, slow, "init", "-q", "--template=")
	write(t, filepath.Join(slow, "pkg", "file.go"), "package p\n")
	t.Setenv("WATCH_GATE", gate)
	scopeGitWrapper(t, `case "$*" in *check-ignore*)
  touch "$WATCH_GATE/started"
  while ! test -e "$WATCH_GATE/release"; do sleep 0.01; done;;
esac
exec "$SCOPE_TEST_GIT" "$@"
`)
	s := newWatchTestServer(t)
	rows, err := s.WS.CreateProjects("independent", []string{slow, fast}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.index.Ensure(fast); err != nil {
		t.Fatal(err)
	}
	if err := s.index.Wait(t.Context(), fast); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(fast, "new.go"), "package p\nfunc DuringGap() {}\n")
	sub, err := (watchFeed{s}).Open(events.Request{WS: rows[0].Workspace.ID, Params: []byte("{}")}, watchTestSink{})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	defer func() {
		write(t, filepath.Join(gate, "release"), "")
		if err := sub.(watchSub).sub.Ready(t.Context()); err != nil {
			t.Error(err)
		}
	}()
	eventually(t, "fast root indexed before slow Git walk completes", func() bool {
		_, err := os.Stat(filepath.Join(gate, "started"))
		return err == nil && s.index.Status([]string{fast})[0].Files == 1
	})
	if s.watches.Watching(slow) {
		t.Fatal("slow root finished before the fast root caught up")
	}
}

func TestWatchCancelDuringDirectoryBurstAndReopen(t *testing.T) {
	if isolate(t) {
		return
	}
	root := t.TempDir()
	git(t, root, "init", "-q", "--template=")
	blocked := filepath.Join(t.TempDir(), "blocked")
	t.Setenv("WATCH_BLOCKED", blocked)
	// Stop this root's directory worker inside the first check, with both
	// the path callback and the subscription's event queue under load.
	scopeGitWrapper(t, `case "$*" in *check-ignore*)
  if mkdir "$WATCH_BLOCKED" 2>/dev/null; then exec sleep 30; fi;;
esac
exec "$SCOPE_TEST_GIT" "$@"
`)
	s := newWatchTestServer(t)
	_, ws, err := s.WS.CreateProject("burst", root)
	if err != nil {
		t.Fatal(err)
	}
	paths := make(chan struct{}, 1)
	sub, err := s.WatchPaths([]string{root}, func(string, []string) {
		select {
		case paths <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := sub.Ready(ctx); err != nil {
		t.Fatal(err)
	}
	for range 2 * cap(sub.C) {
		s.watches.NotifyWorktrees(root)
	}
	write(t, filepath.Join(root, "first", "old.go"), "package p\nfunc First() {}\n")
	eventually(t, "directory worker blocked with a full queue", func() bool {
		_, err := os.Stat(blocked)
		return err == nil && len(sub.C) == cap(sub.C) && len(paths) == 1
	})
	sub.Close()
drain:
	for {
		select {
		case _, ok := <-sub.C:
			if !ok {
				break drain
			}
		case <-ctx.Done():
			t.Fatal("full subscription did not close")
		}
	}
	if s.watches.Watched() != 0 || s.index.Stats().Roots != 0 {
		t.Fatal("file-only subscription retained watches or started an index")
	}
	openWatchTestFeed(t, s, ws.ID)
	eventually(t, "reopened root caught up", func() bool {
		return s.index.Status([]string{root})[0].Files == 1
	})
	before := s.watches.Status(root).Watched
	staged := t.TempDir()
	write(t, filepath.Join(staged, "nested", "new.go"), "package p\n")
	if err := os.Rename(staged, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "directory worker resumed", func() bool {
		return s.watches.Status(root).Watched >= before+2
	})
	write(t, filepath.Join(root, "moved", "nested", "new.go"), "package p\nfunc Recovered() {}\n")
	eventually(t, "edit observed after cancellation", func() bool {
		_, n, err := s.index.Lookup(ctx, "Recovered", nil, []string{root})
		return err == nil && n == 1
	})
}
