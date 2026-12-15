package workspace

import (
	"fmt"
	"path/filepath"
	"time"
)

// Project owns the only stored directory membership. Path is a member's saved
// identity used as the default cwd; changing it retains every existing root.
type Project struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Path        string   `json:"path"`
	Roots       []Root   `json:"roots"`
	HiddenTasks []string `json:"hiddenTasks,omitempty"`
	// TaskRequirements is what each task was made for (FT39-01), by task
	// name; only what the user typed, nothing fetched.
	TaskRequirements map[string]Requirement `json:"taskRequirements,omitempty"`
	// TaskNonces is the nonce of the create request that made each task
	// (BG251-01): a page reloaded while waiting claims a task only by it.
	TaskNonces map[string]string `json:"taskNonces,omitempty"`
	// ScanRoots are directories the user explicitly added for external
	// worktree discovery (2026-11-10). Only these are read; no directory is
	// scanned implicitly.
	ScanRoots []string `json:"scanRoots,omitempty"`
	// ExternalWorktrees are worktrees discovered under ScanRoots that the user
	// showed or adopted. Adopted ones are never deleted by Argo.
	ExternalWorktrees []ExternalWorktree `json:"externalWorktrees,omitempty"`
}

// withRootMetadata prepares a private project for display. Metadata from
// disk must not leak into an unrelated edit of the saved records.
func (p Project) withRootMetadata() Project {
	return p.withVerifiedRepos(labelRoots(p.Roots, nil))
}

// Both worktree management and linked sync use these roots as repository
// sources. Without a matching Git registration, only the directory was selected.
func (p Project) withVerifiedRepos(unresolved []int) Project {
	admins := worktreeAdmins{}
	for _, i := range unresolved {
		r := p.Roots[i]
		if !r.missing() || !admins.registeredMissing(r) {
			p.Roots[i] = r.asFolder()
		}
	}
	return p
}

func (s *Store) GetProject(id string) (Project, error) {
	return s.getProject(id, false)
}

// GetProjectReadOnly supplies display metadata without changing saved state.
func (s *Store) GetProjectReadOnly(id string) (Project, error) {
	return s.getProject(id, true)
}

func (s *Store) getProject(id string, readOnly bool) (Project, error) {
	find := func(f file) (Project, bool) {
		for _, p := range f.Projects {
			if p.ID == id {
				return cloneProject(p), true
			}
		}
		return Project{}, false
	}

	var pc Project
	var found bool
	s.mu.RLock()
	if f, ok := s.wsCacheHitRLocked(); ok {
		tgOK := !readOnly
		if readOnly {
			_, tgOK = s.tgCacheHitRLocked()
		}
		if tgOK {
			pc, found = find(f)
			s.mu.RUnlock()
			goto materialize
		}
	}
	s.mu.RUnlock()

	s.mu.Lock()
	{
		f, present, err := s.loadWorkspaces(workspaceQueryMode(readOnly))
		if err != nil {
			s.mu.Unlock()
			return Project{}, err
		}
		if !present {
			s.mu.Unlock()
			return Project{}, ErrNotFound
		}
		if readOnly {
			if _, err := s.loadTaskGroups(workspaceReadOnly); err != nil {
				s.mu.Unlock()
				return Project{}, err
			}
		}
		pc, found = find(f)
	}
	s.mu.Unlock()

materialize:
	if !found {
		return Project{}, ErrNotFound
	}
	if !readOnly {
		pc = pc.withRootMetadata()
	}
	return pc, nil
}

func (s *Store) Projects() ([]Project, error) {
	cloneAll := func(f file) []Project {
		out := make([]Project, len(f.Projects))
		for i, p := range f.Projects {
			out[i] = cloneProject(p)
		}
		return out
	}

	var out []Project
	s.mu.RLock()
	if f, ok := s.wsCacheHitRLocked(); ok {
		out = cloneAll(f)
		s.mu.RUnlock()
		goto label
	}
	s.mu.RUnlock()

	s.mu.Lock()
	{
		f, present, err := s.loadWorkspaces(workspaceQuery)
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
		if !present {
			s.mu.Unlock()
			return []Project{}, nil
		}
		out = cloneAll(f)
	}
	s.mu.Unlock()

label:
	for i := range out {
		out[i] = out[i].withRootMetadata()
	}
	return out, nil
}

// CreateProject commits the project and default workspace in one replacement.
func (s *Store) CreateProject(name, path string) (Project, Workspace, error) {
	created, err := s.CreateProjects(name, []string{path}, false)
	if err != nil {
		return Project{}, Workspace{}, err
	}
	return created[0].Project, created[0].Workspace, nil
}

type CreatedProject struct {
	Project   Project   `json:"project"`
	Workspace Workspace `json:"workspace"`
}

// CreateProjects registers an explicitly selected batch in one replacement.
// Separate projects use each directory's name; a grouped project uses name.
// Like AddProjectRoots this validates only the selected paths, never children.
func (s *Store) CreateProjects(name string, paths []string, separate bool) ([]CreatedProject, error) {
	if len(paths) == 0 || len(paths) > 1000 {
		return nil, fmt.Errorf("%w：请选择 1–1000 个目录", ErrInvalid)
	}
	if !separate {
		clean, err := CleanName("项目", name)
		if err != nil {
			return nil, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
		name = clean
	}
	roots, err := ManualRoots(paths, nil)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return nil, err
	}
	defer unlock()
	groups := [][]Root{roots}
	if separate {
		groups = nil
		for _, root := range roots {
			groups = append(groups, []Root{root})
		}
	}
	created := make([]CreatedProject, 0, len(groups))
	for _, group := range groups {
		projectName := name
		if separate {
			projectName, err = CleanName("项目", filepath.Base(group[0].Path))
			if err != nil {
				return nil, fmt.Errorf("%w：%v", ErrInvalid, err)
			}
		}
		p := Project{ID: newID(), Name: projectName, Path: group[0].Path, Roots: group}
		w := Workspace{ID: newID(), ProjectID: p.ID, Name: "default", Updated: time.Now().UTC()}
		f.Projects = append(f.Projects, p)
		f.Workspaces = append(f.Workspaces, w)
		view := workspaceFromProject(w, p, nil, cloneProject(p).viewRoots(f.linked, nil))
		created = append(created, CreatedProject{Project: p, Workspace: view})
	}
	if err := s.write(f); err != nil {
		return nil, err
	}
	return created, nil
}

func (s *Store) UpdateProject(id string, name, path *string) (Project, error) {
	if name != nil {
		clean, err := CleanName("项目", *name)
		if err != nil {
			return Project{}, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
		name = &clean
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
		if name != nil {
			p.Name = *name
		}
		if path != nil {
			selected, ok := savedRoot(p.Roots, *path)
			if !ok {
				return Project{}, fmt.Errorf("%w：默认目录必须先加入项目", ErrInvalid)
			}
			p.Path = selected
		}
		if err := s.write(f); err != nil {
			return Project{}, err
		}
		return p.withRootMetadata(), nil
	}
	return Project{}, ErrNotFound
}

// DeleteProject only removes an empty group; its directories stay untouched.
func (s *Store) DeleteProject(id string) error {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return err
	}
	defer unlock()
	for i, p := range f.Projects {
		if p.ID != id {
			continue
		}
		for _, ws := range f.Workspaces {
			if ws.ProjectID == id {
				return fmt.Errorf("%w：请先删除项目中的工作区", ErrConflict)
			}
		}
		f.Projects = append(f.Projects[:i], f.Projects[i+1:]...)
		detachProject(f.Groups, id)
		f.PinnedProjects = unpinID(f.PinnedProjects, id)
		return s.write(f)
	}
	return ErrNotFound
}
