package workspace

import (
	"fmt"
	"time"
)

// checkParent accepts parentID only when its complete ancestry is present and
// does not already contain id. A Store is one host, so an existing record is
// also necessarily on the same host; its Project may be different.
func (f file) checkParent(id, parentID string) error {
	if parentID == "" {
		return nil
	}
	if parentID == id {
		return fmt.Errorf("%w：工作区不能作为自己的父级", ErrInvalid)
	}
	seen := map[string]bool{id: true}
	for parentID != "" {
		if seen[parentID] {
			return fmt.Errorf("%w：父子工作区不能形成环", ErrInvalid)
		}
		seen[parentID] = true
		var parent *Workspace
		for i := range f.Workspaces {
			if f.Workspaces[i].ID == parentID {
				parent = &f.Workspaces[i]
				break
			}
		}
		if parent == nil {
			return fmt.Errorf("%w：父工作区 %s 不存在", ErrInvalid, parentID)
		}
		parentID = parent.ParentID
	}
	return nil
}

// SetParent changes only stacked-work metadata. It never rebases a branch,
// creates an MR or changes the cross-repository Task grouping.
func (s *Store) SetParent(id, parentID string) (Workspace, error) {
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return Workspace{}, err
	}
	defer unlock()
	for i := range f.Workspaces {
		w := &f.Workspaces[i]
		if w.ID != id {
			continue
		}
		if err := f.checkParent(id, parentID); err != nil {
			return Workspace{}, err
		}
		if w.ParentID == parentID {
			return f.workspace(*w)
		}
		w.ParentID = parentID
		w.Updated = time.Now().UTC()
		if err := s.write(f); err != nil {
			return Workspace{}, err
		}
		return f.workspace(*w)
	}
	return Workspace{}, ErrNotFound
}

// Children lists direct children in creation order. Descendants one or more
// levels below remain attached to their own parent when id is deleted.
func (s *Store) Children(id string) ([]Workspace, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, err := s.read(workspaceQuery)
	if err != nil {
		return nil, err
	}
	found := false
	children := []Workspace{}
	for _, w := range f.Workspaces {
		if w.ID == id {
			found = true
		}
		if w.ParentID == id {
			view, err := f.workspace(w)
			if err != nil {
				return nil, err
			}
			children = append(children, view)
		}
	}
	if !found {
		return nil, ErrNotFound
	}
	return children, nil
}
