package watch

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"

	"loom/internal/gitx"
)

func fileBatches(t *testing.T, h *Hub, paths ...string) (func(), <-chan []string) {
	t.Helper()
	batches := make(chan []string, 8)
	stop, err := h.WatchFiles(paths, func(names []string) {
		select {
		case batches <- names:
		case <-h.ctx.Done():
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	return stop, batches
}

func expectFiles(t *testing.T, batches <-chan []string, want ...string) {
	t.Helper()
	select {
	case got := <-batches:
		if !slices.Equal(got, want) {
			t.Fatalf("changed %q, want %q", got, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("missing file batch %q", want)
	}
}

func TestWatchFilesSharesParentAndCancelsPending(t *testing.T) {
	old := MaxWatches
	MaxWatches = 1
	t.Cleanup(func() { MaxWatches = old })
	h, _ := setup(t)
	dir := gitx.RealPath(t.TempDir())
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	if _, err := h.WatchFiles([]string{a, filepath.Join(t.TempDir(), "c")}, func([]string) {}); !isWatchQuotaErr(err) {
		t.Fatalf("quota error: %v", err)
	}
	if h.Watched() != 0 || len(h.fs.WatchList()) != 0 {
		t.Fatal("failed registration leaked a watch")
	}
	write(t, a, "old")
	stop, first := fileBatches(t, h, a, a)
	root := subscribeReady(t, h.Subscribe, dir)
	defer root.Close()
	stopBoth, both := fileBatches(t, h, a, b)
	if h.Watched() != 1 || h.Status(dir).Watched != 1 {
		t.Fatal("file and recursive readers didn't share the last watch")
	}
	root.Close()
	write(t, a+".tmp", "replacement")
	if err := os.Rename(a+".tmp", a); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, first, a)
	expectFiles(t, both, a)
	h.handle(fsnotify.Event{Name: b, Op: fsnotify.Write})
	stopBoth()
	stopBoth()
	write(t, a, "still watched")
	expectFiles(t, first, a)
	stop()
	if h.Watched() != 0 || len(h.fs.WatchList()) != 0 || len(both) != 0 {
		t.Fatal("unsubscribe left a watch or delivered a cancelled batch")
	}
}

func TestWatchFilesMovedAncestor(t *testing.T) {
	for _, first := range []string{"files", "tree"} {
		t.Run(first, func(t *testing.T) {
			h, rec := setup(t)
			ancestor := filepath.Join(gitx.RealPath(t.TempDir()), "outer")
			dir := filepath.Join(ancestor, "logs")
			a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
			write(t, a, "old")
			if first == "files" {
				fileBatches(t, h, a)
			} else {
				defer subscribeReady(t, h.Subscribe, dir).Close()
			}
			// Only the unwatched ancestor moves. The kernel watch on
			// logs stays live on the old inode under its original name.
			if err := os.Rename(ancestor, ancestor+".old"); err != nil {
				t.Fatal(err)
			}
			write(t, a, "new")
			if first == "files" {
				defer subscribeReady(t, h.Subscribe, dir).Close()
			}
			_, batches := fileBatches(t, h, a, b)
			h.removeWatches([]string{dir}) // delayed cleanup must skip the new reader
			write(t, filepath.Join(ancestor+".old", "logs", "b"), "stale")
			write(t, a, "live")
			expectFiles(t, batches, a)
			eventually(t, "recursive reader on replacement", func() bool { return rec.has(dir, a) })
		})
	}
}

func TestWatchFilesLostDirectoryAndOverflow(t *testing.T) {
	h, _ := setup(t)
	base := gitx.RealPath(t.TempDir())
	tree := filepath.Join(base, "tree")
	parent := filepath.Join(tree, "parent")
	dir := filepath.Join(parent, "logs")
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	write(t, a, "initial")
	root := subscribeReady(t, h.Subscribe, tree)
	defer root.Close()
	stop, batches := fileBatches(t, h, b, a)
	if err := h.fs.Remove(dir); err != nil {
		t.Fatal(err)
	}
	h.watchError(fsnotify.ErrEventOverflow)
	expectFiles(t, batches, a, b)
	eventually(t, "restored recursive watches", func() bool { return h.Status(tree).Watched == 3 })
	write(t, b, "back")
	expectFiles(t, batches, b)

	if err := os.Rename(parent, filepath.Join(base, "away")); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, batches, a, b)
	if h.Watched() != 1 || len(h.fs.WatchList()) != 1 {
		t.Fatal("moved descendants still counted")
	}
	if _, err := h.WatchFiles([]string{a}, func([]string) {}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing parent: %v", err)
	}
	root.Close()
	write(t, a, "new directory")
	_, next := fileBatches(t, h, a)
	stop()
	write(t, a, "new data")
	expectFiles(t, next, a)
}

func TestWatchFilesReplaceWhileRunning(t *testing.T) {
	h, _ := setup(t)
	dir := gitx.RealPath(t.TempDir())
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	started, done := make(chan struct{}), make(chan struct{})
	stop, err := h.WatchFiles([]string{a}, func([]string) {
		close(started)
		<-h.ctx.Done()
		close(done)
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, a, "first")
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("callback didn't start")
	}
	h.handle(fsnotify.Event{Name: a, Op: fsnotify.Write})
	_, next := fileBatches(t, h, a, b)
	stop()
	write(t, b, "second")
	expectFiles(t, next, b)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if !closed(done) || h.Watched() != 0 {
		t.Fatal("hub didn't join the callback and release watches")
	}
}
