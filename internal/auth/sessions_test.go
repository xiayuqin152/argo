package auth

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestRegressM2OtherPortsNeverSeeTheToken is security audit M2. Cookies do
// not separate ports: after the browser opened loomd with ?t=, every other
// service on 127.0.0.1 it visits receives the loom_<port> cookie. That
// cookie used to be the main API token. The jar below, like a browser,
// sends 127.0.0.1 cookies to every port.
//
// Mutation: SetCookie with Value g.token (the old code) → red.
func TestRegressM2OtherPortsNeverSeeTheToken(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	loomd := httptest.NewServer(New(guardToken, MemorySessions(guardToken)).Wrap(ok))
	defer loomd.Close()
	var mu sync.Mutex
	var leaked []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		leaked = append(leaked, r.Header.Get("Cookie"))
		mu.Unlock()
	}))
	defer other.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Transport: browserTransport{}}
	get := func(url string) int {
		t.Helper()
		resp, err := client.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := get(loomd.URL + "/?t=" + guardToken); c != http.StatusOK {
		t.Fatalf("token link: %d", c)
	}
	if c := get(loomd.URL + "/api/health"); c != http.StatusOK {
		t.Fatalf("session cookie: %d", c)
	}
	get(other.URL + "/")
	mu.Lock()
	seen := strings.Join(leaked, "\n")
	mu.Unlock()
	if !strings.Contains(seen, CookieName(strings.TrimPrefix(loomd.URL, "http://"))+"=") {
		t.Fatalf("the jar did not send the cookie to the other port (test premise): %q", seen)
	}
	if strings.Contains(seen, guardToken) {
		t.Fatalf("another 127.0.0.1 port received the main token: %q", seen)
	}
	// What the other port saw is only a browser session: not a Bearer, not ?t=.
	_, id, _ := strings.Cut(seen, "=")
	id, _, _ = strings.Cut(id, ";")
	for name, r := range map[string]*http.Request{
		"bearer": func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
			r.Header.Set("Authorization", "Bearer "+id)
			return r
		}(),
		"query": httptest.NewRequest(http.MethodGet, "/?t="+id, nil),
	} {
		r.Host = strings.TrimPrefix(loomd.URL, "http://")
		w := httptest.NewRecorder()
		New(guardToken, MemorySessions(guardToken)).Wrap(ok).ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("session id as %s: %d, want 401", name, w.Code)
		}
	}
}

// TestOldTokenCookieIsRefused: a browser that still has the cookie of the
// old scheme (value = token) gets 401 and opens ?t= again; the token link
// replaces the cookie with a session.
func TestOldTokenCookieIsRefused(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	r.Host = "127.0.0.1:3430"
	r.AddCookie(&http.Cookie{Name: "loom_3430", Value: guardToken})
	if w := guarded(r); w.Code != http.StatusUnauthorized {
		t.Fatalf("token cookie: %d, want 401", w.Code)
	}
	r = httptest.NewRequest(http.MethodGet, "/?t="+guardToken, nil)
	r.Host = "127.0.0.1:3430"
	r.AddCookie(&http.Cookie{Name: "loom_3430", Value: guardToken})
	w := guarded(r)
	c := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(c) != 1 || c[0].Value == guardToken || !guardSessions.Valid(c[0].Value) {
		t.Fatalf("token link with an old cookie: %d %+v", w.Code, c)
	}
	if c[0].Path != "/" || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("cookie attributes: %+v", c[0])
	}
}

// browserTransport sends the fetch metadata of a page's own requests, like a
// browser does.
type browserTransport struct{}

func (browserTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	return (&http.Transport{Proxy: nil}).RoundTrip(r)
}

// TestSessionCookieRefusedFromOtherSites: SameSite=Strict still sends the
// cookie on requests from another 127.0.0.1 port (same-site); the browser
// says so in Sec-Fetch-Site, and such requests are not authenticated. A
// request without fetch metadata is not a browser's (BG10-01).
// Mutation: browserFetch always true → red.
func TestSessionCookieRefusedFromOtherSites(t *testing.T) {
	id := guardSession(t)
	req := func(method, site string) *http.Request {
		r := httptest.NewRequest(method, "/api/health", nil)
		r.Host = "127.0.0.1:3430"
		r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		if method != http.MethodGet {
			r.Header.Set("Origin", "http://127.0.0.1:3430")
			r.Header.Set(PageKeyHeader, guardSessions.PageKey(id))
		}
		return r
	}
	for _, site := range []string{"same-site", "cross-site", "bogus", ""} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			if w := guarded(req(m, site)); w.Code != http.StatusUnauthorized {
				t.Errorf("%s Sec-Fetch-Site %s: %d, want 401", m, site, w.Code)
			}
		}
	}
	for _, site := range []string{"same-origin", "none"} {
		for _, m := range []string{http.MethodGet, http.MethodPost} {
			if w := guarded(req(m, site)); w.Code != http.StatusOK {
				t.Errorf("%s Sec-Fetch-Site %q: %d, want 200", m, site, w.Code)
			}
		}
	}
	// The Bearer of a native client is not a cookie and is not affected.
	r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	r.Host = "127.0.0.1:3430"
	r.Header.Set("Authorization", "Bearer "+guardToken)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	if w := guarded(r); w.Code != http.StatusOK {
		t.Errorf("bearer: %d", w.Code)
	}
}

// TestTokenLinkKeepsALiveSessionAndHandsItsKey: the Mac shell navigates
// with ?t= on every load. A page that already has a live session keeps it
// (no new session per reload), and still gets its page key: a session from
// before page keys has none stored in the page.
func TestTokenLinkKeepsALiveSessionAndHandsItsKey(t *testing.T) {
	id := guardSession(t)
	n := guardSessions.Len()
	r := httptest.NewRequest(http.MethodGet, "/?t="+guardToken+"&ws=a", nil)
	r.Host = "127.0.0.1:3430"
	r.Header.Set("Sec-Fetch-Site", "none")
	r.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
	w := guarded(r)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 0 || guardSessions.Len() != n {
		t.Fatalf("reload with a live session: %d %v, %d sessions (was %d)", w.Code, w.Result().Cookies(), guardSessions.Len(), n)
	}
	if loc := w.Header().Get("Location"); loc != "/?ws=a#loom-key="+guardSessions.PageKey(id)+"&loom-editor="+guardSessions.EditorKey(id) {
		t.Fatalf("Location %q", loc)
	}
}

func TestSessionsSurviveARestartAndCanBeRevoked(t *testing.T) {
	path := SessionsFile(filepath.Join(t.TempDir(), "state", "token"))
	a, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.Issue()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), id) || strings.Contains(string(b), guardToken) {
		t.Fatalf("the file holds a usable credential or is missing: %q %v", b, err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v", info.Mode())
	}
	// A new serve (same token) still knows the session: the Mac shell's page
	// keeps its cookie across a same-version restart.
	again, err := OpenSessions(path, guardToken)
	if err != nil || !again.Valid(id) {
		t.Fatalf("after restart: %v", err)
	}
	// A new token ends every session.
	other, err := OpenSessions(path, strings.Repeat("e", 64))
	if err != nil || other.Valid(id) {
		t.Fatalf("another token accepted the session: %v", err)
	}
	// Revoking in one process (loomd token --revoke-sessions) ends it in the
	// running one on its next check, and a session issued there afterwards
	// is still seen.
	second, _ := a.Issue()
	if !again.Valid(second) {
		t.Fatal("a session issued by the running serve is not seen by another process")
	}
	if err := again.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	if a.Valid(id) || a.Valid(second) || a.Len() != 0 {
		t.Fatal("revoke-all not seen by the running serve")
	}
	third, _ := a.Issue()
	if !a.Valid(third) || a.Len() != 1 {
		t.Fatal("revoked sessions came back with the next write")
	}
	for _, bad := range []string{"", "x", guardToken[:63], strings.Repeat("g", 64)} {
		if a.Valid(bad) {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestSessionsFileMustBePrivate(t *testing.T) {
	path := SessionsFile(filepath.Join(t.TempDir(), "token"))
	s, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := s.Issue()
	os.Chmod(path, 0644)
	if _, err := OpenSessions(path, guardToken); err == nil {
		t.Fatal("a world-readable sessions file was accepted")
	}
	if s.Valid(id) {
		t.Fatal("a running serve kept trusting a world-readable sessions file")
	}
	// Not valid JSON: no sessions, not a failure to start.
	os.Chmod(path, 0600)
	os.WriteFile(path, []byte("{"), 0600)
	if s, err := OpenSessions(path, guardToken); err != nil || s.Len() != 0 {
		t.Fatalf("corrupt file: %v", err)
	}
}

func TestSessionsExpireAndAreBounded(t *testing.T) {
	path := SessionsFile(filepath.Join(t.TempDir(), "token"))
	s, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	idle, _ := s.Issue()
	busy, _ := s.Issue()
	// Use is recorded, so a session in use keeps living past the idle limit.
	for range 40 {
		now = now.Add(24 * time.Hour)
		if !s.Valid(busy) {
			t.Fatalf("busy session ended at %v", now)
		}
	}
	if s.Valid(idle) {
		t.Fatal("a session unused for 40 days is still valid")
	}
	// The least recently used session gives way to a new one.
	oldest, _ := s.Issue()
	now = now.Add(time.Minute)
	kept := make([]string, 0, maxSessions)
	for range maxSessions {
		now = now.Add(time.Second)
		id, err := s.Issue()
		if err != nil {
			t.Fatal(err)
		}
		kept = append(kept, id)
	}
	if s.Len() != maxSessions || s.Valid(oldest) || s.Valid(busy) {
		t.Fatalf("bound: %d sessions, oldest valid %v", s.Len(), s.Valid(oldest))
	}
	for _, id := range kept {
		if !s.Valid(id) {
			t.Fatal("a recent session was evicted")
		}
	}
}
