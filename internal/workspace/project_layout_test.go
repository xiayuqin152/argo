package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestProjectLayoutGroupsPinsAndDeleteAreDisplayOnly(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "state", "workspaces.json"))
	makeProject := func(name string) (Project, Workspace) {
		t.Helper()
		dir := filepath.Join(base, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		p, w, err := s.CreateProject(name, dir)
		if err != nil {
			t.Fatal(err)
		}
		return p, w
	}
	p1, w1 := makeProject("p1")
	p2, w2 := makeProject("p2")
	p3, w3 := makeProject("p3")
	w1b, err := s.Create("第二个会话", p1.ID)
	if err != nil {
		t.Fatal(err)
	}
	beforeProjects, _ := s.Projects()
	beforeWorkspaces, _ := s.List()

	layout, err := s.CreateProjectGroup("平台", p1.ID)
	if err != nil || len(layout.Groups) != 1 || !reflect.DeepEqual(layout.Groups[0].ProjectIDs, []string{p1.ID}) {
		t.Fatalf("create first group: %+v %v", layout, err)
	}
	g1 := layout.Groups[0].ID
	layout, err = s.CreateProjectGroup("实验", p2.ID)
	if err != nil {
		t.Fatal(err)
	}
	g2 := layout.Groups[1].ID
	layout, err = s.SetProjectGroup(p1.ID, g2)
	if err != nil || len(layout.Groups[0].ProjectIDs) != 0 || !reflect.DeepEqual(layout.Groups[1].ProjectIDs, []string{p2.ID, p1.ID}) {
		t.Fatalf("move must not duplicate membership: %+v %v", layout, err)
	}
	layout, err = s.SetProjectGroup(p1.ID, g1)
	if err != nil {
		t.Fatal(err)
	}
	name := "核心平台"
	collapsed := true
	layout, err = s.UpdateProjectGroup(g1, &name, &collapsed)
	if err != nil || layout.Groups[0].Name != name || !layout.Groups[0].Collapsed {
		t.Fatalf("rename/collapse: %+v %v", layout, err)
	}
	layout, err = s.ReorderProjectGroups([]string{g2, g1})
	if err != nil || layout.Groups[0].ID != g2 || layout.Groups[1].ID != g1 {
		t.Fatalf("reorder: %+v %v", layout, err)
	}

	layout, err = s.SetProjectPinned(p2.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	layout, err = s.SetProjectPinned(p3.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	layout, err = s.SetProjectPinned(p3.ID, true, p2.ID)
	if err != nil || !reflect.DeepEqual(layout.PinnedProjects, []string{p3.ID, p2.ID}) {
		t.Fatalf("project pin order: %+v %v", layout, err)
	}

	layout, err = s.SetWorkspacePinned(w2.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	layout, err = s.SetWorkspacePinned(w1b.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	layout, err = s.SetWorkspacePinned(w1.ID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	layout, err = s.SetWorkspacePinned(w1.ID, true, w2.ID)
	if err != nil || !reflect.DeepEqual(layout.PinnedWorkspaces, []string{w1.ID, w2.ID, w1b.ID}) {
		t.Fatalf("pin order: %+v %v", layout, err)
	}
	reopened, err := OpenAt(s.path).ProjectLayout()
	if err != nil || !reflect.DeepEqual(reopened, layout) {
		t.Fatalf("restart: %+v %+v %v", reopened, layout, err)
	}
	s.mu.Lock()
	saved, err := s.read(workspaceQuery)
	s.mu.Unlock()
	if err != nil || !reflect.DeepEqual(saved.PinnedWorkspaces, layout.PinnedWorkspaces) {
		t.Fatalf("canonical pin storage: %+v %+v %v", saved.PinnedWorkspaces, layout.PinnedWorkspaces, err)
	}

	afterProjects, _ := s.Projects()
	afterWorkspaces, _ := s.List()
	if !reflect.DeepEqual(beforeProjects, afterProjects) || !reflect.DeepEqual(beforeWorkspaces, afterWorkspaces) {
		t.Fatal("display metadata changed Project roots or Workspace identity/timestamps")
	}
	badOrder := layout
	if _, err := s.ReorderProjectGroups([]string{g1, g1}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("duplicate group order: %v", err)
	}
	if _, err := s.SetWorkspacePinned(w3.ID, true, "missing"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown pin target: %v", err)
	}
	if got, _ := s.ProjectLayout(); !reflect.DeepEqual(got, badOrder) {
		t.Fatalf("rejected writes changed layout: %+v", got)
	}

	layout, err = s.DeleteProjectGroup(g2)
	if err != nil || len(layout.Groups) != 1 || layout.Groups[0].ID != g1 {
		t.Fatalf("dissolve: %+v %v", layout, err)
	}
	if projects, _ := s.Projects(); len(projects) != 3 {
		t.Fatal("deleting a group deleted Projects")
	}
	layout, err = s.SetProjectGroup(p3.ID, g1)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(w3.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteProject(p3.ID); err != nil {
		t.Fatal(err)
	}
	layout, _ = s.ProjectLayout()
	for _, id := range layout.Groups[0].ProjectIDs {
		if id == p3.ID {
			t.Fatal("deleted Project remained in its display group")
		}
	}
	if !reflect.DeepEqual(layout.PinnedProjects, []string{p2.ID}) {
		t.Fatalf("deleted Project remained pinned: %+v", layout.PinnedProjects)
	}
	if err := s.Delete(w2.ID); err != nil {
		t.Fatal(err)
	}
	layout, _ = s.ProjectLayout()
	if !reflect.DeepEqual(layout.PinnedWorkspaces, []string{w1.ID, w1b.ID}) {
		t.Fatalf("deleted Workspace remained pinned: %+v", layout.PinnedWorkspaces)
	}
	for _, p := range []Project{p2, p3} {
		if _, err := os.Stat(p.Path); err != nil {
			t.Fatalf("display/delete metadata touched directory %s: %v", p.Path, err)
		}
	}
}

func TestProjectLayoutValidation(t *testing.T) {
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	p, w, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"", " \n ", "bad\x00name"} {
		if _, err := s.CreateProjectGroup(name, ""); !errors.Is(err, ErrInvalid) {
			t.Fatalf("name %q: %v", name, err)
		}
	}
	if _, err := s.CreateProjectGroup("孤儿", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown Project: %v", err)
	}
	if _, err := s.SetProjectGroup(p.ID, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown group: %v", err)
	}
	if _, err := s.SetWorkspacePinned("missing", true, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown Workspace: %v", err)
	}
	if _, err := s.SetWorkspacePinned(w.ID, true, w.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self pin target: %v", err)
	}
	if _, err := s.SetProjectPinned("missing", true, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown Project pin: %v", err)
	}
	if _, err := s.SetProjectPinned(p.ID, true, p.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("self Project pin target: %v", err)
	}
	if _, err := s.SetProjectPinned(p.ID, true, "missing"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown Project beforeId: %v", err)
	}
	if _, err := s.UpdateProjectGroup("missing", nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty update: %v", err)
	}
	layout, err := s.CreateProjectGroup("组", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetProjectGroup(p.ID, ""); err != nil || len(layout.Groups) != 1 {
		t.Fatalf("ungroup: %v", err)
	}
	layout, _ = s.ProjectLayout()
	if len(layout.Groups[0].ProjectIDs) != 0 {
		t.Fatal("ungroup kept membership")
	}
}
