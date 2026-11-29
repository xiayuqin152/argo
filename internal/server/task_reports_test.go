package server

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/statefile"
	"loom/internal/workspace"
)

// A metadata-only PTY fixture: it answers hello/list and owns no terminal or
// process. The real HTTP handler, routing and provider run without a TCP server.
func reportPTY(t *testing.T) *ptyd.Client {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "p.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(2 * time.Second))
				if _, _, err := ptyd.ReadFrame(conn); err != nil {
					return
				}
				if err := ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version}); err != nil {
					return
				}
				_, data, err := ptyd.ReadFrame(conn)
				var request ptyd.Request
				if err != nil || json.Unmarshal(data, &request) != nil {
					return
				}
				if request.Op != "list" {
					t.Errorf("comparison tried PTY %s", request.Op)
					ptyd.WriteJSON(conn, ptyd.Response{Error: "metadata-only fixture"})
					return
				}
				ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: []ptyd.Info{{
					ID: "terminal", WS: "ws", Alive: true, Agent: json.RawMessage(`{"run":"run"}`),
				}}})
			}()
		}
	}()
	t.Cleanup(func() {
		listener.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("metadata PTY fixture did not exit")
		}
	})
	return &ptyd.Client{Socket: socket}
}

func TestAgentPreviousTaskReports(t *testing.T) {
	if isolate(t) {
		return
	}
	root := t.TempDir()
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, root)
	}
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TASK_ID", "LOOM_TERMINAL_ID", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	for _, m := range []model.Manifest{{ID: "run", WorkspaceID: "ws"}, {ID: "foreign", WorkspaceID: "other-ws"}} {
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	manifests := map[string]string{}
	for _, id := range []string{"run", "foreign"} {
		dir, _ := store.Dir(id)
		data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		manifests[id] = string(data)
	}
	web := fstest.MapFS{
		"index.html":  {Data: []byte(testPage)},
		"favicon.svg": {Data: []byte("<svg/>")},
		"js/app.js":   {Data: []byte("console.log(1)")},
		"css/app.css": {Data: []byte("body{}")},
	}
	s, err := New(testToken, workspace.OpenAt(filepath.Join(root, "workspaces.json")), nil, web, "/bin/false")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	s.PTY = reportPTY(t)
	writeTask := func(meta providers.TaskMeta) string {
		t.Helper()
		path, err := providers.TaskFile(meta.ID, "meta.json")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		// Version 0 also exercises read-only in-memory migration.
		data, _ := json.Marshal(meta)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	partial := func(a bool) *providers.TaskReport {
		return &providers.TaskReport{Status: "partial", Summary: "same", Changed: []string{}, Commits: []string{},
			Verified: []providers.VerifiedStep{{Cmd: "A", OK: a}, {Cmd: "B", OK: !a}}, Assumptions: []string{}, Blockers: []string{}}
	}
	previous := providers.TaskMeta{ID: "previous", Run: "run", TaskID: "family", Report: partial(false),
		Crosscheck: []providers.VerifiedCrosscheck{{Cmd: "A", Found: "failed"}, {Cmd: "B", Found: "ok"}}}
	current := providers.TaskMeta{ID: "current", Run: "run", TaskID: "family", Prev: "previous", Report: partial(true), Status: providers.TaskStarting,
		ReportFile: "NEVER_OPEN_REPORT_FILE", Crosscheck: []providers.VerifiedCrosscheck{{Cmd: "A", Found: "ok"}, {Cmd: "B", Found: "failed"}}}
	stored := map[string]string{previous.ID: writeTask(previous), current.ID: writeTask(current)}
	writeTask(providers.TaskMeta{ID: "foreign", Run: "foreign", Report: &providers.TaskReport{Summary: "PRIVATE_FOREIGN_REPORT"}})
	request := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest("GET", "http://127.0.0.1"+path, nil)
		r.Header.Set("Authorization", "Bearer "+testToken)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	path := "/api/agents/run/task-reports/current/previous?ws=ws"
	w := request(path)
	var view providers.PreviousTaskReports
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || view.Previous == nil || view.Previous.ExecutionID != "previous" || view.Current.ExecutionID != "current" {
		t.Fatalf("real API: %d %s", w.Code, w.Body)
	}
	if !view.Current.Report.Verified[0].OK || view.Previous.Report.Verified[0].OK || view.Current.Crosscheck[1].Found != "failed" || view.Previous.Crosscheck[1].Found != "ok" {
		t.Fatalf("report/crosscheck swap lost: %s", w.Body)
	}
	if strings.Contains(w.Body.String(), "NEVER_OPEN_REPORT_FILE") || strings.Contains(w.Body.String(), `"process"`) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("response is not a narrow report projection: %s", w.Body)
	}
	for id, want := range stored {
		file, _ := providers.TaskFile(id, "meta.json")
		data, _ := os.ReadFile(file)
		if string(data) != want {
			t.Fatal("API migrated or refreshed task", id)
		}
	}
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/api/agents/run/task-reports/current/previous?ws=other", 403},
		{"/api/agents/run/task-reports/foreign/previous?ws=ws", 403},
		{"/api/agents/missing/task-reports/current/previous?ws=ws", 404},
		{"/api/agents/run/task-reports/missing/previous?ws=ws", 404},
	} {
		w := request(tc.path)
		if w.Code != tc.code || strings.Contains(w.Body.String(), "PRIVATE_FOREIGN_REPORT") || strings.Contains(w.Body.String(), `"report"`) {
			t.Fatalf("boundary %s: %d %s", tc.path, w.Code, w.Body)
		}
	}
	for _, caller := range []cliCaller{
		{Run: "run", Workspace: "ws", Agent: true}, {Run: "foreign", Workspace: "ws", Agent: true}, {Run: "run", Workspace: "other", Agent: true},
	} {
		response, err := s.cliRequest(context.Background(), s.apiMux, argocli.Request{Method: "GET", Path: path}, caller)
		want := 403
		if caller.Run == "run" && caller.Workspace == "ws" {
			want = 200
		}
		if err != nil || response.Status != want {
			t.Fatalf("CLI scope %+v: %+v %v", caller, response, err)
		}
	}
	callerTask := providers.TaskMeta{ID: "caller-task", Run: "run", Status: providers.TaskRunning, Autonomy: providers.AutonomyFull,
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())}
	writeTask(callerTask)
	// A newer record exercises quiet cap reads: regular reads publish a
	// statefile warning even when task metadata itself stays untouched.
	future, _ := json.Marshal(struct {
		Version int `json:"version"`
		providers.TaskMeta
	}{99, callerTask})
	callerFile, _ := providers.TaskFile(callerTask.ID, "meta.json")
	if err := os.WriteFile(callerFile, future, 0600); err != nil {
		t.Fatal(err)
	}
	stored[callerTask.ID] = string(future)
	warnings := statefile.Warnings()
	params, _ := json.Marshal(argocli.Request{Method: "GET", Path: path})
	peer := control.Request{Method: "cli.request", Params: params}
	if err := s.ControlGate(os.Getpid(), &peer); err != nil || !peer.Agent {
		t.Fatalf("full task with unset claims lost its caller boundary: %+v %v", peer, err)
	}
	response, err := s.cliRequest(context.Background(), s.apiMux, argocli.Request{Method: "GET", Path: path}, cliCaller{Agent: peer.Agent})
	if err != nil || response.Status != http.StatusForbidden {
		t.Fatalf("unaffiliated full task read reports as user: %+v %v", response, err)
	}
	// Exercise the actual socket adapter, gate and HTTP provider together. A
	// synthetic wrapper identity names this test process; no CLI/terminal starts.
	if err := store.Write("run", "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	c := control.NewServer()
	t.Cleanup(func() { c.Close() })
	c.SetGate(s.ControlGate)
	s.RegisterCLIControl(c)
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", "run")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := control.Call(ctx, "cli.request", argocli.Request{Method: "GET", Path: path}, &response); err != nil || response.Status != 200 {
		t.Fatalf("socket/gate/HTTP report read: %+v %v", response, err)
	}
	for id, original := range manifests {
		dir, _ := store.Dir(id)
		data, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
		backups, _ := filepath.Glob(filepath.Join(dir, "manifest.json.pre-*"))
		if string(data) != original || len(backups) != 0 {
			t.Fatal("report authentication migrated a manifest", id)
		}
	}
	for id, original := range stored {
		file, _ := providers.TaskFile(id, "meta.json")
		data, _ := os.ReadFile(file)
		backups, _ := filepath.Glob(file + ".pre-*")
		if string(data) != original || len(backups) != 0 {
			t.Fatal("report gate migrated task metadata", id)
		}
	}
	if !reflect.DeepEqual(warnings, statefile.Warnings()) {
		t.Fatal("report caller authentication published statefile warnings")
	}
	writeTask(providers.TaskMeta{ID: "caller-task", Run: "run", Status: providers.TaskRunning, Autonomy: providers.AutonomyReadonly,
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())})
	peer = control.Request{Method: "cli.request", Params: params}
	if err := s.ControlGate(os.Getpid(), &peer); err == nil {
		t.Fatal("read-only task gained a previously forbidden CLI control capability")
	}
	previous.TaskID, previous.Report.Summary = "other-family", "PRIVATE_FOREIGN_REPORT"
	writeTask(previous)
	w = request(path)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &view) != nil || view.Previous != nil || view.Unavailable.Code != "family_mismatch" || strings.Contains(w.Body.String(), "PRIVATE_FOREIGN_REPORT") {
		t.Fatalf("previous boundary: %d %s", w.Code, w.Body)
	}
}
