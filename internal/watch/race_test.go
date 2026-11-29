package watch

import (
	"path/filepath"
	"strconv"
	"testing"

	"github.com/fsnotify/fsnotify"
)

// A git debounce timer callback can run while Hub.Close replaces the hub's
// maps (a terminal closes as loomd stops). refreshGitWatches must read the
// map fields under the hub lock; taking h.gitDirs as an argument before
// locking is a data race the suite caught under -race.
func TestRefreshGitWatchesDoesNotRaceWithClose(t *testing.T) {
	gitDir := t.TempDir()
	for i := 0; i < 200; i++ {
		h := NewHub()
		w, err := fsnotify.NewWatcher()
		if err != nil {
			t.Fatal(err)
		}
		r := &root{
			path:    filepath.Join(gitDir, strconv.Itoa(i)),
			gitDir:  gitDir,
			ignored: map[string]bool{},
			files:   map[string]struct{}{},
			ready:   make(chan struct{}),
		}
		h.mu.Lock()
		h.fs = w
		h.roots[r.path] = r
		h.mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.refreshGitWatches(r)
		}()
		h.Close()
		<-done
	}
}
