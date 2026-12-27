package server

import (
	"context"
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

func TestTaskListLateScan(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := conditionalTasksEnv(t)
	task.Status, task.Created = providers.TaskDone, time.Now().Add(-2*recentTasks)
	putTaskMeta(t, task)
	putTaskMeta(t, providers.TaskMeta{ID: "z", Workdir: task.Workdir, Status: providers.TaskQueued})

	// Finish another request after the first has classified the old row
	// but before it publishes its cache. No sleeps or filesystem races.
	stat := statTaskMeta
	defer func() { statTaskMeta = stat }()
	var tag string
	statTaskMeta = func(path string) (os.FileInfo, error) {
		if filepath.Base(filepath.Dir(path)) == "z" {
			statTaskMeta = stat
			task.Status = providers.TaskQueued
			putTaskMeta(t, task)
			w := conditionalTasksRead(t, s, ws.ID, "")
			if w.Code != 200 || !strings.Contains(w.Body.String(), task.ID) {
				t.Fatalf("overlapping read missed requeued task: %d %s", w.Code, w.Body)
			}
			tag = w.Header().Get("ETag")
		}
		return stat(path)
	}
	conditionalTasksRead(t, s, ws.ID, "")
	if w := conditionalTasksRead(t, s, ws.ID, tag); tag == "" || w.Code != 304 {
		t.Errorf("late scan displaced newer data: HTTP %d", w.Code)
	}
}

func TestTaskListSupersededHints(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, first := conditionalTasksEnv(t)
	first.Run, first.TaskID, first.SessionID = "lead", first.ID, "session"
	first.Status, first.Created = providers.TaskDone, first.Created.Truncate(time.Second)
	question := providers.TaskMessage{ID: first.ID + ":r0:1", Seq: 1,
		TaskFrame: providers.TaskFrame{Kind: "question", Question: &providers.TaskQuestion{Text: "format?", Blocking: true}}}
	first.Coordination = &providers.TaskCoordination{Sequence: 1, Messages: []providers.TaskMessage{question}}
	putTaskMeta(t, first)
	query := ws.ID + "&teamRun=" + first.Run
	if w := conditionalTasksRead(t, s, query, ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"ask":"format?"`) {
		t.Fatalf("missing current question: %s", w.Body)
	}

	reply := first
	reply.ID, reply.Prev, reply.InReplyTo, reply.Resume = "reply", first.ID, question.ID, true
	reply.Status, reply.Created = providers.TaskRunning, first.Created.Add(time.Millisecond)
	reply.Coordination = &providers.TaskCoordination{Progress: &providers.TaskMessage{TaskFrame: providers.TaskFrame{Kind: "progress", Summary: "checking"}}}
	putTaskMeta(t, reply)
	before := conditionalTasksRead(t, s, query, "")
	if before.Code != 200 || !strings.Contains(before.Body.String(), `"progress":"checking"`) {
		t.Fatalf("missing current progress: %s", before.Body)
	}

	// A read-only --again can finish before the previous execution exits.
	again := first
	again.ID, again.Again, again.SessionID = "again", reply.ID, "new-session"
	again.Created = reply.Created.Add(time.Millisecond)
	again.Coordination = &providers.TaskCoordination{NativeComplete: true}
	again.Report = &providers.TaskReport{Status: "done", Verified: []providers.VerifiedStep{{Cmd: "fixture", OK: true}}}
	putTaskMeta(t, again)
	w := conditionalTasksRead(t, s, query, before.Header().Get("ETag"))
	var page struct{ Tasks []taskRow }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Tasks) != 3 ||
		page.Tasks[0].Outcome != providers.OutcomeReportedDone || page.Tasks[1].State != providers.TaskRunning || page.Tasks[2].Outcome != providers.OutcomeBlocked {
		t.Fatalf("lost execution state: HTTP %d %s", w.Code, w.Body)
	}
	if page.Tasks[1].Progress != "" || page.Tasks[2].Ask != "" {
		t.Fatalf("superseded hints: progress=%q ask=%q", page.Tasks[1].Progress, page.Tasks[2].Ask)
	}
}

func TestTaskListCheckSnapshot(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, task := conditionalTasksEnv(t)
	task.Status, task.RunnerPID = providers.TaskDone, 1<<30
	task.Coordination = &providers.TaskCoordination{NativeComplete: true}
	task.Report = &providers.TaskReport{Status: "done", Verified: []providers.VerifiedStep{{Cmd: "fixture", OK: true}}}
	task.CheckSpec = &providers.TaskCheckSpec{Command: "fixture", Source: providers.CheckSourceRepo}
	putTaskMeta(t, task)

	// A confirmation arrives after collection but before projecting the row.
	location := taskLocation
	defer func() { taskLocation = location }()
	taskLocation = func(path string) (os.FileInfo, error) {
		taskLocation = location
		task.CheckSpec.ConfirmedAt = &task.Created
		task.Check = &providers.TaskCheck{State: "passed", Command: "fixture"}
		putTaskMeta(t, task)
		return location(path)
	}
	for _, state := range []string{providers.CheckStateUnconfirmed, "passed"} {
		w := conditionalTasksRead(t, s, ws.ID, "")
		var page struct{ Tasks []taskRow }
		if json.Unmarshal(w.Body.Bytes(), &page) != nil || len(page.Tasks) != 1 || page.Tasks[0].Check == nil || page.Tasks[0].Check.State != state {
			t.Fatalf("want check %s: HTTP %d %s", state, w.Code, w.Body)
		}
	}
}

func TestTaskListRefreshRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, stage := range []string{"directory", "cancel"} {
		t.Run(stage, func(t *testing.T) {
			s, ws, task := conditionalTasksEnv(t)
			task.Status, task.Created = providers.TaskDone, time.Now().Add(-2*recentTasks)
			putTaskMeta(t, task)
			first := conditionalTasksRead(t, s, ws.ID, "")
			task.Status = providers.TaskQueued
			putTaskMeta(t, task)
			s.tasks.oldRefreshAt, s.tasks.dirValid = time.Time{}, false
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			read, stat := readTaskDir, statTaskMeta
			defer func() { readTaskDir, statTaskMeta = read, stat }()
			if stage == "directory" {
				readTaskDir = func(string) ([]os.DirEntry, error) { return nil, os.ErrPermission }
			} else {
				statTaskMeta = func(path string) (os.FileInfo, error) { cancel(); return stat(path) }
			}
			w := httptest.NewRecorder()
			s.listTasks(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/tasks?ws="+ws.ID, nil))
			readTaskDir, statTaskMeta = read, stat
			if stage == "directory" && w.Code != 500 || stage == "cancel" && (w.Body.Len() != 0 || len(s.tasks.oldIDs) != 1) {
				t.Errorf("failed sweep: status=%d body=%d old=%d", w.Code, w.Body.Len(), len(s.tasks.oldIDs))
			}
			next := conditionalTasksRead(t, s, ws.ID, first.Header().Get("ETag"))
			if next.Code != 200 || !strings.Contains(next.Body.String(), task.ID) {
				t.Fatalf("retry missed requeued task: HTTP %d", next.Code)
			}
		})
	}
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

func TestListTasksAutoSuccessorFallback(t *testing.T) {
	if isolate(t) {
		return
	}
	s, ws, parent := conditionalTasksEnv(t)
	parent.Created = time.Now().Add(-2 * recentTasks)
	parent.Status, parent.AutoPending, parent.AutoContinue = providers.TaskDone, true, 1
	parent.SessionID, parent.NativeHome, parent.Run = "synthetic-session", parent.Workdir, "synthetic-run"
	parent.AutoNext = "missing-index"
	protocolTaskFixture(t, parent, "")

	successor := func(orig providers.TaskMeta, id string) providers.TaskMeta {
		next := orig
		next.ID, next.Prev, next.Resume, next.AutoReason = id, orig.ID, true, "unreported"
		next.AutoPending, next.AutoNext, next.AutoContinue = false, "", 0
		next.Created, next.Status = orig.Created.Add(time.Second), providers.TaskQueued
		return next
	}
	foreign := successor(parent, "foreign")
	foreign.Run = "foreign-run"
	protocolTaskFixture(t, foreign, "")
	elevated := successor(parent, "elevated")
	elevated.Autonomy = providers.AutonomyFull
	protocolTaskFixture(t, elevated, "")

	indexed := parent
	indexed.ID, indexed.AutoNext = "auto-indexed", "exact-successor"
	protocolTaskFixture(t, indexed, "")
	protocolTaskFixture(t, successor(indexed, indexed.AutoNext), "")

	check := func(wantError string) {
		t.Helper()
		var out struct{ Tasks []taskRow }
		w := conditionalTasksRead(t, s, ws.ID, "")
		if err := json.Unmarshal(w.Body.Bytes(), &out); w.Code != http.StatusOK || err != nil {
			t.Fatalf("list status=%d decode=%v body=%s", w.Code, err, w.Body)
		}
		rows := make(map[string]taskRow)
		for _, row := range out.Tasks {
			rows[row.ID] = row
		}
		row := rows[parent.ID]
		if row.ID == "" || row.AutoPending || (wantError == "" && row.AutoError != "") || !strings.Contains(row.AutoError, wantError) {
			t.Fatalf("fallback row: pending=%v error=%q, want error containing %q", row.AutoPending, row.AutoError, wantError)
		}
		if row := rows[indexed.ID]; !row.AutoPending || row.AutoError != "" {
			t.Fatalf("indexed row: pending=%v error=%q", row.AutoPending, row.AutoError)
		}
		if _, visible := rows["old-successor"]; visible {
			t.Fatal("old successor should only be visible to the fallback scan")
		}
	}

	check("没有自动续跑")
	old := successor(parent, "old-successor")
	old.Status = providers.TaskDone
	protocolTaskFixture(t, old, "")
	check("")
	protocolTaskFixture(t, successor(parent, "duplicate"), "")
	check("multiple automatic successors")
	write(t, filepath.Join(mustTasksDir(t), "broken", "meta.json"), "{broken")
	check("read task broken")
	w := conditionalTasksRead(t, s, ws.ID+"&teamRun="+parent.Run, "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "broken") || !strings.Contains(w.Body.String(), `"autoError":"自动续跑异常"`) {
		t.Errorf("scoped successor diagnostic: %d %s", w.Code, w.Body)
	}
}

func TestListTasksConditionalChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, kind := range []string{"content", "model", "delete", "visibility", "capacity", "keepFull", "capacityError", "brokenRecovery", "window", "refs"} {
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
			case "model":
				meta.Model = "model-a"
				path := protocolTaskFixture(t, meta, "") + "/meta.json"
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				mutate = func() {
					// Rewrite in place, keeping the inode, size and mtime.
					time.Sleep(10 * time.Millisecond)
					meta.Model = "model-b"
					protocolTaskFixture(t, meta, "")
					if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
						t.Fatal(err)
					}
				}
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
