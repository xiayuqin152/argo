package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestSessionResumePreviewRequiresEngine(t *testing.T) {
	for _, engine := range []string{"", "other", "Codex", " "} {
		t.Run("engine="+engine, func(t *testing.T) {
			// No dependencies: invalid input must fail before any snapshot read.
			response := resumePreviewRequest(&Server{}, "unique-id", url.Values{"ws": {"fixture"}, "engine": {engine}})
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "需要 engine=codex|claude") || strings.Contains(response.Body.String(), `"summary"`) {
				t.Fatalf("missing/invalid engine accepted: %d %s", response.Code, response.Body.String())
			}
		})
	}
}

func TestSessionResumePreviewSnapshotOnly(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		for _, state := range []string{"stale", "cold-session", "cold-catalog", "cold-login", "unwired-login", "login-without-path"} {
			t.Run(engine+"/"+state, func(t *testing.T) {
				s, body, id, previous, current := savedPreviewFixture(t, engine)
				previous.Leader, previous.CodexContext, previous.Autonomy = false, nil, providers.AutonomyReadonly
				if state == "cold-catalog" {
					previous.WorkspaceID = "untrusted-workspace"
					configPath, _ := providers.ConfigPath()
					if err := os.WriteFile(configPath, []byte(`{"profiles":[]}`), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := store.Write(previous.ID, "manifest.json", previous); err != nil {
					t.Fatal(err)
				}
				cache := t.TempDir()
				s.sessions = sessions.New(sessions.Options{ClaudeHomes: []string{previous.NativeHome}, CodexHomes: []string{previous.NativeHome}, CacheDir: cache})
				if state != "cold-session" {
					if err := s.sessions.Scan(context.Background()); err != nil {
						t.Fatal(err)
					}
					// The native record is newer than the published index. A Lookup
					// would rescan and rewrite the session cache; preview must not.
					f, err := os.OpenFile(previous.Transcript, os.O_APPEND|os.O_WRONLY, 0600)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.WriteString("{}\n")
					closeErr := f.Close()
					if err != nil || closeErr != nil {
						t.Fatalf("fixture append: %v %v", err, closeErr)
					}
				}
				get, last, terminal, peek := 0, 0, 0, 0
				s.LoginEnv = func() ([]string, error) { get++; return nil, nil }
				s.LoginEnvLast = func() ([]string, bool) { last++; return nil, false }
				s.TerminalEnv = func() []string { terminal++; return nil }
				s.LoginEnvPeek = func() ([]string, bool) {
					peek++
					if state == "cold-login" {
						return nil, false
					}
					if state == "login-without-path" {
						return []string{"PRIVATE_ENV=fixture-secret"}, true
					}
					return []string{"PATH=" + os.Getenv("PATH"), "PRIVATE_ENV=fixture-secret"}, true
				}
				if state == "unwired-login" {
					s.LoginEnvPeek = nil
				}
				rowsBefore, statusBefore := s.sessions.Snapshot()
				pathBefore := os.Getenv("PATH")
				filesBefore := previewFixtureFiles(t, cache, os.Getenv("XDG_STATE_HOME"), os.Getenv("XDG_CONFIG_HOME"))
				query := url.Values{"ws": {body.WS}, "engine": {engine}}
				if state == "stale" {
					query.Set("profile", current.Name) // exercises CachedCatalog
				}
				for range 3 {
					response := resumePreviewRequest(s, id, query)
					if state == "stale" {
						if response.Code != http.StatusOK {
							t.Fatalf("existing snapshot refused: %d %s", response.Code, response.Body.String())
						}
						var result struct{ Summary sessionResumePreview }
						if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
							t.Fatal(err)
						}
						p := result.Summary
						if p.TrustedRunID != previous.ID || p.Transcript != previous.Transcript || p.Autonomy != providers.AutonomyReadonly || p.LaunchModel != "current-model" || !strings.Contains(strings.Join(p.Notes, " "), "可运行状态未知") {
							t.Fatalf("snapshot provenance/unknown status lost: %+v", p)
						}
					} else if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "无法确认") || strings.Contains(response.Body.String(), `"summary"`) {
						t.Fatalf("missing snapshot inferred: %d %s", response.Code, response.Body.String())
					}
					if strings.Contains(response.Body.String(), "fixture-secret") {
						t.Fatal("login environment leaked")
					}
				}
				rowsAfter, statusAfter := s.sessions.Snapshot()
				if get != 0 || last != 0 || terminal != 0 || os.Getenv("PATH") != pathBefore || !reflect.DeepEqual(rowsBefore, rowsAfter) || !reflect.DeepEqual(statusBefore, statusAfter) {
					t.Fatalf("preview side effects: LoginEnv=%d Last=%d TerminalEnv=%d generation=%d->%d", get, last, terminal, statusBefore.Generation, statusAfter.Generation)
				}
				if !reflect.DeepEqual(filesBefore, previewFixtureFiles(t, cache, os.Getenv("XDG_STATE_HOME"), os.Getenv("XDG_CONFIG_HOME"))) {
					t.Fatal("preview wrote a session cache, configuration or run record")
				}
				t.Logf("3 GETs: LoginEnv=%d Last=%d TerminalEnv=%d Peek=%d session generation delta=0 file writes=0 PATH mutations=0", get, last, terminal, peek)
			})
		}
	}
}

func TestSessionResumePreviewPersistedStateReadOnly(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		for _, state := range []string{"saved", "new-tab", "no-trusted-run", "corrupt-run", "corrupt-task-groups"} {
			t.Run(engine+"/"+state, func(t *testing.T) {
				s, body, id, previous, _ := savedPreviewFixture(t, engine)
				wsDir := t.TempDir()
				wsPath := filepath.Join(wsDir, "workspaces.json")
				s.WS = workspace.OpenAt(wsPath)
				ws, err := workspacetest.Create(s.WS, "readonly", []workspace.Root{{Path: previous.CWD, Kind: workspace.KindFolder}})
				if err != nil {
					t.Fatal(err)
				}
				body.WS, previous.WorkspaceID = ws.ID, ws.ID
				previous.Version, previous.LeadPrompt = 1, nil
				if state == "no-trusted-run" {
					previous.WorkspaceID = "untrusted-workspace"
				}
				data, err := json.Marshal(previous)
				if err != nil {
					t.Fatal(err)
				}
				dir, err := store.Dir(previous.ID)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0600); err != nil {
					t.Fatal(err)
				}
				var workspaceDoc map[string]json.RawMessage
				data, err = os.ReadFile(wsPath)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(data, &workspaceDoc); err != nil {
					t.Fatal(err)
				}
				workspaceDoc["version"] = json.RawMessage("3")
				data, _ = json.Marshal(workspaceDoc)
				if err := os.WriteFile(wsPath, data, 0600); err != nil {
					t.Fatal(err)
				}
				if state == "corrupt-run" {
					broken, _ := store.Dir("broken-fixture")
					if err := os.MkdirAll(broken, 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(broken, "manifest.json"), []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if state == "corrupt-task-groups" {
					if err := os.WriteFile(filepath.Join(wsDir, "task-groups.json"), []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				before := previewFixtureFiles(t, wsDir, os.Getenv("XDG_STATE_HOME"), os.Getenv("XDG_CONFIG_HOME"))
				syncs := store.Syncs()
				query := url.Values{"ws": {body.WS}, "engine": {engine}, "context": {"root:" + previous.CWD}}
				if state == "new-tab" {
					query.Set("newTab", "1")
				}
				response := resumePreviewRequest(s, id, query)
				if strings.HasPrefix(state, "corrupt-") {
					if response.Code < 400 || strings.Contains(response.Body.String(), `"summary"`) {
						t.Fatalf("unreadable evidence accepted: %d %s", response.Code, response.Body.String())
					}
				} else if response.Code != http.StatusOK {
					t.Fatalf("legacy snapshot refused: %d %s", response.Code, response.Body.String())
				}
				if !reflect.DeepEqual(before, previewFixtureFiles(t, wsDir, os.Getenv("XDG_STATE_HOME"), os.Getenv("XDG_CONFIG_HOME"))) || store.Syncs() != syncs {
					t.Fatal("preview migrated/quarantined persisted state")
				}
				t.Log("workspace/task groups/manifests: migration writes=0, quarantine writes=0, fsync delta=0")
			})
		}
	}
}

func previewFixtureFiles(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range roots {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			files[path] = info.Mode().String() + "|" + info.ModTime().String() + "|" + string(data)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func TestSessionResumePreviewDuplicateSourceSnapshot(t *testing.T) {
	for _, engine := range []string{"codex", "claude"} {
		t.Run(engine, func(t *testing.T) {
			s, body, id, previous, _ := savedPreviewFixture(t, engine)
			data, err := os.ReadFile(previous.Transcript)
			if err != nil {
				t.Fatal(err)
			}
			duplicate := filepath.Join(filepath.Dir(previous.Transcript), "duplicate-"+filepath.Base(previous.Transcript))
			if err := os.WriteFile(duplicate, data, 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.sessions.Scan(context.Background()); err != nil {
				t.Fatal(err)
			}
			rows, _ := s.sessions.Snapshot()
			if len(rows) != 2 {
				t.Fatalf("duplicate fixture rows: %d", len(rows))
			}
			for _, source := range []string{"", sessions.SessionSource(rows[0])} {
				response := resumePreviewRequest(s, id, url.Values{"ws": {body.WS}, "engine": {engine}, "source": {source}})
				want := "多个来源"
				if source != "" {
					want = "同一原生会话目录"
				}
				if response.Code < 400 || !strings.Contains(response.Body.String(), want) || strings.Contains(response.Body.String(), `"summary"`) {
					t.Fatalf("duplicate source accepted: %d %s", response.Code, response.Body.String())
				}
			}
		})
	}
}
