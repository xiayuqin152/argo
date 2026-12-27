package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/sessions"
	"loom/internal/statefile"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestSessionReadOnlySnapshots(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, state := range []string{"cold-catalog", "warm-catalog", "cold-session"} {
			for _, action := range []string{"details", "transcript", "handoff"} {
				t.Run(engine+"/"+state+"/"+action, func(t *testing.T) {
					s, home := newVaultBodyCacheServer(t)
					t.Setenv("LOOM_CLI_PATH", filepath.Join(home, "no-cli-directory"))
					t.Setenv("SHELL", filepath.Join(home, "no-shell"))
					root := sessionRoot(t, &env{home: home}, "readonly")
					ws, err := workspacetest.Create(s.WS, "snapshot", []workspace.Root{{Path: root}})
					if err != nil {
						t.Fatal(err)
					}
					id := "11111111-2222-4333-8444-555555555555"
					native := filepath.Join(home, "."+engine)
					first, recent := "来源甲 首条\n😀", strings.Repeat("界", 12001)
					path := writeSessionReadOutput(t, engine, native, root, id, first, recent, "合成回复")
					index := filepath.Join(home, "index")
					s.sessions = sessions.New(sessions.Options{ClaudeHomes: []string{native}, CodexHomes: []string{native}, CacheDir: index})
					if state != "cold-session" {
						if err := s.sessions.Scan(context.Background()); err != nil {
							t.Fatal(err)
						}
						// The published snapshot is warm, its persistent cache is cold.
						// A new native byte makes any accidental Lookup rescan visible.
						if err := os.RemoveAll(index); err != nil {
							t.Fatal(err)
						}
						f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
						if err != nil {
							t.Fatal(err)
						}
						_, err = f.WriteString("{}\n")
						closeErr := f.Close()
						if err != nil || closeErr != nil {
							t.Fatalf("fixture append: %v %v", err, closeErr)
						}
					}
					// No live catalog calls: complete profiles work with no detector.
					config, _ := providers.ConfigPath()
					writeSnapshotJSON(t, config, map[string]any{"profiles": []model.Profile{{Name: "Fixture", Engine: engine, Command: "fixture-cli", NativeHome: native}}})
					cache := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "loom", "clis.json")
					if state == "warm-catalog" {
						if _, err := providers.RefreshCLIs(providers.CLIDirs(), cache); err != nil {
							t.Fatal(err)
						}
					}
					// Legacy workspace/run/task records force the quiet decoder paths.
					wsPath := filepath.Join(home, "workspaces.json")
					data, err := os.ReadFile(wsPath)
					if err != nil {
						t.Fatal(err)
					}
					var doc map[string]any
					if err := json.Unmarshal(data, &doc); err != nil {
						t.Fatal(err)
					}
					doc["version"] = 3
					writeSnapshotJSON(t, wsPath, doc)
					run := model.Manifest{Version: 1, ID: "saved-run", CWD: root, WorkspaceID: ws.ID, NativeHome: native, RootSessionID: id, Transcript: path,
						Profile: model.Profile{Name: "Fixture", Engine: engine, Command: "fixture-cli", NativeHome: native}, Title: "手动标题"}
					runDir, _ := store.Dir(run.ID)
					writeSnapshotJSON(t, filepath.Join(runDir, "manifest.json"), run)
					write(t, filepath.Join(runDir, "runtime.json"), `{"launch_id":"saved","pid":0}`)
					taskPath, _ := providers.TaskFile("synthetic-worker", "meta.json")
					writeSnapshotJSON(t, taskPath, map[string]any{"version": 0, "id": "synthetic-worker", "name": "合成 worker", "engine": engine, "session_id": id, "native_home": native, "run": run.ID, "status": providers.TaskRunning})
					rows, scan := s.sessions.Snapshot()
					source := sessions.SessionSource(sessions.Session{Engine: engine, ID: id, Home: native, Transcript: path})
					favorite, _ := filepath.Abs(filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "session-favorites.json"))
					writeSnapshotJSON(t, favorite, map[string]any{"version": 1, "sources": map[string]bool{source: true}})
					s.agents = newAgentHub(s)
					var spawn, login atomic.Int32
					s.PTY = &ptyd.Client{Socket: filepath.Join(home, "missing.sock"), Spawn: func() error { spawn.Add(1); return errors.New("no daemon allowed") }}
					s.LoginEnv = func() ([]string, error) { login.Add(1); return nil, errors.New("no login shell allowed") }
					s.TerminalEnv = func() []string { login.Add(1); return nil }
					before, warnings := previewFixtureFiles(t, home, os.Getenv("XDG_CONFIG_HOME")), statefile.Warnings()
					query := url.Values{"engine": {engine}, "ws": {ws.ID}, "source": {source}, "profile": {"Fixture"}}
					for range 2 {
						w := sessionReadOutputRequest(s, id, action, query)
						if state == "cold-session" {
							if w.Code != http.StatusNotFound {
								t.Fatalf("cold snapshot refreshed/inferred: %d %s", w.Code, w.Body)
							}
							continue
						}
						if w.Code != http.StatusOK {
							t.Fatalf("%s: %d %s", action, w.Code, w.Body)
						}
						var identity struct{ Source string }
						if err := json.Unmarshal(w.Body.Bytes(), &identity); err != nil || identity.Source != source || !utf8.Valid(w.Body.Bytes()) {
							t.Fatalf("selected source/Unicode lost: %s %v", w.Body, err)
						}
						if action == "details" {
							var got vaultDetails
							if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.FirstPrompt != first || got.FirstPromptTruncated || !got.RecentPromptTruncated || !got.PreviewTruncated || !got.Favorite || got.Profile != "Fixture" || got.ResumeCommand == "" || got.Deletable {
								t.Fatalf("detail output/holder changed: %s %v", w.Body, err)
							}
						} else if action == "transcript" {
							var got sessionPageView
							if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.Profile != "Fixture" || !strings.Contains(got.Title, "手动标题") || !strings.Contains(w.Body.String(), "合成回复") {
								t.Fatalf("transcript title/profile/text changed: %s %v", w.Body, err)
							}
						} else {
							var got handoffPreview
							if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.HasTranscript || got.Chars != utf8.RuneCountInString(got.Text) || !strings.Contains(got.Text, first) {
								t.Fatalf("handoff output changed: %s %v", w.Body, err)
							}
						}
						if !reflect.DeepEqual(before, previewFixtureFiles(t, home, os.Getenv("XDG_CONFIG_HOME"))) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
							t.Fatal("READONLY_SNAPSHOT_WRITE: native/cache/config/runtime or global warnings changed")
						}
					}
					afterRows, afterScan := s.sessions.Snapshot()
					if spawn.Load() != 0 || login.Load() != 0 || len(s.agents.runs) != 0 || !reflect.DeepEqual(rows, afterRows) || !reflect.DeepEqual(scan, afterScan) || !reflect.DeepEqual(before, previewFixtureFiles(t, home, os.Getenv("XDG_CONFIG_HOME"))) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
						t.Fatal("GET changed snapshot/files/warnings or started daemon/shell/run state")
					}
					t.Log("2 GETs: source/Unicode/truncation preserved; files/warnings/index generation unchanged; daemon/shell/hub starts=0")
				})
			}
		}
	}
}

func writeSnapshotJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(data))
}

func TestSessionDetailsSnapshotOwnership(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"retained-exit", "live-legacy", "live-corrupt", "cached-transcript", "external-shell", "saved-running-task"} {
		t.Run(mode, func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			t.Setenv("LOOM_CLI_PATH", filepath.Join(home, "no-cli-directory"))
			t.Setenv("SHELL", filepath.Join(home, "no-shell"))
			root := sessionRoot(t, &env{home: home}, "owner")
			id := "11111111-2222-4333-8444-555555555555"
			path := writeSessionReadOutput(t, "codex", filepath.Join(home, ".codex"), root, id, "首条", "最近", "回复")
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			rows, _ := s.sessions.Snapshot()
			sess := rows[0]
			config, _ := providers.ConfigPath()
			writeSnapshotJSON(t, config, map[string]any{"profiles": []model.Profile{{Name: "Fixture", Engine: "codex", Command: "fixture-cli"}}})
			m := model.Manifest{Version: 0, ID: "observed-run", CWD: root, RootSessionID: id, Transcript: path, NativeHome: sess.Home, Profile: model.Profile{Engine: "codex"}}
			dir, _ := store.Dir(m.ID)
			writeSnapshotJSON(t, filepath.Join(dir, "manifest.json"), m)
			if mode == "live-corrupt" {
				write(t, filepath.Join(dir, "manifest.json"), "{broken")
			}
			if mode == "saved-running-task" {
				task, _ := providers.TaskFile("saved-task", "meta.json")
				writeSnapshotJSON(t, task, map[string]any{"version": 0, "id": "saved-task", "name": "saved", "status": providers.TaskRunning, "engine": sess.Engine, "native_home": sess.Home, "session_id": id})
			}
			s.agents = newAgentHub(s)
			// Ownership probes use only synthetic peers; never enumerate the
			// user's native CLI processes or their transcript descriptors.
			previousOwner := providers.RegisterExternalSessionOwner(func(string, string, string, func(int) bool) (providers.ExternalSessionError, bool) {
				return providers.ExternalSessionError{}, false
			})
			t.Cleanup(func() { providers.RegisterExternalSessionOwner(previousOwner) })
			if mode == "cached-transcript" {
				m.RootSessionID, m.Transcript, m.NativeHome = "other-session", "", t.TempDir()
				s.agents.runs[m.ID] = &agentRun{manifest: m, snap: model.Snapshot{Agents: []model.Agent{{Source: path}}}}
			}
			meta, err := json.Marshal(agentMeta{Run: m.ID})
			if err != nil {
				t.Fatal(err)
			}
			info := ptyd.Info{ID: "observed-terminal", WS: "observed-workspace", Alive: mode != "retained-exit", Agent: meta}
			if mode == "external-shell" {
				info.Agent, info.PID = nil, 123
				previous := providers.RegisterExternalSessionOwner(func(engine, home, session string, _ func(int) bool) (providers.ExternalSessionError, bool) {
					if engine != sess.Engine || home != sess.Home || session != sess.ID {
						t.Error("external observation lost selected identity")
					}
					return providers.ExternalSessionError{PID: 456, Where: providers.OwnerArgoTerminal, Shell: info.PID}, true
				})
				t.Cleanup(func() { providers.RegisterExternalSessionOwner(previous) })
			}
			var lists atomic.Int32
			s.PTY = viewerR2Wire(t, false, func(req ptyd.Request) ptyd.Response {
				if req.Op != "list" {
					t.Errorf("unexpected terminal mutation/query: %s", req.Op)
					return ptyd.Response{Error: "only list allowed"}
				}
				lists.Add(1)
				if mode == "saved-running-task" {
					return ptyd.Response{OK: true}
				}
				return ptyd.Response{OK: true, Terminals: []ptyd.Info{info}}
			})
			before, warnings := previewFixtureFiles(t, home, os.Getenv("XDG_CONFIG_HOME")), statefile.Warnings()
			w := sessionReadOutputRequest(s, id, "details", url.Values{"engine": {"codex"}, "profile": {"Fixture"}, "source": {sessions.SessionSource(sess)}})
			var got vaultDetails
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil {
				t.Fatalf("details: %d %s", w.Code, w.Body)
			}
			wantTerminal := mode == "live-legacy" || mode == "cached-transcript" || mode == "external-shell"
			if (got.Terminal != "") != wantTerminal || wantTerminal && (got.Terminal != info.ID || got.TerminalWS != info.WS) || got.Deletable != (mode == "retained-exit") || !got.Deletable && got.DeleteBlockedReason == "" {
				t.Fatalf("ownership result: %s", w.Body)
			}
			wantEntries := 0
			if mode == "cached-transcript" {
				wantEntries = 1
			}
			after := previewFixtureFiles(t, home, os.Getenv("XDG_CONFIG_HOME"))
			if lists.Load() != 1 || len(s.agents.runs) != wantEntries || !reflect.DeepEqual(before, after) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
				for path, data := range after {
					if before[path] != data {
						t.Logf("changed fixture file: %s", path)
					}
				}
				t.Fatalf("details changed observation: lists=%d hub=%d->%d warnings=%+v->%+v", lists.Load(), wantEntries, len(s.agents.runs), warnings, statefile.Warnings())
			}
			t.Log(fmt.Sprintf("%s: one Unix list observation; exact terminal/workspace; no state/warning writes", mode))
		})
	}
}

func TestSessionReadOnlyInvalidState(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct{ state, action string }{
		{"future-favorite", "details"},
		{"workspace", "details"},
		{"workspace", "transcript"},
		{"workspace", "handoff"},
		{"task-groups", "handoff"},
	} {
		t.Run(tc.state+"/"+tc.action, func(t *testing.T) {
			s, home := newVaultBodyCacheServer(t)
			t.Setenv("LOOM_CLI_PATH", filepath.Join(home, "no-cli-directory"))
			t.Setenv("SHELL", filepath.Join(home, "no-shell"))
			root := sessionRoot(t, &env{home: home}, "invalid")
			config, _ := providers.ConfigPath()
			write(t, config, "{}")
			ws, err := workspacetest.Create(s.WS, "invalid", []workspace.Root{{Path: root}})
			if err != nil {
				t.Fatal(err)
			}
			id := "11111111-2222-4333-8444-555555555555"
			writeSessionReadOutput(t, "claude", filepath.Join(home, ".claude"), root, id, "首条", "最近", "回复")
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			if tc.state == "future-favorite" {
				write(t, filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "session-favorites.json"), `{"version":99,"sources":{}}`)
			} else {
				name := "workspaces.json"
				if tc.state == "task-groups" {
					name = "task-groups.json"
				}
				write(t, filepath.Join(home, name), "{broken")
			}
			before, warnings := previewFixtureFiles(t, home, os.Getenv("XDG_CONFIG_HOME")), statefile.Warnings()
			w := sessionReadOutputRequest(s, id, tc.action, url.Values{"engine": {"claude"}, "ws": {ws.ID}})
			if w.Code < 400 || w.Body.Len() == 0 {
				t.Fatalf("invalid state was inferred as readable: %d %s", w.Code, w.Body)
			}
			if !reflect.DeepEqual(before, previewFixtureFiles(t, home, os.Getenv("XDG_CONFIG_HOME"))) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
				t.Fatal("refusal changed/quarantined state or published health warnings")
			}
			t.Log("invalid state returned an explicit error; files and global warnings unchanged")
		})
	}
}
