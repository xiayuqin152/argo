package watch

import (
	"os"
	"path/filepath"
	"strings"
)

// Watch the current branch's ref as well as HEAD and index. A commit can
// move the ref without rewriting HEAD, including in a linked worktree.
func (h *Hub) refreshGitWatches(r *root) {
	h.mu.Lock()
	dir := r.gitDir
	h.mu.Unlock()
	if dir == "" {
		return
	}
	want := map[string]bool{dir: true}
	common := dir
	if b, err := os.ReadFile(filepath.Join(dir, "commondir")); err == nil {
		common = strings.TrimSpace(string(b))
		if !filepath.IsAbs(common) {
			common = filepath.Join(dir, common)
		}
		common = filepath.Clean(common)
		want[common] = true // packed-refs
	}
	if b, err := os.ReadFile(filepath.Join(dir, "HEAD")); err == nil {
		if ref, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "ref: "); ok {
			refs := []string{ref}
			// WF-18: a push of this branch to origin moves (or creates) its
			// remote-tracking ref; the unpushed count follows it.
			if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				refs = append(refs, "refs/remotes/origin/"+branch)
			}
			for _, ref := range refs {
				refDir := filepath.Dir(filepath.Join(common, ref))
				// The loose ref directory may not exist for a packed branch.
				for refDir != common {
					if info, err := os.Stat(refDir); err == nil && info.IsDir() {
						want[refDir] = true
						break
					}
					refDir = filepath.Dir(refDir)
				}
			}
		}
	}
	h.own(true, dir, r) // HEAD/index take priority over optional loose refs
	for path := range want {
		if path != dir {
			h.own(true, path, r)
		}
	}
	var toRemove []string
	h.mu.Lock()
	for path := range r.gitDirs {
		if !want[path] {
			h.unownLocked(true, path, r, &toRemove)
		}
	}
	h.mu.Unlock()
	h.removeWatches(toRemove)
}
