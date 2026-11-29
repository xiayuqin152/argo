package ide

import (
	"bytes"
	"path/filepath"
	"testing"

	"loom/internal/statefile/statefiletest"
)

// D68 × BG202-01: an A2 ide-settings.json is no longer read. Starting over it
// neither fails nor upgrades, backs up or quarantines it (the file is left
// as it was; removing it is LD's call).
func TestA2ConfirmSettingFileIsLeftAlone(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "loom", "ide-settings.json")
	raw := statefiletest.Install(t, "state/ide-settings.json", path)
	m, err := New(Options{Bridge: &fakeBridge{}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	if got := statefiletest.Read(t, path); !bytes.Equal(got, raw) {
		t.Fatalf("A2 file changed: %s", got)
	}
	if b, _ := filepath.Glob(path + "?*"); len(b) != 0 {
		t.Fatalf("siblings %v", b)
	}
}
