package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"

	"loom/internal/testisolate"
)

func TestLoadTokenCreatesAPrivateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "token")
	token, err := LoadToken(path)
	if err != nil || len(token) != 64 || !ValidToken(token) {
		t.Fatalf("%q %v", token, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v %v", info.Mode(), err)
	}
	if dir, _ := os.Stat(filepath.Dir(path)); dir.Mode().Perm() != 0700 {
		t.Fatalf("dir mode %v", dir.Mode())
	}
	if again, err := LoadToken(path); err != nil || again != token {
		t.Fatalf("reload: %q %v", again, err)
	}
	for _, mode := range []os.FileMode{0644, 0640, 0604, 0660} {
		os.Chmod(path, mode)
		if _, err := LoadToken(path); err == nil {
			t.Fatalf("a token file with mode %v was accepted", mode)
		}
	}
	os.Chmod(path, 0600)
	for _, bad := range []string{"short", strings.Repeat("g", 64), strings.Repeat("a", 63), strings.Repeat("a", 65)} {
		os.WriteFile(path, []byte(bad+"\n"), 0600)
		if _, err := LoadToken(path); err == nil {
			t.Fatalf("token %q accepted", bad)
		}
	}
}

func TestLoadTokenConcurrentCreation(t *testing.T) {
	const rounds, callers = 32, 128
	type result struct {
		token string
		err   error
	}
	for round := range rounds {
		dir := t.TempDir()
		path := filepath.Join(dir, "token")
		start := make(chan struct{})
		results := make(chan result, callers)
		for range callers {
			go func() {
				<-start
				token, err := LoadToken(path)
				results <- result{token, err}
			}()
		}
		close(start)
		var token string
		var firstErr error
		failures := 0
		for range callers {
			r := <-results
			if r.err != nil {
				failures++
				if firstErr == nil {
					firstErr = r.err
				}
				continue
			}
			if !ValidToken(r.token) {
				t.Errorf("round %d: caller returned an invalid token", round)
			}
			if token == "" {
				token = r.token
			} else if r.token != token {
				t.Errorf("round %d: callers returned different tokens", round)
			}
		}
		if failures != 0 {
			t.Fatalf("round %d: %d/%d concurrent callers failed: %v", round, failures, callers, firstErr)
		}
		b, err := os.ReadFile(path)
		if err != nil || string(b) != token+"\n" {
			t.Fatalf("round %d: persisted token differs from callers' token: %v", round, err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("round %d: token mode %v, want 0600", round, info.Mode().Perm())
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != "token" {
			t.Fatalf("round %d: unexpected files after creation: %v", round, entries)
		}
	}
}

// A token path that exists as a dangling symlink (dotfiles commonly link the
// file before its target exists) used to recurse until the stack died: reading
// followed the link to ErrNotExist, and publishing by hard link answered
// EEXIST for the name, which the retry took as "another process won".
func TestLoadTokenRefusesADanglingSymlink(t *testing.T) {
	// The regression kills the process with a stack overflow, so run in a
	// child process (which also owns the process-wide stack limit).
	if testisolate.Run(t) {
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "token")
	target := filepath.Join(dir, "missing-target")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	prev := debug.SetMaxStack(2 << 20) // a regression recurses: fail in seconds, not after 1 GiB
	defer debug.SetMaxStack(prev)
	token, err := LoadToken(path)
	if err == nil {
		t.Fatalf("LoadToken returned %q for a dangling symlink", token)
	}
	if !strings.Contains(err.Error(), "符号链接") {
		t.Fatalf("error does not name the dangling symlink: %v", err)
	}
	if got, err := os.Readlink(path); err != nil || got != target {
		t.Fatalf("the user's symlink changed: %q, %v", got, err)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the link target was created: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "token" {
		t.Fatalf("unexpected files beside the symlink: %v", entries)
	}
}

func TestLocalHost(t *testing.T) {
	for _, h := range []string{"127.0.0.1", "127.0.0.1:3430", "localhost", "localhost:1", "[::1]:3430", "::1", "LOCALHOST", "LocalHost:3430", "localhost.", "localhost.:3430", "127.0.0.1:65535", "127.0.0.1:1"} {
		if !LocalHost(h) {
			t.Errorf("%q refused", h)
		}
	}
	for _, h := range []string{"", "127.0.0.2", "127.0.0.1.nip.io", "localhost.evil", "evil.example:3430", "localhost:x", "localhost:", "0.0.0.0:3430", "[::1]:99999999", "localhost:0", "127.0.0.1:65536", "127.0.0.1:70000", "127.0.0.1:00000", "localhost..", "127.0.0.1."} {
		if LocalHost(h) {
			t.Errorf("%q accepted", h)
		}
	}
}

const guardToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var guardSessions = MemorySessions(guardToken)

// guardSession is a live browser session id of the guarded handler.
func guardSession(t *testing.T) string {
	t.Helper()
	id, err := guardSessions.Issue()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func guarded(r *http.Request) *httptest.ResponseRecorder {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	w := httptest.NewRecorder()
	New(guardToken, guardSessions).Embed("/vscode/").Wrap(ok).ServeHTTP(w, r)
	return w
}

func TestCookieNameFollowsTheHostPort(t *testing.T) {
	cases := map[string]string{"127.0.0.1:3430": "loom_3430", "localhost:50123": "loom_50123", "[::1]:7": "loom_7", "localhost": "loom", "127.0.0.1": "loom"}
	for h, want := range cases {
		if got := CookieName(h); got != want {
			t.Errorf("CookieName(%q) = %q, want %q", h, got, want)
		}
	}
	// Only the cookie of this port authenticates: the token of the tunnel
	// on another port (another dev machine) is not looked at.
	session := guardSession(t)
	req := func(name string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		r.Host = "127.0.0.1:3430"
		r.AddCookie(&http.Cookie{Name: name, Value: session})
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		return r
	}
	for _, name := range []string{"loom", "loom_3431", "loom_343", "Loom_3430"} {
		if w := guarded(req(name)); w.Code != http.StatusUnauthorized {
			t.Errorf("cookie %s: %d, want 401", name, w.Code)
		}
	}
	if w := guarded(req("loom_3430")); w.Code != http.StatusOK {
		t.Errorf("cookie loom_3430: %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodGet, "/?t="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	w := guarded(r)
	if c := w.Result().Cookies(); w.Code != http.StatusSeeOther || len(c) != 1 || c[0].Name != "loom_3430" || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("token link: %d %+v", w.Code, c)
	}
}

func TestEveryWebSocketUpgradeNeedsThisOrigin(t *testing.T) {
	const host = "127.0.0.1:3430"
	upgrade := func(origin string, creds func(*http.Request)) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/terminals/t1/io", nil)
		r.Host = host
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		creds(r)
		return r
	}
	session := guardSession(t)
	cookie := func(r *http.Request) {
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: session})
		r.URL.RawQuery = PageKeyQuery + "=" + guardSessions.PageKey(session)
	}
	bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+guardToken) }
	creds := map[string]func(*http.Request){"cookie": cookie, "bearer": bearer}
	for name, c := range creds {
		// A page on another loopback port is same-site: the browser sends
		// the Strict cookie along with its cross-port WebSocket.
		for _, origin := range []string{"", "http://127.0.0.1:3431", "http://localhost:3430", "http://127.0.0.1", "https://127.0.0.1:3430", "null", "http://evil.example"} {
			if w := guarded(upgrade(origin, c)); w.Code != http.StatusForbidden {
				t.Errorf("%s, Origin %q: %d, want 403", name, origin, w.Code)
			}
		}
		if w := guarded(upgrade("http://"+host, c)); w.Code != http.StatusOK {
			t.Errorf("%s, same Origin: %d", name, w.Code)
		}
	}
	// Under an embedded prefix too.
	r := upgrade("http://127.0.0.1:3431", cookie)
	r.URL.Path = "/vscode/stable/socket"
	if w := guarded(r); w.Code != http.StatusForbidden {
		t.Errorf("embedded cross-port upgrade: %d", w.Code)
	}
}

func TestEmbeddedPrefixesMayBeFramedBySameOrigin(t *testing.T) {
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = "127.0.0.1:3430"
		r.Header.Set("Authorization", "Bearer "+guardToken)
		return guarded(r)
	}
	if h := get("/vscode/index.html").Header(); h.Get("X-Frame-Options") != "SAMEORIGIN" || h.Get("Cache-Control") != "" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("embedded headers: %v", h)
	}
	for _, p := range []string{"/", "/vscode", "/api/health", "/x/vscode/"} {
		if h := get(p).Header(); h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" {
			t.Errorf("%s headers: %v", p, h)
		}
	}
	// Unauthenticated requests under the prefix are refused like any other.
	r := httptest.NewRequest(http.MethodGet, "/vscode/index.html", nil)
	r.Host = "127.0.0.1:3430"
	if w := guarded(r); w.Code != http.StatusUnauthorized {
		t.Errorf("embedded without token: %d", w.Code)
	}
}
