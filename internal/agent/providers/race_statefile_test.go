package providers

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile/statefiletest"
)

// A2 wrote race records without a version; they upgrade to 1 and read back.
func TestA2RaceRecordUpgradesAndReadsBack(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "loom", "races", "login-fix.json")
	raw := statefiletest.Install(t, "state/races/login-fix.json", path)
	list, err := ListRaces()
	if err != nil || len(list) != 1 {
		t.Fatalf("%+v %v", list, err)
	}
	r := list[0]
	if r.ID != "login-fix" || r.Base != "main" || len(r.Members) != 2 || r.Members[1].CLI != "codex" || r.Members[0].Branch != "race/login-fix-a" {
		t.Fatalf("read back %+v", r)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 1`) {
		t.Fatalf("not upgraded: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v1-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
	if err := saveRace(r); err != nil {
		t.Fatal(err)
	}
}
