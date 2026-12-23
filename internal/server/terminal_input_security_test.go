package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/ptyd"
)

func TestTerminalInputHTTPAuthAndScope(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	e.s.Handler()
	dirA := filepath.Join(e.home, "ws-a")
	dirB := filepath.Join(e.home, "ws-b")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	wsA := e.workspace(dirA)
	wsB := e.workspace(dirB)

	termA, err := e.s.PTY.Create(ptyd.CreateSpec{WS: wsA, CWD: dirA, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	termB, err := e.s.PTY.Create(ptyd.CreateSpec{WS: wsB, CWD: dirB, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}

	body := map[string]any{"data": "hello\n"}
	self := "http://" + e.host
	targetA := "/api/terminals/" + termA.ID + "/input"

	// Nonexistent terminal ID returns 404.
	if w := e.do(http.MethodPost, "/api/terminals/nonexistent/input", body, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("nonexistent terminal input: got %d %s, want 404", w.Code, w.Body)
	}

	// Shared POST auth/Origin rules: reject ?t=, missing credentials, missing/foreign Origin.
	authCases := []struct {
		name   string
		target string
		opts   []reqOpt
		want   int
	}{
		{"query token only", targetA + "?t=" + testToken, []reqOpt{origin(self)}, http.StatusUnauthorized},
		{"no credentials", targetA, nil, http.StatusUnauthorized},
		{"cookie without Origin", targetA, []reqOpt{e.pageCookie()}, http.StatusForbidden},
		{"cookie with foreign Origin", targetA, []reqOpt{e.pageCookie(), origin("http://evil.example")}, http.StatusForbidden},
		{"cookie with other port", targetA, []reqOpt{e.pageCookie(), origin("http://127.0.0.1:1")}, http.StatusForbidden},
		{"bearer with foreign Origin", targetA, []reqOpt{bearer, origin("http://evil.example")}, http.StatusForbidden},
		{"bearer with null Origin", targetA, []reqOpt{bearer, origin("null")}, http.StatusForbidden},
	}
	for _, tc := range authCases {
		if w := e.do(http.MethodPost, tc.target, body, tc.opts...); w.Code != tc.want {
			t.Errorf("%s: got %d %s, want %d", tc.name, w.Code, w.Body, tc.want)
		}
	}

	// Valid same-origin cookie and Bearer requests succeed.
	if w := e.do(http.MethodPost, targetA, body, e.pageCookie(), origin(self)); w.Code != http.StatusOK {
		t.Fatalf("same-origin cookie input: got %d %s, want 200", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, targetA, body, bearer); w.Code != http.StatusOK {
		t.Fatalf("bearer input: got %d %s, want 200", w.Code, w.Body)
	}

	// Cross-workspace terminal input by an Agent caller (WriteOwnWS) is refused with 403,
	// even when attempting to spoof ws via query or body.
	caller := cliCaller{Run: "agent-ws-a", Workspace: wsA, Agent: true, Autonomy: providers.AutonomyFull}
	crossCases := []struct {
		name string
		path string
		raw  string
	}{
		{"direct cross-workspace", "/api/terminals/" + termB.ID + "/input", `{"data":"x"}`},
		{"cross-workspace query spoof", "/api/terminals/" + termB.ID + "/input?ws=" + wsA, `{"data":"x"}`},
		{"cross-workspace body spoof", "/api/terminals/" + termB.ID + "/input", fmt.Sprintf(`{"ws":%q,"data":"x"}`, wsA)},
	}
	for _, tc := range crossCases {
		resp, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{
			Method: http.MethodPost, Path: tc.path, Body: json.RawMessage(tc.raw),
		}, caller)
		if err != nil {
			t.Fatalf("%s: unexpected transport error: %v", tc.name, err)
		}
		if resp.Status != http.StatusForbidden {
			t.Fatalf("%s: status = %d, want 403 (body=%s)", tc.name, resp.Status, resp.Body)
		}
		if !strings.Contains(string(resp.Body), "不属于调用方工作区") && !strings.Contains(string(resp.Body), "目标工作区不一致") {
			t.Fatalf("%s: unexpected error body %s", tc.name, resp.Body)
		}
	}

	// Same-workspace Agent caller succeeds on its own workspace terminal.
	sameResp, err := e.s.cliRequest(context.Background(), e.s.apiMux, argocli.Request{
		Method: http.MethodPost, Path: targetA, Body: json.RawMessage(`{"data":"ok\n"}`),
	}, caller)
	if err != nil || sameResp.Status != http.StatusOK {
		t.Fatalf("same-workspace agent input: status=%d err=%v body=%s", sameResp.Status, err, sameResp.Body)
	}
}
