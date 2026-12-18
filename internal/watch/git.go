package watch

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/gitx"
)

func (h *Hub) startGitRefreshLocked(r *root) (string, chan struct{}) {
	doneCh := make(chan struct{})
	r.gitRefreshing = true
	r.gitRefreshPending = false
	r.gitRefreshDone = doneCh
	return r.gitDir, doneCh
}

func (h *Hub) finishGitRefreshLocked(r *root, doneCh chan struct{}) {
	r.gitRefreshing = false
	r.gitRefreshPending = false
	if r.gitRefreshDone == doneCh {
		r.gitRefreshDone = nil
	}
	close(doneCh)
}

func (h *Hub) runGitRefreshLoop(r *root, dir string, doneCh chan struct{}) {
	done := false
	defer func() {
		if !done {
			h.mu.Lock()
			h.finishGitRefreshLocked(r, doneCh)
			h.mu.Unlock()
		}
	}()

	vanishedRetries := 0
	for {
		vanished := h.refreshGitWatchesOnce(r, dir)
		h.mu.Lock()
		retryVanished := vanished && vanishedRetries < 3
		if retryVanished {
			vanishedRetries++
		} else {
			vanishedRetries = 0
		}
		if (!r.gitRefreshPending && !retryVanished) || !h.activeLocked(r) || r.gitDir == "" {
			h.finishGitRefreshLocked(r, doneCh)
			done = true
			h.mu.Unlock()
			return
		}
		r.gitRefreshPending = false
		dir = r.gitDir
		h.mu.Unlock()
	}
}

// Watch the current branch's ref as well as HEAD and index. A commit can
// move the ref without rewriting HEAD, including in a linked worktree.
// Calls are serialized per root so concurrent refreshes never overwrite a
// newer HEAD/ref watch set with a stale snapshot.
func (h *Hub) refreshGitWatches(r *root) {
	h.mu.Lock()
	if !h.activeLocked(r) || r.gitDir == "" {
		h.mu.Unlock()
		return
	}
	if r.gitRefreshing {
		r.gitRefreshPending = true
		h.mu.Unlock()
		return
	}
	dir, doneCh := h.startGitRefreshLocked(r)
	h.mu.Unlock()
	h.runGitRefreshLoop(r, dir, doneCh)
}

func (h *Hub) refreshGitWatchesOnce(r *root, dir string) bool {
	want := map[string]bool{dir: true}
	common := dir
	if b, ok := gitx.ReadGitFile(filepath.Join(dir, "commondir")); ok {
		if c, _, ok := gitx.ParseGitPath(dir, b, ""); ok {
			common = gitx.RealPath(c)
			want[common] = true // packed-refs
		}
	}
	var refTargets map[string]map[string]bool
	addTarget := func(parent, child string) {
		if refTargets == nil {
			refTargets = map[string]map[string]bool{}
		}
		m := refTargets[parent]
		if m == nil {
			m = map[string]bool{}
			refTargets[parent] = m
		}
		m[child] = true
	}
	// info/exclude is shared by all checkouts. Watch the parent too so
	// creating or replacing info installs a watch on the new directory.
	info := filepath.Join(common, "info")
	addTarget(common, "info")
	if st, err := os.Lstat(info); err == nil && st.IsDir() {
		want[info] = true
		addTarget(info, "exclude")
	}
	// info/sparse-checkout belongs to each checkout's private gitDir (which
	// equals common for the main checkout). Watch its parent too so creating
	// or replacing info installs a watch on the new directory.
	gitInfo := filepath.Join(dir, "info")
	addTarget(dir, "info")
	if st, err := os.Lstat(gitInfo); err == nil && st.IsDir() {
		want[gitInfo] = true
		addTarget(gitInfo, "sparse-checkout")
	}
	if b, ok := gitx.ReadGitFile(filepath.Join(dir, "HEAD")); ok {
		if ref, ok := strings.CutPrefix(string(b), "ref:"); ok {
			ref = strings.TrimSpace(ref)
			refs := []string{ref}
			// WF-18: a push of this branch to origin moves (or creates) its
			// remote-tracking ref; the unpushed count follows it.
			if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok && branch != "" {
				refs = append(refs, "refs/remotes/origin/"+branch)
			}
			if up := gitx.UpstreamRefPath(common, ref); up != "" {
				refs = append(refs, up)
			}
			for _, ref := range refs {
				refPath := filepath.Clean(filepath.Join(common, filepath.FromSlash(ref)))
				rel, err := filepath.Rel(common, refPath)
				if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					continue
				}
				// The loose ref directory may not exist for a packed or unpushed branch.
				// Walk upward to the nearest existing directory and record the exact
				// child entry name so sibling refs never cross-fire.
				cur := refPath
				for cur != common {
					parent := filepath.Dir(cur)
					if parent == cur {
						break
					}
					child := filepath.Base(cur)
					if info, err := os.Stat(parent); err == nil && info.IsDir() {
						want[parent] = true
						addTarget(parent, child)
						break
					}
					cur = parent
				}
			}
		}
	}
	// Publish directory roles and ref targets before owning watches so any
	// immediately delivered fsnotify events filter against the new map.
	h.mu.Lock()
	if !h.activeLocked(r) {
		h.mu.Unlock()
		return false
	}
	r.commonDir = common
	r.gitRefTargets = refTargets
	h.mu.Unlock()

	h.own(true, dir, r) // HEAD/index take priority over optional loose refs
	vanished := false
	for path := range want {
		if path != dir {
			if !h.own(true, path, r) {
				if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
					vanished = true
				}
			}
		}
	}
	var toRemove []string
	h.mu.Lock()
	if h.activeLocked(r) {
		for path := range r.gitDirs {
			if !want[path] {
				h.unownLocked(true, path, r, &toRemove)
			}
		}
	}
	h.mu.Unlock()
	h.removeWatches(toRemove)
	return vanished
}
