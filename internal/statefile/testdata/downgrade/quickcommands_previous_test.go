package quickcommands

import (
	"bytes"
	"encoding/json"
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
	oldCurrent, envErr := strconv.Atoi(os.Getenv("ARGO_DOWNGRADE_PREV_QUICKCOMMANDS_CURRENT"))
	if root == "" || release == "" || envErr != nil {
		t.Fatal("run scripts/test-statefile-downgrade.sh")
	}
	path := filepath.Join(root, FileName)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var disk struct{ Version int }
	if err := json.Unmarshal(before, &disk); err != nil {
		t.Fatal(err)
	}
	id, err := os.ReadFile(path + ".id")
	if err != nil {
		t.Fatal(err)
	}
	s := OpenAt(path)
	global, project, err := s.List("project")
	if err != nil || len(global) != 1 || len(project) != 1 {
		t.Fatalf("%s cannot display the current recipes: %+v, %+v, %v", release, global, project, err)
	}
	writable := disk.Version <= oldCurrent
	if writable != (s.ReadOnly() == nil) {
		t.Fatalf("%s writes v%d but sees v%d recipes with readOnly=%v", release, oldCurrent, disk.Version, s.ReadOnly())
	}
	if !writable {
		var ro *statefile.ReadOnlyError
		if _, err := s.Delete(string(id)); !errors.As(err, &ro) || ro.Version != disk.Version {
			t.Fatalf("%s must refuse v%d: %v", release, disk.Version, err)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("refused recipe write changed bytes: %v", err)
		}
		t.Logf("%s displayed v%d recipes and refused a delete without changing bytes", release, disk.Version)
		return
	}
	// This release owns the format: its ordinary delete must be saved.
	if _, err := s.Delete(string(id)); err != nil {
		t.Fatalf("%s cannot delete a v%d recipe: %v", release, disk.Version, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || bytes.Equal(before, after) {
		t.Fatalf("%s did not save its delete on v%d recipes: %v", release, disk.Version, err)
	}
	t.Logf("%s deleted a v%d recipe with its native writer", release, disk.Version)
}
