package watch

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

type fileDir struct {
	info  os.FileInfo // nil while the watch is lost
	files map[string]map[*fileWatch]bool
}

type fileWatch struct {
	changed func([]string)
	pending map[string]struct{}
}

// WatchFiles watches the direct parents of canonical absolute file names.
// Parents must exist, files need not. The first change starts a 50 ms batch.
// Each callback receives sorted, unique names to reread. Overflow and loss
// of a parent invalidate all affected names. If the parent is gone, subscribe
// again when it exists.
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

// Called under fsMu and mu. Moving an unwatched ancestor can leave a
// perfectly live watch on a different directory with the same old name.
func (h *Hub) attachFileDirLocked(dir string) (*fileDir, error) {
	info, err := os.Lstat(dir)
	d := h.fileDirs[dir]
	if d != nil {
		// A failed probe by a new reader needn't disturb an existing watch.
		if d.info != nil && err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return nil, err
		}
		if os.SameFile(d.info, info) {
			return d, nil
		}
		// Invalidate only the readers that witnessed the gap, before a
		// new registration can join them. Don't share a lost watch.
		h.invalidateFilesLocked(d)
		delete(h.fileDirs, dir)
	}
	shared := h.sharedLocked(dir) || h.wtDirs[dir] != nil
	if d != nil && !shared {
		_ = h.fs.Remove(dir)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &os.PathError{Op: "watch", Path: dir, Err: syscall.ENOTDIR}
	}
	// If a recursive watch got here first, its entire root may have
	// moved without an event on this directory.
	stale := d != nil && d.info != nil
	if d == nil {
		for r := range h.dirs[dir] {
			current := info
			if r.real != dir {
				current, err = os.Stat(r.real)
				if err != nil {
					return nil, err
				}
			}
			if !os.SameFile(r.identity.dir, current) {
				stale = true
				break
			}
		}
	}
	if !shared || stale {
		if shared {
			_ = h.fs.Remove(dir)
		} else if h.atLimitLocked() {
			return nil, fmt.Errorf("watch %s: directory watch limit reached: %w", dir, syscall.ENOSPC)
		}
		if err := h.fs.Add(dir); err != nil {
			if shared {
				h.lostSharedDirLocked(dir, err)
			}
			return nil, fmt.Errorf("watch %s: %w", dir, err)
		}
	}
	if d == nil {
		d = &fileDir{files: make(map[string]map[*fileWatch]bool)}
	}
	d.info = info
	h.fileDirs[dir] = d
	return d, nil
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
			if !h.sharedLocked(dir) && h.wtDirs[dir] == nil {
				_ = h.fs.Remove(dir)
			}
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
