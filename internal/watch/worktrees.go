package watch

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Worktree list watches (W-12): one non-recursive watch per registered
// repository, in the hub's only fsnotify instance, on <common>/worktrees —
// the directory where `git worktree add` creates one entry per linked
// worktree and remove/prune deletes it. git creates that directory with the
// first linked worktree and prune removes it with the last one, so while it
// is missing the common directory itself is watched for its creation.
// Changes are debounced by GitDebounce, handed to OnWorktrees and then pushed
// to every subscription as {type: "worktrees", root: <common>}.

type wtWatch struct {
	common string
	dir    string // watched now: common/worktrees, common, or "" (failed)
	timer  *time.Timer
}

func worktreesDir(common string) string { return filepath.Join(common, "worktrees") }

func (h *Hub) ensureFSLocked() error {
	if h.fs != nil {
		return nil
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	h.fs = w
	go h.loop(w)
	go h.dirWorker()
	return nil
}

// WatchWorktrees replaces the set of git common directories whose linked
// worktree list is watched. Directories already watched keep their watch.
func (h *Hub) WatchWorktrees(commons []string) error {
	h.fsMu.Lock()
	defer h.fsMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errClosed
	}
	if err := h.ensureFSLocked(); err != nil {
		return err
	}
	want := map[string]bool{}
	for _, c := range commons {
		want[filepath.Clean(c)] = true
	}
	for c, w := range h.wt {
		if !want[c] {
			if w.timer != nil {
				w.timer.Stop()
			}
			h.setWtDirLocked(w, "")
			delete(h.wt, c)
		}
	}
	for c := range want {
		w := h.wt[c]
		if w == nil {
			w = &wtWatch{common: c}
			h.wt[c] = w
		}
		if w.dir == "" || w.dir == w.common {
			h.attachWtLocked(w)
		}
	}
	return nil
}

// WorktreeWatches reports the directories watched for worktree lists (tests).
func (h *Hub) WorktreeWatches() map[string]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]string{}
	for c, w := range h.wt {
		out[c] = w.dir
	}
	return out
}

// attachWtLocked watches common/worktrees when it exists, else common.
func (h *Hub) attachWtLocked(w *wtWatch) {
	want := worktreesDir(w.common)
	if info, err := os.Stat(want); err == nil && info.IsDir() {
		if h.setWtDirLocked(w, want) {
			return
		}
	}
	h.setWtDirLocked(w, w.common)
}

func (h *Hub) setWtDirLocked(w *wtWatch, dir string) bool {
	if w.dir == dir {
		return true
	}
	old := w.dir
	if dir == "" {
		if old != "" {
			if h.wtDirs[old] == w {
				delete(h.wtDirs, old)
			}
			w.dir = ""
			if !h.sharedLocked(old) && h.wtDirs[old] == nil {
				_ = h.fs.Remove(old) // fails harmlessly for directories already gone
			}
		}
		return true
	}
	if !h.sharedLocked(dir) && h.wtDirs[dir] == nil {
		freed := 0
		if old != "" && h.wtDirs[old] == w && !h.sharedLocked(old) {
			freed = 1
		}
		if h.watchedLocked()-freed >= MaxWatches {
			log.Printf("watch %s: 目录监听数量已达上限", dir)
			return false
		}
		if err := h.fs.Add(dir); err != nil {
			if !errors.Is(err, fsnotify.ErrClosed) && !errors.Is(err, os.ErrNotExist) {
				log.Printf("watch %s: %v", dir, err)
			}
			return false
		}
	}
	if old != "" {
		if h.wtDirs[old] == w {
			delete(h.wtDirs, old)
		}
		if !h.sharedLocked(old) && h.wtDirs[old] == nil {
			_ = h.fs.Remove(old) // fails harmlessly for directories already gone
		}
	}
	h.wtDirs[dir] = w
	w.dir = dir
	return true
}

// sharedLocked reports whether a root's recursive or git watch owns dir.
func (h *Hub) sharedLocked(dir string) bool {
	_, a := h.dirs[dir]
	_, b := h.gitDirs[dir]
	return a || b
}

// handleWorktreesLocked reacts to an event in or on a worktree list watch and
// returns any wtWatch whose watched directory needs to be re-attached under fsMu.
func (h *Hub) handleWorktreesLocked(ev fsnotify.Event, dir, base string, toRemove *[]string) []*wtWatch {
	var reattach []*wtWatch
	if w := h.wtDirs[dir]; w != nil {
		if dir == w.common {
			// Waiting for git to create the list directory.
			if base == "worktrees" && ev.Has(fsnotify.Create) {
				reattach = append(reattach, w)
				h.worktreesChangedLocked(w)
			}
		} else if ev.Op != fsnotify.Chmod {
			h.worktreesChangedLocked(w)
		}
	}
	// The list directory (or common dir) itself went away (e.g. prune of the
	// last worktree, or delete/recreate). Clear w.dir immediately so
	// reattachWorktrees always re-registers the new inode with h.fs.Add.
	if w := h.wtDirs[ev.Name]; w != nil && (ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename)) {
		delete(h.wtDirs, w.dir)
		w.dir = ""
		if !h.sharedLocked(ev.Name) {
			*toRemove = append(*toRemove, ev.Name)
		}
		reattach = append(reattach, w)
		h.worktreesChangedLocked(w)
	}
	return reattach
}

func (h *Hub) reattachWorktrees(list []*wtWatch) {
	if len(list) == 0 {
		return
	}
	h.fsMu.Lock()
	defer h.fsMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.fs == nil {
		return
	}
	for _, w := range list {
		if h.wt[w.common] == w {
			h.attachWtLocked(w)
		}
	}
}

func (h *Hub) worktreesChangedLocked(w *wtWatch) {
	if w.timer != nil {
		return
	}
	w.timer = time.AfterFunc(GitDebounce, func() {
		h.mu.Lock()
		w.timer = nil
		active := !h.closed && h.wt[w.common] == w
		h.mu.Unlock()
		if !active {
			return
		}
		// Like git events: the owner's state is current before the page is
		// told to read it.
		if h.OnWorktrees != nil {
			h.OnWorktrees(w.common)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.closed || h.wt[w.common] != w {
			return
		}
		for s := range h.subs {
			select {
			case s.c <- Event{Type: "worktrees", Root: w.common}:
			default:
			}
		}
	})
}

// NotifyWorktrees pushes {type: "worktrees", root: common} to every
// subscription, for a change the owner found without a file event (its own
// resync, or activity it re-read).
func (h *Hub) NotifyWorktrees(common string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	for s := range h.subs {
		select {
		case s.c <- Event{Type: "worktrees", Root: common}:
		default:
		}
	}
}
