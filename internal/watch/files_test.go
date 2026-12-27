package watch

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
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
		t.Fatalf("moved descendants still counted: watched=%d list=%v", h.Watched(), h.fs.WatchList())
	}
	// Subscribing while the parent chain is missing reuses the nearest existing
	// ancestor (tree) without adding an extra watch, and automatically steps
	// down when the directory and file return.
	stopNext, next := fileBatches(t, h, a)
	if h.Watched() != 1 || len(h.fs.WatchList()) != 1 {
		t.Fatalf("missing parent should share ancestor watch: watched=%d list=%v", h.Watched(), h.fs.WatchList())
	}
	notDir := filepath.Join(base, "plain-file")
	write(t, notDir, "not a directory")
	if _, err := h.WatchFiles([]string{filepath.Join(notDir, "child")}, func([]string) {}); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("non-directory parent: %v", err)
	}
	root.Close()
	write(t, a, "new directory")
	expectFiles(t, batches, a)
	expectFiles(t, next, a)
	stop()
	write(t, a, "new data")
	expectFiles(t, next, a)
	stopNext()
	if h.Watched() != 0 || len(h.fs.WatchList()) != 0 {
		t.Fatalf("unsubscribe left watches: watched=%d list=%v", h.Watched(), h.fs.WatchList())
	}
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

func expectNoFiles(t *testing.T, batches <-chan []string, wait time.Duration) {
	t.Helper()
	select {
	case got := <-batches:
		t.Fatalf("unexpected file batch %q", got)
	case <-time.After(wait):
	}
}

func TestWatchFilesMissingParentsAndFirstCreation(t *testing.T) {
	t.Run("step-by-step multi-level creation", func(t *testing.T) {
		h, _ := setup(t)
		base := gitx.RealPath(t.TempDir())
		targetDir := filepath.Join(base, ".claude", "projects", "-repo-a")
		target := filepath.Join(targetDir, "session-1.jsonl")

		stop, batches := fileBatches(t, h, target)
		if h.Watched() != 1 || len(h.fs.WatchList()) != 1 {
			t.Fatalf("expected single ancestor watch on base, got watched=%d list=%v", h.Watched(), h.fs.WatchList())
		}
		// Unrelated sibling writes in the watched ancestor must not wake the subscription.
		write(t, filepath.Join(base, "unrelated.txt"), "noise")
		write(t, filepath.Join(base, "other-dir", "file.jsonl"), "noise")
		if err := os.Mkdir(filepath.Join(base, ".claude"), 0755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(base, ".claude", "settings.json"), "{}")
		if err := os.Mkdir(filepath.Join(base, ".claude", "projects"), 0755); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(base, ".claude", "projects", "-other-repo", "s.jsonl"), "noise")
		if err := os.Mkdir(targetDir, 0755); err != nil {
			t.Fatal(err)
		}
		expectNoFiles(t, batches, 120*time.Millisecond)

		write(t, target, "first turn\n")
		expectFiles(t, batches, target)
		write(t, target, "first turn\nsecond turn\n")
		expectFiles(t, batches, target)

		stop()
		if h.Watched() != 0 || len(h.fs.WatchList()) != 0 {
			t.Fatalf("leaked watches after stop: watched=%d list=%v", h.Watched(), h.fs.WatchList())
		}
	})

	t.Run("burst MkdirAll and write under shared ancestor", func(t *testing.T) {
		h, _ := setup(t)
		base := gitx.RealPath(t.TempDir())
		f1 := filepath.Join(base, "projects", "ws1", "s1.jsonl")
		f2 := filepath.Join(base, "projects", "ws2", "s2.jsonl")

		stop1, b1 := fileBatches(t, h, f1)
		stop2, b2 := fileBatches(t, h, f2)
		if h.Watched() != 1 || len(h.fs.WatchList()) != 1 {
			t.Fatalf("two missing targets under same base must share 1 watch: watched=%d list=%v", h.Watched(), h.fs.WatchList())
		}

		write(t, f1, "hello ws1\n")
		expectFiles(t, b1, f1)
		expectNoFiles(t, b2, 100*time.Millisecond)

		// Atomic move of a staged directory containing f2 into place.
		stage := filepath.Join(gitx.RealPath(t.TempDir()), "stage")
		write(t, filepath.Join(stage, "s2.jsonl"), "hello ws2\n")
		if err := os.Rename(stage, filepath.Dir(f2)); err != nil {
			t.Fatal(err)
		}
		expectFiles(t, b2, f2)
		write(t, f2, "follow-up ws2\n")
		expectFiles(t, b2, f2)

		stop1()
		stop2()
		if h.Watched() != 0 || len(h.fs.WatchList()) != 0 {
			t.Fatalf("leaked watches: watched=%d list=%v", h.Watched(), h.fs.WatchList())
		}
	})

	t.Run("handoff from ancestor to target respects MaxWatches=1", func(t *testing.T) {
		old := MaxWatches
		MaxWatches = 1
		t.Cleanup(func() { MaxWatches = old })
		h, _ := setup(t)
		base := gitx.RealPath(t.TempDir())
		target := filepath.Join(base, "sub", "sess.jsonl")

		stop, batches := fileBatches(t, h, target)
		if h.Watched() != 1 {
			t.Fatalf("watched=%d, want 1", h.Watched())
		}
		write(t, target, "created\n")
		expectFiles(t, batches, target)
		write(t, target, "created\nappended\n")
		expectFiles(t, batches, target)
		if h.Watched() != 1 {
			t.Fatalf("watched=%d after step-down, want 1", h.Watched())
		}
		stop()
		if h.Watched() != 0 || len(h.fs.WatchList()) != 0 {
			t.Fatalf("leaked watches: watched=%d list=%v", h.Watched(), h.fs.WatchList())
		}
	})
}

func TestWatchFilesAtomicRenameAndParentReplacement(t *testing.T) {
	h, _ := setup(t)
	base := gitx.RealPath(t.TempDir())
	dir := filepath.Join(base, "projects", "-ws")
	other := filepath.Join(base, "staging")
	target := filepath.Join(dir, "session.jsonl")
	write(t, target, "v1-len10!!")

	stop, batches := fileBatches(t, h, target)

	// 1. Atomic rename within the same directory with identical byte length.
	tmpSame := filepath.Join(dir, ".session.tmp")
	write(t, tmpSame, "v2-len10!!")
	if err := os.Rename(tmpSame, target); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, batches, target)

	// 2. Atomic rename from a separate directory into the watched directory.
	tmpOther := filepath.Join(other, "incoming.tmp")
	write(t, tmpOther, "v3-from-other-dir\n")
	if err := os.Rename(tmpOther, target); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, batches, target)

	// 3. Entire parent directory moved away, then recreated after a gap without re-subscribing.
	oldDir := dir + ".old"
	if err := os.Rename(dir, oldDir); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, batches, target)
	time.Sleep(80 * time.Millisecond)

	// Writes in the moved-away old directory must never leak into the active watch.
	write(t, filepath.Join(oldDir, "session.jsonl"), "stale old dir write\n")
	expectNoFiles(t, batches, 100*time.Millisecond)

	write(t, target, "recreated after move\n")
	expectFiles(t, batches, target)
	write(t, target, "append after move recovery\n")
	expectFiles(t, batches, target)

	// 4. Atomic swap of the entire parent directory (rename away + rename staged dir in).
	stageDir := filepath.Join(base, "stage-dir")
	write(t, filepath.Join(stageDir, "session.jsonl"), "swapped dir content\n")
	oldDir2 := dir + ".old2"
	if err := os.Rename(dir, oldDir2); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stageDir, dir); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, batches, target)
	// Drain any coalesced follow-up from the swap, then prove live appends work.
	select {
	case <-batches:
	case <-time.After(100 * time.Millisecond):
	}
	write(t, target, "append after atomic dir swap\n")
	expectFiles(t, batches, target)

	// 5. Complete parent directory removal via RemoveAll, then recreate without re-subscribing.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	expectFiles(t, batches, target)
	select {
	case <-batches:
	case <-time.After(100 * time.Millisecond):
	}
	write(t, target, "recreated after removeAll\n")
	expectFiles(t, batches, target)
	write(t, target, "append after removeAll recovery\n")
	expectFiles(t, batches, target)

	stop()
	if h.Watched() != 0 || len(h.fs.WatchList()) != 0 {
		t.Fatalf("leaked watches after stop: watched=%d list=%v", h.Watched(), h.fs.WatchList())
	}
}

func TestWatchFilesConcurrentStressAndNoLeak(t *testing.T) {
	h, _ := setup(t)
	base := gitx.RealPath(t.TempDir())

	// Deduplication: 24 subscribers across 8 directories must hold at most 8 watches.
	const numDirs = 8
	const numSubs = 24
	var paths []string
	for i := range numDirs {
		p := filepath.Join(base, fmt.Sprintf("d%d", i), fmt.Sprintf("s%d.jsonl", i))
		write(t, p, "init\n")
		paths = append(paths, p)
	}
	stops := make([]func(), 0, numSubs)
	for range numSubs {
		stop, err := h.WatchFiles(paths, func([]string) {})
		if err != nil {
			t.Fatal(err)
		}
		stops = append(stops, stop)
	}
	if got := h.Watched(); got != numDirs {
		t.Fatalf("deduplicated watches = %d, want %d", got, numDirs)
	}
	for _, stop := range stops {
		stop()
	}
	if h.Watched() != 0 || len(h.fs.WatchList()) != 0 {
		t.Fatalf("watches left after releasing 24 subscribers: watched=%d list=%v", h.Watched(), h.fs.WatchList())
	}

	beforeG := runtime.NumGoroutine()

	// Concurrent rapid subscribe/unsubscribe (including stop-from-callback),
	// writes, atomic renames, missing-parent recreations, and overflow injection.
	var writerWG, subWG sync.WaitGroup
	var stopping atomic.Bool
	const workers = 6
	const rounds = 40
	stressBase := filepath.Join(base, "stress")
	var stressPaths []string
	for i := range 8 {
		stressPaths = append(stressPaths, filepath.Join(stressBase, fmt.Sprintf("p%d", i%4), fmt.Sprintf("t%d.jsonl", i)))
	}

	// Writer goroutine mutating files and directories concurrently.
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for step := 0; !stopping.Load(); step++ {
			p := stressPaths[step%len(stressPaths)]
			if step%13 == 0 {
				_ = os.RemoveAll(filepath.Dir(p))
			} else if step%5 == 0 {
				tmp := p + ".tmp"
				_ = os.MkdirAll(filepath.Dir(p), 0755)
				if os.WriteFile(tmp, []byte(fmt.Sprintf("r-%d\n", step)), 0644) == nil {
					_ = os.Rename(tmp, p)
				}
			} else {
				_ = os.MkdirAll(filepath.Dir(p), 0755)
				_ = os.WriteFile(p, []byte(fmt.Sprintf("w-%d\n", step)), 0644)
			}
			if step%17 == 0 {
				h.watchError(fsnotify.ErrEventOverflow)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	for w := range workers {
		subWG.Add(1)
		go func(id int) {
			defer subWG.Done()
			for r := range rounds {
				subPaths := stressPaths[id%4 : id%4+4]
				var selfStop atomic.Pointer[func()]
				var once sync.Once
				stop, err := h.WatchFiles(subPaths, func([]string) {
					if r%7 == 0 {
						once.Do(func() {
							if fn := selfStop.Load(); fn != nil {
								(*fn)()
							}
						})
					}
				})
				if err != nil {
					t.Errorf("worker %d round %d: %v", id, r, err)
					return
				}
				selfStop.Store(&stop)
				time.Sleep(time.Duration(r%4) * time.Millisecond)
				stop()
				stop() // idempotent double stop
			}
		}(w)
	}

	subWG.Wait()
	stopping.Store(true)
	writerWG.Wait()

	h.mu.Lock()
	fileDirsLen := len(h.fileDirs)
	fileWatchedLen := len(h.fileWatched)
	fileTimersLen := len(h.fileTimers)
	h.mu.Unlock()
	if h.Watched() != 0 || len(h.fs.WatchList()) != 0 || fileDirsLen != 0 || fileWatchedLen != 0 || fileTimersLen != 0 {
		t.Fatalf("leaked watch state: watched=%d list=%d fileDirs=%d fileWatched=%d fileTimers=%d",
			h.Watched(), len(h.fs.WatchList()), fileDirsLen, fileWatchedLen, fileTimersLen)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "no goroutine leak after hub close", func() bool {
		return runtime.NumGoroutine() <= beforeG+2
	})
}
