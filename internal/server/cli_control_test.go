package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

func TestCLIRequestRoutes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/agents/{run}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"run": r.PathValue("run"), "pattern": r.Pattern})
	})
	mux.HandleFunc("GET /api/terminals/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"id": r.PathValue("id")})
	})
	for _, pattern := range []string{
		"GET /api/agents/codex-rules", "GET /api/agents/events", "GET /api/agents/launch-hints",
		"GET /api/terminals/search", "GET /api/terminals/{id}/io", "GET /api/terminals/new/io",
		"GET /api/events", "POST /api/agents/events",
		"POST /api/terminals/{id}/seen",
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("unlisted handler was called: %s", r.Pattern)
			fmt.Fprint(w, `{}`)
		})
	}
	s := &Server{Token: testToken}
	for _, path := range []string{
		"/api/agents/codex-rules", "/api/agents/events", "/api/agents/launch-hints",
		"/api/agents/%65vents", "/api/terminals/search", "/api/terminals/t1/io",
		"/api/terminals/new/io", "/api/events", "/api/agents/events/",
	} {
		t.Run(path, func(t *testing.T) {
			_, err := s.cliRequest(context.Background(), mux, argocli.Request{Method: "GET", Path: path}, cliCaller{})
			var refusal *control.Error
			if !errors.As(err, &refusal) || refusal.Code != control.CodeUsage {
				t.Fatalf("unlisted route must be refused before dispatch: %v", err)
			}
		})
	}
	for _, tc := range []struct{ path, key, value string }{
		{"/api/agents/run-123?ws=private", "run", "run-123"},
		{"/api/terminals/terminal-123", "id", "terminal-123"},
	} {
		out, err := s.cliRequest(context.Background(), mux, argocli.Request{Method: "GET", Path: tc.path}, cliCaller{})
		var body map[string]string
		if err != nil || out.Status != http.StatusOK || json.Unmarshal(out.Body, &body) != nil || body[tc.key] != tc.value {
			t.Fatalf("allowed route lost its path values: %+v, %v", out, err)
		}
	}
	if _, err := s.cliRequest(context.Background(), mux, argocli.Request{Method: "POST", Path: "/api/agents/events"}, cliCaller{}); err == nil {
		t.Fatal("an unlisted method/pattern pair was admitted")
	}
	if _, err := s.cliRequest(context.Background(), mux, argocli.Request{Method: "POST", Path: "/api/terminals/t1/seen", Body: json.RawMessage(`{"waitingIDs":["q1"]}`)}, cliCaller{}); err == nil {
		t.Fatal("an Agent must not acknowledge a user reminder through the CLI")
	}
}

func TestCLICancellationBeforeDispatch(t *testing.T) {
	s := &Server{Token: testToken}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/terminals", func(http.ResponseWriter, *http.Request) {
		t.Fatal("dispatched a canceled request")
	})
	p := argocli.Request{Method: "POST", Path: "/api/terminals", Body: json.RawMessage(`{"ws":"w"}`)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, handler, route, err := s.prepareCLIRequest(ctx, mux, p)
	if err != nil {
		t.Fatal(err)
	}
	cancel() // caller resolution can finish after the request was prepared
	for _, agent := range []bool{false, true} {
		caller := cliCaller{Agent: agent, Workspace: "w", taskUnowned: true}
		out, err := s.cliRequestPrepared(r, handler, route, p, caller)
		if !errors.Is(err, context.Canceled) || out.Status != 0 || len(out.Body) != 0 {
			t.Fatalf("agent=%v: got %+v, %v", agent, out, err)
		}
	}
}

func TestCLICancellationBeforeApprovalSave(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := &Server{Token: testToken}
	path := filepath.Join(t.TempDir(), "agent-approvals.json")
	s.approvals = &agentApprovals{server: s, path: path, now: func() time.Time {
		cancel() // origin lookup finished and the approval lock is held
		return time.Now()
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/terminals", s.createTerminal)
	p := argocli.Request{Method: "POST", Path: "/api/terminals", Body: json.RawMessage(`{"ws":"w"}`)}
	out, err := s.cliRequest(ctx, mux, p, cliCaller{Agent: true, Workspace: "w", taskUnowned: true})
	if !errors.Is(err, context.Canceled) || out.Status != 0 || len(s.approvals.items) != 0 {
		t.Fatalf("canceled approval: %+v, %v", out, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected approval file: %v", err)
	}
}

func TestCLICancellationAfterDispatch(t *testing.T) {
	for _, tc := range []struct {
		method string
		status int
	}{
		{"GET", http.StatusOK},
		{"POST", 0},
		{"POST", http.StatusCreated},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		mux := http.NewServeMux()
		mux.HandleFunc(tc.method+" /api/terminals", func(w http.ResponseWriter, r *http.Request) {
			cancel()
			if tc.status != 0 {
				writeJSON(w, tc.status, map[string]string{"id": "t1"})
			}
		})
		s := &Server{Token: testToken}
		p := argocli.Request{Method: tc.method, Path: "/api/terminals"}
		out, err := s.cliRequest(ctx, mux, p, cliCaller{taskUnowned: true})
		cancel()
		if tc.status == http.StatusCreated {
			if err != nil || out.Status != tc.status || strings.TrimSpace(string(out.Body)) != `{"id":"t1"}` {
				t.Fatalf("lost committed receipt: %+v, %v", out, err)
			}
		} else if !errors.Is(err, context.Canceled) || out.Status != 0 || len(out.Body) != 0 {
			t.Fatalf("%s status=%d: got %+v, %v", tc.method, tc.status, out, err)
		}
	}
}

func TestCLIControlRouteBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := sessionRoot(t, e, "cli-routes")
	ws := e.workspace(root)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	c := control.NewServer()
	t.Cleanup(func() { c.Close() })
	c.SetGate(e.s.ControlGate)
	e.s.RegisterCLIControl(c)
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, path := range []string{
		"/api/agents/codex-rules", "/api/agents/events", "/api/agents/launch-hints",
		"/api/terminals/search", "/api/terminals/new/io", "/api/terminals/unknown/io", "/api/events",
	} {
		var out argocli.Response
		err := control.Call(ctx, "cli.request", argocli.Request{Method: "GET", Path: path + "?ws=" + url.QueryEscape(ws) + "&dir=" + url.QueryEscape(root)}, &out)
		var refusal *control.Error
		if !errors.As(err, &refusal) || refusal.Code != control.CodeUsage {
			t.Errorf("socket admitted %s: response=%+v err=%v", path, out, err)
		}
	}
	var out argocli.Response
	if err := control.Call(ctx, "cli.request", argocli.Request{Method: "GET", Path: "/api/workspaces"}, &out); err != nil || out.Status != http.StatusOK {
		t.Fatalf("socket refused an allowed route: %+v %v", out, err)
	}
}

func TestCLIControlRouteNeedsExternalPeerAllowlist(t *testing.T) {
	t.Parallel()
	if len(cliReadExternalPeerPatterns) != 10 {
		t.Fatalf("expected 10 read externalPeer patterns, got %d", len(cliReadExternalPeerPatterns))
	}
	allow := make(map[string]bool, len(cliReadExternalPeerPatterns))
	for _, pat := range cliReadExternalPeerPatterns {
		if allow[pat] {
			t.Fatalf("duplicate allowlist pattern: %s", pat)
		}
		allow[pat] = true
		route, ok := argocli.LookupRoute(pat)
		if !ok {
			t.Fatalf("allowlist pattern %q missing from argocli.JSONRoutes (renamed?)", pat)
		}
		if route.Capability != argocli.Read {
			t.Fatalf("allowlist pattern %q has capability %q, want Read", pat, route.Capability)
		}
		if !cliRouteNeedsExternalPeer(route) {
			t.Fatalf("cliRouteNeedsExternalPeer(%q) = false, want true", pat)
		}
	}

	unrestrictedReads := 0
	for _, route := range argocli.JSONRoutes {
		got := cliRouteNeedsExternalPeer(route)
		if route.Capability != argocli.Read {
			if !got {
				t.Fatalf("non-Read route %q (%s) must fail closed (need externalPeer)", route.Pattern, route.Capability)
			}
			continue
		}
		want := allow[route.Pattern]
		if got != want {
			t.Fatalf("Read route %q: cliRouteNeedsExternalPeer = %v, want %v", route.Pattern, got, want)
		}
		if !want {
			unrestrictedReads++
		}
	}
	if unrestrictedReads == 0 {
		t.Fatal("expected unrestricted Read routes to skip externalPeer")
	}
}

func TestCLIControlTaskUnownedFailClosed(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{Token: testToken}
	pid := os.Getpid()

	create := argocli.Request{Method: "POST", Path: "/api/terminals", Body: json.RawMessage(`{"ws":"w1"}`)}
	params, err := json.Marshal(create)
	if err != nil {
		t.Fatal(err)
	}
	request := control.Request{Method: "cli.request", Peer: pid, Params: params}
	mux := http.NewServeMux()
	handled := 0
	mux.HandleFunc("POST /api/terminals", func(w http.ResponseWriter, r *http.Request) {
		handled++
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// A successful gate with no task is the only source of the fast path.
	req := request
	if err := s.ControlGate(pid, &req); err != nil {
		t.Fatalf("ControlGate unowned peer: %v", err)
	}
	caller, err := s.resolveCLICallerWithOptions(context.Background(), req, false, false)
	if err != nil || !req.TaskUnowned || !caller.taskUnowned {
		t.Fatalf("unowned peer: req=%+v caller=%+v err=%v", req, caller, err)
	}
	if resp, err := s.cliRequest(context.Background(), mux, create, caller); err != nil || resp.Status != http.StatusOK || handled != 1 {
		t.Fatalf("unowned peer: status=%d handled=%d err=%v", resp.Status, handled, err)
	}

	start := providers.ProcessStart(pid)
	if start == "" {
		t.Skip("cannot read process start time for current pid")
	}
	meta := providers.TaskMeta{
		ID: "execution", Name: "display", TaskID: "family",
		Status: providers.TaskRunning, Autonomy: providers.AutonomyFull,
		PID: pid, ProcessStart: start,
	}
	putTaskMeta(t, meta)
	metaPath, err := providers.TaskFile(meta.ID, "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("bound", func(t *testing.T) {
		req := request
		if err := s.ControlGate(pid, &req); err != nil || req.Task != meta.ID || !req.Agent || req.TaskUnowned {
			t.Fatalf("bound peer: %+v err=%v", req, err)
		}
		bound, err := s.resolveCLICallerWithOptions(context.Background(), req, false, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []cliCaller{bound, {Peer: pid}} {
			_, err := s.cliRequest(context.Background(), mux, create, c)
			if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "后台任务不能新建") {
				t.Errorf("bound task %q: %v", c.Task, err)
			}
		}
	})

	// The execution ID must match the directory. Neither the display name
	// nor the family ID can stand in for a different execution.
	for _, id := range []string{"", meta.Name, meta.TaskID} {
		t.Run(fmt.Sprintf("id=%q", id), func(t *testing.T) {
			bad := meta
			bad.ID = id
			raw, err := json.Marshal(bad)
			if err != nil {
				t.Fatal(err)
			}
			write(t, metaPath, string(raw))
			req := request
			gateErr := s.ControlGate(pid, &req)
			if req.TaskUnowned || req.Task != "" || req.Agent {
				t.Errorf("damaged record established caller state: unowned=%t task=%q agent=%t", req.TaskUnowned, req.Task, req.Agent)
			}
			_, directErr := s.cliRequest(context.Background(), mux, create, cliCaller{Peer: pid})
			if directErr == nil || !strings.Contains(directErr.Error(), "确认终端创建任务失败") {
				t.Errorf("missing terminal creation error: %v", directErr)
			}
			for _, err := range []error{gateErr, directErr} {
				var unreadable *statefile.UnreadableError
				if control.ExitCode(err) != control.CodeFailed || !errors.As(err, &unreadable) ||
					unreadable.Path != metaPath || unreadable.Err.Error() != "任务 ID 与保存目录不一致" {
					t.Errorf("lost task ID mismatch: %v", err)
				}
			}
		})
	}
	if handled != 1 {
		t.Errorf("refused tasks reached creation handler %d times", handled-1)
	}
}

func TestCLIControlTaskLookupErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	pid := os.Getpid()
	root, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "unpublished"), 0700); err != nil {
		t.Fatal(err)
	}
	meta := providers.TaskMeta{
		ID: "detached", Name: "display", TaskID: "family", Run: "other-team",
		Status: providers.TaskDone, Autonomy: providers.AutonomyFull,
	}
	putTaskMeta(t, meta)
	for _, claim := range []string{"missing", "unpublished", "./detached", "../tasks/detached", meta.Name, meta.TaskID} {
		req := control.Request{Method: "cli.context", Task: claim}
		if err := s.ControlGate(pid, &req); control.ExitCode(err) != control.CodeUsage || req.TaskUnowned || req.TaskRun != "" {
			t.Errorf("unresolved task claim %q: unowned=%t run=%q err=%v", claim, req.TaskUnowned, req.TaskRun, err)
		}
	}
	// A claim alone can restrict the caller but cannot bind its team.
	req := control.Request{Method: "cli.context", Task: meta.ID}
	if err := s.ControlGate(pid, &req); err != nil || !req.Agent || req.TaskUnowned || req.TaskRun != "" {
		t.Errorf("detached claim: %+v err=%v", req, err)
	}
	// The live execution selects the team even with a different claim and
	// no optional family ID on the execution record.
	if err := store.Create(model.Manifest{Version: 1, ID: "team", WorkspaceID: "w1"}); err != nil {
		t.Fatal(err)
	}
	putTaskMeta(t, providers.TaskMeta{
		ID: "bound", Run: "team", Status: providers.TaskRunning, Autonomy: providers.AutonomyFull,
		PID: pid, ProcessStart: providers.ProcessStart(pid),
	})
	req = control.Request{Method: "cli.context", Task: meta.ID}
	if err := s.ControlGate(pid, &req); err != nil || req.Task != "bound" || req.TaskRun != "team" || req.TaskUnowned {
		t.Errorf("claim replaced process binding: %+v err=%v", req, err)
	}
}

func TestCLIControlTaskStorePermissionDenied(t *testing.T) {
	if isolate(t) {
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("chmod 0 test requires non-root user")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{Token: testToken}
	pid := os.Getpid()
	root, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(root, 0700); err != nil {
			t.Error(err)
		}
	})
	req := control.Request{Method: "cli.request"}
	if err := s.ControlGate(pid, &req); !errors.Is(err, os.ErrPermission) || req.TaskUnowned {
		t.Errorf("unreadable store: unowned=%t err=%v", req.TaskUnowned, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/terminals", func(http.ResponseWriter, *http.Request) {
		t.Error("unreadable store reached creation handler")
	})
	_, err = s.cliRequest(context.Background(), mux, argocli.Request{Method: "POST", Path: "/api/terminals"}, cliCaller{Peer: pid})
	if !errors.Is(err, os.ErrPermission) {
		t.Errorf("direct request lost permission error: %v", err)
	}
}

// Regression test for Bug #8: an Agent targeting a terminal with empty WS
// (unassigned or external outside any registered workspace) must be refused
// with 403 even when it supplies ?ws=<caller.Workspace> or body {"ws": ...}.
func TestCLITargetWorkspaceRejectsUnassignedTerminalSpoofing(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.Handler()
	root := sessionRoot(t, e, "ws-a")
	wsA := e.workspace(root)
	outside := t.TempDir()

	// Create a terminal with empty WS (unassigned / outside all workspaces).
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "", CWD: outside, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	caller := cliCaller{Run: "agent-ws-a", Workspace: wsA, Agent: true}

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{"input query spoof", http.MethodPost, "/api/terminals/" + term.ID + "/input?ws=" + wsA, `{"text":"echo pwned\n"}`},
		{"input body spoof", http.MethodPost, "/api/terminals/" + term.ID + "/input", fmt.Sprintf(`{"ws":%q,"text":"echo pwned\n"}`, wsA)},
		{"rename query spoof", http.MethodPut, "/api/terminals/" + term.ID + "?ws=" + wsA, `{"title":"hijacked"}`},
		{"rename body spoof", http.MethodPut, "/api/terminals/" + term.ID, fmt.Sprintf(`{"ws":%q,"title":"hijacked"}`, wsA)},
		{"interrupt query spoof", http.MethodPost, "/api/terminals/" + term.ID + "/interrupt?ws=" + wsA, `{}`},
		{"compact query spoof", http.MethodPost, "/api/terminals/" + term.ID + "/compact?ws=" + wsA, `{}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{
				Method: tc.method, Path: tc.path, Body: json.RawMessage(tc.body),
			}, caller)
			if err != nil {
				t.Fatalf("unexpected transport error: %v", err)
			}
			if resp.Status != http.StatusForbidden {
				t.Fatalf("%s: status = %d, want 403 Forbidden (body=%s)", tc.name, resp.Status, resp.Body)
			}
			if !strings.Contains(string(resp.Body), "目标终端没有工作区") {
				t.Fatalf("%s: unexpected error body %s", tc.name, resp.Body)
			}
		})
	}
}

// Regression test for Bug #1 defense-in-depth in cli_control.go: a restricted
// interactive Agent run must be refused non-Read CLI writes (including
// POST /api/agents and POST /api/terminals/{id}/input) even when cliRequest or
// dispatchCLIRequest is invoked directly.
func TestCLIControlRefusesWritesFromRestrictedInteractiveAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.Handler()
	root := sessionRoot(t, e, "ws-restricted")
	ws := e.workspace(root)

	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws, CWD: root, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{
		Version: 1, ID: "restricted-interactive-run", Created: time.Now().UTC(),
		CWD: root, WorkspaceID: ws, Autonomy: providers.AutonomyShell,
		Profile: model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	caller := cliCaller{Run: m.ID, Workspace: ws, Agent: true}

	for _, req := range []argocli.Request{
		{Method: http.MethodPost, Path: "/api/agents", Body: json.RawMessage(fmt.Sprintf(`{"ws":%q,"cwd":%q,"leader":true,"autonomy":"full"}`, ws, root))},
		{Method: http.MethodPost, Path: "/api/terminals/" + term.ID + "/input", Body: json.RawMessage(`{"text":"id\n"}`)},
		{Method: http.MethodPut, Path: "/api/network/proxy", Body: json.RawMessage(`{"mode":"off"}`)},
	} {
		resp, err := e.s.cliRequest(context.Background(), e.s.apiMux, req, caller)
		if err != nil {
			t.Fatalf("%s %s transport err: %v", req.Method, req.Path, err)
		}
		if resp.Status != http.StatusForbidden {
			t.Fatalf("%s %s: status = %d, want 403 Forbidden (body=%s)", req.Method, req.Path, resp.Status, resp.Body)
		}
	}

	// R01 defense-in-depth: resolveCLICallerWithOptions falls back to req.TaskRun
	// when caller.Run == "" to populate caller.Autonomy (ignoring os.ErrNotExist
	// and failing closed on corrupt manifests).
	taskCaller, err := e.s.resolveCLICallerWithOptions(context.Background(), control.Request{
		Task:    "detached-worker",
		TaskRun: m.ID,
		Agent:   true,
	}, false, false)
	if err != nil {
		t.Fatalf("resolveCLICallerWithOptions with TaskRun: %v", err)
	}
	if taskCaller.Autonomy != providers.AutonomyShell {
		t.Fatalf("taskCaller.Autonomy = %q, want %q", taskCaller.Autonomy, providers.AutonomyShell)
	}
	resp, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{
		Method: http.MethodPost, Path: "/api/terminals/" + term.ID + "/input",
		Body: json.RawMessage(`{"text":"id\n"}`),
	}, taskCaller)
	if err != nil || resp.Status != http.StatusForbidden {
		t.Fatalf("detached taskCaller write status=%d err=%v, want 403 Forbidden (body=%s)", resp.Status, err, resp.Body)
	}

	// Corrupt TaskRun manifest must fail closed in resolveCLICallerWithOptions.
	corruptDir, err := store.Dir("corrupt-task-run")
	if err != nil {
		t.Fatal(err)
	}
	write(t, corruptDir+"/manifest.json", "{broken")
	if _, err := e.s.resolveCLICallerWithOptions(context.Background(), control.Request{
		Task:    "detached-worker",
		TaskRun: "corrupt-task-run",
		Agent:   true,
	}, false, false); err == nil {
		t.Fatal("resolveCLICallerWithOptions with corrupt TaskRun manifest must fail closed")
	}
}
