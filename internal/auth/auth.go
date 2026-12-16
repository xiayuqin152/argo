// Package auth guards loomd's HTTP surface.
//
// loomd listens on 127.0.0.1 of a machine other users share, so every request
// needs the private token from a 0600 file as a Bearer header, or a browser
// session: the HttpOnly SameSite=Strict cookie that GET /?t=<token> sets.
// The cookie holds a random session id (Sessions), never the token itself:
// cookies do not separate ports, so every other service on 127.0.0.1 the
// browser visits receives it. It is named after the Host port (loom_<port>),
// because the Mac shell tunnels each dev machine to its own local port.
//
// Such a service can replay the cookie without a browser, so the cookie is
// only half of a browser session (BG10-01):
//   - it is only taken from requests that carry the browser's fetch metadata
//     for this origin or the user (Sec-Fetch-Site same-origin or none; a
//     WebSocket handshake, which Chromium sends without it, needs Origin);
//   - every API request under /api/ (GET/HEAD reads as well as state-changing
//     methods) needs the page key in the X-Loom-Session header, and a
//     WebSocket under /api/ needs it in the pk query. The page key reaches the
//     page only in the #loom-key= fragment of the ?t= redirect, which no server
//     sees;
//   - narrow browser-native subresources under /api/ (<img>, <iframe>,
//     mermaid.js, and EventSource SSE streams) cannot send X-Loom-Session, so
//     they carry a separate media key (Sessions.MediaKey, fetched via
//     POST /api/auth/media-key with the page key) in the mk query. That key is
//     accepted only on that explicit GET/HEAD allowlist and never opens JSON
//     APIs, downloads, changes, WebSockets, or /vscode/;
//   - an embedded application (/vscode/) sends no header Loom chooses, so
//     every request under it, reads included, carries a key in its path:
//     /vscode/~<editor key>/… (EmbeddedKeyMark). That is a separate key
//     (Sessions.EditorKey, also in the fragment): code in the application
//     reads its own URL and must not learn the page key (SEC-L5). The
//     application's own server sees the path without it (internal/vscode).
//
// A ?t= query is only the token link that starts a session: no API request,
// WebSocket or state-changing request takes it (SEC-L5). A browser Origin
// must be this very origin.
// Every WebSocket upgrade must carry Origin http://<Host>: pages on other
// 127.0.0.1 ports are same-site, so SameSite=Strict still sends them the
// cookie on a cross-port WebSocket. The Host header must name loopback, which
// refuses DNS-rebinding pages that reach the port under a foreign name.
package auth

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
)

// CookieName is the session cookie for a Host header: loom_<port>, or loom
// when Host has no port.
func CookieName(host string) string {
	if _, port, err := net.SplitHostPort(host); err == nil && port != "" {
		return "loom_" + port
	}
	return "loom"
}

// LoadToken reads the token at path, creating a random one (mode 0600) when
// the file does not exist yet. A file other users can read, one owned by
// someone else, or one that does not hold 64 hex characters is refused, as is
// a path that exists but never becomes readable (a dangling symlink).
func LoadToken(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return "", err
		}
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		token := hex.EncodeToString(raw)
		created, err := createTokenFile(path, token)
		if err != nil {
			return "", err
		}
		if !created {
			return LoadToken(path) // another process published its complete token first
		}
		return token, nil
	}
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Mode().Perm()&0077 != 0 {
		return "", fmt.Errorf("口令文件 %s 对其他用户可读（权限 %v）；请执行 chmod 600", path, info.Mode().Perm())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return "", fmt.Errorf("口令文件 %s 属于其他用户", path)
	}
	token := strings.TrimSpace(string(b))
	if !ValidToken(token) {
		return "", fmt.Errorf("口令文件 %s 内容不是 64 位十六进制；删除它即可重新生成", path)
	}
	return token, nil
}

// createTokenFile publishes a complete, private file without replacing a
// concurrent creator's token. Hard links make this atomic on Linux and macOS.
func createTokenFile(path, token string) (created bool, err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, os.Remove(f.Name())) }()
	if _, err := f.WriteString(token + "\n"); err != nil {
		return false, errors.Join(err, f.Close())
	}
	if err := f.Sync(); err != nil {
		return false, errors.Join(err, f.Close())
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Link(f.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return false, err
		}
		// EEXIST says only that the name exists, not that it is a token the
		// caller can read: os.ReadFile just reported ErrNotExist, so a name
		// that is still not a regular file (a dangling symlink, as dotfiles
		// leave behind for a later step to fill) would fail the caller's
		// retry the same way forever. Refuse it as the error it is.
		info, statErr := os.Lstat(path)
		if statErr != nil {
			return false, nil // the name vanished meanwhile: retry as before
		}
		if !info.Mode().IsRegular() {
			if info.Mode()&os.ModeSymlink != 0 {
				target, readErr := os.Readlink(path)
				if readErr != nil {
					return false, fmt.Errorf("口令文件 %s 是悬空符号链接；请创建目标文件，或删除该链接后重试", path)
				}
				return false, fmt.Errorf("口令文件 %s 是指向 %s 的符号链接，但目标不存在；请创建目标文件，或删除该链接后重试", path, target)
			}
			return false, fmt.Errorf("口令文件 %s 已存在但不是普通文件（%v）；请删除它后重试", path, info.Mode())
		}
		return false, nil
	}
	return true, nil
}

// ValidToken reports whether s has the token format: 64 lowercase or
// uppercase hex characters.
func ValidToken(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// LocalHost reports whether a Host header names this machine's loopback.
// Host names are case-insensitive and may carry the root dot ("localhost.");
// a port must be 1–65535.
func LocalHost(host string) bool {
	if h, port, err := net.SplitHostPort(host); err == nil {
		if n, ok := parsePort(port); !ok || n < 1 || n > 65535 {
			return false
		}
		host = h
	}
	host = strings.ToLower(host)
	return host == "127.0.0.1" || host == "localhost" || host == "localhost." || host == "::1" || host == "[::1]"
}

func parsePort(s string) (int, bool) {
	if s == "" || len(s) > 5 {
		return 0, false
	}
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	return n, true
}

// Guard enforces the token on every request it wraps.
type Guard struct {
	token      string
	tokenBytes []byte
	sessions   *Sessions
	embedded   []string
	mediaSSE   map[string]struct{}
}

// New returns a guard for token whose browser sessions are sessions. Every
// guard in front of the same handler shares one Sessions.
func New(token string, sessions *Sessions) *Guard {
	return &Guard{token: token, tokenBytes: []byte(token), sessions: sessions}
}

// Embed marks path prefixes (like "/vscode/") served by an embedded
// application that this origin frames: their responses may be framed by the
// same origin and keep the caching headers the application sets. The token
// checks are the same as everywhere else.
func (g *Guard) Embed(prefixes ...string) *Guard {
	g.embedded = append(g.embedded, prefixes...)
	return g
}

// AllowMediaSSE registers exact /api/... SSE paths (such as manifest-declared
// extension event streams) that may authenticate with ?mk= when GET/HEAD
// requests ask for Accept: text/event-stream. Both direct /api/<path> and
// desktop-routed /api/hosts/<id>/<path> requests match the registered leaf.
func (g *Guard) AllowMediaSSE(paths ...string) *Guard {
	for _, p := range paths {
		if !validMediaSSEPath(p) {
			continue
		}
		if g.mediaSSE == nil {
			g.mediaSSE = make(map[string]struct{})
		}
		g.mediaSSE[p] = struct{}{}
	}
	return g
}

func validMediaSSEPath(p string) bool {
	if p == "" || !strings.HasPrefix(p, "/api/") || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00?#") {
		return false
	}
	if p == "/api/hosts" || strings.HasPrefix(p, "/api/hosts/") {
		return false
	}
	if p == EditorKeyPath || p == MediaKeyPath {
		return false
	}
	return true
}

// embeddedPrefix is the embedded prefix path is under, or "".
func (g *Guard) embeddedPrefix(path string) string {
	for _, p := range g.embedded {
		if strings.HasPrefix(path, p) {
			return p
		}
	}
	return ""
}

func (g *Guard) valid(candidate string) bool {
	return candidate != "" && subtle.ConstantTimeCompare([]byte(candidate), g.tokenBytes) == 1
}

// PageKeyHeader carries the page key of a browser session on API requests;
// PageKeyQuery carries it on WebSocket upgrades, which cannot send headers;
// MediaKeyQuery carries the narrow media key on allowed browser subresources
// (<img>, <iframe>, mermaid.js, EventSource) that cannot attach custom headers.
const (
	PageKeyHeader = "X-Loom-Session"
	PageKeyQuery  = "pk"
	MediaKeyQuery = "mk"
)

// browserSessionKey marks a request the guard authenticated as a browser page
// session rather than as the loomd token's bearer client.
type browserSessionKey struct{}

// BrowserSession reports whether r reached its handler through a browser page
// session: the HttpOnly session cookie, with the page key (or media key on
// allowed browser subresources). The key reaches the page only in its URL
// fragment, which no terminal or Agent has, so handlers that act for the user
// (not for whoever holds the token) require this. Bearer-token requests return
// false.
func BrowserSession(r *http.Request) bool {
	v, _ := r.Context().Value(browserSessionKey{}).(bool)
	return v
}

// EditorKeyPath answers a page its session's editor key (BG69-02).
// MediaKeyPath answers a page its session's media subresource key.
const (
	EditorKeyPath = "/api/auth/editor-key"
	MediaKeyPath  = "/api/auth/media-key"
)

// EmbeddedKeyMark starts the path segment that carries the page key under an
// embedded prefix: <prefix>~<page key>[/…].
const EmbeddedKeyMark = "~"

// embeddedKey returns the page key in the first segment under prefix, or "".
func embeddedKey(path, prefix string) string {
	rest, ok := strings.CutPrefix(path, prefix+EmbeddedKeyMark)
	if !ok {
		return ""
	}
	key, _, _ := strings.Cut(rest, "/")
	return key
}

// browserFetch reports whether a cookie may be taken from r: the browser's
// Sec-Fetch-Site says this origin or the user (address bar, the Mac shell's
// own navigation) started it. Requests from another port of 127.0.0.1 are
// "same-site", which SameSite=Strict does not keep the cookie from. Chromium
// sends no fetch metadata on a WebSocket handshake; there the Origin, which
// Wrap requires, says it.
func browserFetch(r *http.Request, upgrade bool) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
		return upgrade
	}
	return false
}

// trackedWriter hands a WebSocket a session opened to the session, which
// closes it once the session ends.
type trackedWriter struct {
	http.ResponseWriter
	sessions *Sessions
	id       string
}

func (w trackedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	return w.sessions.track(w.id, c), rw, nil
}

func (w trackedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	body := map[string]any{"error": msg}
	if status == http.StatusBadRequest || status == http.StatusUnauthorized || status == http.StatusForbidden {
		body["notSent"] = true
	}
	json.NewEncoder(w).Encode(body)
}

// websocket reports whether r asks to upgrade the HTTP connection (including
// WebSocket upgrades and any non-empty Upgrade protocol paired with
// Connection: upgrade across all header values).
func websocket(r *http.Request) bool {
	if !headerHas(r.Header.Values("Connection"), "upgrade") {
		return false
	}
	for _, v := range r.Header.Values("Upgrade") {
		if v != "" {
			return true
		}
	}
	return false
}

func headerHas(values []string, token string) bool {
	for _, value := range values {
		for _, part := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func singleSegmentBetween(p, prefix, suffix string) bool {
	rest, ok := strings.CutPrefix(p, prefix)
	if !ok {
		return false
	}
	seg, ok := strings.CutSuffix(rest, suffix)
	if !ok || seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "/") {
		return false
	}
	return true
}

type mediaSubresourceKind uint8

const (
	mediaSubresourceNone mediaSubresourceKind = iota
	mediaSubresourceStatic
	mediaSubresourceSSE
)

// mediaSubresourceKind classifies whether r targets one of the narrow GET/HEAD
// browser subresource endpoints (<img>, <iframe>, mermaid.js, EventSource)
// that cannot send X-Loom-Session and therefore may authenticate with ?mk=.
func (g *Guard) mediaSubresourceKind(r *http.Request) mediaSubresourceKind {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return mediaSubresourceNone
	}
	p := r.URL.Path
	if p == "" || p[0] != '/' || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00") {
		return mediaSubresourceNone
	}
	leaf := p
	if tail, ok := strings.CutPrefix(p, "/api/hosts/"); ok {
		hostSeg, rest, hasRest := strings.Cut(tail, "/")
		if !hasRest || hostSeg == "" || hostSeg == "." || hostSeg == ".." || rest == "" {
			return mediaSubresourceNone
		}
		leaf = "/api/" + rest
	}
	switch leaf {
	case "/api/image", "/api/artifact", "/api/files/mermaid.js":
		return mediaSubresourceStatic
	case "/api/review/events", "/api/cleanup/events":
		if headerHas(r.Header.Values("Accept"), "text/event-stream") {
			return mediaSubresourceSSE
		}
		return mediaSubresourceNone
	}
	if singleSegmentBetween(leaf, "/api/terminals/", "/chat/image") ||
		singleSegmentBetween(leaf, "/api/checkpoints/", "/image") {
		return mediaSubresourceStatic
	}
	if _, ok := g.mediaSSE[leaf]; ok {
		if headerHas(r.Header.Values("Accept"), "text/event-stream") {
			return mediaSubresourceSSE
		}
		return mediaSubresourceNone
	}
	return mediaSubresourceNone
}

// sseOnlyWriter enforces that 2xx responses on ?mk=-authenticated SSE routes
// carry Content-Type: text/event-stream (defense in depth against a
// misconfigured or non-streaming handler leaking JSON/HTML under the media
// key). It implements both http.Flusher and Unwrap() so direct type assertions
// and http.NewResponseController(w).Flush() both work cleanly.
type sseOnlyWriter struct {
	http.ResponseWriter
	wroteHeader bool
	blocked     bool
}

func isEventStreamContentType(ct string) bool {
	if ct == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && strings.EqualFold(mt, "text/event-stream")
}

func (w *sseOnlyWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.wroteHeader = true
	if (status == http.StatusSwitchingProtocols || (status >= 200 && status < 300)) && !isEventStreamContentType(w.Header().Get("Content-Type")) {
		w.blocked = true
		h := w.Header()
		h.Del("Content-Length")
		h.Del("Content-Encoding")
		h.Del("Content-Disposition")
		h.Del("ETag")
		h.Del("Last-Modified")
		h.Del("Accept-Ranges")
		fail(w.ResponseWriter, http.StatusForbidden, "媒体密钥仅允许事件流响应")
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *sseOnlyWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.blocked {
		return len(p), nil
	}
	return w.ResponseWriter.Write(p)
}

func (w *sseOnlyWriter) Flush() {
	if w.blocked {
		return
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
		if w.blocked {
			return
		}
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *sseOnlyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Wrap returns next behind the token checks.
func (g *Guard) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		embedded := g.embeddedPrefix(r.URL.Path)
		if embedded != "" {
			h.Set("X-Frame-Options", "SAMEORIGIN")
		} else {
			h.Set("X-Frame-Options", "DENY")
			h.Set("Cache-Control", "no-store")
		}
		if !LocalHost(r.Host) {
			fail(w, http.StatusForbidden, "拒绝访问：Host 必须是本地回环地址")
			return
		}
		origin := r.Header.Get("Origin")
		if origin != "" && origin != "http://"+r.Host {
			fail(w, http.StatusForbidden, "拒绝跨站请求")
			return
		}
		upgrade := websocket(r)
		if upgrade && origin == "" {
			fail(w, http.StatusForbidden, "拒绝 WebSocket 请求：缺少 Origin")
			return
		}
		bearer := ""
		if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			bearer = strings.TrimSpace(v)
		}
		header := g.valid(bearer)
		cookieName := ""
		cookie := ""
		session := false
		if !header && browserFetch(r, upgrade) && len(r.Header["Cookie"]) > 0 {
			cookieName = CookieName(r.Host)
			if c, err := r.Cookie(cookieName); err == nil {
				cookie = c.Value
			}
			if cookie != "" && g.sessions.Valid(cookie) {
				session = true
				r = r.WithContext(context.WithValue(r.Context(), browserSessionKey{}, true))
			}
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead:
		default:
			// State-changing: header, or a keyed cookie with the browser's
			// same-origin Origin.
			if header {
				if len(g.embedded) > 0 && r.URL.Path == EditorKeyPath {
					fail(w, http.StatusBadRequest, "编辑器密钥只给浏览器会话")
					return
				}
				if r.URL.Path == MediaKeyPath {
					fail(w, http.StatusBadRequest, "媒体密钥只给浏览器会话")
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			if !session {
				fail(w, http.StatusUnauthorized, "需要访问口令")
				return
			}
			if origin == "" {
				fail(w, http.StatusForbidden, "拒绝请求：缺少 Origin")
				return
			}
			var keyed bool
			if embedded != "" {
				keyed = g.sessions.editorKeyOK(cookie, embeddedKey(r.URL.Path, embedded))
			} else {
				key := r.Header.Get(PageKeyHeader)
				if upgrade {
					key = r.URL.Query().Get(PageKeyQuery)
				}
				keyed = g.sessions.pageKeyOK(cookie, key)
			}
			if !keyed {
				fail(w, http.StatusUnauthorized, "缺少页面密钥：请重新打开页面（/?t=<口令>）")
				return
			}
			if len(g.embedded) > 0 && r.URL.Path == EditorKeyPath {
				// A page that kept only its page key (saved before editor
				// keys) gets the editor key of its session (BG69-02).
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				json.NewEncoder(w).Encode(map[string]string{"key": g.sessions.EditorKey(cookie)})
				return
			}
			if r.URL.Path == MediaKeyPath {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				json.NewEncoder(w).Encode(map[string]string{"key": g.sessions.MediaKey(cookie)})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if header {
			next.ServeHTTP(w, r)
			return
		}
		if session {
			if embedded != "" {
				if !g.sessions.editorKeyOK(cookie, embeddedKey(r.URL.Path, embedded)) {
					fail(w, http.StatusUnauthorized, "缺少页面密钥：请重新打开页面（/?t=<口令>）")
					return
				}
				if upgrade {
					next.ServeHTTP(trackedWriter{ResponseWriter: w, sessions: g.sessions, id: cookie}, r)
					return
				}
			} else if upgrade {
				if g.sessions.pageKeyOK(cookie, r.URL.Query().Get(PageKeyQuery)) {
					next.ServeHTTP(trackedWriter{ResponseWriter: w, sessions: g.sessions, id: cookie}, r)
					return
				}
				fail(w, http.StatusUnauthorized, "缺少页面密钥：请重新打开页面（/?t=<口令>）")
				return
			} else if strings.HasPrefix(r.URL.Path, "/api/") {
				if g.sessions.pageKeyOK(cookie, r.Header.Get(PageKeyHeader)) {
					next.ServeHTTP(w, r)
					return
				}
				if kind := g.mediaSubresourceKind(r); kind != mediaSubresourceNone && g.sessions.mediaKeyOK(cookie, r.URL.Query().Get(MediaKeyQuery)) {
					if kind == mediaSubresourceSSE {
						next.ServeHTTP(&sseOnlyWriter{ResponseWriter: w}, r)
						return
					}
					next.ServeHTTP(w, r)
					return
				}
				fail(w, http.StatusUnauthorized, "缺少页面密钥：请重新打开页面（/?t=<口令>）")
				return
			}
		}
		// A token link always ends in the redirect that hands the page its
		// key, also for a page that still has a session (one from before
		// page keys, or whose stored key is gone).
		query := ""
		if raw := r.URL.RawQuery; raw != "" && (strings.Contains(raw, "t=") || strings.IndexByte(raw, '%') >= 0) {
			query = r.URL.Query().Get("t")
		}
		link := !upgrade && !strings.HasPrefix(r.URL.Path, "/api/") && g.valid(query)
		if session && !upgrade && !link {
			next.ServeHTTP(w, r)
			return
		}
		// ?t= is only the page's token link: never an API request or a
		// WebSocket (SEC-L5), whose URLs end up in more places than a
		// one-time redirect.
		switch {
		case link:
		case session:
			fail(w, http.StatusUnauthorized, "缺少页面密钥：请重新打开页面（/?t=<口令>）")
			return
		case g.valid(query):
			fail(w, http.StatusUnauthorized, "接口和 WebSocket 请用 Authorization: Bearer 或会话 Cookie")
			return
		default:
			fail(w, http.StatusUnauthorized, "需要访问口令：用 argo token 取得口令后打开 http://127.0.0.1:<端口>/?t=<口令>")
			return
		}
		// The page key travels in the fragment, which the browser keeps
		// for the page and never sends to a server.
		id := cookie
		if !session {
			var err error
			if id, err = g.sessions.Issue(); err != nil {
				fail(w, http.StatusInternalServerError, "无法创建浏览器会话："+err.Error())
				return
			}
			if cookieName == "" {
				cookieName = CookieName(r.Host)
			}
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: id, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		}
		clean := *r.URL
		q := clean.Query()
		q.Del("t")
		clean.RawQuery = q.Encode()
		linkURL := clean.RequestURI() + "#loom-key=" + g.sessions.PageKey(id)
		if len(g.embedded) > 0 {
			linkURL += "&loom-editor=" + g.sessions.EditorKey(id)
		}
		http.Redirect(w, r, linkURL, http.StatusSeeOther)
	})
}
