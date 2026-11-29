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

func TestCodexContextReopenTransaction(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, home := t.TempDir(), t.TempDir()
	s, st, _ := newTestService(t, root)
	ws, err := workspacetest.Create(st, "w", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(t.TempDir(), "fake-codex")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	window, compact, changed := int64(1200), int64(900), int64(1500)
	original := &model.CodexContext{WindowTokens: &window, AutoCompactTokens: &compact}
	for _, tc := range []struct {
		name   string
		update model.CodexContextUpdate
		want   *model.CodexContext
		fail   bool
	}{
		{"omitted", model.CodexContextUpdate{}, original, false},
		{"replace", model.CodexContextUpdate{Present: true, Value: &model.CodexContext{WindowTokens: &changed}}, &model.CodexContext{WindowTokens: &changed}, false},
		{"clear", model.CodexContextUpdate{Present: true}, nil, false},
		{"rollback-replace", model.CodexContextUpdate{Present: true, Value: &model.CodexContext{WindowTokens: &changed}}, original, true},
		{"rollback-clear", model.CodexContextUpdate{Present: true}, original, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := model.Manifest{Version: 1, ID: store.NewID(), CWD: root, WorkspaceID: ws.ID, NativeHome: home, LaunchID: "previous", Leader: true, CodexContext: original,
				Profile: model.Profile{Name: "C", Engine: "codex", Command: "fake-codex", Path: cli, Args: []string{"-c", "model_context_window=7"}}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			locks, launches := 0, 0
			lock := s.o.WithManifest
			s.o.WithManifest = func(run string, fn func() error) error { locks++; return lock(run, fn) }
			t.Cleanup(func() { s.o.WithManifest = lock })
			s.o.Launch = func(got model.Manifest, command, workspace, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
				launches++
				saved, err := store.Manifest(m.ID)
				if err != nil || locks != 1 || saved.LaunchID != got.LaunchID || got.LaunchID == "previous" || !reflect.DeepEqual(got.CodexContext, saved.CodexContext) {
					t.Fatalf("launch preceded atomic save: %+v %+v locks=%d err=%v", got, saved, locks, err)
				}
				if command != cli || workspace != ws.ID || cwd != root || context != "root:"+root || cols != 81 || rows != 25 {
					t.Fatal("lost existing launch placement", command, workspace, cwd, context, cols, rows)
				}
				if !reflect.DeepEqual(got.Profile, m.Profile) {
					t.Fatal("changed profile", got.Profile)
				}
				if _, err := providers.LaunchArgs(got, "/example/argo"); err != nil {
					t.Fatal(err)
				}
				if tc.fail {
					return ptyd.Info{}, errors.New("isolated launch failure")
				}
				return ptyd.Info{ID: "new-terminal"}, nil
			}
			_, _, err := s.ReopenWithContext(ws.ID, m.ID, "root:"+root, "", 81, 25, nil, tc.update)
			if (err != nil) != tc.fail || launches != 1 {
				t.Fatalf("reopen: launches=%d err=%v", launches, err)
			}
			saved, err := store.Manifest(m.ID)
			if err != nil || !reflect.DeepEqual(saved.CodexContext, tc.want) || !reflect.DeepEqual(saved.Profile, m.Profile) {
				t.Fatalf("saved: %+v %v", saved, err)
			}
			if tc.fail && (saved.LaunchID != "previous" || locks != 2) {
				t.Fatalf("rollback failed: launch=%s locks=%d", saved.LaunchID, locks)
			}
		})
	}
}
