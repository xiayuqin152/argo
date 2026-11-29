package desktop

import (
	"bytes"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"loom/internal/auth"
)

func (h *harness) openEditor(id string) reply {
	h.t.Helper()
	out := h.command(message{Op: "editor", HostID: id, RequestID: "editor-request"})
	if out.Type != "editor" || !out.OK || out.Editor == nil || out.Cookie == nil {
		h.t.Fatalf("editor native credentials not delivered: type=%s ok=%v message=%s", out.Type, out.OK, out.Message)
	}
	ack := h.receive()
	if !ack.OK || ack.Type != "result" || ack.RequestID != "editor-request" {
		h.t.Fatalf("editor result: %+v", ack)
	}
	return out
}

func editorHeader(out reply, origin string) http.Header {
	h := http.Header{"Cookie": {out.Cookie.Name + "=" + out.Cookie.Value}}
	if origin != "" {
		h.Set("Origin", origin)
	}
	return h
}

func TestEditorOriginIsolationAndFraming(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	var hits atomic.Int64
	const html = `<html><script src="/vscode/app.js"></script>http://unchanged.example/</html>`
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "Bearer "+tokenA || r.Header.Get("Origin") != "http://"+r.Host {
			t.Error("editor forwarded local cookies or wrong upstream credential/origin")
		}
		if strings.HasSuffix(r.URL.Path, "/socket") {
			echoSocket(w, r)
			return
		}
		if r.URL.Path == "/vscode/redirect" {
			w.Header().Set("Location", r.URL.Query().Get("target"))
			w.WriteHeader(302)
			return
		}
		w.Header().Add("Set-Cookie", "remote=must-not-leak")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Add("Content-Security-Policy", "default-src 'self'; script-src 'self' 'unsafe-eval'; frame-ancestors 'self'; worker-src blob:")
		w.Header().Add("Content-Security-Policy", "img-src data:; FRAME-ANCESTORS 'none'")
		w.Header().Set("Content-Security-Policy-Report-Only", "connect-src 'self'; frame-ancestors 'none'")
		io.WriteString(w, html)
	})
	h.bind(hostA, a.URL, tokenA)
	_, directory := h.request("GET", prefix, nil)
	if bytes.Contains(directory, []byte("editorOrigin")) {
		t.Fatal("editor listener started eagerly")
	}
	out := h.openEditor(hostA)
	if !out.Cookie.HTTPOnly || out.Cookie.SameSite != "Strict" || out.Cookie.Path != "/vscode/" || !out.Cookie.Expires.After(time.Now()) || out.Cookie.Value == mainToken || out.Cookie.Value == tokenA {
		t.Fatal("editor cookie does not have independent, short-lived scope")
	}
	if !strings.HasPrefix(out.Editor.Origin, "http://127.0.0.1:") || out.Editor.Origin == h.srv.URL || out.Editor.Origin == a.URL {
		t.Fatal("editor is not on an independent loopback origin")
	}
	good := editorHeader(out, out.Editor.Origin)
	good.Set("Cookie", good.Get("Cookie")+"; "+h.pageCookie()+"; other=secret")
	r, body := h.request("GET", out.Editor.Origin+"/vscode/", good)
	if r.StatusCode != 200 || string(body) != html || r.Header.Get("X-Frame-Options") != "" || len(r.Header.Values("Set-Cookie")) != 0 {
		t.Fatalf("editor body/framing/cookies: status=%d body=%q XFO=%q", r.StatusCode, body, r.Header.Get("X-Frame-Options"))
	}
	want := []string{
		"default-src 'self'; script-src 'self' 'unsafe-eval'; worker-src blob:; frame-ancestors " + h.srv.URL,
		"img-src data:; frame-ancestors " + h.srv.URL,
	}
	policies := r.Header.Values("Content-Security-Policy")
	if len(policies) != 2 || policies[0] != want[0] || policies[1] != want[1] || r.Header.Get("Content-Security-Policy-Report-Only") != "connect-src 'self'; frame-ancestors "+h.srv.URL {
		t.Fatalf("CSP changed unrelated directives or kept wrong ancestors: %q", policies)
	}
	// A real browser iframe navigation has no Origin header.
	if r, _ := h.request("GET", out.Editor.Origin+"/vscode/", editorHeader(out, "")); r.StatusCode != 200 {
		t.Fatal("ordinary iframe navigation refused")
	}
	before := hits.Load()
	forged, _ := http.NewRequestWithContext(h.ctx, "GET", out.Editor.Origin+"/vscode/", nil)
	forged.Host = "evil.example"
	forged.Header = editorHeader(out, out.Editor.Origin)
	if resp, err := h.client.Do(forged); err != nil {
		t.Fatal(err)
	} else {
		resp.Body.Close()
		if resp.StatusCode != 403 {
			t.Fatal("editor accepted a forged Host")
		}
	}
	for _, tc := range []struct {
		name, method, path string
		header             http.Header
		status             int
	}{
		{"no cookie", "GET", "/vscode/", http.Header{"Origin": {out.Editor.Origin}}, 401},
		{"main cookie", "GET", "/vscode/", http.Header{"Cookie": {h.pageCookie()}}, 401},
		{"main bearer", "GET", "/vscode/", http.Header{"Authorization": {"Bearer " + mainToken}}, 401},
		{"query", "GET", "/vscode/?t=" + mainToken, editorHeader(out, out.Editor.Origin), 401},
		{"main Origin", "GET", "/vscode/", editorHeader(out, h.srv.URL), 403},
		{"foreign Origin", "GET", "/vscode/", editorHeader(out, "http://evil.example"), 403},
		{"null Origin", "GET", "/vscode/", editorHeader(out, "null"), 403},
		{"write without Origin", "POST", "/vscode/", editorHeader(out, ""), 403},
		{"API", "GET", "/api/projects", editorHeader(out, out.Editor.Origin), 404},
		{"register", "GET", prefix + "/register", editorHeader(out, out.Editor.Origin), 404},
		{"root", "GET", "/", editorHeader(out, out.Editor.Origin), 404},
		{"traversal", "GET", "/vscode/../api/projects", editorHeader(out, out.Editor.Origin), 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := h.request(tc.method, out.Editor.Origin+tc.path, tc.header)
			if r.StatusCode != tc.status {
				t.Fatalf("status=%d want=%d", r.StatusCode, tc.status)
			}
		})
	}
	if hits.Load() != before {
		t.Fatal("rejected editor request reached upstream")
	}
	// The editor cookie cannot authenticate to the main UI, even if renamed.
	for _, name := range []string{out.Cookie.Name, auth.CookieName(strings.TrimPrefix(h.srv.URL, "http://"))} {
		r, _ := h.request("GET", prefix, http.Header{"Cookie": {name + "=" + out.Cookie.Value}})
		if r.StatusCode != 401 {
			t.Fatal("editor credential authenticated to main UI")
		}
	}
	if r, _ := h.request("POST", out.Editor.Origin+"/vscode/", editorHeader(out, out.Editor.Origin)); r.StatusCode != 200 {
		t.Fatal("same-origin editor write refused")
	}
	c, _, err := websocket.Dial(h.ctx, strings.Replace(out.Editor.Origin, "http:", "ws:", 1)+"/vscode/socket", &websocket.DialOptions{HTTPClient: h.client, HTTPHeader: editorHeader(out, out.Editor.Origin)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	payload := []byte{0, 1, 255, 128}
	if err := c.Write(h.ctx, websocket.MessageBinary, payload); err != nil {
		t.Fatal(err)
	}
	if typ, data, err := c.Read(h.ctx); err != nil || typ != websocket.MessageBinary || !bytes.Equal(data, payload) {
		t.Fatalf("editor WebSocket: %v %v %v", typ, data, err)
	}
	_, directory = h.request("GET", prefix, nil)
	if !bytes.Contains(directory, []byte(out.Editor.Origin)) || bytes.Contains(directory, []byte(out.Cookie.Value)) || bytes.Contains(directory, []byte(tokenA)) {
		t.Fatal("public editor origin is missing or leaks a credential")
	}
	// Browser initiation returns public metadata while the native connection
	// alone receives the cookie installation instruction.
	r, body = h.request("POST", prefix+"/"+hostA+"/editor", nil)
	event := h.receive()
	if r.StatusCode != 200 || bytes.Contains(body, []byte(out.Cookie.Value)) || len(r.Header.Values("Set-Cookie")) != 0 || event.Type != "editor" || event.Cookie == nil {
		t.Fatal("browser editor response leaked cookie or native event is missing")
	}
	for _, target := range []string{"/api/projects", "http://evil.example/vscode/"} {
		r, _ := h.request("GET", out.Editor.Origin+"/vscode/redirect?target="+url.QueryEscape(target), editorHeader(out, out.Editor.Origin))
		if r.StatusCode != 502 {
			t.Fatal("editor redirect escaped its origin/path")
		}
	}
	if out := h.command(message{Op: "unregister", HostID: hostA}); !out.OK {
		t.Fatal(out.Message)
	}
	request, _ := http.NewRequestWithContext(h.ctx, "GET", out.Editor.Origin+"/vscode/", nil)
	request.Header = good
	if resp, err := h.client.Do(request); err == nil {
		resp.Body.Close()
		t.Fatal("editor listener survived host removal")
	}
	if _, _, err := c.Read(h.ctx); err == nil {
		t.Fatal("editor WebSocket survived host removal")
	}
}

func TestEditorExpiryAndRenewal(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "editor") })
	h.bind(hostA, a.URL, tokenA)
	first := h.openEditor(hostA)
	// Expire the cookie under its real synchronization rather than racing a
	// millisecond lifetime against a loaded CI worker's scheduling latency.
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	rt.mu.Lock()
	ed := rt.editor
	rt.mu.Unlock()
	ed.mu.Lock()
	ed.expires = time.Now().Add(-time.Second)
	ed.mu.Unlock()
	r, _ := h.request("GET", first.Editor.Origin+"/vscode/", editorHeader(first, first.Editor.Origin))
	if r.StatusCode != 401 {
		t.Fatal("expired editor cookie accepted")
	}
	second := h.openEditor(hostA)
	if second.Cookie.Value == first.Cookie.Value || second.Editor.Origin != first.Editor.Origin {
		t.Fatal("renewal must rotate credential on the same editor origin")
	}
	r, _ = h.request("GET", first.Editor.Origin+"/vscode/", editorHeader(first, first.Editor.Origin))
	if r.StatusCode != 401 {
		t.Fatal("old cookie survived renewal")
	}
	r, _ = h.request("GET", second.Editor.Origin+"/vscode/", editorHeader(second, second.Editor.Origin))
	if r.StatusCode != 200 {
		t.Fatal("renewed cookie refused")
	}
}

func TestEditorRefreshKeepsThePreviousCookieUntilItsOwnExpiry(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	a := upstream(t, tokenA, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "editor") })
	h.bind(hostA, a.URL, tokenA)
	first := h.openEditor(hostA)

	// A page renews before expiry so its loaded iframe never meets a gap. The
	// plain POST reuses the valid credential; refresh=1 rotates it.
	before := h.openEditor(hostA)
	if before.Cookie.Value != first.Cookie.Value || before.Editor.ExpiresAt != first.Editor.ExpiresAt {
		t.Fatal("a request inside the validity period must reuse the credential")
	}
	r, body := h.request("POST", prefix+"/"+hostA+"/editor?refresh=1", nil)
	event := h.receive()
	if r.StatusCode != 200 || event.Type != "editor" || event.Cookie == nil || event.Cookie.Value == first.Cookie.Value {
		t.Fatal("refresh must rotate the credential and deliver it only natively")
	}
	if bytes.Contains(body, []byte(event.Cookie.Value)) || len(r.Header.Values("Set-Cookie")) != 0 {
		t.Fatal("the browser response leaked the refreshed cookie")
	}
	if event.Editor.Origin != first.Editor.Origin {
		t.Fatal("refresh changed the editor origin")
	}
	// The replaced credential stays valid until its own deadline: requests an
	// already-loaded workbench sends while the new cookie is being installed
	// are not refused.
	for name, c := range map[string]*editorCookie{"old": first.Cookie, "new": event.Cookie} {
		status, _ := h.request("GET", event.Editor.Origin+"/vscode/", editorHeader(reply{Cookie: c}, event.Editor.Origin))
		if status.StatusCode != 200 {
			t.Fatalf("%s cookie refused during renewal overlap", name)
		}
	}
	// It never outlives that deadline.
	h.d.mu.Lock()
	rt := h.d.hosts[hostA]
	h.d.mu.Unlock()
	rt.mu.Lock()
	ed := rt.editor
	rt.mu.Unlock()
	ed.mu.Lock()
	ed.prevExpires = time.Now().Add(-time.Second)
	ed.mu.Unlock()
	if r, _ := h.request("GET", event.Editor.Origin+"/vscode/", editorHeader(first, event.Editor.Origin)); r.StatusCode != 401 {
		t.Fatal("the replaced cookie outlived its own expiry")
	}
	if r, _ := h.request("GET", event.Editor.Origin+"/vscode/", editorHeader(reply{Cookie: event.Cookie}, event.Editor.Origin)); r.StatusCode != 200 {
		t.Fatal("the refreshed cookie was refused")
	}
}

func TestRegistrationDisconnectClosesEditor(t *testing.T) {
	h := newHarness(t, Options{})
	h.bindLocal()
	a := upstream(t, tokenA, echoSocket)
	h.bind(hostA, a.URL, tokenA)
	out := h.openEditor(hostA)
	c, _, err := websocket.Dial(h.ctx, strings.Replace(out.Editor.Origin, "http:", "ws:", 1)+"/vscode/socket", &websocket.DialOptions{HTTPClient: h.client, HTTPHeader: editorHeader(out, out.Editor.Origin)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	h.native.CloseNow()
	if _, _, err := c.Read(h.ctx); err == nil {
		t.Fatal("editor stream survived native registration disconnect")
	}
	req, _ := http.NewRequestWithContext(h.ctx, "GET", out.Editor.Origin+"/vscode/", nil)
	req.Header = editorHeader(out, out.Editor.Origin)
	if resp, err := h.client.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("editor listener survived native registration disconnect")
	}
}
