package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/discover"
	"loom/internal/statefile/statefiletest"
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

func TestGetCanReadLegacyWorkspaceWhenLockCannotBeCreated(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires directory write permissions to be enforced")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	raw := []byte(`{"version":3,"projects":[{"id":"p"}],"workspaces":[{"id":"w","projectId":"p","name":"original"}]}`)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })

	s := OpenAt(path)
	if w, err := s.Get("w"); err != nil || w.Name != "original" {
		t.Fatalf("Get on a read-only directory = %q, %v", w.Name, err)
	}
	if _, err := s.Update("w", ptr("changed"), nil); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Update on a read-only directory = %v, want permission error", err)
	}
	after, err := os.ReadFile(path)
	entries, dirErr := os.ReadDir(dir)
	if err != nil || dirErr != nil || string(after) != string(raw) || len(entries) != 1 {
		t.Fatalf("read-only directory changed: file = %s, entries = %v, errors = %v, %v", after, entries, err, dirErr)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if w, err := s.Update("w", ptr("changed"), nil); err != nil || w.Name != "changed" {
		t.Fatalf("Update after restoring directory access = %q, %v", w.Name, err)
	}
	if backups := statefiletest.Siblings(t, path, ".pre-v5-"); len(backups) != 1 || string(statefiletest.Read(t, backups[0])) != string(raw) {
		t.Fatalf("original backup after retry = %v", backups)
	}
}

func TestWorkspaceReadOnlyIsolationWithExistingLock(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires directory write permissions to be enforced")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	raw := []byte(`{"version":5,"projects":[{"id":"p"}],"workspaces":[{"id":"w","projectId":"p"},{"id":"orphan","projectId":"gone"}]}`)
	statefiletest.Write(t, path, raw)
	s := OpenAt(path)
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	// Simulate losing permission after the lock was acquired. Recovery
	// must report the backup failure before any update can use the file.
	err := stateKind.WithTextLock(path, func() error {
		if err := os.Chmod(dir, 0500); err != nil {
			t.Fatal(err)
		}
		_, _, err := s.loadWorkspaces(workspaceWriteLocked)
		return err
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Errorf("isolation without backup = %v, want permission error", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatal("failed backup changed the document")
	}
	got, err := s.List()
	if err != nil || len(got) != 1 || got[0].ID != "w" {
		t.Fatalf("read-only list = %+v, %v", got, err)
	}
	if _, err := s.Update("w", ptr("changed"), nil); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("read-only update = %v", err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatal("read-only isolation wrote the document")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update("w", ptr("changed"), nil); err != nil {
		t.Fatal(err)
	}
	backups := statefiletest.Siblings(t, path, ".invalid-items-")
	if len(backups) != 1 || !bytes.Contains(statefiletest.Read(t, backups[0]), []byte("orphan")) {
		t.Fatalf("retry did not preserve the orphan: %v", backups)
	}
}
