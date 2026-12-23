package restore

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func TestEndedRunsUseBoundHome(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			a, b, cwd := t.TempDir(), t.TempDir(), t.TempDir()
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(a, alias); err != nil {
				t.Fatal(err)
			}
			id, now := store.UUID(), time.Now().UTC()
			add := func(run, home, dir, reason string, age time.Duration) {
				t.Helper()
				// Both wrappers started in A. The observed record owns the session.
				m := model.Manifest{Version: 1, ID: run, WorkspaceID: "ws", CWD: dir, NativeHome: a,
					Created: now.Add(-age), LaunchID: run, Profile: model.Profile{Engine: engine}}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(home, "sessions", "rollout-"+id+".jsonl")
				if engine == "claude" {
					path = providers.ClaudeTranscriptPath(home, dir, id)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := store.Write(run, "binding.json", providers.Binding{SessionID: id, Transcript: path}); err != nil {
					t.Fatal(err)
				}
				end := m.Created.Add(time.Second)
				if err := store.Write(run, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &end, EndReason: reason}); err != nil {
					t.Fatal(err)
				}
			}
			check := func(want ...string) {
				t.Helper()
				rows, err := endedRuns("ws", nil, now)
				if err != nil || !slices.Equal(runsOf(rows), want) {
					t.Fatalf("offered %v, want %v, err %v", runsOf(rows), want, err)
				}
				for _, row := range rows {
					if row.Session != id {
						t.Fatalf("wrong bound session: %+v", row)
					}
				}
			}
			add("older", a, cwd, model.EndPTYDRestart, 4*time.Minute)
			add("newer", b, cwd, model.EndPTYDRestart, 3*time.Minute)
			check("newer:ptyd_restart", "older:ptyd_restart")
			add("done-b", b, cwd, model.EndExit, 2*time.Minute)
			check("older:ptyd_restart")
			// A previously offered, now unreadable run keeps the same home key.
			dir, err := store.Dir("older")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			check("older:ptyd_restart")
			// A resume in another working directory through an alias still supersedes A.
			add("done-a", alias, t.TempDir(), model.EndExit, time.Minute)
			check()
		})
	}
}

func TestEndedRunsThroughParentOfLink(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	root, home := t.TempDir(), t.TempDir()
	child, link := filepath.Join(home, "child"), filepath.Join(root, "link")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, link); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, engine := range []string{"claude", "codex"} {
		for i, tc := range []struct{ run, recorded, want string }{
			{"original", link + "/..", home},
			{"copy", root, root},
		} {
			run := engine + "-" + tc.run
			m := model.Manifest{Version: 1, ID: run, LaunchID: run, WorkspaceID: engine, CWD: root,
				Created: now.Add(time.Duration(i-2) * time.Minute), NativeHome: tc.recorded, RootSessionID: "shared", Profile: model.Profile{Engine: engine}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			end := m.Created.Add(time.Second)
			if err := store.Write(run, "runtime.json", model.Runtime{LaunchID: run, Exited: &end, EndReason: model.EndPTYDRestart}); err != nil {
				t.Fatal(err)
			}
			if engine == "claude" {
				path := providers.ClaudeTranscriptPath(tc.want, root, m.RootSessionID)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got := BoundSession(m, resumableBinding(m, providers.BindExplicit(m))); got.Home != tc.want {
				t.Errorf("%s restored %q from %q, want %q", engine, tc.recorded, got.Home, tc.want)
			}
		}
		if rows, err := endedRuns(engine, nil, now); err != nil || len(rows) != 2 {
			t.Errorf("%s merged sessions from distinct homes: %v, %v", engine, runsOf(rows), err)
		}
	}
}
