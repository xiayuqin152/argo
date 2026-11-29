package workspace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// Focus is an explicit per-workspace subset of the Project's registered
// directories. It must not create authorization for anything else and must
// stay independent between workspaces sharing the same Project.
func TestWorkspaceFocusIsPersistedAndScoped(t *testing.T) {
	base := t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	for _, dir := range []string{a, b} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(base, "data", "workspaces.json")
	s := OpenAt(file)
	p, first, err := s.CreateProject("项目", a)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddProjectRoot(p.ID, b); err != nil {
		t.Fatal(err)
	}
	second, err := s.Create("需求 B", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Focus != nil || second.Focus != nil {
		t.Fatalf("new workspaces implicitly focused: %+v %+v", first.Focus, second.Focus)
	}

	// Duplicates collapse to the Project's stored spelling.
	got, err := s.Update(first.ID, nil, &[]string{b, b, a})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Focus, []string{b, a}) {
		t.Fatalf("focus: %+v", got.Focus)
	}

	// A rename never rewrites the focus subset.
	name := "需求 A"
	got, err = s.Update(first.ID, &name, nil)
	if err != nil || !reflect.DeepEqual(got.Focus, []string{b, a}) {
		t.Fatalf("rename lost focus: %+v %v", got, err)
	}
	// The sibling workspace keeps its own (empty) selection.
	sibling, err := s.Get(second.ID)
	if err != nil || len(sibling.Focus) != 0 {
		t.Fatalf("sibling focus changed: %+v %v", sibling.Focus, err)
	}

	// Only Project roots are valid; an unregistered path is rejected and the
	// previous selection stays intact.
	outside := filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(first.ID, nil, &[]string{outside}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unregistered focus: %v", err)
	}
	if got, _ := s.Get(first.ID); !reflect.DeepEqual(got.Focus, []string{b, a}) {
		t.Fatalf("failed update changed focus: %+v", got.Focus)
	}
	// An empty explicit selection is distinct from "field absent" on disk.
	if got, err := s.Update(first.ID, nil, &[]string{}); err != nil || got.Focus == nil || len(got.Focus) != 0 {
		t.Fatalf("empty focus: %+v %v", got, err)
	}
	if _, err := s.Update(first.ID, nil, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty request accepted: %v", err)
	}

	// The schema stays version 5; changing focus does not move directory
	// membership back onto the workspace record.
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Version    int
		Workspaces []map[string]json.RawMessage
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Version != 5 {
		t.Fatalf("version: %d", saved.Version)
	}
	for _, w := range saved.Workspaces {
		for _, key := range []string{"roots", "path", "container"} {
			if _, ok := w[key]; ok {
				t.Fatalf("workspace persisted Project field %q", key)
			}
		}
	}
}

// FT15-01: a deleted workspace comes back under its own id; a name taken
// since gets a suffix, focus paths the project does not list are dropped,
// and an existing id or a gone project refuses.
func TestRestoreDeletedWorkspace(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "a")
	if err := os.Mkdir(a, 0700); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(filepath.Join(base, "data", "workspaces.json"))
	p, w, err := s.CreateProject("项目", a)
	if err != nil {
		t.Fatal(err)
	}
	w.Focus = []string{a, filepath.Join(base, "gone")}
	if _, err := s.Restore(w); !errors.Is(err, ErrConflict) {
		t.Fatalf("restore over a live id: %v", err)
	}
	if err := s.Delete(w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(w.Name, p.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.Restore(w)
	if err != nil || got.ID != w.ID || got.Name != w.Name+"-2" || !reflect.DeepEqual(got.Focus, []string{a}) {
		t.Fatalf("restored %+v %v", got, err)
	}
	if again, err := s.Get(w.ID); err != nil || !reflect.DeepEqual(again.Focus, []string{a}) {
		t.Fatalf("saved %+v %v", again, err)
	}
	orphan := Workspace{ID: "0123456789abcdef", ProjectID: "missing", Name: "x"}
	if _, err := s.Restore(orphan); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore into a gone project: %v", err)
	}
}

// Restore puts back the stored record as it was, every saved field
// included (a field added later, such as a notification level, must not be
// dropped by a restore).
func TestRestoreKeepsTheStoredRecord(t *testing.T) {
	base := t.TempDir()
	a := filepath.Join(base, "a")
	if err := os.Mkdir(a, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "data", "workspaces.json")
	s := OpenAt(file)
	_, w, err := s.CreateProject("项目", a)
	if err != nil {
		t.Fatal(err)
	}
	if w, err = s.Update(w.ID, nil, &[]string{a}); err != nil {
		t.Fatal(err)
	}
	stored := func() json.RawMessage {
		t.Helper()
		var f struct{ Workspaces []json.RawMessage }
		b, err := os.ReadFile(file)
		if err == nil {
			err = json.Unmarshal(b, &f)
		}
		if err != nil || len(f.Workspaces) != 1 {
			t.Fatalf("read %s: %v %d", file, err, len(f.Workspaces))
		}
		return f.Workspaces[0]
	}
	before := stored()
	// The backup holds what the API returned, round-tripped through JSON.
	b, _ := json.Marshal(w)
	var backup Workspace
	if err := json.Unmarshal(b, &backup); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore(backup); err != nil {
		t.Fatal(err)
	}
	var x, y any
	json.Unmarshal(before, &x)
	json.Unmarshal(stored(), &y)
	if !reflect.DeepEqual(x, y) {
		t.Fatalf("stored record changed:\n%s\n%s", before, stored())
	}
}
