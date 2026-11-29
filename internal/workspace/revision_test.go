package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// Revision is the change stamp read-only derived caches pin themselves to:
// every successful Store write and a linked-roots refresh advance it, plain
// reads do not.
func TestStoreRevisionAdvancesOnWritesOnly(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	if rev := s.Revision(); rev != 0 {
		t.Fatalf("fresh store revision = %d, want 0", rev)
	}
	p, w, err := s.CreateProject("项目", root)
	if err != nil {
		t.Fatal(err)
	}
	revAfterCreate := s.Revision()
	if revAfterCreate != 1 {
		t.Fatalf("create revision = %d, want 1", revAfterCreate)
	}
	if _, err := s.List(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(w.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Projects(); err != nil {
		t.Fatal(err)
	}
	if rev := s.Revision(); rev != revAfterCreate {
		t.Fatalf("reads advanced revision to %d", rev)
	}
	if _, err := s.UpdateProject(p.ID, strPtr("新项目名"), nil); err != nil {
		t.Fatal(err)
	}
	if rev := s.Revision(); rev != revAfterCreate+1 {
		t.Fatalf("update revision = %d, want %d", rev, revAfterCreate+1)
	}
	// SetLinked changes the derived roots without a file write; caches must
	// rebuild on it just the same.
	s.SetLinked(func(Project) []Root { return nil })
	if rev := s.Revision(); rev != revAfterCreate+2 {
		t.Fatalf("SetLinked revision = %d, want %d", rev, revAfterCreate+2)
	}
	// A failed validation changes nothing and must not advance the revision.
	before := s.Revision()
	if _, _, err := s.CreateProject("", root); err == nil {
		t.Fatal("empty project name accepted")
	}
	if rev := s.Revision(); rev != before {
		t.Fatalf("failed write advanced revision to %d", rev)
	}
}

func strPtr(s string) *string { return &s }

// The list's revision must describe its contents even while another reader
// updates the Store. Encode each write's revision in the workspace name.
func TestStoreListWithRevision(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	s := OpenAt(filepath.Join(base, "workspaces.json"))
	_, ws, err := s.CreateProject("snapshot", root)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("revision-%d", s.Revision()+1)
	if _, err := s.Update(ws.ID, &name, nil); err != nil {
		t.Fatal(err)
	}
	initial := s.Revision()
	done := make(chan struct{})
	writeError := make(chan error, 1)
	go func() {
		defer close(done)
		for i := range 32 {
			name := fmt.Sprintf("revision-%d", initial+uint64(i)+1)
			if _, err := s.Update(ws.ID, &name, nil); err != nil {
				writeError <- err
				return
			}
		}
		writeError <- nil
	}()
	t.Cleanup(func() { <-done })
	for range 64 {
		list, revision, err := s.ListWithRevision()
		if err != nil {
			t.Fatal(err)
		}
		if len(list) != 1 || list[0].ID != ws.ID || list[0].Name != fmt.Sprintf("revision-%d", revision) || len(list[0].Roots) != 1 || list[0].Roots[0].Path != root {
			t.Fatalf("list and revision describe different workspace states: revision=%d list=%+v", revision, list)
		}
	}
	if err := <-writeError; err != nil {
		t.Fatal(err)
	}
	if rev := s.Revision(); rev != initial+32 {
		t.Fatalf("snapshot reads changed the revision: %d", rev)
	}
}
