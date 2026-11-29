package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

func TestResourceTerminalKillRechecksIdentityAndOrphanOwnership(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{
		"ws": ws, "cwd": root, "title": "resource-kill", "command": []string{"/bin/sh", "-c", "sleep 60"},
	}, &term)
	info, err := e.s.PTY.Get(term.ID)
	if err != nil {
		t.Fatal(err)
	}
	start := providers.ProcessStart(info.PID)
	if start == "" {
		t.Fatal("terminal shell has no process start identity")
	}
	target := func(kind, start string, orphan bool) string {
		return fmt.Sprintf("/api/terminals/%s?kind=%s&pid=%d&start=%s&orphan=%s", term.ID, kind, info.PID, url.QueryEscape(start), map[bool]string{true: "1", false: ""}[orphan])
	}
	if w := e.do(http.MethodDelete, target("terminal", "stale-start", false), nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale process start: %d %s", w.Code, w.Body)
	}
	if current, err := e.s.PTY.Get(term.ID); err != nil || !current.Alive {
		t.Fatalf("identity refusal ended the terminal: %+v %v", current, err)
	}
	// A valid workspace is a reference even without an attached window, so an
	// orphan-confirmed request must not turn into an ordinary terminal kill.
	if w := e.do(http.MethodDelete, target("terminal", start, true), nil, bearer); w.Code != http.StatusConflict {
		t.Fatalf("workspace-owned terminal accepted orphan kill: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodDelete, target("terminal", start, false), nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("verified terminal kill: %d %s", w.Code, w.Body)
	}
}

func TestVerifyTerminalResourceRejectsStaleProcessStart(t *testing.T) {
	pid := os.Getpid()
	info := ptyd.Info{Alive: true, PID: pid}
	s := &Server{}
	id := resourceIdentity{present: true, kind: "terminal", pid: pid, start: "stale-start"}
	if err := s.verifyTerminalResource(info, id); err == nil {
		t.Fatal("a process start different from the live process was accepted")
	}
	id.start = providers.ProcessStart(pid)
	if err := s.verifyTerminalResource(info, id); err != nil {
		t.Fatalf("matching process start: %v", err)
	}
}

func TestVerifyTerminalResourceChecksAgentRun(t *testing.T) {
	pid := os.Getpid()
	start := providers.ProcessStart(pid)
	info := ptyd.Info{Alive: true, PID: pid, Agent: []byte(`{"run":"run-1"}`)}
	s := &Server{}
	bad := resourceIdentity{present: true, kind: "agent", pid: pid, start: start, run: "run-2"}
	if err := s.verifyTerminalResource(info, bad); err == nil {
		t.Fatal("a different run id was accepted")
	}
	good := bad
	good.run = "run-1"
	if err := s.verifyTerminalResource(info, good); err != nil {
		t.Fatalf("matching run id: %v", err)
	}
}

func TestResourceTaskStopRefusesStaleIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	pid := os.Getpid()
	start := providers.ProcessStart(pid)
	if start == "" {
		t.Fatal("test process has no start identity")
	}
	const id = "resource-stop"
	path, err := providers.TaskFile(id, "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	// A fake task record bound to this test process exercises the HTTP guard
	// without signalling any user process. StopTask only records a request;
	// there is no runner for this fixture that could act on the test pid.
	writeRecord := func(recordedStart string) {
		t.Helper()
		meta, _ := json.Marshal(map[string]any{
			"version": 1, "id": id, "name": "resource task", "status": providers.TaskRunning,
			"runner_pid": pid, "runner_start": recordedStart, "workdir": e.home,
		})
		if err := os.WriteFile(path, meta, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeRecord(start)
	stopped := func() bool {
		t.Helper()
		current, err := providers.ReadTask(id)
		return err == nil && current.StopRequested
	}
	if w := e.do(http.MethodPost, "/api/tasks/"+id+"/stop", map[string]any{"pid": pid, "start": "stale-start"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("stale task identity: %d %s", w.Code, w.Body)
	}
	if stopped() {
		t.Fatal("identity refusal requested task stop")
	}
	// The request and the old record can agree while the pid now names another
	// incarnation. Only the live process-start recheck rejects this case.
	writeRecord("stale-start")
	if w := e.do(http.MethodPost, "/api/tasks/"+id+"/stop", map[string]any{"pid": pid, "start": "stale-start"}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("task pid/start differs from the live process: %d %s", w.Code, w.Body)
	}
	if stopped() {
		t.Fatal("live process identity refusal requested task stop")
	}
	writeRecord(start)
	if w := e.do(http.MethodPost, "/api/tasks/"+id+"/stop", map[string]any{"pid": pid, "start": start}, bearer); w.Code != http.StatusOK {
		t.Fatalf("verified task stop: %d %s", w.Code, w.Body)
	}
	if !stopped() {
		t.Fatal("verified task stop did not reach the existing StopTask flow")
	}
}
