package desktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"loom/internal/auth"
)

const (
	mainToken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tokenA    = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tokenB    = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	localID   = "00000000-0000-0000-0000-000000000001"
	hostA     = "00000000-0000-0000-0000-000000000002"
	hostB     = "00000000-0000-0000-0000-000000000003"
)

type harness struct {
	t      testing.TB
	d      *Router
	srv    *httptest.Server
	client *http.Client
	ctx    context.Context
	native *websocket.Conn
	local  atomic.Int64
	// sessions are the browser sessions of both guards (main UI page cookie).
	sessions *auth.Sessions
}

// pageCookie is a valid main UI page cookie, as GET /?t= would set it.
func (h *harness) pageCookie() string {
	h.t.Helper()
	id, err := h.sessions.Issue()
	if err != nil {
		h.t.Fatal(err)
	}
	return auth.CookieName(strings.TrimPrefix(h.srv.URL, "http://")) + "=" + id
}

func newHarness(t testing.TB, options Options) *harness {
	t.Helper()
	options.Token = mainToken
	if options.Capabilities == nil {
		options.Capabilities = func() []string { return []string{"serve.local", "projects"} }
	}
	h := &harness{t: t, d: New(options)}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	h.ctx = ctx
	h.client = &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	h.sessions = auth.MemorySessions(mainToken)
	sseSet := map[string]bool{
		"/api/review/events":  true,
		"/api/cleanup/events": true,
	}
	for _, p := range options.MediaSSE {
		sseSet[p] = true
	}
	leaf := auth.New(mainToken, h.sessions).AllowMediaSSE(options.MediaSSE...).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.local.Add(1)
		if sseSet[r.URL.Path] && r.URL.Query().Get("bad_ct") != "1" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(": ok\n\n"))
			return
		}
		writeJSON(w, 200, map[string]string{"owner": "local", "path": r.URL.Path})
	}))
	h.srv = httptest.NewServer(h.d.Handler(h.sessions, leaf))
	t.Cleanup(func() {
		h.d.Close()
		h.srv.Close()
		h.client.CloseIdleConnections()
		cancel()
	})
	return h
}

func (h *harness) dial(path string, header http.Header) (*websocket.Conn, *http.Response, error) {
	h.t.Helper()
	return websocket.Dial(h.ctx, "ws"+strings.TrimPrefix(h.srv.URL, "http")+path,
		&websocket.DialOptions{HTTPHeader: header, HTTPClient: h.client})
}

func (h *harness) connect() {
	h.t.Helper()
	c, _, err := h.dial(prefix+"/register", http.Header{"Authorization": {"Bearer " + mainToken}, "Origin": {h.srv.URL}})
	if err != nil {
		h.t.Fatal(err)
	}
	h.native = c
	h.t.Cleanup(func() { c.CloseNow() })
}

func (h *harness) command(m message) reply {
	h.t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.native.Write(h.ctx, websocket.MessageText, b); err != nil {
		h.t.Fatal(err)
	}
	_, b, err = h.native.Read(h.ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	var out reply
	if err := json.Unmarshal(b, &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func (h *harness) bindLocal() {
	h.t.Helper()
	if h.native == nil {
		h.connect()
	}
	out := h.command(message{Op: "register", HostID: localID, Name: "本地", Kind: "local", Endpoint: strings.TrimPrefix(h.srv.URL, "http://"), Bearer: mainToken})
	if !out.OK {
		h.t.Fatal(out.Message)
	}
}

func (h *harness) bind(id, target, token string) {
	h.t.Helper()
	out := h.command(message{Op: "register", HostID: id, Kind: "remote", Name: "远程 " + id[len(id)-1:],
		Endpoint: strings.TrimPrefix(target, "http://"), Bearer: token, Capabilities: []string{"projects", "terminals.flow"}})
	if !out.OK {
		h.t.Fatal(out.Message)
	}
}

func (h *harness) request(method, target string, header http.Header) (*http.Response, []byte) {
	h.t.Helper()
	r, err := http.NewRequestWithContext(h.ctx, method, h.srv.URL+target, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	r.Header = header.Clone()
	if r.Header == nil {
		r.Header = make(http.Header)
		r.Header.Set("Authorization", "Bearer "+mainToken)
	}
	resp, err := h.client.Do(r)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp, body
}

func (h *harness) checkFault(path string, status int, code, id string) {
	h.t.Helper()
	r, b := h.request("GET", path, nil)
	var out fault
	if err := json.Unmarshal(b, &out); err != nil || r.StatusCode != status || out.Code != code || out.HostID != id || out.Message == "" {
		h.t.Fatalf("%s: status=%d fault=%+v err=%v, want %d/%s/%s", path, r.StatusCode, out, err, status, code, id)
	}
}

func upstream(t testing.TB, token string, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(auth.New(token, auth.MemorySessions(token)).Wrap(handler))
	t.Cleanup(s.Close)
	return s
}

func TestSelfAndExplicitLocalRoute(t *testing.T) {
	h := newHarness(t, Options{})
	_, body := h.request("GET", prefix, nil)
	var hosts []Host
	if err := json.Unmarshal(body, &hosts); err != nil || len(hosts) != 1 || hosts[0].ID != "self" || hosts[0].Kind != "local" || hosts[0].State != "online" {
		t.Fatalf("initial directory: %s %v", body, err)
	}
	h.checkFault(prefix+"/", 400, "host_missing", "")
	h.checkFault(prefix+"/self/projects", 404, "host_unknown", "self")
	h.checkFault(prefix+"/"+hostA+"/projects", 404, "host_unknown", hostA)
	if h.local.Load() != 0 {
		t.Fatal("unregistered host fell back to local")
	}
	h.bindLocal()
	r, body := h.request("GET", prefix+"/"+localID+"/projects", nil)
	if r.StatusCode != 200 || !bytes.Contains(body, []byte(`"path":"/api/projects"`)) || h.local.Load() != 1 {
		t.Fatalf("local dispatch: %d %s hits=%d", r.StatusCode, body, h.local.Load())
	}
	_, body = h.request("GET", prefix, nil)
	if bytes.Contains(body, []byte(`"self"`)) || bytes.Contains(body, []byte(mainToken)) || !bytes.Contains(body, []byte(localID)) || !bytes.Contains(body, []byte(`"capabilities"`)) {
		t.Fatalf("declared local directory: %s", body)
	}
	_, body = h.request("GET", prefix+"/"+localID+"/projects", http.Header{})
	if !bytes.Contains(body, []byte("口令")) || h.local.Load() != 1 {
		t.Fatal("local route bypassed existing authentication")
	}
}

func TestRegistrationRequiresNativeBearer(t *testing.T) {
	h := newHarness(t, Options{})
	for _, tc := range []struct {
		name, query string
		header      http.Header
	}{
		{"cookie", "", http.Header{"Cookie": {h.pageCookie()}}},
		{"query", "?t=" + mainToken, http.Header{}},
		{"wrong bearer", "", http.Header{"Authorization": {"Bearer " + tokenA}}},
		{"bearer with query", "?t=" + mainToken, http.Header{"Authorization": {"Bearer " + mainToken}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.header.Set("Origin", h.srv.URL)
			c, resp, err := h.dial(prefix+"/register"+tc.query, tc.header)
			if c != nil {
				c.CloseNow()
			}
			if err == nil || resp == nil || resp.StatusCode != 401 {
				t.Fatalf("registration accepted non-native credential: err=%v response=%v", err, resp)
			}
		})
	}
	h.connect()
	h.bindLocal()
	for _, target := range []string{"http://127.0.0.1:1234", "localhost:1234", "203.0.113.10:1234", "0.0.0.0:1234", "example.com:1234", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:01234", "127.0.0.1:1234/path", "user@127.0.0.1:1234"} {
		out := h.command(message{Op: "register", HostID: hostA, Name: "bad", Kind: "remote", Endpoint: target, Bearer: tokenA})
		if out.OK || out.Message == "" {
			t.Errorf("unsafe endpoint accepted: %s", target)
		}
	}
	for _, m := range []message{
		{Op: "register", HostID: "not-a-uuid", Kind: "remote", Name: "bad", Endpoint: "127.0.0.1:1234", Bearer: tokenA},
		{Op: "register", HostID: hostA, Kind: "remote", Name: "bad", Endpoint: "127.0.0.1:1234", Bearer: "bad"},
		{Op: "register", HostID: hostA, Kind: "local", Name: "bad", Endpoint: "127.0.0.1:1234", Bearer: mainToken},
	} {
		if out := h.command(m); out.OK {
			t.Fatal("invalid host declaration accepted")
		}
	}
}

func TestRegistrationRequiresExactOrigin(t *testing.T) {
	h := newHarness(t, Options{})
	for _, origin := range []string{"", "http://127.0.0.1:1", "https://" + strings.TrimPrefix(h.srv.URL, "http://")} {
		t.Run(origin, func(t *testing.T) {
			header := http.Header{"Authorization": {"Bearer " + mainToken}}
			if origin != "" {
				header.Set("Origin", origin)
			}
			c, resp, err := h.dial(prefix+"/register", header)
			if c != nil {
				c.CloseNow()
			}
			if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Fatalf("registration accepted origin %q: err=%v response=%v", origin, err, resp)
			}
		})
	}
	h.bindLocal() // exact Origin plus Bearer succeeds
}

func TestDesktopHostSwitchAndRetiredRoutes(t *testing.T) {
	d := New(Options{Token: mainToken})
	defer d.Close()
	const local = "127.0.0.1:3430"
	owner := &session{origin: "http://" + local}
	for _, m := range []message{
		{Op: "register", HostID: localID, Name: "local", Kind: "local", Endpoint: local, Bearer: mainToken},
		{Op: "register", HostID: hostA, Name: "A", Kind: "remote", Endpoint: "127.0.0.1:3431", Bearer: tokenA},
		{Op: "register", HostID: hostB, Name: "B", Kind: "remote", Endpoint: "127.0.0.1:3432", Bearer: tokenB},
	} {
		if err := d.apply(owner, m); err != nil {
			t.Fatal(err)
		}
		if m.Kind == "remote" {
			// Model a remote still serving the old endpoints, without opening sockets.
			d.hosts[m.HostID].transport.RegisterProtocol("http", http.NewFileTransportFS(fstest.MapFS{
				"api/projects":   {Data: []byte(m.HostID)},
				"api/editor":     {Data: []byte("retired")},
				"api/vscode/url": {Data: []byte("retired")},
			}))
		}
	}
	handler := d.Handler(auth.MemorySessions(mainToken), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, localID)
	}))
	for _, id := range []string{hostA, localID, hostB, hostA} {
		for _, tc := range []struct {
			method, rest string
			status       int
		}{
			{"GET", "projects", 200},
			{"POST", "editor?refresh=1", 404},
			{"GET", "vscode/url", 404},
			{"POST", "auth/editor-key", 404},
			{"POST", "dependencies/vscode/retry", 404},
		} {
			r := httptest.NewRequest(tc.method, prefix+"/"+id+"/"+tc.rest, nil)
			r.Host = local
			r.Header.Set("Authorization", "Bearer "+mainToken)
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != tc.status || (w.Code == 200 && w.Body.String() != id) {
				t.Fatalf("%s %s: %d %s", tc.method, r.URL.Path, w.Code, w.Body)
			}
		}
	}
}

type inProcessHost http.HandlerFunc

func (h inProcessHost) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h(w, r)
	return w.Result(), nil
}

func TestRemoteFileCapabilitiesOnReregister(t *testing.T) {
	const local, old, current = "127.0.0.1:3430", "127.0.0.1:3431", "127.0.0.1:3432"
	d := New(Options{Token: mainToken})
	defer d.Close()
	owner := &session{origin: "http://" + local}
	if err := d.apply(owner, message{Op: "register", HostID: localID, Kind: "local", Name: "local", Endpoint: local, Bearer: mainToken}); err != nil {
		t.Fatal(err)
	}
	handler := d.Handler(auth.MemorySessions(mainToken), http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("remote file request reached the local handler")
	}))
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://"+local+path, nil)
		r.Header.Set("Authorization", "Bearer "+mainToken)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	const source = `{"text":"package main"}`
	remote := inProcessHost(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/files/text" || q.Get("ws") != "w1" || q.Get("path") != "/repo/main.go" {
			t.Errorf("unexpected file request: %s", r.URL)
		}
		bearer := r.Header.Get("Authorization")
		switch {
		case r.URL.Host == old && bearer == "Bearer "+tokenA:
			http.NotFound(w, r)
		case r.URL.Host == current && bearer == "Bearer "+tokenB:
			io.WriteString(w, source)
		default:
			t.Errorf("unexpected endpoint or credential for %s", r.URL.Host)
		}
	})

	// Keep the host ID, workspace and file fixed across registrations.
	check := func(endpoint, token string, caps []string, status int) {
		t.Helper()
		m := message{Op: "register", HostID: hostA, Kind: "remote", Name: "remote", Endpoint: endpoint, Bearer: token, Capabilities: caps}
		if err := d.apply(owner, m); err != nil {
			t.Fatal(err)
		}
		d.hosts[hostA].transport.RegisterProtocol("http", remote)
		var hosts []Host
		w := get(prefix)
		if err := json.Unmarshal(w.Body.Bytes(), &hosts); err != nil || w.Code != 200 || len(hosts) != 2 ||
			hosts[1].ID != hostA || hosts[1].State != "online" || hosts[1].Capabilities == nil || !slices.Equal(hosts[1].Capabilities, caps) {
			t.Fatalf("directory after registering %s with %v: %d %s", endpoint, caps, w.Code, w.Body)
		}
		w = get(prefix + "/" + hostA + "/files/text?ws=w1&path=/repo/main.go")
		if w.Code != status || (w.Code == 200 && w.Body.String() != source) {
			t.Fatalf("file after registering %s with %v: %d %s", endpoint, caps, w.Code, w.Body)
		}
	}
	check(old, tokenA, []string{"editor"}, 404)
	check(current, tokenB, []string{"files.source"}, 200)
	check(current, tokenB, nil, 200) // Same endpoint, capability omitted by the registrar.
	check(old, tokenA, nil, 404)
}

func TestRemoteRoutingHeadersAndBusinessErrors(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	type seen struct {
		owner, host, path, query string
		header                   http.Header
	}
	requests := make(chan seen, 32)
	makeUpstream := func(owner, token string) *httptest.Server {
		return upstream(t, token, func(w http.ResponseWriter, r *http.Request) {
			requests <- seen{owner, r.Host, r.URL.Path, r.URL.RawQuery, r.Header.Clone()}
			if r.URL.Path == "/api/missing" {
				w.Header().Set("X-Business", owner)
				w.WriteHeader(404)
				io.WriteString(w, `{"error":"upstream_missing"}`)
				return
			}
			if r.URL.Path == "/api/failing" {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":"business_failure"}`)
				return
			}
			if r.URL.Path == "/api/unauthorized" {
				w.WriteHeader(401)
				io.WriteString(w, `{"error":"denied"}`)
				return
			}
			w.Header().Add("Set-Cookie", "remote=secret; HttpOnly")
			w.Header().Add("Set-Cookie", "other=secret")
			writeJSON(w, 200, map[string]string{"owner": owner, "projectId": "p1", "wsId": "w1", "terminal": "t1", "path": "/same/repo"})
		})
	}
	a, b := makeUpstream("A", tokenA), makeUpstream("B", tokenB)
	h.bind(hostA, a.URL, tokenA)
	h.bind(hostB, b.URL, tokenB)
	if out := h.command(message{Op: "editor", HostID: hostA}); out.Type != "result" || out.OK || out.Message == "" {
		t.Fatal("retired registration operation was not rejected")
	}
	for _, tc := range []struct{ id, owner, address, token string }{{hostA, "A", a.URL, tokenA}, {hostB, "B", b.URL, tokenB}} {
		for _, leaf := range []string{"projects", "workspaces/w1", "terminals/t1/input"} {
			header := http.Header{"Authorization": {"Bearer " + mainToken}, "Cookie": {"main=secret; other=secret"},
				auth.PageKeyHeader: {"local-page-key"},
				"Forwarded": {"for=secret"}, "X-Forwarded-For": {"secret"}, "X-Forwarded-Host": {"secret"},
				"X-Forwarded-Proto": {"secret"}, "X-Forwarded-Custom": {"secret"}, "Origin": {h.srv.URL}, "X-Keep": {"yes"}}
			r, body := h.request("POST", prefix+"/"+tc.id+"/"+leaf+"?q=keep&t="+mainToken+"&"+auth.PageKeyQuery+"=local-pk&"+auth.MediaKeyQuery+"=local-mk", header)
			var data map[string]string
			if err := json.Unmarshal(body, &data); err != nil || r.StatusCode != 200 || data["owner"] != tc.owner || data["projectId"] != "p1" || data["wsId"] != "w1" || data["terminal"] != "t1" || data["path"] != "/same/repo" {
				t.Fatalf("cross-host result: %d %s %v", r.StatusCode, body, err)
			}
			got := <-requests
			address := strings.TrimPrefix(tc.address, "http://")
			if got.owner != tc.owner || got.host != address || got.path != "/api/"+leaf || got.query != "q=keep" ||
				got.header.Get("Authorization") != "Bearer "+tc.token || got.header.Get("Origin") != tc.address || got.header.Get("X-Keep") != "yes" {
				t.Fatal("target, path, query or authentication header was not rewritten correctly")
			}
			for name := range got.header {
				if strings.EqualFold(name, "Cookie") || strings.EqualFold(name, "Forwarded") || strings.EqualFold(name, auth.PageKeyHeader) || strings.HasPrefix(strings.ToLower(name), "x-forwarded-") {
					t.Fatalf("client header leaked upstream: %s", name)
				}
			}
			if len(r.Header.Values("Set-Cookie")) != 0 {
				t.Fatal("upstream Set-Cookie leaked to main UI")
			}
		}
	}
	if h.local.Load() != 0 {
		t.Fatal("a remote request executed locally")
	}
	for _, tc := range []struct {
		path, body string
		status     int
	}{{"missing", `{"error":"upstream_missing"}`, 404}, {"failing", `{"error":"business_failure"}`, 503}} {
		r, body := h.request("GET", prefix+"/"+hostA+"/"+tc.path, nil)
		<-requests
		if r.StatusCode != tc.status || string(body) != tc.body || (tc.status == 404 && r.Header.Get("X-Business") != "A") {
			t.Fatalf("business status/body not preserved: %d %s", r.StatusCode, body)
		}
	}
	// A dev machine's own 401 is marked so the page can tell it from the local
	// router refusing the page's token (N8); a page-host 401 never passes here.
	r401, body401 := h.request("GET", prefix+"/"+hostA+"/unauthorized", nil)
	<-requests
	if r401.StatusCode != 401 || string(body401) != `{"error":"denied"}` || r401.Header.Get("X-Loom-Remote-Host") != hostA {
		t.Fatalf("remote 401 not preserved/marked: %d %q header=%q", r401.StatusCode, body401, r401.Header.Get("X-Loom-Remote-Host"))
	}
	_, directory := h.request("GET", prefix, nil)
	for _, secret := range []string{tokenA, tokenB, "endpoint", a.URL, b.URL} {
		if bytes.Contains(directory, []byte(secret)) {
			t.Fatal("public host directory contains upstream secrets")
		}
	}
	for _, rest := range []string{"hosts/register", "hosts", "hosts/" + hostB + "/projects", "x/../hosts/register"} {
		r, _ := h.request("GET", prefix+"/"+hostA+"/"+rest, nil)
		if r.StatusCode != 400 {
			t.Fatalf("nested desktop path %s accepted: %d", rest, r.StatusCode)
		}
	}
	select {
	case got := <-requests:
		t.Fatalf("registration/desktop namespace was proxied: %s", got.path)
	default:
	}
}

func TestProxyRedirectsStayWithinHost(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", r.URL.Query().Get("target"))
		w.WriteHeader(302)
	})
	h.bind(hostA, a.URL, tokenA)
	for _, value := range []string{"https://evil.example/", a.URL + "/api/projects", "//evil.example/api/projects", "/api/hosts/" + hostB + "/projects", "../../api/hosts/register", "/", "/vscode/", "/api/vscode/url"} {
		h.checkFault(prefix+"/"+hostA+"/redirect?target="+url.QueryEscape(value), 502, "host_redirect_rejected", hostA)
	}
	for _, tc := range []struct{ target, want string }{
		{"/api/projects?q=1&t=secret", prefix + "/" + hostA + "/projects?q=1"},
		{"projects?q=2", prefix + "/" + hostA + "/projects?q=2"},
	} {
		r, _ := h.request("GET", prefix+"/"+hostA+"/redirect?target="+url.QueryEscape(tc.target), nil)
		if r.StatusCode != 302 || r.Header.Get("Location") != tc.want {
			t.Fatalf("relative redirect: %d %q, want %q", r.StatusCode, r.Header.Get("Location"), tc.want)
		}
	}
}

func echoSocket(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer c.CloseNow()
	for {
		typ, b, err := c.Read(r.Context())
		if err != nil {
			return
		}
		if bytes.Equal(b, []byte("close")) {
			c.Close(websocket.StatusCode(4001), "宿主关闭")
			return
		}
		if err := c.Write(r.Context(), typ, b); err != nil {
			return
		}
	}
}

func (h *harness) terminal(id string) *websocket.Conn {
	h.t.Helper()
	c, _, err := h.dial(prefix+"/"+id+"/terminals/t1/io", http.Header{"Authorization": {"Bearer " + mainToken}, "Origin": {h.srv.URL}})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { c.CloseNow() })
	return c
}

func TestProxyBinaryWebSocketAndCloseCode(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	a := upstream(t, tokenA, echoSocket)
	b := upstream(t, tokenB, echoSocket)
	h.bind(hostA, a.URL, tokenA)
	h.bind(hostB, b.URL, tokenB)
	for _, id := range []string{hostA, hostB} {
		c := h.terminal(id)
		payload := []byte{0, 255, 128, 1, 2, 13, 10, 0}
		if err := c.Write(h.ctx, websocket.MessageBinary, payload); err != nil {
			t.Fatal(err)
		}
		typ, got, err := c.Read(h.ctx)
		if err != nil || typ != websocket.MessageBinary || !bytes.Equal(got, payload) {
			t.Fatalf("binary relay: type=%v bytes=%v error=%v", typ, got, err)
		}
		if err := c.Write(h.ctx, websocket.MessageText, []byte("close")); err != nil {
			t.Fatal(err)
		}
		_, _, err = c.Read(h.ctx)
		if websocket.CloseStatus(err) != 4001 || !strings.Contains(err.Error(), "宿主关闭") {
			t.Fatalf("close frame was changed: %v", err)
		}
	}
}

func TestSSEAndDownloadFlushBeforeCompletion(t *testing.T) {
	for _, mode := range []string{"sse", "download"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, Options{})
			h.bindLocal()
			release := make(chan struct{}, 2)
			defer close(release)
			first := "data: one\n\n"
			if mode == "download" {
				first = "ab"
			}
			a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
				if mode == "sse" {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Length", strconv.Itoa(len(first)+(1<<20)))
				}
				io.WriteString(w, first)
				http.NewResponseController(w).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
				if mode == "sse" {
					io.WriteString(w, "data: two\n\n")
				} else {
					io.CopyN(w, strings.NewReader(strings.Repeat("x", 1<<20)), 1<<20)
				}
				http.NewResponseController(w).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
			})
			h.bind(hostA, a.URL, tokenA)
			r, _ := http.NewRequestWithContext(h.ctx, "GET", h.srv.URL+prefix+"/"+hostA+"/"+mode, nil)
			r.Header.Set("Authorization", "Bearer "+mainToken)
			resp, err := h.client.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			got := make([]byte, len(first))
			if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != first {
				t.Fatalf("first stream chunk was buffered until completion: %q %v", got, err)
			}
			// A second event/chunk must also arrive independently of EOF.
			release <- struct{}{}
			if mode == "sse" {
				if resp.Header.Get("Content-Type") != "text/event-stream" {
					t.Fatal("SSE content type changed")
				}
				second := make([]byte, len("data: two\n\n"))
				if _, err := io.ReadFull(resp.Body, second); err != nil || string(second) != "data: two\n\n" {
					t.Fatalf("second SSE record buffered until EOF: %q %v", second, err)
				}
			} else {
				second := make([]byte, 1<<20)
				if _, err := io.ReadFull(resp.Body, second); err != nil || !bytes.Equal(second, bytes.Repeat([]byte("x"), 1<<20)) {
					t.Fatalf("large download truncated/corrupted: %v", err)
				}
			}
			release <- struct{}{}
			if tail, err := io.ReadAll(resp.Body); err != nil || len(tail) != 0 {
				t.Fatalf("stream completion: tail=%d err=%v", len(tail), err)
			}
		})
	}
}

func TestHostErrorsNeverFallBack(t *testing.T) {
	h := newHarness(t, Options{Timeout: 40 * time.Millisecond})
	h.bindLocal()
	slow := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	h.bind(hostA, slow.URL, tokenA)
	h.checkFault(prefix+"/"+hostA+"/slow", 504, "host_timeout", hostA)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := ln.Addr().String()
	ln.Close()
	h.bind(hostB, "http://"+address, tokenB)
	h.checkFault(prefix+"/"+hostB+"/projects", 502, "host_unreachable", hostB)
	if out := h.command(message{Op: "offline", HostID: hostB}); !out.OK {
		t.Fatal(out.Message)
	}
	h.checkFault(prefix+"/"+hostB+"/projects", 503, "host_offline", hostB)
	if out := h.command(message{Op: "unregister", HostID: hostB}); !out.OK {
		t.Fatal(out.Message)
	}
	h.checkFault(prefix+"/"+hostB+"/projects", 404, "host_unknown", hostB)
	if h.local.Load() != 0 {
		t.Fatal("host failure executed local handler")
	}
}

func TestOneDeadlineCoversDialAndResponseHeaders(t *testing.T) {
	h := newHarness(t, Options{Timeout: 100 * time.Millisecond})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(60 * time.Millisecond):
			io.WriteString(w, "late headers")
		case <-r.Context().Done():
		}
	})
	h.bind(hostA, a.URL, tokenA)
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	dial := rt.transport.DialContext
	// Simulate a slow Tunnel dial without using external addresses. Each
	// individual stage fits 100 ms; their combined duration exceeds it.
	rt.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		select {
		case <-time.After(60 * time.Millisecond):
			return dial(ctx, network, address)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	h.checkFault(prefix+"/"+hostA+"/projects", 504, "host_timeout", hostA)
}

func TestStreamOutlivesHeaderDeadline(t *testing.T) {
	h := newHarness(t, Options{Timeout: 50 * time.Millisecond})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: before\n\n")
		http.NewResponseController(w).Flush()
		select {
		case <-time.After(100 * time.Millisecond):
			io.WriteString(w, "data: after\n\n")
		case <-r.Context().Done():
		}
	})
	h.bind(hostA, a.URL, tokenA)
	r, body := h.request("GET", prefix+"/"+hostA+"/events", nil)
	if r.StatusCode != 200 || string(body) != "data: before\n\ndata: after\n\n" {
		t.Fatalf("header deadline interrupted established stream: %d %q", r.StatusCode, body)
	}
}

func TestDisconnectRevokesStreamsAndOldPort(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	streamGone := make(chan struct{})
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/io") {
			echoSocket(w, r)
			return
		}
		if r.URL.Path == "/api/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: ready\n\n")
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
			close(streamGone)
		}
	})
	h.bind(hostA, a.URL, tokenA)
	c := h.terminal(hostA)
	if err := c.Write(h.ctx, websocket.MessageBinary, []byte("ready")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Read(h.ctx); err != nil {
		t.Fatal(err)
	}
	r, _ := http.NewRequestWithContext(h.ctx, "GET", h.srv.URL+prefix+"/"+hostA+"/events", nil)
	r.Header.Set("Authorization", "Bearer "+mainToken)
	resp, err := h.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: ready\n" {
		t.Fatalf("stream start: %q %v", line, err)
	}
	h.native.CloseNow()
	deadline := time.Now().Add(2 * time.Second)
	for {
		r, body := h.request("GET", prefix+"/"+hostA+"/projects", nil)
		if r.StatusCode == 404 && bytes.Contains(body, []byte(`"code":"host_unknown"`)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("route survived registration disconnect: %d %s", r.StatusCode, body)
		}
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(h.ctx, time.Second)
	defer cancel()
	if _, _, err := c.Read(ctx); err == nil || ctx.Err() != nil {
		t.Fatal("proxied WebSocket survived native disconnect")
	}
	streamResult := make(chan error, 1)
	go func() { _, err := io.ReadAll(reader); streamResult <- err }()
	select {
	case err := <-streamResult:
		if err == nil {
			t.Fatal("SSE stream ended as success after native disconnect")
		}
	case <-ctx.Done():
		t.Fatal("SSE stream survived native disconnect")
	}
	select {
	case <-streamGone:
	case <-ctx.Done():
		t.Fatal("upstream stream was not canceled")
	}
	address := a.Listener.Addr().String()
	a.Close()
	ln, err := net.Listen("tcp4", address)
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int64
	oldPort := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })}
	go oldPort.Serve(ln)
	t.Cleanup(func() { oldPort.Close() })
	for i := 0; i < 4; i++ {
		h.checkFault(prefix+"/"+hostA+"/projects", 404, "host_unknown", hostA)
	}
	if hits.Load() != 0 || h.local.Load() != 0 {
		t.Fatalf("old endpoint/local received revoked request: old=%d local=%d", hits.Load(), h.local.Load())
	}
}

func TestNativeSessionOwnership(t *testing.T) {
	h := newHarness(t, Options{})
	h.connect()
	if out := h.command(message{Op: "register", HostID: hostA, Name: "remote first", Kind: "remote", Endpoint: "127.0.0.1:1234", Bearer: tokenA}); out.OK {
		t.Fatal("remote registration preceded local host declaration")
	}
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "A") })
	b := upstream(t, tokenB, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "B") })
	h.bind(hostA, a.URL, tokenA)
	first := h.native
	second, _, err := h.dial(prefix+"/register", http.Header{"Authorization": {"Bearer " + mainToken}, "Origin": {h.srv.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer second.CloseNow()
	h.native = second
	if out := h.command(message{Op: "unregister", HostID: hostA}); out.OK {
		t.Fatal("one native session revoked another session's host")
	}
	if out := h.command(message{Op: "register", HostID: hostA, Name: "stolen", Kind: "remote", Endpoint: strings.TrimPrefix(b.URL, "http://"), Bearer: tokenB}); out.OK {
		t.Fatal("one native session replaced another session's host")
	}
	h.bind(hostB, b.URL, tokenB)
	second.CloseNow()
	deadline := time.Now().Add(time.Second)
	for {
		r, _ := h.request("GET", prefix+"/"+hostB+"/projects", nil)
		if r.StatusCode == 404 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closed native session retained its host")
		}
		time.Sleep(time.Millisecond)
	}
	r, body := h.request("GET", prefix+"/"+hostA+"/projects", nil)
	if r.StatusCode != 200 || string(body) != "A" {
		t.Fatal("closing one native session revoked another session's host")
	}
	h.native = first
}

func TestConcurrentRoutingAndReplacement(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "A") })
	b := upstream(t, tokenB, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "B") })
	h.bind(hostA, a.URL, tokenA)
	var wg sync.WaitGroup
	errors := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				r, _ := http.NewRequestWithContext(h.ctx, "GET", h.srv.URL+prefix+"/"+hostA+"/projects", nil)
				r.Header.Set("Authorization", "Bearer "+mainToken)
				resp, err := h.client.Do(r)
				if err != nil {
					errors <- err
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	for i := 0; i < 5; i++ {
		h.bind(hostA, b.URL, tokenB)
		h.bind(hostA, a.URL, tokenA)
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		t.Error(err)
	}
	h.bind(hostA, b.URL, tokenB)
	resp, body := h.request("GET", prefix+"/"+hostA+"/projects", nil)
	if resp.StatusCode != 200 || string(body) != "B" || h.local.Load() != 0 {
		t.Fatalf("replacement did not select latest host: %d %s", resp.StatusCode, body)
	}
}

func TestRequestIsNotReplayed(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	var hits atomic.Int64
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/prime" {
			io.WriteString(w, "prime a reusable upstream connection")
			return
		}
		hits.Add(1)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			conn.Close() // the write happened; the response was lost
		}
	})
	h.bind(hostA, a.URL, tokenA)
	for _, method := range []string{"POST", "GET", "HEAD", "OPTIONS"} {
		t.Run(method, func(t *testing.T) {
			if r, _ := h.request("GET", prefix+"/"+hostA+"/prime", nil); r.StatusCode != 200 {
				t.Fatal("prime request failed")
			}
			before := hits.Load()
			r, body := h.request(method, prefix+"/"+hostA+"/terminals", http.Header{
				"Authorization": {"Bearer " + mainToken}, "Idempotency-Key": {"still-must-not-replay"},
			})
			if r.StatusCode != 502 || hits.Load() != before+1 {
				t.Fatalf("%s replayed after lost response: status=%d count=%d body=%s", method, r.StatusCode, hits.Load()-before, body)
			}
		})
	}
}

func TestDesktopWebSocketRequiresPageKey(t *testing.T) {
	const host = "127.0.0.1:3430"
	sessions := auth.MemorySessions(mainToken)
	leaf := auth.New(mainToken, sessions).Wrap(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	handler := New(Options{Token: mainToken}).Handler(sessions, leaf)
	cookie, err := sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	upgrade := func(query string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/terminals/t1/io"+query, nil)
		r.Host = host
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Origin", "http://"+host)
		r.AddCookie(&http.Cookie{Name: auth.CookieName(host), Value: cookie})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if w := upgrade(""); w.Code != http.StatusUnauthorized {
		t.Fatalf("plain socket without the page key: %d %s", w.Code, w.Body.String())
	}
	if w := upgrade("?" + auth.PageKeyQuery + "=" + sessions.PageKey(cookie)); w.Code != http.StatusOK {
		t.Fatalf("socket with the page key: %d %s", w.Code, w.Body.String())
	}
}

func TestFaultContractErrorAndNotSent(t *testing.T) {
	h := newHarness(t, Options{Timeout: 40 * time.Millisecond})
	h.bindLocal()

	checkBody := func(name, method, path string, wantStatus int, wantCode string, wantNotSent bool) {
		t.Helper()
		resp, body := h.request(method, path, nil)
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s: status=%d, want %d (body=%s)", name, resp.StatusCode, wantStatus, body)
		}
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("%s: decode body %s: %v", name, body, err)
		}
		if raw["code"] != wantCode {
			t.Fatalf("%s: code=%v, want %q", name, raw["code"], wantCode)
		}
		msg, _ := raw["message"].(string)
		errStr, _ := raw["error"].(string)
		if msg == "" || errStr != msg {
			t.Fatalf("%s: error=%q message=%q, want non-empty identical strings", name, errStr, msg)
		}
		notSentVal, hasNotSent := raw["notSent"]
		if wantNotSent {
			if !hasNotSent || notSentVal != true {
				t.Fatalf("%s: notSent=%v (present=%v), want true (body=%s)", name, notSentVal, hasNotSent, body)
			}
		} else {
			if hasNotSent {
				t.Fatalf("%s: expected notSent omitted on post-dial error, got %v (body=%s)", name, notSentVal, body)
			}
		}
	}

	// Strictly pre-dial local rejections must emit error, message, and notSent: true.
	checkBody("host_missing", http.MethodPost, prefix+"/", 400, "host_missing", true)
	checkBody("host_path_invalid", http.MethodPost, prefix+"/"+hostA+"/hosts", 400, "host_path_invalid", true)
	checkBody("host_unknown", http.MethodPost, prefix+"/"+hostA+"/projects", 404, "host_unknown", true)

	// Offline host pre-dial rejection.
	slow := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	h.bind(hostA, slow.URL, tokenA)
	if out := h.command(message{Op: "offline", HostID: hostA}); !out.OK {
		t.Fatal(out.Message)
	}
	checkBody("host_offline_predial", http.MethodPost, prefix+"/"+hostA+"/projects", 503, "host_offline", true)

	// Post-dial proxy errors must emit error alongside message, and must NOT set notSent.
	h.bind(hostA, slow.URL, tokenA)
	checkBody("host_timeout_postdial", http.MethodGet, prefix+"/"+hostA+"/slow", 504, "host_timeout", false)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := ln.Addr().String()
	ln.Close()
	h.bind(hostA, "http://"+deadAddr, tokenA)
	checkBody("host_unreachable_postdial", http.MethodPost, prefix+"/"+hostA+"/projects", 502, "host_unreachable", false)

	// Mid-flight host offline after upstream received request must NOT set notSent.
	entered := make(chan struct{})
	release := make(chan struct{})
	inflight := upstream(t, tokenB, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	})
	defer close(release)
	h.bind(hostB, inflight.URL, tokenB)
	done := make(chan struct {
		status int
		body   []byte
	}, 1)
	go func() {
		resp, body := h.request(http.MethodPost, prefix+"/"+hostB+"/projects", nil)
		done <- struct {
			status int
			body   []byte
		}{resp.StatusCode, body}
	}()
	<-entered
	if out := h.command(message{Op: "offline", HostID: hostB}); !out.OK {
		t.Fatal(out.Message)
	}
	res := <-done
	if res.status != 503 {
		t.Fatalf("inflight offline: status=%d body=%s", res.status, res.body)
	}
	var raw map[string]any
	if err := json.Unmarshal(res.body, &raw); err != nil {
		t.Fatalf("inflight offline decode: %v", err)
	}
	if raw["code"] != "host_offline" || raw["error"] != raw["message"] || raw["error"] == "" {
		t.Fatalf("inflight offline body=%s", res.body)
	}
	if _, hasNotSent := raw["notSent"]; hasNotSent {
		t.Fatalf("inflight offline must omit notSent, got body=%s", res.body)
	}

	// Direct pre-dial proxy call on already-closed route must set notSent: true.
	h.d.mu.Lock()
	closedRoute := h.d.hosts[hostB]
	h.d.mu.Unlock()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/projects", nil)
	closedRoute.proxy(rec, req)
	var direct map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &direct); err != nil {
		t.Fatalf("direct closed route decode: %v", err)
	}
	if rec.Code != 503 || direct["notSent"] != true || direct["error"] != direct["message"] || direct["error"] == "" {
		t.Fatalf("direct closed route: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestHostRoutesRequirePageOrMediaKeyAndStripMediaKey(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()

	type seen struct {
		path   string
		query  string
		header http.Header
	}
	remoteSeen := make(chan seen, 16)
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		remoteSeen <- seen{path: r.URL.Path, query: r.URL.RawQuery, header: r.Header.Clone()}
		if r.URL.Path == "/api/review/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(": ok\n\n"))
			return
		}
		writeJSON(w, 200, map[string]string{"owner": "remote", "path": r.URL.Path, "query": r.URL.RawQuery})
	})
	h.bind(hostA, a.URL, tokenA)

	id, err := h.sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	cookie := auth.CookieName(strings.TrimPrefix(h.srv.URL, "http://")) + "=" + id
	pageKey := h.sessions.PageKey(id)
	mediaKey := h.sessions.MediaKey(id)

	// Browser fetches media key via POST /api/auth/media-key through desktop guard.
	r, body := h.request(http.MethodPost, auth.MediaKeyPath, http.Header{
		"Cookie":           {cookie},
		"Sec-Fetch-Site":   {"same-origin"},
		"Origin":           {h.srv.URL},
		auth.PageKeyHeader: {pageKey},
	})
	if r.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != `{"key":"`+mediaKey+`"}` {
		t.Fatalf("POST %s: status=%d body=%s", auth.MediaKeyPath, r.StatusCode, body)
	}

	// Host directory itself requires PageKey (never cookie-only or MediaKey).
	for name, hdr := range map[string]http.Header{
		"cookie only": {"Cookie": {cookie}, "Sec-Fetch-Site": {"same-origin"}},
		"media key":   {"Cookie": {cookie}, "Sec-Fetch-Site": {"same-origin"}},
	} {
		target := prefix
		if name == "media key" {
			target += "?" + auth.MediaKeyQuery + "=" + mediaKey
		}
		if resp, _ := h.request(http.MethodGet, target, hdr); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("GET %s (%s): status=%d, want 401", target, name, resp.StatusCode)
		}
	}
	if resp, _ := h.request(http.MethodGet, prefix, http.Header{
		"Cookie":           {cookie},
		"Sec-Fetch-Site":   {"same-origin"},
		auth.PageKeyHeader: {pageKey},
	}); resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s with page key: status=%d, want 200", prefix, resp.StatusCode)
	}

	for _, tc := range []struct {
		name   string
		hostID string
		remote bool
	}{
		{"local", localID, false},
		{"remote", hostA, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseHdr := func() http.Header {
				return http.Header{"Cookie": {cookie}, "Sec-Fetch-Site": {"same-origin"}}
			}
			// Cookie-only GETs on /api/hosts/<id>/* are refused.
			for _, leaf := range []string{"projects", "image?path=pic.png"} {
				if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/"+leaf, baseHdr()); resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("cookie-only %s: status=%d, want 401", leaf, resp.StatusCode)
				}
			}
			// MediaKey is rejected on non-media APIs, and PageKey is rejected in ?mk=.
			if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/projects?"+auth.MediaKeyQuery+"="+mediaKey, baseHdr()); resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("projects with ?mk=: status=%d, want 401", resp.StatusCode)
			}
			if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/image?"+auth.MediaKeyQuery+"="+pageKey, baseHdr()); resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("image with PageKey in ?mk=: status=%d, want 401", resp.StatusCode)
			}

			// PageKey header authenticates both local (outer+inner guard) and remote (stripped on proxy).
			hdr := baseHdr()
			hdr.Set(auth.PageKeyHeader, pageKey)
			if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/projects?keep=1", hdr); resp.StatusCode != http.StatusOK {
				t.Fatalf("projects with page key: status=%d, want 200", resp.StatusCode)
			}
			if tc.remote {
				got := <-remoteSeen
				if got.path != "/api/projects" || got.query != "keep=1" || got.header.Get(auth.PageKeyHeader) != "" || got.header.Get("Cookie") != "" {
					t.Fatalf("remote projects leaked credentials: %+v", got)
				}
			}

			// MediaKey authenticates narrow subresources; remote proxy strips ?mk= before forwarding.
			if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/image?path=pic.png&"+auth.MediaKeyQuery+"="+mediaKey, baseHdr()); resp.StatusCode != http.StatusOK {
				t.Fatalf("image with media key: status=%d, want 200", resp.StatusCode)
			}
			if tc.remote {
				got := <-remoteSeen
				if got.path != "/api/image" || got.query != "path=pic.png" || strings.Contains(got.query, mediaKey) || strings.Contains(got.query, auth.MediaKeyQuery+"=") {
					t.Fatalf("remote image leaked media key: %+v", got)
				}
			}

			// SSE endpoint under /api/hosts/<id>/* requires Accept: text/event-stream for ?mk=.
			if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/review/events?"+auth.MediaKeyQuery+"="+mediaKey, baseHdr()); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("SSE without Accept header: status=%d, want 401", resp.StatusCode)
			}
			sseHdr := baseHdr()
			sseHdr.Set("Accept", "text/event-stream")
			if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/review/events?ws=w1&"+auth.MediaKeyQuery+"="+mediaKey, sseHdr); resp.StatusCode != http.StatusOK {
				t.Fatalf("SSE with Accept + media key: status=%d, want 200", resp.StatusCode)
			}
			if tc.remote {
				got := <-remoteSeen
				if got.path != "/api/review/events" || got.query != "ws=w1" || strings.Contains(got.query, mediaKey) {
					t.Fatalf("remote SSE leaked media key: %+v", got)
				}
			}
		})
	}
}

func TestDesktopAllowMediaSSECustomExtensionRoutes(t *testing.T) {
	h := newHarness(t, Options{MediaSSE: []string{"/api/demo/purge/events", "/api/ext/sample/events"}})
	h.bindLocal()

	type seen struct {
		path  string
		query string
	}
	remoteSeen := make(chan seen, 16)
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		remoteSeen <- seen{path: r.URL.Path, query: r.URL.RawQuery}
		if (r.URL.Path == "/api/demo/purge/events" || r.URL.Path == "/api/ext/sample/events") && r.URL.Query().Get("bad_ct") != "1" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(": ok\n\n"))
			return
		}
		writeJSON(w, 200, map[string]string{"owner": "remote", "secret": "json-body", "path": r.URL.Path})
	})
	h.bind(hostA, a.URL, tokenA)

	id, err := h.sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	cookie := auth.CookieName(strings.TrimPrefix(h.srv.URL, "http://")) + "=" + id
	mediaKey := h.sessions.MediaKey(id)
	sseHdr := func() http.Header {
		return http.Header{
			"Cookie":         {cookie},
			"Sec-Fetch-Site": {"same-origin"},
			"Accept":         {"text/event-stream"},
		}
	}
	plainHdr := func() http.Header {
		return http.Header{
			"Cookie":         {cookie},
			"Sec-Fetch-Site": {"same-origin"},
		}
	}

	// Direct leaf custom SSE path works only with Accept: text/event-stream; sibling JSON returns 401.
	if resp, body := h.request(http.MethodGet, "/api/demo/purge/events?"+auth.MediaKeyQuery+"="+mediaKey, sseHdr()); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), ": ok") {
		t.Fatalf("direct custom SSE with ?mk=: status=%d body=%s", resp.StatusCode, body)
	}
	if resp, _ := h.request(http.MethodGet, "/api/demo/purge/events?"+auth.MediaKeyQuery+"="+mediaKey, plainHdr()); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("direct custom SSE without Accept: status=%d, want 401", resp.StatusCode)
	}
	for _, blocked := range []string{"/api/demo/status", "/api/ext/mr/badge", "/api/ext/sample/status"} {
		if resp, _ := h.request(http.MethodGet, blocked+"?"+auth.MediaKeyQuery+"="+mediaKey, sseHdr()); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("direct %s with ?mk=+Accept SSE: status=%d, want 401", blocked, resp.StatusCode)
		}
	}

	for _, tc := range []struct {
		name   string
		hostID string
		remote bool
	}{
		{"local", localID, false},
		{"remote", hostA, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, leafPath := range []string{"demo/purge/events", "ext/sample/events"} {
				if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/"+leafPath+"?"+auth.MediaKeyQuery+"="+mediaKey, plainHdr()); resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("%s without Accept: status=%d, want 401", leafPath, resp.StatusCode)
				}
				if resp, body := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/"+leafPath+"?k=1&"+auth.MediaKeyQuery+"="+mediaKey, sseHdr()); resp.StatusCode != http.StatusOK || !strings.Contains(string(body), ": ok") {
					t.Fatalf("%s with ?mk=+Accept SSE: status=%d body=%s", leafPath, resp.StatusCode, body)
				}
				if tc.remote {
					got := <-remoteSeen
					if got.path != "/api/"+leafPath || got.query != "k=1" || strings.Contains(got.query, mediaKey) {
						t.Fatalf("remote %s leaked mk: %+v", leafPath, got)
					}
				}
			}

			// Sibling JSON endpoints under the custom prefix and /api/ext/* remain 401 under ?mk=.
			for _, blocked := range []string{"demo/status", "ext/mr/badge", "ext/sample/status"} {
				if resp, _ := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/"+blocked+"?"+auth.MediaKeyQuery+"="+mediaKey, sseHdr()); resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("blocked %s with ?mk=+Accept SSE: status=%d, want 401", blocked, resp.StatusCode)
				}
			}

			// Defense-in-depth: a non-SSE JSON 200 response on an allowlisted SSE path is rejected with 403.
			resp, body := h.request(http.MethodGet, prefix+"/"+tc.hostID+"/demo/purge/events?bad_ct=1&"+auth.MediaKeyQuery+"="+mediaKey, sseHdr())
			if tc.remote {
				<-remoteSeen
			}
			if resp.StatusCode != http.StatusForbidden || strings.Contains(string(body), "json-body") || strings.Contains(string(body), `"owner"`) {
				t.Fatalf("non-SSE response on SSE path under ?mk=: status=%d body=%s, want 403 without JSON body", resp.StatusCode, body)
			}
		})
	}
}

func TestRuntimeArgoSlowResponseProxyTimeout(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		want           bool
	}{
		{http.MethodGet, "/api/runtime/argo", true},
		{http.MethodGet, "/api/runtime/argo?check=1", true},
		{http.MethodPost, "/api/runtime/argo/update", true},
		{http.MethodGet, "/api/sessions", true},
		{http.MethodGet, "/api/sessions/abc/export", true},
		{http.MethodGet, "/api/sessions/vault?body=1&q=x", true},
		{http.MethodGet, "/api/sessions/sources", true},
		{http.MethodGet, "/api/sessions/trash", true},
		{http.MethodGet, "/api/sessions/abc/details", true},
		{http.MethodGet, "/api/sessions/abc/transcript", true},
		{http.MethodGet, "/api/sessions/search?q=x", true},
		{http.MethodGet, "/api/sessions2", false},
		{http.MethodGet, "/api/repositories/scan", true},
		{http.MethodGet, "/api/usage/summary", true},
		{http.MethodGet, "/api/usage/upstream", true},
		{http.MethodGet, "/api/upstream/gate", true},
		{http.MethodGet, "/api/files/search?q=x", true},
		{http.MethodGet, "/api/files/text?path=/a", false},
		{http.MethodGet, "/api/restore/ended", true},
		{http.MethodGet, "/api/stats", true},
		{http.MethodGet, "/api/storage", true},
		{http.MethodGet, "/api/device-tools", true},
		{http.MethodGet, "/api/device-tools?check=1", true},
		{http.MethodGet, "/api/model-tiers", true},
		{http.MethodGet, "/api/model-tiers?default=1", true},
		{http.MethodGet, "/api/doctor/cli-env", false},
		{http.MethodGet, "/api/health", false},
	} {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		if got := slowResponse(req); got != tc.want {
			t.Errorf("slowResponse(%s %s) = %v, want %v", tc.method, tc.target, got, tc.want)
		}
	}

	h := newHarness(t, Options{Timeout: 60 * time.Millisecond})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(140 * time.Millisecond):
			writeJSON(w, http.StatusOK, map[string]any{
				"path":    r.URL.Path,
				"check":   r.URL.Query().Get("check"),
				"checked": true,
			})
		case <-r.Context().Done():
		}
	})
	h.bind(hostA, a.URL, tokenA)

	// Fast routes still hit the 60ms proxy header timeout.
	h.checkFault(prefix+"/"+hostA+"/health", 504, "host_timeout", hostA)
	h.checkFault(prefix+"/"+hostA+"/files/text?path=/a", 504, "host_timeout", hostA)
	h.checkFault(prefix+"/"+hostA+"/doctor/cli-env", 504, "host_timeout", hostA)

	// Slow proxied routes outlive Options.Timeout after GotConn.
	for _, tc := range []struct {
		target   string
		wantPath string
	}{
		{"/runtime/argo?check=1", "/api/runtime/argo"},
		{"/sessions/abc/export", "/api/sessions/abc/export"},
		{"/sessions/vault?body=1&q=x", "/api/sessions/vault"},
		{"/sessions/sources", "/api/sessions/sources"},
		{"/repositories/scan", "/api/repositories/scan"},
		{"/usage/summary", "/api/usage/summary"},
		{"/usage/upstream", "/api/usage/upstream"},
		{"/upstream/gate", "/api/upstream/gate"},
		{"/files/search?q=x", "/api/files/search"},
		{"/restore/ended", "/api/restore/ended"},
		{"/stats", "/api/stats"},
		{"/storage", "/api/storage"},
		{"/device-tools?check=1", "/api/device-tools"},
		{"/model-tiers", "/api/model-tiers"},
	} {
		resp, body := h.request(http.MethodGet, prefix+"/"+hostA+tc.target, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /api/hosts/%s%s = %d %s, want 200", hostA, tc.target, resp.StatusCode, body)
		}
		var got struct {
			Path    string `json:"path"`
			Checked bool   `json:"checked"`
		}
		if err := json.Unmarshal(body, &got); err != nil || got.Path != tc.wantPath || !got.Checked {
			t.Fatalf("GET %s unexpected proxied body: %s (err=%v)", tc.target, body, err)
		}
	}
}

func TestHostsDoesNotHoldRouterMutexAcrossCapabilitiesRPC(t *testing.T) {
	// Verify nil/empty Capabilities still serializes as JSON [] (never null).
	dEmpty := New(Options{Token: mainToken, Capabilities: func() []string { return nil }})
	defer dEmpty.Close()
	if raw, err := json.Marshal(dEmpty.Hosts()); err != nil || !bytes.Contains(raw, []byte(`"capabilities":[]`)) {
		t.Fatalf("nil capabilities JSON = %s (err=%v), want empty array []", raw, err)
	}

	for _, tc := range []struct {
		name      string
		bindLocal bool
	}{
		{"unregistered self local host", false},
		{"registered local host", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered := make(chan struct{}, 1)
			release := make(chan struct{})
			var released sync.Once
			defer released.Do(func() { close(release) })

			h := newHarness(t, Options{
				Capabilities: func() []string {
					select {
					case entered <- struct{}{}:
					default:
					}
					<-release
					return []string{"serve.local", "ext.slow"}
				},
			})

			a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusOK, map[string]string{"owner": "A", "path": r.URL.Path})
			})
			b := upstream(t, tokenB, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusOK, map[string]string{"owner": "B", "path": r.URL.Path})
			})

			if tc.bindLocal {
				h.bindLocal()
				h.bind(hostA, a.URL, tokenA)
			} else {
				h.connect()
			}

			type hostsResp struct {
				status int
				body   []byte
				err    error
			}
			hostsDone := make(chan hostsResp, 1)
			go func() {
				req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.srv.URL+prefix, nil)
				if err != nil {
					hostsDone <- hostsResp{err: err}
					return
				}
				req.Header.Set("Authorization", "Bearer "+mainToken)
				resp, err := h.client.Do(req)
				if err != nil {
					hostsDone <- hostsResp{err: err}
					return
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				hostsDone <- hostsResp{status: resp.StatusCode, body: body, err: err}
			}()

			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				t.Fatal("GET /api/hosts did not invoke Options.Capabilities")
			}

			// While GET /api/hosts is blocked inside Options.Capabilities, dispatch() and apply() must not stall.
			sendCmd := func(m message) error {
				raw, err := json.Marshal(m)
				if err != nil {
					return err
				}
				if err := h.native.Write(h.ctx, websocket.MessageText, raw); err != nil {
					return err
				}
				_, rb, err := h.native.Read(h.ctx)
				if err != nil {
					return err
				}
				var out reply
				if err := json.Unmarshal(rb, &out); err != nil {
					return err
				}
				if !out.OK {
					return context.DeadlineExceeded
				}
				return nil
			}
			opDone := make(chan error, 1)
			go func() {
				if tc.bindLocal {
					req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.srv.URL+prefix+"/"+hostA+"/projects", nil)
					if err != nil {
						opDone <- err
						return
					}
					req.Header.Set("Authorization", "Bearer "+mainToken)
					resp, err := h.client.Do(req)
					if err != nil {
						opDone <- err
						return
					}
					body, _ := io.ReadAll(resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte(`"owner":"A"`)) {
						opDone <- context.DeadlineExceeded
						return
					}
					if err := sendCmd(message{
						Op: "register", HostID: hostB, Kind: "remote", Name: "远程 B",
						Endpoint: strings.TrimPrefix(b.URL, "http://"), Bearer: tokenB,
					}); err != nil {
						opDone <- err
						return
					}
				} else {
					// Unregistered self: local registration via apply() and dispatch() lookup must both proceed immediately.
					if err := sendCmd(message{
						Op: "register", HostID: localID, Kind: "local", Name: "本地",
						Endpoint: strings.TrimPrefix(h.srv.URL, "http://"), Bearer: mainToken,
					}); err != nil {
						opDone <- err
						return
					}
					req, err := http.NewRequestWithContext(h.ctx, http.MethodGet, h.srv.URL+prefix+"/"+localID+"/projects", nil)
					if err != nil {
						opDone <- err
						return
					}
					req.Header.Set("Authorization", "Bearer "+mainToken)
					resp, err := h.client.Do(req)
					if err != nil {
						opDone <- err
						return
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					if resp.StatusCode != http.StatusOK {
						opDone <- context.DeadlineExceeded
						return
					}
				}
				opDone <- nil
			}()

			select {
			case err := <-opDone:
				if err != nil {
					t.Fatalf("concurrent dispatch/apply failed while Capabilities blocked: %v", err)
				}
			case <-time.After(1 * time.Second):
				t.Fatal("dispatch/apply stalled on Router.mu while Options.Capabilities was blocked")
			}

			released.Do(func() { close(release) })
			got := <-hostsDone
			if got.err != nil || got.status != http.StatusOK {
				t.Fatalf("GET /api/hosts failed: status=%d err=%v body=%s", got.status, got.err, got.body)
			}
			var hosts []Host
			if err := json.Unmarshal(got.body, &hosts); err != nil {
				t.Fatalf("decode hosts: %v (%s)", err, got.body)
			}
			foundLocal := false
			for _, host := range hosts {
				if host.Kind == "local" {
					foundLocal = true
					if !slices.Equal(host.Capabilities, []string{"serve.local", "ext.slow"}) {
						t.Fatalf("local host capabilities = %v, want [serve.local ext.slow]", host.Capabilities)
					}
				}
			}
			if !foundLocal {
				t.Fatalf("missing local host in response: %+v", hosts)
			}
		})
	}
}

func TestLocalHostWebSocketRevokeDoesNotDeadlock(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{"direct local websocket", "/api/terminals/t1/io"},
		{"desktop routed local host websocket", prefix + "/" + localID + "/terminals/t1/io"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := New(Options{Token: mainToken})
			sessions := auth.MemorySessions(mainToken)
			leaf := auth.New(mainToken, sessions).Wrap(http.HandlerFunc(echoSocket))
			srv := httptest.NewServer(d.Handler(sessions, leaf))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 3 * time.Second}
			t.Cleanup(func() {
				d.Close()
				srv.Close()
				client.CloseIdleConnections()
				cancel()
			})

			// Register local host through the native registration socket (exact argo serve --local topology).
			native, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+prefix+"/register", &websocket.DialOptions{
				HTTPHeader: http.Header{"Authorization": {"Bearer " + mainToken}, "Origin": {srv.URL}},
				HTTPClient: client,
			})
			if err != nil {
				t.Fatalf("dial register: %v", err)
			}
			t.Cleanup(func() { native.CloseNow() })
			regMsg, err := json.Marshal(message{
				Op:       "register",
				HostID:   localID,
				Name:     "本地",
				Kind:     "local",
				Endpoint: strings.TrimPrefix(srv.URL, "http://"),
				Bearer:   mainToken,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := native.Write(ctx, websocket.MessageText, regMsg); err != nil {
				t.Fatal(err)
			}
			_, replyBytes, err := native.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var out reply
			if err := json.Unmarshal(replyBytes, &out); err != nil || !out.OK {
				t.Fatalf("register local failed: %+v err=%v", out, err)
			}

			// Open a browser-session WebSocket through outer desktop Guard -> streamWriter -> inner leaf Guard.
			id, err := sessions.Issue()
			if err != nil {
				t.Fatal(err)
			}
			host := strings.TrimPrefix(srv.URL, "http://")
			wsURL := "ws://" + host + tc.path + "?" + auth.PageKeyQuery + "=" + sessions.PageKey(id)
			c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
				HTTPHeader: http.Header{
					"Origin": {srv.URL},
					"Cookie": {auth.CookieName(host) + "=" + id},
				},
				HTTPClient: client,
			})
			if err != nil {
				t.Fatalf("dial %s: %v", tc.path, err)
			}
			defer c.CloseNow()

			if err := c.Write(ctx, websocket.MessageText, []byte("hello")); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, got, err := c.Read(ctx); err != nil || string(got) != "hello" {
				t.Fatalf("echo: %q err=%v", got, err)
			}

			// RevokeAll must complete promptly without self-deadlocking on Sessions.mu and close the socket.
			done := make(chan error, 1)
			go func() {
				done <- sessions.RevokeAll()
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("RevokeAll: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("RevokeAll deadlocked with open local-host browser WebSocket")
			}

			readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
			defer readCancel()
			if _, _, err := c.Read(readCtx); err == nil || readCtx.Err() != nil {
				t.Fatalf("revoked local-host WebSocket stayed open: err=%v ctxErr=%v", err, readCtx.Err())
			}
		})
	}
}

type nonFlushingWriter struct {
	header http.Header
	code   int
}

func (w *nonFlushingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *nonFlushingWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *nonFlushingWriter) WriteHeader(status int)      { w.code = status }

func TestLocalHostStreamWriterImplementsFlusherForSSE(t *testing.T) {
	// Compile-time interface check + direct unit verification for flushing and non-flushing bases.
	var _ http.Flusher = (*streamWriter)(nil)
	rec := httptest.NewRecorder()
	sw := &streamWriter{ResponseWriter: rec}
	sw.Flush()
	if !rec.Flushed {
		t.Fatal("streamWriter.Flush() did not flush underlying ResponseWriter")
	}
	(&streamWriter{ResponseWriter: &nonFlushingWriter{}}).Flush() // must not panic when underlying writer lacks Flusher

	// End-to-end local-host SSE endpoint asserting w.(http.Flusher) directly across auth modes.
	d := New(Options{Token: mainToken})
	sessions := auth.MemorySessions(mainToken)
	release := make(chan struct{})
	leaf := auth.New(mainToken, sessions).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: one\n\n")
		flusher.Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: two\n\n")
		flusher.Flush()
	}))
	srv := httptest.NewServer(d.Handler(sessions, leaf))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 3 * time.Second}
	t.Cleanup(func() {
		d.Close()
		srv.Close()
		client.CloseIdleConnections()
		cancel()
	})

	native, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+prefix+"/register", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + mainToken}, "Origin": {srv.URL}},
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("dial register: %v", err)
	}
	t.Cleanup(func() { native.CloseNow() })
	regMsg, _ := json.Marshal(message{
		Op: "register", HostID: localID, Name: "本地", Kind: "local",
		Endpoint: strings.TrimPrefix(srv.URL, "http://"), Bearer: mainToken,
	})
	if err := native.Write(ctx, websocket.MessageText, regMsg); err != nil {
		t.Fatal(err)
	}
	if _, _, err := native.Read(ctx); err != nil {
		t.Fatal(err)
	}

	id, err := sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	cookie := auth.CookieName(strings.TrimPrefix(srv.URL, "http://")) + "=" + id
	pageKey := sessions.PageKey(id)
	mediaKey := sessions.MediaKey(id)

	cases := []struct {
		name   string
		target string
		header http.Header
	}{
		{
			name:   "bearer",
			target: prefix + "/" + localID + "/review/events",
			header: http.Header{"Authorization": {"Bearer " + mainToken}},
		},
		{
			name:   "session page key",
			target: prefix + "/" + localID + "/review/events",
			header: http.Header{
				"Cookie":           {cookie},
				"Sec-Fetch-Site":   {"same-origin"},
				auth.PageKeyHeader: {pageKey},
			},
		},
		{
			name:   "session media key",
			target: prefix + "/" + localID + "/review/events?" + auth.MediaKeyQuery + "=" + mediaKey,
			header: http.Header{
				"Cookie":         {cookie},
				"Sec-Fetch-Site": {"same-origin"},
				"Accept":         {"text/event-stream"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+tc.target, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header = tc.header.Clone()
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("GET %s: %v", tc.target, err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status=%d ct=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Type"), body)
			}
			first := make([]byte, len("data: one\n\n"))
			if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != "data: one\n\n" {
				t.Fatalf("first SSE event not flushed before handler completion: %q err=%v", first, err)
			}
			release <- struct{}{}
			second := make([]byte, len("data: two\n\n"))
			if _, err := io.ReadFull(resp.Body, second); err != nil || string(second) != "data: two\n\n" {
				t.Fatalf("second SSE event: %q err=%v", second, err)
			}
		})
	}
}

func TestNeedsRemoteBrowserSessionAllowlist(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		want           bool
	}{
		{http.MethodPost, "/api/browser/grant", true},
		{http.MethodDelete, "/api/browser/grant", true},
		{http.MethodPost, "/api/browser/evidence", true},
		{http.MethodPost, "/api/workspaces/w1/agents/r1/dispatch", true},
		{http.MethodPost, "/api/workspaces/w1/agents/r1/dispatch/e1/link", true},

		{http.MethodGet, "/api/browser/grant", false},
		{http.MethodPut, "/api/browser/grant", false},
		{http.MethodGet, "/api/browser/evidence", false},
		{http.MethodDelete, "/api/browser/evidence", false},
		{http.MethodPost, "/api/browser/grant/extra", false},
		{http.MethodGet, "/api/workspaces/w1/agents/r1/dispatch", false},
		{http.MethodPost, "/api/workspaces/w1/agents/r1/dispatch/", false},
		{http.MethodPost, "/api/workspaces/w1/agents/r1/dispatch/e1/other", false},
		{http.MethodPost, "/api/workspaces/./agents/r1/dispatch", false},
		{http.MethodPost, "/api/workspaces/../agents/r1/dispatch", false},
		{http.MethodPost, "/api/workspaces//agents/r1/dispatch", false},
		{http.MethodPost, "/api/workspaces/w1/agents/r1/dispatch/../link", false},
		{http.MethodPost, "/api/agent-approvals/req1/approve", false},
		{http.MethodPost, "/api/agent-approvals/req1/reject", false},
		{http.MethodPost, "/api/projects", false},
		{http.MethodGet, "/api/projects", false},
	} {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		if got := needsRemoteBrowserSession(req); got != tc.want {
			t.Errorf("needsRemoteBrowserSession(%s %s) = %v, want %v", tc.method, tc.target, got, tc.want)
		}
	}
}

func TestRemoteBrowserSessionGatedRoutes(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()

	type seenReq struct {
		method         string
		path           string
		browserSession bool
		auth           string
		cookie         string
		pageKey        string
		secFetchSite   string
		origin         string
		body           string
	}
	seen := make(chan seenReq, 32)
	remoteSessions := auth.MemorySessions(tokenA)
	remote := httptest.NewServer(auth.New(tokenA, remoteSessions).Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bs := auth.BrowserSession(r)
		reqBody, _ := io.ReadAll(r.Body)
		seen <- seenReq{
			method:         r.Method,
			path:           r.URL.Path,
			browserSession: bs,
			auth:           r.Header.Get("Authorization"),
			cookie:         r.Header.Get("Cookie"),
			pageKey:        r.Header.Get(auth.PageKeyHeader),
			secFetchSite:   r.Header.Get("Sec-Fetch-Site"),
			origin:         r.Header.Get("Origin"),
			body:           string(reqBody),
		}
		switch r.URL.Path {
		case "/api/browser/grant",
			"/api/browser/evidence",
			"/api/workspaces/w1/agents/r1/dispatch",
			"/api/workspaces/w1/agents/r1/dispatch/e1/link",
			"/api/agent-approvals/req1/approve",
			"/api/agent-approvals/req1/reject":
			if !bs {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "browser session required"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"browserSession": bs, "path": r.URL.Path})
		}
	})))
	t.Cleanup(remote.Close)
	h.bind(hostA, remote.URL, tokenA)

	localIDVal, err := h.sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	localCookie := auth.CookieName(strings.TrimPrefix(h.srv.URL, "http://")) + "=" + localIDVal
	localPageKey := h.sessions.PageKey(localIDVal)
	browserHdr := func() http.Header {
		return http.Header{
			"Cookie":           {localCookie},
			auth.PageKeyHeader: {localPageKey},
			"Origin":           {h.srv.URL},
			"Sec-Fetch-Site":   {"same-origin"},
		}
	}

	// 1. All 5 non-approval BrowserSession-gated remote endpoints succeed for
	// a local browser session, preserve POST bodies, reuse one remote session,
	// and never leak local credentials or remote Set-Cookie headers.
	allowlisted := []struct {
		method, leaf, wantPath, payload string
	}{
		{http.MethodPost, "browser/grant", "/api/browser/grant", `{"tab":"t1","run":"r1"}`},
		{http.MethodDelete, "browser/grant?tab=t1&run=r1", "/api/browser/grant", ""},
		{http.MethodPost, "browser/evidence", "/api/browser/evidence", `{"tab":"t1"}`},
		{http.MethodPost, "workspaces/w1/agents/r1/dispatch", "/api/workspaces/w1/agents/r1/dispatch", `{"items":["1"],"confirmed":true}`},
		{http.MethodPost, "workspaces/w1/agents/r1/dispatch/e1/link", "/api/workspaces/w1/agents/r1/dispatch/e1/link", `{"items":["1"]}`},
	}
	var cachedRemoteCookie string
	for _, tc := range allowlisted {
		req, err := http.NewRequestWithContext(h.ctx, tc.method, h.srv.URL+prefix+"/"+hostA+"/"+tc.leaf, strings.NewReader(tc.payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header = browserHdr()
		resp, err := h.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("browser session %s %s: status=%d body=%s", tc.method, tc.leaf, resp.StatusCode, body)
		}
		if len(resp.Header.Values("Set-Cookie")) != 0 {
			t.Fatalf("remote Set-Cookie leaked on %s %s", tc.method, tc.leaf)
		}
		got := <-seen
		if !got.browserSession || got.path != tc.wantPath || got.body != tc.payload || got.auth != "" || got.secFetchSite != "same-origin" || got.origin != remote.URL {
			t.Fatalf("remote did not receive valid browser session on %s %s: %+v", tc.method, tc.leaf, got)
		}
		if strings.Contains(got.cookie, localIDVal) || got.pageKey == localPageKey || got.pageKey == "" {
			t.Fatalf("local credential leaked or remote pageKey missing on %s %s: %+v", tc.method, tc.leaf, got)
		}
		if cachedRemoteCookie == "" {
			cachedRemoteCookie = got.cookie
		} else if got.cookie != cachedRemoteCookie {
			t.Fatalf("remote session not reused across %s %s: got %q, want %q", tc.method, tc.leaf, got.cookie, cachedRemoteCookie)
		}
	}
	if n := remoteSessions.Len(); n != 1 {
		t.Fatalf("remoteSessions.Len() = %d after 5 allowlisted calls, want 1", n)
	}

	// 2. Revoking the remote session recovers automatically on the next request
	// and caches the newly issued remote session.
	if err := remoteSessions.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	resp, body := h.request(http.MethodPost, prefix+"/"+hostA+"/browser/grant", browserHdr())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-revoke browser/grant: status=%d body=%s", resp.StatusCode, body)
	}
	gotAfterRevoke := <-seen
	if !gotAfterRevoke.browserSession || gotAfterRevoke.cookie == "" || gotAfterRevoke.cookie == cachedRemoteCookie {
		t.Fatalf("expected fresh remote session after revocation, got %+v (old=%q)", gotAfterRevoke, cachedRemoteCookie)
	}
	if resp, body := h.request(http.MethodPost, prefix+"/"+hostA+"/browser/evidence", browserHdr()); resp.StatusCode != http.StatusOK {
		t.Fatalf("reuse after revoke: status=%d body=%s", resp.StatusCode, body)
	}
	if gotReuse := <-seen; gotReuse.cookie != gotAfterRevoke.cookie {
		t.Fatalf("new remote session not reused: got %q, want %q", gotReuse.cookie, gotAfterRevoke.cookie)
	}
	if n := remoteSessions.Len(); n != 1 {
		t.Fatalf("remoteSessions.Len() = %d after recovery, want 1", n)
	}

	// 3. Local Bearer callers must never gain remote BrowserSession authority.
	for _, tc := range allowlisted {
		resp, body := h.request(tc.method, prefix+"/"+hostA+"/"+tc.leaf, http.Header{
			"Authorization": {"Bearer " + mainToken},
			"Origin":        {h.srv.URL},
		})
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("bearer %s %s: status=%d body=%s, want 403", tc.method, tc.leaf, resp.StatusCode, body)
		}
		got := <-seen
		if got.browserSession || got.auth != "Bearer "+tokenA || got.cookie != "" || got.pageKey != "" {
			t.Fatalf("bearer caller unexpectedly got browser session on %s %s: %+v", tc.method, tc.leaf, got)
		}
	}

	// 4. /api/agent-approvals/* and ordinary routes continue using Bearer auth
	// even for local browser sessions (approvals keep the native bridge guard).
	for _, leaf := range []string{"agent-approvals/req1/approve", "agent-approvals/req1/reject"} {
		resp, body := h.request(http.MethodPost, prefix+"/"+hostA+"/"+leaf, browserHdr())
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("approval %s via desktop proxy: status=%d body=%s, want 403", leaf, resp.StatusCode, body)
		}
		got := <-seen
		if got.browserSession || got.auth != "Bearer "+tokenA || got.cookie != "" || got.pageKey != "" {
			t.Fatalf("approval %s unexpectedly used browser session: %+v", leaf, got)
		}
	}
	resp, body = h.request(http.MethodPost, prefix+"/"+hostA+"/projects", browserHdr())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("ordinary route projects: status=%d body=%s", resp.StatusCode, body)
	}
	if got := <-seen; got.browserSession || got.auth != "Bearer "+tokenA || got.cookie != "" {
		t.Fatalf("ordinary route used browser session: %+v", got)
	}

	// 5. Closing the route clears the cached remote session cookie.
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	rt.mu.Lock()
	beforeClose := rt.browserCookie
	rt.mu.Unlock()
	if beforeClose == "" {
		t.Fatal("expected cached browserCookie before close")
	}
	if out := h.command(message{Op: "offline", HostID: hostA}); !out.OK {
		t.Fatal(out.Message)
	}
	rt.mu.Lock()
	afterClose := rt.browserCookie
	rt.mu.Unlock()
	if afterClose != "" {
		t.Fatalf("browserCookie survived route close: %q", afterClose)
	}
}

func TestRemoteBrowserSessionHandshakeErrors(t *testing.T) {
	issueLocalBrowserHdr := func(t *testing.T, h *harness) http.Header {
		t.Helper()
		id, err := h.sessions.Issue()
		if err != nil {
			t.Fatal(err)
		}
		return http.Header{
			"Cookie":           {auth.CookieName(strings.TrimPrefix(h.srv.URL, "http://")) + "=" + id},
			auth.PageKeyHeader: {h.sessions.PageKey(id)},
			"Origin":           {h.srv.URL},
			"Sec-Fetch-Site":   {"same-origin"},
		}
	}

	t.Run("remote 401 surfaces host header and notSent", func(t *testing.T) {
		h := newHarness(t, Options{})
		h.bindLocal()
		var leafHits atomic.Int64
		// Remote daemon expects tokenB while router registered tokenA.
		remote := upstream(t, tokenB, func(w http.ResponseWriter, r *http.Request) {
			leafHits.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		h.bind(hostA, remote.URL, tokenA)

		resp, body := h.request(http.MethodPost, prefix+"/"+hostA+"/browser/grant", issueLocalBrowserHdr(t, h))
		if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("X-Loom-Remote-Host") != hostA {
			t.Fatalf("handshake 401: status=%d header=%q body=%s", resp.StatusCode, resp.Header.Get("X-Loom-Remote-Host"), body)
		}
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			t.Fatalf("decode 401 body: %v (%s)", err, body)
		}
		if raw["notSent"] != true || raw["hostID"] != hostA {
			t.Fatalf("handshake 401 fault missing notSent/hostID: %s", body)
		}
		if leafHits.Load() != 0 {
			t.Fatalf("leaf handler executed despite handshake 401: hits=%d", leafHits.Load())
		}
	})

	t.Run("handshake timeout returns 504 notSent", func(t *testing.T) {
		h := newHarness(t, Options{Timeout: 40 * time.Millisecond})
		h.bindLocal()
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-r.Context().Done()
		}))
		t.Cleanup(slow.Close)
		h.bind(hostA, slow.URL, tokenA)

		resp, body := h.request(http.MethodPost, prefix+"/"+hostA+"/browser/grant", issueLocalBrowserHdr(t, h))
		var out fault
		if err := json.Unmarshal(body, &out); err != nil || resp.StatusCode != http.StatusGatewayTimeout || out.Code != "host_timeout" || !out.NotSent {
			t.Fatalf("handshake timeout: status=%d fault=%+v err=%v", resp.StatusCode, out, err)
		}
	})

	t.Run("invalid handshake redirect or cookie rejected pre-send", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			respond func(w http.ResponseWriter, r *http.Request)
		}{
			{
				name: "foreign location",
				respond: func(w http.ResponseWriter, r *http.Request) {
					http.SetCookie(w, &http.Cookie{Name: auth.CookieName(r.Host), Value: tokenA, Path: "/", HttpOnly: true})
					w.Header().Set("Location", "https://evil.example/#loom-key="+tokenB)
					w.WriteHeader(http.StatusSeeOther)
				},
			},
			{
				name: "non-httponly cookie",
				respond: func(w http.ResponseWriter, r *http.Request) {
					http.SetCookie(w, &http.Cookie{Name: auth.CookieName(r.Host), Value: tokenA, Path: "/", HttpOnly: false})
					w.Header().Set("Location", "/#loom-key="+tokenB)
					w.WriteHeader(http.StatusSeeOther)
				},
			},
			{
				name: "missing cookie on fresh handshake",
				respond: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", "/#loom-key="+tokenB)
					w.WriteHeader(http.StatusSeeOther)
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t, Options{})
				h.bindLocal()
				var apiHits atomic.Int64
				bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/" {
						tc.respond(w, r)
						return
					}
					apiHits.Add(1)
					w.WriteHeader(http.StatusOK)
				}))
				t.Cleanup(bad.Close)
				h.bind(hostA, bad.URL, tokenA)

				resp, body := h.request(http.MethodPost, prefix+"/"+hostA+"/browser/grant", issueLocalBrowserHdr(t, h))
				var out fault
				if err := json.Unmarshal(body, &out); err != nil || resp.StatusCode != http.StatusBadGateway || out.Code != "host_unreachable" || !out.NotSent {
					t.Fatalf("bad handshake %s: status=%d fault=%+v err=%v", tc.name, resp.StatusCode, out, err)
				}
				if apiHits.Load() != 0 {
					t.Fatalf("leaf endpoint called after invalid handshake %s", tc.name)
				}
			})
		}
	})
}
