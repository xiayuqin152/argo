package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/paths"
)

func TestTeamReportSearchLongSymlinkSpelling(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, field := range []string{"workdir", "native-home"} {
		t.Run(field, func(t *testing.T) {
			s, ws, task, lead := reviewScopedSearch(t)
			root := task.Workdir
			if field == "native-home" {
				root = lead.NativeHome
			}
			if err := os.MkdirAll(root, 0700); err != nil {
				t.Fatal(err)
			}
			name := strings.Repeat("a", 240)
			if err := os.Symlink(".", filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
			alias := root + "/" + strings.TrimSuffix(strings.Repeat(name+"/", 20), "/")
			if got, err := filepath.EvalSymlinks(alias); err != nil || got != paths.Canonical(root) {
				t.Fatalf("invalid alias fixture: %q %v", got, err)
			}
			if field == "native-home" {
				lead.NativeHome = alias
				if err := store.Write(lead.ID, "manifest.json", lead); err != nil {
					t.Fatal(err)
				}
			} else {
				task.Workdir = alias
			}
			protocolTaskFixture(t, task, "")
			out, response := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
			if response.Code != 200 || out.Total != 1 || out.Rows[0].ID != task.ID || out.Coverage.Unreadable != 0 || out.Coverage.ScopeUnreadable != 0 {
				t.Fatalf("valid alias lost match: %d %s", response.Code, response.Body)
			}
		})
	}
}

// A regular manifest below the advertised 1 MiB bound must not defeat the
// handler's time budget while native identity paths are canonicalized.
func TestAuditF1LongScopePathDeadline(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task, lead := reviewScopedSearch(t)
	lead.NativeHome = filepath.Join(t.TempDir(), "missing") + "/" + strings.Repeat("x/", 50000)
	if err := store.Write(lead.ID, "manifest.json", lead); err != nil {
		t.Fatal(err)
	}
	task.ID, task.TaskID = "long-scope", "long-scope"
	protocolTaskFixture(t, task, "")
	start := time.Now()
	out, response := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
	elapsed := time.Since(start)
	t.Logf("F1_SCOPE_LONG_PATH_OBSERVED: path_bytes=%d elapsed=%v status=%d truncated=%v reason=%q", len(lead.NativeHome), elapsed, response.Code, out.Coverage.Truncated, out.Coverage.Reason)
	// Raw length cannot establish an invalid OS path: symlinks may shorten
	// it. A huge missing suffix is bounded by the shared query deadline.
	if response.Code != 200 || out.Total != 0 || !out.Coverage.Truncated || out.Coverage.Reason != "已达到 3 秒读取时限" {
		t.Fatalf("unresolved scope path needs deadline coverage: %d %s", response.Code, response.Body)
	}
	if elapsed > 3500*time.Millisecond {
		t.Errorf("F1_SCOPE_CPU_DEADLINE: regular metadata path canonicalization exceeded the 3s request budget: %v", elapsed)
	}
}

// Verify the same request cancellation bound in the task metadata path,
// where taskInWorkspace resolves Workdir before checking team membership.
func TestAuditF1LongTaskPathCancellation(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task, lead := reviewScopedSearch(t)
	task.ID, task.TaskID = "long-task", "long-task"
	task.Workdir = filepath.Join(task.Workdir, "missing") + "/" + strings.Repeat("x/", 20000)
	protocolTaskFixture(t, task, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("GET", fmt.Sprintf("/api/agents/%s/report-search?ws=%s&q=needle", lead.ID, ws.ID), nil).WithContext(ctx)
	r.SetPathValue("run", lead.ID)
	w := httptest.NewRecorder()
	timer := time.AfterFunc(25*time.Millisecond, cancel)
	defer timer.Stop()
	start := time.Now()
	s.searchTeamReports(w, r)
	elapsed := time.Since(start)
	t.Logf("F1_TASK_LONG_PATH_OBSERVED: path_bytes=%d elapsed=%v canceled=%v status=%d", len(task.Workdir), elapsed, ctx.Err(), w.Code)
	if ctx.Err() == nil {
		var out reportSearchReply
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if w.Code != 200 || out.Total != 0 || out.Coverage.Unreadable != 1 || len(out.Coverage.Errors) == 0 {
			t.Fatalf("invalid task path needs coverage: %d %s", w.Code, w.Body)
		}
	}
	if ctx.Err() != nil && elapsed > 500*time.Millisecond {
		t.Errorf("F1_TASK_CPU_CANCEL: task path resolution continued after request cancellation: %v", elapsed)
	}
}

func TestTeamReportSearchContextWorkspaceMembership(t *testing.T) {
	if isolate(t) {
		return
	}
	_, ws, task, _ := reviewScopedSearch(t)
	outside := t.TempDir()
	alias := filepath.Join(outside, "alias")
	if err := os.Symlink(task.Workdir, alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{task.Workdir, alias, outside, task.Workdir + "/missing/child", "", "relative"} {
		for _, repo := range []string{"", task.Workdir, outside} {
			x := task
			x.Workdir = path
			if repo != "" {
				x.Worktree = &providers.TaskWorktree{Repo: repo}
			}
			want := taskInWorkspace(ws, x)
			got, err := taskInWorkspaceContext(context.Background(), ws, x)
			if err != nil || got != want {
				t.Fatalf("workdir=%q repo=%q: %v %v want %v", path, repo, got, err, want)
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := taskInWorkspaceContext(ctx, ws, task); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestTeamReportSearchInvalidOSPathCoverage(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, field := range []string{"home", "launch-transcript", "cwd", "binding-transcript", "task", "repo"} {
		for _, suffix := range []string{strings.Repeat("x", 300), "nul\x00path"} {
			t.Run(field+fmt.Sprint(len(suffix)), func(t *testing.T) {
				s, ws, task, lead := reviewScopedSearch(t)
				task.ID, task.TaskID = "invalid-path", "invalid-path"
				invalid := task.Workdir + "/" + suffix
				switch field {
				case "home":
					lead.NativeHome = invalid
				case "launch-transcript":
					lead.Transcript = invalid
				case "cwd":
					lead.CWD = invalid
				case "binding-transcript":
					if err := store.Write(lead.ID, "binding.json", providers.Binding{SessionID: lead.RootSessionID, Transcript: invalid}); err != nil {
						t.Fatal(err)
					}
				case "task":
					task.Workdir = invalid
				case "repo":
					task.Workdir = "/outside-missing"
					task.Worktree = &providers.TaskWorktree{Repo: invalid}
				}
				if err := store.Write(lead.ID, "manifest.json", lead); err != nil {
					t.Fatal(err)
				}
				protocolTaskFixture(t, task, "")
				out, w := reportSearchRead(t, s, lead.ID, ws.ID, "needle", "")
				if w.Code != 200 || out.Total != 0 || out.Coverage.ScopeUnreadable+out.Coverage.Unreadable != 1 || len(out.Coverage.Errors) == 0 {
					t.Fatalf("invalid OS path lost from coverage: %d %s", w.Code, w.Body)
				}
				if strings.Contains(w.Body.String(), suffix) {
					t.Fatal("response leaked the invalid metadata spelling")
				}
			})
		}
	}
}
