package watch

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/gitx"
)

// The subscribed name is stable across a checkout move or symlink retarget.
// Compare directory identities, not mtimes: an edit does not break coverage.
type rootIdentity struct {
	real, git, common      string
	dir, gitDir, commonDir os.FileInfo
	hasGit                 bool
}

func identify(path string) rootIdentity {
	var id rootIdentity
	id.real, _ = filepath.EvalSymlinks(path)
	if id.real == "" {
		return id
	}
	id.dir, _ = os.Stat(id.real)
	id.hasGit, id.git, id.common, _ = gitx.InspectGitRoot(id.real)
	if id.git != "" {
		id.gitDir, _ = os.Stat(id.git)
		id.commonDir = id.gitDir
		if id.common != id.git {
			id.commonDir, _ = os.Stat(id.common)
		}
	}
	return id
}

func (a rootIdentity) same(b rootIdentity) bool {
	return a.real == b.real && os.SameFile(a.dir, b.dir) &&
		a.hasGit == b.hasGit && a.git == b.git && a.common == b.common &&
		(a.git == "" || os.SameFile(a.gitDir, b.gitDir) && os.SameFile(a.commonDir, b.commonDir))
}

// A nested checkout is normally opaque. Git still descends if the parent
// index owns files below it. Query just these boundaries, in one index-only
// batch. An entry for the directory itself is a gitlink, not a child file.
func gitBoundaries(r *root, dirs []string) (map[string]bool, error) {
	args := []string{"ls-files", "--cached", "-z", "--"}
	stop := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		rel, err := filepath.Rel(r.real, dir)
		if err != nil {
			return nil, err
		}
		args = append(args, ":(literal)"+filepath.ToSlash(rel))
		present, _, _, err := gitx.InspectGitRoot(dir)
		stop[dir] = present && err == nil
	}
	env := []string{"GIT_DIR=" + r.gitDir, "GIT_WORK_TREE=" + r.real}
	out, err := gitx.RunEnv(r.ctx, r.real, env, nil, args...)
	if err != nil {
		return nil, err
	}
	for file := range strings.SplitSeq(string(out), "\x00") {
		full := filepath.Join(r.real, filepath.FromSlash(file))
		for p := full; len(p) > len(r.real); p = filepath.Dir(p) {
			if _, boundary := stop[p]; boundary {
				stop[p] = p == full
			}
		}
	}
	return stop, nil
}

func (h *Hub) checkBoundaries(r *root, dirs []string, git bool, rev uint64, deferStale bool) ([]string, bool) {
	var stop map[string]bool
	if git {
		var err error
		stop, err = gitBoundaries(r, dirs)
		if err != nil {
			h.failRoot(r, err)
			return nil, false
		}
	} else {
		stop = make(map[string]bool, len(dirs))
		for _, dir := range dirs {
			stop[dir] = isCheckout(dir)
		}
	}
	var remove []string
	h.mu.Lock()
	if !h.activeLocked(r) {
		h.mu.Unlock()
		return nil, false
	}
	if rev != r.ignoreRev {
		if deferStale {
			h.enqueueDirsLocked(r, dirs...)
			h.enqueueDirsLocked(r, recheckRules)
		}
		h.mu.Unlock()
		return nil, true
	}
	scan := dirs[:0]
	for _, dir := range dirs {
		if !h.dirs[dir][r] {
			continue
		}
		if stop[dir] {
			h.markNestedLocked(r, dir, &remove)
		} else if !git {
			delete(r.nested, dir)
			scan = append(scan, dir)
		} else if wasNested, known := r.nested[dir]; !known || wasNested {
			r.nested[dir] = false
			scan = append(scan, dir)
		}
	}
	h.mu.Unlock()
	h.removeWatches(remove)
	return scan, false
}

// An immediate reopen can beat delivery of a nested .git create or removal.
// Plain folders also need to detect new boundaries. In Git roots check
// just the known boundaries, without walking the working tree again.
func (s *Sub) checkNested(ctx context.Context, path string) {
	h := s.hub
	h.mu.Lock()
	r := s.roots[path]
	if r == nil || !r.caughtUp || !h.activeLocked(r) || !r.coveredLocked() {
		h.mu.Unlock()
		return
	}
	type boundary struct {
		dir    string
		nested bool
	}
	var dirs []boundary
	if r.gitDir != "" {
		for dir := range r.nested {
			dirs = append(dirs, boundary{dir, true})
		}
	} else {
		dirs = make([]boundary, 0, len(r.dirs))
		for dir := range r.dirs {
			if dir != r.real {
				dirs = append(dirs, boundary{dir, r.nested[dir]})
			}
		}
	}
	h.mu.Unlock()
	for _, d := range dirs {
		if ctx.Err() != nil || r.ctx.Err() != nil {
			return
		}
		if isCheckout(d.dir) != d.nested {
			var remove []string
			h.mu.Lock()
			if h.activeLocked(r) {
				r.boundaryChanged = true
				h.bindLocked(path, r.identity, &remove)
			}
			h.mu.Unlock()
			h.removeWatches(remove)
			return
		}
	}
}

func (h *Hub) reusableLocked(r *root, id rootIdentity) bool {
	if r.boundaryChanged || !r.identity.same(id) {
		return false
	}
	select {
	case <-r.ready:
		if r.quotaExhausted {
			// Keep partial coverage at the limit. Once another scope
			// frees watches a new subscriber can restore the whole tree.
			return h.atLimitLocked()
		}
		// A move away and back can lose a watch even on the same inode.
		_, ownsRoot := r.dirs[r.real]
		// An invalid .git entry still has valid plain-folder watches.
		// A later repair changes the identity. Only retry Git itself when
		// the local metadata passed inspection but Git rejected it.
		return ownsRoot && !r.truncated && (id.git == "" || r.gitErr == "")
	default:
		return true
	}
}

// Rebind a single root in place for all live and retained scopes. A fresh
// generation prevents late timers, Git replies or directory jobs from the
// old checkout from acquiring watches on behalf of its replacement.
func (h *Hub) bindLocked(path string, id rootIdentity, remove *[]string) *root {
	old := h.roots[path]
	if old != nil && h.reusableLocked(old, id) {
		return old
	}
	ctx, cancel := context.WithCancel(h.ctx)
	r := &root{
		path: path, identity: id, ctx: ctx, cancel: cancel,
		ignored: map[string]map[string]bool{}, nested: map[string]bool{},
		dirs: map[string]struct{}{}, gitDirs: map[string]struct{}{},
		ready: make(chan struct{}), files: map[string]struct{}{},
	}
	if old != nil {
		r.refs, r.fileSubs = old.refs, old.fileSubs
		for s := range h.subs {
			if s.roots[path] == old {
				s.roots[path] = r
			}
		}
		for _, s := range h.recent {
			if s.roots[path] == old {
				s.roots[path] = r
			}
		}
		h.releaseLocked(old, remove)
	}
	h.roots[path] = r
	rebound := old != nil
	h.goLocked(func() { h.activate(r, rebound) })
	return r
}
