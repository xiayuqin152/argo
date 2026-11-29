package workspace

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"loom/internal/statefile"
)

func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	release := os.Getenv("ARGO_DOWNGRADE_PREVIOUS_RELEASE")
	oldCurrent, envErr := strconv.Atoi(os.Getenv("ARGO_DOWNGRADE_PREV_WORKSPACES_CURRENT"))
	if root == "" || release == "" || envErr != nil {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	path := filepath.Join(root, "workspaces.json")
	id, err := os.ReadFile(filepath.Join(root, "workspace-id"))
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := OpenAt(path)
	if _, err := s.Get(string(id)); err != nil {
		t.Fatal("previous release must still display the workspace:", err)
	}
	var ro *statefile.ReadOnlyError
	if _, err := s.SetNotify(string(id), "all"); !errors.As(err, &ro) {
		t.Fatalf("previous release must refuse to overwrite newer workspace details: %v", err)
	}
	if ro.Kind.Current != oldCurrent {
		t.Fatalf("%s writes workspaces v%d, want v%d", release, ro.Kind.Current, oldCurrent)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("refused write changed bytes: %v", err)
	}
	t.Logf("%s displayed the workspace and refused its write at workspaces v%d; file unchanged", release, oldCurrent)
}
