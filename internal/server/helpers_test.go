package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
	"loom/internal/events/eventstest"
	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/workspace"
	"loom/internal/worktrees"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// testPage is the shape of web/index.html: links by plain path and markers for
// the boot data and the import map.
const testPage = `<!doctype html><title>Argo</title>
<!--loom:boot-->
<!--loom:importmap-->
<link rel="icon" href="/favicon.svg">
<link rel="stylesheet" href="/css/app.css">
<script type="module" src="/js/app.js"></script>`

type env struct {
	t    *testing.T
	home string
	srv  *httptest.Server
	s    *Server
	host string // 127.0.0.1:port
	sid  string // a browser session, see session
}

// session is a live browser session id, as GET /?t= puts in the cookie.
func (e *env) session() string {
	e.t.Helper()
	if e.sid == "" {
		id, err := e.s.BrowserSessions.Issue()
		if err != nil {
			e.t.Fatal(err)
		}
		e.sid = id
	}
	return e.sid
}

// pageCookie sends what the page itself sends: a live session cookie of the
// request's Host port, the browser's fetch metadata and the page key.
func (e *env) pageCookie() reqOpt {
	id := e.session()
	key := e.s.BrowserSessions.PageKey(id)
	return func(r *http.Request) {
		cookie(id)(r)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set(auth.PageKeyHeader, key)
	}
}

// newEnv isolates HOME and XDG directories, runs a ptyd in-process on a
// short socket path, and serves the API on a random loopback port.
func newEnv(t *testing.T, extras ...Registrar) *env {
	t.Helper()
	return newEnvWith(t, Timing{}, extras...)
}

// setLoadEvery changes how long an Agent view stays cached while a test runs.
func (s *Server) setLoadEvery(d time.Duration) { s.loadEvery.Store(int64(d)) }

// fastTiming makes every background loop tick in tens of milliseconds.
func fastTiming() Timing {
	return Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond, ImagePasteGap: time.Millisecond, ImagePasteSettle: 20 * time.Millisecond}
}

// newEnvWith is newEnv with the Server's loop intervals set at construction:
// the intervals are Server fields, never package state shared between tests.
func newEnvWith(t *testing.T, timing Timing, extras ...Registrar) *env {
	return newEnvUsing(t, func(token string, ws *workspace.Store, pty *ptyd.Client, web fs.FS, exe string, extras ...Registrar) (*Server, error) {
		return newServer(timing, token, ws, pty, web, exe, extras...)
	}, extras...)
}

type serverConstructor func(string, *workspace.Store, *ptyd.Client, fs.FS, string, ...Registrar) (*Server, error)

func newEnvUsing(t *testing.T, create serverConstructor, extras ...Registrar) *env {
	t.Helper()
	e := newServerFixture(t, create, true, extras...)
	e.srv = httptest.NewServer(e.s.Handler())
	t.Cleanup(e.srv.Close)
	e.host = strings.TrimPrefix(e.srv.URL, "http://")
	return e
}

// newHandlerEnv exercises the same routes with in-process requests only.
// A missing private PTY socket makes health report ptyd as offline.
func newHandlerEnv(t *testing.T, create serverConstructor, extras ...Registrar) *env {
	t.Helper()
	return newServerFixture(t, create, false, extras...)
}

func newServerFixture(t *testing.T, create serverConstructor, withPTY bool, extras ...Registrar) *env {
	t.Helper()
	base, err := os.MkdirTemp("/tmp", "loom-srv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	home := filepath.Join(base, "home")
	for _, d := range []string{home, filepath.Join(base, "state"), filepath.Join(base, "config"), filepath.Join(base, "cache")} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	// Providers must never read or write the developer's real Claude/Codex
	// config when a test launches an agent.
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	// Alias discovery runs $SHELL; keep tests off the developer's real RC
	// files. Individual tests install their own fake shell when needed.
	t.Setenv("SHELL", "/bin/false")
	socket := filepath.Join(base, "state", "loom", ptyd.SocketName)
	var client *ptyd.Client
	if withPTY {
		client = ptydtest.Start(t, socket)
	}
	web := fstest.MapFS{
		"index.html":        {Data: []byte(testPage)},
		"favicon.svg":       {Data: []byte("<svg/>")},
		"js/app.js":         {Data: []byte("console.log(1)")},
		"css/app.css":       {Data: []byte("body{}")},
		"vendor/xterm/x.js": {Data: []byte("x")},
		"vendor/font.woff2": {Data: []byte("w")},
		"docs/misc.md":      {Data: []byte("# misc")},
	}
	store := workspace.OpenAt(filepath.Join(base, "config", "loom", "workspaces.json"))
	s, err := create(testToken, store, client, web, "/bin/false", extras...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.RG = func() string { return "" }
	// API fixtures own their fake terminals; unrelated host processes must
	// not decide whether the fixture's worktrees are safe. Occupancy cases
	// replace this reader; the real scanner is exercised by the browser e2e.
	s.worktreeOccupants = func(context.Context, []string, []int) (map[string][]worktrees.Occupant, error) { return nil, nil }
	if !withPTY {
		s.PTY = &ptyd.Client{Socket: socket}
	}
	return &env{t: t, home: home, s: s, host: "127.0.0.1:3430"}
}

type reqOpt func(*http.Request)

func bearer(r *http.Request) { r.Header.Set("Authorization", "Bearer "+testToken) }

// cookie sends the session cookie of the request's Host port.
func cookie(value string) reqOpt {
	return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: auth.CookieName(r.Host), Value: value}) }
}

func origin(value string) reqOpt { return func(r *http.Request) { r.Header.Set("Origin", value) } }

func host(value string) reqOpt { return func(r *http.Request) { r.Host = value } }

// do sends a request through the handler (no network), so Host can be set.
func (e *env) do(method, target string, body any, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, target, reader)
	r.Host = e.host
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	e.s.Handler().ServeHTTP(w, r)
	return w
}

// api sends an authenticated request and decodes a 200 response into out.
func (e *env) api(method, target string, body, out any) {
	e.t.Helper()
	w := e.do(method, target, body, bearer)
	if w.Code != http.StatusOK {
		e.t.Fatalf("%s %s: %d %s", method, target, w.Code, w.Body)
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v %s", method, target, err, w.Body)
		}
	}
}

// dial opens a WebSocket; header nil means the browser's same Origin.
func (e *env) dial(path string, header http.Header) (*websocket.Conn, *http.Response, error) {
	if header == nil {
		header = http.Header{"Origin": {"http://" + e.host}, "Authorization": {"Bearer " + testToken}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "ws://"+e.host+path, &websocket.DialOptions{HTTPHeader: header, HTTPClient: &http.Client{Transport: &http.Transport{Proxy: nil}}})
}

// window opens a window socket (/api/events) the way the page does: the same
// origin, the token as a bearer.
func (e *env) window(t *testing.T) *eventstest.Client {
	t.Helper()
	return eventstest.Dial(t, e.host, eventstest.Header(e.host, testToken), &http.Client{Transport: &http.Transport{Proxy: nil}})
}

// feedConn is one feed subscription on its own window socket, read the way
// the per-feed socket it replaced was: Read returns the feed's own messages.
type feedConn struct {
	c       *eventstest.Client
	src, ws string
}

// feed opens a window socket and subscribes src to workspace ws.
func (e *env) feed(t *testing.T, src, ws string, params map[string]any) *feedConn {
	t.Helper()
	c := e.window(t)
	c.Subscribe(src, ws, params)
	return &feedConn{c: c, src: src, ws: ws}
}

func (f *feedConn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	for {
		wait := time.Minute
		if dl, ok := ctx.Deadline(); ok {
			wait = time.Until(dl)
		}
		if wait <= 0 {
			return 0, nil, ctx.Err()
		}
		fr, err := f.c.TryNext(wait)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			return 0, nil, err
		}
		if fr.Src != f.src || fr.WS != f.ws {
			continue
		}
		if fr.Type == "error" {
			return 0, nil, fmt.Errorf("%s: %s", fr.Code, fr.Error)
		}
		return websocket.MessageText, fr.Data, nil
	}
}

func (f *feedConn) CloseNow() error { return f.c.Conn.CloseNow() }
func (f *feedConn) Close(code websocket.StatusCode, reason string) error {
	return f.c.Conn.Close(code, reason)
}

func git(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "init.defaultBranch=master"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func createTestProject(t testing.TB, store *workspace.Store, name string, roots ...string) (workspace.Project, workspace.Workspace) {
	t.Helper()
	projects, err := store.CreateProjects(name, roots, false)
	if err != nil {
		t.Fatal(err)
	}
	return projects[0].Project, projects[0].Workspace
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// repos makes two git repositories under HOME: repos/a/main and repos/b.
func (e *env) repos() (string, string) {
	t := e.t
	a := filepath.Join(e.home, "repos", "a", "main")
	b := filepath.Join(e.home, "repos", "b")
	write(t, filepath.Join(a, "README.md"), "# a\n")
	write(t, filepath.Join(a, "src", "main.go"), "package main\n\nfunc main() { println(\"héllo wörld\") }\n")
	write(t, filepath.Join(a, ".gitignore"), "build/\n*.log\n")
	write(t, filepath.Join(a, "build", "out.txt"), "built\n")
	write(t, filepath.Join(a, "debug.log"), "log\n")
	git(t, a, "init", "-q")
	git(t, a, "add", "-A")
	git(t, a, "commit", "-qm", "init")
	write(t, filepath.Join(b, "lib", "util.go"), "package lib\n\nfunc Helper() string { return \"needle\" }\n")
	git(t, b, "init", "-q")
	git(t, b, "add", "-A")
	git(t, b, "commit", "-qm", "init")
	return a, b
}

type wsView struct {
	ID        string   `json:"id"`
	ProjectID string   `json:"projectId"`
	Name      string   `json:"name"`
	Path      string   `json:"path"`
	Status    string   `json:"status"`
	ParentID  string   `json:"parentId"`
	Focus     []string `json:"focus"`
	Roots     []struct {
		Path     string `json:"path"`
		Name     string `json:"name"`
		Repo     string `json:"repo"`
		Kind     string `json:"kind"`
		Worktree string `json:"worktree"`
		Git      *struct {
			Branch string `json:"branch"`
			Dirty  *bool  `json:"dirty"`
		} `json:"git"`
	} `json:"roots"`
	Tasks []struct {
		Name    string   `json:"name"`
		Roots   []string `json:"roots"`
		Retired bool     `json:"retired"`
		// FT39-01
		Requirement *struct{ Text, URL string } `json:"requirement"`
		Nonce       string                      `json:"nonce"` // BG251-01
	} `json:"tasks"`
	// WN: the list marker; the note and links are read separately.
	Details struct {
		Notes bool `json:"notes"`
		Links int  `json:"links"`
	} `json:"details"`
}

func (e *env) workspace(roots ...string) string {
	var v wsView
	e.createProject("test", roots, &v)
	return v.ID
}

// createProject is an explicit fixture builder using only the current HTTP API.
func (e *env) createProject(name string, roots []string, out any) {
	e.t.Helper()
	var result struct {
		Project   struct{ ID string }
		Workspace struct{ ID string }
	}
	e.api(http.MethodPost, "/api/projects", map[string]any{"name": name, "path": roots[0]}, &result)
	for _, root := range roots[1:] {
		e.api(http.MethodPost, "/api/projects/"+result.Project.ID+"/roots", map[string]any{"path": root}, nil)
	}
	e.api(http.MethodPut, "/api/workspaces/"+result.Workspace.ID, map[string]any{"name": name}, out)
}

// projectFixture explicitly declares Project roots; it never discovers members.
func (e *env) projectFixture(c, name string) wsView {
	roots := []workspace.Root{{Path: c, Name: "工作区文件", Kind: "folder"}}
	for _, repo := range []string{"a", "b"} {
		roots = append(roots, workspace.Root{Path: filepath.Join(c, "repos", repo, "main"), Name: repo, Repo: repo, Kind: "main"}, workspace.Root{Path: filepath.Join(c, "repos", repo, "worktrees/feat"), Name: repo + " · feat", Repo: repo, Kind: "worktree", Worktree: "feat"})
	}
	roots = append(roots, workspace.Root{Path: filepath.Join(c, "repos/flat/svc"), Name: "flat/svc", Repo: "flat/svc", Kind: "repo"})
	b, err := json.Marshal(map[string]any{"version": 3, "projects": []workspace.Project{{ID: "fixture-project", Name: name, Path: c, Roots: roots}}, "workspaces": []workspace.Workspace{{ID: "fixture-ws", ProjectID: "fixture-project", Name: name}}})
	if err != nil {
		e.t.Fatal(err)
	}
	write(e.t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom/workspaces.json"), string(b))
	var list []wsView
	e.api(http.MethodGet, "/api/workspaces", nil, &list)
	return list[0]
}
