package desktop

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
)

type editorInfo struct {
	Origin    string    `json:"origin"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// editorCookie is sent only over the Bearer-authenticated native channel.
// The native client installs it in WKHTTPCookieStore before loading an iframe.
type editorCookie struct {
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	Path     string    `json:"path"`
	HTTPOnly bool      `json:"httpOnly"`
	SameSite string    `json:"sameSite"`
	Expires  time.Time `json:"expires"`
}

type editor struct {
	mu      sync.Mutex
	origin  string
	host    string
	name    string
	token   string
	expires time.Time
	// prevToken/prevExpires keep the token a renewal is replacing valid until
	// its own expiry. A page renews shortly before expiry, while its iframe is
	// already loaded; accepting both values for that overlap means the workbench
	// never sees a 401 between the server rotating and WKHTTPCookieStore
	// receiving the new cookie. The previous credential never outlives its
	// original deadline.
	prevToken   string
	prevExpires time.Time
	server      *http.Server
	ln          net.Listener
	done        chan struct{}
}

// rotate replaces the current credential. force rotates even while the current
// one is still valid (a page renewing before expiry); otherwise an unexpired
// credential is reused as the contract says.
func (ed *editor) rotate(ttl time.Duration, force bool) error {
	now := time.Now()
	if !force && now.Before(ed.expires) {
		return nil
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	if ed.token != "" {
		if !force {
			// Expiry-triggered renewal: the old credential is already dead.
			ed.prevToken, ed.prevExpires = "", time.Time{}
		} else {
			ed.prevToken, ed.prevExpires = ed.token, ed.expires
		}
	}
	ed.token = hex.EncodeToString(raw[:])
	ed.expires = now.Add(ttl)
	return nil
}

func (ed *editor) accepts(value string, now time.Time) bool {
	if sameToken(value, ed.token) && now.Before(ed.expires) {
		return true
	}
	return ed.prevToken != "" && now.Before(ed.prevExpires) && sameToken(value, ed.prevToken)
}

func (d *Router) editor(rt *route, force bool) (*editorInfo, error) {
	rt.mu.Lock()
	if rt.closed || rt.kind != "remote" {
		rt.mu.Unlock()
		return nil, errors.New("只有已连接的远端宿主可以创建编辑器来源")
	}
	ed := rt.editor
	if ed == nil {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			rt.mu.Unlock()
			return nil, err
		}
		address := ln.Addr().String()
		_, port, _ := net.SplitHostPort(address)
		ed = &editor{origin: "http://" + address, host: address, name: "loom_editor_" + port, ln: ln, done: make(chan struct{})}
		ed.server = &http.Server{ReadHeaderTimeout: d.o.Timeout, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ed.serve(rt, w, r)
		})}
		rt.editor = ed
		go func() {
			defer close(ed.done)
			_ = ed.server.Serve(ln)
		}()
	}
	ed.mu.Lock()
	if err := ed.rotate(d.o.EditorTTL, force); err != nil {
		ed.mu.Unlock()
		rt.mu.Unlock()
		return nil, err
	}
	info := &editorInfo{Origin: ed.origin, ExpiresAt: ed.expires}
	cookie := &editorCookie{Name: ed.name, Value: ed.token, Path: "/vscode/", HTTPOnly: true, SameSite: "Strict", Expires: ed.expires}
	ed.mu.Unlock()
	rt.mu.Unlock()
	if err := rt.owner.send(reply{Type: "editor", HostID: rt.id, OK: true, Editor: info, Cookie: cookie}); err != nil {
		d.removeSession(rt.owner)
		return nil, errors.New("原生宿主登记连接已断开")
	}
	return info, nil
}

func (ed *editor) close() {
	ed.mu.Lock()
	ed.token, ed.prevToken = "", ""
	ed.mu.Unlock()
	_ = ed.server.Close()
	_ = ed.ln.Close()
	<-ed.done
}

func (ed *editor) serve(rt *route, w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if !strings.HasPrefix(r.URL.Path, "/vscode/") || path.Clean(r.URL.Path) != strings.TrimSuffix(r.URL.Path, "/") {
		fail(w, 404, rt.id, "editor_path_forbidden", "编辑器来源只提供 /vscode/ 路径")
		return
	}
	if r.Host != ed.host {
		fail(w, 403, rt.id, "editor_origin_invalid", "编辑器 Host 必须是登记的回环地址")
		return
	}
	origins := r.Header.Values("Origin")
	origin := r.Header.Get("Origin")
	upgrade := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	// Browser navigations and same-origin GET subresources may omit Origin.
	// Every supplied Origin, WebSocket and state-changing request is exact.
	if len(origins) > 1 || (origin != "" && origin != ed.origin) ||
		(origin == "" && (upgrade || (r.Method != http.MethodGet && r.Method != http.MethodHead))) {
		fail(w, 403, rt.id, "editor_origin_invalid", "编辑器请求的 Origin 不匹配")
		return
	}
	name := ed.name
	cookie, err := r.Cookie(name)
	if err != nil || r.URL.Query().Has("t") {
		fail(w, 401, rt.id, "editor_cookie_required", "编辑器需要有效的专用会话 Cookie")
		return
	}
	ed.mu.Lock()
	valid := ed.accepts(cookie.Value, time.Now())
	ed.mu.Unlock()
	if !valid {
		fail(w, 401, rt.id, "editor_cookie_required", "编辑器需要有效的专用会话 Cookie")
		return
	}
	rt.proxy(w, r, true)
}

func framePolicy(headers http.Header, parent string) {
	headers.Del("X-Frame-Options")
	for _, name := range []string{"Content-Security-Policy", "Content-Security-Policy-Report-Only"} {
		values := headers.Values(name)
		if len(values) == 0 && name == "Content-Security-Policy" {
			values = []string{""}
		}
		headers.Del(name)
		for _, value := range values {
			// A header can contain a comma-separated list of independent CSPs.
			// Keep every directive except frame-ancestors in each policy.
			for _, policy := range strings.Split(value, ",") {
				var directives []string
				for _, directive := range strings.Split(policy, ";") {
					fields := strings.Fields(directive)
					if len(fields) != 0 && !strings.EqualFold(fields[0], "frame-ancestors") {
						directives = append(directives, strings.TrimSpace(directive))
					}
				}
				directives = append(directives, "frame-ancestors "+parent)
				headers.Add(name, strings.Join(directives, "; "))
			}
		}
	}
}
