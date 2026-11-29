// Package workspacetest builds explicit Project fixtures through the Store API.
// It does not discover children or accept legacy persisted schemas.
package workspacetest

import (
	"fmt"
	"loom/internal/workspace"
)

func Create(s *workspace.Store, name string, roots []workspace.Root) (workspace.Workspace, error) {
	if len(roots) == 0 {
		return workspace.Workspace{}, fmt.Errorf("fixture requires an explicit directory")
	}
	p, w, err := s.CreateProject(name, roots[0].Path)
	if err != nil {
		return workspace.Workspace{}, err
	}
	for _, root := range roots[1:] {
		if _, _, err := s.AddProjectRoot(p.ID, root.Path); err != nil {
			return workspace.Workspace{}, err
		}
	}
	return s.Update(w.ID, &name, nil)
}
