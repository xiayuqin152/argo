package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	pathutil "loom/internal/paths"
)

// ProjectRootWorkspacePlan is one focus selection that loses the removed root.
// Focus is the selection after removal; Workspace.Updated does not change for a
// Project membership edit.
type ProjectRootWorkspacePlan struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Focus []string `json:"focus"`
}

// ProjectRootTaskRef names one Workspace in which an affected task worktree is
// visible. A task with other repositories keeps those other roots.
type ProjectRootTaskRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ProjectRootTaskPlan is a task worktree inside the removed root or derived
// from it. Retained marks a nested/linked worktree that remains visible through
// another registration. Path is physical on this host; Context is the existing
// UI identity, never a record to delete.
type ProjectRootTaskPlan struct {
	Name       string               `json:"name"`
	Path       string               `json:"path"`
	Context    string               `json:"context"`
	Retained   bool                 `json:"retained,omitempty"`
	Workspaces []ProjectRootTaskRef `json:"workspaces"`
}

type projectRootFocusRevision struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Focus []string `json:"focus"`
}

type projectRootRevision struct {
	Name       string                     `json:"name"`
	Path       string                     `json:"path"`
	Roots      []Root                     `json:"roots"`
	Workspaces []projectRootFocusRevision `json:"workspaces"`
	Plan       ProjectRootRemovalPlan     `json:"plan"`
}

// ProjectRootRemovalPlan describes registration changes only. Revision is an
// in-memory fingerprint carried by the server's plan token; it is not a new
// persisted workspaces field.
type ProjectRootRemovalPlan struct {
	ProjectID       string                     `json:"projectId"`
	Path            string                     `json:"path"`
	Context         string                     `json:"context"`
	DefaultPath     string                     `json:"defaultPath"`
	NextDefaultPath string                     `json:"nextDefaultPath"`
	Workspaces      []ProjectRootWorkspacePlan `json:"workspaces"`
	Tasks           []ProjectRootTaskPlan      `json:"tasks"`
	Revision        string                     `json:"-"`
}

// ProjectRootWritersError refuses to hide a directory or one of its affected
// task worktrees while an Agent, task or terminal can still write there.
type ProjectRootWritersError struct {
	Writers []string
}

func (e *ProjectRootWritersError) Error() string {
	return fmt.Sprintf("目录及其任务 worktree 仍有活跃写入者：%s；请先结束对应终端、Agent 或任务", strings.Join(e.Writers, "、"))
}

func (e *ProjectRootWritersError) Unwrap() error { return ErrConflict }

func projectRootAt(p Project, path string) (int, error) {
	if !filepath.IsAbs(path) {
		return -1, fmt.Errorf("%w：目录必须是绝对路径：%s", ErrInvalid, path)
	}
	if saved, ok := savedRoot(p.Roots, path); ok {
		return slices.IndexFunc(p.Roots, func(root Root) bool { return root.Path == saved }), nil
	}

	canonical := pathutil.Canonical(path)
	match := -1
	for i, root := range p.Roots {
		if pathutil.Canonical(root.Path) != canonical {
			continue
		}
		if match >= 0 {
			return -1, fmt.Errorf("%w：路径匹配多个登记目录，请指定登记路径：%s", ErrInvalid, path)
		}
		match = i
	}
	if match >= 0 {
		return match, nil
	}
	return -1, fmt.Errorf("%w：目录未登记在项目中：%s", ErrInvalid, path)
}

func rootRemovalPathWithin(path, root string) bool {
	path, root = pathutil.Canonical(path), pathutil.Canonical(root)
	return path == root || root == string(filepath.Separator) || strings.HasPrefix(path, root+string(filepath.Separator))
}

// projectRootRemovalPlan computes from one Store snapshot. Only the selected
// saved root and linked worktrees derived from it are unregistered. A nested
// root registered separately stays, but is listed as retained when it is inside
// the selected directory. Scan roots and historical task metadata stay as they
// are.
func projectRootRemovalPlan(f file, p Project, index int) (ProjectRootRemovalPlan, error) {
	selected := p.Roots[index]
	kept := make([]Root, 0, len(p.Roots)-1)
	kept = append(kept, p.Roots[:index]...)
	kept = append(kept, p.Roots[index+1:]...)
	plan := ProjectRootRemovalPlan{
		ProjectID: p.ID, Path: selected.Path, Context: "root:" + selected.Path,
		DefaultPath: p.Path, NextDefaultPath: p.Path,
		Workspaces: []ProjectRootWorkspacePlan{}, Tasks: []ProjectRootTaskPlan{},
	}
	if filepath.Clean(p.Path) == filepath.Clean(selected.Path) {
		plan.NextDefaultPath = ""
		if len(kept) > 0 {
			// The first remaining saved root is explicit in the plan the user or
			// CLI confirms; Path never stays pointed at an unregistered root.
			plan.NextDefaultPath = kept[0].Path
		}
	}

	tasks := map[string]int{}
	for _, saved := range f.Workspaces {
		if saved.ProjectID != p.ID {
			continue
		}
		focus := make([]string, 0, len(saved.Focus))
		removed := false
		for _, focused := range saved.Focus {
			if filepath.Clean(focused) == filepath.Clean(selected.Path) {
				removed = true
				continue
			}
			focus = append(focus, focused)
		}
		if removed {
			plan.Workspaces = append(plan.Workspaces, ProjectRootWorkspacePlan{ID: saved.ID, Name: saved.Name, Focus: focus})
		}

		view, err := f.workspace(saved)
		if err != nil {
			return ProjectRootRemovalPlan{}, err
		}
		affected := map[string]bool{} // canonical task path -> retained by another registration
		for _, root := range view.Roots {
			derived := pathutil.SameDir(root.Path, selected.Path) || root.Linked != "" && pathutil.SameDir(root.Linked, selected.Path)
			contained := rootRemovalPathWithin(root.Path, selected.Path)
			if !derived && !contained {
				continue
			}
			key := pathutil.Canonical(root.Path)
			if derived {
				affected[key] = false
			} else if _, ok := affected[key]; !ok {
				affected[key] = true
			}
		}
		for _, task := range view.Tasks() {
			for _, path := range task.Roots {
				retained, ok := affected[pathutil.Canonical(path)]
				if !ok {
					continue
				}
				key := task.Name + "\x00" + pathutil.Canonical(path)
				i, ok := tasks[key]
				if !ok {
					i = len(plan.Tasks)
					tasks[key] = i
					plan.Tasks = append(plan.Tasks, ProjectRootTaskPlan{Name: task.Name, Path: path, Context: "task:" + task.Name, Retained: retained, Workspaces: []ProjectRootTaskRef{}})
				} else if !retained {
					plan.Tasks[i].Retained = false
				}
				plan.Tasks[i].Workspaces = append(plan.Tasks[i].Workspaces, ProjectRootTaskRef{ID: saved.ID, Name: saved.Name})
			}
		}
	}
	// Membership, default, every focus selection, tasks and display names are
	// part of the confirmation: a concurrent edit requires a fresh review.
	registration := projectRootRevision{Name: p.Name, Path: p.Path, Roots: p.Roots, Plan: plan}
	for _, saved := range f.Workspaces {
		if saved.ProjectID == p.ID {
			registration.Workspaces = append(registration.Workspaces, projectRootFocusRevision{ID: saved.ID, Name: saved.Name, Focus: saved.Focus})
		}
	}
	b, _ := json.Marshal(registration)
	sum := sha256.Sum256(b)
	plan.Revision = hex.EncodeToString(sum[:])
	return plan, nil
}

// ProjectRootRemovalPlan returns the registration impact of removing path from
// a Project on this host. It neither writes the Store nor touches the directory.
func (s *Store) ProjectRootRemovalPlan(id, path string) (ProjectRootRemovalPlan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read(workspaceQuery)
	if err != nil {
		return ProjectRootRemovalPlan{}, err
	}
	for _, p := range f.Projects {
		if p.ID != id {
			continue
		}
		index, err := projectRootAt(p, path)
		if err != nil {
			return ProjectRootRemovalPlan{}, err
		}
		return projectRootRemovalPlan(f, p, index)
	}
	return ProjectRootRemovalPlan{}, ErrNotFound
}

func rootRemovalWriterPaths(plan ProjectRootRemovalPlan) []string {
	paths := []string{plan.Path}
	for _, task := range plan.Tasks {
		paths = append(paths, task.Path)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, path := range paths {
		key := pathutil.Canonical(path)
		if !seen[key] {
			seen[key] = true
			out = append(out, path)
		}
	}
	return out
}

// RemoveProjectRoot atomically unregisters one Project root, selects the
// planned remaining default and narrows every Workspace focus in the same
// workspaces.json replacement. revision must be the plan the caller reviewed.
// Physical directories, Git, task/session history and other Projects are not
// modified. WritersIn is checked again at the commit point and fails closed.
func (s *Store) RemoveProjectRoot(id, path, revision string) (Project, error) {
	if revision == "" {
		return Project{}, fmt.Errorf("%w：解除登记前必须读取影响计划", ErrInvalid)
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
		index, err := projectRootAt(*p, path)
		if err != nil {
			return Project{}, err
		}
		plan, err := projectRootRemovalPlan(f, *p, index)
		if err != nil {
			return Project{}, err
		}
		if plan.Revision != revision {
			return Project{}, fmt.Errorf("%w：项目目录、默认目录、关注集合或任务 worktree 在确认后发生变化，请重新读取影响计划", ErrConflict)
		}
		var writers []string
		seen := map[string]bool{}
		for _, affected := range rootRemovalWriterPaths(plan) {
			if WritersIn == nil {
				continue
			}
			names, err := WritersIn(affected)
			if err != nil {
				return Project{}, fmt.Errorf("读取目录活跃写入者失败，未解除登记：%w", err)
			}
			for _, name := range names {
				if name != "" && !seen[name] {
					seen[name] = true
					writers = append(writers, name)
				}
			}
		}
		if len(writers) > 0 {
			return Project{}, &ProjectRootWritersError{Writers: writers}
		}

		selected := p.Roots[index]
		kept := make([]Root, 0, len(p.Roots)-1)
		kept = append(kept, p.Roots[:index]...)
		kept = append(kept, p.Roots[index+1:]...)
		p.Roots = kept
		p.Path = plan.NextDefaultPath
		refreshRootMetadata(p.Roots)
		for j := range f.Workspaces {
			w := &f.Workspaces[j]
			if w.ProjectID != p.ID || len(w.Focus) == 0 {
				continue
			}
			focus := make([]string, 0, len(w.Focus))
			for _, focused := range w.Focus {
				if filepath.Clean(focused) != filepath.Clean(selected.Path) {
					focus = append(focus, focused)
				}
			}
			w.Focus = focus
		}
		if err := s.write(f); err != nil {
			return Project{}, err
		}
		return *p, nil
	}
	return Project{}, ErrNotFound
}
