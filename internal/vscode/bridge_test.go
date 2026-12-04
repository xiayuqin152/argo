package vscode

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/events"
	"loom/internal/events/eventstest"
	"loom/internal/index"
	"loom/internal/peercred"
)

// recordingIndex answers with fixed matches and records the roots asked.
type recordingIndex struct {
	mu    sync.Mutex
	roots [][]string
	calls []string
}

func (r *recordingIndex) Symbols(ctx context.Context, q string, roots []string, limit int) ([]index.Match, error) {
	r.mu.Lock()
	r.roots = append(r.roots, roots)
	r.calls = append(r.calls, "symbols:"+q)
	r.mu.Unlock()
	return []index.Match{{Name: "Hello" + q, Kind: index.KindFunction, Path: filepath.Join(roots[0], "x.go"), Line: 3, Column: 6, Root: roots[0]}}, nil
}

func (r *recordingIndex) Definition(ctx context.Context, path string, content []byte, line, column int, roots []string) ([]index.Match, error) {
	r.mu.Lock()
	r.roots = append(r.roots, roots)
	r.calls = append(r.calls, "definition:"+path+":"+string(content))
	r.mu.Unlock()
	return []index.Match{{Name: "Def", Path: path, Line: line, Column: column}}, nil
}

type bridgeFixture struct {
	l       Layout
	ts      *testServer
	idx     *recordingIndex
	a, b    string // roots of w1
	other   string // root of w2 only
	ctxA    string
	ctxAB   string
	fileAB  string
	scopeA  string
	scopeAB string
}

func newBridgeFixture(t *testing.T) *bridgeFixture {
	t.Helper()
	f := &bridgeFixture{l: testEnv(t), idx: &recordingIndex{}}
	dirs := mkdirs(t, t.TempDir(), "a", "b", "other")
	f.a, f.b, f.other = dirs[0], dirs[1], dirs[2]
	ws := map[string][]Root{
		"w1": {{Path: f.a, Name: "a"}, {Path: f.b, Name: "b"}},
		"w2": {{Path: f.other, Name: "other"}},
	}
	f.ts = newTestServer(t, Options{Roots: rootsOf(ws), Index: f.idx})
	f.ctxA = "root:" + f.a
	f.ctxAB = "task:t1"
	f.scopeA = openScope(t, f.ts, "w1", f.ctxA, f.a)
	f.scopeAB = openScope(t, f.ts, "w1", f.ctxAB, f.a, f.b)
	f.fileAB = f.scopeAB
	return f
}

func (f *bridgeFixture) write(t *testing.T, page *bridgePage, ws, ctx, scope string, fields map[string]any) {
	t.Helper()
	writePageTarget(t, f.ts, page, ws, ctx, scope, fields)
}

func TestBridgeWindowsAndEvents(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	if ev := readPage(t, page, "windows"); len(ev.Windows) != 0 {
		t.Fatalf("initial windows %+v", ev.Windows)
	}
	ext := dialExt(t, f.l, f.scopeAB, f.a, f.b)
	ev := readPage(t, page, "windows")
	if len(ev.Windows) != 1 || ev.Windows[0].Context != f.ctxAB || ev.Windows[0].WorkspaceFile != f.scopeAB || ev.Windows[0].Window == "" {
		t.Fatalf("windows after hello: %+v", ev.Windows)
	}
	file := filepath.Join(f.a, "main.go")
	ext.send(map[string]any{"type": "selection", "path": file, "startLine": 2, "endLine": 4, "text": "func x() {}", "language": "go"})
	sel := readPage(t, page, "selection")
	if sel.Context != f.ctxAB || sel.Path != file || sel.StartLine != 2 || sel.EndLine != 4 || sel.Text != "func x() {}" || sel.Language != "go" {
		t.Fatalf("selection %+v", sel)
	}
	ext.send(map[string]any{"type": "send", "path": file})
	if s := readPage(t, page, "send"); s.Context != f.ctxAB || s.Path != file || s.Text != "" {
		t.Fatalf("send %+v", s)
	}
	ext.send(map[string]any{"type": "command", "id": "switchContext"})
	window, folders := f.ts.route("w1", f.ctxAB, f.scopeAB)
	if c := readPage(t, page, "command"); c.Context != f.ctxAB || c.ID != "switchContext" || c.Window != window || !sameFolderSet(c.Folders, folders) {
		t.Fatalf("command %+v; want window %s folders %v", c, window, folders)
	}
	// Oversized selections are dropped; the next event still arrives.
	ext.send(map[string]any{"type": "selection", "path": file, "startLine": 1, "endLine": 1, "text": strings.Repeat("x", maxSelectionText+1)})
	ext.send(map[string]any{"type": "command", "id": "newTerminal"})
	if c := readPage(t, page, "command"); c.ID != "newTerminal" {
		t.Fatalf("got %+v; the oversized selection was not dropped", c)
	}
	// A page of another workspace sees nothing of w1.
	page2 := f.ts.dialBridge("w2")
	if ev := readPage(t, page2, "windows"); len(ev.Windows) != 0 {
		t.Fatalf("w2 sees w1's windows: %+v", ev.Windows)
	}
	ext.conn.Close()
	if ev := readPage(t, page, "windows"); len(ev.Windows) != 0 {
		t.Fatalf("windows after disconnect: %+v", ev.Windows)
	}
}

func TestBridgeOpenRoutesToWindow(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	file := filepath.Join(f.a, "main.go")
	os.WriteFile(file, []byte("package a\n"), 0644)

	// No window yet.
	writePage(t, page, map[string]any{"type": "open", "context": f.ctxA, "window": "window-0", "folders": []string{f.a}, "path": file, "line": 1})
	if ev := readPage(t, page, "error"); ev.Error != errNoWindow {
		t.Fatalf("no window: %+v", ev)
	}
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "open", "path": file, "line": 7, "column": 3, "preview": true})
	req := ext.read()
	if req["type"] != "open" || req["path"] != file || req["line"] != float64(7) || req["column"] != float64(3) || req["preview"] != true || req["id"] == nil {
		t.Fatalf("open forwarded as %v", req)
	}
	ext.send(map[string]any{"id": req["id"], "error": "打不开"})
	if ev := readPage(t, page, "error"); ev.Error != "打不开" {
		t.Fatalf("extension error not reported: %+v", ev)
	}
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "diff", "path": filepath.Join(f.a, "deleted.go")})
	if req := ext.read(); req["type"] != "diff" || req["path"] != filepath.Join(f.a, "deleted.go") {
		t.Fatalf("diff forwarded as %v", req)
	}
	// loomd ui changed: the page names the repo, the extension gets it as path.
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "changed", "repo": f.a})
	if req := ext.read(); req["type"] != "changed" || req["path"] != f.a {
		t.Fatalf("changed forwarded as %v", req)
	}
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "changed", "repo": f.other})
	if ev := readPage(t, page, "error"); !strings.Contains(ev.Error, "工作区") {
		t.Fatalf("changed outside the roots: %+v", ev)
	}
	// The multi-root context has no window.
	writePage(t, page, map[string]any{"type": "reveal", "context": f.ctxAB, "window": "window-0", "folders": []string{f.a, f.b}, "path": file})
	if ev := readPage(t, page, "error"); ev.Error != errNoWindow {
		t.Fatalf("other context: %+v", ev)
	}
}

// Two actual iframes for the same context and the same folder keep distinct
// private scopes and native connection ids; neither is deduplicated away.
func TestBridgeSameFolderWindowsCoexist(t *testing.T) {
	f := newBridgeFixture(t)
	scopeA := openScope(t, f.ts, "w1", f.ctxA, f.a)
	scopeB := openScope(t, f.ts, "w1", f.ctxA, f.a)
	if scopeA == scopeB {
		t.Fatal("two actual frames reused one private scope")
	}
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	extA := dialExt(t, f.l, scopeA, f.a)
	ev := readPage(t, page, "windows")
	if len(ev.Windows) != 1 {
		t.Fatalf("first window %+v", ev.Windows)
	}
	extB := dialExt(t, f.l, scopeB, f.a)
	ev = readPage(t, page, "windows")
	if len(ev.Windows) != 2 || ev.Windows[0].Context != f.ctxA || ev.Windows[1].Context != f.ctxA ||
		ev.Windows[0].Window == ev.Windows[1].Window {
		t.Fatalf("same-folder windows were deduplicated: %+v", ev.Windows)
	}
	winA, foldersA := f.ts.route("w1", f.ctxA, scopeA)
	winB, foldersB := f.ts.route("w1", f.ctxA, scopeB)
	if winA == winB || !sameFolderSet(foldersA, foldersB) {
		t.Fatalf("routes A=%s/%v B=%s/%v", winA, foldersA, winB, foldersB)
	}
	// Outbound goes only to the scope named by the page.
	file := filepath.Join(f.a, "main.go")
	writePageTarget(t, f.ts, page, "w1", f.ctxA, scopeA, map[string]any{"type": "open", "path": file})
	if req := extA.read(); req["type"] != "open" || req["path"] != file {
		t.Fatalf("scope A got %v", req)
	}
	// Inbound carries the actual source connection for each actual frame.
	extA.send(map[string]any{"type": "selection", "path": file, "startLine": 1, "endLine": 1, "text": "a"})
	if sel := readPage(t, page, "selection"); sel.Window != winA || !sameFolderSet(sel.Folders, foldersA) {
		t.Fatalf("A selection %+v; want %s/%v", sel, winA, foldersA)
	}
	extB.send(map[string]any{"type": "selection", "path": file, "startLine": 2, "endLine": 2, "text": "b"})
	if sel := readPage(t, page, "selection"); sel.Window != winB || !sameFolderSet(sel.Folders, foldersB) {
		t.Fatalf("B selection %+v; want %s/%v", sel, winB, foldersB)
	}
}

func TestBridgeCommandCarriesSourceWindowToEveryPage(t *testing.T) {
	f := newBridgeFixture(t)
	pageA := f.ts.dialBridge("w1")
	readPage(t, pageA, "windows")
	pageB := f.ts.dialBridge("w1")
	readPage(t, pageB, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, pageA, "windows")
	readPage(t, pageB, "windows")
	ext.send(map[string]any{"type": "command", "id": "newTerminal"})
	window, folders := f.ts.route("w1", f.ctxA, f.scopeA)
	for name, page := range map[string]*bridgePage{"A": pageA, "B": pageB} {
		c := readPage(t, page, "command")
		if c.Context != f.ctxA || c.ID != "newTerminal" || c.Window != window || !sameFolderSet(c.Folders, folders) {
			t.Fatalf("page %s command %+v; want source window %s folders %v", name, c, window, folders)
		}
	}
}

func TestBridgeRefusesPathsOutsideRoots(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	secret := filepath.Join(f.other, "secret")
	os.WriteFile(secret, []byte("x"), 0600)
	link := filepath.Join(f.a, "link")
	if err := os.Symlink(f.other, link); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(f.a, "dangling")
	os.Symlink(filepath.Join(f.other, "missing"), dangling)
	for _, p := range []string{secret, filepath.Join(f.a, "..", "other", "secret"), filepath.Join(link, "secret"), filepath.Join(dangling, "x"), dangling, "relative/x", "/etc/passwd"} {
		f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "open", "path": p})
		if ev := readPage(t, page, "error"); !strings.Contains(ev.Error, "工作区") {
			t.Fatalf("%s: %+v", p, ev)
		}
	}
	// Nothing reached the extension: the next message it sees is this open.
	inside := filepath.Join(f.a, "ok.go")
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "open", "path": inside})
	if req := ext.read(); req["path"] != inside {
		t.Fatalf("extension got %v", req)
	}
}

func TestBridgeIndexRequests(t *testing.T) {
	f := newBridgeFixture(t)
	ext := dialExt(t, f.l, f.scopeAB, f.a, f.b, f.other)
	ext.send(map[string]any{"id": 1, "type": "symbols", "q": "Foo"})
	res := ext.read()
	if res["id"] != float64(1) || res["error"] != nil {
		t.Fatalf("symbols reply %v", res)
	}
	list := res["result"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "HelloFoo" || list[0].(map[string]any)["kind"] != "function" {
		t.Fatalf("symbols result %v", list)
	}
	// Only the window's folders that are roots of its workspace are used.
	f.idx.mu.Lock()
	got := f.idx.roots[0]
	f.idx.mu.Unlock()
	if len(got) != 2 || got[0] != f.a || got[1] != f.b {
		t.Fatalf("index roots %v; want [%s %s]", got, f.a, f.b)
	}
	ext.send(map[string]any{"id": "d1", "type": "definition", "path": filepath.Join(f.a, "x.go"), "content": "package a", "line": 1, "column": 9})
	if res := ext.read(); res["id"] != "d1" || res["result"] == nil {
		t.Fatalf("definition reply %v", res)
	}
	ext.send(map[string]any{"id": 3, "type": "outline", "path": filepath.Join(f.a, "x.go"), "content": "package a\n\nfunc Outlined() {}\n"})
	res = ext.read()
	syms, _ := res["result"].([]any)
	if len(syms) != 1 || syms[0].(map[string]any)["name"] != "Outlined" {
		t.Fatalf("outline reply %v", res)
	}
	ext.send(map[string]any{"id": 4, "type": "symbolsBatch", "names": []string{"Foo", "Foo"}})
	res = ext.read()
	batchMap, _ := res["result"].(map[string]any)
	if res["error"] != nil || batchMap == nil || len(batchMap["Foo"].([]any)) != 1 {
		t.Fatalf("symbolsBatch reply %v", res)
	}
	// A window Loom did not open gets no index.
	stray := dialExt(t, f.l, "", f.other+"-not-bound")
	stray.send(map[string]any{"id": 9, "type": "symbols", "q": "x"})
	if res := stray.read(); res["error"] == nil {
		t.Fatalf("unbound window got %v", res)
	}
}

func TestBridgeNeedsHelloFirst(t *testing.T) {
	f := newBridgeFixture(t)
	conn, err := net.Dial("unix", f.l.BridgeSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.Write([]byte(`{"id":1,"type":"symbols","q":"x"}` + "\n"))
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatalf("got %d bytes before hello", n)
	}
}

func TestBridgeSocketIsPrivate(t *testing.T) {
	f := newBridgeFixture(t)
	for p, want := range map[string]os.FileMode{f.l.State: 0700, f.l.BridgeSocket: 0600, f.l.Workspaces: 0700} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != want {
			t.Fatalf("%s mode %v; want %v", p, info.Mode().Perm(), want)
		}
	}
	uid := os.Getuid()
	if !peercred.SameUID(uint32(uid), uid) {
		t.Fatal("same uid refused")
	}
	if peercred.SameUID(uint32(uid+1), uid) || peercred.Check(nil, uid) == nil {
		t.Fatal("other uid accepted")
	}
	conn, err := net.Dial("unix", f.l.BridgeSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := checkPeer(conn.(*net.UnixConn), uid); err != nil {
		t.Fatalf("checkPeer on own connection: %v", err)
	}
	if err := checkPeer(conn.(*net.UnixConn), uid+1); err == nil {
		t.Fatal("checkPeer accepted a foreign uid")
	}
}

func TestBridgePageNeedsSameOrigin(t *testing.T) {
	f := newBridgeFixture(t)
	for _, origin := range []string{"", "http://evil.example", "http://127.0.0.1:1"} {
		h := http.Header{}
		h.Set("Authorization", "Bearer "+testToken)
		if origin != "" {
			h.Set("Origin", origin)
		}
		c, resp, err := eventstest.TryDial(f.ts.host, h, f.ts.client)
		if err == nil {
			c.Conn.CloseNow()
			t.Fatalf("origin %q accepted", origin)
		}
		if resp == nil || resp.StatusCode != 403 {
			t.Fatalf("origin %q: %v", origin, resp)
		}
	}
	// Unknown workspace: the socket opens, the subscription is refused.
	c := eventstest.Dial(t, f.ts.host, eventstest.Header(f.ts.host, testToken), f.ts.client)
	c.Subscribe("bridge", "nope", nil)
	if e := c.NextError("bridge", 5*time.Second); e.Code != events.CodeNotFound || e.WS != "nope" {
		t.Fatalf("unknown workspace: %+v", e)
	}
	c.Subscribe("bridge", "", nil)
	if e := c.NextError("bridge", 5*time.Second); e.Code != events.CodeInvalid {
		t.Fatalf("missing workspace: %+v", e)
	}
}

// The window socket keeps one bridge subscription. Subscribing again moves it
// to another workspace: the window list of the new one is the snapshot, the
// old one is no longer pushed, and a message the page wrote for the old
// workspace never reaches an editor of either.
func TestBridgeSubscriptionFollowsTheWindowAndRefusesStaleMessages(t *testing.T) {
	f := newBridgeFixture(t)
	ctxOther := "root:" + f.other
	scopeOther := openScope(t, f.ts, "w2", ctxOther, f.other)
	extA := dialExt(t, f.l, f.scopeA, f.a)
	extOther := dialExt(t, f.l, scopeOther, f.other)
	f.ts.awaitWindow("w1", f.ctxA, f.scopeA)
	f.ts.awaitWindow("w2", ctxOther, scopeOther)
	page := f.ts.dialBridge("w1")
	if ev := readPage(t, page, "windows"); len(ev.Windows) != 1 || ev.Windows[0].Context != f.ctxA {
		t.Fatalf("w1 snapshot %+v", ev.Windows)
	}
	// Move the same socket to w2.
	page.c.Subscribe("bridge", "w2", nil)
	moved := &bridgePage{c: page.c, ws: "w2"}
	if ev := readPage(t, moved, "windows"); len(ev.Windows) != 1 || ev.Windows[0].Context != ctxOther {
		t.Fatalf("w2 snapshot %+v", ev.Windows)
	}
	// An editor of w1 coming online is no longer this window's business. (The
	// rest of w2's snapshot, its unsaved count and server id, may follow, and
	// so may the list push w2's own editor's hello caused if the page
	// subscribed before it went out; none of them names the w1 editor.)
	dialExt(t, f.l, f.scopeAB, f.a, f.b)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	for {
		_, b, err := moved.Read(ctx)
		if err != nil {
			break
		}
		var ev pageEvent
		json.Unmarshal(b, &ev)
		switch ev.Type {
		case "unsaved", "vscodeServer":
		case "windows":
			for _, w := range ev.Windows {
				if w.Context == f.ctxAB {
					t.Fatalf("w1 change reached a window showing w2: %s", b)
				}
			}
		default:
			t.Fatalf("w1 change reached a window showing w2: %s", b)
		}
	}
	// A message written for w1 before the page noticed the switch.
	file := filepath.Join(f.a, "x.go")
	f.write(t, page, "w1", f.ctxA, f.scopeA, map[string]any{"type": "open", "path": file})
	if e := page.c.NextError("bridge", 5*time.Second); e.Code != events.CodeStale || e.WS != "w1" {
		t.Fatalf("stale message answered with %+v", e)
	}
	extA.expectSilent(t, 300*time.Millisecond)
	// The same message under the current workspace works and goes to w2's editor only.
	otherFile := filepath.Join(f.other, "y.go")
	f.write(t, moved, "w2", ctxOther, scopeOther, map[string]any{"type": "open", "path": otherFile})
	if req := extOther.read(); req["type"] != "open" || req["path"] != otherFile {
		t.Fatalf("w2 editor got %v", req)
	}
}

func TestBridgeBindingsSurviveRestart(t *testing.T) {
	f := newBridgeFixture(t)
	f.ts.srv.Close()
	f.ts.m.Close()
	ts := newTestServer(t, Options{Roots: f.ts.m.opts.Roots, Index: f.idx})
	page := ts.dialBridge("w1")
	readPage(t, page, "windows")
	dialExt(t, f.l, f.scopeAB, f.a, f.b)
	ev := readPage(t, page, "windows")
	if len(ev.Windows) != 1 || ev.Windows[0].Context != f.ctxAB {
		t.Fatalf("after restart: %+v", ev.Windows)
	}
	b, _ := json.Marshal(ev)
	if !strings.Contains(string(b), `"folders":[`) {
		t.Fatalf("windows message %s", b)
	}
}

// v1.17: saveAll from a page reaches every window of its workspace (whatever
// the context) and no window of another workspace; no reply goes to the page.
func TestBridgeSaveAllReachesWorkspaceWindows(t *testing.T) {
	f := newBridgeFixture(t)
	ctxOther := "root:" + f.other
	scopeOther := openScope(t, f.ts, "w2", ctxOther, f.other)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	extA := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	extAB := dialExt(t, f.l, f.scopeAB, f.a, f.b)
	readPage(t, page, "windows")
	page2 := f.ts.dialBridge("w2")
	readPage(t, page2, "windows")
	extOther := dialExt(t, f.l, scopeOther, f.other)
	readPage(t, page2, "windows")

	writePage(t, page, map[string]any{"type": "saveAll", "context": f.ctxA})
	for name, ext := range map[string]*fakeExt{"single-root": extA, "multi-root": extAB} {
		req := ext.read()
		if req["type"] != "saveAll" || req["id"] == nil {
			t.Fatalf("%s window got %v", name, req)
		}
		ext.send(map[string]any{"id": req["id"], "result": map[string]any{"ok": true}})
	}
	// The other workspace's window sees nothing but its own open.
	file := filepath.Join(f.other, "x.go")
	f.write(t, page2, "w2", ctxOther, scopeOther, map[string]any{"type": "open", "path": file})
	if req := extOther.read(); req["type"] != "open" || req["path"] != file {
		t.Fatalf("other workspace window got %v", req)
	}
	// And the page got no error for saveAll: the next event is this one.
	extA.send(map[string]any{"type": "command", "id": "newTerminal"})
	if ev := readPage(t, page, "command"); ev.ID != "newTerminal" {
		t.Fatalf("%+v", ev)
	}
}

// v1.17 global autosave comes from loom-bridge's configurationDefaults (the
// E2E checks it takes effect: an edit reaches the disk after the delay).
func TestBridgeManifestTurnsOnAutosave(t *testing.T) {
	raw, err := fs.ReadFile(embeddedBridge(), "loom-bridge/package.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Contributes struct {
			ConfigurationDefaults map[string]any `json:"configurationDefaults"`
		} `json:"contributes"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	d := m.Contributes.ConfigurationDefaults
	if d["files.autoSave"] != "afterDelay" || d["files.autoSaveDelay"] != float64(1000) {
		t.Fatalf("configurationDefaults %v", d)
	}
}

// readWithin reads one message, or reports that none came within d.
func (e *fakeExt) readWithin(d time.Duration) (map[string]any, bool) {
	e.t.Helper()
	e.conn.SetReadDeadline(time.Now().Add(d))
	var m map[string]any
	if err := e.dec.Decode(&m); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			// A decoder keeps its error: continue with a fresh one that
			// starts from whatever the old one had buffered.
			e.dec = json.NewDecoder(io.MultiReader(e.dec.Buffered(), e.conn))
			return nil, false
		}
		e.t.Fatal(err)
	}
	return m, true
}

// readUnsaved reads page messages until an {type:"unsaved"} arrives.
func readUnsaved(t *testing.T, c *bridgePage) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for unsaved: %v", err)
		}
		var ev struct {
			Type  string
			Count *int
		}
		if err := json.Unmarshal(b, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == "unsaved" {
			if ev.Count == nil {
				t.Fatalf("unsaved without count: %s", b)
			}
			return *ev.Count
		}
	}
}

func shortSaveAll(t *testing.T, d time.Duration) {
	old := saveAllTimeout
	saveAllTimeout = d
	t.Cleanup(func() { saveAllTimeout = old })
}

// UD-07: an extension window that stopped answering (its browser tab is
// gone but openvscode keeps the extension host) is not asked again after
// lostAfter timeouts in a row, so a focus into an Agent no longer starts
// another 15 s wait on it; the window comes back once it sends anything on
// its own (the user acts in it).
func TestBridgeSaveAllSkipsLostWindow(t *testing.T) {
	shortSaveAll(t, 200*time.Millisecond)
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	live := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	lost := dialExt(t, f.l, f.scopeAB, f.a, f.b)
	readPage(t, page, "windows")
	answer := func() {
		t.Helper()
		req := live.read()
		if req["type"] != "saveAll" {
			t.Fatalf("live window got %v", req)
		}
		live.send(map[string]any{"id": req["id"], "result": map[string]any{"ok": true, "unsaved": 0}})
	}
	for i := 1; i <= lostAfter; i++ {
		writePage(t, page, map[string]any{"type": "saveAll", "context": f.ctxA})
		answer()
		if req := lost.read(); req["type"] != "saveAll" {
			t.Fatalf("round %d: lost window got %v", i, req)
		}
		// Not answered: wait until the call has timed out.
		waitFor(t, "timeout recorded", 5*time.Second, func() bool {
			f.ts.m.hub.mu.Lock()
			defer f.ts.m.hub.mu.Unlock()
			for w := range f.ts.m.hub.windows {
				if w.workspaceFile == f.scopeAB {
					return w.misses == i
				}
			}
			return false
		})
	}
	writePage(t, page, map[string]any{"type": "saveAll", "context": f.ctxA})
	answer()
	if req, ok := lost.readWithin(time.Second); ok {
		t.Fatalf("lost window was asked again: %v", req)
	}
	// The user types in that window again: it is a target again.
	lost.send(map[string]any{"type": "command", "id": "newTerminal"})
	readPage(t, page, "command")
	writePage(t, page, map[string]any{"type": "saveAll", "context": f.ctxA})
	answer()
	if req := lost.read(); req["type"] != "saveAll" {
		t.Fatalf("returned window got %v", req)
	}
}

// UD-07: the page learns how many files a save could not write. The count
// comes on connect, after every saveAll answer, goes down as the user saves
// in VS Code, and leaves with a window that disconnects or becomes lost.
func TestBridgeSaveAllReportsUnsaved(t *testing.T) {
	shortSaveAll(t, 200*time.Millisecond)
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	if n := readUnsaved(t, page); n != 0 {
		t.Fatalf("initial unsaved %d", n)
	}
	a := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	b := dialExt(t, f.l, f.scopeAB, f.a, f.b)
	readPage(t, page, "windows")
	// save sends one saveAll; na/nb answer for a/b, nil reads the request
	// without answering, and skipB expects b not to be asked at all.
	skipB := false
	save := func(na, nb any) {
		t.Helper()
		writePage(t, page, map[string]any{"type": "saveAll", "context": f.ctxA})
		for _, x := range []struct {
			e *fakeExt
			n any
		}{{a, na}, {b, nb}} {
			if x.e == b && skipB {
				continue
			}
			req := x.e.read()
			if x.n != nil {
				x.e.send(map[string]any{"id": req["id"], "result": map[string]any{"ok": true, "unsaved": x.n}})
			}
		}
	}
	save(2, 1)
	waitUnsaved := func(want int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for n := readUnsaved(t, page); n != want; n = readUnsaved(t, page) {
			if time.Now().After(deadline) {
				t.Fatalf("unsaved stuck at %d, want %d", n, want)
			}
		}
	}
	waitUnsaved(3)
	// A newly connected page gets the current count.
	page2 := f.ts.dialBridge("w1")
	if n := readUnsaved(t, page2); n != 3 {
		t.Fatalf("new page unsaved %d", n)
	}
	// Saving in VS Code lowers it; a save never raises it.
	a.send(map[string]any{"type": "saved", "path": filepath.Join(f.a, "x.go"), "unsaved": 1})
	waitUnsaved(2)
	a.send(map[string]any{"type": "saved", "path": filepath.Join(f.a, "x.go"), "unsaved": 5})
	a.send(map[string]any{"type": "saved", "path": filepath.Join(f.a, "x.go"), "unsaved": 0})
	if n := readUnsaved(t, page); n != 1 {
		t.Fatalf("after saves reporting 5 then 0: unsaved %d, want 1 (a save must not raise it)", n)
	}
	// b stops answering: once lost, its count no longer applies.
	for i := 0; i < lostAfter; i++ {
		save(0, nil)
	}
	waitUnsaved(0)
	skipB = true
	// A disconnecting window takes its count with it.
	save(4, nil)
	waitUnsaved(4)
	a.conn.Close()
	waitUnsaved(0)
	// Another workspace's page never hears w1's count.
	other := f.ts.dialBridge("w2")
	if n := readUnsaved(t, other); n != 0 {
		t.Fatalf("w2 unsaved %d", n)
	}
}

// E-05: an unchanged file's outline/definition comes without its text;
// loomd reads it, only inside the window's roots and only when the length
// (UTF-16 units, BOM excluded) matches the editor's. Anything else answers
// {stale:true} and the extension sends the text.
func TestBridgeIndexRequestsReadUnchangedFilesFromDisk(t *testing.T) {
	f := newBridgeFixture(t)
	ext := dialExt(t, f.l, f.scopeAB, f.a, f.b)
	src := "\ufeffpackage a\n\n// 中文 😀\nfunc FromDisk() {}\n"
	file := filepath.Join(f.a, "disk.go")
	os.WriteFile(file, []byte(src), 0644)
	editorLen := 0
	for _, r := range strings.TrimPrefix(src, "\ufeff") {
		if r > 0xFFFF {
			editorLen += 2
		} else {
			editorLen++
		}
	}
	ask := func(id int, typ, path string, length int, extra map[string]any) map[string]any {
		t.Helper()
		msg := map[string]any{"id": id, "type": typ, "path": path, "disk": true, "length": length}
		for k, v := range extra {
			msg[k] = v
		}
		ext.send(msg)
		return ext.read()
	}
	res := ask(1, "outline", file, editorLen, nil)
	if syms, _ := res["result"].([]any); len(syms) != 1 || syms[0].(map[string]any)["name"] != "FromDisk" {
		t.Fatalf("outline from disk %v", res)
	}
	if res := ask(2, "definition", file, editorLen, map[string]any{"line": 4, "column": 6}); res["result"] == nil || res["error"] != nil {
		t.Fatalf("definition from disk %v", res)
	}
	f.idx.mu.Lock()
	last := f.idx.calls[len(f.idx.calls)-1]
	f.idx.mu.Unlock()
	if !strings.Contains(last, "func FromDisk") {
		t.Fatalf("definition did not get the file text: %q", last)
	}
	stale := func(id int, path string, length int, why string) {
		t.Helper()
		res := ask(id, "outline", path, length, nil)
		if r, _ := res["result"].(map[string]any); r["stale"] != true {
			t.Fatalf("%s: %v", why, res)
		}
	}
	stale(3, file, editorLen+1, "length differs (the disk copy changed)")
	stale(4, filepath.Join(f.a, "missing.go"), 1, "missing file")
	outside := filepath.Join(f.other, "o.go")
	os.WriteFile(outside, []byte("package o\n"), 0644)
	stale(5, outside, len("package o\n"), "outside the window's roots")
	link := filepath.Join(f.a, "escape.go")
	os.Symlink(outside, link)
	stale(6, link, len("package o\n"), "a link out of the roots")
	os.Mkdir(filepath.Join(f.a, "dir.go"), 0755)
	stale(7, filepath.Join(f.a, "dir.go"), 0, "not a regular file")
}

// E-09: a conflict reaches the page with its window, only for paths inside
// the window's roots; the page's 对比 goes back to that window.
func TestBridgeConflictRoundTrip(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	ext.send(map[string]any{"type": "conflict", "path": filepath.Join(f.other, "x.go"), "on": true}) // outside: dropped
	inside := filepath.Join(f.a, "x.go")
	os.WriteFile(inside, nil, 0644)
	ext.send(map[string]any{"type": "conflict", "path": inside, "on": true})
	ev := readPage(t, page, "conflict")
	window, folders := f.ts.route("w1", f.ctxA, f.scopeA)
	if ev.Path != inside || !ev.On || ev.Window != window || ev.Context != f.ctxA {
		t.Fatalf("conflict event %+v; want %s on window %s", ev, inside, window)
	}
	writePage(t, page, map[string]any{"type": "compareSaved", "context": f.ctxA, "window": window, "folders": folders, "path": inside})
	if req := ext.read(); req["type"] != "compareSaved" || req["path"] != inside {
		t.Fatalf("window got %v", req)
	}
}

// FT12-01: 「查看产生它的命令」 reaches the page with the window identity;
// a malformed terminal id or seq is dropped.
func TestBridgeShowCommandForwardsOnlyValidTargets(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	ext.send(map[string]any{"type": "showCommand", "terminal": "../x", "seq": 3})
	ext.send(map[string]any{"type": "showCommand", "terminal": "t1", "seq": 0})
	ext.send(map[string]any{"type": "showCommand", "terminal": "t1", "seq": 7})
	ev := readPage(t, page, "showCommand")
	window, _ := f.ts.route("w1", f.ctxA, f.scopeA)
	if ev.Terminal != "t1" || ev.Seq != 7 || ev.Window != window || ev.Context != f.ctxA {
		t.Fatalf("showCommand %+v; want t1#7 on %s", ev, window)
	}
}

// FT12-03: 「在此目录…」 reaches the page only for a directory inside the
// window's roots.
func TestBridgeOpenHereStaysInsideRoots(t *testing.T) {
	f := newBridgeFixture(t)
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, f.scopeA, f.a)
	readPage(t, page, "windows")
	ext.send(map[string]any{"type": "openHere", "path": f.other, "agent": true}) // outside: dropped
	sub := filepath.Join(f.a, "pkg")
	os.Mkdir(sub, 0755)
	ext.send(map[string]any{"type": "openHere", "path": sub, "agent": true})
	if ev := readPage(t, page, "openHere"); ev.Path != sub || !ev.Agent || ev.Context != f.ctxA {
		t.Fatalf("openHere %+v", ev)
	}
}

func TestBridgeDeduplicatesRootsAndIsolatesWorkspaces(t *testing.T) {
	l := testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a", "b", "other")
	a, b, other := dirs[0], dirs[1], dirs[2]
	fileA := filepath.Join(a, "main.go")
	fileB := filepath.Join(b, "repo_b.go")
	os.WriteFile(fileA, []byte("package a\n"), 0644)
	os.WriteFile(fileB, []byte("package b\n"), 0644)

	wsRoots := map[string][]Root{
		"w1": {{Path: a, Name: "a"}, {Path: b, Name: "b"}},
		"w2": {{Path: other, Name: "other"}},
	}
	var (
		rootsMu    sync.Mutex
		rootsCalls = map[string]int{}
		selMu      sync.Mutex
		sels       []Selection
	)
	resetCounts := func() {
		rootsMu.Lock()
		clear(rootsCalls)
		rootsMu.Unlock()
	}
	getCount := func(ws string) int {
		rootsMu.Lock()
		defer rootsMu.Unlock()
		return rootsCalls[ws]
	}

	ts := newTestServer(t, Options{
		Roots: func(ws string) ([]Root, error) {
			rootsMu.Lock()
			rootsCalls[ws]++
			rootsMu.Unlock()
			return rootsOf(wsRoots)(ws)
		},
		OnSelection: func(s Selection) {
			selMu.Lock()
			sels = append(sels, s)
			selMu.Unlock()
		},
	})

	ctxA := "root:" + a
	scopeA := openScope(t, ts, "w1", ctxA, a)

	page1 := ts.dialBridge("w1")
	page2 := ts.dialBridge("w1")
	readPage(t, page1, "windows")
	readPage(t, page2, "windows")

	ext := dialExt(t, l, scopeA, a)
	readPage(t, page1, "windows")
	readPage(t, page2, "windows")

	// 1. codeContext inside window folder: Roots called once, both pages get identical payload.
	resetCounts()
	ext.send(map[string]any{"type": "code_context", "path": fileA, "version": 3, "language": "go"})
	cc1 := readPage(t, page1, "code_context")
	cc2 := readPage(t, page2, "code_context")
	if cc1.Path != fileA || cc2.Path != fileA || cc1.Version != 3 || cc2.Version != 3 || cc1.Context != ctxA || cc2.Context != ctxA {
		t.Fatalf("code_context mismatch: %+v vs %+v", cc1, cc2)
	}
	if n := getCount("w1"); n != 1 {
		t.Fatalf("codeContext inside window called Roots(w1) %d times, want 1", n)
	}

	// 2. selection inside window folder: Roots called once, both pages get payload, OnSelection fires.
	resetCounts()
	ext.send(map[string]any{"type": "selection", "path": fileA, "startLine": 1, "endLine": 1, "text": "package a"})
	s1 := readPage(t, page1, "selection")
	s2 := readPage(t, page2, "selection")
	if s1.Path != fileA || s2.Path != fileA || s1.Text != "package a" || s2.Text != "package a" {
		t.Fatalf("selection mismatch: %+v vs %+v", s1, s2)
	}
	if n := getCount("w1"); n != 1 {
		t.Fatalf("fromWindow(selection) called Roots(w1) %d times, want 1", n)
	}
	selMu.Lock()
	if len(sels) != 1 || sels[0].Path != fileA || len(sels[0].Workspaces) != 1 || sels[0].Workspaces[0] != "w1" {
		selMu.Unlock()
		t.Fatalf("OnSelection = %+v", sels)
	}
	sels = nil
	selMu.Unlock()

	// 3. Repo boundary: fileB is in w1's roots, but NOT in this window's folder [a].
	// codeContext must emit a cleared code_context (empty Path), calling Roots(w1) once.
	resetCounts()
	ext.send(map[string]any{"type": "code_context", "path": fileB, "version": 4})
	clr1 := readPage(t, page1, "code_context")
	clr2 := readPage(t, page2, "code_context")
	if clr1.Path != "" || clr2.Path != "" {
		t.Fatalf("expected cleared code_context for file outside window folder, got %+v / %+v", clr1, clr2)
	}
	if n := getCount("w1"); n != 1 {
		t.Fatalf("codeContext outside window folder called Roots(w1) %d times, want 1", n)
	}

	// fromWindow must drop selection/send for fileB without firing OnSelection.
	resetCounts()
	ext.send(map[string]any{"type": "selection", "path": fileB, "startLine": 1, "endLine": 1, "text": "package b"})
	ext.send(map[string]any{"type": "send", "path": fileB})
	ext.send(map[string]any{"type": "command", "id": "sync-marker"})
	if cmd := readPage(t, page1, "command"); cmd.ID != "sync-marker" {
		t.Fatalf("expected sync-marker command, got %+v", cmd)
	}
	readPage(t, page2, "command")
	selMu.Lock()
	if len(sels) != 0 {
		selMu.Unlock()
		t.Fatalf("OnSelection fired for file outside window folder: %+v", sels)
	}
	selMu.Unlock()

	// 4. Multi-workspace isolation: a window open on [a, other] bound to both w1 (roots=[a,b])
	// and w2 (roots=[other]) must deliver fileA to w1 only, never leaking to w2.
	pageW2 := ts.dialBridge("w2")
	readPage(t, pageW2, "windows")
	sharedWSFile := filepath.Join(l.Workspaces, "shared.code-workspace")
	sharedKey := windowKey(sharedWSFile, []string{a, other})
	if err := ts.m.reg.add(sharedKey, "w1", "ctx-w1"); err != nil {
		t.Fatal(err)
	}
	if err := ts.m.reg.add(sharedKey, "w2", "ctx-w2"); err != nil {
		t.Fatal(err)
	}
	extShared := dialExt(t, l, sharedWSFile, a, other)
	readPage(t, page1, "windows")
	readPage(t, page2, "windows")
	readPage(t, pageW2, "windows")

	resetCounts()
	extShared.send(map[string]any{"type": "code_context", "path": fileA, "version": 7})
	extShared.send(map[string]any{"type": "command", "id": "w2-sync"})
	gotW1 := readPage(t, page1, "code_context")
	if gotW1.Path != fileA || gotW1.Context != "ctx-w1" {
		t.Fatalf("w1 code_context = %+v, want %s", gotW1, fileA)
	}
	readPage(t, page1, "command")
	readPage(t, page2, "code_context")
	readPage(t, page2, "command")
	// On w2, the very next event must be the sync command, NOT fileA's code_context.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, raw, err := pageW2.Read(ctx)
	if err != nil {
		t.Fatalf("w2 read: %v", err)
	}
	var w2ev pageEvent
	if err := json.Unmarshal(raw, &w2ev); err != nil {
		t.Fatal(err)
	}
	if w2ev.Type != "command" || w2ev.ID != "w2-sync" {
		t.Fatalf("w2 leaked event from w1: %+v", w2ev)
	}
	if n1, n2 := getCount("w1"), getCount("w2"); n1 != 1 || n2 != 1 {
		t.Fatalf("multi-workspace Roots calls: w1=%d w2=%d, want 1 each", n1, n2)
	}
}
