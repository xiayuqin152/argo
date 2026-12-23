package watch

import (
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

type fileDir struct {
	dir     string
	watched string      // directory registered in h.fileWatched (dir, ancestor, or "" if detached)
	next    string      // immediate child of watched on the path to dir ("" when watched == dir)
	info    os.FileInfo // Lstat of watched (nil while lost)
	files   map[string]map[*fileWatch]bool
}

type fileWatch struct {
	changed func([]string)
	pending map[string]struct{}
}

// WatchFiles watches the direct parents of canonical absolute file names.
// Neither files nor their parents need exist yet: while a target parent is
// missing, the hub watches its nearest existing ancestor and steps down once
// the missing directories appear. The first change starts a 50 ms batch.
// Each callback receives sorted, unique names to reread. Overflow and loss
// of a parent invalidate all affected names and reattach automatically when
// the parent returns.
//
// Callbacks are serialized per subscription. Stop cancels pending batches
// and is safe to call repeatedly or from changed. Hub.Close waits for
// callbacks already in progress.
func (h *Hub) WatchFiles(paths []string, changed func([]string)) (stop func(), err error) {
	if changed == nil {
		return nil, errors.New("watch files: missing callback")
	}
	dirs := make(map[string][]string)
	for _, path := range paths {
		path = filepath.Clean(path)
		dir := filepath.Dir(path)
		if !filepath.IsAbs(path) || path == dir {
			return nil, fmt.Errorf("watch files: expected absolute file path, got %q", path)
		}
		dirs[dir] = append(dirs[dir], path)
	}

	h.fsMu.Lock()
	defer h.fsMu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errClosed
	}
	if len(dirs) == 0 {
		return func() {}, nil
	}
	if err := h.ensureFSLocked(); err != nil {
		return nil, err
	}
	s := &fileWatch{changed: changed, pending: make(map[string]struct{})}
	for dir, names := range dirs {
		d, err := h.attachFileDirLocked(dir)
		if err != nil {
			h.dropFilesLocked(s, dirs)
			return nil, err
		}
		for _, name := range names {
			if d.files[name] == nil {
				d.files[name] = make(map[*fileWatch]bool)
			}
			d.files[name][s] = true
		}
	}
	return func() {
		h.fsMu.Lock()
		defer h.fsMu.Unlock()
		h.mu.Lock()
		defer h.mu.Unlock()
		h.dropFilesLocked(s, dirs)
		dirs = nil
	}, nil
}

func (h *Hub) fileWatchLiveLocked(dir string) bool {
	for d := range h.fileWatched[dir] {
		if d.info != nil {
			return true
		}
	}
	return false
}

// probeFileWatchTarget walks upward from dir to the nearest existing directory.
// When dir itself exists and is a directory, wdir == dir and next == "".
// Otherwise wdir is the deepest existing ancestor and next is its immediate
// child on the path to dir.
func probeFileWatchTarget(dir string) (wdir, next string, info os.FileInfo, err error) {
	cur := dir
	for {
		info, err = os.Lstat(cur)
		if err == nil {
			if !info.IsDir() {
				return "", "", nil, &os.PathError{Op: "watch", Path: cur, Err: syscall.ENOTDIR}
			}
			return cur, next, info, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", "", nil, err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", nil, err
		}
		next = cur
		cur = parent
	}
}

// Called under fsMu and mu. Moving an unwatched ancestor can leave a
// perfectly live watch on a different directory with the same old name.
func (h *Hub) attachFileDirLocked(dir string) (*fileDir, error) {
	wdir, next, info, err := probeFileWatchTarget(dir)
	d := h.fileDirs[dir]
	if err != nil {
		if d != nil {
			// A failed probe by a new reader needn't disturb an existing live watch.
			if d.info != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				return nil, err
			}
			if d.watched == dir {
				h.invalidateFilesLocked(d)
			}
			h.detachFileDirLocked(d)
			delete(h.fileDirs, dir)
		}
		return nil, err
	}
	if d != nil && d.info != nil && d.watched == wdir && d.next == next && os.SameFile(d.info, info) {
		return d, nil
	}
	var wasTarget, wasWaiting, wasLost bool
	var staleDir string
	if d != nil {
		wasTarget = d.watched == dir
		wasWaiting = d.watched != "" && d.watched != dir
		wasLost = d.info == nil
		if d.info != nil && d.watched == wdir && !os.SameFile(d.info, info) {
			staleDir = wdir
		}
		// Invalidate only the readers that witnessed the gap, before a
		// new registration can join them. Don't share a lost watch.
		if wasTarget {
			h.invalidateFilesLocked(d)
		}
		h.detachFileDirLocked(d)
	} else {
		d = &fileDir{dir: dir, files: make(map[string]map[*fileWatch]bool)}
	}
	if err := h.bindFileDirLocked(d, wdir, next, info, staleDir); err != nil {
		delete(h.fileDirs, dir)
		return nil, err
	}
	h.fileDirs[dir] = d
	if (wasWaiting || wasLost && !wasTarget) && d.watched == dir {
		h.notifyExistingFilesLocked(d)
	}
	return d, nil
}

// Called under fsMu and mu when d is lost (d.info == nil) or its watched
// ancestor observed a Create for d.next.
func (h *Hub) reattachFileDirLocked(d *fileDir, staleDir string) error {
	oldWatched := d.watched
	wasLost := d.info == nil
	wdir, next, info, err := probeFileWatchTarget(d.dir)
	if err != nil {
		if wasLost {
			if oldWatched == d.dir {
				h.invalidateFilesLocked(d)
			}
			h.detachFileDirLocked(d)
			delete(h.fileDirs, d.dir)
		}
		return err
	}
	if !wasLost && d.watched == wdir && d.next == next && os.SameFile(d.info, info) {
		return nil
	}
	if !wasLost && d.watched == wdir && !os.SameFile(d.info, info) {
		staleDir = wdir
	}
	h.detachFileDirLocked(d)
	if err := h.bindFileDirLocked(d, wdir, next, info, staleDir); err != nil {
		h.invalidateFilesLocked(d)
		delete(h.fileDirs, d.dir)
		return err
	}
	if wasLost && oldWatched == d.dir {
		h.invalidateFilesLocked(d)
	} else if oldWatched != d.dir && d.watched == d.dir {
		h.notifyExistingFilesLocked(d)
	}
	return nil
}

func (h *Hub) reattachFileDirs(list []*fileDir) {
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
	for _, d := range list {
		if h.fileDirs[d.dir] != d {
			continue
		}
		if err := h.reattachFileDirLocked(d, ""); err != nil && !errors.Is(err, syscall.ENOTDIR) {
			log.Printf("watch: %v", err)
		}
	}
}

// Called under fsMu and mu by own() before sharing a directory in
// h.fileWatched[dir], so a stale watch from an unwatched ancestor move is
// replaced before a recursive tree shares it.
func (h *Hub) verifyFileWatchLocked(dir string) error {
	info, err := os.Lstat(dir)
	ds := slices.Collect(maps.Keys(h.fileWatched[dir]))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return err
		}
		for _, d := range ds {
			if h.fileDirs[d.dir] != d {
				continue
			}
			d.info = nil
			_ = h.reattachFileDirLocked(d, "")
		}
		return err
	}
	if !info.IsDir() {
		for _, d := range ds {
			if h.fileDirs[d.dir] != d {
				continue
			}
			d.info = nil
			_ = h.reattachFileDirLocked(d, "")
		}
		return &os.PathError{Op: "watch", Path: dir, Err: syscall.ENOTDIR}
	}
	staleDir := ""
	needRefresh := false
	for _, d := range ds {
		if d.info == nil {
			needRefresh = true
		} else if !os.SameFile(d.info, info) {
			needRefresh = true
			staleDir = dir
		}
	}
	if !needRefresh {
		return nil
	}
	for _, d := range ds {
		if h.fileDirs[d.dir] == d {
			d.info = nil
		}
	}
	for _, d := range ds {
		if h.fileDirs[d.dir] != d {
			continue
		}
		if err := h.reattachFileDirLocked(d, staleDir); err != nil {
			return err
		}
	}
	return nil
}

// bindFileDirLocked attaches d to wdir and closes the TOCTOU windows where
// wdir is replaced or next appears before the kernel watch is in place.
func (h *Hub) bindFileDirLocked(d *fileDir, wdir, next string, info os.FileInfo, staleDir string) error {
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			var err error
			wdir, next, info, err = probeFileWatchTarget(d.dir)
			if err != nil {
				return err
			}
		}
		forceReplace := staleDir != "" && staleDir == wdir && !h.fileWatchLiveLocked(wdir)
		if err := h.ensureFileWatchDirLocked(wdir, info, forceReplace); err != nil {
			if errors.Is(err, os.ErrNotExist) && attempt < 8 {
				continue
			}
			return err
		}
		staleDir = ""
		d.watched, d.next, d.info = wdir, next, info
		if h.fileWatched[wdir] == nil {
			h.fileWatched[wdir] = make(map[*fileDir]bool)
		}
		h.fileWatched[wdir][d] = true

		// Recheck after installing the watch so a move of wdir or creation of
		// next between Lstat and fs.Add cannot leave the watch stuck.
		if curInfo, err := os.Lstat(wdir); err != nil || !os.SameFile(info, curInfo) {
			if attempt < 8 {
				staleDir = wdir
				h.detachFileDirLocked(d)
				continue
			}
		}
		if next != "" {
			if nextInfo, err := os.Lstat(next); err == nil && nextInfo.IsDir() {
				if attempt < 64 {
					h.detachFileDirLocked(d)
					continue
				}
			}
		}
		return nil
	}
}

func (h *Hub) ensureFileWatchDirLocked(wdir string, info os.FileInfo, forceReplace bool) error {
	stale := forceReplace
	var live []*fileDir
	for other := range h.fileWatched[wdir] {
		if other.info == nil {
			continue
		}
		live = append(live, other)
		if !os.SameFile(other.info, info) {
			stale = true
		}
	}
	hasStale := len(h.fileWatched[wdir]) > len(live)
	shared := h.sharedLocked(wdir) || h.wtDirs[wdir] != nil
	// If a recursive watch got here first, its entire root may have
	// moved without an event on this directory.
	if len(live) == 0 && !stale {
		for r := range h.dirs[wdir] {
			current := info
			if r.real != wdir {
				var err error
				current, err = os.Stat(r.real)
				if err != nil {
					return err
				}
			}
			if !os.SameFile(r.identity.dir, current) {
				stale = true
				break
			}
		}
	}
	if !shared || stale {
		if shared || hasStale {
			_ = h.fs.Remove(wdir)
		}
		if !shared && h.atLimitLocked() {
			return fmt.Errorf("watch %s: directory watch limit reached: %w", wdir, syscall.ENOSPC)
		}
		if err := h.fs.Add(wdir); err != nil {
			if shared {
				h.lostSharedDirLocked(wdir, err)
			}
			return fmt.Errorf("watch %s: %w", wdir, err)
		}
		for _, other := range live {
			if !os.SameFile(other.info, info) {
				if other.watched == other.dir {
					h.invalidateFilesLocked(other)
				}
				other.info = info
			}
		}
	}
	return nil
}

func (h *Hub) detachFileDirLocked(d *fileDir) {
	old := d.watched
	if old == "" {
		d.next, d.info = "", nil
		return
	}
	d.watched, d.next, d.info = "", "", nil
	if ds := h.fileWatched[old]; ds != nil {
		delete(ds, d)
		if len(ds) == 0 {
			delete(h.fileWatched, old)
		}
	}
	if !h.sharedLocked(old) && h.wtDirs[old] == nil {
		_ = h.fs.Remove(old)
	}
}

func (h *Hub) notifyExistingFilesLocked(d *fileDir) {
	for path := range d.files {
		if _, err := os.Lstat(path); err == nil {
			h.changedFilesLocked(d, path)
		}
	}
}

// Replacing a stale shared watch failed after Remove. Its other owners
// must drop coverage too, or the next subscriber will reuse a dead watch.
func (h *Hub) lostSharedDirLocked(dir string, err error) {
	var remove []string
	for r := range h.dirs[dir] {
		h.truncateGapLocked(r, err.Error())
	}
	h.removeTreeLocked(dir, nil, &remove)
	for r := range h.gitDirs[dir] {
		h.unownLocked(true, dir, r, &remove)
		h.gitChangedLocked(r)
	}
	if w := h.wtDirs[dir]; w != nil {
		h.detachWtLocked(w, &remove)
		h.worktreesChangedLocked(w)
	}
	for d := range h.fileWatched[dir] {
		if d.watched == d.dir {
			h.invalidateFilesLocked(d)
		}
		d.watched, d.next, d.info = "", "", nil
		delete(h.fileDirs, d.dir)
	}
	delete(h.fileWatched, dir)
	for _, path := range remove {
		if path != dir {
			_ = h.fs.Remove(path)
		}
	}
}

func (h *Hub) dropFilesLocked(s *fileWatch, dirs map[string][]string) {
	h.stopTimerLocked(h.fileTimers[s])
	delete(h.fileTimers, s)
	s.changed, s.pending = nil, nil
	for dir, names := range dirs {
		d := h.fileDirs[dir]
		if d == nil {
			continue
		}
		for _, name := range names {
			delete(d.files[name], s)
			if len(d.files[name]) == 0 {
				delete(d.files, name)
			}
		}
		if len(d.files) == 0 {
			delete(h.fileDirs, dir)
			h.detachFileDirLocked(d)
		}
	}
}

func (h *Hub) invalidateFilesLocked(d *fileDir) {
	for path := range d.files {
		h.changedFilesLocked(d, path)
	}
}

func (h *Hub) changedFilesLocked(d *fileDir, path string) {
	for s := range d.files[path] {
		s.pending[path] = struct{}{}
		if h.fileTimers[s] == nil {
			h.batchFilesLocked(s)
		}
	}
}

func (h *Hub) batchFilesLocked(s *fileWatch) {
	h.fileTimers[s] = h.afterLocked(50*time.Millisecond, func() {
		h.mu.Lock()
		paths := slices.AppendSeq(make([]string, 0, len(s.pending)), maps.Keys(s.pending))
		clear(s.pending)
		h.mu.Unlock()
		slices.Sort(paths)

		// Stop can race with preparation of this batch.
		h.mu.Lock()
		if h.fileTimers[s] == nil {
			h.mu.Unlock()
			return
		}
		changed := s.changed
		h.mu.Unlock()
		changed(paths)

		// While the callback runs, writers add to the next batch.
		h.mu.Lock()
		delete(h.fileTimers, s)
		if !h.closed && len(s.pending) > 0 {
			h.batchFilesLocked(s)
		}
		h.mu.Unlock()
	})
}
