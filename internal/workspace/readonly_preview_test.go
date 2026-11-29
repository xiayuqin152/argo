package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/discover"
)

func TestGetReadOnlyKeepsLinkedRootsAndTaskGroups(t *testing.T) {
	dir, root, linked := t.TempDir(), t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	groupsPath := filepath.Join(dir, "task-groups.json")
	data, err := json.Marshal(file{Version: 3,
		Projects:   []Project{{ID: "project", Path: root, Roots: []Root{{Path: root, Kind: KindFolder}}}},
		Workspaces: []Workspace{{ID: "workspace", ProjectID: "project"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	groups, _ := json.Marshal(taskGroupsFile{Version: 1, Projects: taskGroups{"project": {linked: "manual-task"}}})
	for path, data := range map[string][]byte{path: data, groupsPath: groups} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s := OpenAt(path)
	calls := 0
	s.SetLinked(func(p Project) []Root {
		calls++
		return append(p.Roots, Root{Path: linked, Kind: discover.KindWorktree, Worktree: "automatic-name", Linked: root})
	})
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	w, err := s.GetReadOnly("workspace")
	if err != nil || w.Path != root || len(w.Roots) != 2 || calls != 1 {
		t.Fatalf("snapshot lost roots: %+v calls=%d error=%v", w, calls, err)
	}
	tasks := w.Tasks()
	if len(tasks) != 1 || tasks[0].Name != "manual-task" || len(tasks[0].Roots) != 1 || tasks[0].Roots[0] != linked {
		t.Fatalf("snapshot lost manual task context: %+v", tasks)
	}
	list, revision, err := s.ListReadOnlyWithRevision()
	if err != nil || len(list) != 1 || list[0].ID != w.ID || len(list[0].Roots) != 2 || len(list[0].Tasks()) != 1 || revision != s.Revision() || calls != 2 {
		t.Fatalf("read-only attribution lost workspace/linked/group view: %+v %d %v", list, revision, err)
	}
	p, err := s.GetProjectReadOnly(w.ProjectID)
	if err != nil || p.ID != "project" || p.Path != root {
		t.Fatalf("read-only project metadata: %+v %v", p, err)
	}
	after, err := os.Stat(path)
	got, readErr := os.ReadFile(path)
	entries, dirErr := os.ReadDir(dir)
	if err != nil || readErr != nil || dirErr != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || string(data) != string(got) || len(entries) != 2 {
		t.Fatalf("read-only view wrote legacy workspace: %v %v %v", err, readErr, dirErr)
	}
}
