package restore

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestReopenWithContextSessionRechecksAtManifestCommit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, home := t.TempDir(), t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "session guard", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "fake-claude")
	if err := os.WriteFile(cli, []byte("fixture: never executed\n"), 0700); err != nil {
		t.Fatal(err)
	}
	const original, other = "native-original", "native-other"
	m := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, WorkspaceID: ws.ID, NativeHome: home, LaunchID: "old-launch", RootSessionID: original,
		Profile: model.Profile{Name: "C", Engine: "claude", Command: "fake-claude", Path: cli}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	writeTranscript := func(session string) string {
		t.Helper()
		path := providers.ClaudeTranscriptPath(home, root, session)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{\"type\":\"user\"}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldPath, otherPath := writeTranscript(original), writeTranscript(other)
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: original, Transcript: oldPath}); err != nil {
		t.Fatal(err)
	}
	lock := s.o.WithManifest
	s.o.WithManifest = func(run string, fn func() error) error {
		// The first session check has passed. Move the native binding before the
		// commit lock's critical section, as a late hook can do in production.
		if err := store.Write(run, "binding.json", providers.Binding{SessionID: other, Transcript: otherPath}); err != nil {
			return err
		}
		return lock(run, fn)
	}
	launches := 0
	s.o.Launch = func(model.Manifest, string, string, string, string, int, int, ...bool) (ptyd.Info, error) {
		launches++
		return ptyd.Info{ID: "unexpected"}, nil
	}
	target := m.Profile
	_, _, err = s.ReopenWithContextSession(ws.ID, m.ID, "root:"+root, "", 80, 24, &target, model.CodexContextUpdate{}, original)
	if !errors.Is(err, ErrSessionChanged) || launches != 0 {
		t.Fatalf("commit accepted a changed native session: err=%v launches=%d", err, launches)
	}
	saved, readErr := store.Manifest(m.ID)
	if readErr != nil || saved.LaunchID != m.LaunchID || !reflect.DeepEqual(saved.Profile, m.Profile) {
		t.Fatalf("stale attempt changed the launch snapshot: %+v %v", saved, readErr)
	}
}
