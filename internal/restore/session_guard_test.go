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

func TestReopenFreshModel(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, home := t.TempDir(), t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "fresh codex", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "fake-codex")
	if err := os.WriteFile(cli, []byte("fixture: never executed\n"), 0700); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{
		Version:     1,
		ID:          store.NewID(),
		CWD:         root,
		WorkspaceID: ws.ID,
		NativeHome:  home,
		LaunchID:    "launch-1",
		Profile:     model.Profile{Name: "Codex", Engine: "codex", Command: "fake-codex", Path: cli},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	target, err := providers.WithModel(m.Profile, "gpt-6.1-sol")
	if err != nil {
		t.Fatal(err)
	}

	// Non-fresh ReopenWithContextSession still refuses missing session without starting fresh.
	var launched []model.Manifest
	s.o.Launch = func(lm model.Manifest, _ string, _ string, _ string, _ string, _ int, _ int, _ ...bool) (ptyd.Info, error) {
		launched = append(launched, lm)
		return ptyd.Info{ID: "term-new"}, nil
	}
	if _, _, err := s.ReopenWithContextSession(ws.ID, m.ID, "root:"+root, "", 80, 24, &target, model.CodexContextUpdate{}, ""); err == nil || len(launched) != 0 {
		t.Fatalf("non-fresh reopen on missing session must fail without launching: err=%v launched=%d", err, len(launched))
	}

	// Verified 0-turn Codex fresh model restart succeeds with resumed=false and updated -m flag.
	info, resumed, err := s.ReopenFreshModel(ws.ID, m.ID, "root:"+root, "", 80, 24, &target, model.CodexContextUpdate{})
	if err != nil || resumed || info.ID != "term-new" || len(launched) != 1 {
		t.Fatalf("ReopenFreshModel 0-turn failed: info=%+v resumed=%v err=%v launched=%d", info, resumed, err, len(launched))
	}
	if launched[0].Resume || providers.ProfileModel(launched[0].Profile) != "gpt-6.1-sol" {
		t.Fatalf("unexpected fresh launch manifest: %+v", launched[0])
	}
	saved, err := store.Manifest(m.ID)
	if err != nil || providers.ProfileModel(saved.Profile) != "gpt-6.1-sol" {
		t.Fatalf("manifest model not updated: %+v %v", saved, err)
	}

	// Late-arriving Codex session right before manifest commit must fail with ErrSessionChanged.
	launched = nil
	target2, _ := providers.WithModel(saved.Profile, "gpt-6-astra")
	lock := s.o.WithManifest
	s.o.WithManifest = func(run string, fn func() error) error {
		if err := store.Write(run, "binding.json", providers.Binding{SessionID: "late-thread"}); err != nil {
			return err
		}
		return lock(run, fn)
	}
	if _, _, err := s.ReopenFreshModel(ws.ID, m.ID, "root:"+root, "", 80, 24, &target2, model.CodexContextUpdate{}); !errors.Is(err, ErrSessionChanged) || len(launched) != 0 {
		t.Fatalf("late session must block fresh commit: err=%v launched=%d", err, len(launched))
	}
	afterLate, _ := store.Manifest(m.ID)
	if providers.ProfileModel(afterLate.Profile) != "gpt-6.1-sol" {
		t.Fatalf("failed fresh commit mutated manifest: %+v", afterLate.Profile)
	}

	// Already-bound Codex session fails immediately before manifest lock.
	s.o.WithManifest = lock
	if _, _, err := s.ReopenFreshModel(ws.ID, m.ID, "root:"+root, "", 80, 24, &target2, model.CodexContextUpdate{}); !errors.Is(err, ErrSessionChanged) || len(launched) != 0 {
		t.Fatalf("bound session must fail fresh reopen: err=%v launched=%d", err, len(launched))
	}
}
