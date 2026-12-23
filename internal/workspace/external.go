package workspace

import (
	"fmt"
	"os"
	"path/filepath"

	pathutil "loom/internal/paths"
)

// External worktrees (2026-11-10). A Project may name scan roots: directories
// the user explicitly added that Argo may read to discover Git worktrees of
// repositories the Project does not contain. Discovery never runs on its own:
// only the listed roots are read, and only for their worktrees.
//
// ExternalWorktrees records what the user selected there. Shown entries appear
// in the Project's workspace views (as view-only roots); Adopted entries are
// also never deleted by Argo — neither by the worktree cleanup nor by task
// cleanup. Everything discovered but not recorded stays hidden.
const (
	ExternalHidden  = "hidden"
	ExternalShown   = "shown"
	ExternalAdopted = "adopted"

	// MaxScanRoots bounds one Project's explicitly added scan roots.
	MaxScanRoots = 20
	// MaxExternalWorktrees bounds the saved selections of one Project.
	MaxExternalWorktrees = 500
)

// ExternalWorktree is one worktree the user selected from the Project's scan
// roots. Adopted ones are protected from every Argo deletion path; the
// checkout itself is never written by these records.
type ExternalWorktree struct {
	Path    string `json:"path"`
	Adopted bool   `json:"adopted,omitempty"`
}

// AdoptedWorktreePaths returns every Project's adopted worktrees. Adoption
// protects the physical checkout from cleanup in any Project and from tasks.
// An unreadable Store is an error, never an empty protection set.
func (s *Store) AdoptedWorktreePaths() (map[string]bool, error) {
	projects, err := s.Projects()
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for _, p := range projects {
		for _, ext := range p.ExternalWorktrees {
			if ext.Adopted {
				paths[pathutil.Canonical(ext.Path)] = true
			}
		}
	}
	return paths, nil
}

// AddScanRoots appends explicitly selected scan-root directories in one write.
// It never scans children; it only checks that every path is an existing
// absolute directory. Existing roots keep their saved spelling.
func (s *Store) AddScanRoots(id string, paths []string) (Project, error) {
	if len(paths) == 0 {
		return Project{}, fmt.Errorf("%w：没有选择扫描根", ErrInvalid)
	}
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return Project{}, err
	}
	defer unlock()
	for i := range f.Projects {
		p := &f.Projects[i]
		if p.ID != id {
			continue
		}
		byReal := map[string]bool{}
		for _, previous := range p.ScanRoots {
			byReal[pathutil.Canonical(previous)] = true
		}
		added := false
		for _, path := range paths {
			if !filepath.IsAbs(path) {
				return Project{}, fmt.Errorf("%w：扫描根必须是绝对路径：%s", ErrInvalid, path)
			}
			path = filepath.Clean(path)
			st, err := os.Stat(path)
			if err != nil {
				return Project{}, fmt.Errorf("%w：扫描根不可用：%s（%v）", ErrInvalid, path, err)
			}
			if !st.IsDir() {
				return Project{}, fmt.Errorf("%w：扫描根不是文件夹：%s", ErrInvalid, path)
			}
			canonical := pathutil.Canonical(path)
			if byReal[canonical] {
				continue
			}
			if len(p.ScanRoots) >= MaxScanRoots {
				return Project{}, fmt.Errorf("%w：扫描根最多 %d 个", ErrInvalid, MaxScanRoots)
			}
			p.ScanRoots = append(p.ScanRoots, path)
			byReal[canonical] = true
			added = true
		}
		if !added {
			return p.withRootMetadata(), nil
		}
		if err := s.write(f); err != nil {
			return Project{}, err
		}
		return p.withRootMetadata(), nil
	}
	return Project{}, ErrNotFound
}

// RemoveScanRoot forgets one explicitly added scan root. Worktrees the user
// already showed or adopted stay recorded: they were selected on their own and
// do not lose their visibility or protection with the root. Removing an
// unknown root changes nothing.
func (s *Store) RemoveScanRoot(id, path string) (Project, error) {
	if !filepath.IsAbs(path) {
		return Project{}, fmt.Errorf("%w：扫描根必须是绝对路径", ErrInvalid)
	}
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return Project{}, err
	}
	defer unlock()
	for i := range f.Projects {
		p := &f.Projects[i]
		if p.ID != id {
			continue
		}
		kept := p.ScanRoots[:0]
		removed := false
		for _, root := range p.ScanRoots {
			if pathutil.SameDir(root, path) {
				removed = true
				continue
			}
			kept = append(kept, root)
		}
		if !removed {
			return p.withRootMetadata(), nil
		}
		p.ScanRoots = kept
		if err := s.write(f); err != nil {
			return Project{}, err
		}
		return p.withRootMetadata(), nil
	}
	return Project{}, ErrNotFound
}

// SetExternalWorktree records the user's choice for one external worktree:
// hidden (forget it), shown (visible in Argo) or adopted (visible and never
// deleted by Argo). The caller validates that path really is a worktree the
// user may select; the Store only keeps the record.
func (s *Store) SetExternalWorktree(id, path, state string) (Project, error) {
	if state != ExternalHidden && state != ExternalShown && state != ExternalAdopted {
		return Project{}, fmt.Errorf("%w：未知的外部工作树状态 %q", ErrInvalid, state)
	}
	if !filepath.IsAbs(path) {
		return Project{}, fmt.Errorf("%w：工作树路径必须是绝对路径", ErrInvalid)
	}
	path = filepath.Clean(path)
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return Project{}, err
	}
	defer unlock()
	for i := range f.Projects {
		p := &f.Projects[i]
		if p.ID != id {
			continue
		}
		kept := make([]ExternalWorktree, 0, len(p.ExternalWorktrees)+1)
		dirty := false
		found := false
		for _, ext := range p.ExternalWorktrees {
			if !pathutil.SameDir(ext.Path, path) {
				kept = append(kept, ext)
				continue
			}
			found = true
			if state == ExternalHidden {
				dirty = true
				continue
			}
			adopted := state == ExternalAdopted
			if ext.Path != path || ext.Adopted != adopted {
				dirty = true
			}
			kept = append(kept, ExternalWorktree{Path: path, Adopted: adopted})
		}
		if state != ExternalHidden && !found {
			if len(kept) >= MaxExternalWorktrees {
				return Project{}, fmt.Errorf("%w：外部工作树最多记录 %d 个", ErrInvalid, MaxExternalWorktrees)
			}
			kept = append(kept, ExternalWorktree{Path: path, Adopted: state == ExternalAdopted})
			dirty = true
		}
		if !dirty {
			return p.withRootMetadata(), nil
		}
		p.ExternalWorktrees = kept
		if err := s.write(f); err != nil {
			return Project{}, err
		}
		return p.withRootMetadata(), nil
	}
	return Project{}, ErrNotFound
}
