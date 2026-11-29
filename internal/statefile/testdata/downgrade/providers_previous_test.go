package providers

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/statefile"
)

func TestPreviousReleaseWriteback(t *testing.T) {
	root := os.Getenv("ARGO_DOWNGRADE_ROOT")
	if root == "" {
		t.Fatal("run scripts/test-statefile-downgrade.sh --only providers")
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "providers-config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "providers-state"))
	path, _ := TaskFile("tier-downgrade", "meta.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := ReadTask("tier-downgrade")
	if err != nil || meta.ID != "tier-downgrade" {
		t.Fatalf("previous reader: %+v %v", meta, err)
	}
	meta.Name = "must not overwrite model"
	var ro *statefile.ReadOnlyError
	if err := writeTask(meta); !errors.As(err, &ro) {
		t.Fatalf("old writer must refuse v2 task: %v", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, before) {
		t.Fatal("old writer changed task bytes")
	}
	roles, _, err := LoadRoles()
	if err != nil || len(roles) != 1 {
		t.Fatalf("roles: %+v %v", roles, err)
	}
	roles[0].Desc = "previous edited"
	if err := SaveRoles(roles); err != nil {
		t.Fatal(err)
	}
	t.Log("previous release edited roles, refused future tasks and left unknown model tiers untouched")
}
