package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// fakeBrowserHost is the Mac app's side of /api/browser/host.
type fakeBrowserHost struct {
	t     *testing.T
	conn  *websocket.Conn
	epoch string
}

func (f *fakeBrowserHost) send(m map[string]any) {
	f.t.Helper()
	m["epoch"] = f.epoch
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := wsjson.Write(ctx, f.conn, m); err != nil {
		f.t.Fatal(err)
	}
}

// next reads frames until one of the given type.
func (f *fakeBrowserHost) next(kind string) map[string]any {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		var m map[string]any
		if err := wsjson.Read(ctx, f.conn, &m); err != nil {
			f.t.Fatalf("waiting for %s: %v", kind, err)
		}
		if m["type"] == kind {
			return m
		}
	}
}

// stdioMCP is a real `loomd browser mcp` process.
type stdioMCP struct {
	t   *testing.T
	in  io.WriteCloser
	out *bufio.Scanner
	id  int
}

func startBrowserMCP(t *testing.T, e *e2e, args ...string) *stdioMCP {
	t.Helper()
	cmd := exec.Command(e.bin, append([]string{"browser"}, append(args, "mcp")...)...)
	cmd.Env = e.env
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close() // the server exits at end of input
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			t.Error("argo browser mcp did not exit at end of input")
		}
	})
	sc := bufio.NewScanner(out)
	sc.Buffer(nil, 64<<20)
	return &stdioMCP{t: t, in: in, out: sc}
}

func (s *stdioMCP) request(method string, params any) int {
	s.t.Helper()
	s.id++
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": params})
	if _, err := s.in.Write(append(b, '\n')); err != nil {
		s.t.Fatal(err)
	}
	return s.id
}

func (s *stdioMCP) notify(method string) {
	s.t.Helper()
	if _, err := fmt.Fprintf(s.in, `{"jsonrpc":"2.0","method":%q}`+"\n", method); err != nil {
		s.t.Fatal(err)
	}
}

// reply reads the next line, which must answer id (calls here are sequential).
func (s *stdioMCP) reply(id int) map[string]any {
	s.t.Helper()
	if !s.out.Scan() {
		s.t.Fatalf("no reply to %d: %v", id, s.out.Err())
	}
	var r map[string]any
	if err := json.Unmarshal(s.out.Bytes(), &r); err != nil {
		s.t.Fatal(err)
	}
	if got, _ := r["id"].(float64); int(got) != id {
		s.t.Fatalf("reply %v, want id %d", r, id)
	}
	return r
}

func toolText(t *testing.T, r map[string]any) (string, bool) {
	t.Helper()
	res, ok := r["result"].(map[string]any)
	if !ok {
		t.Fatalf("tools/call reply %v", r)
	}
	var text []string
	for _, c := range res["content"].([]any) {
		if s, ok := c.(map[string]any)["text"].(string); ok {
			text = append(text, s)
		}
	}
	isErr, _ := res["isError"].(bool)
	return strings.Join(text, ""), isErr
}

// TestE2EBrowserMCPWaitsForGrant: real loomd serve, a fake Mac host and the
// real stdio MCP server. An Agent calls a tool → the Mac is asked → the user
// allows → click → the result carries the page diff. Also: the unauthorized
// failure without waiting, and a denial while waiting.
func TestE2EBrowserMCPWaitsForGrant(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	var ws1, ws2 struct{ ID string }
	for _, p := range []struct {
		name string
		out  any
	}{{"mcp-a", &ws1}, {"mcp-b", &ws2}} {
		root := filepath.Join(e.base, "home", p.name)
		os.MkdirAll(root, 0755)
		if status := e.project(p.name, []string{root}, p.out); status != http.StatusOK {
			t.Fatalf("project %s: %d", p.name, status)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/browser/host", e.port()), &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + e.token}, "Origin": {fmt.Sprintf("http://127.0.0.1:%d", e.port())}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 20)
	host := &fakeBrowserHost{t: t, conn: conn}
	var hello map[string]any
	if err := wsjson.Read(ctx, conn, &hello); err != nil || hello["type"] != "hello" {
		t.Fatalf("hello %v %v", hello, err)
	}
	host.epoch = hello["epoch"].(string)
	host.send(map[string]any{"type": "ready", "protocol": 1, "revision": hello["revision"]})
	for deadline := time.Now().Add(5 * time.Second); ; {
		var st struct {
			Host struct{ Ready bool }
		}
		if e.api(http.MethodGet, "/api/browser/tabs?ws="+ws1.ID, nil, &st) == http.StatusOK && st.Host.Ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("host never ready")
		}
		time.Sleep(50 * time.Millisecond)
	}

	mcp := startBrowserMCP(t, e, "--workspace", ws1.ID, "--grant-wait", "20")
	id := mcp.request("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "e2e", "version": "1"}})
	if init := mcp.reply(id)["result"].(map[string]any); init["serverInfo"].(map[string]any)["name"] != "argo-browser" {
		t.Fatalf("initialize %v", init)
	}
	mcp.notify("notifications/initialized")
	id = mcp.request("tools/list", map[string]any{})
	if tools := mcp.reply(id)["result"].(map[string]any)["tools"].([]any); len(tools) != 24 {
		t.Fatalf("%d tools", len(tools))
	}

	// Not allowed yet: the call asks the Mac user and waits.
	id = mcp.request("tools/call", map[string]any{"name": "browser_open", "arguments": map[string]any{"url": "https://example.com/"}})
	req := host.next("grantRequest")
	if req["workspace"] != ws1.ID || req["workspaceName"] != "mcp-a" {
		t.Fatalf("grantRequest %v", req)
	}
	host.send(map[string]any{"type": "grant", "token": "g_e2e_allow", "workspace": ws1.ID})
	cmd := host.next("command")
	if cmd["op"] != "open" {
		t.Fatalf("command %v", cmd)
	}
	host.send(map[string]any{"type": "reply", "id": cmd["id"], "ok": true, "result": map[string]any{"tabState": map[string]any{"url": "https://example.com/", "title": "Example", "seq": 1}}})
	if text, isErr := toolText(t, mcp.reply(id)); isErr {
		t.Fatalf("open: %s", text)
	}

	id = mcp.request("tools/call", map[string]any{"name": "browser_click", "arguments": map[string]any{"ref": "@e3", "diff": true}})
	cmd = host.next("command")
	args, _ := cmd["args"].(map[string]any)
	if cmd["op"] != "click" || args["ref"] != "e3" || args["diff"] != true {
		t.Fatalf("click command %v", cmd)
	}
	host.send(map[string]any{"type": "reply", "id": cmd["id"], "ok": true, "result": map[string]any{"x": 10, "y": 20,
		"page":     map[string]any{"url": "https://example.com/done", "title": "完成", "navigated": true},
		"snapshot": "[与上次快照相比：+1 -0 行]\n+ - heading \"完成\" [level=1] [ref=e9]\n"}})
	text, isErr := toolText(t, mcp.reply(id))
	if isErr || text != "已点击\n页面（已导航）：完成  https://example.com/done\n[与上次快照相比：+1 -0 行]\n+ - heading \"完成\" [level=1] [ref=e9]\n" {
		t.Fatalf("click: %v %q", isErr, text)
	}

	// Another workspace without waiting: fails at once, nothing is asked.
	now := startBrowserMCP(t, e, "--workspace", ws2.ID, "--grant-wait", "0")
	id = now.request("tools/call", map[string]any{"name": "browser_open", "arguments": map[string]any{"url": "https://example.com/"}})
	if text, isErr := toolText(t, now.reply(id)); !isErr || !strings.HasPrefix(text, "浏览器当前不可用：") {
		t.Fatalf("unauthorized: %v %q", isErr, text)
	}
	// Waiting, and the user denies.
	other := startBrowserMCP(t, e, "--workspace", ws2.ID)
	id = other.request("tools/call", map[string]any{"name": "browser_snapshot", "arguments": map[string]any{"tab": "t1"}})
	req = host.next("grantRequest")
	if req["workspace"] != ws2.ID || req["current"] != ws1.ID {
		t.Fatalf("grantRequest %v", req)
	}
	host.send(map[string]any{"type": "grantRequestResult", "id": req["id"], "allowed": false, "reason": "denied"})
	if text, isErr := toolText(t, other.reply(id)); !isErr || !strings.HasPrefix(text, "浏览器当前不可用：") || !strings.Contains(text, "拒绝") {
		t.Fatalf("denied: %v %q", isErr, text)
	}

	if out, err := e.loomd("browser", "mcp", "--print-config"); err != nil || !strings.Contains(out, `"args":["browser","mcp"]`) || !strings.Contains(out, "mcp_servers.argo_browser={command=") {
		t.Fatalf("print-config: %v %s", err, out)
	}
}
