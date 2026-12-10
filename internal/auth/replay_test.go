package auth

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	cws "github.com/coder/websocket"
)

// BG10-01 / Bug #09: a local service the browser sent the loom_<port> cookie to
// replays it without a browser: no Sec-Fetch-Site, and an Origin it simply
// writes, or even a forged Sec-Fetch-Site: same-origin. The cookie alone must
// never read /api/*, change state, or open a WebSocket.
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
	// A replay that also forges the browser's Sec-Fetch-Site still lacks the
	// page/media key for every /api/* read, change, and WebSocket.
	sseReplay := replay(http.MethodGet, "/api/review/events", false)
	sseReplay.Header.Set("Accept", "text/event-stream")
	for name, r := range map[string]*http.Request{
		"get workspaces":        replay(http.MethodGet, "/api/workspaces", false),
		"head workspaces":       replay(http.MethodHead, "/api/workspaces", false),
		"get download":          replay(http.MethodGet, "/api/download?path=/etc/passwd", false),
		"get image":             replay(http.MethodGet, "/api/image?path=x.png", false),
		"get review sse":        sseReplay,
		"get host workspaces":   replay(http.MethodGet, "/api/hosts/00000000-0000-0000-0000-000000000001/workspaces", false),
		"get host image":        replay(http.MethodGet, "/api/hosts/00000000-0000-0000-0000-000000000001/image", false),
		"get api with ?t=":      replay(http.MethodGet, "/api/workspaces?t="+guardToken, false),
		"write":                 replay(http.MethodPost, "/api/terminals/t1/input", false),
		"websocket":             replay(http.MethodGet, "/api/terminals/t1/io", true),
	} {
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if w := guarded(r); w.Code != http.StatusUnauthorized {
			t.Errorf("%s with a forged Sec-Fetch-Site and no key: %d, want 401", name, w.Code)
		}
	}
	// Static non-API page loads still authenticate with the browser cookie.
	pageReq := replay(http.MethodGet, "/", false)
	pageReq.Header.Set("Sec-Fetch-Site", "same-origin")
	if w := guarded(pageReq); w.Code != http.StatusOK {
		t.Errorf("GET / with browser cookie: %d, want 200", w.Code)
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
		{"API read with the editor key", "GET", "/api/workspaces", editor, 401},
		{"API read with the page key", "GET", "/api/workspaces", page, 200},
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

func TestMediaKeyEndpoint(t *testing.T) {
	id, other := guardSession(t), guardSession(t)
	pageKey := guardSessions.PageKey(id)
	editorKey := guardSessions.EditorKey(id)
	mediaKey := guardSessions.MediaKey(id)
	if !ValidToken(mediaKey) || mediaKey == pageKey || mediaKey == editorKey || mediaKey == id {
		t.Fatalf("mediaKey invalid or collides: %q", mediaKey)
	}
	// The /?t= 303 redirect fragment format must remain unchanged.
	tokReq := httptest.NewRequest(http.MethodGet, "/?t="+guardToken, nil)
	tokReq.Host = "127.0.0.1:3430"
	tokW := guarded(tokReq)
	tokID := tokW.Result().Cookies()[0].Value
	wantLoc := "/#loom-key=" + guardSessions.PageKey(tokID) + "&loom-editor=" + guardSessions.EditorKey(tokID)
	if loc := tokW.Header().Get("Location"); tokW.Code != http.StatusSeeOther || loc != wantLoc || strings.Contains(loc, guardSessions.MediaKey(tokID)) {
		t.Fatalf("token redirect fragment changed: code=%d loc=%q want=%q", tokW.Code, loc, wantLoc)
	}

	ask := func(edit func(*http.Request)) (int, string) {
		r := httptest.NewRequest(http.MethodPost, MediaKeyPath, nil)
		r.Host = "127.0.0.1:3430"
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Origin", "http://127.0.0.1:3430")
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set(PageKeyHeader, pageKey)
		edit(r)
		w := guarded(r)
		return w.Code, w.Body.String()
	}
	if code, body := ask(func(*http.Request) {}); code != http.StatusOK || body != `{"key":"`+mediaKey+`"}`+"\n" {
		t.Fatalf("POST %s: %d %s", MediaKeyPath, code, body)
	}
	for name, tc := range map[string]struct {
		edit func(*http.Request)
		want int
	}{
		"no page key":       {func(r *http.Request) { r.Header.Del(PageKeyHeader) }, http.StatusUnauthorized},
		"editor key":        {func(r *http.Request) { r.Header.Set(PageKeyHeader, editorKey) }, http.StatusUnauthorized},
		"media key":         {func(r *http.Request) { r.Header.Set(PageKeyHeader, mediaKey) }, http.StatusUnauthorized},
		"other page key":    {func(r *http.Request) { r.Header.Set(PageKeyHeader, guardSessions.PageKey(other)) }, http.StatusUnauthorized},
		"no Origin":         {func(r *http.Request) { r.Header.Del("Origin") }, http.StatusForbidden},
		"foreign Origin":    {func(r *http.Request) { r.Header.Set("Origin", "http://evil.example") }, http.StatusForbidden},
		"bearer, no cookie": {func(r *http.Request) { r.Header.Del("Cookie"); r.Header.Set("Authorization", "Bearer "+guardToken) }, http.StatusBadRequest},
		"GET without key":   {func(r *http.Request) { r.Method = http.MethodGet; r.Header.Del(PageKeyHeader) }, http.StatusUnauthorized},
		"GET with mk": {func(r *http.Request) {
			r.Method = http.MethodGet
			r.Header.Del(PageKeyHeader)
			r.URL.RawQuery = MediaKeyQuery + "=" + mediaKey
		}, http.StatusUnauthorized},
		"GET with page key": {func(r *http.Request) { r.Method = http.MethodGet }, http.StatusOK},
	} {
		code, body := ask(tc.edit)
		if code != tc.want || strings.Contains(body, mediaKey) {
			t.Errorf("%s: code=%d (want %d) body=%q", name, code, tc.want, body)
		}
		if name == "bearer, no cookie" && !strings.Contains(body, "媒体密钥只给浏览器会话") {
			t.Errorf("bearer message: %q", body)
		}
	}
}

func TestMediaKeyIsolationAndAllowlist(t *testing.T) {
	id, other := guardSession(t), guardSession(t)
	pageKey := guardSessions.PageKey(id)
	editorKey := guardSessions.EditorKey(id)
	mediaKey := guardSessions.MediaKey(id)
	otherMediaKey := guardSessions.MediaKey(other)
	const host = "127.0.0.1:3430"
	const hostID = "00000000-0000-0000-0000-000000000001"

	sseHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/review/events") || strings.HasSuffix(r.URL.Path, "/cleanup/events") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(http.StatusOK)
	})
	handler := New(guardToken, guardSessions).Embed("/vscode/").Wrap(sseHandler)

	send := func(method, target, accept, pageHeader string, upgrade bool) int {
		r := httptest.NewRequest(method, target, nil)
		r.Host = host
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if method != http.MethodGet && method != http.MethodHead || upgrade {
			r.Header.Set("Origin", "http://"+host)
		}
		if accept != "" {
			r.Header.Set("Accept", accept)
		}
		if pageHeader != "" {
			r.Header.Set(PageKeyHeader, pageHeader)
		}
		if upgrade {
			r.Header.Set("Connection", "Upgrade")
			r.Header.Set("Upgrade", "websocket")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}

	// 1. Allowed GET and HEAD subresources with ?mk=mediaKey (both direct and /api/hosts/<id>/...).
	allowedNoAccept := []string{
		"/api/image?path=a.png",
		"/api/artifact?path=a.html",
		"/api/files/mermaid.js",
		"/api/terminals/t1/chat/image?id=1",
		"/api/checkpoints/cp1/image",
		"/api/hosts/" + hostID + "/image?path=a.png",
		"/api/hosts/" + hostID + "/artifact?path=a.html",
		"/api/hosts/" + hostID + "/files/mermaid.js",
		"/api/hosts/" + hostID + "/terminals/t1/chat/image",
		"/api/hosts/" + hostID + "/checkpoints/cp1/image",
	}
	for _, p := range allowedNoAccept {
		sep := "?"
		if strings.Contains(p, "?") {
			sep = "&"
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if code := send(method, p+sep+MediaKeyQuery+"="+mediaKey, "", "", false); code != http.StatusOK {
				t.Errorf("%s %s with media key: %d, want 200", method, p, code)
			}
			// PageKey and EditorKey must NEVER be accepted in ?mk=.
			if code := send(method, p+sep+MediaKeyQuery+"="+pageKey, "", "", false); code != http.StatusUnauthorized {
				t.Errorf("%s %s with PageKey in ?mk=: %d, want 401", method, p, code)
			}
			if code := send(method, p+sep+MediaKeyQuery+"="+editorKey, "", "", false); code != http.StatusUnauthorized {
				t.Errorf("%s %s with EditorKey in ?mk=: %d, want 401", method, p, code)
			}
			if code := send(method, p+sep+MediaKeyQuery+"="+otherMediaKey, "", "", false); code != http.StatusUnauthorized {
				t.Errorf("%s %s with other session media key: %d, want 401", method, p, code)
			}
			if code := send(method, p+sep+MediaKeyQuery+"="+id, "", "", false); code != http.StatusUnauthorized {
				t.Errorf("%s %s with session id in ?mk=: %d, want 401", method, p, code)
			}
		}
	}

	// 2. Allowed SSE endpoints require Accept: text/event-stream for ?mk=.
	allowedSSE := []string{
		"/api/review/events",
		"/api/cleanup/events",
		"/api/hosts/" + hostID + "/review/events",
		"/api/hosts/" + hostID + "/cleanup/events",
	}
	for _, p := range allowedSSE {
		q := p + "?" + MediaKeyQuery + "=" + mediaKey
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if code := send(method, q, "text/event-stream", "", false); code != http.StatusOK {
				t.Errorf("%s %s with Accept text/event-stream: %d, want 200", method, p, code)
			}
			if code := send(method, q, "text/event-stream, */*", "", false); code != http.StatusOK {
				t.Errorf("%s %s with multi Accept text/event-stream: %d, want 200", method, p, code)
			}
			if code := send(method, q, "", "", false); code != http.StatusUnauthorized {
				t.Errorf("%s %s without Accept header: %d, want 401", method, p, code)
			}
			if code := send(method, q, "application/json", "", false); code != http.StatusUnauthorized {
				t.Errorf("%s %s with Accept application/json: %d, want 401", method, p, code)
			}
		}
	}

	// 3. Disallowed GET/HEAD /api/* routes MUST reject ?mk= even with Accept: text/event-stream.
	disallowed := []string{
		"/api/hosts",
		"/api/workspaces",
		"/api/browse",
		"/api/download",
		"/api/download/dir",
		"/api/terminals/search",
		"/api/sessions/s1",
		"/api/config/export",
		"/api/diag/bundle",
		"/api/auth/editor-key",
		"/api/auth/media-key",
		"/api/artifacts",
		"/api/image/extra",
		"/api/image/",
		"/api/terminals/t1/chat/images",
		"/api/terminals/a/b/chat/image",
		"/api/terminals/chat/image",
		"/api/terminals/./chat/image",
		"/api/terminals/../chat/image",
		"/api/checkpoints/a/b/image",
		"/api/checkpoints/image",
		"/api/ext",
		"/api/ext/",
		"/api/ext/mr/badge",
		"/api/ext/sample/events",
		"/api/ext/sample/sub/stream",
		"/api/ext/sample/status",
		"/api/hosts/",
		"/api/hosts/" + hostID,
		"/api/hosts/" + hostID + "/",
		"/api/hosts/" + hostID + "/workspaces",
		"/api/hosts/" + hostID + "/download",
		"/api/hosts/" + hostID + "/ext/mr/badge",
		"/api/hosts/" + hostID + "/ext/sample/events",
		"/api/hosts/" + hostID + "/ext/sample/status",
		"/api/hosts/" + hostID + "/hosts/other/image",
		"/api/hosts/" + hostID + "/api/image",
		"/api/hosts//image",
		"/api/hosts/./image",
		"/api/hosts/../image",
		"/api/workspaces/../image",
	}
	for _, p := range disallowed {
		q := p + "?" + MediaKeyQuery + "=" + mediaKey
		for _, accept := range []string{"", "text/event-stream"} {
			if code := send(http.MethodGet, q, accept, "", false); code != http.StatusUnauthorized {
				t.Errorf("GET %s (Accept=%q) with media key: %d, want 401", p, accept, code)
			}
		}
	}
	// Encoded traversal / multi-segment attempts must also be rejected.
	for _, rawTarget := range []string{
		"/api/terminals/a%2fb/chat/image?" + MediaKeyQuery + "=" + mediaKey,
		"/api/hosts/..%2f/image?" + MediaKeyQuery + "=" + mediaKey,
		"/api/hosts/" + hostID + "/..%2fworkspaces?" + MediaKeyQuery + "=" + mediaKey,
	} {
		if code := send(http.MethodGet, rawTarget, "text/event-stream", "", false); code != http.StatusUnauthorized {
			t.Errorf("GET %s with media key: %d, want 401", rawTarget, code)
		}
	}

	// 4. MediaKey is never accepted on mutations, WebSockets, X-Loom-Session, or /vscode/.
	if code := send(http.MethodPost, "/api/image?"+MediaKeyQuery+"="+mediaKey, "", "", false); code != http.StatusUnauthorized {
		t.Errorf("POST /api/image?mk=: %d, want 401", code)
	}
	if code := send(http.MethodPost, "/api/projects", "", mediaKey, false); code != http.StatusUnauthorized {
		t.Errorf("POST /api/projects with X-Loom-Session=mediaKey: %d, want 401", code)
	}
	if code := send(http.MethodGet, "/api/workspaces", "", mediaKey, false); code != http.StatusUnauthorized {
		t.Errorf("GET /api/workspaces with X-Loom-Session=mediaKey: %d, want 401", code)
	}
	if code := send(http.MethodGet, "/api/image", "", mediaKey, false); code != http.StatusUnauthorized {
		t.Errorf("GET /api/image with X-Loom-Session=mediaKey: %d, want 401", code)
	}
	for _, wsTarget := range []string{
		"/api/terminals/t1/io?" + MediaKeyQuery + "=" + mediaKey,
		"/api/terminals/t1/io?" + PageKeyQuery + "=" + mediaKey,
		"/api/terminals/t1/io?" + PageKeyQuery + "=" + editorKey,
		"/api/image?" + MediaKeyQuery + "=" + mediaKey,
		"/api/ext/sample/events?" + MediaKeyQuery + "=" + mediaKey,
	} {
		if code := send(http.MethodGet, wsTarget, "text/event-stream", "", true); code != http.StatusUnauthorized {
			t.Errorf("WS %s: %d, want 401", wsTarget, code)
		}
	}
	if code := send(http.MethodGet, "/vscode/~"+mediaKey+"/", "", "", false); code != http.StatusUnauthorized {
		t.Errorf("GET /vscode/~mediaKey/: %d, want 401", code)
	}
	if code := send(http.MethodGet, "/vscode/?"+MediaKeyQuery+"="+mediaKey, "", "", false); code != http.StatusUnauthorized {
		t.Errorf("GET /vscode/?mk=mediaKey: %d, want 401", code)
	}

	// 5. EditorKey is never accepted on /api/*; PageKey IS accepted on all GET/HEAD /api/*.
	for _, p := range []string{"/api/workspaces", "/api/download", "/api/image", "/api/hosts/" + hostID + "/workspaces"} {
		if code := send(http.MethodGet, p, "", editorKey, false); code != http.StatusUnauthorized {
			t.Errorf("GET %s with X-Loom-Session=editorKey: %d, want 401", p, code)
		}
		if code := send(http.MethodGet, p, "", pageKey, false); code != http.StatusOK {
			t.Errorf("GET %s with X-Loom-Session=pageKey: %d, want 200", p, code)
		}
		if code := send(http.MethodHead, p, "", pageKey, false); code != http.StatusOK {
			t.Errorf("HEAD %s with X-Loom-Session=pageKey: %d, want 200", p, code)
		}
	}
}

func TestAllowMediaSSEAndContentTypeEnforcement(t *testing.T) {
	id := guardSession(t)
	pageKey := guardSessions.PageKey(id)
	mediaKey := guardSessions.MediaKey(id)
	const host = "127.0.0.1:3430"
	const hostID = "00000000-0000-0000-0000-000000000001"

	var flusherOK, rcFlushOK bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("mode") {
		case "json":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Content-Length", "18")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"secret":"leaked"}`))
			return
		case "plain":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("plain-secret"))
			return
		case "error":
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"extension unavailable"}`))
			return
		default:
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(": ok\n\n"))
			if f, ok := w.(http.Flusher); ok {
				flusherOK = true
				f.Flush()
			}
			if err := http.NewResponseController(w).Flush(); err == nil {
				rcFlushOK = true
			}
		}
	})

	g := New(guardToken, guardSessions).Embed("/vscode/").AllowMediaSSE(
		"/api/demo/purge/events",
		"/api/ext/sample/events",
		// Invalid paths below must be silently ignored.
		"",
		"/",
		"/non-api/events",
		"/api/",
		"/api/demo/",
		"/api/demo/../workspaces",
		"/api/demo/a\\b",
		"/api/demo/a\x00b",
		"/api/hosts",
		"/api/hosts/"+hostID+"/workspaces",
		EditorKeyPath,
		MediaKeyPath,
		"/api/demo/events?x=1",
	)
	handler := g.Wrap(next)

	do := func(target string, accept []string, extra func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		r.Host = host
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if len(accept) > 0 {
			r.Header["Accept"] = accept
		}
		if extra != nil {
			extra(r)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	// Exact registered SSE paths (direct and desktop-routed) work with ?mk= and
	// single or multi-value Accept: text/event-stream, preserving http.Flusher
	// and http.NewResponseController(w).Flush().
	for _, p := range []string{
		"/api/demo/purge/events",
		"/api/ext/sample/events",
		"/api/hosts/" + hostID + "/demo/purge/events",
		"/api/hosts/" + hostID + "/ext/sample/events",
	} {
		flusherOK, rcFlushOK = false, false
		w := do(p+"?"+MediaKeyQuery+"="+mediaKey, []string{"application/json", "text/event-stream"}, nil)
		if w.Code != http.StatusOK || !w.Flushed || !flusherOK || !rcFlushOK || !strings.Contains(w.Body.String(), ": ok") {
			t.Fatalf("GET %s (multi-value Accept): code=%d flushed=%v flusherOK=%v rcFlushOK=%v body=%q", p, w.Code, w.Flushed, flusherOK, rcFlushOK, w.Body.String())
		}
		if w := do(p+"?"+MediaKeyQuery+"="+mediaKey, []string{"application/json"}, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without event-stream Accept: code=%d, want 401", p, w.Code)
		}
	}

	// Sibling JSON routes under the same custom prefix and all invalid registered paths remain refused.
	for _, p := range []string{
		"/api/demo/status",
		"/api/demo/purge/events/extra",
		"/api/ext/sample/status",
		"/api/ext/mr/badge",
		"/api/hosts/" + hostID + "/demo/status",
		"/api/hosts/" + hostID + "/ext/sample/status",
		"/api/workspaces",
		EditorKeyPath,
		MediaKeyPath,
	} {
		if w := do(p+"?"+MediaKeyQuery+"="+mediaKey, []string{"text/event-stream"}, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with ?mk=: code=%d, want 401", p, w.Code)
		}
	}

	// Defense-in-depth: 2xx non-text/event-stream responses on ?mk= SSE routes are
	// blocked with 403 and never leak body bytes; 5xx error responses pass through,
	// and PageKey/Bearer requests remain unaffected.
	for _, mode := range []string{"json", "plain"} {
		w := do("/api/demo/purge/events?mode="+mode+"&"+MediaKeyQuery+"="+mediaKey, []string{"text/event-stream"}, nil)
		if w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "secret") {
			t.Errorf("mode=%s via ?mk=: code=%d body=%q, want 403 without secret", mode, w.Code, w.Body.String())
		}
	}
	if w := do("/api/demo/purge/events?mode=error&"+MediaKeyQuery+"="+mediaKey, []string{"text/event-stream"}, nil); w.Code != http.StatusServiceUnavailable {
		t.Errorf("503 error via ?mk=: code=%d, want 503", w.Code)
	}
	if w := do("/api/demo/purge/events?mode=json", []string{"text/event-stream"}, func(r *http.Request) {
		r.Header.Set(PageKeyHeader, pageKey)
	}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "leaked") {
		t.Errorf("json mode via PageKey: code=%d body=%q, want 200", w.Code, w.Body.String())
	}
	if w := do("/api/demo/purge/events?mode=json", []string{"text/event-stream"}, func(r *http.Request) {
		r.Header.Del("Cookie")
		r.Header.Set("Authorization", "Bearer "+guardToken)
	}); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "leaked") {
		t.Errorf("json mode via Bearer: code=%d body=%q, want 200", w.Code, w.Body.String())
	}
}

func TestDuplicateHeadersCannotBypassUpgradeDetection(t *testing.T) {
	id := guardSession(t)
	pageKey := guardSessions.PageKey(id)
	editorKey := guardSessions.EditorKey(id)
	mediaKey := guardSessions.MediaKey(id)
	const host = "127.0.0.1:3430"

	handler := New(guardToken, guardSessions).
		Embed("/vscode/").
		AllowMediaSSE("/api/demo/purge/events").
		Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
		}))

	headerVariants := []struct {
		name       string
		connection []string
		upgrade    []string
	}{
		{"dup Connection + websocket", []string{"keep-alive", "Upgrade"}, []string{"websocket"}},
		{"dup Connection + empty then websocket", []string{"keep-alive", "upgrade"}, []string{"", "websocket"}},
		{"dup Connection + non-websocket upgrade", []string{"keep-alive", "Upgrade"}, []string{"h2c"}},
	}

	for _, hv := range headerVariants {
		t.Run(hv.name, func(t *testing.T) {
			// 1. Missing Origin on /api/* upgrade with PageKey header MUST still return 403.
			r := httptest.NewRequest(http.MethodGet, "/api/terminals/t1/io", nil)
			r.Host = host
			r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set(PageKeyHeader, pageKey)
			r.Header["Connection"] = hv.connection
			r.Header["Upgrade"] = hv.upgrade
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Errorf("API upgrade without Origin: %d, want 403", w.Code)
			}

			// 2. With Origin + PageKey header (no ?pk=) MUST return 401 (upgrade requires ?pk=).
			r.Header.Set("Origin", "http://"+host)
			w = httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("API upgrade with X-Loom-Session but no ?pk=: %d, want 401", w.Code)
			}

			// 3. Missing Origin on /vscode/~<editorKey>/* upgrade MUST return 403.
			vr := httptest.NewRequest(http.MethodGet, "/vscode/~"+editorKey+"/stable-x", nil)
			vr.Host = host
			vr.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
			vr.Header.Set("Sec-Fetch-Site", "same-origin")
			vr.Header["Connection"] = hv.connection
			vr.Header["Upgrade"] = hv.upgrade
			vw := httptest.NewRecorder()
			handler.ServeHTTP(vw, vr)
			if vw.Code != http.StatusForbidden {
				t.Errorf("embedded upgrade without Origin: %d, want 403", vw.Code)
			}

			// 4. Registered SSE route with ?mk= + Accept: text/event-stream + upgrade headers
			// MUST NOT bypass upgrade branch into mediaSubresourceKind (must return 401).
			sr := httptest.NewRequest(http.MethodGet, "/api/demo/purge/events?"+MediaKeyQuery+"="+mediaKey, nil)
			sr.Host = host
			sr.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
			sr.Header.Set("Sec-Fetch-Site", "same-origin")
			sr.Header.Set("Origin", "http://"+host)
			sr.Header.Set("Accept", "text/event-stream")
			sr.Header["Connection"] = hv.connection
			sr.Header["Upgrade"] = hv.upgrade
			sw := httptest.NewRecorder()
			handler.ServeHTTP(sw, sr)
			if sw.Code != http.StatusUnauthorized {
				t.Errorf("SSE route upgrade with ?mk=: %d, want 401", sw.Code)
			}
		})
	}

	// 5. Real HTTP/1.1 wire test: duplicate Connection headers still route through
	// trackedWriter so RevokeAll closes the hijacked WebSocket (BG10-02).
	path := SessionsFile(filepath.Join(t.TempDir(), "token"))
	sessions, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	sid, err := sessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	wsEcho := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	srv := httptest.NewServer(New(guardToken, sessions).Wrap(wsEcho))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	rawReq := strings.Join([]string{
		"GET /api/terminals/t1/io?" + PageKeyQuery + "=" + sessions.PageKey(sid) + " HTTP/1.1",
		"Host: " + addr,
		"Origin: " + srv.URL,
		"Cookie: " + CookieName(addr) + "=" + sid,
		"Connection: keep-alive",
		"Connection: Upgrade",
		"Upgrade: websocket",
		"Sec-WebSocket-Version: 13",
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==",
		"",
		"",
	}, "\r\n")
	if _, err := conn.Write([]byte(rawReq)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		t.Fatalf("handshake status: %q err=%v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read handshake headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	if err := sessions.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if _, err := br.Read(buf); err == nil {
		t.Fatal("revoked WebSocket opened with duplicate Connection headers stayed open")
	}
}
