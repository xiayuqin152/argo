package vscode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// fakeBackend serves HTTP and a WebSocket echo on the server socket, like
// openvscode-server with --server-base-path /vscode.
func fakeBackend(t *testing.T, l Layout) {
	t.Helper()
	if err := l.prepareState(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", l.ServerSocket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/vscode/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil {
				return
			}
			c.Write(r.Context(), typ, append([]byte("echo:"), b...))
		}
	})
	mux.HandleFunc("/vscode/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self' vscode")
		w.Header().Set("Cache-Control", "public, max-age=31536000")
		json.NewEncoder(w).Encode(map[string]string{
			"path": r.URL.Path, "query": r.URL.RawQuery, "host": r.Host,
			"auth": r.Header.Get("Authorization"), "cookie": r.Header.Get("Cookie"),
			"acceptLanguage": r.Header.Get("Accept-Language"),
			"prefix":         r.Header.Get("X-Forwarded-Prefix"),
		})
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
}

func TestProxyForwardsKeepingPathAndHeaders(t *testing.T) {
	l := testEnv(t)
	fakeBackend(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	cookie := "loom_" + strings.Split(ts.host, ":")[1]
	req, _ := http.NewRequest("GET", ts.srv.URL+"/vscode/stable-abc/static/out/x.js?folder=%2Ftmp%2Fa&t="+testToken, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.AddCookie(&http.Cookie{Name: "loom", Value: testToken})
	req.AddCookie(&http.Cookie{Name: cookie, Value: testToken})
	req.AddCookie(&http.Cookie{Name: "vscode-tkn", Value: "keep"})
	resp, err := ts.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got map[string]string
	json.NewDecoder(resp.Body).Decode(&got)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d %v", resp.StatusCode, got)
	}
	if got["path"] != "/vscode/stable-abc/static/out/x.js" || got["query"] != "folder=%2Ftmp%2Fa" {
		t.Fatalf("forwarded %q ? %q", got["path"], got["query"])
	}
	if got["host"] != ts.host {
		t.Fatalf("host %q; want %q", got["host"], ts.host)
	}
	if got["auth"] != "" || strings.Contains(got["cookie"], testToken) || got["cookie"] != "vscode-tkn=keep" {
		t.Fatalf("credentials leaked to VS Code: auth=%q cookie=%q", got["auth"], got["cookie"])
	}
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "default-src 'self' vscode" {
		t.Fatalf("CSP %q; VS Code's own header must be kept", csp)
	}
	if cc := resp.Header.Values("Cache-Control"); len(cc) != 1 || cc[0] != "public, max-age=31536000" {
		t.Fatalf("Cache-Control %v", cc)
	}
	if xfo := resp.Header.Values("X-Frame-Options"); len(xfo) != 1 || xfo[0] != "SAMEORIGIN" {
		t.Fatalf("X-Frame-Options %v; the iframe must be allowed same-origin only", xfo)
	}
	// No token: refused by the guard before the proxy.
	resp2, err := ts.client.Get(ts.srv.URL + "/vscode/")
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 401 {
		t.Fatalf("unauthenticated /vscode/: %d", resp2.StatusCode)
	}
}

// BG27-01: the page reaches VS Code under /vscode/~<page key>/ (the guard
// checks the key). openvscode-server keeps --server-base-path /vscode: the
// proxy drops the key segment and names it in X-Forwarded-Prefix, so the
// workbench builds every URL, its WebSocket included, under the keyed
// prefix. Loom's own /vscode/nls/ route answers under it too.
// Mutation: forward the keyed path unchanged → red.
func TestProxyKeyedPrefix(t *testing.T) {
	l := testEnv(t)
	fakeBackend(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	get := func(path string, prefix string) (int, map[string]string) {
		t.Helper()
		req, _ := http.NewRequest("GET", ts.srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+testToken)
		if prefix != "" {
			req.Header.Set("X-Forwarded-Prefix", prefix)
		}
		resp, err := ts.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var got map[string]string
		json.NewDecoder(resp.Body).Decode(&got)
		return resp.StatusCode, got
	}
	for path, want := range map[string]string{"/vscode/~k1/stable-abc/x.js": "/vscode/stable-abc/x.js", "/vscode/~k1/": "/vscode/", "/vscode/~k1": "/vscode/"} {
		if code, got := get(path, "/evil"); code != 200 || got["path"] != want || got["prefix"] != "/vscode/~k1" {
			t.Errorf("%s: %d %v, want %s under /vscode/~k1", path, code, got, want)
		}
	}
	// Without a key segment nobody else's prefix reaches VS Code.
	if code, got := get("/vscode/stable-abc/x.js", "/vscode/~forged"); code != 200 || got["path"] != "/vscode/stable-abc/x.js" || got["prefix"] != "" {
		t.Errorf("unkeyed: %d %v", code, got)
	}
	// Loom serves its NLS route itself, keyed or not; it never reaches VS Code.
	if code, got := get("/vscode/~k1/nls/c/v/zh-cn/nls.messages.js", ""); code != 404 || got != nil {
		t.Errorf("keyed NLS route reached VS Code: %d %v", code, got)
	}
}

func TestProxyWebSocket(t *testing.T) {
	l := testEnv(t)
	fakeBackend(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	h := http.Header{}
	h.Set("Authorization", "Bearer "+testToken)
	h.Set("Origin", "http://"+ts.host)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+ts.host+"/vscode/ws", &websocket.DialOptions{HTTPHeader: h, HTTPClient: ts.client})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if err := c.Write(ctx, websocket.MessageBinary, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	typ, b, err := c.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || string(b) != "echo:hi" {
		t.Fatalf("echo %v %q %v", typ, b, err)
	}
	// Upgrades need Origin == http://<Host>, also when it is missing.
	for _, origin := range []string{"", "http://evil.example"} {
		h := http.Header{}
		h.Set("Authorization", "Bearer "+testToken)
		if origin != "" {
			h.Set("Origin", origin)
		}
		c, resp, err := websocket.Dial(ctx, "ws://"+ts.host+"/vscode/ws", &websocket.DialOptions{HTTPHeader: h, HTTPClient: ts.client})
		if err == nil {
			c.CloseNow()
			t.Fatalf("origin %q accepted", origin)
		}
		if resp == nil || resp.StatusCode != 403 {
			t.Fatalf("origin %q: %v", origin, resp)
		}
	}
}

func TestProxyNotInstalled(t *testing.T) {
	testEnv(t)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	status, body, _ := ts.get("/vscode/")
	if status != 503 || !strings.Contains(string(body), "VS Code 尚未安装") || strings.Contains(string(body), "argo vscode install") {
		t.Fatalf("not installed: %d %s", status, body)
	}
}

// seedFakeLocale gives test installs the native release metadata and a local
// official-pack-shaped extension so Supervise can prepare locale without a
// network download.
func seedFakeLocale(t *testing.T, l Layout) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(l.Install, "out"), 0755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(l.Install, "product.json"), []byte(`{"commit":"testcommit","version":"1.109.5"}`), 0644)
	os.WriteFile(filepath.Join(l.Install, "out", "nls.keys.json"), []byte(`[]`), 0644)
	os.WriteFile(filepath.Join(l.Install, "out", "nls.messages.json"), []byte(`[]`), 0644)
	pack := filepath.Join(l.Extensions, strings.ToLower(languagePackID)+"-"+languagePackVersion)
	if err := os.MkdirAll(filepath.Join(pack, "translations"), 0700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"vscode-language-pack-zh-hans","publisher":"MS-CEINTL","version":"` + languagePackVersion + `","engines":{"vscode":"^1.108.0"},"contributes":{"localizations":[{"languageId":"zh-cn","translations":[{"id":"vscode","path":"./translations/main.i18n.json"}]}]}}`
	os.WriteFile(filepath.Join(pack, "package.json"), []byte(manifest), 0600)
	os.WriteFile(filepath.Join(pack, "translations", "main.i18n.json"), []byte(`{"contents":{}}`), 0600)
}

// fakeInstall installs a release whose node is this test binary acting as
// a fake server.
func fakeInstall(t *testing.T, l Layout) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"bin", "out"} {
		os.MkdirAll(filepath.Join(l.Install, d), 0755)
	}
	script := "#!/bin/sh\nexec " + strconv.Quote(exe) + " \"$@\"\n"
	os.WriteFile(filepath.Join(l.Install, "bin", "openvscode-server"), []byte(script), 0755)
	// The server record binds the kernel executable to the installation.
	// Copy the test binary itself instead of a shell wrapper, so the fake
	// server has an under-install kernel executable just like real node.
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.Install, "node"), data, 0755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(l.Install, "out", "server-main.js"), nil, 0644)
	seedFakeLocale(t, l)
	t.Setenv(fakeServerEnv, "1")
}

func fakePID(t *testing.T, ts *testServer) (int, string) {
	t.Helper()
	status, body, _ := ts.get("/vscode/")
	if status != 200 {
		t.Fatalf("/vscode/: %d %s", status, body)
	}
	var pid int
	fmt.Sscanf(string(body), "pid=%d", &pid)
	return pid, string(body)
}

func TestSupervisorStartsReusesAndRestarts(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil)})
	pid, body := fakePID(t, ts)
	for _, want := range []string{"path=/vscode/", "bridge=" + l.BridgeSocket, "--socket-path " + l.ServerSocket, "--without-connection-token",
		"--server-base-path /vscode", "--server-data-dir " + l.ServerData, "--user-data-dir " + l.UserData,
		"--extensions-dir " + l.Extensions, "--accept-server-license-terms", "--telemetry-level off"} {
		if !strings.Contains(body, want) {
			t.Fatalf("server response %q lacks %q", body, want)
		}
	}
	waitFor(t, "server socket 0600", 5*time.Second, func() bool {
		info, err := os.Lstat(l.ServerSocket)
		return err == nil && info.Mode().Perm() == 0600
	})
	sup := supervisorPID(l)
	if sup <= 0 {
		t.Fatal("no supervisor pid")
	}
	// Detached: its own session.
	if sid, _ := getsid(sup); sid != sup {
		t.Fatalf("supervisor session %d; want its own (%d)", sid, sup)
	}
	// The extension is in place; defaults come from it, not a settings file.
	if _, err := os.Stat(filepath.Join(l.Extensions, "loom.loom-bridge-0.1.0", "extension.js")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(l.UserData, "Machine", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("a settings file was written: %v", err)
	}

	// loomd restarts: a new Manager reuses the running server.
	ts.srv.Close()
	ts.m.Close()
	ts2 := newTestServer(t, Options{Roots: rootsOf(nil)})
	if pid2, _ := fakePID(t, ts2); pid2 != pid || supervisorPID(l) != sup {
		t.Fatalf("restarted argo started a new server (%d→%d, supervisor %d→%d)", pid, pid2, sup, supervisorPID(l))
	}

	// The server crashes: the supervisor restarts it.
	syscall.Kill(pid, syscall.SIGKILL)
	var pid3 int
	waitFor(t, "server restart", 20*time.Second, func() bool {
		if !dialOK(l.ServerSocket) {
			return false
		}
		status, body, _ := ts2.get("/vscode/")
		if status != 200 {
			return false
		}
		fmt.Sscanf(string(body), "pid=%d", &pid3)
		return pid3 != pid
	})
	if supervisorPID(l) != sup {
		t.Fatal("supervisor changed")
	}

	if err := StopServer(l, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	if supervisorPID(l) != 0 || dialOK(l.ServerSocket) {
		t.Fatal("still running after StopServer")
	}
	if syscall.Kill(pid3, 0) == nil {
		t.Fatalf("server %d survived its supervisor", pid3)
	}
}

func getsid(pid int) (int, error) {
	sid, _, errno := syscall.RawSyscall(syscall.SYS_GETSID, uintptr(pid), 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(sid), nil
}

func TestSupervisorSingleInstance(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	if err := l.prepareState(); err != nil {
		t.Fatal(err)
	}
	lock, err := lockPIDFile(l)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := Supervise(l); err != ErrSupervisorRunning {
		t.Fatalf("second supervisor: %v", err)
	}
	if supervisorPID(l) != os.Getpid() {
		t.Fatalf("supervisorPID %d", supervisorPID(l))
	}
}

// N13: loomd prewarms the editor server only where a workbench was loaded
// recently; the marker comes from serving the workbench document.
func TestPrewarmStartsServerOnlyWhenUsedRecently(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil)})
	m := ts.m
	run := func(now time.Time) {
		t.Helper()
		m.prewarm(0, func() time.Time { return now })
		m.bgWG.Wait()
	}
	// Never used: nothing starts.
	run(time.Now())
	if supervisorPID(l) != 0 || dialOK(l.ServerSocket) {
		t.Fatal("prewarm started an editor that was never used")
	}
	// Used long ago: nothing starts.
	if err := os.WriteFile(l.usedMarker(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	run(time.Now().Add(prewarmWithin + time.Hour))
	if supervisorPID(l) != 0 {
		t.Fatal("prewarm started an editor not used within the window")
	}
	// Used recently: the server is up without any /vscode/ request.
	run(time.Now())
	if supervisorPID(l) <= 0 || !dialOK(l.ServerSocket) {
		t.Fatal("prewarm did not start the server")
	}
	if err := StopServer(l, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	// Serving the workbench document refreshes the marker.
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(l.usedMarker(), old, old)
	fakePID(t, ts)
	if info, err := os.Stat(l.usedMarker()); err != nil || time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("workbench load did not mark the editor used: %v", err)
	}
}

func TestPrewarmNeedsInstallAndStopsWithClose(t *testing.T) {
	l := testEnv(t)
	ts := newTestServer(t, Options{Roots: rootsOf(nil)})
	if err := os.WriteFile(l.usedMarker(), nil, 0600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log.SetOutput(&logs)
	ts.m.prewarm(0, time.Now)
	ts.m.bgWG.Wait()
	log.SetOutput(os.Stderr)
	if supervisorPID(l) != 0 {
		t.Fatal("prewarm without an install started a supervisor")
	}
	// Not an error worth a line in loomd.log on every start.
	if logs.Len() != 0 {
		t.Fatalf("prewarm without an install logged %q", logs.String())
	}
	// A pending prewarm does not hold Close.
	ts.m.prewarm(time.Hour, time.Now)
	done := make(chan struct{})
	go func() { ts.m.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for a pending prewarm")
	}
}

// E-07: pages learn the running server's identity (on connect, in the URL
// reply, and when it changes), so iframes loaded from an earlier server are
// reloaded instead of sitting on VS Code's 「无法重新连接」.
func TestServerRestartIsAnnounced(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	dir := t.TempDir()
	ts := newTestServer(t, Options{Roots: rootsOf(map[string][]Root{"w1": {{Path: dir, Name: "d"}}})})
	readServer := func(c *bridgePage) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for vscodeServer: %v", err)
			}
			var ev struct{ Type, Server string }
			json.Unmarshal(b, &ev)
			if ev.Type == "vscodeServer" {
				return ev.Server
			}
		}
	}
	page := ts.dialBridge("w1")
	fakePID(t, ts) // starts the server
	first := readServer(page)
	if first == "" {
		t.Fatal("no server identity")
	}
	st, body, _ := ts.get("/api/vscode/url?" + url.Values{"ws": {"w1"}, "roots": {dir}, "frame": {"f1"}}.Encode())
	var res struct{ Server string }
	if st != 200 || json.Unmarshal(body, &res) != nil || res.Server != first {
		t.Fatalf("url reply %d %s; want server %s", st, body, first)
	}
	if late := readServer(ts.dialBridge("w1")); late != first {
		t.Fatalf("a page connecting later got %q, want %q", late, first)
	}
	if err := StopServer(l, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	fakePID(t, ts) // an iframe's reconnect request starts it again
	if second := readServer(page); second == "" || second == first {
		t.Fatalf("restart announced %q (before %q)", second, first)
	}
}

// ERR-#3: a start failure is one short line; the log (path and its last 20
// lines, escaped) is detail. The workbench document gets a page with 重试,
// other requests the JSON error.
func TestEditorStartFailureShowsShortMessageAndLog(t *testing.T) {
	l := testEnv(t)
	fakeInstall(t, l)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/true"}}) // the "supervisor" exits at once
	var log strings.Builder
	for i := 1; i <= 30; i++ {
		fmt.Fprintf(&log, "line %d\n", i)
	}
	log.WriteString("<script>alert(1)</script>\n")
	os.MkdirAll(filepath.Dir(l.LogFile), 0700)
	os.WriteFile(l.LogFile, []byte(log.String()), 0600)
	st, body, h := ts.get("/vscode/")
	page := string(body)
	if st != http.StatusBadGateway || !strings.HasPrefix(h.Get("Content-Type"), "text/html") {
		t.Fatalf("workbench: %d %s", st, h.Get("Content-Type"))
	}
	for _, want := range []string{"VS Code 没能启动（进程退出）", ">重试<", "查看 VS Code 日志", l.LogFile, "line 30", "&lt;script&gt;"} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	for _, not := range []string{"line 11\n", "<script>alert", `{"error"`} {
		if strings.Contains(page, not) {
			t.Errorf("page contains %q", not)
		}
	}
	st, body, _ = ts.get("/vscode/static/out/x.js")
	var res struct{ Error, Detail string }
	if st != http.StatusBadGateway || json.Unmarshal(body, &res) != nil || res.Error != "VS Code 没能启动（进程退出）" || !strings.Contains(res.Detail, "line 30") {
		t.Fatalf("resource: %d %s", st, body)
	}
}

func TestProxyBufferPoolConfiguredAndReslices(t *testing.T) {
	testEnv(t)
	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})
	if ts.m.proxy.BufferPool == nil {
		t.Fatal("proxy.BufferPool is nil")
	}
	b := ts.m.proxy.BufferPool.Get()
	if len(b) != proxyBufSize || cap(b) < proxyBufSize {
		t.Fatalf("Get() len=%d cap=%d, want %d", len(b), cap(b), proxyBufSize)
	}
	// Put a truncated subslice back; next Get must restore full length.
	ts.m.proxy.BufferPool.Put(b[:128])
	b2 := ts.m.proxy.BufferPool.Get()
	if len(b2) != proxyBufSize {
		t.Fatalf("Get() after short Put len=%d, want %d", len(b2), proxyBufSize)
	}
	ts.m.proxy.BufferPool.Put(b2)
	// Undersized slice must be ignored safely.
	ts.m.proxy.BufferPool.Put(make([]byte, 16))
	b3 := ts.m.proxy.BufferPool.Get()
	if len(b3) != proxyBufSize {
		t.Fatalf("Get() after undersized Put len=%d, want %d", len(b3), proxyBufSize)
	}
	ts.m.proxy.BufferPool.Put(b3)
}

func TestProxyVerifyTTLSkipsStaticAndInvalidates(t *testing.T) {
	l := testEnv(t)
	if err := l.prepareState(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", l.ServerSocket)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/vscode/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		c.Close(websocket.StatusNormalClosure, "ok")
	})
	mux.HandleFunc("/vscode/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	ts := newTestServer(t, Options{Roots: rootsOf(nil), Command: []string{"/bin/false"}})

	// First static request verifies and sets verifiedAt.
	if st, _, _ := ts.get("/vscode/static/out/a.js"); st != 200 {
		t.Fatalf("first static: %d", st)
	}
	v1 := ts.m.verifiedAt.Load()
	if v1 <= 0 || !ts.m.recentlyVerified() {
		t.Fatalf("expected verifiedAt > 0 and recentlyVerified after first request, got %d", v1)
	}

	// Second static request within TTL skips m.ensure, leaving verifiedAt unchanged.
	if st, _, _ := ts.get("/vscode/static/out/b.js"); st != 200 {
		t.Fatalf("second static: %d", st)
	}
	if v2 := ts.m.verifiedAt.Load(); v2 != v1 {
		t.Fatalf("static asset re-ran ensure within TTL: verifiedAt %d -> %d", v1, v2)
	}

	// Workbench document ALWAYS runs m.ensure, advancing verifiedAt.
	if st, _, _ := ts.get("/vscode/"); st != 200 {
		t.Fatalf("workbench doc: %d", st)
	}
	v3 := ts.m.verifiedAt.Load()
	if v3 <= v1 {
		t.Fatalf("workbench doc skipped ensure: verifiedAt %d -> %d", v1, v3)
	}

	// WebSocket upgrade ALWAYS runs m.ensure, advancing verifiedAt.
	h := http.Header{}
	h.Set("Authorization", "Bearer "+testToken)
	h.Set("Origin", "http://"+ts.host)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws://"+ts.host+"/vscode/ws", &websocket.DialOptions{HTTPHeader: h, HTTPClient: ts.client})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	c.CloseNow()
	v4 := ts.m.verifiedAt.Load()
	if v4 <= v3 {
		t.Fatalf("ws upgrade skipped ensure: verifiedAt %d -> %d", v3, v4)
	}

	// RestartIfIdle immediately invalidates verifiedAt.
	if err := ts.m.RestartIfIdle(); err != nil {
		t.Fatalf("RestartIfIdle: %v", err)
	}
	if ts.m.verifiedAt.Load() != 0 || ts.m.recentlyVerified() {
		t.Fatal("RestartIfIdle did not invalidate verify TTL")
	}

	// Re-verify, then kill backend and hit static asset -> ErrorHandler invalidates TTL.
	if st, _, _ := ts.get("/vscode/static/out/c.js"); st != 200 {
		t.Fatalf("re-verify static: %d", st)
	}
	if !ts.m.recentlyVerified() {
		t.Fatal("expected recentlyVerified before shutdown")
	}
	srv.Close()
	ln.Close()
	os.Remove(l.ServerSocket)
	if st, _, _ := ts.get("/vscode/static/out/d.js"); st != http.StatusBadGateway {
		t.Fatalf("expected 502 after backend close, got %d", st)
	}
	if ts.m.verifiedAt.Load() != 0 || ts.m.recentlyVerified() {
		t.Fatal("ErrorHandler did not invalidate verify TTL")
	}
}

func TestIsUpgradeInspectsAllHeaderValues(t *testing.T) {
	cases := []struct {
		name string
		hdr  http.Header
		want bool
	}{
		{"plain", http.Header{"Connection": {"keep-alive"}}, false},
		{"no upgrade header", http.Header{"Connection": {"Upgrade"}}, false},
		{"empty upgrade header", http.Header{"Connection": {"Upgrade"}, "Upgrade": {""}}, false},
		{"standard websocket", http.Header{"Connection": {"Upgrade"}, "Upgrade": {"websocket"}}, true},
		{"duplicate connection", http.Header{"Connection": {"keep-alive", "Upgrade"}, "Upgrade": {"websocket"}}, true},
		{"duplicate upgrade", http.Header{"Connection": {"keep-alive", "upgrade"}, "Upgrade": {"", "websocket"}}, true},
		{"non-websocket upgrade", http.Header{"Connection": {"keep-alive", "Upgrade"}, "Upgrade": {"h2c"}}, true},
	}
	for _, tc := range cases {
		r := &http.Request{Header: tc.hdr}
		if got := isUpgrade(r); got != tc.want {
			t.Errorf("%s: isUpgrade = %v, want %v", tc.name, got, tc.want)
		}
	}
}
