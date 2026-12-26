package desktop

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/auth"
)

type sessionTestRequest struct {
	method         string
	path           string
	body           string
	browserSession bool
	cookie         string
	pageKey        string
}

type sessionTestRemote struct {
	srv        *httptest.Server
	sessions   *auth.Sessions
	handshakes atomic.Int64

	mu   sync.Mutex
	seen []sessionTestRequest
}

func newSessionTestRemote(t *testing.T, onHandshake func(), leaf http.HandlerFunc) *sessionTestRemote {
	t.Helper()
	r := &sessionTestRemote{sessions: auth.MemorySessions(tokenA)}
	guarded := auth.New(tokenA, r.sessions).Wrap(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.seen = append(r.seen, sessionTestRequest{
			method:         req.Method,
			path:           req.URL.Path,
			body:           string(body),
			browserSession: auth.BrowserSession(req),
			cookie:         req.Header.Get("Cookie"),
			pageKey:        req.Header.Get(auth.PageKeyHeader),
		})
		r.mu.Unlock()
		if leaf != nil {
			leaf(w, req)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": req.URL.Path})
	}))
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && req.URL.Path == "/" {
			r.handshakes.Add(1)
			if onHandshake != nil {
				onHandshake()
			}
		}
		guarded.ServeHTTP(w, req)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *sessionTestRemote) seenSnapshot() []sessionTestRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sessionTestRequest(nil), r.seen...)
}

func newLocalBrowserHeader(t *testing.T, h *harness) http.Header {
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

func sendLocalBrowserRequest(ctx context.Context, client *http.Client, baseURL, method, target, body string,
	header http.Header) (*http.Response, []byte, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, baseURL+target, reader)
	if err != nil {
		return nil, nil, err
	}
	req.Header = header.Clone()
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp, data, err
}

func sessionTestCookieValue(t *testing.T, cookieHeader, host string) string {
	t.Helper()
	prefix := auth.CookieName(host) + "="
	value, ok := strings.CutPrefix(cookieHeader, prefix)
	if !ok || value == "" || strings.Contains(value, ";") {
		t.Fatalf("unexpected remote Cookie header %q (want prefix %q)", cookieHeader, prefix)
	}
	return value
}

func TestRemoteBrowserSessionCachesPageKeyAndSkipsRepeatedHandshake(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	remote := newSessionTestRemote(t, nil, nil)
	h.bind(hostA, remote.srv.URL, tokenA)
	header := newLocalBrowserHeader(t, h)
	target := prefix + "/" + hostA + "/browser/grant"

	var payloads []string
	for i := 0; i < 4; i++ {
		payload := fmt.Sprintf(`{"tab":"t%d","run":"r%d"}`, i, i)
		payloads = append(payloads, payload)
		resp, body, err := sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost, target, payload, header)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d: status=%v body=%s err=%v", i, resp, body, err)
		}
	}
	if got := remote.handshakes.Load(); got != 1 {
		t.Fatalf("handshake GET / count = %d, want 1 (cached pageKey must skip extra round trips)", got)
	}
	if n := remote.sessions.Len(); n != 1 {
		t.Fatalf("remote sessions = %d, want 1", n)
	}
	seen := remote.seenSnapshot()
	if len(seen) != len(payloads) {
		t.Fatalf("leaf saw %d requests, want %d", len(seen), len(payloads))
	}
	remoteHost := strings.TrimPrefix(remote.srv.URL, "http://")
	wantCookie := seen[0].cookie
	wantPageKey := seen[0].pageKey
	if wantCookie == "" || wantPageKey == "" {
		t.Fatalf("first request missing remote session credentials: %+v", seen[0])
	}
	cookieVal := sessionTestCookieValue(t, wantCookie, remoteHost)
	if wantPageKey != remote.sessions.PageKey(cookieVal) {
		t.Fatalf("cached pageKey = %q, want %q for session", wantPageKey, remote.sessions.PageKey(cookieVal))
	}
	for i, got := range seen {
		if !got.browserSession || got.method != http.MethodPost || got.path != "/api/browser/grant" {
			t.Fatalf("request %d did not reach leaf as browser session: %+v", i, got)
		}
		if got.cookie != wantCookie || got.pageKey != wantPageKey {
			t.Fatalf("request %d credentials changed: cookie=%q pageKey=%q, want cookie=%q pageKey=%q",
				i, got.cookie, got.pageKey, wantCookie, wantPageKey)
		}
		if got.body != payloads[i] {
			t.Fatalf("request %d body = %q, want %q", i, got.body, payloads[i])
		}
	}

	// Closing the route clears both cached session fields.
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	rt.mu.Lock()
	beforeCookie, beforePageKey := rt.browserCookie, rt.browserPageKey
	rt.mu.Unlock()
	if beforeCookie == "" || beforePageKey == "" {
		t.Fatalf("expected cached browser session before close, got cookie=%q pageKey=%q", beforeCookie, beforePageKey)
	}
	if out := h.command(message{Op: "offline", HostID: hostA}); !out.OK {
		t.Fatal(out.Message)
	}
	rt.mu.Lock()
	afterCookie, afterPageKey := rt.browserCookie, rt.browserPageKey
	rt.mu.Unlock()
	if afterCookie != "" || afterPageKey != "" {
		t.Fatalf("cached browser session survived route close: cookie=%q pageKey=%q", afterCookie, afterPageKey)
	}
}

func TestRemoteBrowserSessionConcurrentColdStartHandshakesOnce(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	remote := newSessionTestRemote(t, func() {
		startOnce.Do(func() { close(started) })
		<-release
	}, nil)
	h.bind(hostA, remote.srv.URL, tokenA)
	header := newLocalBrowserHeader(t, h)
	target := prefix + "/" + hostA + "/browser/grant"

	const workers = 8
	type outcome struct {
		i      int
		status int
		body   []byte
		err    error
	}
	results := make(chan outcome, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			payload := fmt.Sprintf(`{"worker":%d}`, i)
			resp, body, err := sendLocalBrowserRequest(context.Background(), h.client, h.srv.URL,
				http.MethodPost, target, payload, header)
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			results <- outcome{i: i, status: status, body: body, err: err}
		}(i)
	}
	close(start)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("handshake did not start")
	}
	// Let every waiter join the in-flight handshake before releasing it.
	time.Sleep(150 * time.Millisecond)
	close(release)
	wg.Wait()
	close(results)
	for got := range results {
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("worker %d: status=%d body=%s err=%v", got.i, got.status, got.body, got.err)
		}
	}
	if got := remote.handshakes.Load(); got != 1 {
		t.Fatalf("concurrent cold-start handshakes = %d, want 1", got)
	}
	if n := remote.sessions.Len(); n != 1 {
		t.Fatalf("remote sessions after concurrent cold start = %d, want 1", n)
	}
	seen := remote.seenSnapshot()
	if len(seen) != workers {
		t.Fatalf("leaf saw %d requests, want %d", len(seen), workers)
	}
	remoteHost := strings.TrimPrefix(remote.srv.URL, "http://")
	cookieVal := sessionTestCookieValue(t, seen[0].cookie, remoteHost)
	wantPageKey := remote.sessions.PageKey(cookieVal)
	bodies := make(map[string]int, workers)
	for _, got := range seen {
		if !got.browserSession || got.cookie != seen[0].cookie || got.pageKey != wantPageKey {
			t.Fatalf("request did not share the merged session: %+v (want cookie=%q pageKey=%q)",
				got, seen[0].cookie, wantPageKey)
		}
		bodies[got.body]++
	}
	for i := 0; i < workers; i++ {
		payload := fmt.Sprintf(`{"worker":%d}`, i)
		if bodies[payload] != 1 {
			t.Fatalf("payload %q reached leaf %d times, want 1 (bodies=%v)", payload, bodies[payload], bodies)
		}
	}
}

func TestRemoteBrowserSessionWaiterCancelsWithoutStoppingHandshake(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	remote := newSessionTestRemote(t, func() {
		startOnce.Do(func() { close(started) })
		<-release
	}, nil)
	h.bind(hostA, remote.srv.URL, tokenA)
	header := newLocalBrowserHeader(t, h)
	target := prefix + "/" + hostA + "/browser/grant"

	leaderDone := make(chan struct {
		status int
		err    error
	}, 1)
	go func() {
		resp, _, err := sendLocalBrowserRequest(context.Background(), h.client, h.srv.URL,
			http.MethodPost, target, `{"leader":true}`, header)
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		leaderDone <- struct {
			status int
			err    error
		}{status, err}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("leader handshake did not start")
	}

	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	defer cancelWaiter()
	waiterDone := make(chan error, 1)
	go func() {
		_, _, err := sendLocalBrowserRequest(waiterCtx, h.client, h.srv.URL,
			http.MethodPost, target, `{"waiter":true}`, header)
		waiterDone <- err
	}()
	time.Sleep(30 * time.Millisecond)
	start := time.Now()
	cancelWaiter()
	select {
	case <-waiterDone:
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("cancelled waiter took %v to leave handshake", elapsed)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled waiter stayed blocked on the in-flight handshake")
	}
	select {
	case got := <-leaderDone:
		t.Fatalf("leader finished before its handshake was released: %+v", got)
	default:
	}
	close(release)
	select {
	case got := <-leaderDone:
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("leader after waiter cancellation: status=%d err=%v", got.status, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not finish after handshake release")
	}
	if got := remote.handshakes.Load(); got != 1 {
		t.Fatalf("handshakes = %d, want 1", got)
	}
	if n := remote.sessions.Len(); n != 1 {
		t.Fatalf("remote sessions = %d, want 1", n)
	}
}

func TestRemoteBrowserSession401RefreshClearsCacheAndRetriesWithBody(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	remote := newSessionTestRemote(t, nil, nil)
	h.bind(hostA, remote.srv.URL, tokenA)
	header := newLocalBrowserHeader(t, h)
	target := prefix + "/" + hostA + "/browser/grant"

	firstPayload := `{"tab":"t1","run":"r1"}`
	resp, body, err := sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost, target, firstPayload, header)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("initial request: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	seen := remote.seenSnapshot()
	if len(seen) != 1 || remote.handshakes.Load() != 1 {
		t.Fatalf("initial request: seen=%d handshakes=%d, want 1/1", len(seen), remote.handshakes.Load())
	}
	oldCookie := seen[0].cookie
	oldPageKey := seen[0].pageKey
	if oldCookie == "" || oldPageKey == "" {
		t.Fatalf("initial request missing credentials: %+v", seen[0])
	}

	// Revoke the remote browser session; the cached route credentials are now stale.
	if err := remote.sessions.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	secondPayload := `{"tab":"t2","run":"r2","confirmed":true}`
	resp, body, err = sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost, target, secondPayload, header)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("post-revoke request: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	seen = remote.seenSnapshot()
	if len(seen) != 2 {
		t.Fatalf("leaf saw %d requests after revoke, want 2 (stale 401 must not reach the handler)", len(seen))
	}
	if got := remote.handshakes.Load(); got != 2 {
		t.Fatalf("handshakes after 401 retry = %d, want 2", got)
	}
	if n := remote.sessions.Len(); n != 1 {
		t.Fatalf("remote sessions after refresh = %d, want 1", n)
	}
	refreshed := seen[1]
	if !refreshed.browserSession || refreshed.cookie == "" || refreshed.cookie == oldCookie {
		t.Fatalf("retried request did not use a refreshed cookie: %+v (old=%q)", refreshed, oldCookie)
	}
	remoteHost := strings.TrimPrefix(remote.srv.URL, "http://")
	newCookieVal := sessionTestCookieValue(t, refreshed.cookie, remoteHost)
	newPageKey := remote.sessions.PageKey(newCookieVal)
	if refreshed.pageKey != newPageKey || refreshed.pageKey == oldPageKey {
		t.Fatalf("retried pageKey = %q, want %q (old=%q)", refreshed.pageKey, newPageKey, oldPageKey)
	}
	if refreshed.body != secondPayload {
		t.Fatalf("retried body = %q, want %q", refreshed.body, secondPayload)
	}

	// The refreshed (cookie, pageKey) pair is cached again and avoids another handshake.
	thirdPayload := `{"tab":"t3"}`
	resp, body, err = sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost, target, thirdPayload, header)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("third request: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	if got := remote.handshakes.Load(); got != 2 {
		t.Fatalf("handshakes after cache reuse = %d, want 2", got)
	}
	seen = remote.seenSnapshot()
	if len(seen) != 3 || seen[2].cookie != refreshed.cookie || seen[2].pageKey != newPageKey || seen[2].body != thirdPayload {
		t.Fatalf("third request did not reuse refreshed session: %+v", seen)
	}
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	rt.mu.Lock()
	cachedCookie, cachedPageKey := rt.browserCookie, rt.browserPageKey
	rt.mu.Unlock()
	if cachedCookie != sessionTestCookieValue(t, refreshed.cookie, remoteHost) || cachedPageKey != newPageKey {
		t.Fatalf("route cache = (%q, %q), want refreshed session", cachedCookie, cachedPageKey)
	}
}

func TestRemoteBrowserSessionBusiness401IsNotReplayedAndPreservesCache(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	const businessBody = `{"error":"business_denied"}`
	remote := newSessionTestRemote(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/browser/grant" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, businessBody)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	h.bind(hostA, remote.srv.URL, tokenA)
	header := newLocalBrowserHeader(t, h)
	target := prefix + "/" + hostA + "/browser/grant"

	payload := `{"tab":"t1"}`
	resp, body, err := sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost, target, payload, header)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("business 401: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	if string(body) != businessBody {
		t.Fatalf("business 401 body was not restored: %q, want %q", body, businessBody)
	}
	if resp.Header.Get("X-Loom-Remote-Host") != hostA {
		t.Fatalf("missing remote host marker on 401: %q", resp.Header.Get("X-Loom-Remote-Host"))
	}
	seen := remote.seenSnapshot()
	if len(seen) != 1 {
		t.Fatalf("leaf saw %d requests after business 401, want 1 (must not replay)", len(seen))
	}
	if got := remote.handshakes.Load(); got != 1 {
		t.Fatalf("handshakes on business 401 = %d, want 1 (must not refresh a valid session)", got)
	}
	first := seen[0]
	if first.cookie == "" || first.pageKey == "" {
		t.Fatalf("business request missing session credentials: %+v", first)
	}
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	rt.mu.Lock()
	cachedCookie, cachedPageKey := rt.browserCookie, rt.browserPageKey
	rt.mu.Unlock()
	remoteHost := strings.TrimPrefix(remote.srv.URL, "http://")
	if cachedCookie != sessionTestCookieValue(t, first.cookie, remoteHost) || cachedPageKey != first.pageKey {
		t.Fatalf("business 401 cleared/changed valid cache: cookie=%q pageKey=%q, want (%q, %q)",
			cachedCookie, cachedPageKey, sessionTestCookieValue(t, first.cookie, remoteHost), first.pageKey)
	}

	// The next request reuses the preserved session with no extra GET / handshake.
	resp, body, err = sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost,
		prefix+"/"+hostA+"/browser/evidence", `{"tab":"t2"}`, header)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("follow-up request: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	if got := remote.handshakes.Load(); got != 1 {
		t.Fatalf("handshakes after preserved cache reuse = %d, want 1", got)
	}
	seen = remote.seenSnapshot()
	if len(seen) != 2 || seen[1].cookie != first.cookie || seen[1].pageKey != first.pageKey {
		t.Fatalf("follow-up request did not reuse preserved session: %+v", seen)
	}
}

func TestRemoteBrowserSessionBusiness401WithConcurrentRefreshIsNotReplayed(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	entered := make(chan struct{})
	release := make(chan struct{})
	var grantHits atomic.Int64
	const businessBody = `{"error":"business_denied"}`
	remote := newSessionTestRemote(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/browser/grant" {
			if grantHits.Add(1) == 1 {
				close(entered)
				<-release
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, businessBody)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	h.bind(hostA, remote.srv.URL, tokenA)
	header := newLocalBrowserHeader(t, h)

	// Establish cached session S.
	resp, body, err := sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost,
		prefix+"/"+hostA+"/browser/evidence", `{}`, header)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("initial request: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	initialSeen := remote.seenSnapshot()
	if len(initialSeen) != 1 || remote.handshakes.Load() != 1 {
		t.Fatalf("initial request: seen=%d handshakes=%d, want 1/1", len(initialSeen), remote.handshakes.Load())
	}
	sCookie := initialSeen[0].cookie

	// Request A passes auth.Guard with S and blocks inside the business handler.
	type aResult struct {
		status int
		body   []byte
		err    error
	}
	aDone := make(chan aResult, 1)
	go func() {
		resp, body, err := sendLocalBrowserRequest(context.Background(), h.client, h.srv.URL, http.MethodPost,
			prefix+"/"+hostA+"/browser/grant", `{"tab":"t1"}`, header)
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		aDone <- aResult{status: status, body: body, err: err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("business handler for request A did not start")
	}

	// While A is in the handler, revoke S so concurrent request B is rejected
	// by auth.Guard and refreshes the shared cache to a new session N.
	if err := remote.sessions.RevokeAll(); err != nil {
		t.Fatal(err)
	}
	resp, body, err = sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost,
		prefix+"/"+hostA+"/browser/evidence", `{"b":true}`, header)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("concurrent refresh request B: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	close(release)

	select {
	case got := <-aDone:
		if got.err != nil || got.status != http.StatusUnauthorized || string(got.body) != businessBody {
			t.Fatalf("request A: status=%d body=%q err=%v, want 401 %q", got.status, got.body, got.err, businessBody)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request A did not finish after handler release")
	}
	if hits := grantHits.Load(); hits != 1 {
		t.Fatalf("business 401 POST was replayed: grant handler hits=%d, want 1", hits)
	}
	if got := remote.handshakes.Load(); got != 2 {
		t.Fatalf("handshakes = %d, want 2 (initial + one refresh from B)", got)
	}
	if n := remote.sessions.Len(); n != 1 {
		t.Fatalf("remote sessions = %d, want 1", n)
	}
	seen := remote.seenSnapshot()
	var nCookie, nPageKey string
	for _, req := range seen {
		if req.body == `{"b":true}` {
			nCookie, nPageKey = req.cookie, req.pageKey
		}
	}
	remoteHost := strings.TrimPrefix(remote.srv.URL, "http://")
	nCookieVal := sessionTestCookieValue(t, nCookie, remoteHost)
	if nCookie == "" || nCookie == sCookie || nPageKey != remote.sessions.PageKey(nCookieVal) {
		t.Fatalf("request B did not establish a fresh session: nCookie=%q nPageKey=%q (S=%q)", nCookie, nPageKey, sCookie)
	}
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	rt.mu.Lock()
	cachedCookie, cachedPageKey := rt.browserCookie, rt.browserPageKey
	rt.mu.Unlock()
	if cachedCookie != nCookieVal || cachedPageKey != nPageKey {
		t.Fatalf("request A's business 401 disturbed refreshed cache: got (%q, %q), want (%q, %q)",
			cachedCookie, cachedPageKey, nCookieVal, nPageKey)
	}
}

func TestRemoteBrowserSessionGuard401ConcurrentRefreshSingleflight(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	remote := newSessionTestRemote(t, nil, nil)
	h.bind(hostA, remote.srv.URL, tokenA)
	header := newLocalBrowserHeader(t, h)
	target := prefix + "/" + hostA + "/browser/grant"

	// Establish cached session S.
	resp, body, err := sendLocalBrowserRequest(h.ctx, h.client, h.srv.URL, http.MethodPost, target, `{"setup":true}`, header)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("initial request: status=%d body=%s err=%v", statusOf(resp), body, err)
	}
	initial := remote.seenSnapshot()
	if len(initial) != 1 || remote.handshakes.Load() != 1 {
		t.Fatalf("initial request: seen=%d handshakes=%d, want 1/1", len(initial), remote.handshakes.Load())
	}
	oldCookie := initial[0].cookie
	if err := remote.sessions.RevokeAll(); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	type outcome struct {
		i      int
		status int
		err    error
	}
	results := make(chan outcome, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			payload := fmt.Sprintf(`{"worker":%d}`, i)
			resp, _, err := sendLocalBrowserRequest(context.Background(), h.client, h.srv.URL,
				http.MethodPost, target, payload, header)
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			results <- outcome{i: i, status: status, err: err}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	for got := range results {
		if got.err != nil || got.status != http.StatusOK {
			t.Fatalf("worker %d: status=%d err=%v", got.i, got.status, got.err)
		}
	}
	if got := remote.handshakes.Load(); got != 2 {
		t.Fatalf("handshakes after concurrent guard 401 = %d, want 2 (initial + one singleflight refresh)", got)
	}
	if n := remote.sessions.Len(); n != 1 {
		t.Fatalf("remote sessions = %d, want 1", n)
	}
	seen := remote.seenSnapshot()
	if len(seen) != 1+workers {
		t.Fatalf("leaf saw %d requests, want %d", len(seen), 1+workers)
	}
	replayed := seen[1:]
	remoteHost := strings.TrimPrefix(remote.srv.URL, "http://")
	newCookie := replayed[0].cookie
	if newCookie == "" || newCookie == oldCookie {
		t.Fatalf("retried requests did not use a refreshed cookie: %q (old=%q)", newCookie, oldCookie)
	}
	newCookieVal := sessionTestCookieValue(t, newCookie, remoteHost)
	wantPageKey := remote.sessions.PageKey(newCookieVal)
	bodies := make(map[string]int, workers)
	for _, req := range replayed {
		if !req.browserSession || req.cookie != newCookie || req.pageKey != wantPageKey {
			t.Fatalf("retried request did not share refreshed session: %+v (want cookie=%q pageKey=%q)",
				req, newCookie, wantPageKey)
		}
		bodies[req.body]++
	}
	for i := 0; i < workers; i++ {
		payload := fmt.Sprintf(`{"worker":%d}`, i)
		if bodies[payload] != 1 {
			t.Fatalf("payload %q reached leaf %d times, want 1", payload, bodies[payload])
		}
	}
}

func statusOf(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}
