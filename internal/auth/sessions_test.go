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
	pageKey := ""
	client := &http.Client{
		Jar:       jar,
		Transport: browserTransport{},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Fragment != "" {
				_, k, _ := strings.Cut(req.URL.Fragment, "loom-key=")
				k, _, _ = strings.Cut(k, "&")
				pageKey = k
			}
			return nil
		},
	}
	get := func(url, key string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if key != "" {
			req.Header.Set(PageKeyHeader, key)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := get(loomd.URL+"/?t="+guardToken, ""); c != http.StatusOK || len(pageKey) != 64 {
		t.Fatalf("token link: %d keyLen=%d", c, len(pageKey))
	}
	if c := get(loomd.URL+"/api/health", ""); c != http.StatusUnauthorized {
		t.Fatalf("cookie-only /api/health: %d, want 401", c)
	}
	if c := get(loomd.URL+"/api/health", pageKey); c != http.StatusOK {
		t.Fatalf("session cookie + page key: %d", c)
	}
	get(other.URL+"/", "")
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
		r.Header.Set(PageKeyHeader, guardSessions.PageKey(id))
		if method != http.MethodGet {
			r.Header.Set("Origin", "http://127.0.0.1:3430")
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

func TestSessionsRestartWarmCacheAndChmodRevokeRecovery(t *testing.T) {
	path := SessionsFile(filepath.Join(t.TempDir(), "state", "token"))
	a, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	id, err := a.Issue()
	if err != nil {
		t.Fatal(err)
	}
	wantPage, wantEditor, wantMedia := a.PageKey(id), a.EditorKey(id), a.MediaKey(id)
	if wantMedia == "" || wantMedia == wantPage || wantMedia == wantEditor || wantMedia == id {
		t.Fatalf("media key not distinct: page=%q editor=%q media=%q", wantPage, wantEditor, wantMedia)
	}

	// Simulate daemon restart: fresh Sessions has an empty cache.
	b, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	b.mu.RLock()
	initialCache := len(b.cache)
	b.mu.RUnlock()
	if initialCache != 0 {
		t.Fatalf("fresh OpenSessions cache len = %d, want 0", initialCache)
	}

	// Invalid cookie flood must not populate cache.
	for i := range 8 {
		bogus := strings.Repeat(string(rune('a'+i)), 64)
		if b.Valid(bogus) {
			t.Fatalf("bogus id %q accepted", bogus)
		}
	}
	b.mu.RLock()
	afterFlood := len(b.cache)
	b.mu.RUnlock()
	if afterFlood != 0 {
		t.Fatalf("invalid ids cached: %d", afterFlood)
	}

	// First Valid warms cache and serves matching keys.
	if !b.Valid(id) {
		t.Fatal("restarted session rejected")
	}
	b.mu.RLock()
	_, warmed := b.cache[id]
	b.mu.RUnlock()
	if !warmed {
		t.Fatal("Valid did not warm session cache after restart")
	}
	if b.PageKey(id) != wantPage || b.EditorKey(id) != wantEditor || b.MediaKey(id) != wantMedia ||
		!b.pageKeyOK(id, wantPage) || !b.editorKeyOK(id, wantEditor) || !b.mediaKeyOK(id, wantMedia) {
		t.Fatal("cached derived keys do not match")
	}
	if b.mediaKeyOK("", wantMedia) || b.mediaKeyOK("invalid", wantMedia) || b.mediaKeyOK(strings.Repeat("0", 64), wantMedia) ||
		b.mediaKeyOK(id, "") || b.mediaKeyOK(id, wantPage) || b.mediaKeyOK(id, wantEditor) {
		t.Fatal("mediaKeyOK accepted invalid session or wrong key")
	}

	// Unsafe mode must fail closed even when cached, and chmod 0600 must recover.
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if b.Valid(id) {
		t.Fatal("world-readable file accepted via cache")
	}
	b.mu.RLock()
	afterBad := len(b.cache)
	b.mu.RUnlock()
	if afterBad != 0 {
		t.Fatalf("cache not cleared on unsafe mode: %d", afterBad)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if !b.Valid(id) {
		t.Fatal("session did not recover after chmod 0600")
	}

	// External RevokeAll invalidates cached session.
	if err := a.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	if b.Valid(id) {
		t.Fatal("externally revoked session accepted via cache")
	}
	if b.mediaKeyOK(id, wantMedia) {
		t.Fatal("externally revoked session accepted by mediaKeyOK")
	}
	b.mu.RLock()
	afterRevoke := len(b.cache)
	b.mu.RUnlock()
	if afterRevoke != 0 {
		t.Fatalf("cache not pruned after external revoke: %d", afterRevoke)
	}

	// Re-issue, warm cache, then delete file externally: must fail closed and clear cache.
	id2, err := a.Issue()
	if err != nil {
		t.Fatal(err)
	}
	if !b.Valid(id2) {
		t.Fatal("re-issued session rejected")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if b.Valid(id2) {
		t.Fatal("removed file session accepted via cache")
	}
}

func TestSessionsConcurrentValidIssueRevokeRace(t *testing.T) {
	path := SessionsFile(filepath.Join(t.TempDir(), "state", "token"))
	s, err := OpenSessions(path, guardToken)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := s.Issue()
	if err != nil {
		t.Fatal(err)
	}
	page := s.PageKey(seed)
	editor := s.EditorKey(seed)
	media := s.MediaKey(seed)

	var wg sync.WaitGroup
	stop := make(chan struct{})
	// Concurrent readers (valid + invalid).
	for r := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			invalid := strings.Repeat("f", 63) + string(rune('0'+idx%10))
			for {
				select {
				case <-stop:
					return
				default:
					_ = s.Valid(seed)
					_ = s.Valid(invalid)
					_ = s.pageKeyOK(seed, page)
					_ = s.editorKeyOK(seed, editor)
					_ = s.mediaKeyOK(seed, media)
					_ = s.mediaKeyOK(invalid, media)
					_ = s.PageKey(seed)
					_ = s.EditorKey(seed)
					_ = s.MediaKey(seed)
				}
			}
		}(r)
	}
	// Concurrent writers (Issue + RevokeAll + Len).
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := range 20 {
			if _, err := s.Issue(); err != nil {
				t.Errorf("Issue %d: %v", i, err)
			}
			_ = s.Len()
			if i%7 == 0 {
				if err := s.RevokeAll(); err != nil {
					t.Errorf("RevokeAll %d: %v", i, err)
				}
			}
		}
		close(stop)
	}()
	wg.Wait()

	s.mu.RLock()
	cacheLen := len(s.cache)
	s.mu.RUnlock()
	if cacheLen > maxSessions {
		t.Fatalf("cache exceeded maxSessions: %d > %d", cacheLen, maxSessions)
	}
}

func BenchmarkSessionsValidParallel(b *testing.B) {
	path := SessionsFile(filepath.Join(b.TempDir(), "state", "token"))
	s, err := OpenSessions(path, guardToken)
	if err != nil {
		b.Fatal(err)
	}
	id, err := s.Issue()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if !s.Valid(id) {
				b.Fatal("session invalid")
			}
		}
	})
}

func BenchmarkGuardWrapSessionAPIParallel(b *testing.B) {
	path := SessionsFile(filepath.Join(b.TempDir(), "state", "token"))
	s, err := OpenSessions(path, guardToken)
	if err != nil {
		b.Fatal(err)
	}
	id, err := s.Issue()
	if err != nil {
		b.Fatal(err)
	}
	pageKey := s.PageKey(id)
	h := New(guardToken, s).Embed("/vscode/").Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	b.Run("GET-session-api", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
			req.Host = "127.0.0.1:3430"
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set(PageKeyHeader, pageKey)
			req.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
			for pb.Next() {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("code=%d", w.Code)
				}
			}
		})
	})

	b.Run("POST-session-keyed", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			req := httptest.NewRequest(http.MethodPost, "/api/projects", nil)
			req.Host = "127.0.0.1:3430"
			req.Header.Set("Sec-Fetch-Site", "same-origin")
			req.Header.Set("Origin", "http://127.0.0.1:3430")
			req.Header.Set(PageKeyHeader, pageKey)
			req.AddCookie(&http.Cookie{Name: "loom_3430", Value: id})
			for pb.Next() {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("code=%d", w.Code)
				}
			}
		})
	})

	b.Run("GET-bearer-api", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
			req.Host = "127.0.0.1:3430"
			req.Header.Set("Authorization", "Bearer "+guardToken)
			for pb.Next() {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != http.StatusOK {
					b.Fatalf("code=%d", w.Code)
				}
			}
		})
	})
}
