package vscode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/index"
)

// The end-to-end test runs the real openvscode-server and a headless
// Chromium. Enable it with
//
//	LOOM_VSCODE_E2E=1 LOOM_VSCODE_TARBALL=<x64 tarball> LOOM_VSCODE_CHROME=<chrome> go test -run E2E ./internal/vscode
//
// Screenshots go to LOOM_VSCODE_SHOTS (default /tmp/loom-vscode-*.png).

// cdp is a minimal Chrome DevTools Protocol client for one page.
type cdp struct {
	t    *testing.T
	conn *websocket.Conn
	next atomic.Int64
	mu   sync.Mutex
	wait map[int64]chan json.RawMessage
}

func dialCDP(t *testing.T, port int) *cdp {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	var targets []struct {
		Type string `json:"type"`
		URL  string `json:"webSocketDebuggerUrl"`
	}
	waitFor(t, "chrome debugging endpoint", 30*time.Second, func() bool {
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", port))
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		targets = nil
		json.NewDecoder(resp.Body).Decode(&targets)
		for _, tg := range targets {
			if tg.Type == "page" {
				return true
			}
		}
		return false
	})
	var wsURL string
	for _, tg := range targets {
		if tg.Type == "page" {
			wsURL = tg.URL
			break
		}
	}
	conn, _, err := websocket.Dial(context.Background(), wsURL, &websocket.DialOptions{HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	conn.SetReadLimit(64 << 20)
	c := &cdp{t: t, conn: conn, wait: map[int64]chan json.RawMessage{}}
	go func() {
		for {
			_, b, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			var m struct {
				ID     int64           `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			if m.Method == "Page.javascriptDialogOpening" { // e.g. beforeunload when navigating away
				id := c.next.Add(1)
				b, _ := json.Marshal(map[string]any{"id": id, "method": "Page.handleJavaScriptDialog", "params": map[string]any{"accept": true}})
				go conn.Write(context.Background(), websocket.MessageText, b)
				continue
			}
			if m.ID == 0 {
				continue
			}
			c.mu.Lock()
			ch := c.wait[m.ID]
			delete(c.wait, m.ID)
			c.mu.Unlock()
			if ch != nil {
				if m.Error != nil {
					ch <- json.RawMessage(`{"cdpError":` + string(m.Error) + `}`)
				} else {
					ch <- m.Result
				}
			}
		}
	}()
	t.Cleanup(func() { conn.CloseNow() })
	return c
}

func (c *cdp) call(method string, params map[string]any) json.RawMessage {
	c.t.Helper()
	id := c.next.Add(1)
	ch := make(chan json.RawMessage, 1)
	c.mu.Lock()
	c.wait[id] = ch
	c.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err := c.conn.Write(context.Background(), websocket.MessageText, b); err != nil {
		c.t.Fatal(err)
	}
	select {
	case r := <-ch:
		if strings.HasPrefix(string(r), `{"cdpError"`) {
			c.t.Fatalf("%s: %s", method, r)
		}
		return r
	case <-time.After(60 * time.Second):
		c.t.Fatalf("%s timed out", method)
	}
	return nil
}

// eval returns the JSON value of a page expression.
func (c *cdp) eval(expr string) json.RawMessage {
	c.t.Helper()
	r := c.call("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true})
	var res struct {
		Result struct {
			Value json.RawMessage `json:"value"`
		} `json:"result"`
	}
	json.Unmarshal(r, &res)
	return res.Result.Value
}

func (c *cdp) evalString(expr string) string {
	var s string
	json.Unmarshal(c.eval(expr), &s)
	return s
}

func (c *cdp) shot(path string) {
	c.t.Helper()
	r := c.call("Page.captureScreenshot", map[string]any{"format": "png"})
	var res struct {
		Data string `json:"data"`
	}
	json.Unmarshal(r, &res)
	b, err := base64.StdEncoding.DecodeString(res.Data)
	if err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0644); err != nil {
		c.t.Fatal(err)
	}
	c.t.Logf("screenshot %s", path)
}

// key sends a key press. modifiers: 1 alt, 2 ctrl, 4 meta, 8 shift.
func (c *cdp) key(key, code string, vk, modifiers int) {
	c.t.Helper()
	down := map[string]any{"type": "rawKeyDown", "key": key, "code": code, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk, "modifiers": modifiers}
	c.call("Input.dispatchKeyEvent", down)
	up := map[string]any{"type": "keyUp", "key": key, "code": code, "windowsVirtualKeyCode": vk, "nativeVirtualKeyCode": vk, "modifiers": modifiers}
	c.call("Input.dispatchKeyEvent", up)
}

func (c *cdp) waitTrue(what, expr string, timeout time.Duration) {
	c.t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if string(c.eval(expr)) == "true" {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	c.shot("/tmp/loom-vscode-failure.png")
	c.t.Fatalf("timed out waiting for %s (%s)", what, expr)
}

// countingIndex counts symbol requests reaching the real index.
type countingIndex struct {
	*index.Manager
	symbols atomic.Int64
	defs    atomic.Int64
	logf    func(string, ...any)
}

func (c *countingIndex) Symbols(ctx context.Context, q string, roots []string, limit int) ([]index.Match, error) {
	c.symbols.Add(1)
	res, err := c.Manager.Symbols(ctx, q, roots, limit)
	if c.logf != nil {
		c.logf("index symbols q=%q roots=%v → %d matches, err=%v", q, roots, len(res), err)
	}
	return res, err
}

func (c *countingIndex) Definition(ctx context.Context, path string, content []byte, line, column int, roots []string) ([]index.Match, error) {
	c.defs.Add(1)
	return c.Manager.Definition(ctx, path, content, line, column, roots)
}

const e2eSource = `package main

import "fmt"

// LoomGreeter says hello.
type LoomGreeter struct{}

func (LoomGreeter) Greet(name string) string {
	return "hello " + name
}

func LoomEntryPoint() {
	fmt.Println(LoomGreeter{}.Greet("loom"))
}

func main() { LoomEntryPoint() }
`

func freePort(t *testing.T) int {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func readPageUntil(t *testing.T, c *bridgePage, timeout time.Duration, ok func(pageEvent) bool) pageEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("bridge page: %v", err)
		}
		var ev pageEvent
		json.Unmarshal(b, &ev)
		t.Logf("bridge → page: %.300s", b)
		if ok(ev) {
			return ev
		}
	}
}

// navigateKeyed opens the editor the way the Argo page does (BG27-01): the
// token link sets the session cookie and hands the keys in its fragment, and
// the workbench is opened under /vscode/~<editor key>/. The workbench must
// then build every request, its WebSocket included, under that prefix: the
// guard refuses the session cookie anywhere else under /vscode/.
func navigateKeyed(t *testing.T, c *cdp, ts *testServer, appURL string) {
	t.Helper()
	c.call("Page.navigate", map[string]any{"url": ts.srv.URL + "/?t=" + testToken})
	var key string
	waitFor(t, "editor key fragment", 10*time.Second, func() bool {
		var page string
		page, key, _ = strings.Cut(strings.TrimPrefix(c.evalString(`location.hash`), "#loom-key="), "&loom-editor=")
		ts.pageKey = page
		return len(key) == 64
	})
	c.call("Page.navigate", map[string]any{"url": ts.srv.URL + "/vscode/~" + key + strings.TrimPrefix(appURL, "/vscode")})
}

func TestE2ERealVSCode(t *testing.T) {
	if os.Getenv("LOOM_VSCODE_E2E") != "1" {
		t.Skip("set LOOM_VSCODE_E2E=1 (with LOOM_VSCODE_TARBALL and LOOM_VSCODE_CHROME)")
	}
	tarball, chrome := os.Getenv("LOOM_VSCODE_TARBALL"), os.Getenv("LOOM_VSCODE_CHROME")
	shots := os.Getenv("LOOM_VSCODE_SHOTS")
	if shots == "" {
		shots = "/tmp/loom-vscode-"
	}
	l := testEnv(t)
	start := time.Now()
	if _, err := Install(l, tarball); err != nil {
		t.Fatal(err)
	}
	t.Logf("installed in %s", time.Since(start))

	home := os.Getenv("HOME")
	repo := filepath.Join(home, "repo")
	os.MkdirAll(repo, 0755)
	os.WriteFile(filepath.Join(repo, "main.go"), []byte(e2eSource), 0644)
	os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.com/e2e\n\ngo 1.22\n"), 0644)
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	repo2 := filepath.Join(home, "repo2")
	os.MkdirAll(repo2, 0755)
	os.WriteFile(filepath.Join(repo2, "lib.py"), []byte("def helper():\n    return 1\n"), 0644)
	mgr, err := index.NewManager(index.Options{CacheDir: filepath.Join(os.Getenv("XDG_CACHE_HOME"), "loom", "index")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Close() })
	idx := &countingIndex{Manager: mgr, logf: t.Logf}
	ws := map[string][]Root{"w1": {{Path: repo, Name: "repo", Kind: "repo"}, {Path: repo2, Name: "repo2", Kind: "repo"}}}
	ts := newTestServer(t, Options{Roots: rootsOf(ws), Index: idx})
	ctxName := "root:" + repo
	status, body, _ := ts.get("/api/vscode/url?ws=w1&context=" + url.QueryEscape(ctxName) + "&roots=" + url.QueryEscape(repo))
	if status != 200 {
		t.Fatalf("url: %d %s", status, body)
	}
	var res struct{ URL, Scope string }
	json.Unmarshal(body, &res)
	page := ts.dialBridge("w1")
	readPage(t, page, "windows")

	// Headless Chromium on a random debugging port, no proxy.
	port := freePort(t)
	profile := t.TempDir()
	// Use chrome-headless-shell: full Chrome keeps browser shortcuts such
	// as Ctrl+T (new tab) from the page.
	cmd := exec.Command(chrome, "--no-proxy-server", "--no-sandbox", "--disable-gpu",
		fmt.Sprintf("--remote-debugging-port=%d", port), "--user-data-dir="+profile, "--window-size=1440,900", "about:blank")
	var env []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.EqualFold(name, "http_proxy") || strings.EqualFold(name, "https_proxy") || strings.EqualFold(name, "all_proxy") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
	})
	c := dialCDP(t, port)
	c.call("Page.enable", nil)
	c.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false})
	navigateKeyed(t, c, ts, res.URL)

	// 1. The workbench loads and loom-bridge says hello.
	start = time.Now()
	first := readPageUntil(t, page, 120*time.Second, func(ev pageEvent) bool {
		return ev.Type == "windows" && len(ev.Windows) == 1 && ev.Windows[0].Context == ctxName
	})
	windowID, pageFolders := first.Windows[0].Window, first.Windows[0].Folders
	pageWrite := func(fields map[string]any) {
		fields["window"], fields["folders"] = windowID, pageFolders
		writePage(t, page, fields)
	}
	t.Logf("loom-bridge hello after %s", time.Since(start))
	c.waitTrue("workbench", `!!document.querySelector('.monaco-workbench .part.editor')`, 60*time.Second)
	time.Sleep(2 * time.Second)
	c.shot(shots + "workbench.png")

	if strings.Contains(c.evalString(`document.querySelector('.part.statusbar').innerText`), "Restricted") {
		t.Fatal("workspace trust is on (Restricted Mode)")
	}
	// Focus the editor area (the chat view may hold the focus on startup).
	c.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": 700, "y": 600, "button": "left", "clickCount": 1})
	c.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": 700, "y": 600, "button": "left", "clickCount": 1})

	// 2. open with line and column jumps there.
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": filepath.Join(repo, "main.go"), "line": 12, "column": 6})
	c.waitTrue("main.go at Ln 12, Col 6",
		`(() => { const tab = document.querySelector('.tab.active .label-name'); const pos = document.querySelector('[id="status.editor.selection"]');
		 return !!tab && tab.textContent.trim() === 'main.go' && !!pos && /Ln 12, Col 6/.test(pos.textContent) })()`, 30*time.Second)
	c.shot(shots + "open.png")
	c.waitTrue("editor focus", `!!document.activeElement && !!document.activeElement.closest('.monaco-editor')`, 10*time.Second)

	// 3. Selecting text reports a selection.
	c.key("End", "End", 35, 8) // Shift+End selects to the end of line 12
	sel := readPageUntil(t, page, 15*time.Second, func(ev pageEvent) bool { return ev.Type == "selection" })
	if sel.Context != ctxName || sel.Path != filepath.Join(repo, "main.go") || sel.StartLine != 12 || sel.EndLine != 12 || sel.Text != "LoomEntryPoint() {" || sel.Language != "go" {
		t.Fatalf("selection %+v", sel)
	}

	// 4. Ctrl+L sends the selection to the agent.
	c.key("l", "KeyL", 76, 2)
	send := readPageUntil(t, page, 15*time.Second, func(ev pageEvent) bool { return ev.Type == "send" })
	if send.Context != ctxName || send.Path != filepath.Join(repo, "main.go") || send.StartLine != 12 || send.Text != "LoomEntryPoint() {" {
		t.Fatalf("send %+v", send)
	}

	// 5. Ctrl+T searches workspace symbols through the Loom index (the
	// window's hello started indexing its root).
	if st := mgr.Status([]string{repo}); len(st) != 1 || st[0].State == index.StateIdle && st[0].Files == 0 {
		t.Fatalf("hello did not start indexing: %+v", st)
	}
	if err := mgr.Wait(t.Context(), repo); err != nil {
		t.Fatal(err)
	}
	c.key("t", "KeyT", 84, 2)
	c.waitTrue("symbol picker", `!!document.querySelector('.quick-input-widget:not([style*="display: none"]) input')`, 15*time.Second)
	c.call("Input.insertText", map[string]any{"text": "LoomEntry"})
	c.waitTrue("LoomEntryPoint in the symbol list",
		`[...document.querySelectorAll('.quick-input-list .monaco-list-row')].some(r => r.textContent.includes('LoomEntryPoint'))`, 20*time.Second)
	if idx.symbols.Load() == 0 {
		t.Fatal("Ctrl+T did not reach the index")
	}
	c.shot(shots + "symbols.png")
	c.key("Escape", "Escape", 27, 0)

	// 6. diff opens HEAD against the working tree.
	os.WriteFile(filepath.Join(repo, "main.go"), []byte(strings.Replace(e2eSource, "hello ", "hi ", 1)), 0644)
	pageWrite(map[string]any{"type": "diff", "context": ctxName, "path": filepath.Join(repo, "main.go")})
	c.waitTrue("diff editor", `!!document.querySelector('.monaco-diff-editor')`, 30*time.Second)
	time.Sleep(time.Second)
	c.shot(shots + "diff.png")

	// 6b. changed (loomd ui changed) opens every uncommitted change of the repo in one view.
	pageWrite(map[string]any{"type": "changed", "context": ctxName, "repo": repo})
	c.waitTrue("changes view", `[...document.querySelectorAll('.tab .label-name')].some(l => l.textContent.includes('未提交的改动'))`, 30*time.Second)
	c.shot(shots + "changed.png")

	// 7. reveal does not error.
	pageWrite(map[string]any{"type": "reveal", "context": ctxName, "path": filepath.Join(repo, "go.mod")})
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": filepath.Join(repo, "go.mod"), "line": 3})
	c.waitTrue("go.mod open", `(() => { const tab = document.querySelector('.tab.active .label-name'); return !!tab && tab.textContent.trim() === 'go.mod' })()`, 30*time.Second)

	// 8. F12 on a call jumps to the definition through the Loom index (no
	// Go extension is installed, so only loom-bridge provides it).
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": filepath.Join(repo, "main.go"), "line": 16, "column": 18})
	c.waitTrue("main.go at Ln 16", `(() => { const pos = document.querySelector('[id="status.editor.selection"]'); return !!pos && /Ln 16, Col 18/.test(pos.textContent) })()`, 30*time.Second)
	c.key("F12", "F12", 123, 0)
	c.waitTrue("definition at Ln 12", `(() => { const pos = document.querySelector('[id="status.editor.selection"]'); return !!pos && /Ln 12, Col 6/.test(pos.textContent) })()`, 20*time.Second)
	if idx.defs.Load() == 0 {
		t.Fatal("F12 did not reach the index")
	}

	// 9. Ctrl+Shift+O lists the file outline from loom-bridge.
	c.key("O", "KeyO", 79, 2|8)
	c.waitTrue("outline lists LoomGreeter",
		`[...document.querySelectorAll('.quick-input-list .monaco-list-row')].some(r => r.textContent.includes('LoomGreeter'))`, 20*time.Second)
	c.shot(shots + "outline.png")
	c.key("Escape", "Escape", 27, 0)

	// 9b. v1.17: loom-bridge's configurationDefaults turn on autosave (1 s);
	// with autosave turned off by the user, saveAll from the page saves.
	mainGo := filepath.Join(repo, "main.go")
	onDisk := func(s string) func() bool {
		return func() bool { b, _ := os.ReadFile(mainGo); return strings.Contains(string(b), s) }
	}
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": mainGo, "line": 1, "column": 1})
	c.waitTrue("main.go at Ln 1", `(() => { const pos = document.querySelector('[id="status.editor.selection"]'); return !!pos && /Ln 1, Col 1/.test(pos.textContent) })()`, 30*time.Second)
	c.waitTrue("editor focus", `!!document.activeElement && !!document.activeElement.closest('.monaco-editor')`, 10*time.Second)
	c.call("Input.insertText", map[string]any{"text": "// autosaved\n"})
	start = time.Now()
	waitFor(t, "autosave writes main.go", 10*time.Second, onDisk("// autosaved"))
	t.Logf("autosaved after %s", time.Since(start))
	// The user's own setting wins over the extension default (Machine
	// settings live on the server and are watched; User settings of the web
	// workbench are not a server file).
	machine := filepath.Join(l.UserData, "Machine", "settings.json")
	settings := map[string]any{}
	if b, err := os.ReadFile(machine); err == nil {
		json.Unmarshal(b, &settings)
	}
	settings["files.autoSave"] = "off"
	b, _ := json.Marshal(settings)
	os.WriteFile(machine, b, 0600)
	time.Sleep(3 * time.Second) // the workbench reloads changed settings
	pageWrite(map[string]any{"type": "open", "context": ctxName, "path": mainGo, "line": 2, "column": 1})
	c.waitTrue("main.go at Ln 2", `(() => { const pos = document.querySelector('[id="status.editor.selection"]'); return !!pos && /Ln 2, Col 1/.test(pos.textContent) })()`, 30*time.Second)
	c.waitTrue("editor focus", `!!document.activeElement && !!document.activeElement.closest('.monaco-editor')`, 10*time.Second)
	c.call("Input.insertText", map[string]any{"text": "// saved by saveAll\n"})
	c.waitTrue("dirty editor", `!!document.querySelector('.tab.active.dirty')`, 10*time.Second)
	time.Sleep(2500 * time.Millisecond)
	if onDisk("// saved by saveAll")() {
		t.Fatal("user's files.autoSave=off did not win over the extension default")
	}
	c.shot(shots + "dirty.png")
	pageWrite(map[string]any{"type": "saveAll", "context": ctxName})
	waitFor(t, "saveAll writes main.go", 10*time.Second, onDisk("// saved by saveAll"))
	c.waitTrue("editor clean", `!document.querySelector('.tab.active.dirty')`, 10*time.Second)

	// 10. A multi-root context opens as a .code-workspace and is mapped back.
	taskCtx := "task:e2e"
	status, body, _ = ts.get("/api/vscode/url?" + url.Values{"ws": {"w1"}, "context": {taskCtx}, "roots": {repo, repo2}}.Encode())
	if status != 200 {
		t.Fatalf("multi-root url: %d %s", status, body)
	}
	json.Unmarshal(body, &res)
	c.call("Page.navigate", map[string]any{"url": ts.srv.URL + res.URL})
	win := readPageUntil(t, page, 120*time.Second, func(ev pageEvent) bool {
		for _, w := range ev.Windows {
			if w.Context == taskCtx {
				return true
			}
		}
		return false
	})
	var taskWin *windowInfo
	for i := range win.Windows {
		if win.Windows[i].Context == taskCtx {
			taskWin = &win.Windows[i]
		}
	}
	if taskWin == nil || taskWin.WorkspaceFile != res.Scope || len(taskWin.Folders) != 2 {
		t.Fatalf("multi-root window %+v", win.Windows)
	}
	c.waitTrue("two roots in the explorer", `document.querySelectorAll('.explorer-folders-view .monaco-list-row[aria-level="1"]').length === 2`, 60*time.Second)
	writePage(t, page, map[string]any{"type": "open", "context": taskCtx, "window": taskWin.Window, "folders": taskWin.Folders, "path": filepath.Join(repo2, "lib.py"), "line": 2})
	c.waitTrue("lib.py open", `(() => { const tab = document.querySelector('.tab.active .label-name'); return !!tab && tab.textContent.trim() === 'lib.py' })()`, 30*time.Second)
	time.Sleep(time.Second)
	c.shot(shots + "multiroot.png")
}
