package restore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// Chat's session-pinned restore shares the v2 manifest with LD snapshots and
// report readers. A late snapshot update must survive commit and rollback.
func TestReopenWithContextSessionPreservesLeadSnapshot(t *testing.T) {
	for _, outcome := range []string{"success", "launch-failure", "session-changed", "home-changed"} {
		t.Run(outcome, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			root, home := t.TempDir(), t.TempDir()
			s, st, _ := newTestService(t, root)
			ws, err := workspacetest.Create(st, "snapshot restore", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
			if err != nil {
				t.Fatal(err)
			}
			cli := filepath.Join(t.TempDir(), "fixture-claude")
			if err := os.WriteFile(cli, []byte("fixture: never executed\n"), 0700); err != nil {
				t.Fatal(err)
			}
			m := model.Manifest{Version: 2, ID: store.NewID(), CWD: root, WorkspaceID: ws.ID,
				NativeHome: home, RootSessionID: "native-original", LaunchID: "old-launch", TeamID: "saved-team",
				Leader: true, LeadPromptHash: "initial-template",
				LeadPrompt: &model.LeadPromptSnapshot{Text: "initial LD template", Source: providers.LeadCustom},
				Profile:    model.Profile{Name: "Saved", Engine: "claude", Command: "fixture-claude", Path: cli, NativeHome: home}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			transcript := providers.ClaudeTranscriptPath(home, root, m.RootSessionID)
			if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(transcript, []byte("{\"type\":\"user\"}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			latest := &model.LeadPromptSnapshot{Text: "current saved LD template 中文", Source: providers.LeadCustom}
			lock, locks := s.o.WithManifest, 0
			s.o.WithManifest = func(run string, fn func() error) error {
				return lock(run, func() error {
					locks++
					if locks == 1 {
						cur, err := store.Manifest(run)
						if err != nil {
							return err
						}
						cur.LeadPrompt, cur.LeadPromptHash = latest, "current-template"
						if err := store.Write(run, "manifest.json", cur); err != nil {
							return err
						}
						switch outcome {
						case "session-changed":
							if err := store.Write(run, "binding.json", providers.Binding{SessionID: "native-other", Transcript: transcript}); err != nil {
								return err
							}
						case "home-changed":
							other := providers.ClaudeTranscriptPath(t.TempDir(), root, m.RootSessionID)
							if err := os.MkdirAll(filepath.Dir(other), 0700); err != nil {
								return err
							}
							if err := os.WriteFile(other, []byte("{\"type\":\"user\"}\n"), 0600); err != nil {
								return err
							}
							if err := store.Write(run, "binding.json", providers.Binding{SessionID: m.RootSessionID, Transcript: other}); err != nil {
								return err
							}
						}
					}
					return fn()
				})
			}
			launches := 0
			launchFailure := errors.New("fixture launch failed")
			s.o.Launch = func(lm model.Manifest, _, _, _, _ string, _, _ int, _ ...bool) (ptyd.Info, error) {
				launches++
				if !reflect.DeepEqual(lm.LeadPrompt, latest) || !lm.Leader || lm.TeamID != m.TeamID ||
					lm.ID != m.ID || lm.WorkspaceID != ws.ID || !lm.Resume || lm.RootSessionID != m.RootSessionID {
					t.Fatalf("launch lost current LD/native/team identity: %+v", lm)
				}
				args, err := providers.LaunchArgs(lm, "/bin/argo")
				if err != nil || !strings.Contains(strings.Join(args, " "), latest.Text) {
					t.Fatalf("launch did not consume current template: %q %v", args, err)
				}
				if outcome == "launch-failure" {
					return ptyd.Info{}, launchFailure
				}
				return ptyd.Info{ID: "replacement"}, nil
			}
			target := m.Profile
			target.Name, target.Args = "Selected", []string{"--model", "selected-model"}
			_, resumed, err := s.ReopenWithContextSession(ws.ID, m.ID, "root:"+root, "", 80, 24, &target, model.CodexContextUpdate{}, BoundSession(m, providers.BindExplicit(m)))
			switch outcome {
			case "success":
				if err != nil || !resumed || launches != 1 {
					t.Fatalf("restore: resumed=%v launches=%d err=%v", resumed, launches, err)
				}
			case "launch-failure":
				if !errors.Is(err, launchFailure) || launches != 1 {
					t.Fatalf("launch failure: launches=%d err=%v", launches, err)
				}
			case "session-changed", "home-changed":
				if !errors.Is(err, ErrSessionChanged) || launches != 0 {
					t.Fatalf("changed session: launches=%d err=%v", launches, err)
				}
			}
			saved, err := store.Manifest(m.ID)
			if err != nil || saved.Version != 2 || !saved.Leader || saved.TeamID != m.TeamID ||
				saved.WorkspaceID != m.WorkspaceID || saved.LeadPromptHash != "current-template" || !reflect.DeepEqual(saved.LeadPrompt, latest) {
				t.Fatalf("persisted snapshot/identity changed: %+v %v", saved, err)
			}
			if outcome == "success" {
				if saved.LaunchID == m.LaunchID || !reflect.DeepEqual(saved.Profile, target) {
					t.Fatalf("selected launch was not committed: %+v", saved)
				}
			} else if saved.LaunchID != m.LaunchID || !reflect.DeepEqual(saved.Profile, m.Profile) {
				t.Fatalf("unsuccessful restore changed launch/profile: %+v", saved)
			}
			dir, _ := store.Dir(m.ID)
			path := filepath.Join(dir, "manifest.json")
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			quiet, quietErr := store.ManifestReadOnly(m.ID)
			bounded, n, boundedErr := store.ManifestLimited(m.ID, 1<<20)
			after, readErr := os.ReadFile(path)
			if quietErr != nil || boundedErr != nil || readErr != nil || n != int64(len(before)) ||
				!reflect.DeepEqual(quiet, saved) || !reflect.DeepEqual(bounded, saved) || !bytes.Equal(before, after) {
				t.Fatalf("report read modes changed snapshot/bytes: quiet=%v bounded=%v read=%v bytes=%d", quietErr, boundedErr, readErr, n)
			}
		})
	}
}
