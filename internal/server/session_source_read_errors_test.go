package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/argocli"
	"loom/internal/rgdist/rgtest"
	"loom/internal/sessions"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func sourceReadAPIRecord(t *testing.T, engine, home, cwd, id string) string {
	t.Helper()
	path := filepath.Join(home, "projects", "fixture", id+".jsonl")
	body := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"message\":{\"role\":\"user\",\"content\":\"SOURCEAPIHEALTHY\"}}\n", id, cwd)
	if engine == "codex" {
		path = filepath.Join(home, "sessions", "fixture", "rollout-"+id+".jsonl")
		body = fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"cwd\":%q,\"source\":\"cli\"}}\n{\"type\":\"response_item\",\"payload\":{\"type\":\"message\",\"role\":\"user\",\"content\":\"SOURCEAPIHEALTHY\"}}\n", id, cwd)
	}
	write(t, path, body)
	return path
}

func TestSourceReadErrorsThroughCLIHTTP(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, engine := range []string{"claude", "codex"} {
		for _, warm := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/warm=%v", engine, warm), func(t *testing.T) {
				s, home := newVaultBodyCacheServer(t)
				s.Token = testToken
				root := sessionRoot(t, &env{home: home}, "source-read-api")
				ws, err := workspacetest.Create(s.WS, "source-read-api", []workspace.Root{{Path: root}})
				if err != nil {
					t.Fatal(err)
				}
				goodHome, badHome := filepath.Join(home, "."+engine), filepath.Join(home, "unreadable-native")
				missing := filepath.Join(home, "absent-native")
				s.sessions.AddHome(engine, badHome)
				s.sessions.AddHome(engine, missing)
				sourceReadAPIRecord(t, engine, goodHome, root, "same-native-id")
				path := sourceReadAPIRecord(t, engine, badHome, root, "same-native-id")
				if warm {
					if err := s.sessions.Scan(context.Background()); err != nil {
						t.Fatal(err)
					}
				}
				locked := filepath.Dir(filepath.Dir(path))
				if err := os.Chmod(locked, 0); err != nil {
					t.Fatal(err)
				}
				defer os.Chmod(locked, 0700)
				probe, err := os.Open(locked)
				if probe != nil {
					probe.Close()
				}
				if !errors.Is(err, os.ErrPermission) {
					t.Fatalf("fixture did not produce real permission denied: %v", err)
				}
				sourceReadAPIRecord(t, engine, goodHome, root, "new-readable")
				rg := rgtest.Require(t)
				s.RG = func() string { return rg }
				mux := http.NewServeMux()
				mux.HandleFunc("GET /api/sessions/sources", s.sessionSources)
				mux.HandleFunc("GET /api/sessions/vault", s.listSessionVault)
				mux.HandleFunc("GET /api/sessions/search", s.searchSessions)
				get := func(path string, out any) {
					t.Helper()
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					response, err := s.cliRequest(ctx, mux, argocli.Request{Method: "GET", Path: path}, cliCaller{})
					if err != nil || response.Status != http.StatusOK {
						t.Fatalf("CLI HTTP %s: status=%d err=%v body=%s", path, response.Status, err, response.Body)
					}
					if err := json.Unmarshal(response.Body, out); err != nil {
						t.Fatal(err)
					}
				}
				checkSources := func(failed bool) {
					t.Helper()
					var view sessionSourcesView
					get("/api/sessions/sources?ws="+ws.ID, &view)
					seenBad, seenGood, seenMissing := false, false, false
					for _, dir := range view.Dirs {
						if dir.Engine != engine {
							if dir.Error != "" {
								t.Fatalf("failure crossed engine: %+v", dir)
							}
							continue
						}
						switch {
						case strings.Contains(dir.Path, "unreadable-native"):
							seenBad = true
							count := 1
							if failed && !warm {
								count = 0
							}
							if dir.Sessions != count || (dir.Error != "") != failed || failed && (!strings.Contains(dir.Error, locked) || !strings.Contains(strings.ToLower(dir.Error), "permission denied")) {
								t.Fatalf("unreadable source disguised as successful zero: %+v", dir)
							}
						case strings.Contains(dir.Path, "absent-native"):
							seenMissing = true
							if dir.Error != "" || dir.Sessions != 0 {
								t.Fatalf("absent source became a failure: %+v", dir)
							}
						default:
							seenGood = true
							if dir.Error != "" || dir.Sessions != 2 {
								t.Fatalf("readable source lost results: %+v", dir)
							}
						}
					}
					if !seenBad || !seenGood || !seenMissing {
						t.Fatalf("missing source dirs: %+v", view)
					}
				}
				checkSources(true)
				for _, body := range []bool{false, true} {
					var page struct {
						Sessions []vaultRow
						Total    int
						Scan     sessions.ScanStatus
					}
					query := "/api/sessions/vault?ws=" + ws.ID + "&q=SOURCEAPIHEALTHY"
					if body {
						query += "&body=1"
					}
					get(query, &page)
					want := 2
					if !body && warm {
						want = 3
					}
					if page.Total != want || len(page.Sessions) != want || page.Scan.Error == "" || len(page.Scan.SourceErrors) != 1 {
						t.Fatalf("vault list/search lost readable part or diagnostic: %+v", page)
					}
				}
				var search sessions.SearchResult
				get("/api/sessions/search?ws="+ws.ID+"&q=SOURCEAPIHEALTHY", &search)
				if search.Total != 2 || search.Scan == nil || search.Scan.Error == "" {
					t.Fatalf("search JSON lost readable part or source diagnostic: %+v", search)
				}
				if err := os.Chmod(locked, 0700); err != nil {
					t.Fatal(err)
				}
				checkSources(false)
				// Decode into a fresh value so an omitted optional scan stays nil.
				search = sessions.SearchResult{}
				get("/api/sessions/search?ws="+ws.ID+"&q=SOURCEAPIHEALTHY", &search)
				if search.Total != 3 || search.Scan != nil {
					t.Fatalf("recovery left source failures or lost physical sources: %+v", search)
				}
			})
		}
	}
}
