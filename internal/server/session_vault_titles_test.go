package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/sessions"
)

func TestNativeTitleCacheUpgradeKeepsManualOverride(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "claude")
	cache := filepath.Join(base, "cache")
	opts := sessions.Options{ClaudeHomes: []string{home}, CodexHomes: []string{filepath.Join(base, "codex")}, CacheDir: cache}
	id := "cached-native-title"
	native := "恢复完整原生长标题并保留用户的手动覆盖 👩‍💻"
	path := filepath.Join(home, "projects", "-w", id+".jsonl")
	write(t, path, `{"type":"user","sessionId":"`+id+`","cwd":"/w","message":{"role":"user","content":"原始提示"}}`+"\n"+
		`{"type":"custom-title","sessionId":"`+id+`","customTitle":"`+native+`"}`+"\n")
	ctx := context.Background()
	if err := sessions.New(opts).Scan(ctx); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cache, "index.json")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Version int                       `json:"version"`
		Files   map[string]map[string]any `json:"files"`
	}
	if err := json.Unmarshal(b, &old); err != nil {
		t.Fatal(err)
	}
	old.Version = 7
	old.Files[path]["custom_title"] = model.OneLine(native)
	b, err = json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	write(t, file, string(b))

	// The server consumes a fresh Index, as after restart; only the derived
	// disk cache is old. Argo's manual override remains a separate manifest.
	index := sessions.New(opts)
	rows, err := index.List(ctx, "")
	if err != nil || len(rows) != 1 {
		t.Fatalf("upgraded cache rows=%+v err=%v", rows, err)
	}
	run := model.Manifest{Title: "argo"}
	if got := displaySessionTitle(rows[0], run, true, sessionWorker{}, ""); got != "argo" {
		t.Fatalf("cache upgrade overwrote the Argo manual title: %q", got)
	}
	if rows[0].NativeTitle != native || rows[0].CustomTitle != native {
		t.Fatalf("cache upgrade did not restore the native title behind the override: %+v", rows[0])
	}
	run.Title = ""
	if got := displaySessionTitle(rows[0], run, true, sessionWorker{}, ""); got != native {
		t.Fatalf("clearing Argo override did not reveal the restored native title: %q", got)
	}
}

func TestVaultTitleRefreshBypassesSnapshotAge(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		t.Run(engine, func(t *testing.T) {
			e := newEnv(t)
			root := sessionRoot(t, e, "vault-title")
			ws := e.workspace(root)
			id := "quiet-vault-title"
			home := filepath.Join(e.home, "."+engine)
			path := filepath.Join(home, "projects", providers.ClaudeProjectPath(root), id+".jsonl")
			if engine == "claude" {
				writeClaudeSession(t, e.home, root, id, "首 prompt 不应遮挡原生名字", "旧原生标题")
			} else {
				path = filepath.Join(home, "sessions", "2026", "11", "13", "rollout.jsonl")
				b, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": root}})
				write(t, path, string(b)+"\n")
			}
			setTitle := func(title string) {
				t.Helper()
				if engine == "codex" {
					b, _ := json.Marshal(map[string]any{"id": id, "thread_name": title})
					write(t, filepath.Join(home, "session_index.jsonl"), string(b)+"\n")
					return
				}
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				if err := json.NewEncoder(f).Encode(map[string]any{"type": "ai-title", "sessionId": id, "aiTitle": title}); err != nil {
					t.Fatal(err)
				}
			}
			setTitle("旧原生标题")
			m := model.Manifest{ID: store.NewID(), WorkspaceID: ws, Created: time.Now(), CWD: root,
				Profile: model.Profile{Name: engine, Engine: engine, Command: engine}, RootSessionID: id, NativeHome: home, Transcript: path}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			if err := e.s.sessions.Scan(e.s.ctx); err != nil {
				t.Fatal(err)
			}
			type page struct {
				Sessions []vaultRow
				Scan     sessions.ScanStatus
			}
			read := func(force bool) page {
				t.Helper()
				query := "/api/sessions/vault?ws=" + ws + "&hideEmpty=0"
				if force {
					query += "&refresh=1"
				}
				var out page
				e.api(http.MethodGet, query, nil, &out)
				return out
			}
			if got := read(false); len(got.Sessions) != 1 || got.Sessions[0].Title != "旧原生标题" || got.Scan.Scanning {
				t.Fatalf("initial fresh snapshot: %+v", got)
			}
			native := "更新后的完整原生标题：主 tab 侧栏与打开的历史一致 👩‍💻"
			setTitle(native)
			if got := read(false); len(got.Sessions) != 1 || got.Sessions[0].Title != "旧原生标题" || got.Scan.Scanning {
				t.Fatalf("fixture did not exercise the 30-second cached snapshot: %+v", got)
			}
			refresh := func(want, native string) {
				t.Helper()
				read(true) // the same single invalidation request as the panel
				eventually(t, "title refresh before snapshot expiry", func() bool {
					got := read(false) // the panel's existing scan-completion read
					return !got.Scan.Scanning && len(got.Sessions) == 1 && got.Sessions[0].Title == want && got.Sessions[0].NativeTitle == native
				})
			}
			refresh(native, native)
			e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": "argo"}, nil)
			native = "手动覆盖期间的最新完整原生标题"
			if engine == "claude" {
				// Automatic native title sync wrote custom-title="argo", which shadows
				// ai-title. Append a newer CLI custom-title so NativeTitle changes on
				// disk during the manual override (matching Codex's thread_name) and
				// clearing "argo" does not invoke SyncNativeTitle to mask ?refresh=1.
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.NewEncoder(f).Encode(map[string]any{"type": "custom-title", "sessionId": id, "customTitle": native}); err != nil {
					f.Close()
					t.Fatal(err)
				}
				f.Close()
			} else {
				setTitle(native)
			}
			if got := read(false); len(got.Sessions) != 1 || got.Sessions[0].Title != "argo" || got.Sessions[0].NativeTitle != "argo" || got.Scan.Scanning {
				t.Fatalf("fixture did not keep cached snapshot during manual override: %+v", got)
			}
			refresh("argo", native)
			e.api(http.MethodPut, "/api/agents/"+m.ID, map[string]any{"title": ""}, nil)
			if got := read(false); len(got.Sessions) != 1 || got.Sessions[0].Title != native {
				t.Fatalf("clearing manual title did not restore refreshed native name: %+v", got)
			}
		})
	}
}
