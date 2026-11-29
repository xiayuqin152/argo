package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"loom/internal/argocli"
	"loom/internal/control"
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
