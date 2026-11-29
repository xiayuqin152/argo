package vscode

import (
	"log"
	"path/filepath"
	"sort"
	"strings"

	"loom/internal/workspace"
)

// saved uses only folders bound to this Loom window, and applies the same
// symlink boundary as the file API. No content comes from the notification.
func (h *hub) saved(w *extWindow, path string) {
	idx, _ := h.m.opts.Index.(interface {
		Update(root string, paths []string) error
	})
	if (idx == nil && h.m.opts.OnSaved == nil) || !filepath.IsAbs(path) {
		return
	}
	path = filepath.Clean(path)
	roots := h.allowedRoots(w)
	sort.Slice(roots, func(i, j int) bool { return len(roots[i]) > len(roots[j]) })
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		ws := workspace.Workspace{Roots: []workspace.Root{{Path: root}}}
		if _, err := ws.Resolve(path); err != nil {
			return
		}
		if h.m.opts.OnSaved != nil {
			h.m.opts.OnSaved(path)
		}
		if idx == nil {
			return
		}
		if err := idx.Update(root, []string{path}); err != nil {
			log.Printf("vscode bridge: saved %s: %v", path, err)
		}
		return
	}
}
