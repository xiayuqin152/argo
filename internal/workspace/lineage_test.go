package workspace

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile"
)

func lineageFixture(t *testing.T) (*Store, Workspace, Workspace, Workspace) {
	t.Helper()
	base := t.TempDir()
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	_, root, err := s.CreateProject("根项目", base)
	if err != nil {
		t.Fatal(err)
	}
	child, err := s.Create("子工作区", root.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := s.Create("孙工作区", root.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	return s, root, child, grandchild
}

func TestSetParentValidatesExistenceSelfAndCycles(t *testing.T) {
	s, root, child, grandchild := lineageFixture(t)
	otherDir := filepath.Join(filepath.Dir(s.path), "other")
	if err := os.Mkdir(otherDir, 0755); err != nil {
		t.Fatal(err)
	}
	_, other, err := s.CreateProject("另一个项目", otherDir)
	if err != nil {
		t.Fatal(err)
	}
	for id, parentID := range map[string]string{child.ID: root.ID, grandchild.ID: child.ID, other.ID: root.ID} {
		if _, err := s.SetParent(id, parentID); err != nil {
			t.Fatalf("SetParent(%s, %s): %v", id, parentID, err)
		}
	}
	got, err := s.Get(other.ID)
	if err != nil || got.ParentID != root.ID {
		t.Fatalf("cross-project same-host parent: %+v, %v", got, err)
	}
	for _, tc := range []struct{ id, parentID string }{
		{child.ID, child.ID},
		{child.ID, "missing"},
		{root.ID, grandchild.ID},
		{child.ID, grandchild.ID},
	} {
		if _, err := s.SetParent(tc.id, tc.parentID); !errors.Is(err, ErrInvalid) {
			t.Errorf("SetParent(%s, %s) = %v, want ErrInvalid", tc.id, tc.parentID, err)
		}
	}
	if _, err := s.SetParent("missing", root.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown child: %v", err)
	}
	unchanged, _ := s.Get(child.ID)
	if unchanged.ParentID != root.ID {
		t.Fatalf("failed writes changed parent: %+v", unchanged)
	}
	cleared, err := s.SetParent(child.ID, "")
	if err != nil || cleared.ParentID != "" {
		t.Fatalf("clear: %+v, %v", cleared, err)
	}
	raw, err := os.ReadFile(s.path)
	if err != nil || !strings.Contains(string(raw), `"parentId": "`+root.ID+`"`) {
		t.Fatalf("parentId not persisted: %s, %v", raw, err)
	}
}

func TestDeleteParentDetachesChildrenWithoutCascade(t *testing.T) {
	s, root, child, grandchild := lineageFixture(t)
	if _, err := s.SetParent(child.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetParent(grandchild.ID, child.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(root.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("parent still exists: %v", err)
	}
	gotChild, err := s.Get(child.ID)
	if err != nil || gotChild.ParentID != "" {
		t.Fatalf("direct child: %+v, %v", gotChild, err)
	}
	gotGrandchild, err := s.Get(grandchild.ID)
	if err != nil || gotGrandchild.ParentID != child.ID {
		t.Fatalf("descendant must keep its own parent: %+v, %v", gotGrandchild, err)
	}
	children, err := s.Children(child.ID)
	if err != nil || len(children) != 1 || children[0].ID != grandchild.ID {
		t.Fatalf("children: %+v, %v", children, err)
	}
}

func TestParentLineageV5IsReadOnlyToReleasedV4(t *testing.T) {
	s, root, child, _ := lineageFixture(t)
	if _, err := s.SetParent(child.ID, root.ID); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	var head struct{ Version int }
	if err := json.Unmarshal(before, &head); err != nil || head.Version != 5 {
		t.Fatalf("parent lineage must use unreleased v5: version=%d, %v", head.Version, err)
	}
	oldKind := *stateKind
	oldKind.Current = 4 // Argo 1.0.11, the last released workspaces schema.
	oldKind.Steps = []statefile.Step{{From: 3, Up: statefile.SameShape}}
	doc, err := oldKind.Load(s.path)
	if err != nil || !doc.ReadOnly {
		t.Fatalf("v4 reader must open v5 read-only: %+v, %v", doc, err)
	}
	old := &Store{path: s.path, kind: &oldKind}
	_, err = old.SetParent(child.ID, "")
	var readOnly *statefile.ReadOnlyError
	if !errors.As(err, &readOnly) {
		t.Fatalf("v4 writer must refuse to drop lineage: %v", err)
	}
	after, err := os.ReadFile(s.path)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("v4 writer changed v5 lineage: %v", err)
	}
}

func TestRestoreKeepsValidParentAndClearsMissingOrInvalidParent(t *testing.T) {
	s, root, child, _ := lineageFixture(t)
	linked, err := s.SetParent(child.ID, root.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(child.ID); err != nil {
		t.Fatal(err)
	}
	restored, err := s.Restore(linked)
	if err != nil || restored.ParentID != root.ID {
		t.Fatalf("restore with live parent: %+v, %v", restored, err)
	}
	if err := s.Delete(child.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(root.ID); err != nil {
		t.Fatal(err)
	}
	restored, err = s.Restore(linked)
	if err != nil || restored.ParentID != "" {
		t.Fatalf("restore with missing parent: %+v, %v", restored, err)
	}
	self := restored
	self.ID, self.Name, self.ParentID = "self-parent", "自身父级", "self-parent"
	restored, err = s.Restore(self)
	if err != nil || restored.ParentID != "" {
		t.Fatalf("restore invalid self parent: %+v, %v", restored, err)
	}
}
