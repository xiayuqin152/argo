package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cws "github.com/coder/websocket"
)

// BG10-01: a local service the browser sent the loom_<port> cookie to replays
// it without a browser: no Sec-Fetch-Site, and an Origin it simply writes.
// The cookie alone must not read, change or open a WebSocket.
func TestRegressBG1001CookieReplayIsRefused(t *testing.T) {
	id := guardSession(t)
	const host = "127.0.0.1:3430"
	replay := func(method, path string, upgrade bool) *http.Request {
		r := httptest.NewRequest(method, path, nil)
		r.Host = host
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Origin", "http://"+host)
		if upgrade {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		}
		return r
	}
	for name, r := range map[string]*http.Request{
		"read":      replay(http.MethodGet, "/api/workspaces", false),
		"write":     replay(http.MethodPost, "/api/terminals/t1/input", false),
		"websocket": replay(http.MethodGet, "/api/terminals/t1/io", true),
	} {
		if w := guarded(r); w.Code != http.StatusUnauthorized {
			t.Errorf("%s replayed with the cookie alone: %d, want 401", name, w.Code)
		}
	}
	// A replay that also forges the browser's Sec-Fetch-Site still lacks
	// the page key for changes and WebSockets.
	for name, r := range map[string]*http.Request{
		"write":     replay(http.MethodPost, "/api/terminals/t1/input", false),
		"websocket": replay(http.MethodGet, "/api/terminals/t1/io", true),
	} {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if w := guarded(r); w.Code != http.StatusUnauthorized {
			t.Errorf("%s with a forged Sec-Fetch-Site: %d, want 401", name, w.Code)
		}
	}
}

// BG10-02: the CLI's revoke and a serve write of the same file are two
// processes. Without a lock, serve read the table, the CLI emptied the
// file, and serve wrote the old table back: every revoked session lived on
// although the CLI had reported them ended.
func TestRegressBG1002RevokeIsNotOverwrittenByAConcurrentWrite(t *testing.T) {
	path := SessionsFile(filepath.Join(t.TempDir(), "token"))
	serve, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	leaked, _ := serve.Issue()
	cli, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	revoked := make(chan error, 1)
	serve.beforeSave = func() {
		once.Do(func() {
			// The CLI revokes while serve holds the table it is about to
			// write; give it time to finish if nothing stops it.
			go func() { revoked <- cli.RevokeAll() }()
			select {
			case err := <-revoked:
				revoked <- err
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
	if _, err := serve.Issue(); err != nil {
		t.Fatal(err)
	}
	if err := <-revoked; err != nil {
		t.Fatal(err)
	}
	if serve.Valid(leaked) {
		t.Fatal("a revoked session came back after serve's concurrent write")
	}
}

// BG10-02: a WebSocket a revoked session opened is closed; one opened with
// the Bearer token is not.
func TestRegressBG1002RevokeClosesCookieWebSockets(t *testing.T) {
	path := SessionsFile(filepath.Join(t.TempDir(), "token"))
	sessions, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := cws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	})
	srv := httptest.NewServer(New(guardToken, sessions).Wrap(echo))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	id, err := sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dial := func(h http.Header, query string) *cws.Conn {
		t.Helper()
		h.Set("Origin", srv.URL)
		c, resp, err := cws.Dial(ctx, "ws://"+host+"/api/terminals/t1/io"+query, &cws.DialOptions{HTTPHeader: h})
		if err != nil {
			t.Fatalf("dial: %v %v", err, resp)
		}
		return c
	}
	page := dial(http.Header{"Cookie": {CookieName(host) + "=" + id}}, pageKeyQuery(sessions, id))
	native := dial(http.Header{"Authorization": {"Bearer " + guardToken}}, "")
	cli, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := cli.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := page.Read(ctx); err == nil {
		t.Fatal("the revoked session's WebSocket delivered a message")
	} else if ctx.Err() != nil {
		t.Fatal("the revoked session's WebSocket stayed open")
	}
	short, stop := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer stop()
	if _, _, err := native.Read(short); short.Err() == nil {
		t.Fatalf("the Bearer WebSocket was closed by the revoke: %v", err)
	}
}

func pageKeyQuery(s *Sessions, id string) string { return "?" + PageKeyQuery + "=" + s.PageKey(id) }

// TestPageKeyOpensChanges: the page's own requests (fetch metadata, Origin,
// and the key from the redirect fragment) pass; a wrong key, or the key of
// another session, does not. The embedded editor carries it in its path
// (TestRegressBG2701EditorNeedsTheKeyInItsPath).
// Mutation: pageKeyOK always true → TestRegressBG1001CookieReplayIsRefused red.
func TestPageKeyOpensChanges(t *testing.T) {
	id, other := guardSession(t), guardSession(t)
	post := func(path, key string) int {
		r := httptest.NewRequest(http.MethodPost, path, nil)
		r.Host = "127.0.0.1:3430"
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Origin", "http://127.0.0.1:3430")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if key != "" {
			r.Header.Set(PageKeyHeader, key)
		}
		return guarded(r).Code
	}
	if c := post("/api/projects", guardSessions.PageKey(id)); c != http.StatusOK {
		t.Fatalf("page change: %d", c)
	}
	for name, key := range map[string]string{"wrong": strings.Repeat("0", 64), "other session's": guardSessions.PageKey(other), "the session id": id} {
		if c := post("/api/projects", key); c != http.StatusUnauthorized {
			t.Errorf("%s key: %d, want 401", name, c)
		}
	}
	// The redirect hands the key of the session it set.
	r := httptest.NewRequest(http.MethodGet, "/?t="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	w := guarded(r)
	c := w.Result().Cookies()
	if len(c) != 1 || w.Header().Get("Location") != "/#loom-key="+guardSessions.PageKey(c[0].Value)+"&loom-editor="+guardSessions.EditorKey(c[0].Value) {
		t.Fatalf("token link: %v %q", c, w.Header().Get("Location"))
	}
}

// BG27-01: the embedded editor (/vscode/) took the cookie with an Origin
// and Sec-Fetch-Site anyone can write, and behind it openvscode-server runs
// terminals. Its page key travels in the path (/vscode/~<page key>/), the
// only part of every editor request the workbench lets Loom choose.
func TestRegressBG2701EditorNeedsTheKeyInItsPath(t *testing.T) {
	id, other := guardSession(t), guardSession(t)
	key := guardSessions.EditorKey(id)
	req := func(method, path string, upgrade bool) *http.Request {
		r := httptest.NewRequest(method, path, nil)
		r.Host = "127.0.0.1:3430"
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Origin", "http://127.0.0.1:3430")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if upgrade {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		}
		return r
	}
	for _, c := range []struct {
		method, path string
		upgrade      bool
		want         int
	}{
		{"GET", "/vscode/", false, 401},
		{"GET", "/vscode/stable-x/static/a.js", false, 401},
		{"GET", "/vscode/stable-x", true, 401},
		{"POST", "/vscode/stable-x/c", false, 401},
		{"GET", "/vscode/~" + guardSessions.EditorKey(other) + "/", false, 401},
		{"GET", "/vscode/~" + key + "x/", false, 401},
		{"GET", "/vscode/~" + key + "/", false, 200},
		{"GET", "/vscode/~" + key, false, 200},
		{"GET", "/vscode/~" + key + "/stable-x", true, 200},
		{"POST", "/vscode/~" + key + "/stable-x/c", false, 200},
	} {
		if w := guarded(req(c.method, c.path, c.upgrade)); w.Code != c.want {
			t.Errorf("%s %s upgrade=%v: %d, want %d", c.method, c.path, c.upgrade, w.Code, c.want)
		}
	}
}

// SEC-L5: a WebSocket no longer takes the token in ?t= (a URL is a place a
// token leaks from: proxies, logs, process lists). The page uses its cookie
// and page key, native clients the Bearer header.
func TestRegressSECL5WebSocketTakesNoQueryToken(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/terminals/t1/io?t="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	r.Header.Set("Origin", "http://127.0.0.1:3430")
	r.Header.Set("Connection", "Upgrade")
	r.Header.Set("Upgrade", "websocket")
	if w := guarded(r); w.Code != http.StatusUnauthorized {
		t.Fatalf("WebSocket with ?t=: %d, want 401", w.Code)
	}
}

// SEC-L5: the editor runs on the page's origin, so whatever runs in the
// workbench (its web extensions included) can read its own URL. That URL
// carries the editor key, which opens only /vscode/; the page key, which
// opens the API's changes and WebSockets, never appears in it.
func TestRegressSECL5EditorKeyIsNotThePageKey(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/?t="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	w := guarded(r)
	id := w.Result().Cookies()[0].Value
	page, editor := guardSessions.PageKey(id), guardSessions.EditorKey(id)
	if loc := w.Header().Get("Location"); page == editor || loc != "/#loom-key="+page+"&loom-editor="+editor {
		t.Fatalf("token link %q (page key %s, editor key %s)", loc, page, editor)
	}
	use := func(method, path, key string) int {
		r := httptest.NewRequest(method, path, nil)
		r.Host = "127.0.0.1:3430"
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Origin", "http://127.0.0.1:3430")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set(PageKeyHeader, key)
		return guarded(r).Code
	}
	for _, c := range []struct {
		name, method, path, key string
		want                    int
	}{
		{"editor with the editor key", "GET", "/vscode/~" + editor + "/", "", 200},
		{"editor with the page key", "GET", "/vscode/~" + page + "/", "", 401},
		{"API change with the editor key", "POST", "/api/projects", editor, 401},
		{"API change with the page key", "POST", "/api/projects", page, 200},
	} {
		if got := use(c.method, c.path, c.key); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}

// BG69-02: a page that kept only its page key (saved before editor keys)
// asks for the editor key of its session with the same credentials as any
// change: cookie, fetch metadata, Origin and page key. Nothing less gets it.
func TestRegressBG6902PageKeyFetchesTheEditorKey(t *testing.T) {
	id := guardSession(t)
	ask := func(edit func(*http.Request)) (int, string) {
		r := httptest.NewRequest(http.MethodPost, EditorKeyPath, nil)
		r.Host = "127.0.0.1:3430"
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Origin", "http://127.0.0.1:3430")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set(PageKeyHeader, guardSessions.PageKey(id))
		edit(r)
		w := guarded(r)
		return w.Code, w.Body.String()
	}
	if code, body := ask(func(*http.Request) {}); code != http.StatusOK || body != `{"key":"`+guardSessions.EditorKey(id)+`"}`+"\n" {
		t.Fatalf("page: %d %s", code, body)
	}
	for name, edit := range map[string]func(*http.Request){
		"no page key": func(r *http.Request) { r.Header.Del(PageKeyHeader) },
		"editor key":  func(r *http.Request) { r.Header.Set(PageKeyHeader, guardSessions.EditorKey(id)) },
		"no Origin":   func(r *http.Request) { r.Header.Del("Origin") },
		"GET":         func(r *http.Request) { r.Method = http.MethodGet },
		"bearer, no cookie": func(r *http.Request) {
			r.Header.Del("Cookie")
			r.Header.Set("Authorization", "Bearer "+guardToken)
		},
	} {
		// A GET passes the guard like any read; it is not this endpoint.
		if code, body := ask(edit); (code == http.StatusOK && name != "GET") || strings.Contains(body, guardSessions.EditorKey(id)) {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}
