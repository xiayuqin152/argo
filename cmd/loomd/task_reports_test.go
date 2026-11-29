package main

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
)

func TestTaskCompareReports(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TASK_ID", "LOOM_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	if err := store.Create(model.Manifest{ID: "run", WorkspaceID: "ws"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "run")
	for i, id := range []string{"previous", "current"} {
		meta := providers.TaskMeta{ID: id, TaskID: "family", Run: "run", Status: providers.TaskStarting,
			Report: &providers.TaskReport{Status: "partial", Summary: "same", Changed: []string{}, Commits: []string{},
				Verified: []providers.VerifiedStep{{Cmd: "A", OK: i == 1}, {Cmd: "B", OK: i == 0}}, Assumptions: []string{}, Blockers: []string{}},
			Crosscheck: []providers.VerifiedCrosscheck{{Cmd: "A", Found: []string{"failed", "ok"}[i]}, {Cmd: "B", Found: []string{"ok", "failed"}[i]}}}
		if i == 1 {
			meta.Prev = "previous"
		}
		path, _ := providers.TaskFile(id, "meta.json")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		data, _ := json.Marshal(meta)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	c := control.NewServer()
	defer c.Close()
	requests := []string{}
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		requests = append(requests, p.Method+" "+p.Path)
		if p.Method != "GET" || len(p.Body) != 0 {
			t.Error("comparison must only read")
		}
		u, err := url.Parse(p.Path)
		if err != nil {
			return nil, err
		}
		parts := strings.Split(u.Path, "/")
		view, err := providers.ReadPreviousTaskReports(parts[3], "ws", parts[5])
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(view)
		return argocli.Response{Status: 200, Body: body}, err
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	out, err := capture(t, func() error { return taskCommand([]string{"compare-reports", "current", "--json"}) })
	var view providers.PreviousTaskReports
	if err != nil || json.Unmarshal([]byte(out), &view) != nil || view.Current.ExecutionID != "current" || view.Previous.ExecutionID != "previous" || !view.Current.Report.Verified[0].OK || view.Previous.Report.Verified[0].OK || view.Current.Crosscheck[1].Found != "failed" {
		t.Fatalf("CLI/provider output: %s %v", out, err)
	}
	if len(requests) != 1 || requests[0] != "GET /api/agents/run/task-reports/current/previous" {
		t.Fatalf("CLI did not use the exact report API: %v", requests)
	}
	out, err = capture(t, func() error { return taskCommand([]string{"compare-reports", "current"}) })
	if err != nil || !strings.Contains(out, "prev 仅表示续接") || !strings.Contains(out, `"crosscheck"`) || !strings.Contains(out, "same") || !strings.Contains(out, "未列出不表示") {
		t.Fatalf("readable output: %s %v", out, err)
	}
	for _, args := range [][]string{{}, {"current", "extra"}, {"--family", "family"}, {"current", "--run", "foreign"}} {
		before := len(requests)
		if _, err := capture(t, func() error { return taskCommand(append([]string{"compare-reports"}, args...)) }); err == nil || len(requests) != before {
			t.Fatalf("invalid comparison issued a report request: %v %v", args, err)
		}
	}
	t.Setenv("LOOM_RUN_ID", "")
	before := len(requests)
	if _, err := capture(t, func() error { return taskCommand([]string{"compare-reports", "current", "--json"}) }); err == nil || len(requests) != before {
		t.Fatal("unknown caller run silently selected a task's run")
	}
	if _, err := capture(t, func() error { return taskCommand([]string{"compare-reports", "current", "--run", "run", "--json"}) }); err != nil {
		t.Fatal("explicit user run", err)
	}
	if len(requests) != 3 || requests[len(requests)-1] != "GET /api/agents/run/task-reports/current/previous" {
		t.Fatalf("unexpected report reads: %v", requests)
	}
	if argocli.NativeCapabilities["task"]["compare-reports"] != argocli.Read {
		t.Fatal("comparison must remain a read capability")
	}
}
