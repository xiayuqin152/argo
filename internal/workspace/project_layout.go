package workspace

import "fmt"

// ProjectGroup is a display-only named collection. Its position in the file's
// Groups slice is the group order; ProjectIDs only references existing Projects.
type ProjectGroup struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	ProjectIDs []string `json:"projectIds"`
	Collapsed  bool     `json:"collapsed,omitempty"`
}

// ProjectLayout is the sidebar's display metadata, never directory membership.
type ProjectLayout struct {
	Groups           []ProjectGroup `json:"groups"`
	PinnedProjects   []string       `json:"pinnedProjects"`
	PinnedWorkspaces []string       `json:"pinnedWorkspaces"`
}

// layoutOf filters stale hand-edited references without rewriting the file.
// The first group claiming a Project wins; a Workspace appears at most once.
func layoutOf(f file) ProjectLayout {
	out := ProjectLayout{
		Groups:           make([]ProjectGroup, 0, len(f.Groups)),
		PinnedProjects:   make([]string, 0, len(f.PinnedProjects)),
		PinnedWorkspaces: make([]string, 0, len(f.PinnedWorkspaces)),
	}
	// Presence means a valid project. The value tracks whether an earlier
	// group has claimed it. Pins are independent of group membership.
	var claimed map[string]bool
	if len(f.Groups) > 0 || len(f.PinnedProjects) > 0 {
		claimed = make(map[string]bool, len(f.Projects))
		for i := range f.Projects {
			claimed[f.Projects[i].ID] = false
		}
	}
	groups := make(map[string]bool, len(f.Groups))
	for _, g := range f.Groups {
		if g.ID == "" || groups[g.ID] {
			continue
		}
		groups[g.ID] = true
		ids := make([]string, 0, len(g.ProjectIDs))
		for _, id := range g.ProjectIDs {
			if used, valid := claimed[id]; valid && !used {
				claimed[id] = true
				ids = append(ids, id)
			}
		}
		g.ProjectIDs = ids
		out.Groups = append(out.Groups, g)
	}
	for _, id := range f.PinnedProjects {
		if _, valid := claimed[id]; valid {
			delete(claimed, id)
			out.PinnedProjects = append(out.PinnedProjects, id)
		}
	}
	if len(f.PinnedWorkspaces) == 0 {
		return out
	}
	workspaces := make(map[string]bool, len(f.Workspaces))
	for i := range f.Workspaces {
		workspaces[f.Workspaces[i].ID] = true
	}
	for _, id := range f.PinnedWorkspaces {
		if workspaces[id] {
			delete(workspaces, id)
			out.PinnedWorkspaces = append(out.PinnedWorkspaces, id)
		}
	}
	return out
}

// ProjectLayout returns display metadata only; Project.Roots and Workspace's
// authorization inputs are neither read nor changed by these operations.
func (s *Store) ProjectLayout() (ProjectLayout, error) {
	f, err := s.projectSnapshot()
	if err != nil {
		return ProjectLayout{}, err
	}
	return layoutOf(f), nil
}

func groupIndex(groups []ProjectGroup, id string) int {
	for i := range groups {
		if groups[i].ID == id {
			return i
		}
	}
	return -1
}

func projectIndex(projects []Project, id string) int {
	for i := range projects {
		if projects[i].ID == id {
			return i
		}
	}
	return -1
}

func workspaceIndex(workspaces []Workspace, id string) int {
	for i := range workspaces {
		if workspaces[i].ID == id {
			return i
		}
	}
	return -1
}

func detachProject(groups []ProjectGroup, projectID string) {
	for i := range groups {
		ids := groups[i].ProjectIDs[:0]
		for _, id := range groups[i].ProjectIDs {
			if id != projectID {
				ids = append(ids, id)
			}
		}
		groups[i].ProjectIDs = ids
	}
}

func unpinID(ids []string, target string) []string {
	if len(ids) == 0 {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != target {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *Store) writeLayout(f file) (ProjectLayout, error) {
	if err := s.write(f); err != nil {
		return ProjectLayout{}, err
	}
	return layoutOf(f), nil
}

// CreateProjectGroup creates a named group and optionally moves one Project
// into it. A Project already in another group moves rather than multiplies.
func (s *Store) CreateProjectGroup(name, projectID string) (ProjectLayout, error) {
	name, err := CleanName("项目组", name)
	if err != nil {
		return ProjectLayout{}, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return ProjectLayout{}, err
	}
	defer unlock()
	if projectID != "" && projectIndex(f.Projects, projectID) < 0 {
		return ProjectLayout{}, ErrNotFound
	}
	detachProject(f.Groups, projectID)
	g := ProjectGroup{ID: newID(), Name: name, ProjectIDs: []string{}}
	if projectID != "" {
		g.ProjectIDs = append(g.ProjectIDs, projectID)
	}
	f.Groups = append(f.Groups, g)
	return s.writeLayout(f)
}

// UpdateProjectGroup renames a group or changes its persisted collapsed state.
func (s *Store) UpdateProjectGroup(id string, name *string, collapsed *bool) (ProjectLayout, error) {
	if name == nil && collapsed == nil {
		return ProjectLayout{}, fmt.Errorf("%w：需要项目组名称或折叠状态", ErrInvalid)
	}
	if name != nil {
		clean, err := CleanName("项目组", *name)
		if err != nil {
			return ProjectLayout{}, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
		name = &clean
	}
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return ProjectLayout{}, err
	}
	defer unlock()
	i := groupIndex(f.Groups, id)
	if i < 0 {
		return ProjectLayout{}, ErrNotFound
	}
	if name != nil {
		f.Groups[i].Name = *name
	}
	if collapsed != nil {
		f.Groups[i].Collapsed = *collapsed
	}
	return s.writeLayout(f)
}

// DeleteProjectGroup dissolves only the display relation. Its Projects remain
// in f.Projects and consequently return to the ungrouped section.
func (s *Store) DeleteProjectGroup(id string) (ProjectLayout, error) {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return ProjectLayout{}, err
	}
	defer unlock()
	i := groupIndex(f.Groups, id)
	if i < 0 {
		return ProjectLayout{}, ErrNotFound
	}
	f.Groups = append(f.Groups[:i], f.Groups[i+1:]...)
	return s.writeLayout(f)
}

// SetProjectGroup moves a Project to a group; an empty groupID ungroups it.
func (s *Store) SetProjectGroup(projectID, groupID string) (ProjectLayout, error) {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return ProjectLayout{}, err
	}
	defer unlock()
	if projectIndex(f.Projects, projectID) < 0 {
		return ProjectLayout{}, ErrNotFound
	}
	i := -1
	if groupID != "" {
		i = groupIndex(f.Groups, groupID)
		if i < 0 {
			return ProjectLayout{}, ErrNotFound
		}
	}
	detachProject(f.Groups, projectID)
	if i >= 0 {
		f.Groups[i].ProjectIDs = append(f.Groups[i].ProjectIDs, projectID)
	}
	return s.writeLayout(f)
}

// ReorderProjectGroups replaces the group order. ids must be exactly the
// current IDs once each so a stale or partial request cannot delete a group.
func (s *Store) ReorderProjectGroups(ids []string) (ProjectLayout, error) {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return ProjectLayout{}, err
	}
	defer unlock()
	if len(ids) != len(f.Groups) {
		return ProjectLayout{}, fmt.Errorf("%w：项目组顺序必须包含全部项目组", ErrInvalid)
	}
	ordered := make([]ProjectGroup, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		i := groupIndex(f.Groups, id)
		if i < 0 || seen[id] {
			return ProjectLayout{}, fmt.Errorf("%w：项目组顺序包含未知或重复项目组", ErrInvalid)
		}
		seen[id] = true
		ordered = append(ordered, f.Groups[i])
	}
	f.Groups = ordered
	return s.writeLayout(f)
}

// SetWorkspacePinned pins/unpins a Workspace and optionally inserts it before
// another pinned Workspace. Repeating a pin with beforeID reorders only the
// Pinned section; the original Project membership and Workspace.Updated stay put.
func (s *Store) SetWorkspacePinned(id string, pinned bool, beforeID string) (ProjectLayout, error) {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return ProjectLayout{}, err
	}
	defer unlock()
	if workspaceIndex(f.Workspaces, id) < 0 {
		return ProjectLayout{}, ErrNotFound
	}
	if id == beforeID && beforeID != "" {
		return ProjectLayout{}, fmt.Errorf("%w：工作区不能排到自身之前", ErrInvalid)
	}
	current := layoutOf(f).PinnedWorkspaces
	if pinned && beforeID != "" {
		found := false
		for _, other := range current {
			if other == beforeID {
				found = true
				break
			}
		}
		if !found {
			return ProjectLayout{}, fmt.Errorf("%w：目标工作区未固定", ErrInvalid)
		}
	}
	ids := make([]string, 0, len(current)+1)
	for _, other := range current {
		if other != id {
			ids = append(ids, other)
		}
	}
	if pinned {
		at := len(ids)
		if beforeID != "" {
			for i, other := range ids {
				if other == beforeID {
					at = i
					break
				}
			}
		}
		ids = append(ids, "")
		copy(ids[at+1:], ids[at:])
		ids[at] = id
	}
	f.PinnedWorkspaces = ids
	return s.writeLayout(f)
}

// SetProjectPinned pins/unpins a Project at the top of the sidebar and optionally
// inserts it before another pinned Project. Repeating a pin with beforeID reorders
// only PinnedProjects; Project membership, roots and Workspaces stay untouched.
func (s *Store) SetProjectPinned(id string, pinned bool, beforeID string) (ProjectLayout, error) {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return ProjectLayout{}, err
	}
	defer unlock()
	if projectIndex(f.Projects, id) < 0 {
		return ProjectLayout{}, ErrNotFound
	}
	if id == beforeID && beforeID != "" {
		return ProjectLayout{}, fmt.Errorf("%w：项目不能排到自身之前", ErrInvalid)
	}
	current := layoutOf(f).PinnedProjects
	if pinned && beforeID != "" {
		found := false
		for _, other := range current {
			if other == beforeID {
				found = true
				break
			}
		}
		if !found {
			return ProjectLayout{}, fmt.Errorf("%w：目标项目未置顶", ErrInvalid)
		}
	}
	ids := make([]string, 0, len(current)+1)
	for _, other := range current {
		if other != id {
			ids = append(ids, other)
		}
	}
	if pinned {
		at := len(ids)
		if beforeID != "" {
			for i, other := range ids {
				if other == beforeID {
					at = i
					break
				}
			}
		}
		ids = append(ids, "")
		copy(ids[at+1:], ids[at:])
		ids[at] = id
	}
	f.PinnedProjects = ids
	return s.writeLayout(f)
}
