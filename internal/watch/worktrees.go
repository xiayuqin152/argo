package watch

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
)

// Worktree list watches (W-12): a non-recursive watch per registered
// repository, in the hub's only fsnotify instance, on <common>/worktrees —
// the directory where `git worktree add` creates one entry per linked
// worktree and remove/prune deletes it. git creates that directory with the
// first linked worktree and prune removes it with the last one, so while it
// is missing the common directory itself is watched for its creation.
// The linked checkout cache also watches each registration's metadata.
// Changes are debounced by GitDebounce, handed to OnWorktrees and then pushed
// to every subscription as {type: "worktrees", root: <common>}.

type wtWatch struct {
	common           string
	dir              string          // watched now: common/worktrees, common, or "" (failed)
	admins           map[string]bool // direct child directories containing gitdir, commondir and HEAD
	entries, scanned uint64          // list directory changes vs last successful metadata watch pass
	timer            *time.Timer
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
	h.goLocked(func() { h.loop(w) })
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
			h.stopTimerLocked(w.timer)
			for dir := range w.admins {
				h.dropWtDirLocked(dir)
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

// WatchWorktreeMetadata follows moves and late writes to new entries.
// Install the watches before listing: Git can omit an empty admin directory.
func (h *Hub) WatchWorktreeMetadata(common string) {
	h.mu.Lock()
	w := h.wt[common]
	if w == nil || w.dir == "" || w.dir == common || w.admins != nil && w.scanned == w.entries {
		h.mu.Unlock()
		return
	}
	dir, version := w.dir, w.entries
	h.mu.Unlock()

	entries, err := os.ReadDir(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("watch %s: %v", dir, err)
		}
		return
	}
	h.fsMu.Lock()
	defer h.fsMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.wt[common] != w || w.dir != dir || w.entries != version {
		return
	}
	if w.admins == nil {
		w.admins = make(map[string]bool, len(entries))
	}
	// The hub's lock keeps the quota stable throughout this batch. Counting
	// every shared directory for every new watch would be quadratic.
	remaining := MaxWatches - h.watchedLocked()
	complete := true
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if w.admins[path] {
			continue
		}
		// Keep picking up shared watches after exhausting the budget.
		if !complete && remaining <= 0 && !h.sharedLocked(path) {
			continue
		}
		if !h.addWtDirLocked(w, path, &remaining) {
			complete = false
			continue
		}
		w.admins[path] = true
	}
	if complete {
		w.scanned = version
	}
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
	attachList := func() bool {
		info, err := os.Stat(want)
		return err == nil && info.IsDir() && h.setWtDirLocked(w, want)
	}
	if attachList() || w.dir == w.common {
		return
	}
	if h.setWtDirLocked(w, w.common) {
		// Creation between the first Stat and watching the parent produced
		// no event. Once the parent is watched, a second check closes the gap.
		attachList()
	}
}

func (h *Hub) setWtDirLocked(w *wtWatch, dir string) bool {
	if w.dir == dir {
		return true
	}
	if dir != "" {
		remaining := MaxWatches - h.watchedLocked()
		if w.dir != "" && !h.sharedLocked(w.dir) {
			remaining++
		}
		if !h.addWtDirLocked(w, dir, &remaining) {
			return false
		}
	}
	if w.dir != "" {
		h.dropWtDirLocked(w.dir)
	}
	w.dir = dir
	w.entries++
	return true
}

func (h *Hub) dropWtDirLocked(dir string) {
	delete(h.wtDirs, dir)
	if !h.sharedLocked(dir) {
		_ = h.fs.Remove(dir) // fails harmlessly for directories already gone
	}
}

func (h *Hub) addWtDirLocked(w *wtWatch, dir string, remaining *int) bool {
	if !h.sharedLocked(dir) && h.wtDirs[dir] == nil {
		if *remaining <= 0 {
			log.Printf("watch %s: 目录监听数量已达上限", dir)
			return false
		}
		if err := h.fs.Add(dir); err != nil {
			if !errors.Is(err, fsnotify.ErrClosed) && !errors.Is(err, os.ErrNotExist) {
				log.Printf("watch %s: %v", dir, err)
			}
			return false
		}
		(*remaining)--
	}
	h.wtDirs[dir] = w
	return true
}

// sharedLocked reports whether any owner besides WatchWorktrees watches dir.
func (h *Hub) sharedLocked(dir string) bool {
	d := h.fileDirs[dir]
	return h.dirs[dir] != nil || h.gitDirs[dir] != nil || d != nil && d.info != nil
}

func (h *Hub) unownWtLocked(dir string, toRemove *[]string) {
	delete(h.wtDirs, dir)
	if !h.sharedLocked(dir) {
		*toRemove = append(*toRemove, dir)
	}
}

func (h *Hub) detachWtLocked(w *wtWatch, toRemove *[]string) {
	if w.dir != "" {
		h.unownWtLocked(w.dir, toRemove)
		w.dir = ""
	}
	for path := range w.admins {
		h.unownWtLocked(path, toRemove)
	}
	w.admins = nil
	w.entries++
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
		} else if dir == w.dir && ev.Op != fsnotify.Chmod {
			w.entries++
			h.worktreesChangedLocked(w)
		} else if ev.Op != fsnotify.Chmod {
			// An active Git watch already relists on HEAD via OnGit.
			// It does not report moves or changes to the common directory.
			if base == "gitdir" || base == "commondir" || base == "HEAD" && (h.gitDirs[dir] == nil || h.OnGit == nil) {
				h.worktreesChangedLocked(w)
			}
		}
	}
	// The list directory (or common dir) itself went away (e.g. prune of the
	// last worktree, or delete/recreate). Clear w.dir immediately so
	// reattachWorktrees always re-registers the new inode with h.fs.Add.
	if w := h.wtDirs[ev.Name]; w != nil && (ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename)) {
		if ev.Name == w.dir {
			h.detachWtLocked(w, toRemove)
			reattach = append(reattach, w)
		} else {
			h.unownWtLocked(ev.Name, toRemove)
			delete(w.admins, ev.Name)
			w.entries++
		}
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
	w.timer = h.afterLocked(GitDebounce, func() {
		h.mu.Lock()
		w.timer = nil
		active := !h.closed && h.wt[w.common] == w
		recheck := w.dir == ""
		h.mu.Unlock()
		if !active {
			return
		}
		if recheck {
			h.reattachWorktrees([]*wtWatch{w})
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
		h.broadcastWorktreesLocked(w.common)
	})
}

// NotifyWorktrees pushes {type: "worktrees", root: common} to every
// subscription, for a change the owner found without a file event (its own
// resync, or activity it re-read).
func (h *Hub) NotifyWorktrees(common string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.broadcastWorktreesLocked(common)
	}
}

func (h *Hub) broadcastWorktreesLocked(common string) {
	for s := range h.subs {
		s.sendLocked(Event{Type: "worktrees", Root: common})
	}
}
