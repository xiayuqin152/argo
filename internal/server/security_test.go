package server

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/auth"
)

func TestRequestsWithoutAValidTokenAreRefused(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, target := range []string{"/", "/index.html", "/api/health", "/api/workspaces", "/api/storage", "/?t=wrong", "/api/health?t=" + testToken[:63]} {
		if w := e.do(http.MethodGet, target, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s: %d, want 401", target, w.Code)
		}
	}
	wrong := strings.Repeat("f", 64)
	if w := e.do(http.MethodGet, "/api/health", nil, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+wrong) }); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong bearer: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/health", nil, cookie(wrong)); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong cookie: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/health", nil, cookie(testToken[:63])); w.Code != http.StatusUnauthorized {
		t.Errorf("token prefix cookie: %d", w.Code)
	}
	// An API GET never takes the query token: it is only for the page load
	// and WebSockets.
	if w := e.do(http.MethodGet, "/api/health?t="+testToken, nil); w.Code != http.StatusUnauthorized {
		t.Errorf("API GET with ?t=: %d, want 401", w.Code)
	}
	for _, h := range []string{"evil.example:3430", "127.0.0.1.evil.example", "192.0.2.1:3430", "localhost:abc", ""} {
		if w := e.do(http.MethodGet, "/api/health", nil, bearer, host(h)); w.Code != http.StatusForbidden {
			t.Errorf("Host %q: %d, want 403", h, w.Code)
		}
	}
	for _, h := range []string{"127.0.0.1:3430", "localhost:3430", "[::1]:3430", "localhost"} {
		if w := e.do(http.MethodGet, "/api/health", nil, bearer, host(h)); w.Code != http.StatusOK {
			t.Errorf("Host %q: %d, want 200", h, w.Code)
		}
	}
	// Cookie alone (even with Sec-Fetch-Site: same-origin) must never read /api/*.
	cookieOnly := func(r *http.Request) {
		cookie(e.session())(r)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	if w := e.do(http.MethodGet, "/api/health", nil, cookieOnly); w.Code != http.StatusUnauthorized {
		t.Errorf("cookie-only /api/health: %d, want 401", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/health", nil, e.pageCookie()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"version"`) {
		t.Errorf("cookie + page key: %d %s", w.Code, w.Body)
	}
	// MediaKey fetched via POST /api/auth/media-key opens only allowed subresources,
	// never JSON APIs like /api/health or /api/workspaces.
	mkResp := e.do(http.MethodPost, auth.MediaKeyPath, nil, e.pageCookie(), origin("http://"+e.host))
	wantMK := e.s.BrowserSessions.MediaKey(e.session())
	if mkResp.Code != http.StatusOK || strings.TrimSpace(mkResp.Body.String()) != `{"key":"`+wantMK+`"}` {
		t.Fatalf("POST %s: %d %s", auth.MediaKeyPath, mkResp.Code, mkResp.Body)
	}
	if w := e.do(http.MethodGet, "/api/health?"+auth.MediaKeyQuery+"="+wantMK, nil, cookieOnly); w.Code != http.StatusUnauthorized {
		t.Errorf("/api/health with media key: %d, want 401", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/files/mermaid.js?"+auth.MediaKeyQuery+"="+wantMK, nil, cookieOnly); w.Code == http.StatusUnauthorized || w.Code == http.StatusForbidden {
		t.Errorf("/api/files/mermaid.js with media key was refused by auth: %d %s", w.Code, w.Body)
	}
}

func TestTokenLinkSetsAStrictHttpOnlyCookie(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	w := e.do(http.MethodGet, "/?t="+testToken, nil)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 || w.Header().Get("Location") != "/#loom-key="+e.s.BrowserSessions.PageKey(cookies[0].Value)+"&loom-editor="+e.s.BrowserSessions.EditorKey(cookies[0].Value) {
		t.Fatalf("token link: %d %q", w.Code, w.Header().Get("Location"))
	}
	if len(cookies) != 1 || cookies[0].Name != auth.CookieName(e.host) || !strings.HasPrefix(cookies[0].Name, "loom_") || cookies[0].Value == testToken || !e.s.BrowserSessions.Valid(cookies[0].Value) || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode || cookies[0].Path != "/" {
		t.Fatalf("cookie: %+v", cookies)
	}
	if w := e.do(http.MethodGet, "/?t="+testToken+"&ws=abc", nil); !strings.HasPrefix(w.Header().Get("Location"), "/?ws=abc#loom-key=") {
		t.Fatalf("other query kept: %q", w.Header().Get("Location"))
	}
}

func TestStateChangingRequestsNeedHeaderOrCookieAndSameOrigin(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir := filepath.Join(e.home, "proj")
	os.MkdirAll(dir, 0755)
	body := map[string]any{"name": "w", "path": dir}
	self := "http://" + e.host
	cases := []struct {
		name string
		opts []reqOpt
		want int
	}{
		{"query token only", []reqOpt{origin(self)}, http.StatusUnauthorized},
		{"no credentials", nil, http.StatusUnauthorized},
		{"cookie without Origin", []reqOpt{e.pageCookie()}, http.StatusForbidden},
		{"cookie with foreign Origin", []reqOpt{e.pageCookie(), origin("http://evil.example")}, http.StatusForbidden},
		{"cookie with other port", []reqOpt{e.pageCookie(), origin("http://127.0.0.1:1")}, http.StatusForbidden},
		{"bearer with foreign Origin", []reqOpt{bearer, origin("http://evil.example")}, http.StatusForbidden},
		{"bearer with null Origin", []reqOpt{bearer, origin("null")}, http.StatusForbidden},
		{"wrong bearer", []reqOpt{func(r *http.Request) { r.Header.Set("Authorization", "Bearer x") }}, http.StatusUnauthorized},
	}
	for _, c := range cases {
		target := "/api/projects"
		if c.name == "query token only" {
			target += "?t=" + testToken
		}
		if w := e.do(http.MethodPost, target, body, c.opts...); w.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.want)
		}
	}
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	if len(list) != 0 {
		t.Fatalf("a refused request created a workspace: %+v", list)
	}
	if w := e.do(http.MethodPost, "/api/projects", body, bearer); w.Code != http.StatusOK {
		t.Fatalf("bearer without Origin (CLI, Mac shell): %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/projects", body, e.pageCookie(), origin(self)); w.Code != http.StatusOK {
		t.Fatalf("browser same-origin: %d %s", w.Code, w.Body)
	}
	// The same rules hold for PUT and DELETE.
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	id := list[0].ID
	if w := e.do(http.MethodDelete, "/api/workspaces/"+id+"?t="+testToken, nil, origin(self)); w.Code != http.StatusUnauthorized {
		t.Fatalf("DELETE with ?t=: %d", w.Code)
	}
	if w := e.do(http.MethodPut, "/api/workspaces/"+id, map[string]any{"name": "x"}, e.pageCookie(), origin("http://evil.example")); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin PUT: %d", w.Code)
	}
}

func TestWebSocketAuth(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir := filepath.Join(e.home, "proj")
	os.MkdirAll(dir, 0755)
	id := e.workspace(dir)
	_, port, _ := strings.Cut(e.host, ":")
	self := http.Header{"Origin": {"http://" + e.host}}
	for _, path := range []string{"/api/events?v=1", "/api/agents/events?ws=" + id, "/api/terminals/nope/io"} {
		if _, resp, err := e.dial(path, self); err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s no token: %v %v", path, err, resp)
		}
		if _, resp, err := e.dial(path+"&t="+strings.Repeat("0", 64), self); err == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s wrong token: %v %v", path, err, resp)
		}
		cookie := auth.CookieName(e.host) + "=" + e.session()
		otherPort := "1" + port
		if len(otherPort) > 5 {
			otherPort = "1"
		}
		refused := []http.Header{
			{"Origin": {"http://evil.example"}},
			// A page served on another loopback port is same-site, so the
			// Strict cookie rides along; only the Origin tells it apart.
			{"Origin": {"http://127.0.0.1:" + otherPort}, "Cookie": {cookie}},
			{"Origin": {"http://localhost:" + port}, "Cookie": {cookie}},
			{"Cookie": {cookie}}, // no Origin at all
			{"Authorization": {"Bearer " + testToken}},
			{"Origin": {"null"}, "Authorization": {"Bearer " + testToken}},
		}
		for _, h := range refused {
			target := path
			if h.Get("Cookie") == "" && h.Get("Authorization") == "" {
				target += "&t=" + testToken
			}
			if _, resp, err := e.dial(target, h); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %v: %v %v, want 403", path, h, err, resp)
			}
		}
		if _, resp, err := e.dial(path+"&t="+testToken, http.Header{}); err == nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s query token without Origin: %v %v", path, err, resp)
		}
	}
	path := "/api/events?v=1"
	upgrade := func(r *http.Request) {
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Origin", "http://evil.example")
	}
	if w := e.do(http.MethodGet, path+"&t="+testToken, nil, upgrade, host("evil.example")); w.Code != http.StatusForbidden {
		t.Fatalf("foreign Host upgrade: %d", w.Code)
	}
	// The token is never taken from a WebSocket URL (SEC-L5); the Bearer
	// header is.
	if _, resp, err := e.dial(path+"&t="+url.QueryEscape(testToken), self); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query token: %v %v, want 401", err, resp)
	}
	conn, _, err := e.dial(path, http.Header{"Origin": {"http://" + e.host}, "Authorization": {"Bearer " + testToken}})
	if err != nil {
		t.Fatalf("bearer: %v", err)
	}
	conn.CloseNow()
	h := http.Header{"Cookie": {auth.CookieName(e.host) + "=" + e.session()}, "Origin": {"http://" + e.host}}
	if _, resp, err := e.dial(path, h); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("cookie without the page key (BG10-01): %v %v", err, resp)
	}
	conn, _, err = e.dial(path+"&"+auth.PageKeyQuery+"="+e.s.BrowserSessions.PageKey(e.session()), h)
	if err != nil {
		t.Fatalf("cookie and page key: %v", err)
	}
	conn.CloseNow()
	// The cookie of another port's loomd does not authenticate.
	h = http.Header{"Cookie": {"loom=" + e.session() + "; loom_1=" + e.session()}, "Origin": {"http://" + e.host}}
	if _, resp, err := e.dial(path, h); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("other port's cookie: %v %v", err, resp)
	}
}

func TestPathsOutsideTheWorkspaceAreRefused(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root := filepath.Join(e.home, "proj")
	other := filepath.Join(e.home, "other")
	write(t, filepath.Join(root, "in.go"), "package p\n\nfunc In() { Secret() }\n")
	write(t, filepath.Join(other, "secret.go"), "package secret\n\nfunc Secret() {}\n")
	os.MkdirAll(filepath.Join(root, "sub"), 0755)
	if err := os.Symlink(other, filepath.Join(root, "link-out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "secret.go"), filepath.Join(root, "file-out.go")); err != nil {
		t.Fatal(err)
	}
	// A sibling sharing the root's name as a prefix is outside too.
	write(t, root+"-evil/x.go", "package x\n")
	id := e.workspace(root)
	q := func(p string) string { return "ws=" + id + "&path=" + url.QueryEscape(p) }
	escapes := []string{
		root + "/../other/secret.go",
		root + "/sub/../../other/secret.go",
		root + "/link-out/secret.go",
		root + "/link-out",
		root + "/file-out.go",
		filepath.Join(other, "secret.go"),
		"/etc/passwd",
		root + "-evil/x.go",
		"relative/in.go",
		"",
		filepath.Join(other, "missing", "deep.go"),
	}
	for _, p := range escapes {
		for _, target := range []string{"/api/stat?"} {
			if w := e.do(http.MethodGet, target+q(p), nil, bearer); w.Code != http.StatusForbidden {
				t.Errorf("GET %s%s: %d %s, want 403", target, p, w.Code, w.Body)
			}
		}
	}
	// The roots scope only names roots of this workspace.
	for _, target := range []string{"/api/index/status?", "/api/git/status?"} {
		for _, roots := range []string{other, root + "/sub", root + "," + other, "/", root + "-evil", ","} {
			if w := e.do(http.MethodGet, target+"ws="+id+"&roots="+url.QueryEscape(roots), nil, bearer); w.Code != http.StatusForbidden {
				t.Errorf("GET %sroots=%s: %d %s, want 403", target, roots, w.Code, w.Body)
			}
		}
	}
	// Terminals and agents only start inside a root.
	if w := e.do(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": other}, bearer); w.Code != http.StatusForbidden {
		t.Errorf("terminal outside: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/terminals", map[string]any{"ws": id, "cwd": root + "/link-out"}, bearer); w.Code != http.StatusForbidden {
		t.Errorf("terminal through link: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": id, "cwd": other, "profile": "Codex"}, bearer); w.Code != http.StatusForbidden {
		t.Errorf("agent outside: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, "/api/stat?"+q(root+"/sub/../in.go"), nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("inside: %d %s", w.Code, w.Body)
	}
	// The index of the root never offers what a link inside points to.
	src, err := os.ReadFile(filepath.Join(root, "in.go"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.Index().Ensure(root); err != nil {
		t.Fatal(err)
	}
	e.s.Index().Wait(context.Background(), root)
	defs, err := e.s.Index().Definition(context.Background(), root+"/in.go", src, 3, 14, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		if strings.Contains(d.Path, "secret") {
			t.Fatalf("definition leaked an outside file: %+v", defs)
		}
	}
	// The same once the root is a git checkout tracking the links.
	git(t, root, "init", "-q")
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "links")
	e.s.Index().Refresh(root)
	e.s.Index().Wait(context.Background(), root)
	defs, err = e.s.Index().Definition(context.Background(), root+"/in.go", src, 3, 14, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range defs {
		if strings.Contains(d.Path, "secret") {
			t.Fatalf("definition leaked an outside file: %+v", defs)
		}
	}
	t.Logf("definitions of Secret in git root: %+v", defs)
	// Browsing explicit readable directories does not authorize their files.
	for _, p := range []string{filepath.Dir(e.home), other, root + "/link-out"} {
		if w := e.do(http.MethodGet, "/api/browse?path="+url.QueryEscape(p), nil, bearer); w.Code != http.StatusOK {
			t.Errorf("browse %s: %d %s", p, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodGet, "/api/stat?"+q(filepath.Join(other, "secret.go")), nil, bearer); w.Code != http.StatusForbidden {
		t.Errorf("browse granted file access: %d", w.Code)
	}

}
