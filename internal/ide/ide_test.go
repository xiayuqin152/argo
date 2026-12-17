package ide

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/paths"
)

type fakeBridge struct {
	mu                     sync.Mutex
	opens                  []string
	diffs                  []string
	err                    error
	line, column           int
	preview, preserveFocus bool
}

func (b *fakeBridge) IDEOpen(ctx context.Context, ws, context, path string, preview, preserveFocus bool, line, column int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.opens = append(b.opens, path)
	b.line, b.column, b.preview, b.preserveFocus = line, column, preview, preserveFocus
	return b.err
}

func (b *fakeBridge) IDEDiff(ctx context.Context, ws, context, path, oldContent, newContent, title string, preview, preserveFocus bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.diffs = append(b.diffs, path+"\x00"+oldContent+"\x00"+newContent+"\x00"+title)
	return b.err
}

func (b *fakeBridge) diffCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.diffs)
}

func testEnv(t *testing.T) (home, root string) {
	t.Helper()
	base := t.TempDir()
	home = filepath.Join(base, "home")
	root = filepath.Join(base, "ws")
	os.MkdirAll(home, 0700)
	os.MkdirAll(root, 0700)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("LOOM_CLAUDE_IDE_LOCK_DIR", "")
	return home, root
}

func newTestManager(t *testing.T, b Bridge, followed *atomic.Bool) *Manager {
	t.Helper()
	m, err := New(Options{
		Bridge:   b,
		Followed: func(string) bool { return followed != nil && followed.Load() },
		Version:  "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	return m
}

func startTestSession(t *testing.T, m *Manager, root string) *Session {
	t.Helper()
	env, err := m.StartSession("run1", SessionInfo{
		WorkspaceID: "w1", Context: "root:" + root, CWD: root,
		Roots: []Root{{Path: root}},
	})
	if err != nil {
		t.Fatal(err)
	}
	port := 0
	for _, e := range env {
		if strings.HasPrefix(e, "CLAUDE_CODE_SSE_PORT=") {
			fmt.Sscanf(e, "CLAUDE_CODE_SSE_PORT=%d", &port)
		}
	}
	if port == 0 {
		t.Fatalf("no CLAUDE_CODE_SSE_PORT in %v", env)
	}
	m.mu.Lock()
	s := m.sessions["run1"]
	m.mu.Unlock()
	if s == nil || s.Port != port {
		t.Fatalf("session not registered: %+v", s)
	}
	return s
}

func dial(t *testing.T, s *Session, token string) *websocket.Conn {
	t.Helper()
	h := http.Header{}
	if token != "" {
		h.Set("X-Claude-Code-IDE-Authorization", token)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d", s.Port), &websocket.DialOptions{HTTPHeader: h, Subprotocols: []string{"mcp"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return c
}

// dialInitialized connects and completes one MCP initialize round-trip. serve
// registers the connection before it reads that request, so a response proves
// the session's broadcast set already contains this client.
func dialInitialized(t *testing.T, s *Session, token string) *websocket.Conn {
	t.Helper()
	c := dial(t, s, token)
	if r := rpc(t, c, 1, "initialize", map[string]any{"protocolVersion": "2025-03-26"}); r["result"] == nil {
		t.Fatalf("initialize: %v", r)
	}
	return c
}

func send(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, c *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func rpc(t *testing.T, c *websocket.Conn, id int, method string, params any) map[string]any {
	t.Helper()
	send(t, c, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	v := read(t, c)
	if v["id"] != float64(id) {
		t.Fatalf("id %v; want %d", v["id"], id)
	}
	return v
}

func callTool(t *testing.T, c *websocket.Conn, id int, name string, args map[string]any) map[string]any {
	t.Helper()
	return rpc(t, c, id, "tools/call", map[string]any{"name": name, "arguments": args})
}

func firstText(t *testing.T, res map[string]any) string {
	t.Helper()
	r, ok := res["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", res)
	}
	list, ok := r["content"].([]any)
	if !ok || len(list) == 0 {
		t.Fatalf("no content: %v", r)
	}
	return list[0].(map[string]any)["text"].(string)
}

func TestNativeMCPFileAndCancellation(t *testing.T) {
	_, root := testEnv(t)
	b := &fakeBridge{}
	s := Session{m: newTestManager(t, b, nil), Roots: []Root{{Path: root}}}
	res := s.request(t.Context(), rpcRequest{Method: "tools/list"})
	list := res.Result.(map[string]any)["tools"].([]map[string]any)
	if len(list) != 2 || list[0]["name"] != "openFile" || list[1]["name"] != "openDiff" {
		t.Fatalf("IDE tools: %v", list)
	}
	path := filepath.Join(root, "a.go")
	params, _ := json.Marshal(map[string]any{"name": "openFile", "arguments": map[string]any{
		"filePath": path, "line": 3, "column": 2, "preview": true, "makeFrontmost": false,
	}})
	req := rpcRequest{Method: "tools/call", ID: json.RawMessage("7"), Params: params}
	if r := s.request(t.Context(), req); r.Error != nil || len(b.opens) != 1 || b.opens[0] != path ||
		b.line != 3 || b.column != 2 || !b.preview || !b.preserveFocus {
		t.Fatalf("openFile: %+v, bridge: %+v", r, b)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cl := &client{}
	cl.calls.Store("7", cancel)
	textCtx, cancelText := context.WithCancel(t.Context())
	defer cancelText()
	cl.calls.Store(`"7"`, cancelText)
	s.notify(rpcRequest{Method: "notifications/cancelled", Params: json.RawMessage(`{"requestId":"\u0037"}`)}, cl)
	if textCtx.Err() != context.Canceled || ctx.Err() != nil {
		t.Fatal("escaped string ID must cancel only the string request")
	}
	s.notify(rpcRequest{Method: "notifications/cancelled", Params: json.RawMessage(`{"requestId":7}`)}, cl)
	if r := s.request(ctx, req); !errors.Is(ctx.Err(), context.Canceled) || r.Error == nil || len(b.opens) != 1 {
		t.Fatal("canceled request reached the page")
	}
}

func TestOpenDiffScopeAndReceipt(t *testing.T) {
	_, root := testEnv(t)
	file := filepath.Join(root, "a.go")
	b := &fakeBridge{err: errors.New("preview rejected")}
	followed := &atomic.Bool{}
	s := Session{m: newTestManager(t, b, followed), Roots: []Root{{Path: root}}}
	call := func(old, newPath, text string) error {
		args, err := json.Marshal(map[string]string{"old_file_path": old, "new_file_path": newPath, "new_file_contents": text})
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.callTool(t.Context(), "openDiff", args)
		return err
	}
	if err := call(file, file, "new"); err == nil || b.diffCount() != 0 {
		t.Fatalf("unfollowed edit: %v", err)
	}
	followed.Store(true)
	outside := filepath.Join(t.TempDir(), "outside.go")
	limit := strings.Repeat("x", 1<<20)
	if err := os.WriteFile(file, []byte(limit+"x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := call(file, file, ""); err == nil || b.diffCount() != 0 {
		t.Fatalf("oversized original: %v", err)
	}
	if err := os.WriteFile(file, []byte(limit), 0600); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{call(file, file, limit+"x"), call(outside, file, ""), call(file, outside, "")} {
		if err == nil || b.diffCount() != 0 {
			t.Fatalf("invalid preview: %v", err)
		}
	}
	if err := call(file, file, limit); !errors.Is(err, b.err) || b.diffCount() != 1 {
		t.Fatalf("missing page rejection for valid snapshots: %v", err)
	}
	b.err = nil
	if err := call(file, file, ""); err == nil || !strings.Contains(err.Error(), "终端") || b.diffCount() != 2 {
		t.Fatalf("a preview receipt must leave approval to the terminal: %v", err)
	}
}

func TestSessionLockAndMCP(t *testing.T) {
	home, root := testEnv(t)
	file := filepath.Join(root, "main.go")
	os.WriteFile(file, []byte("package main\n"), 0644)
	b := &fakeBridge{}
	followed := &atomic.Bool{}
	m := newTestManager(t, b, followed)
	s := startTestSession(t, m, root)

	// Lock file is where Claude Code looks, with the protocol's fields.
	lockPath := filepath.Join(home, ".claude", "ide", fmt.Sprintf("%d.lock", s.Port))
	raw, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	var lock map[string]any
	if err := json.Unmarshal(raw, &lock); err != nil {
		t.Fatal(err)
	}
	if lock["ideName"] != "Argo" || lock["transport"] != "ws" || lock["authToken"] != s.Token {
		t.Fatalf("lock %v", lock)
	}
	// Empty folders: only the Claude started with CLAUDE_CODE_SSE_PORT may
	// use this endpoint; another Claude in the same folder must not match.
	folders, ok := lock["workspaceFolders"].([]any)
	if !ok || len(folders) != 0 {
		t.Fatalf("workspaceFolders %v", lock["workspaceFolders"])
	}
	if int(lock["pid"].(float64)) != os.Getpid() {
		t.Fatalf("pid %v", lock["pid"])
	}

	c := dial(t, s, s.Token)
	init := rpc(t, c, 1, "initialize", map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "fake-claude", "version": "0"}})
	res, _ := init["result"].(map[string]any)
	if res["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize %v", init)
	}
	if info, _ := res["serverInfo"].(map[string]any); info["name"] != "Argo" {
		t.Fatalf("serverInfo %v", res["serverInfo"])
	}
	send(t, c, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	send(t, c, map[string]any{"jsonrpc": "2.0", "method": "ide_connected", "params": map[string]any{"pid": 1}})
	send(t, c, map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})

	list := rpc(t, c, 2, "tools/list", map[string]any{})
	tools := list["result"].(map[string]any)["tools"].([]any)
	names := map[string]bool{}
	for _, x := range tools {
		names[x.(map[string]any)["name"].(string)] = true
	}
	if len(tools) != 2 || !names["openFile"] || !names["openDiff"] {
		t.Fatalf("unexpected tools: %v", names)
	}

	// openFile goes through the bridge.
	opened := callTool(t, c, 3, "openFile", map[string]any{"filePath": file, "makeFrontmost": false})
	if firstText(t, opened) != "Opened file: "+file {
		t.Fatalf("openFile %v", opened)
	}
	b.mu.Lock()
	opens := append([]string(nil), b.opens...)
	b.mu.Unlock()
	if len(opens) != 1 || opens[0] != file {
		t.Fatalf("opens %v", opens)
	}

	// BG169-01: Claude calls openDiff only when its own permission mode asks
	// about the edit, beside its terminal prompt (measured on 2.1.289). Loom
	// never answers that for the user: openDiff fails, the prompt decides.
	diff := callTool(t, c, 4, "openDiff", map[string]any{
		"old_file_path": file, "new_file_path": file, "new_file_contents": "package main\n// changed\n", "tab_name": "✻ diff",
	})
	if diff["error"] == nil || diff["result"] != nil {
		t.Fatalf("openDiff answered for the user: %v", diff)
	}
	if b.diffCount() != 0 {
		t.Fatalf("follow off still showed a diff")
	}

	// Follow on: a passive preview opens beside Claude's own prompt.
	followed.Store(true)
	diff = callTool(t, c, 10, "openDiff", map[string]any{
		"old_file_path": file, "new_file_path": file, "new_file_contents": "package main\n// followed\n", "tab_name": "✻ diff",
	})
	if diff["error"] == nil {
		t.Fatalf("followed openDiff answered for the user: %v", diff)
	}
	if b.diffCount() != 1 {
		t.Fatalf("follow on did not show a diff")
	}
	b.mu.Lock()
	gotDiff := b.diffs[0]
	b.mu.Unlock()
	// The old side is captured before the edit. The preview has its own title.
	if gotDiff != file+"\x00package main\n\x00package main\n// followed\n\x00Argo：main.go（Agent 改动）" {
		t.Fatalf("diff %q", gotDiff)
	}

	for _, name := range []string{"getDiagnostics", "close_tab"} {
		if r := callTool(t, c, 6, name, map[string]any{}); r["error"] == nil || r["result"] != nil {
			t.Fatalf("unavailable tool %s: %v", name, r)
		}
	}

	// Selection is pushed to the connected fake Claude.
	// A window of another workspace never reaches this agent (wait so the
	// coalescing of selections cannot hide a leak).
	m.Selection(Selection{Workspaces: []string{"other"}, Path: file, StartLine: 1, EndLine: 1, Text: "x"})
	time.Sleep(100 * time.Millisecond)
	m.Selection(Selection{Workspaces: []string{"w1"}, Path: file, StartLine: 3, EndLine: 4, StartChar: 1, EndChar: 7, Text: "func main"})
	sel := read(t, c)
	if sel["method"] != "selection_changed" {
		t.Fatalf("selection %v", sel)
	}
	params := sel["params"].(map[string]any)
	if params["filePath"] != file || params["text"] != "func main" {
		t.Fatalf("selection params %v", params)
	}
	match := params["selection"].(map[string]any)["start"].(map[string]any)
	if match["line"] != float64(2) || match["character"] != float64(1) {
		t.Fatalf("selection start %v", match)
	}
	// Clearing sends an empty selection.
	m.Selection(Selection{Workspaces: []string{"w1"}, Path: file, StartLine: 5, EndLine: 5, StartChar: 2, EndChar: 2})
	sel = read(t, c)
	if p := sel["params"].(map[string]any); sel["method"] != "selection_changed" || p["text"] != "" {
		t.Fatalf("clear %v", sel)
	}

	// Paths outside the workspace are refused.
	outside := filepath.Join(t.TempDir(), "secret")
	bad := callTool(t, c, 7, "openFile", map[string]any{"filePath": outside})
	if bad["error"] == nil {
		t.Fatalf("outside path accepted: %v", bad)
	}

	// Stop removes the lock immediately.
	m.StopSession("run1")
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock not removed: %v", err)
	}
}

// BG202-01: confirm-before-edit is gone (BG169-01: openDiff never accepts).
// Writing it is refused, never a 200 that does nothing, and nothing is saved.
func TestConfirmSettingIsRefused(t *testing.T) {
	testEnv(t)
	m := newTestManager(t, &fakeBridge{}, nil)
	mux := http.NewServeMux()
	m.Register(mux)
	for _, body := range []string{`{"confirmBeforeEdit":true}`, `{"confirmBeforeEdit":false}`} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("PUT", "/api/agents/settings", strings.NewReader(body)))
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "权限模式") {
			t.Fatalf("PUT %s: %d %s", body, w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/agents/settings", nil))
	if w.Code == http.StatusOK {
		t.Fatalf("GET still answers a setting: %s", w.Body)
	}
	if st, err := paths.State("ide-settings.json"); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(st); err == nil {
		t.Fatalf("setting saved at %s", st)
	}
}

func TestSessionAuthAndCleanup(t *testing.T) {
	_, root := testEnv(t)
	b := &fakeBridge{}
	m := newTestManager(t, b, nil)
	s := startTestSession(t, m, root)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d", s.Port), nil)
	if err == nil {
		t.Fatal("connection without the token accepted")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status %v err %v", resp, err)
	}
	lock := filepath.Join(os.Getenv("HOME"), ".claude", "ide", fmt.Sprintf("%d.lock", s.Port))
	if _, err := os.Stat(lock); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("Close left the lock: %v", err)
	}
}

func TestSweepOnlyRemovesStaleLoomLocks(t *testing.T) {
	home, _ := testEnv(t)
	dir := filepath.Join(home, ".claude", "ide")
	os.MkdirAll(dir, 0700)
	stale := filepath.Join(dir, "11111.lock")
	writeLockFile(t, stale, map[string]any{"pid": 999999, "ideName": "Argo", "transport": "ws", "authToken": "x"})
	// what an Argo 1.0.9 serve wrote before it died
	staleOld := filepath.Join(dir, "33333.lock")
	writeLockFile(t, staleOld, map[string]any{"pid": 999999, "ideName": "Loom", "transport": "ws", "authToken": "x"})
	foreign := filepath.Join(dir, "22222.lock")
	writeLockFile(t, foreign, map[string]any{"pid": 999999, "ideName": "VS Code", "transport": "ws", "authToken": "x"})
	_, err := New(Options{Bridge: &fakeBridge{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale Argo lock kept: %v", err)
	}
	if _, err := os.Stat(staleOld); !os.IsNotExist(err) {
		t.Fatalf("stale lock of Argo 1.0.9 kept: %v", err)
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatalf("foreign lock removed: %v", err)
	}
}

func TestStartupSkipsSpecialFiles(t *testing.T) {
	home, _ := testEnv(t)
	locks := filepath.Join(home, ".claude", "ide")
	if err := os.MkdirAll(locks, 0700); err != nil {
		t.Fatal(err)
	}
	records, err := savedDir()
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(home, "other")
	writeLockFile(t, target, map[string]any{"ideName": "Loom"})
	var keep []string
	for dir, suffix := range map[string]string{locks: ".lock", records: ".json"} {
		link, pipe := filepath.Join(dir, "12345"+suffix), filepath.Join(dir, "12346"+suffix)
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(pipe, 0600); err != nil {
			t.Fatal(err)
		}
		keep = append(keep, link, pipe)
	}
	done := make(chan error, 1)
	go func() {
		m, err := New(Options{Bridge: &fakeBridge{}})
		if err == nil {
			m.Restore(nil)
			err = m.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("startup blocked reading a FIFO")
	}
	for _, path := range keep {
		if _, err := os.Lstat(path); err != nil {
			t.Error(err)
		}
	}
}

// TestJanitorKeepsSessionsWhenPtydIsUnreachable: a failed list is not
// "every agent exited", and a run gone from the list is stopped.
func TestJanitorLiveness(t *testing.T) {
	_, root := testEnv(t)
	var mu sync.Mutex
	live := map[string]bool{"run1": true}
	var listErr error
	m, err := New(Options{Bridge: &fakeBridge{}, Live: func() (map[string]bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if listErr != nil {
			return nil, listErr
		}
		out := map[string]bool{}
		for k, v := range live {
			out[k] = v
		}
		return out, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	s := startTestSession(t, m, root)
	s.started = time.Now().Add(-time.Hour) // past the start grace
	has := func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.sessions["run1"] != nil }

	mu.Lock()
	listErr = fmt.Errorf("ptyd down")
	delete(live, "run1")
	mu.Unlock()
	m.reap()
	if !has() {
		t.Fatal("list error stopped the session")
	}
	mu.Lock()
	listErr = nil
	mu.Unlock()
	m.reap()
	if has() {
		t.Fatal("session of an exited agent kept")
	}
	if _, err := os.Stat(s.lock); !os.IsNotExist(err) {
		t.Fatalf("lock kept: %v", err)
	}
}

// TestJanitorStartGrace: the terminal appears in ptyd's list only after
// StartSession returns.
func TestJanitorStartGrace(t *testing.T) {
	_, root := testEnv(t)
	m, err := New(Options{Bridge: &fakeBridge{}, Live: func() (map[string]bool, error) { return map[string]bool{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	startTestSession(t, m, root)
	m.reap()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sessions["run1"] == nil {
		t.Fatal("a just-started session was reaped")
	}
}

// TestRestoreReopensTheSameEndpoint: an agent outlives loomd, so the next
// loomd listens on the same port with the same token (Claude Code only
// retries that address); records of agents that are gone are dropped.
// OC-C5: every Claude on the machine lists every lock file it finds, so the
// lock exists only while the Argo-launched Claude is not connected.
func TestLockOnlyWhileNoClientIsConnected(t *testing.T) {
	_, root := testEnv(t)
	m := newTestManager(t, &fakeBridge{}, nil)
	s := startTestSession(t, m, root)
	exists := func() bool { _, err := os.Stat(s.lock); return err == nil }
	waitLock := func(want bool) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); exists() != want; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("lock exists=%v, want %v", exists(), want)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d", s.Port), nil); err == nil {
		t.Fatal("connection without the token accepted")
	}
	waitLock(true) // a refused client does not hide it
	c1 := dialInitialized(t, s, s.Token)
	waitLock(false)
	c2 := dialInitialized(t, s, s.Token)
	c2.CloseNow()
	time.Sleep(100 * time.Millisecond)
	waitLock(false) // another client is still connected

	// The rewrite fails once (directory not writable); the next disconnect
	// writes it again and nothing is left behind.
	dir := filepath.Dir(s.lock)
	os.Chmod(dir, 0500)
	c1.CloseNow()
	time.Sleep(200 * time.Millisecond)
	os.Chmod(dir, 0700)
	if exists() {
		t.Fatal("lock written into a read-only directory")
	}
	dialInitialized(t, s, s.Token).CloseNow()
	waitLock(true)
	m.StopSession("run1")
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
}

func TestRestoreReopensTheSameEndpoint(t *testing.T) {
	_, root := testEnv(t)
	m1, err := New(Options{Bridge: &fakeBridge{}})
	if err != nil {
		t.Fatal(err)
	}
	s1 := startTestSession(t, m1, root)
	port, token, lock := s1.Port, s1.Token, s1.lock
	if _, err := m1.StartSession("run2", SessionInfo{WorkspaceID: "w1", CWD: root, Roots: []Root{{Path: root}}}); err != nil {
		t.Fatal(err)
	}
	if err := m1.Close(); err != nil { // loomd shuts down; agents keep running
		t.Fatal(err)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("shutdown left the lock: %v", err)
	}

	m2 := newTestManager(t, &fakeBridge{}, nil)
	m2.Restore(map[string]bool{"run1": true}) // run2 exited meanwhile
	m2.mu.Lock()
	s2, gone := m2.sessions["run1"], m2.sessions["run2"]
	m2.mu.Unlock()
	if s2 == nil || s2.Port != port || s2.Token != token || gone != nil {
		t.Fatalf("restored %+v, run2 %v", s2, gone)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatalf("lock not rewritten: %v", err)
	}
	c := dial(t, s2, token)
	if r := rpc(t, c, 1, "initialize", map[string]any{"protocolVersion": "2025-03-26"}); r["result"] == nil {
		t.Fatalf("initialize %v", r)
	}
	dir, _ := savedDir()
	if _, err := os.Stat(filepath.Join(dir, "run2.json")); !os.IsNotExist(err) {
		t.Fatalf("record of an exited agent kept: %v", err)
	}
	// The agent ends: its record goes too.
	m2.StopSession("run1")
	if _, err := os.Stat(filepath.Join(dir, "run1.json")); !os.IsNotExist(err) {
		t.Fatalf("record kept after StopSession: %v", err)
	}
}

func writeLockFile(t *testing.T, path string, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

// SEC-L5: the IDE MCP endpoint is for the Claude Code CLI, which sends no
// Origin. A browser always does: a page the user opened, even on another
// 127.0.0.1 port, never reaches it, token or not.
func TestMCPRefusesBrowserOrigins(t *testing.T) {
	_, root := testEnv(t)
	s := startTestSession(t, newTestManager(t, &fakeBridge{}, nil), root)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, origin := range []string{"http://127.0.0.1:5173", fmt.Sprintf("http://127.0.0.1:%d", s.Port), "null"} {
		h := http.Header{"X-Claude-Code-Ide-Authorization": {s.Token}, "Origin": {origin}}
		c, resp, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d", s.Port), &websocket.DialOptions{HTTPHeader: h, Subprotocols: []string{"mcp"}})
		if err == nil {
			c.CloseNow()
		}
		if resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("Origin %q: %v %v, want 403", origin, resp, err)
		}
	}
	dial(t, s, s.Token) // the CLI's own handshake still opens
}

func TestReapSkipsLiveWhenIdleOrWithinStartGrace(t *testing.T) {
	_, root := testEnv(t)
	var liveCalls atomic.Int32
	m, err := New(Options{
		Bridge:     &fakeBridge{},
		StartGrace: time.Hour,
		Live: func() (map[string]bool, error) {
			liveCalls.Add(1)
			return map[string]bool{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	// No active sessions: reap must not invoke Live.
	m.reap()
	if got := liveCalls.Load(); got != 0 {
		t.Fatalf("idle reap called Live %d times, want 0", got)
	}

	// Session within StartGrace: reap must still skip Live.
	s := startTestSession(t, m, root)
	m.reap()
	if got := liveCalls.Load(); got != 0 {
		t.Fatalf("within-grace reap called Live %d times, want 0", got)
	}
	m.mu.Lock()
	present := m.sessions["run1"] != nil
	m.mu.Unlock()
	if !present {
		t.Fatal("within-grace session was reaped")
	}

	// Past StartGrace: reap invokes Live once and reaps the missing session.
	m.mu.Lock()
	s.started = time.Now().Add(-2 * time.Hour)
	m.mu.Unlock()
	m.reap()
	if got := liveCalls.Load(); got != 1 {
		t.Fatalf("past-grace reap called Live %d times, want 1", got)
	}
	m.mu.Lock()
	present = m.sessions["run1"] != nil
	m.mu.Unlock()
	if present {
		t.Fatal("past-grace missing session was not reaped")
	}

	// Idle again after reaping: Live must not be called again.
	m.reap()
	if got := liveCalls.Load(); got != 1 {
		t.Fatalf("post-reap idle call invoked Live %d times, want 1", got)
	}
}

func TestSelectionMultiSessionManualContextAndSymlinkRetarget(t *testing.T) {
	_, base := testEnv(t)
	rootA := filepath.Join(base, "rootA")
	rootB := filepath.Join(base, "rootB")
	missingRoot := filepath.Join(base, "does-not-exist")
	linkRoot := filepath.Join(base, "active-root")
	if err := os.MkdirAll(rootA, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(rootB, 0700); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(rootA, "a.go")
	fileB := filepath.Join(rootB, "b.go")
	if err := os.WriteFile(fileA, []byte("package a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("package b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rootA, linkRoot); err != nil {
		t.Fatal(err)
	}

	m := newTestManager(t, &fakeBridge{}, nil)
	// Fast-path with zero sessions should be a safe no-op.
	m.Selection(Selection{Workspaces: []string{"w1"}, Path: fileA, StartLine: 1, EndLine: 1, Text: "noop"})

	startRun := func(run string, roots []Root) *Session {
		t.Helper()
		if _, err := m.StartSession(run, SessionInfo{
			WorkspaceID: "w1", Context: "root:" + linkRoot, CWD: linkRoot, Roots: roots,
		}); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		s := m.sessions[run]
		m.mu.Unlock()
		return s
	}

	s1 := startRun("run1", []Root{{Path: missingRoot}, {Path: linkRoot}})
	s2 := startRun("run2", []Root{{Path: missingRoot}, {Path: linkRoot}})
	s3 := startRun("run3", []Root{{Path: linkRoot}})

	c1 := dialInitialized(t, s1, s1.Token)
	c2 := dialInitialized(t, s2, s2.Token)
	c3 := dialInitialized(t, s3, s3.Token)

	// Put run2 into manualContext and drain its clearing notification.
	if err := s2.useManualContext(t.Context(), fileA); err != nil {
		t.Fatal(err)
	}
	if msg := read(t, c2); msg["method"] != "selection_changed" {
		t.Fatalf("manualContext clear = %v", msg)
	}

	// Single-workspace selection with uncleaned path reaches s1 and s3 with cleaned path.
	uncleanA := filepath.Join(rootA, "sub", "..", "a.go")
	m.Selection(Selection{Workspaces: []string{"w1"}, Path: uncleanA, StartLine: 1, EndLine: 1, Text: "selA"})
	for _, tc := range []struct {
		name string
		c    *websocket.Conn
	}{{"run1", c1}, {"run3", c3}} {
		msg := read(t, tc.c)
		params := msg["params"].(map[string]any)
		if msg["method"] != "selection_changed" || params["filePath"] != fileA || params["text"] != "selA" {
			t.Fatalf("%s selection = %v, want filePath=%s text=selA", tc.name, msg, fileA)
		}
	}

	// Multi-workspace selection also reaches s1 and s3, never s2.
	m.Selection(Selection{Workspaces: []string{"other", "w1"}, Path: fileA, StartLine: 2, EndLine: 2, Text: "multiWS"})
	for _, tc := range []struct {
		name string
		c    *websocket.Conn
	}{{"run1", c1}, {"run3", c3}} {
		msg := read(t, tc.c)
		params := msg["params"].(map[string]any)
		if params["text"] != "multiWS" {
			t.Fatalf("%s multi-ws selection = %v", tc.name, msg)
		}
	}

	// Retarget symlink linkRoot -> rootB: next Selection call must observe the
	// new target immediately (no cross-call root cache staleness).
	if err := os.Remove(linkRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(rootB, linkRoot); err != nil {
		t.Fatal(err)
	}
	// Selection inside old rootA must not be delivered; selection inside rootB must be.
	m.Selection(Selection{Workspaces: []string{"w1"}, Path: fileA, StartLine: 1, EndLine: 1, Text: "staleA"})
	time.Sleep(50 * time.Millisecond)
	m.Selection(Selection{Workspaces: []string{"w1"}, Path: fileB, StartLine: 1, EndLine: 1, Text: "freshB"})
	for _, tc := range []struct {
		name string
		c    *websocket.Conn
	}{{"run1", c1}, {"run3", c3}} {
		msg := read(t, tc.c)
		params := msg["params"].(map[string]any)
		if params["filePath"] != fileB || params["text"] != "freshB" {
			t.Fatalf("%s after symlink retarget = %v, want filePath=%s text=freshB", tc.name, msg, fileB)
		}
	}

	// Confirm manualContext session s2 never received any native selection.
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	if _, b, err := c2.Read(ctx); err == nil {
		t.Fatalf("manualContext session received native selection: %s", b)
	}
}
