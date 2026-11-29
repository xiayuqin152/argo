package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/url"
	"strings"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
)

// Exercise the public command dispatcher against a private control socket;
// external sessions can have a trusted workspace without LOOM_* identity vars.
func TestArgoCLIResourceWorkspaceContext(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, current, identity, method, path, workspace, wantError string
		args                                                        []string
		contextCalls                                                int
		body                                                        bool
		contextError                                                bool
		noRequest                                                   bool
	}{
		{name: "sources external session", args: []string{"session", "sources"}, current: "trusted", contextCalls: 1, method: "GET", path: "/api/sessions/sources", workspace: "trusted"},
		{name: "sources managed terminal", args: []string{"session", "sources"}, current: "trusted", identity: "LOOM_TERMINAL_ID", contextCalls: 1, method: "GET", path: "/api/sessions/sources", workspace: "trusted"},
		{name: "sources explicit workspace", args: []string{"session", "sources", "--workspace", "chosen"}, method: "GET", path: "/api/sessions/sources", workspace: "chosen"},
		{name: "sources short workspace", args: []string{"session", "sources", "--ws=chosen"}, method: "GET", path: "/api/sessions/sources", workspace: "chosen"},
		{name: "sessions alias", args: []string{"sessions", "sources", "--ws", "chosen"}, method: "GET", path: "/api/sessions/sources", workspace: "chosen"},
		{name: "transcript external session", args: []string{"session", "transcript", "s1", "--engine", "codex"}, current: "trusted", contextCalls: 1, method: "GET", path: "/api/sessions/s1/transcript", workspace: "trusted"},
		{name: "transcript managed empty workspace keeps default", args: []string{"session", "transcript", "s1", "--workspace="}, current: "trusted", identity: "LOOM_TERMINAL_ID", contextCalls: 1, method: "GET", path: "/api/sessions/s1/transcript", workspace: "trusted"},
		{name: "handoff external session", args: []string{"session", "handoff", "s1"}, current: "trusted", contextCalls: 1, method: "GET", path: "/api/sessions/s1/handoff", workspace: "trusted"},
		{name: "handoff explicit workspace", args: []string{"session", "handoff", "s1", "--ws", "chosen"}, method: "GET", path: "/api/sessions/s1/handoff", workspace: "chosen"},
		{name: "resume external session", args: []string{"session", "resume", "s1", "--engine", "codex"}, current: "trusted", contextCalls: 1, method: "POST", path: "/api/sessions/s1/resume", workspace: "trusted", body: true},
		{name: "fork external session", args: []string{"session", "fork", "s1", "--engine", "codex"}, current: "trusted", contextCalls: 1, method: "POST", path: "/api/sessions/s1/fork", workspace: "trusted", body: true},
		{name: "resume explicit JSON", args: []string{"session", "resume", "s1", "--data", `{"ws":"chosen","engine":"codex"}`}, method: "POST", path: "/api/sessions/s1/resume", workspace: "chosen", body: true},
		{name: "files tree external session", args: []string{"files", "tree"}, current: "trusted", contextCalls: 1, method: "GET", path: "/api/files/tree", workspace: "trusted"},
		{name: "files search external session", args: []string{"files", "search", "--mode", "name", "--q", "needle"}, current: "trusted", contextCalls: 1, method: "GET", path: "/api/files/search", workspace: "trusted"},
		{name: "terminal create external session", args: []string{"terminal", "create"}, current: "trusted", contextCalls: 1, method: "POST", path: "/api/terminals", workspace: "trusted", body: true},
		{name: "agent create external session", args: []string{"agent", "create", "--profile", "fake"}, current: "trusted", contextCalls: 1, method: "POST", path: "/api/agents", workspace: "trusted", body: true},
		{name: "terminal create explicit alias", args: []string{"terminal", "create", "--ws", "chosen"}, current: "trusted", method: "POST", path: "/api/terminals", workspace: "chosen", body: true},
		{name: "agent create explicit workspace", args: []string{"agent", "create", "--workspace", "chosen"}, current: "trusted", method: "POST", path: "/api/agents", workspace: "chosen", body: true},
		{name: "unscoped list remains global", args: []string{"session", "list"}, current: "trusted", method: "GET", path: "/api/sessions/vault"},
		{name: "unscoped list empty workspace remains global", args: []string{"session", "list", "--workspace="}, current: "trusted", method: "GET", path: "/api/sessions/vault"},
		{name: "unscoped search remains global", args: []string{"session", "search", "--q", "needle"}, current: "trusted", method: "GET", path: "/api/sessions/vault"},
		{name: "unscoped terminal list remains global", args: []string{"terminal", "list"}, current: "trusted", method: "GET", path: "/api/terminals"},
		{name: "unscoped agent list remains global", args: []string{"agent", "list"}, current: "trusted", method: "GET", path: "/api/agents"},
		{name: "managed list keeps existing scope", args: []string{"session", "list"}, current: "trusted", identity: "LOOM_RUN_ID", contextCalls: 1, method: "GET", path: "/api/sessions/vault", workspace: "trusted"},
		{name: "sources has no current workspace", args: []string{"session", "sources"}, contextCalls: 1, noRequest: true, wantError: "--workspace ID"},
		{name: "transcript has no current workspace", args: []string{"session", "transcript", "s1"}, contextCalls: 1, noRequest: true, wantError: "--workspace ID"},
		{name: "resume has no current workspace", args: []string{"session", "resume", "s1"}, contextCalls: 1, noRequest: true, wantError: "--workspace ID"},
		{name: "files tree has no current workspace", args: []string{"files", "tree"}, contextCalls: 1, noRequest: true, wantError: "--workspace ID"},
		{name: "agent create has no current workspace", args: []string{"agent", "create", "--profile", "fake"}, contextCalls: 1, noRequest: true, wantError: "--workspace ID"},
		{name: "context failure is returned", args: []string{"session", "sources"}, contextCalls: 1, contextError: true, wantError: "context refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliHome(t)
			for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
				t.Setenv(key, "")
			}
			t.Setenv("LOOM_WORKSPACE_ID", "untrusted-env")
			if tc.identity != "" {
				t.Setenv(tc.identity, "caller")
			}
			c := control.NewServer()
			defer c.Close()
			contexts := make(chan bool, 4)
			requests := make(chan argocli.Request, 4)
			c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
				contexts <- true
				if tc.contextError {
					return nil, errors.New("context refused")
				}
				return map[string]string{"workspace": tc.current}, nil
			})
			c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
				var p argocli.Request
				if err := json.Unmarshal(req.Params, &p); err != nil {
					return nil, err
				}
				requests <- p
				u, err := url.Parse(p.Path)
				if err != nil {
					return nil, err
				}
				if u.Path == "/api/sessions/sources" && u.Query().Get("ws") == "" {
					return argocli.Response{Status: 400, Body: json.RawMessage(`{"error":"缺少 ws"}`)}, nil
				}
				return argocli.Response{Status: 200, Body: json.RawMessage(`{"ok":true}`)}, nil
			})
			socket, err := control.SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Listen(socket); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			err = argoCLI(tc.args, nil, &out, io.Discard)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("wanted %q, got %v", tc.wantError, err)
				}
			} else if err != nil || !strings.Contains(out.String(), `"ok": true`) {
				t.Fatalf("command failed: %v, output %q", err, out.String())
			}
			if len(contexts) != tc.contextCalls {
				t.Fatalf("context calls %d, want %d", len(contexts), tc.contextCalls)
			}
			if tc.contextError || tc.noRequest {
				if len(requests) != 0 {
					t.Fatal("dispatched after context resolution failed")
				}
				if tc.noRequest {
					if commandExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "--ws ID") || !strings.Contains(err.Error(), "argo-cli context") {
						t.Fatalf("missing workspace must return exit 2 with an actionable hint: %v", err)
					}
				}
				return
			}
			if len(requests) != 1 {
				t.Fatalf("requests %d, want 1", len(requests))
			}
			p := <-requests
			u, err := url.Parse(p.Path)
			if err != nil || p.Method != tc.method || u.Path != tc.path {
				t.Fatalf("request %s %s, want %s %s: %v", p.Method, p.Path, tc.method, tc.path, err)
			}
			workspace := u.Query().Get("ws")
			if tc.body {
				var body map[string]any
				if err := json.Unmarshal(p.Body, &body); err != nil {
					t.Fatal(err)
				}
				workspace, _ = body["ws"].(string)
			}
			if workspace != tc.workspace {
				t.Fatalf("workspace %q, want %q; request %s %s body %s", workspace, tc.workspace, p.Method, p.Path, p.Body)
			}
		})
	}
}

func TestArgoCLIResourceHelp(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t) // No daemon: help must be local and work before any API call.
	for _, args := range [][]string{
		{"session", "sources", "--help"},
		{"session", "sources", "-h"},
		{"sessions", "sources", "--help"},
		{"session", "transcript", "s1", "--help"},
		{"files", "tree", "--help"},
		{"terminal", "create", "--help"},
		{"agent", "create", "--help"},
	} {
		var out, stderr strings.Builder
		err := argoCLI(args, nil, &out, &stderr)
		if !errors.Is(err, flag.ErrHelp) || commandExitCode(err) != 0 {
			t.Fatalf("help %v: %v %s", args, err, stderr.String())
		}
		group := args[0]
		if group == "sessions" {
			group = "session"
		}
		wants := []string{"argo-cli " + group + " " + args[1], "--workspace", "--ws", "argo-cli context"}
		for _, want := range wants {
			if !strings.Contains(out.String(), want) {
				t.Errorf("help %v missing %q: %s", args, want, out.String())
			}
		}
	}
}

func TestArgoCLIResourceUsageHint(t *testing.T) {
	for _, args := range [][]string{
		{"session", "sources", "--not-an-option"},
		{"session", "transcript", "s1", "--before", "not-a-number"},
		{"files", "tree", "--not-an-option"},
	} {
		err := argoCLI(args, nil, io.Discard, io.Discard)
		want := "argo-cli " + args[0] + " " + args[1] + " --help"
		if commandExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "argo terminal") {
			t.Errorf("usage %v: want exit 2 and hint %q, got %v", args, want, err)
		}
	}
}
