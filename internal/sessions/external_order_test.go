package sessions_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/events/eventstest"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/server"
	"loom/internal/sessions"
	"loom/internal/workspace"
)

func TestExternalColdCompletionKeepsLatestEpisode(t *testing.T) {
	for _, status := range []string{"idle", "busy", "waiting"} {
		for _, viaAPI := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/api=%v", status, viaAPI), func(t *testing.T) {
				root := t.TempDir()
				for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR"} {
					t.Setenv(key, filepath.Join(root, key))
				}
				t.Setenv("CLAUDE_CONFIG_DIR", "")
				t.Setenv("CODEX_HOME", "")
				t.Setenv("SHELL", "/bin/false")
				// External starts background CLI detection, whose cache write is
				// not joined by srv.Close. Wait before Setenv restores the cache
				// path and TempDir removes root (cleanups run last-in first-out).
				t.Cleanup(providers.DetectCLIsNow)

				cwd := filepath.Join(root, "project")
				if err := os.MkdirAll(cwd, 0700); err != nil {
					t.Fatal(err)
				}
				home := filepath.Join(os.Getenv("HOME"), ".claude")
				id := "5f0c6a7e-3333-4000-8000-000000000077"
				started, release := sessions.ExternalColdFixture(t, home, id, cwd)
				sessions.ExternalRegistration(t, home, id, cwd, "waiting", "q1", 1000)
				store := workspace.OpenAt(filepath.Join(root, "workspaces.json"))
				_, ws, err := store.CreateProject("private", cwd)
				if err != nil {
					t.Fatal(err)
				}
				token := strings.Repeat("a", 64)
				web := fstest.MapFS{"index.html": {Data: []byte("<html><head><!--loom:importmap--><!--loom:boot--></head></html>")}}
				socketDir, err := os.MkdirTemp("/tmp", "argo-order-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.RemoveAll(socketDir) })
				pty := ptydtest.Start(t, filepath.Join(socketDir, "ptyd.sock"))
				srv, err := server.New(token, store, pty, web, "/bin/false")
				if err != nil {
					t.Fatal(err)
				}
				// Barriers release before either Close, including every failed assertion.
				defer func() { release(); srv.Close() }()
				httpd := httptest.NewServer(srv.Handler())
				defer httpd.Close()
				page := eventstest.Dial(t, strings.TrimPrefix(httpd.URL, "http://"), eventstest.Header(strings.TrimPrefix(httpd.URL, "http://"), token), httpd.Client())
				defer page.Conn.CloseNow()
				page.Subscribe("external", ws.ID, nil)
				first := page.NextData("external", "", 5*time.Second)
				var initial sessions.ExternalReport
				if err := json.Unmarshal(first.Data, &initial); err != nil || len(initial.Sessions) != 1 || initial.Sessions[0].Status != "waiting" || initial.Sessions[0].Title != "" {
					t.Fatalf("real first frame: %+v %v", initial, err)
				}
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("private cold reader not reached")
				}
				sessions.ExternalRegistration(t, home, id, cwd, status, "q2", 2000)
				if viaAPI {
					req, _ := http.NewRequest("GET", httpd.URL+"/api/sessions/external?ws="+ws.ID, nil)
					req.Header.Set("Authorization", "Bearer "+token)
					response, err := httpd.Client().Do(req)
					if err != nil {
						t.Fatal(err)
					}
					response.Body.Close()
					if response.StatusCode != 200 {
						t.Fatalf("external API %d", response.StatusCode)
					}
				} else {
					rows, err := srv.ObserveExternalSessions(context.Background())
					if err != nil || len(rows) != 1 || rows[0].Status != status {
						t.Fatalf("notify real observation: %+v %v", rows, err)
					}
				}
				latest := page.NextData("external", "", 5*time.Second)
				var newer sessions.ExternalReport
				json.Unmarshal(latest.Data, &newer)
				if len(newer.Sessions) != 1 || newer.Sessions[0].Status != status || !newer.Sessions[0].StatusAt.Equal(time.UnixMilli(2000)) {
					t.Fatalf("new episode not published: %+v", newer)
				}
				release()
				final := page.NextData("external", "", 5*time.Second)
				var enriched sessions.ExternalReport
				json.Unmarshal(final.Data, &enriched)
				if len(enriched.Sessions) != 1 || enriched.Sessions[0].Status != status || !enriched.Sessions[0].StatusAt.Equal(time.UnixMilli(2000)) || enriched.Sessions[0].Title != "complete title" {
					t.Fatalf("old cold completion overwrote latest episode or lost title: %+v", enriched)
				}
				if status == "waiting" && enriched.Sessions[0].WaitingFor != "q2" {
					t.Fatalf("old question restored: %+v", enriched)
				}
				req, _ := http.NewRequest("GET", httpd.URL+"/api/attention", nil)
				req.Header.Set("Authorization", "Bearer "+token)
				response, err := httpd.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				var attention struct {
					Waiting []struct {
						Question string    `json:"question"`
						At       time.Time `json:"at"`
					}
				}
				err = json.NewDecoder(response.Body).Decode(&attention)
				response.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if status == "waiting" {
					if len(attention.Waiting) != 1 || attention.Waiting[0].Question != "q2" || !attention.Waiting[0].At.Equal(time.UnixMilli(2000)) {
						t.Fatalf("attention episode regressed: %+v", attention)
					}
				} else if len(attention.Waiting) != 0 {
					t.Fatalf("withdrawn question reappeared: %+v", attention)
				}
			})
		}
	}
}
