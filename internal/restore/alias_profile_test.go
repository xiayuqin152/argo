package restore

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// Alias/function profiles have no file to resolve. Reopen must reach the same
// launch callback as file profiles without running a shell or a native CLI.
func TestReopenSavedAliasProfile(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		for _, outcome := range []string{"resume", "switch", "launch-failure", "missing-saved-file", "missing-selected-file", "session-changed"} {
			t.Run(engine+"/"+outcome, func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				t.Setenv("XDG_CONFIG_HOME", t.TempDir())
				t.Setenv("XDG_CACHE_HOME", "disabled-alias-fixture-cache")
				t.Setenv("LOOM_CLI_PATH", t.TempDir())
				t.Setenv("SHELL", filepath.Join(t.TempDir(), "no-shell"))
				root, home := t.TempDir(), t.TempDir()
				s, st, _ := newTestService(t, root)
				ws, err := workspacetest.Create(st, "saved alias", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
				if err != nil {
					t.Fatal(err)
				}
				m := model.Manifest{Version: 2, ID: store.NewID(), Created: time.Now().UTC(), CWD: root, WorkspaceID: ws.ID,
					NativeHome: home, RootSessionID: store.UUID(), LaunchID: "saved-launch", TeamID: "saved-team", Leader: true,
					LeadPromptHash: "saved-template", LeadPrompt: &model.LeadPromptSnapshot{Text: "saved LD template", Source: providers.LeadCustom},
					Profile: model.Profile{Name: "Saved", Engine: engine, Command: "fixture-ld-function", NativeHome: home, Alias: true,
						Args: []string{"--model", "saved-model"}}}
				if engine == "claude" {
					m.Profile.Args = append(m.Profile.Args, "--append-system-prompt", "saved user instructions")
					m.Profile.FallbackModels = []string{"saved-fallback"}
					m.Transcript = providers.ClaudeTranscriptPath(home, root, m.RootSessionID)
				} else {
					window, compact := int64(1200), int64(900)
					m.CodexContext = &model.CodexContext{WindowTokens: &window, AutoCompactTokens: &compact}
					m.Profile.Args = append(m.Profile.Args, "-c", `developer_instructions="saved user instructions"`)
					m.Transcript = filepath.Join(home, "sessions", "rollout-"+m.RootSessionID+".jsonl")
				}
				if err := os.MkdirAll(filepath.Dir(m.Transcript), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(m.Transcript, []byte("{\"type\":\"user\"}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if outcome == "missing-saved-file" {
					m.Profile.Alias = false
					m.Profile.Command = filepath.Join(t.TempDir(), "missing-file-cli")
				}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				dir, _ := store.Dir(m.ID)
				manifest := filepath.Join(dir, "manifest.json")
				before, err := os.ReadFile(manifest)
				if err != nil {
					t.Fatal(err)
				}
				want := m
				var target *model.Profile
				update := model.CodexContextUpdate{}
				if outcome == "switch" || outcome == "launch-failure" || outcome == "missing-selected-file" {
					p := m.Profile
					p.Name, p.Command = "Selected", "fixture-selected-function"
					p.Args = append([]string(nil), p.Args...)
					p.Args[1] = "selected-model"
					if outcome == "missing-selected-file" {
						p.Alias, p.Command = false, filepath.Join(t.TempDir(), "missing-selected-cli")
					}
					target, want.Profile = &p, p
					if engine == "codex" {
						window := int64(1500)
						want.CodexContext = &model.CodexContext{WindowTokens: &window}
						update = model.CodexContextUpdate{Present: true, Value: want.CodexContext}
					}
				}
				expectedSession := BoundSession(m, providers.BindExplicit(m))
				if outcome == "session-changed" {
					expectedSession.ID = store.UUID()
				}
				launches := 0
				launchErr := errors.New("fixture launch failed")
				s.o.Launch = func(got model.Manifest, cli, workspaceID, cwd, context string, cols, rows int, _ ...bool) (ptyd.Info, error) {
					launches++
					if cli != want.Profile.Command || workspaceID != ws.ID || cwd != root || context != "root:"+root || cols != 80 || rows != 24 {
						t.Fatalf("lost alias command or placement: cli=%q workspace=%q cwd=%q context=%q size=%dx%d", cli, workspaceID, cwd, context, cols, rows)
					}
					if !reflect.DeepEqual(got.Profile, want.Profile) || !reflect.DeepEqual(got.CodexContext, want.CodexContext) ||
						!reflect.DeepEqual(got.LeadPrompt, m.LeadPrompt) || got.LeadPromptHash != m.LeadPromptHash ||
						!got.Leader || got.TeamID != m.TeamID || got.Autonomy != m.Autonomy || got.ID != m.ID ||
						!got.Resume || got.RootSessionID != m.RootSessionID || got.LaunchID == m.LaunchID {
						t.Fatalf("lost saved launch metadata: %+v", got)
					}
					args, err := providers.LaunchArgs(got, "/fixture/argo")
					if err != nil {
						t.Fatal(err)
					}
					flat := strings.Join(args, " ")
					parts := []string{"--model " + want.Profile.Args[1], "saved user instructions", m.LeadPrompt.Text}
					if engine == "claude" {
						parts = append(parts, "--fallback-model saved-fallback", "--resume "+m.RootSessionID)
					} else {
						parts = append(parts, "resume "+m.RootSessionID)
						if outcome == "resume" {
							parts = append(parts, "model_context_window=1200", "model_auto_compact_token_limit=900")
						} else {
							parts = append(parts, "model_context_window=1500")
							if strings.Contains(flat, "model_auto_compact_token_limit=") {
								t.Fatal("explicit context replacement retained old compaction threshold")
							}
						}
					}
					for _, part := range parts {
						if !strings.Contains(flat, part) {
							t.Fatalf("launch argv lost %q", part)
						}
					}
					if outcome == "launch-failure" {
						return ptyd.Info{}, launchErr
					}
					return ptyd.Info{ID: "replacement"}, nil
				}
				_, resumed, reopenErr := s.ReopenWithContextSession(ws.ID, m.ID, "root:"+root, "", 80, 24, target, update, expectedSession)
				switch outcome {
				case "resume", "switch":
					if reopenErr != nil || !resumed || launches != 1 {
						t.Fatalf("alias reopen: resumed=%t launches=%d err=%v", resumed, launches, reopenErr)
					}
					saved, err := store.Manifest(m.ID)
					want.LaunchID = saved.LaunchID
					if err != nil || saved.LaunchID == m.LaunchID || !reflect.DeepEqual(saved, want) {
						t.Fatalf("saved launch lost metadata: %+v err=%v", saved, err)
					}
					return
				case "launch-failure":
					if !errors.Is(reopenErr, launchErr) || launches != 1 {
						t.Fatalf("failure did not reach launch: launches=%d err=%v", launches, reopenErr)
					}
				case "session-changed":
					if !errors.Is(reopenErr, ErrSessionChanged) || launches != 0 {
						t.Fatalf("changed session was accepted: launches=%d err=%v", launches, reopenErr)
					}
				default:
					if reopenErr == nil || !strings.Contains(reopenErr.Error(), "未安装或不在 PATH 中") || launches != 0 {
						t.Fatalf("missing file was accepted: launches=%d err=%v", launches, reopenErr)
					}
				}
				after, err := os.ReadFile(manifest)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("failed reopen changed saved manifest: %v", err)
				}
			})
		}
	}
}
