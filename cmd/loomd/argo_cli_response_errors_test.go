package main

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestArgoCLINullContextAugmentation(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	var contexts, requests atomic.Int32
	c := control.NewServer()
	defer c.Close()
	c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
		contexts.Add(1)
		return nil, nil
	})
	c.Handle("cli.request", func(context.Context, control.Request) (any, error) {
		requests.Add(1)
		return argocli.Response{Status: 200, Body: json.RawMessage(`{"status":"ok"}`)}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"context"}, {"context", "--json"}, {"context", "--explain=false"}, {"context", "--explain"}, {"status"}} {
		var out strings.Builder
		before := contexts.Load()
		err := argoCLI(args, nil, &out, io.Discard)
		if args[0] == "status" || args[len(args)-1] == "--explain" {
			if err == nil || commandExitCode(err) != control.CodeFailed || out.Len() != 0 || !strings.Contains(err.Error(), "cli.context 返回 null") || !strings.Contains(err.Error(), "argo-cli context") || !strings.Contains(err.Error(), "argo-cli doctor") {
				t.Fatalf("%v: exit=%d err=%v stdout=%q", args, commandExitCode(err), err, out.String())
			}
		} else if err != nil || strings.TrimSpace(out.String()) != "null" {
			t.Fatalf("%v changed the raw response: err=%v stdout=%q", args, err, out.String())
		}
		if contexts.Load()-before != 1 || requests.Load() != 0 {
			t.Fatalf("%v: context calls=%d HTTP requests=%d", args, contexts.Load()-before, requests.Load())
		}
	}
}

func TestArgoCLIHTTPResponseErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, method, path, body, output, message string
		status, code                              int
	}{
		{name: "empty query", method: "GET", path: "/api/sessions/sources?ws=fixture", status: 200, code: 1, message: "返回空响应正文，查询结果未知"},
		{name: "no content query", method: "GET", path: "/api/workspaces", status: 204, code: 1, message: "返回空响应正文，查询结果未知"},
		{name: "empty collection", method: "GET", path: "/api/workspaces", status: 200, body: `[]`, output: `[]`},
		{name: "null preserved", method: "GET", path: "/api/workspaces", status: 200, body: `null`, output: `null`},
		{name: "empty source counts", method: "GET", path: "/api/sessions/sources?ws=fixture", status: 200, body: `{"dirs":[],"here":0,"elsewhere":0,"unassigned":0,"undeclared":[]}`, output: `{"dirs":[],"here":0,"elsewhere":0,"unassigned":0,"undeclared":[]}`},
		{name: "no content mutation", method: "DELETE", path: "/api/sessions/fixture", status: 204, output: `{"ok":true}`},
		{name: "bad request", method: "GET", path: "/api/sessions/sources", status: 400, body: `{"error":"fixture missing workspace"}`, code: 2, message: "HTTP 400: fixture missing workspace"},
		{name: "forbidden", method: "GET", path: "/api/workspaces", status: 403, body: `{"error":"fixture permission denied"}`, code: 1, message: "HTTP 403: fixture permission denied"},
		{name: "missing", method: "GET", path: "/api/workspaces", status: 404, body: `null`, code: 1, message: "HTTP 404: 接口请求失败，状态码 404"},
		{name: "conflict", method: "GET", path: "/api/workspaces", status: 409, body: `{"error":"fixture conflict"}`, code: 1, message: "HTTP 409: fixture conflict"},
		{name: "server error", method: "GET", path: "/api/workspaces", status: 500, body: `{"error":"fixture unavailable"}`, code: 1, message: "HTTP 500: fixture unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliHome(t)
			var calls atomic.Int32
			c := control.NewServer()
			defer c.Close()
			c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
				calls.Add(1)
				var request argocli.Request
				if err := json.Unmarshal(req.Params, &request); err != nil {
					return nil, err
				}
				if request.Method != tc.method || request.Path != tc.path {
					t.Errorf("unexpected request: %+v", request)
				}
				return argocli.Response{Status: tc.status, Body: json.RawMessage(tc.body)}, nil
			})
			socket, err := control.SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Listen(socket); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder
			err = argoCLI([]string{"api", tc.method, tc.path}, nil, &out, io.Discard)
			if commandExitCode(err) != tc.code || calls.Load() != 1 {
				t.Fatalf("exit=%d want=%d calls=%d err=%v", commandExitCode(err), tc.code, calls.Load(), err)
			}
			if tc.code != 0 {
				if err == nil || out.Len() != 0 || !strings.Contains(err.Error(), tc.message) {
					t.Fatalf("err=%v stdout=%q", err, out.String())
				}
				if tc.status >= 200 && tc.status < 300 && (!strings.Contains(err.Error(), tc.method+" "+tc.path) || !strings.Contains(err.Error(), "argo-cli doctor")) {
					t.Fatalf("empty response lost diagnostics: %v", err)
				}
				return
			}
			var got, want any
			if json.Unmarshal([]byte(out.String()), &got) != nil || json.Unmarshal([]byte(tc.output), &want) != nil {
				t.Fatalf("invalid output %q", out.String())
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("stdout=%v want=%v", got, want)
			}
		})
	}
}
