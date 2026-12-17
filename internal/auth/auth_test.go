package auth

import (
	"encoding/json"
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
	New(guardToken, guardSessions).Wrap(ok).ServeHTTP(w, r)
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
		r.Header.Set(PageKeyHeader, guardSessions.PageKey(session))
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
}

func TestGuardSecurityHeadersAndLoginPromptHost(t *testing.T) {
	for _, p := range []string{"/", "/api/health"} {
		r := httptest.NewRequest(http.MethodGet, p, nil)
		r.Host = "127.0.0.1:3430"
		r.Header.Set("Authorization", "Bearer "+guardToken)
		if h := guarded(r).Header(); h.Get("X-Frame-Options") != "DENY" || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s headers: %v", p, h)
		}
	}

	// Unauthenticated GET / substitutes the validated loopback host[:port] in the login hint URL.
	for _, tc := range []struct {
		host     string
		wantHint string
	}{
		{"127.0.0.1:3430", "http://127.0.0.1:3430/?t=<口令>"},
		{"localhost:8080", "http://localhost:8080/?t=<口令>"},
		{"[::1]:3430", "http://[::1]:3430/?t=<口令>"},
		{"::1", "http://[::1]/?t=<口令>"},
		{"127.0.0.1", "http://127.0.0.1/?t=<口令>"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = tc.host
		w := guarded(r)
		var resp struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("GET / Host=%q: invalid json %q: %v", tc.host, w.Body.String(), err)
		}
		if w.Code != http.StatusUnauthorized || !strings.Contains(resp.Error, tc.wantHint) {
			t.Errorf("GET / Host=%q: code=%d error=%q, want hint %q", tc.host, w.Code, resp.Error, tc.wantHint)
		}
	}

	// Empty or unsafe Host values fall back to the generic placeholder.
	for _, bad := range []string{"", "evil.example:3430", "127.0.0.1:3430/x", "127.0.0.1:3430\r\n", "localhost:abc"} {
		if got := loginPromptHost(bad); got != "127.0.0.1:<端口>" {
			t.Errorf("loginPromptHost(%q) = %q, want fallback", bad, got)
		}
	}
}

func TestValidTokenBoundaries(t *testing.T) {
	valid := []string{
		strings.Repeat("0", 64),
		strings.Repeat("9", 64),
		strings.Repeat("a", 64),
		strings.Repeat("f", 64),
		strings.Repeat("A", 64),
		strings.Repeat("F", 64),
		"0123456789abcdefABCDEF0123456789abcdefABCDEF0123456789abcdef0123",
	}
	for _, s := range valid {
		if !ValidToken(s) {
			t.Errorf("ValidToken(%q) = false, want true", s)
		}
	}
	invalid := []string{
		"",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("a", 63) + "/",
		strings.Repeat("a", 63) + ":",
		strings.Repeat("a", 63) + "@",
		strings.Repeat("a", 63) + "G",
		strings.Repeat("a", 63) + "`",
		strings.Repeat("a", 63) + "g",
		strings.Repeat("a", 63) + " ",
		strings.Repeat("a", 63) + "\n",
		strings.Repeat("a", 63) + "\x00",
		strings.Repeat("a", 63) + "\x7f",
		strings.Repeat("中", 21) + "a", // 64 bytes with non-ASCII UTF-8
	}
	for _, s := range invalid {
		if ValidToken(s) {
			t.Errorf("ValidToken(%q) = true, want false", s)
		}
	}
	if allocs := testing.AllocsPerRun(100, func() {
		if !ValidToken(guardToken) {
			t.Fatal("guardToken invalid")
		}
	}); allocs != 0 {
		t.Errorf("ValidToken allocs = %v, want 0", allocs)
	}
}

func TestQueryTokenEncodingAndAPIParity(t *testing.T) {
	// Percent-encoded ?%74=<token> works identically to ?t=<token> without session.
	r := httptest.NewRequest(http.MethodGet, "/?ws=a&%74="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	w := guarded(r)
	cookies := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cookies) != 1 || cookies[0].Name != "loom_3430" {
		t.Fatalf("/?%%74=<token>: code=%d cookies=%+v", w.Code, cookies)
	}
	id := cookies[0].Value
	wantLoc := "/?ws=a#loom-key=" + guardSessions.PageKey(id)
	if loc := w.Header().Get("Location"); loc != wantLoc {
		t.Fatalf("/?%%74=<token> Location = %q, want %q", loc, wantLoc)
	}

	// Percent-encoded ?%74=<token> with an existing live session keeps it and redirects.
	r = httptest.NewRequest(http.MethodGet, "/?%74="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	r.Header.Set("Sec-Fetch-Site", "none")
	r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
	w = guarded(r)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 0 {
		t.Fatalf("/?%%74=<token> with live session: code=%d cookies=%+v", w.Code, w.Result().Cookies())
	}

	// /api/health?t=<token> without session is refused with the API/WS hint.
	for _, path := range []string{"/api/health?t=" + guardToken, "/api/health?%74=" + guardToken} {
		r = httptest.NewRequest(http.MethodGet, path, nil)
		r.Host = "127.0.0.1:3430"
		w = guarded(r)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "接口和 WebSocket") {
			t.Fatalf("%s without session: code=%d body=%q", path, w.Code, w.Body.String())
		}
	}

	// /api/health?t=<token> with a live session cookie alone is refused (401);
	// with the session's page key it passes through (200 OK).
	r = httptest.NewRequest(http.MethodGet, "/api/health?t="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
	if w = guarded(r); w.Code != http.StatusUnauthorized {
		t.Fatalf("/api/health?t=<token> with cookie only: code=%d, want 401", w.Code)
	}
	r.Header.Set(PageKeyHeader, guardSessions.PageKey(id))
	if w = guarded(r); w.Code != http.StatusOK {
		t.Fatalf("/api/health?t=<token> with live session and page key: code=%d, want 200", w.Code)
	}

	// Multi-line Cookie headers (with a leading empty Cookie header) still authenticate.
	r = httptest.NewRequest(http.MethodGet, "/api/health", nil)
	r.Host = "127.0.0.1:3430"
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set(PageKeyHeader, guardSessions.PageKey(id))
	r.Header["Cookie"] = []string{"", "loom_3430=" + id}
	if w = guarded(r); w.Code != http.StatusOK {
		t.Fatalf("multi-line Cookie header: code=%d, want 200", w.Code)
	}

	// Non-API query without t= or % with a live session passes through.
	r = httptest.NewRequest(http.MethodGet, "/?ws=a", nil)
	r.Host = "127.0.0.1:3430"
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
	if w = guarded(r); w.Code != http.StatusOK {
		t.Fatalf("/?ws=a with live session: code=%d, want 200", w.Code)
	}
}
