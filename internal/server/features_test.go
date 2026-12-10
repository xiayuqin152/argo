package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
	"loom/internal/events"
	"loom/internal/watch"
)

func TestExplicitProjectTasksAndWorktreeRollback(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	a, b := e.repos()
	plain := filepath.Join(e.home, "notes")
	os.MkdirAll(plain, 0755)
	var initial wsView
	e.createProject("feat", []string{a, b, plain}, &initial)
	var result wsTaskView
	taskURL := "/api/workspaces/" + initial.ID + "/tasks"
	e.api(http.MethodPost, taskURL, map[string]any{"name": "feat/login", "repos": []string{a, b}}, &result)
	v := result.Workspace
	wantA := filepath.Join(e.home, "repos/a/worktrees/feat-login")
	wantB := b + "-worktrees/feat-login"
	if len(v.Roots) != 5 || v.Roots[3].Path != wantA || v.Roots[4].Path != wantB || v.Roots[2].Path != plain {
		t.Fatalf("roots: %+v", v.Roots)
	}
	if r := v.Roots[3]; r.Kind != "worktree" || r.Worktree != "feat-login" || r.Repo != a || r.Git == nil || r.Git.Branch != "feat/login" {
		t.Fatalf("metadata: %+v", r)
	}
	if len(v.Tasks) != 1 || len(v.Tasks[0].Roots) != 2 {
		t.Fatalf("tasks: %+v", v.Tasks)
	}
	if w := e.do(http.MethodPost, taskURL, map[string]any{"name": "feat/login", "repos": []string{a}}, bearer); w.Code != http.StatusConflict {
		t.Fatalf("existing task %d", w.Code)
	}
	for _, bad := range []map[string]any{{"name": "-rf"}, {"name": "a..b"}, {"name": "x y"}, {"name": ""}, {"name": "ok", "base": "--orphan"}, {"name": "ok", "base": "a b"}} {
		bad["repos"] = []string{a}
		if w := e.do(http.MethodPost, taskURL, bad, bearer); w.Code != http.StatusBadRequest {
			t.Errorf("bad task %v: %d %s", bad, w.Code, w.Body)
		}
	}
	git(t, b, "branch", "existing")
	e.api(http.MethodPost, taskURL, map[string]any{"name": "existing", "repos": []string{b}}, &result)
	if result.Workspace.Roots[len(result.Workspace.Roots)-1].Git.Branch != "existing" {
		t.Fatal("existing branch not checked out")
	}
	git(t, b, "checkout", "-qb", "busy")
	if w := e.do(http.MethodPost, taskURL, map[string]any{"name": "busy", "repos": []string{a, b}}, bearer); w.Code == http.StatusOK {
		t.Fatal("checked-out branch succeeded")
	}
	if _, err := os.Stat(filepath.Join(e.home, "repos/a/worktrees/busy")); !os.IsNotExist(err) {
		t.Fatal("rollback left worktree")
	}
	if out := git(t, a, "branch", "--list", "busy"); out != "" {
		t.Fatal("rollback left branch")
	}
	if out := git(t, a, "worktree", "list"); strings.Contains(out, "busy") {
		t.Fatal("rollback left registration")
	}
	e.api(http.MethodDelete, "/api/workspaces/"+v.ID, nil, nil)
	if _, err := os.Stat(wantA); err != nil {
		t.Fatal("workspace removal deleted files")
	}
}

// feedReader is what readJSON needs of a connection or a feed subscription.
type feedReader interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
}

func readJSON(t *testing.T, conn feedReader, v any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%v: %s", err, data)
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func TestWatchPushesGitChangesOfTheScopeAndFeedsTheIndex(t *testing.T) {
	if isolate(t) {
		return
	}
	watch.FileDebounce = 20 * time.Millisecond
	watch.GitDebounce = 50 * time.Millisecond
	e := newEnv(t)
	c := e.container()
	v := e.projectFixture(c, "w")
	amain := filepath.Join(c, "repos", "a", "main")
	afeat := filepath.Join(c, "repos", "a", "worktrees", "feat")
	bmain := filepath.Join(c, "repos", "b", "main")
	roots := url.Values{"roots": {amain, afeat}}.Encode()
	refused := e.window(t)
	refused.Subscribe("watch", v.ID, map[string]any{"roots": []string{amain, filepath.Join(amain, "sub")}})
	if f := refused.NextError("watch", 5*time.Second); f.Code != events.CodeForbidden {
		t.Fatalf("roots outside the workspace: %+v", f)
	}
	conn := e.feed(t, "watch", v.ID, map[string]any{"roots": []string{amain, afeat}})
	// The subscription itself asks for one git read per root, in order, after
	// dropping the cache (F3). Drain them before waiting for the changes below.
	for _, want := range []string{amain, afeat} {
		for {
			var ev map[string]any
			readJSON(t, conn, &ev)
			if ev["type"] == "watch" {
				continue
			}
			if ev["type"] != "git" || ev["root"] != want {
				t.Fatalf("initial event = %v, want git for %s", ev, want)
			}
			break
		}
	}
	// Subscribing starts the index of the scope only.
	var status []struct {
		Root  string `json:"root"`
		State string `json:"state"`
		Files int    `json:"files"`
	}
	eventually(t, "index ready", func() bool {
		e.api(http.MethodGet, "/api/index/status?ws="+v.ID+"&"+roots, nil, &status)
		return len(status) == 2 && status[0].State == "ready" && status[1].State == "ready" && status[0].Files == 1
	})
	e.api(http.MethodGet, "/api/index/status?ws="+v.ID+"&roots="+url.QueryEscape(bmain), nil, &status)
	if len(status) != 1 || status[0].State != "idle" {
		t.Fatalf("out-of-scope root indexed: %+v", status)
	}
	// Each root's git watches are registered in the background. Any count of
	// watches is not enough: the worktree also watches the shared amain/.git,
	// so it can be counted before amain itself owns its index (a slow
	// activation then misses the change below). Wait for both roots.
	eventually(t, "git watches of both roots in place", func() bool { return e.s.watches.Watching(amain) && e.s.watches.Watching(afeat) })
	// A git index change refreshes symbols without relying on file watches.
	write(t, filepath.Join(amain, "fresh.go"), "package a\n\nfunc FreshlyAdded() {}\n")
	git(t, amain, "add", "fresh.go")
	eventually(t, "new symbol indexed", func() bool {
		hits, err := e.s.Index().Symbols(context.Background(), "FreshlyAdded", []string{amain, afeat}, 10)
		return err == nil && len(hits) == 1 && hits[0].Path == filepath.Join(amain, "fresh.go")
	})
	next := func(root string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
			var ev map[string]any
			readJSON(t, conn, &ev)
			if ev["type"] == "watch" {
				continue
			}
			if len(ev) != 2 || ev["type"] != "git" {
				t.Fatalf("UI got a non-git event: %v", ev)
			}
			if ev["root"] == root {
				return
			}
		}
		t.Fatalf("no git event for %s", root)
	}
	git(t, bmain, "add", "-A") // outside the scope: no event
	git(t, amain, "add", "fresh.go")
	next(amain)
	git(t, afeat, "checkout", "-qb", "feat2") // a worktree's HEAD
	next(afeat)
	conn.Close(websocket.StatusNormalClosure, "")
	eventually(t, "recent context retained", func() bool { return e.s.watches.Watched() > 0 })
}

type fakeVSCode struct{}

func (fakeVSCode) Register(mux *http.ServeMux) {
	mux.HandleFunc("/vscode/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Write([]byte("vscode " + r.URL.Path))
	})
	mux.HandleFunc("GET /api/vscode/url", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"url": "/vscode/"})
	})
}

func TestExtrasMountBehindTheGuardAndVSCodeKeepsItsHeaders(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t, fakeVSCode{})
	for _, p := range []string{"/vscode/", "/vscode/static/x.js", "/api/vscode/url"} {
		if w := e.do(http.MethodGet, p, nil); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without token: %d", p, w.Code)
		}
	}
	// The page reaches the editor under its key (BG27-01); the cookie alone
	// does not.
	keyed := "/vscode/~" + e.s.BrowserSessions.EditorKey(e.session())
	if w := e.do(http.MethodGet, "/vscode/static/x.js", nil, e.pageCookie()); w.Code != http.StatusUnauthorized {
		t.Errorf("unkeyed /vscode/ with the page cookie: %d", w.Code)
	}
	w := e.do(http.MethodGet, keyed+"/static/x.js", nil, e.pageCookie())
	if w.Code != http.StatusOK || w.Body.String() != "vscode "+keyed+"/static/x.js" {
		t.Fatalf("vscode: %d %s", w.Code, w.Body)
	}
	h := w.Header()
	if h.Get("Content-Security-Policy") != "" || h.Get("X-Frame-Options") != "SAMEORIGIN" || h.Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("vscode headers: %v", h)
	}
	if w := e.do(http.MethodGet, "/api/vscode/url", nil, bearer); w.Code != http.StatusOK || w.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("extra API: %d %v", w.Code, w.Header())
	}
	if csp := e.do(http.MethodGet, "/", nil, e.pageCookie()).Header().Get("Content-Security-Policy"); !strings.Contains(csp, "frame-src 'self'") {
		t.Fatalf("page CSP: %s", csp)
	}
	// Without the vscode package, /vscode/ is a plain 404 without loomd's CSP.
	plain := newEnv(t)
	keyed = "/vscode/~" + plain.s.BrowserSessions.EditorKey(plain.session())
	for _, p := range []string{keyed + "/", "/vscode", keyed + "/a/b"} {
		w := plain.do(http.MethodGet, p, nil, plain.pageCookie())
		if w.Code != http.StatusNotFound || w.Header().Get("Content-Security-Policy") != "" {
			t.Errorf("%s: %d %v", p, w.Code, w.Header())
		}
	}
}

type fakeExtSSE struct{}

func (fakeExtSSE) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/demo/purge/events", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(": ok\n\n"))
	})
	mux.HandleFunc("GET /api/demo/status", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /api/ext/mr/badge", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]int{"count": 1})
	})
}

func (fakeExtSSE) MediaSSEPaths() []string {
	return []string{"/api/demo/purge/events"}
}

func TestExtrasMountWiresMediaSSEPaths(t *testing.T) {
	if isolate(t) {
		return
	}
	check := func(t *testing.T, e *env, pathPrefix string) {
		t.Helper()
		mk := e.s.BrowserSessions.MediaKey(e.session())
		cookieOnly := func(r *http.Request) {
			cookie(e.session())(r)
			r.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		sseAccept := func(r *http.Request) {
			r.Header.Set("Accept", "text/event-stream")
		}
		if w := e.do(http.MethodGet, pathPrefix+"/demo/purge/events?"+auth.MediaKeyQuery+"="+mk, nil, cookieOnly, sseAccept); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), ": ok") {
			t.Fatalf("GET %s/demo/purge/events with ?mk=+Accept SSE: %d %s", pathPrefix, w.Code, w.Body)
		}
		if w := e.do(http.MethodGet, pathPrefix+"/demo/purge/events?"+auth.MediaKeyQuery+"="+mk, nil, cookieOnly); w.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s/demo/purge/events without Accept SSE: %d, want 401", pathPrefix, w.Code)
		}
		for _, blocked := range []string{"/demo/status", "/ext/mr/badge"} {
			if w := e.do(http.MethodGet, pathPrefix+blocked+"?"+auth.MediaKeyQuery+"="+mk, nil, cookieOnly, sseAccept); w.Code != http.StatusUnauthorized {
				t.Errorf("GET %s%s with ?mk=+Accept SSE: %d, want 401", pathPrefix, blocked, w.Code)
			}
		}
	}

	t.Run("leaf", func(t *testing.T) {
		e := newEnv(t, fakeExtSSE{})
		check(t, e, "/api")
	})

	t.Run("local-desktop", func(t *testing.T) {
		e := newEnvUsing(t, NewLocal, fakeExtSSE{})
		check(t, e, "/api")
		c, resp, err := e.dial("/api/hosts/register", http.Header{"Authorization": {"Bearer " + testToken}, "Origin": {e.srv.URL}})
		if err != nil {
			t.Fatalf("native register: %v %v", err, resp)
		}
		defer c.CloseNow()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		const id = "00000000-0000-0000-0000-000000000001"
		b, _ := json.Marshal(map[string]any{"op": "register", "kind": "local", "hostID": id, "name": "本地", "endpoint": e.host, "bearer": testToken})
		if err := c.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
		if _, rep, err := c.Read(ctx); err != nil || !strings.Contains(string(rep), `"ok":true`) {
			t.Fatalf("declaration: %s %v", rep, err)
		}
		check(t, e, "/api/hosts/"+id)
	})
}

func TestStaticFilesAndHeaders(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	urls := e.pageImportMap()
	const immutable = "public, max-age=31536000, immutable"
	cases := []struct{ path, kind, cache string }{
		{"/", "text/html; charset=utf-8", "no-cache"},
		{"/index.html", "text/html; charset=utf-8", "no-cache"},
		{"/docs/misc.md", "text/plain; charset=utf-8", "no-cache"},
		{urls["/js/app.js"], "text/javascript; charset=utf-8", immutable},
		{urls["/css/app.css"], "text/css; charset=utf-8", immutable},
		{urls["/vendor/xterm/x.js"], "text/javascript; charset=utf-8", immutable},
		{urls["/vendor/font.woff2"], "font/woff2", immutable},
		{urls["/favicon.svg"], "image/svg+xml", immutable},
	}
	for _, c := range cases {
		w := e.do(http.MethodGet, c.path, nil, e.pageCookie())
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != c.kind || w.Header().Get("Cache-Control") != c.cache {
			t.Errorf("%s: %d %q %q", c.path, w.Code, w.Header().Get("Content-Type"), w.Header().Get("Cache-Control"))
		}
		csp := w.Header().Get("Content-Security-Policy")
		for _, part := range []string{"default-src 'self'", "script-src 'self'", "worker-src 'self' blob:", "style-src 'self' 'unsafe-inline'", "connect-src 'self' ws://" + e.host, "frame-src 'self' blob:;", "frame-ancestors 'none'"} {
			if !strings.Contains(csp, part) {
				t.Errorf("%s CSP lacks %q: %s", c.path, part, csp)
			}
		}
		if w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("ETag") == "" {
			t.Errorf("%s headers: %v", c.path, w.Header())
		}
	}
	appJS := urls["/js/app.js"]
	w := e.do(http.MethodGet, appJS, nil, e.pageCookie(), func(r *http.Request) {
		r.Header.Set("If-None-Match", e.do(http.MethodGet, appJS, nil, e.pageCookie()).Header().Get("ETag"))
	})
	if w.Code != http.StatusNotModified {
		t.Errorf("ETag revalidation: %d", w.Code)
	}
	for _, p := range []string{"/missing.js", "/dev/"} {
		if w := e.do(http.MethodGet, p, nil, e.pageCookie()); w.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if w := e.do(http.MethodPost, "/", nil, bearer); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /: %d", w.Code)
	}
	if w := e.do(http.MethodGet, "/api/nothing", nil, bearer); w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), `"error"`) {
		t.Errorf("unknown API: %d %s", w.Code, w.Body)
	}
}

func TestHealth(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var h struct {
		Version string `json:"version"`
		Uptime  *int   `json:"uptime"`
		RG      bool   `json:"rg"`
		PTYD    bool   `json:"ptyd"`
		User    string `json:"user"`
		Host    string `json:"host"`
	}
	e.api(http.MethodGet, "/api/health", nil, &h)
	if h.Version != Version || h.Uptime == nil || h.RG || !h.PTYD || h.User == "" || h.Host == "" {
		t.Fatalf("health: %+v", h)
	}
	e.s.RG = func() string { return "/usr/bin/rg" }
	e.api(http.MethodGet, "/api/health", nil, &h)
	if !h.RG {
		t.Fatal("rg not reported")
	}
}
