package checkpoints

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile/statefiletest"
	"loom/internal/workspace"
)

func TestA2CheckpointSettingsAndIndexReadBack(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	dir := filepath.Join(base, "state", "loom", "checkpoints")
	rawSettings := statefiletest.Install(t, "state/checkpoints/settings.json", filepath.Join(dir, "settings.json"))
	rawIndex := statefiletest.Install(t, "state/checkpoints/workspaces/0123456789abcdef.json", filepath.Join(dir, "workspaces", "0123456789abcdef.json"))
	s, err := New(Options{Store: workspace.OpenAt(filepath.Join(base, "workspaces.json"))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.StartupWarning() != nil {
		t.Fatalf("warning %+v", s.StartupWarning())
	}
	if st := s.Settings(); st.Keep != 7 || st.Auto {
		t.Fatalf("settings %+v", st)
	}
	if !strings.Contains(string(statefiletest.Read(t, filepath.Join(dir, "settings.json"))), `"version": 1`) {
		t.Fatal("settings not upgraded")
	}
	if b := statefiletest.Siblings(t, filepath.Join(dir, "settings.json"), ".pre-v1-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), rawSettings) {
		t.Fatalf("settings backup %v", b)
	}
	var want stateFile
	if err := json.Unmarshal(rawIndex, &want); err != nil {
		t.Fatal(err)
	}
	got, err := s.readState("0123456789abcdef")
	if err != nil || len(got.Checkpoints) != 1 || got.Checkpoints[0].ID != want.Checkpoints[0].ID || got.Checkpoints[0].Note != "改之前" || len(got.Checkpoints[0].Repos) != len(want.Checkpoints[0].Repos) {
		t.Fatalf("index %+v %v", got, err)
	}
	keep := 9
	if _, err := s.UpdateSettings(nil, &keep, false); err != nil {
		t.Fatal(err)
	}
}
