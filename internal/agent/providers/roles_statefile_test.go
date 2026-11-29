package providers

import (
	"bytes"
	"strings"
	"testing"

	"loom/internal/statefile/statefiletest"
)

func TestA2RoleTableUpgradesAndReadsBack(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := RolesPath()
	if err != nil {
		t.Fatal(err)
	}
	raw := statefiletest.Install(t, "config/roles.json", path)
	roles, custom, err := LoadRoles()
	if err != nil || !custom || len(roles) != 2 || roles[0].Name != "tester" || roles[0].Autonomy != AutonomyWorkspace || roles[1].Autonomy != AutonomyReadonly {
		t.Fatalf("read back %+v %v %v", roles, custom, err)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 1`) {
		t.Fatalf("not upgraded: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v1-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
	if err := SaveRoles(roles); err != nil {
		t.Fatal(err)
	}
}
