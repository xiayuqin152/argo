package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// FT18-01: the workspace level is stored without touching Updated (it is a
// preference, not an edit), a failed write keeps the previous level, and the
// same call succeeds afterwards.
func TestSetNotify(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "data")
	s := OpenAt(filepath.Join(dir, "workspaces.json"))
	_, w, err := s.CreateProject("项目", base)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	if _, err := s.SetNotify(w.ID, "needs"); err == nil {
		t.Fatal("write into a read-only directory succeeded")
	}
	if got, _ := s.Get(w.ID); got.Notify != "" {
		t.Fatalf("level after failed write = %q", got.Notify)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	got, err := s.SetNotify(w.ID, "needs")
	if err != nil || got.Notify != "needs" || !got.Updated.Equal(w.Updated) {
		t.Fatalf("SetNotify = %+v %v (updated before %v)", got, err, w.Updated)
	}
	if again, _ := OpenAt(filepath.Join(dir, "workspaces.json")).Get(w.ID); again.Notify != "needs" {
		t.Fatalf("reopened level = %q", again.Notify)
	}
	if _, err := s.SetNotify("nope", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown workspace: %v", err)
	}
}
