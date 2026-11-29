package vscode

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/events/eventstest"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// testServer is a Manager mounted behind the real token guard.
type testServer struct {
	t      *testing.T
	m      *Manager
	srv    *httptest.Server
	host   string
	client *http.Client

	mu      sync.Mutex
	seen    []seenRequest // every request the server answered, in order
	pageKey string        // set by navigateKeyed
}

type seenRequest struct {
	path   string
	status int // 101 for a hijacked WebSocket
}

// requests returns what the server answered so far.
func (ts *testServer) requests() []seenRequest {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return append([]seenRequest(nil), ts.seen...)
}

// statusWriter records the status of one response.
type statusWriter struct {
	http.ResponseWriter
	status   int
	hijacked func() // a WebSocket is recorded when it opens, not when it ends
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
		w.hijacked()
	}
	return c, rw, err
}

func (w *statusWriter) Flush() { http.NewResponseController(w.ResponseWriter).Flush() }

func rootsOf(ws map[string][]Root) RootsFunc {
	return func(id string) ([]Root, error) {
		r, ok := ws[id]
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrWorkspaceNotFound, id)
		}
		return r, nil
	}
}

// supervisorCommand runs Supervise inside the test binary.
func supervisorCommand(t *testing.T) []string {
	t.Setenv(supervisorTestEnv, "1")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return []string{exe}
}

func newTestServer(t *testing.T, opts Options) *testServer {
	t.Helper()
	if opts.Command == nil {
		opts.Command = supervisorCommand(t)
	}
	m, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	m.Register(mux)
	feeds := events.New()
	m.Feed(feeds)
	feeds.Register(mux)
	ts := &testServer{t: t, m: m, client: &http.Client{Transport: &http.Transport{Proxy: nil}}}
	guarded := auth.New(testToken, auth.MemorySessions(testToken)).Embed("/vscode/").Wrap(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		record := func(status int) {
			ts.mu.Lock()
			ts.seen = append(ts.seen, seenRequest{path, status})
			ts.mu.Unlock()
		}
		sw := &statusWriter{ResponseWriter: w}
		sw.hijacked = func() { record(http.StatusSwitchingProtocols) }
		guarded.ServeHTTP(sw, r)
		if sw.status != http.StatusSwitchingProtocols {
			record(sw.status)
		}
	}))
	ts.srv, ts.host = srv, strings.TrimPrefix(srv.URL, "http://")
	t.Cleanup(func() {
		srv.Close()
		feeds.Close()
		m.Close()
	})
	return ts
}

func (ts *testServer) get(path string) (int, []byte, http.Header) {
	ts.t.Helper()
	req, _ := http.NewRequest("GET", ts.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := ts.client.Do(req)
	if err != nil {
		ts.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

// bridgePage is a page's "bridge" subscription on its window socket. It reads
// and writes the feed's own messages, the way the per-feed socket it replaced
// did; the envelope is the window socket's business.
type bridgePage struct {
	c  *eventstest.Client
	ws string
}

// dialBridge opens a window socket (its own connection) and subscribes the
// bridge feed to workspace ws.
func (ts *testServer) dialBridge(ws string) *bridgePage {
	ts.t.Helper()
	before := len(ts.m.hub.pagesOf(ws))
	c := eventstest.Dial(ts.t, ts.host, eventstest.Header(ts.host, testToken), ts.client)
	c.Subscribe("bridge", ws, nil)
	// The old socket was registered when the upgrade returned; wait for the
	// subscription so a test that emits right after dialing is not early.
	for deadline := time.Now().Add(5 * time.Second); len(ts.m.hub.pagesOf(ws)) <= before; time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			ts.t.Fatalf("bridge subscription for %s never registered", ws)
		}
	}
	return &bridgePage{c: c, ws: ws}
}

// Read returns the next bridge message of the page's workspace; a refusal or
// end of the subscription is an error, like the close of the old socket.
func (p *bridgePage) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	for {
		wait := time.Minute
		if dl, ok := ctx.Deadline(); ok {
			wait = time.Until(dl)
		}
		if wait <= 0 {
			return 0, nil, ctx.Err()
		}
		f, err := p.c.TryNext(wait)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			return 0, nil, err
		}
		if f.Src != "bridge" || f.WS != p.ws {
			continue
		}
		if f.Type == "error" {
			return 0, nil, fmt.Errorf("%s: %s", f.Code, f.Error)
		}
		return websocket.MessageText, f.Data, nil
	}
}

// Write sends one page → bridge message.
func (p *bridgePage) Write(ctx context.Context, _ websocket.MessageType, b []byte) error {
	out, err := json.Marshal(map[string]any{"src": "bridge", "ws": p.ws, "data": json.RawMessage(b)})
	if err != nil {
		return err
	}
	p.c.SendRaw(out)
	return nil
}

func (p *bridgePage) CloseNow() error { return p.c.Conn.CloseNow() }

// readPage reads page events until one of type typ arrives.
func readPage(t *testing.T, c *bridgePage, typ string) pageEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", typ, err)
		}
		var ev pageEvent
		if err := json.Unmarshal(b, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Type == typ {
			return ev
		}
	}
}

func writePage(t *testing.T, c *bridgePage, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

var testFrameSeq atomic.Int64

// openScope requests a private actual-frame scope and returns its
// server-owned workspaceFile. Tests use the returned value for native hello
// and for page window identity.
func openScope(t *testing.T, ts *testServer, ws, ctx string, roots ...string) string {
	t.Helper()
	frame := fmt.Sprintf("test-%d", testFrameSeq.Add(1))
	p := "/api/vscode/url?" + url.Values{"ws": {ws}, "context": {ctx}, "roots": roots, "frame": {frame}}.Encode()
	st, body, _ := ts.get(p)
	if st != 200 {
		t.Fatalf("url: %d %s", st, body)
	}
	var res struct{ Scope string }
	if err := json.Unmarshal(body, &res); err != nil || res.Scope == "" {
		t.Fatalf("url response %s: %v", body, err)
	}
	return res.Scope
}

func (ts *testServer) route(ws, ctx, scope string) (string, []string) {
	ts.t.Helper()
	ts.m.hub.mu.Lock()
	wins := ts.m.hub.windowsOfLocked(ws)
	ts.m.hub.mu.Unlock()
	for _, w := range wins {
		if w.Context == ctx && w.WorkspaceFile == scope {
			return w.Window, append([]string(nil), w.Folders...)
		}
	}
	ts.t.Fatalf("no native window for %s %s %s", ws, ctx, scope)
	return "", nil
}

// awaitWindow waits until the editor window with this context and scope has
// said hello. dialExt returns once its hello is written, not once the hub has
// processed it, so a page that subscribes right after would get a window
// list without it.
func (ts *testServer) awaitWindow(ws, ctx, scope string) {
	ts.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		ts.m.hub.mu.Lock()
		wins := ts.m.hub.windowsOfLocked(ws)
		ts.m.hub.mu.Unlock()
		for _, w := range wins {
			if w.Context == ctx && w.WorkspaceFile == scope {
				return
			}
		}
		if time.Now().After(deadline) {
			ts.t.Fatalf("no native window for %s %s %s after its hello", ws, ctx, scope)
		}
	}
}

func writePageTarget(t *testing.T, ts *testServer, c *bridgePage, ws, ctx, scope string, fields map[string]any) {
	t.Helper()
	window, folders := ts.route(ws, ctx, scope)
	fields["context"] = ctx
	fields["window"] = window
	fields["folders"] = folders
	writePage(t, c, fields)
}

// fakeExt is a loom-bridge stand-in on the bridge socket.
type fakeExt struct {
	t    *testing.T
	conn net.Conn
	dec  *json.Decoder
}

func dialExt(t *testing.T, l Layout, workspaceFile string, folders ...string) *fakeExt {
	t.Helper()
	conn, err := net.Dial("unix", l.BridgeSocket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	e := &fakeExt{t: t, conn: conn, dec: json.NewDecoder(conn)}
	e.send(map[string]any{"type": "hello", "workspaceFile": workspaceFile, "folders": folders})
	return e
}

func (e *fakeExt) send(v any) {
	e.t.Helper()
	b, _ := json.Marshal(v)
	if _, err := e.conn.Write(append(b, '\n')); err != nil {
		e.t.Fatal(err)
	}
}

func (e *fakeExt) read() map[string]any {
	e.t.Helper()
	e.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var m map[string]any
	if err := e.dec.Decode(&m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

// expectSilent fails when the extension receives anything within d. The
// decoder is unusable afterwards (a read timeout is sticky): call it last.
func (e *fakeExt) expectSilent(t *testing.T, d time.Duration) {
	t.Helper()
	e.conn.SetReadDeadline(time.Now().Add(d))
	var m map[string]any
	if err := e.dec.Decode(&m); err == nil {
		t.Fatalf("the extension got %v", m)
	}
}

func mkdirs(t *testing.T, base string, names ...string) []string {
	t.Helper()
	var out []string
	for _, n := range names {
		p := filepath.Join(base, n)
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func TestURLSingleAndMultiRoot(t *testing.T) {
	l := testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a", "b", "c")
	ws := map[string][]Root{"w1": {{Path: dirs[0], Name: "repo-a"}, {Path: dirs[1], Name: "repo-b"}}}
	ts := newTestServer(t, Options{Roots: rootsOf(ws)})

	type urlRes struct{ URL, Scope string }
	get := func(context string, roots ...string) urlRes {
		t.Helper()
		status, body, _ := ts.get("/api/vscode/url?" + url.Values{"ws": {"w1"}, "context": {context}, "roots": roots, "frame": {"test-url"}}.Encode())
		if status != 200 {
			t.Fatalf("url: %d %s", status, body)
		}
		var res urlRes
		if err := json.Unmarshal(body, &res); err != nil || res.Scope == "" {
			t.Fatalf("url response %s: %v", body, err)
		}
		if res.URL != "/vscode/?workspace="+url.QueryEscape(res.Scope) {
			t.Fatalf("url %q, want private workspace %s", res.URL, res.Scope)
		}
		if !strings.HasPrefix(filepath.Base(res.Scope), "w1-") || !strings.HasSuffix(res.Scope, ".code-workspace") {
			t.Fatalf("scope filename %q", res.Scope)
		}
		return res
	}
	single := get("root:"+dirs[0], dirs[0])
	doc, _ := readWorkspaceFile(t, single.Scope)
	if len(doc.Folders) != 1 || doc.Folders[0].Path != dirs[0] || doc.Folders[0].Name != "repo-a" {
		t.Fatalf("single root folders %+v", doc.Folders)
	}
	multi := get("task:feat", dirs[0], dirs[1])
	doc, _ = readWorkspaceFile(t, multi.Scope)
	if len(doc.Folders) != 2 || doc.Folders[0].Path != dirs[0] || doc.Folders[1].Path != dirs[1] {
		t.Fatalf("multi root folders %+v", doc.Folders)
	}
	if single.Scope == multi.Scope {
		t.Fatal("different actual frames reused one private workspace scope")
	}
	_ = l
}
func TestURLRefusesForeignRoots(t *testing.T) {
	testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a", "b", "outside")
	ws := map[string][]Root{"w1": {{Path: dirs[0]}, {Path: dirs[1]}}}
	ts := newTestServer(t, Options{Roots: rootsOf(ws)})
	for _, roots := range []string{dirs[2], dirs[0] + "," + dirs[2], "relative/path", dirs[0] + "/../outside", "/"} {
		status, body, _ := ts.get("/api/vscode/url?ws=w1&context=x&roots=" + url.QueryEscape(roots))
		if status != 403 || !strings.Contains(string(body), "error") {
			t.Fatalf("roots=%s: %d %s; want 403", roots, status, body)
		}
	}
	if status, _, _ := ts.get("/api/vscode/url?ws=nope&roots=" + url.QueryEscape(dirs[0])); status != 404 {
		t.Fatalf("unknown workspace: %d", status)
	}
	if status, _, _ := ts.get("/api/vscode/url?roots=" + url.QueryEscape(dirs[0])); status != 400 {
		t.Fatalf("missing ws: %d", status)
	}
	// Unauthenticated requests never reach the handler.
	resp, err := ts.client.Get(ts.srv.URL + "/api/vscode/url?ws=w1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
}

func TestURLRefusesUnsafeWorkspaceID(t *testing.T) {
	l := testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a", "b")
	ws := map[string][]Root{"../x": {{Path: dirs[0]}, {Path: dirs[1]}}}
	ts := newTestServer(t, Options{Roots: rootsOf(ws)})
	if status, _, _ := ts.get("/api/vscode/url?ws=" + url.QueryEscape("../x") + "&context=c"); status == 200 {
		t.Fatal("workspace id with a path separator was used in a file name")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(l.Workspaces), "*.code-workspace")); len(left) != 0 {
		t.Fatalf("file written outside the workspaces dir: %v", left)
	}
}

// N13: the URL reply carries health's "vscode" readiness, so opening a frame
// needs no second health read; the scope is issued either way (IDE bridges
// use it without an editor).
func TestURLReportsReadiness(t *testing.T) {
	l := testEnv(t)
	dirs := mkdirs(t, t.TempDir(), "a")
	ts := newTestServer(t, Options{Roots: rootsOf(map[string][]Root{"w1": {{Path: dirs[0], Name: "a"}}})})
	ready := func() bool {
		t.Helper()
		st, body, _ := ts.get("/api/vscode/url?" + url.Values{"ws": {"w1"}, "roots": {dirs[0]}, "frame": {"ready-test"}}.Encode())
		var res struct {
			Scope string
			Ready *bool
		}
		if st != 200 || json.Unmarshal(body, &res) != nil || res.Scope == "" || res.Ready == nil {
			t.Fatalf("url: %d %s", st, body)
		}
		return *res.Ready
	}
	if ready() {
		t.Fatal("ready before install")
	}
	for _, e := range fakeRelease(filepath.Base(l.Install)) {
		p := filepath.Join(l.Root, e.name)
		if strings.HasSuffix(e.name, "/") {
			os.MkdirAll(p, 0755)
			continue
		}
		mode := os.FileMode(0644)
		if e.mode != 0 {
			mode = os.FileMode(e.mode)
		}
		if err := os.WriteFile(p, []byte(e.body), mode); err != nil {
			t.Fatal(err)
		}
	}
	if !l.Ready() || !ready() {
		t.Fatal("not ready after install")
	}
}

// openFrame requests a scope for an explicit frame seed and returns the reply.
func openFrame(t *testing.T, ts *testServer, ws, ctx, frame string, roots ...string) (scope string, since uint64) {
	t.Helper()
	st, body, _ := ts.get("/api/vscode/url?" + url.Values{"ws": {ws}, "context": {ctx}, "roots": roots, "frame": {frame}}.Encode())
	var res struct {
		Scope string
		Since uint64
	}
	if st != 200 || json.Unmarshal(body, &res) != nil || res.Scope == "" {
		t.Fatalf("url: %d %s", st, body)
	}
	return res.Scope, res.Since
}

// E-01: the same frame seed (one client's logical tab) reopens the same
// workspace file, so VS Code restores its editors; another seed (another
// client, or a page without the seed lock) still gets its own scope. The
// reply's since is below every connection that registers afterwards, and
// connection sequences keep growing across a loomd restart.
func TestURLStableScopeAndSince(t *testing.T) {
	f := newBridgeFixture(t)
	scope1, since1 := openFrame(t, f.ts, "w1", f.ctxA, "seed-a", f.a)
	scope2, since2 := openFrame(t, f.ts, "w1", f.ctxA, "seed-a", f.a)
	if scope1 != scope2 {
		t.Fatalf("same seed, different scopes %s %s", scope1, scope2)
	}
	if other, _ := openFrame(t, f.ts, "w1", f.ctxA, "seed-b", f.a); other == scope1 {
		t.Fatal("two seeds share a scope")
	}
	page := f.ts.dialBridge("w1")
	readPage(t, page, "windows")
	ext := dialExt(t, f.l, scope1, f.a)
	readPage(t, page, "windows")
	ext.send(map[string]any{"type": "hello", "workspaceFile": scope1, "folders": []string{f.a}, "host": "host-1"})
	ev := readPage(t, page, "windows")
	if len(ev.Windows) != 1 || ev.Windows[0].Seq <= since1 || ev.Windows[0].Seq <= since2 || ev.Windows[0].Host != "host-1" {
		t.Fatalf("windows %+v; since %d %d", ev.Windows, since1, since2)
	}
	_, since3 := openFrame(t, f.ts, "w1", f.ctxA, "seed-a", f.a)
	if since3 < ev.Windows[0].Seq {
		t.Fatalf("since %d below an existing connection %d", since3, ev.Windows[0].Seq)
	}
	// A restarted loomd continues above the old sequence.
	f.ts.m.Close()
	m2, err := newManager(Options{Roots: rootsOf(nil), Command: []string{"true"}}, f.l)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	if m2.hub.connectionSeq() <= ev.Windows[0].Seq {
		t.Fatalf("restarted seq %d <= %d", m2.hub.connectionSeq(), ev.Windows[0].Seq)
	}
}

// E-01: workspace files no tab opened and no window reported for
// workspaceKeep are removed with their bindings; recently used ones, files
// of a live window and other files stay. Reopening and hello mark a file used.
func TestPruneWorkspaces(t *testing.T) {
	f := newBridgeFixture(t)
	m := f.ts.m
	old := time.Now().Add(-workspaceKeep - time.Hour)
	stale, _ := openFrame(t, f.ts, "w1", f.ctxA, "stale", f.a)
	reopened, _ := openFrame(t, f.ts, "w1", f.ctxA, "reopened", f.a)
	live, _ := openFrame(t, f.ts, "w1", f.ctxA, "live", f.a)
	hello, _ := openFrame(t, f.ts, "w1", f.ctxA, "hello", f.a)
	other := filepath.Join(m.layout.Workspaces, "notes.txt")
	os.WriteFile(other, nil, 0600)
	for _, p := range []string{stale, reopened, live, hello, other, f.scopeA, f.scopeAB} {
		os.Chtimes(p, old, old)
	}
	openFrame(t, f.ts, "w1", f.ctxA, "reopened", f.a) // the same tab opens again
	ext := dialExt(t, f.l, live, f.a)
	waitFor(t, "live window", 5*time.Second, func() bool { return len(windowsIn(m.hub, "w1")) == 1 })
	os.Chtimes(live, old, old) // its hello touched it; prove liveness alone keeps it
	// A window that said hello since loomd started keeps its file even if it
	// has gone again by the time of the prune (its hello touched it).
	gone := dialExt(t, f.l, hello, f.a)
	waitFor(t, "hello window", 5*time.Second, func() bool { return len(windowsIn(m.hub, "w1")) == 2 })
	gone.conn.Close()
	waitFor(t, "hello window gone", 5*time.Second, func() bool { return len(windowsIn(m.hub, "w1")) == 1 })
	ext.send(map[string]any{"type": "command", "id": "x"})
	if n := m.pruneWorkspaces(time.Now()); n != 3 { // stale + the fixture's two scopes
		t.Fatalf("pruned %d, want 3", n)
	}
	for p, want := range map[string]bool{stale: false, f.scopeA: false, f.scopeAB: false, reopened: true, live: true, hello: true, other: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s exists=%v, want %v", filepath.Base(p), err == nil, want)
		}
	}
	if len(m.reg.lookup(fileKey(stale))) != 0 || len(m.reg.lookup(fileKey(reopened))) == 0 {
		t.Fatal("bindings not pruned with their files")
	}
}

// windowsIn is the window list a page of ws would get.
func windowsIn(h *hub, ws string) []windowInfo {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.windowsOfLocked(ws)
}
