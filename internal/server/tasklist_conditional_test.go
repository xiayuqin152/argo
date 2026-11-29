package server

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/workspace"
)

// These fixtures call the real handler without a listener or background loops.
func conditionalTasksEnv(t *testing.T) (*Server, workspace.Workspace, providers.TaskMeta) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	root := filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	s := &Server{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	_, ws, err := s.WS.CreateProject("tasks", root)
	if err != nil {
		t.Fatal(err)
	}
	m := providers.TaskMeta{ID: "conditional", ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyReadonly,
		Workdir: root, Status: providers.TaskQueued, Created: time.Now().UTC()}
	protocolTaskFixture(t, m, "")
	return s, ws, m
}

func conditionalTasksRead(t *testing.T, s *Server, ws, etag string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/api/tasks?ws="+ws, nil)
	if etag != "" {
		r.Header.Set("If-None-Match", etag)
	}
	w := httptest.NewRecorder()
	s.listTasks(w, r)
	return w
}

func TestListTasksConditionalRead(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, _ := conditionalTasksEnv(t)
	first := conditionalTasksRead(t, s, ws.ID, "")
	if first.Code != 200 || !json.Valid(first.Body.Bytes()) {
		t.Fatalf("initial read: %d %s", first.Code, first.Body)
	}
	etag := first.Header().Get("ETag")
	if want := fmt.Sprintf(`"%x"`, sha256.Sum256(first.Body.Bytes())); etag != want {
		t.Fatalf("ETag must hash the exact complete representation: got %q, want %q", etag, want)
	}
	if first.Header().Get("Cache-Control") != "private, no-cache" || !strings.Contains(first.Header().Get("Vary"), "Cookie") || !strings.Contains(first.Header().Get("Vary"), "Authorization") {
		t.Fatalf("private credential-scoped response headers: %v", first.Header())
	}
	for _, validator := range []string{etag, "W/" + etag, `"different", W/` + etag, "*"} {
		second := conditionalTasksRead(t, s, ws.ID, validator)
		if second.Code != 304 || second.Body.Len() != 0 || second.Header().Get("ETag") != etag {
			t.Fatalf("unchanged %q: status=%d bytes=%d ETag=%q", validator, second.Code, second.Body.Len(), second.Header().Get("ETag"))
		}
	}
	for _, validator := range []string{"", `"different"`} {
		again := conditionalTasksRead(t, s, ws.ID, validator)
		if again.Code != 200 || again.Body.String() != first.Body.String() {
			t.Fatalf("ordinary consumer %q: %d %s", validator, again.Code, again.Body)
		}
	}
	// Validation never bypasses workspace errors or changes other endpoints.
	if bad := conditionalTasksRead(t, s, "", etag); bad.Code != 400 {
		t.Fatalf("missing workspace: %d", bad.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/api/tasks/capacity", nil)
	r.Header.Set("If-None-Match", "*")
	w := httptest.NewRecorder()
	s.getTaskCapacity(w, r)
	if w.Code != 200 || w.Body.Len() == 0 || w.Header().Get("ETag") != "" {
		t.Fatalf("capacity endpoint changed: %d %v", w.Code, w.Header())
	}
}

func TestListTasksConditionalChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, kind := range []string{"content", "delete", "visibility", "capacity", "keepFull", "capacityError", "brokenRecovery", "window", "refs"} {
		t.Run(kind, func(t *testing.T) {
			s, ws, meta := conditionalTasksEnv(t)
			config, err := providers.ConfigPath()
			if err != nil {
				t.Fatal(err)
			}
			var mutate func()
			switch kind {
			case "content":
				mutate = func() { meta.Name = "changed task content"; protocolTaskFixture(t, meta, "") }
			case "delete":
				mutate = func() {
					if err := os.RemoveAll(filepath.Join(mustTasksDir(t), meta.ID)); err != nil {
						t.Fatal(err)
					}
				}
			case "visibility":
				other := filepath.Join(t.TempDir(), "other")
				if err := os.MkdirAll(other, 0700); err != nil {
					t.Fatal(err)
				}
				meta.Workdir = other
				protocolTaskFixture(t, meta, "")
				mutate = func() {
					if _, _, err := s.WS.AddProjectRoot(ws.ProjectID, other); err != nil {
						t.Fatal(err)
					}
				}
			case "capacity":
				mutate = func() { write(t, config, `{"tasks":{"limit":31,"limits":{"claude":8}}}`) }
			case "keepFull":
				write(t, config, `{"tasks":{"limits":{"claude":8}}}`)
				mutate = func() {
					write(t, config, `{"tasks":{"limits":{"claude":8},"keepFull":["claude"],"fillText":"fill slots"}}`)
				}
			case "capacityError":
				mutate = func() { write(t, config, `{broken`) }
			case "brokenRecovery":
				path := filepath.Join(mustTasksDir(t), meta.ID, "meta.json")
				write(t, path, `{broken`)
				mutate = func() { protocolTaskFixture(t, meta, "") }
			case "window":
				// Cross the real 24h boundary with unchanged meta bytes/stamp.
				end := time.Now().Add(-recentTasks + time.Second)
				meta.Status, meta.Outcome, meta.Finished = providers.TaskDone, providers.OutcomeReportedDone, &end
				protocolTaskFixture(t, meta, "")
				mutate = func() { time.Sleep(time.Until(end.Add(recentTasks)) + time.Millisecond) }
			case "refs":
				git(t, meta.Workdir, "init", "-q")
				git(t, meta.Workdir, "commit", "--allow-empty", "-qm", "base fixture")
				git(t, meta.Workdir, "branch", "task")
				git(t, meta.Workdir, "branch", "base")
				meta.Worktree = &providers.TaskWorktree{Repo: meta.Workdir, Path: meta.Workdir, Branch: "task", Base: "base"}
				protocolTaskFixture(t, meta, "")
				mutate = func() {
					git(t, meta.Workdir, "checkout", "-q", "base")
					git(t, meta.Workdir, "commit", "--allow-empty", "-qm", "moved base fixture")
				}
			}
			first := conditionalTasksRead(t, s, ws.ID, "")
			if first.Code != 200 {
				t.Fatalf("first read: %d %s", first.Code, first.Body)
			}
			mutate()
			second := conditionalTasksRead(t, s, ws.ID, first.Header().Get("ETag"))
			if second.Code != 200 || !json.Valid(second.Body.Bytes()) || second.Body.String() == first.Body.String() || second.Header().Get("ETag") == first.Header().Get("ETag") {
				t.Fatalf("changed representation: first=%d %s %s second=%d %s %s", first.Code, first.Header().Get("ETag"), first.Body, second.Code, second.Header().Get("ETag"), second.Body)
			}
			third := conditionalTasksRead(t, s, ws.ID, second.Header().Get("ETag"))
			if third.Code != 304 || third.Body.Len() != 0 {
				t.Fatalf("settled read: %d %s", third.Code, third.Body)
			}
		})
	}
}
