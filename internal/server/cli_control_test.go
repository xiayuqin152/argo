package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/ptyd"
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

	// 1. No task record for peer: ControlGate sets TaskUnowned = true.
	req := control.Request{
		Method: "cli.request",
		Params: json.RawMessage(`{"method":"GET","path":"/api/workspaces"}`),
	}
	if err := s.ControlGate(pid, &req); err != nil {
		t.Fatalf("ControlGate unowned peer: %v", err)
	}
	if !req.TaskUnowned {
		t.Fatal("expected ControlGate to set req.TaskUnowned = true when TaskCallerOf returns (nil, nil)")
	}
	// resolveCLICallerWithOptions propagates taskUnowned and honors needExternal=false.
	caller, err := s.resolveCLICallerWithOptions(context.Background(), req, false, false)
	if err != nil {
		t.Fatalf("resolveCLICallerWithOptions: %v", err)
	}
	if !caller.taskUnowned {
		t.Fatal("resolveCLICallerWithOptions did not propagate req.TaskUnowned")
	}

	// 2. Corrupted running task record with empty ID owned by peer:
	// ControlGate MUST leave TaskUnowned == false (never set true when task != nil),
	// and cliRequest (both default ungated and gated) MUST fail closed via TaskExecutionFromPeer.
	start := providers.ProcessStart(pid)
	if start == "" {
		t.Skip("cannot read process start time for current pid")
	}
	metaPath, err := providers.TaskFile("corrupt-empty-id", "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	rawMeta, err := json.Marshal(providers.TaskMeta{
		ID:           "",
		Status:       providers.TaskRunning,
		Autonomy:     providers.AutonomyFull,
		PID:          pid,
		ProcessStart: start,
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, metaPath, string(rawMeta))

	reqOwned := control.Request{
		Method: "cli.request",
		Params: json.RawMessage(`{"method":"POST","path":"/api/terminals","body":{"ws":"w1"}}`),
	}
	if err := s.ControlGate(pid, &reqOwned); err != nil {
		t.Fatalf("ControlGate with full-autonomy empty-id task: %v", err)
	}
	if reqOwned.TaskUnowned {
		t.Fatal("ControlGate must NOT set TaskUnowned = true when TaskCallerOf returns non-nil task (even with empty ID)")
	}
	if !reqOwned.Agent {
		t.Fatal("ControlGate must mark peer as Agent when task != nil")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/terminals", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// Default cliCaller (taskUnowned == false) fails closed on corrupted task record.
	_, err = s.cliRequest(context.Background(), mux, argocli.Request{
		Method: "POST",
		Path:   "/api/terminals",
		Body:   json.RawMessage(`{"ws":"w1"}`),
	}, cliCaller{Peer: pid})
	if err == nil || !strings.Contains(err.Error(), "确认终端创建任务失败") {
		t.Fatalf("expected fail-closed TaskExecutionFromPeer error when taskUnowned=false, got: %v", err)
	}

	// Explicitly trusted taskUnowned=true skips the redundant TaskExecutionFromPeer rescan.
	resp, err := s.cliRequest(context.Background(), mux, argocli.Request{
		Method: "POST",
		Path:   "/api/terminals",
		Body:   json.RawMessage(`{"ws":"w1"}`),
	}, cliCaller{Peer: pid, taskUnowned: true})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("expected taskUnowned=true to skip TaskExecutionFromPeer rescan, got status=%d err=%v", resp.Status, err)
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
