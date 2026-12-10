package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/auth"
)

// TestBrowserSessionSurvivesServeRestart is security audit M2 on the real
// daemon. The page cookie is a session id, not the token. The Mac shell
// keeps its page, and so its cookie, when serve restarts with the same
// version (WorkspacePageRecovery reloads only when the version changes), so
// the session must outlive serve. An old cookie that holds the token is
// refused; the shell's next ?t= navigation replaces it. loomd token
// --revoke-sessions ends the session in the running serve.
//
// Mutation: serve keeps server.New's in-memory sessions (no OpenSessions) →
// the cookie is refused after the restart → red.
func TestBrowserSessionSurvivesServeRestart(t *testing.T) {
	e := newE2E(t)
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(out)
	e.waitServe(15*time.Second, func(int) bool { return true })

	noRedirect := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	base := fmt.Sprintf("http://127.0.0.1:%d", e.port())
	name := auth.CookieName(fmt.Sprintf("127.0.0.1:%d", e.port()))
	pageKey := "" // from the last token link's fragment
	open := func(cookie string) *http.Cookie {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, base+"/?t="+e.token, nil)
		req.Header.Set("Sec-Fetch-Site", "none") // the shell's own navigation
		if cookie != "" {
			req.AddCookie(&http.Cookie{Name: name, Value: cookie})
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("token link: %d", resp.StatusCode)
		}
		_, pageKey, _ = strings.Cut(resp.Header.Get("Location"), "#loom-key=")
		pageKey, _, _ = strings.Cut(pageKey, "&loom-editor=")
		if len(resp.Cookies()) != 1 {
			// A live session is kept: the link only hands its key again.
			return &http.Cookie{Name: name, Value: cookie}
		}
		return resp.Cookies()[0]
	}
	health := func(cookie, key string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, base+"/api/health", nil)
		req.AddCookie(&http.Cookie{Name: name, Value: cookie})
		req.Header.Set("Sec-Fetch-Site", "same-origin") // what the page's own fetch sends
		if key != "" {
			req.Header.Set(auth.PageKeyHeader, key)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	c := open("")
	cKey := pageKey
	if len(cKey) != 64 {
		t.Fatalf("token link without a page key fragment")
	}
	if c.Value == e.token || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Fatalf("page cookie: %+v", c)
	}
	// Bug #09 / BG10-01: cookie-only GET /api/* is refused even with forged
	// Sec-Fetch-Site; the page key opens it.
	if code := health(c.Value, ""); code != http.StatusUnauthorized {
		t.Fatalf("cookie-only /api/health: %d, want 401", code)
	}
	if code := health(c.Value, cKey); code != http.StatusOK {
		t.Fatalf("session cookie + page key: %d", code)
	}

	// serve dies hard; the supervisor starts it again with the same version.
	old := e.servePID()
	syscall.Kill(old, syscall.SIGKILL)
	e.waitServe(30*time.Second, func(pid int) bool { return pid != old })
	if code := health(c.Value, cKey); code != http.StatusOK {
		t.Fatalf("session cookie after a serve restart: %d, want 200", code)
	}
	// Only HMAC(token, id) is stored, in a private file.
	file := filepath.Join(e.state, "loom", "web-sessions.json")
	if b, err := os.ReadFile(file); err != nil || strings.Contains(string(b), c.Value) || strings.Contains(string(b), e.token) {
		t.Fatalf("sessions file: %q %v", b, err)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("sessions file mode: %v %v", info, err)
	}

	// A cookie of the old scheme (the token itself) is no longer a session;
	// the next ?t= navigation (what the Mac shell does after an upgrade)
	// replaces it with one.
	if code := health(e.token, cKey); code != http.StatusUnauthorized {
		t.Fatalf("token cookie: %d, want 401", code)
	}
	if fresh := open(e.token); fresh.Value == e.token || health(fresh.Value, pageKey) != http.StatusOK {
		t.Fatalf("token link with an old cookie: %+v", fresh)
	}

	// BG10-01: a change with the cookie alone (what a local service that
	// received the cookie can replay) is refused; the page key opens it.
	change := func(withKey bool) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, base+"/api/projects", strings.NewReader("{}"))
		req.AddCookie(&http.Cookie{Name: name, Value: c.Value})
		req.Header.Set("Origin", base)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		if withKey {
			req.Header.Set(auth.PageKeyHeader, cKey)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := change(false); code != http.StatusUnauthorized {
		t.Fatalf("change with the cookie alone: %d, want 401", code)
	}
	if code := change(true); code == http.StatusUnauthorized || code == http.StatusForbidden {
		t.Fatalf("change with the page key: %d", code)
	}

	// Bug #09: POST /api/auth/media-key returns a distinct media key that never
	// opens JSON APIs like /api/health.
	mkReq, _ := http.NewRequest(http.MethodPost, base+auth.MediaKeyPath, nil)
	mkReq.AddCookie(&http.Cookie{Name: name, Value: c.Value})
	mkReq.Header.Set("Origin", base)
	mkReq.Header.Set("Sec-Fetch-Site", "same-origin")
	mkReq.Header.Set(auth.PageKeyHeader, cKey)
	mkResp, err := noRedirect.Do(mkReq)
	if err != nil {
		t.Fatal(err)
	}
	var mkBody struct{ Key string }
	err = json.NewDecoder(mkResp.Body).Decode(&mkBody)
	mkResp.Body.Close()
	if mkResp.StatusCode != http.StatusOK || err != nil || len(mkBody.Key) != 64 || mkBody.Key == cKey {
		t.Fatalf("POST %s: status=%d err=%v key=%q", auth.MediaKeyPath, mkResp.StatusCode, err, mkBody.Key)
	}
	badMKReq, _ := http.NewRequest(http.MethodGet, base+"/api/health?"+auth.MediaKeyQuery+"="+mkBody.Key, nil)
	badMKReq.AddCookie(&http.Cookie{Name: name, Value: c.Value})
	badMKReq.Header.Set("Sec-Fetch-Site", "same-origin")
	badMKResp, err := noRedirect.Do(badMKReq)
	if err != nil {
		t.Fatal(err)
	}
	badMKResp.Body.Close()
	if badMKResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/api/health with media key: %d, want 401", badMKResp.StatusCode)
	}

	// BG10-02: revoking ends the session's open WebSocket too.
	// The page's one WebSocket is the window event socket.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sock, resp, err := websocket.Dial(ctx, fmt.Sprintf("ws://127.0.0.1:%d/api/events?%s=%s", e.port(), auth.PageKeyQuery, cKey),
		&websocket.DialOptions{HTTPClient: noRedirect, HTTPHeader: http.Header{"Origin": {base}, "Cookie": {name + "=" + c.Value}}})
	if err != nil {
		t.Fatalf("page WebSocket: %v %v", err, resp)
	}
	defer sock.CloseNow()
	if out, err := e.loomd("token", "--revoke-sessions"); err != nil || !strings.Contains(out, "已结束") {
		t.Fatalf("revoke: %v %s", err, out)
	}
	if code := health(c.Value, cKey); code != http.StatusUnauthorized {
		t.Fatalf("revoked session: %d, want 401", code)
	}
	for {
		if _, _, err := sock.Read(ctx); err != nil {
			if ctx.Err() != nil {
				t.Fatal("the revoked session's WebSocket stayed open")
			}
			break
		}
	}
}
