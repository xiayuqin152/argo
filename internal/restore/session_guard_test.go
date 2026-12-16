package restore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/ptyd"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestReopenWorkspaceAlias(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			root, other, home := paths.Canonical(t.TempDir()), paths.Canonical(t.TempDir()), t.TempDir()
			alias := filepath.Join(t.TempDir(), "checkout")
			point := func(target string) {
				t.Helper()
				must(os.Symlink(target, alias+".new"))
				must(os.Rename(alias+".new", alias))
			}
			point(root)
			s, st, _ := newTestService(t, alias)
			ws, err := workspacetest.Create(st, "linked", []workspace.Root{{Path: alias}})
			must(err)
			id := store.UUID()
			file := filepath.Join(home, "sessions", "rollout-"+id+".jsonl")
			record := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q}}`, id, root)
			if engine == "claude" {
				file = providers.ClaudeTranscriptPath(home, root, id)
				// A tool can change the tail cwd without moving the CLI.
				record = fmt.Sprintf(`{"sessionId":%q,"cwd":%q}
{"sessionId":%q,"cwd":%q}`, id, root, id, other)
			}
			must(os.MkdirAll(filepath.Dir(file), 0700))
			must(os.WriteFile(file, []byte(record+"\n"), 0600))
			m := model.Manifest{Version: 2, ID: store.NewID(), WorkspaceID: ws.ID, CWD: alias, NativeHome: home,
				LaunchID: "original", Profile: model.Profile{Engine: engine, Command: "sh", Path: "/bin/sh"}}
			must(store.Create(m))
			must(store.Write(m.ID, "binding.json", providers.Binding{SessionID: id, Transcript: file}))
			var launched string
			s.o.Launch = func(got model.Manifest, _, _, cwd, context string, _, _ int, _ ...bool) (ptyd.Info, error) {
				if got.CWD != cwd || got.RootSessionID != id || got.Transcript != file || context != "root:"+alias {
					t.Fatalf("wrong launch: %+v cwd=%q context=%q", got, cwd, context)
				}
				launched = cwd
				return ptyd.Info{ID: "fixture"}, nil
			}
			refuse := func(want error) {
				t.Helper()
				_, resumed, err := s.Reopen(ws.ID, m.ID, "", "", 80, 24, nil)
				if !errors.Is(err, want) || resumed || launched != "" {
					t.Fatalf("unsafe restore: launched=%q resumed=%t err=%v", launched, resumed, err)
				}
				if saved, err := store.Manifest(m.ID); err != nil || !reflect.DeepEqual(saved, m) {
					t.Fatalf("refusal changed manifest: %+v %v", saved, err)
				}
			}
			point(other)
			refuse(ErrSessionChanged)
			if Resumable(m) {
				t.Fatal("restart preflight accepted a different checkout")
			}
			must(os.Remove(alias))
			must(os.Mkdir(alias, 0700))
			refuse(ErrSessionChanged) // regular directory replacing the link
			must(os.Remove(alias))
			point(root)
			must(os.Rename(root, root+".offline"))
			refuse(os.ErrNotExist)
			if Resumable(m) {
				t.Fatal("restart preflight accepted an offline workspace")
			}
			// Resolving the historical path again would follow this new link too.
			must(os.Symlink(other, root))
			refuse(ErrSessionChanged)
			must(os.Remove(root))
			must(os.Rename(root+".offline", root))
			must(os.Remove(file))
			refuse(ErrSessionChanged) // losing a bound transcript must not start fresh through the alias
			must(os.WriteFile(file, []byte("{}\n"), 0600))
			refuse(ErrSessionChanged)
			must(os.WriteFile(file, []byte(strings.ReplaceAll(record, id, store.UUID())+"\n"), 0600))
			refuse(ErrSessionChanged)
			must(os.WriteFile(file, []byte(record+"\n"), 0600))
			explicit := m
			explicit.Resume, explicit.CWD = true, other
			if !Resumable(m) || !Resumable(explicit) {
				t.Fatal("lost original checkout or explicitly selected resume directory")
			}
			lock := s.o.WithManifest
			s.o.WithManifest = func(run string, f func() error) error {
				point(other)
				return lock(run, f)
			}
			refuse(ErrSessionChanged)
			point(root)
			s.o.WithManifest = func(run string, f func() error) error {
				err := lock(run, f)
				point(other) // between commit and launch
				return err
			}
			if _, resumed, err := s.Reopen(ws.ID, m.ID, "", "", 80, 24, nil); err != nil || !resumed || launched != root {
				t.Fatalf("reconnected restore: launched=%q resumed=%t err=%v", launched, resumed, err)
			}
			if saved, err := store.Manifest(m.ID); err != nil || saved.CWD != alias {
				t.Fatalf("restore lost saved workspace spelling: %q err=%v", saved.CWD, err)
			}
		})
	}
}

func TestReopenUsesCheckedBinding(t *testing.T) {
	for _, engine := range []string{"claude", "codex"} {
		modes := []string{"stable", "launch-failed", "rebound-before-commit", "first-binding-before-commit", "workspace-moved", "unknown-home"}
		if engine == "claude" {
			modes = append(modes, "worktree-hook")
		}
		for _, mode := range modes {
			t.Run(engine+"/"+mode, func(t *testing.T) {
				t.Setenv("XDG_STATE_HOME", t.TempDir())
				root, oldHome, newHome := t.TempDir(), t.TempDir(), t.TempDir()
				s, st, _ := newTestService(t, root)
				ws, err := workspacetest.Create(st, "reopen binding", []workspace.Root{{Path: root, Kind: workspace.KindFolder}})
				if err != nil {
					t.Fatal(err)
				}
				sid := store.UUID()
				makeBinding := func(home string) providers.Binding {
					t.Helper()
					file := filepath.Join(home, "sessions", "rollout-"+sid+".jsonl")
					if engine == "claude" {
						file = providers.ClaudeTranscriptPath(home, root, sid)
					}
					if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(file, []byte("{}\n"), 0600); err != nil {
						t.Fatal(err)
					}
					return providers.Binding{SessionID: sid, Transcript: file}
				}
				original, rebound := makeBinding(oldHome), makeBinding(newHome)
				m := model.Manifest{Version: 1, ID: store.NewID(), WorkspaceID: ws.ID, CWD: root,
					RootSessionID: sid, NativeHome: oldHome, Transcript: original.Transcript, LaunchID: "old-launch",
					Profile: model.Profile{Name: engine, Engine: engine, Command: "sh", Path: "/bin/sh"}}
				if mode == "first-binding-before-commit" {
					m.RootSessionID, m.Transcript = "", ""
				}
				if mode == "unknown-home" {
					// An old transcript without a native layout cannot give
					// meaning to a home relative to an unknown login cwd.
					m.NativeHome, m.Transcript = "relative", filepath.Join(root, sid+".jsonl")
					if err := os.WriteFile(m.Transcript, []byte("{}\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
				wantChecks := []string{paths.Canonical(newHome)}
				switch mode {
				case "rebound-before-commit":
					wantChecks = []string{paths.Canonical(oldHome)}
				case "first-binding-before-commit", "unknown-home":
					wantChecks = nil
				default:
					observed := rebound
					if mode == "worktree-hook" {
						observed.Transcript = filepath.Join(newHome, "projects", "-other-worktree", sid+".jsonl")
					}
					if err := store.Write(m.ID, "binding.json", observed); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "workspace-moved" || mode == "rebound-before-commit" || mode == "first-binding-before-commit" {
					lock := s.o.WithManifest
					s.o.WithManifest = func(run string, fn func() error) error {
						return lock(run, func() error {
							if mode == "workspace-moved" {
								moved := m
								moved.WorkspaceID = "another-workspace"
								if err := store.Write(run, "manifest.json", moved); err != nil {
									return err
								}
							} else if err := store.Write(run, "binding.json", rebound); err != nil {
								return err
							}
							return fn()
						})
					}
				}
				var checked []string
				owner := providers.RegisterExternalSessionOwner(func(eng, home, id string, _ func(int) bool) (providers.ExternalSessionError, bool) {
					if eng == engine && id == sid {
						checked = append(checked, home)
					}
					return providers.ExternalSessionError{}, false
				})
				t.Cleanup(func() { providers.RegisterExternalSessionOwner(owner) })
				var launches []model.Manifest
				launchErr := errors.New("fixture launch failed")
				s.o.Launch = func(lm model.Manifest, _, _, _, _ string, _, _ int, _ ...bool) (ptyd.Info, error) {
					launches = append(launches, lm)
					if mode == "launch-failed" {
						return ptyd.Info{}, launchErr
					}
					return ptyd.Info{ID: "reopened"}, nil
				}
				_, resumed, err := s.Reopen(ws.ID, m.ID, "", "", 80, 24, nil)
				if !reflect.DeepEqual(checked, wantChecks) {
					t.Fatalf("ownership checked homes %q, want %q", checked, wantChecks)
				}
				wantLaunch, wantHome := m.LaunchID, m.NativeHome
				switch mode {
				case "stable", "worktree-hook":
					if err != nil || !resumed || len(launches) != 1 {
						t.Fatalf("stable reopen: resumed=%t launches=%d err=%v", resumed, len(launches), err)
					}
					got := launches[0]
					if !got.Resume || got.RootSessionID != sid || got.NativeHome != paths.Canonical(newHome) || got.Transcript != rebound.Transcript || got.LaunchID == m.LaunchID {
						t.Fatalf("launch used the wrong binding: %+v", got)
					}
					wantLaunch, wantHome = got.LaunchID, got.NativeHome
				case "launch-failed":
					if !errors.Is(err, launchErr) || resumed || len(launches) != 1 || launches[0].Transcript != rebound.Transcript {
						t.Fatalf("wrong failed launch: %+v %v", launches, err)
					}
				case "workspace-moved", "unknown-home":
					if err == nil || resumed || len(launches) != 0 {
						t.Fatalf("restored with %s: %+v %v", mode, launches, err)
					}
				default:
					if !errors.Is(err, ErrSessionChanged) || resumed || len(launches) != 0 {
						t.Fatalf("late rebind: resumed=%t launches=%d err=%v", resumed, len(launches), err)
					}
				}
				saved, err := store.Manifest(m.ID)
				if err != nil || saved.LaunchID != wantLaunch || saved.NativeHome != wantHome || saved.Transcript != m.Transcript || saved.RootSessionID != m.RootSessionID {
					t.Fatalf("stored launch identity changed unexpectedly: %+v %v", saved, err)
				}
			})
		}
	}
}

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
	writeTranscript := func(home, session string) string {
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
	oldPath := writeTranscript(home, original)
	lock := s.o.WithManifest
	launches := 0
	s.o.Launch = func(model.Manifest, string, string, string, string, int, int, ...bool) (ptyd.Info, error) {
		launches++
		return ptyd.Info{ID: "unexpected"}, nil
	}
	target := m.Profile
	for _, moved := range []providers.Binding{
		{SessionID: other, Transcript: writeTranscript(home, other)},
		{SessionID: original, Transcript: writeTranscript(t.TempDir(), original)},
	} {
		if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: original, Transcript: oldPath}); err != nil {
			t.Fatal(err)
		}
		s.o.WithManifest = func(run string, fn func() error) error {
			// A late hook can move the binding after the first session check.
			if err := store.Write(run, "binding.json", moved); err != nil {
				return err
			}
			return lock(run, fn)
		}
		_, _, err = s.ReopenWithContextSession(ws.ID, m.ID, "root:"+root, "", 80, 24, &target, model.CodexContextUpdate{}, BoundSession(m, providers.BindExplicit(m)))
		if !errors.Is(err, ErrSessionChanged) || launches != 0 {
			t.Fatalf("commit accepted a changed native session: %+v err=%v launches=%d", moved, err, launches)
		}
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
	if _, _, err := s.ReopenWithContextSession(ws.ID, m.ID, "root:"+root, "", 80, 24, &target, model.CodexContextUpdate{}, SessionKey{}); err == nil || len(launched) != 0 {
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
