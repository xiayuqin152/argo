package desktop

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/auth"
)

type route struct {
	id, name, kind string
	caps           []string
	owner          *session
	ctx            context.Context
	cancel         context.CancelFunc
	transport      *http.Transport
	headerTimeout  time.Duration

	mu               sync.Mutex
	address          string
	bearer           string
	browserCookie    string
	browserPageKey   string
	browserHandshake *browserSessionHandshake
	closed           bool
	conns            map[*routeConn]struct{}
}

func newRoute(d *Router, owner *session, m message, address string) *route {
	ctx, cancel := context.WithCancel(context.Background())
	rt := &route{id: m.HostID, name: m.Name, kind: m.Kind, caps: append([]string{}, m.Capabilities...),
		owner: owner, ctx: ctx, cancel: cancel, address: address, bearer: m.Bearer, conns: make(map[*routeConn]struct{}), headerTimeout: d.o.Timeout}
	rt.transport = &http.Transport{
		Proxy: nil, DisableKeepAlives: false,
		MaxIdleConns: 8, MaxIdleConnsPerHost: 8, IdleConnTimeout: 30 * time.Second,
		// Header deadlines are request-specific; a transport-wide timeout
		// would cut off long polls, uploads and synchronous business work.
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			ctx, cancel := context.WithCancel(ctx)
			stop := context.AfterFunc(rt.ctx, cancel)
			defer stop()
			defer cancel()
			conn, err := (&net.Dialer{Timeout: d.o.Timeout}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return rt.track(conn)
		},
	}
	return rt
}

func (rt *route) public() Host {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	state := "online"
	if rt.closed {
		state = "offline"
	}
	return Host{ID: rt.id, Name: rt.name, Kind: rt.kind, State: state, Capabilities: append([]string{}, rt.caps...)}
}

func (rt *route) online() bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return !rt.closed
}

func (rt *route) close() {
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return
	}
	rt.closed = true
	rt.bearer, rt.address, rt.browserCookie, rt.browserPageKey = "", "", "", ""
	rt.browserHandshake = nil
	connections := make([]*routeConn, 0, len(rt.conns))
	for conn := range rt.conns {
		connections = append(connections, conn)
	}
	rt.mu.Unlock()
	rt.cancel()
	for _, conn := range connections {
		conn.Close()
	}
	rt.transport.CloseIdleConnections()
}

type routeConn struct {
	net.Conn
	route *route
}

func (c *routeConn) Close() error {
	err := c.Conn.Close()
	c.route.mu.Lock()
	delete(c.route.conns, c)
	c.route.mu.Unlock()
	return err
}

func (rt *route) track(conn net.Conn) (net.Conn, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.closed {
		conn.Close()
		return nil, context.Canceled
	}
	c := &routeConn{Conn: conn, route: rt}
	rt.conns[c] = struct{}{}
	return c, nil
}

// streamWriter tracks local API and proxy hijacks as well as upstream sockets.
// Flush and Unwrap preserve direct http.Flusher assertions as well as
// ResponseController flushing and deadlines.
type streamWriter struct {
	http.ResponseWriter
	route *route
}

func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *streamWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *streamWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	tracked, err := w.route.track(conn)
	return tracked, rw, err
}

func stripCredentials(r *http.Request) {
	for name := range r.Header {
		lower := strings.ToLower(name)
		if lower == "cookie" || lower == "authorization" || lower == "forwarded" || strings.HasPrefix(lower, "x-forwarded-") || lower == strings.ToLower(auth.PageKeyHeader) {
			r.Header.Del(name)
		}
	}
	q := r.URL.Query()
	q.Del("t")
	q.Del(auth.PageKeyQuery)  // the local page key means nothing to another host
	q.Del(auth.MediaKeyQuery) // the local media key means nothing to another host
	r.URL.RawQuery = q.Encode()
}

var errLocation = errors.New("上游重定向超出当前宿主")

// location only accepts relative references inside the same host API.
// Relative API redirects get the host prefix, so a redirect cannot hit the
// local leaf API after leaving a remote host's route.
func location(value string, request *http.Request, hostID string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || u.Opaque != "" || strings.ContainsAny(value, "\\\r\n") {
		return "", errLocation
	}
	resolved := request.URL.ResolveReference(u)
	path := resolved.Path
	if !strings.HasPrefix(path, "/api/") || IsPath(path) || IsRetiredPath(path) {
		return "", errLocation
	}
	resolved.Scheme, resolved.Host = "", ""
	resolved.Path, resolved.RawPath = prefix+"/"+hostID+strings.TrimPrefix(path, "/api"), ""
	q := resolved.Query()
	q.Del("t")
	resolved.RawQuery = q.Encode()
	return resolved.String(), nil
}

var errBrowserSession = errors.New("无法验证目标宿主的用户会话")

func validPathSegment(s string) bool {
	return s != "" && s != "." && s != ".."
}

// needsRemoteBrowserSession matches ONLY the 5 non-approval BrowserSession-gated
// leaf endpoints. /api/agent-approvals/* is intentionally excluded so it retains
// its stricter native Swift WebKit main-frame loomApproval bridge.
func needsRemoteBrowserSession(r *http.Request) bool {
	p := r.URL.Path
	if p == "" || p[0] != '/' || path.Clean(p) != p || strings.ContainsAny(p, "\\\x00") {
		return false
	}
	switch p {
	case "/api/browser/grant":
		return r.Method == http.MethodPost || r.Method == http.MethodDelete
	case "/api/browser/evidence":
		return r.Method == http.MethodPost
	}
	if r.Method != http.MethodPost {
		return false
	}
	segs := strings.Split(p[1:], "/")
	if len(segs) == 6 {
		return segs[0] == "api" && segs[1] == "workspaces" && validPathSegment(segs[2]) &&
			segs[3] == "agents" && validPathSegment(segs[4]) && segs[5] == "dispatch"
	}
	if len(segs) == 8 {
		return segs[0] == "api" && segs[1] == "workspaces" && validPathSegment(segs[2]) &&
			segs[3] == "agents" && validPathSegment(segs[4]) && segs[5] == "dispatch" &&
			validPathSegment(segs[6]) && segs[7] == "link"
	}
	return false
}

// browserSessionHandshake merges concurrent remote session handshakes on one
// route. The leader performs GET /, fills the result and closes done; waiters
// select on it together with their own request context and route lifetime.
type browserSessionHandshake struct {
	done         chan struct{}
	cookieVal    string
	pageKey      string
	unauthorized bool
	err          error
}

// invalidateBrowserSession clears the cached cookie and page key when they
// still match the credentials a downstream request used.
func (rt *route) invalidateBrowserSession(staleCookie string) {
	rt.mu.Lock()
	if rt.browserCookie == staleCookie {
		rt.browserCookie, rt.browserPageKey = "", ""
	}
	rt.mu.Unlock()
}

// remoteBrowserSession obtains or reuses a route-owned browser session on the
// remote daemon without leaking local credentials or churn on web-sessions.json.
func (rt *route) remoteBrowserSession(ctx context.Context, address, bearer string) (cookieName, cookieVal, pageKey string, unauthorized bool, err error) {
	return rt.browserSession(ctx, address, bearer, false, "")
}

// refreshBrowserSession drops a rejected cached session and obtains a new one,
// joining any handshake already in flight for this route.
func (rt *route) refreshBrowserSession(ctx context.Context, address, bearer, staleCookie string) (cookieName, cookieVal, pageKey string, unauthorized bool, err error) {
	return rt.browserSession(ctx, address, bearer, true, staleCookie)
}

func (rt *route) browserSession(ctx context.Context, address, bearer string, refresh bool, staleCookie string) (cookieName, cookieVal, pageKey string, unauthorized bool, err error) {
	cookieName = auth.CookieName(address)
	for {
		rt.mu.Lock()
		if rt.closed {
			rt.mu.Unlock()
			return "", "", "", false, context.Canceled
		}
		if refresh {
			// Another request may already have replaced the rejected session:
			// reuse it instead of starting a second handshake.
			if rt.browserCookie != "" && rt.browserPageKey != "" && rt.browserCookie != staleCookie {
				cookieVal, pageKey = rt.browserCookie, rt.browserPageKey
				rt.mu.Unlock()
				return cookieName, cookieVal, pageKey, false, nil
			}
			if rt.browserCookie == staleCookie {
				rt.browserCookie, rt.browserPageKey = "", ""
			}
		} else if rt.browserCookie != "" && rt.browserPageKey != "" {
			cookieVal, pageKey = rt.browserCookie, rt.browserPageKey
			rt.mu.Unlock()
			return cookieName, cookieVal, pageKey, false, nil
		}
		if h := rt.browserHandshake; h != nil {
			rt.mu.Unlock()
			select {
			case <-h.done:
				if h.err == nil || h.unauthorized {
					return cookieName, h.cookieVal, h.pageKey, h.unauthorized, h.err
				}
				if ctx.Err() != nil {
					return "", "", "", false, ctx.Err()
				}
				if rt.ctx.Err() != nil {
					return "", "", "", false, context.Canceled
				}
				if errors.Is(h.err, context.Canceled) || errors.Is(h.err, context.DeadlineExceeded) {
					// The leader's request gave up; retry under this caller's ctx.
					continue
				}
				return "", "", "", false, h.err
			case <-ctx.Done():
				return "", "", "", false, ctx.Err()
			case <-rt.ctx.Done():
				return "", "", "", false, context.Canceled
			}
		}
		reqCookie := rt.browserCookie
		if refresh && staleCookie != "" {
			reqCookie = staleCookie
		}
		refresh = false
		h := &browserSessionHandshake{done: make(chan struct{})}
		rt.browserHandshake = h
		rt.mu.Unlock()

		nextCookie, nextPageKey, handshakeUnauthorized, handshakeErr := rt.handshake(ctx, address, bearer, reqCookie)

		rt.mu.Lock()
		if rt.browserHandshake == h {
			rt.browserHandshake = nil
		}
		if rt.closed {
			h.err = context.Canceled
		} else {
			switch {
			case handshakeUnauthorized:
				rt.browserCookie, rt.browserPageKey = "", ""
			case handshakeErr == nil:
				rt.browserCookie, rt.browserPageKey = nextCookie, nextPageKey
			}
			h.cookieVal, h.pageKey = nextCookie, nextPageKey
			h.unauthorized, h.err = handshakeUnauthorized, handshakeErr
		}
		close(h.done)
		rt.mu.Unlock()

		if rt.closed {
			return "", "", "", false, context.Canceled
		}
		return cookieName, nextCookie, nextPageKey, handshakeUnauthorized, handshakeErr
	}
}

// handshake performs the single GET /?t=<bearer> exchange with the remote
// daemon, validating its redirect fragment and Set-Cookie before use.
func (rt *route) handshake(ctx context.Context, address, bearer, reqCookie string) (nextCookie, pageKey string, unauthorized bool, err error) {
	cookieName := auth.CookieName(address)
	hctx, cancel := context.WithTimeout(ctx, rt.headerTimeout)
	defer cancel()

	handshakeURL := &url.URL{
		Scheme:   "http",
		Host:     address,
		Path:     "/",
		RawQuery: url.Values{"t": {bearer}}.Encode(),
	}
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, handshakeURL.String(), nil)
	if err != nil {
		return "", "", false, errBrowserSession
	}
	req.Header.Set("Origin", "http://"+address)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if reqCookie != "" {
		req.Header.Set("Cookie", cookieName+"="+reqCookie)
	}

	client := &http.Client{
		Transport: rt.transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		// Never return *url.Error raw: it contains handshakeURL with ?t=<bearer>.
		var network net.Error
		switch {
		case rt.ctx.Err() != nil:
			return "", "", false, context.Canceled
		case errors.Is(err, context.DeadlineExceeded), errors.Is(hctx.Err(), context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
			return "", "", false, context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			return "", "", false, context.Canceled
		default:
			return "", "", false, errBrowserSession
		}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusUnauthorized {
		return "", "", true, nil
	}
	if resp.StatusCode != http.StatusSeeOther {
		return "", "", false, errBrowserSession
	}

	loc := resp.Header.Get("Location")
	if loc == "" || strings.ContainsAny(loc, "\\\r\n") {
		return "", "", false, errBrowserSession
	}
	redirect, err := url.Parse(loc)
	if err != nil || redirect.IsAbs() || redirect.Scheme != "" || redirect.Host != "" || redirect.User != nil ||
		redirect.Opaque != "" || redirect.Path != "/" || redirect.RawQuery != "" || redirect.ForceQuery || redirect.Fragment == "" {
		return "", "", false, errBrowserSession
	}
	fields, err := url.ParseQuery(redirect.Fragment)
	if err != nil || len(fields) != 1 || len(fields["loom-key"]) != 1 {
		return "", "", false, errBrowserSession
	}
	pageKey = fields["loom-key"][0]
	if !auth.ValidToken(pageKey) {
		return "", "", false, errBrowserSession
	}

	nextCookie = reqCookie
	if len(resp.Header.Values("Set-Cookie")) > 0 {
		var issued *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == cookieName {
				if issued != nil {
					return "", "", false, errBrowserSession
				}
				issued = c
			}
		}
		if issued == nil || !issued.HttpOnly || issued.Path != "/" || (issued.Domain != "" && issued.Domain != "127.0.0.1") || issued.MaxAge < 0 || !auth.ValidToken(issued.Value) {
			return "", "", false, errBrowserSession
		}
		nextCookie = issued.Value
	}
	if !auth.ValidToken(nextCookie) {
		return "", "", false, errBrowserSession
	}
	return nextCookie, pageKey, false, nil
}

func (rt *route) proxy(w http.ResponseWriter, r *http.Request) {
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		failNotSent(w, 503, rt.id, "host_offline", "宿主已断线，请重新连接该宿主")
		return
	}
	address, bearer := rt.address, rt.bearer
	rt.mu.Unlock()
	ctx, cancel := context.WithCancelCause(r.Context())
	stop := context.AfterFunc(rt.ctx, func() { cancel(context.Canceled) })
	defer stop()
	defer cancel(nil)
	if rt.ctx.Err() != nil {
		failNotSent(w, 503, rt.id, "host_offline", "宿主已断线，请重新连接该宿主")
		return
	}
	useBrowserSession := auth.BrowserSession(r) && needsRemoteBrowserSession(r)
	var browserCookieName, browserCookie, browserPageKey string
	if useBrowserSession {
		var unauthorized bool
		var err error
		browserCookieName, browserCookie, browserPageKey, unauthorized, err = rt.remoteBrowserSession(ctx, address, bearer)
		if unauthorized {
			w.Header().Set("X-Loom-Remote-Host", rt.id)
			failNotSent(w, http.StatusUnauthorized, rt.id, "host_unauthorized", "目标宿主拒绝了连接凭据，请重新配对")
			return
		}
		if err != nil {
			status, code, message := 502, "host_unreachable", "无法连接目标宿主；检查远程网络后，在侧栏该宿主行点「重连」"
			switch {
			case rt.ctx.Err() != nil:
				status, code, message = 503, "host_offline", "宿主已断线，请重新连接该宿主"
			case errors.Is(err, context.DeadlineExceeded):
				status, code, message = 504, "host_timeout", "目标宿主响应超时；稍后重试，或检查远程网络"
			}
			failNotSent(w, status, rt.id, code, message)
			return
		}
	}
	// Connection acquisition is always bounded. For audited slow APIs the
	// leaf handler owns the business deadline once a connection is acquired.
	// All other requests retain one deadline for acquisition plus headers.
	headerTimer := time.AfterFunc(rt.headerTimeout, func() { cancel(context.DeadlineExceeded) })
	defer headerTimer.Stop()
	// A BrowserSession-gated request can be retried once when the cached remote
	// session expired. Buffer small bodies so that retry preserves the payload;
	// large bodies keep streaming and are never replayed.
	replayBody, replayable := bufferReplayBody(r, useBrowserSession)
	baseCtx := ctx
	newAttemptContext := func() context.Context {
		var acquisitions atomic.Uint32
		return httptrace.WithClientTrace(baseCtx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				// Transport may retry an idempotent request on a broken pooled
				// connection. GotConn runs before that connection is used: close
				// every second acquisition before any replay bytes can be sent.
				if acquisitions.Add(1) > 1 {
					info.Conn.Close()
					cancel(errors.New("禁止自动重放宿主请求"))
				}
				if slowResponse(r) {
					headerTimer.Stop()
				}
			},
		})
	}
	attemptCtx := newAttemptContext()
	usedBrowserCookie := browserCookie
	var transport http.RoundTripper = rt.transport
	var browserTransport *browserSessionTransport
	if useBrowserSession {
		browserTransport = &browserSessionTransport{
			base:       rt.transport,
			rt:         rt,
			address:    address,
			bearer:     bearer,
			cookieName: browserCookieName,
			baseCtx:    baseCtx,
			newAttempt: newAttemptContext,
			body:       replayBody,
			replayable: replayable,
			usedCookie: &usedBrowserCookie,
		}
		transport = browserTransport
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		// A negative interval flushes every write, including finite downloads.
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			stripCredentials(pr.Out)
			pr.Out.URL.Scheme, pr.Out.URL.Host = "http", address
			pr.Out.Host = address
			pr.Out.Header.Set("Origin", "http://"+address)
			if useBrowserSession {
				pr.Out.Header.Set("Cookie", browserCookieName+"="+browserCookie)
				pr.Out.Header.Set(auth.PageKeyHeader, browserPageKey)
				pr.Out.Header.Set("Sec-Fetch-Site", "same-origin")
			} else {
				pr.Out.Header.Set("Authorization", "Bearer "+bearer)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			headerTimer.Stop()
			resp.Header.Del("Set-Cookie")
			// A dev machine refused the shell's credential. The page must tell
			// this apart from the local router's own 401 (the page's access
			// token): only the former means "pair that machine again". The
			// header is set by the router, which is the only path that talks to
			// a dev machine; a direct page-host 401 has no header.
			if resp.StatusCode == http.StatusUnauthorized {
				if browserTransport != nil && browserTransport.guardRejected && !browserTransport.preserveSession {
					rt.invalidateBrowserSession(usedBrowserCookie)
				}
				resp.Header.Set("X-Loom-Remote-Host", rt.id)
			}
			if v := resp.Header.Get("Location"); v != "" {
				v, err := location(v, resp.Request, rt.id)
				if err != nil {
					return err
				}
				resp.Header.Set("Location", v)
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			status, code, message := 502, "host_unreachable", "无法连接目标宿主；检查远程网络后，在侧栏该宿主行点「重连」"
			var network net.Error
			switch {
			case rt.ctx.Err() != nil:
				status, code, message = 503, "host_offline", "宿主已断线，请重新连接该宿主"
			case errors.As(err, &network) && network.Timeout(), errors.Is(err, context.DeadlineExceeded), errors.Is(context.Cause(ctx), context.DeadlineExceeded):
				status, code, message = 504, "host_timeout", "目标宿主响应超时；稍后重试，或检查远程网络"
			case errors.Is(err, errLocation):
				code, message = "host_redirect_rejected", "目标宿主返回了不允许的重定向"
			}
			fail(w, status, rt.id, code, message)
		},
		// Errors above have structured, credential-free responses. Copy errors
		// already terminate the stream; do not log an upstream URL or token.
		ErrorLog: nil,
	}
	proxy.ServeHTTP(&streamWriter{ResponseWriter: w, route: rt}, r.WithContext(attemptCtx))
}

const maxBrowserSessionReplayBody = 8 << 20

// bufferReplayBody captures a small BrowserSession-gated request body so one
// deliberate retry after a rejected cached session can resend it. It returns
// nil/false when the body is absent, too large, or only readable once.
func bufferReplayBody(r *http.Request, enabled bool) ([]byte, bool) {
	if !enabled || r.Body == nil || r.Body == http.NoBody {
		return nil, false
	}
	if r.ContentLength > maxBrowserSessionReplayBody {
		return nil, false
	}
	original := r.Body
	data, err := io.ReadAll(io.LimitReader(original, maxBrowserSessionReplayBody+1))
	switch {
	case err != nil:
		r.Body = &prefixedBody{prefix: data, rest: original, err: err}
		return nil, false
	case len(data) > maxBrowserSessionReplayBody:
		r.Body = &prefixedBody{prefix: data, rest: original}
		return nil, false
	default:
		_ = original.Close()
		r.Body = io.NopCloser(bytes.NewReader(data))
		if r.ContentLength >= 0 {
			r.ContentLength = int64(len(data))
		}
		return data, true
	}
}

// prefixedBody replays the bytes read while probing a body, then continues
// with the rest (and the original read error when one occurred).
type prefixedBody struct {
	prefix []byte
	rest   io.ReadCloser
	err    error
}

func (b *prefixedBody) Read(p []byte) (int, error) {
	if len(b.prefix) > 0 {
		n := copy(p, b.prefix)
		b.prefix = b.prefix[n:]
		return n, nil
	}
	if b.err != nil {
		err := b.err
		b.err = nil
		return 0, err
	}
	return b.rest.Read(p)
}

func (b *prefixedBody) Close() error { return b.rest.Close() }

const maxGuard401Peek = 64 << 10

// restoredResponseBody replays a bounded peeked prefix before the untouched
// remainder and still closes the underlying response body.
type restoredResponseBody struct {
	io.Reader
	closer io.Closer
}

func (b *restoredResponseBody) Close() error { return b.closer.Close() }

// guardRejected401 reports whether resp is the remote auth.Guard's own 401.
// Guard rejects missing/invalid credentials, browser sessions and PageKeys
// with a JSON body carrying top-level "notSent": true, proving the request
// never reached a leaf handler. A leaf handler's business 401 does not carry
// that contract. The bounded peek restores resp.Body in every case so a
// response that is not retried reaches the client byte-for-byte.
func guardRejected401(resp *http.Response) bool {
	if resp == nil || resp.StatusCode != http.StatusUnauthorized || resp.Body == nil {
		return false
	}
	original := resp.Body
	peek, _ := io.ReadAll(io.LimitReader(original, maxGuard401Peek+1))
	resp.Body = &restoredResponseBody{
		Reader: io.MultiReader(bytes.NewReader(peek), original),
		closer: original,
	}
	if len(peek) > maxGuard401Peek {
		return false
	}
	var payload struct {
		NotSent bool `json:"notSent"`
	}
	if err := json.Unmarshal(peek, &payload); err != nil {
		return false
	}
	return payload.NotSent
}

// browserSessionTransport retries one request after the remote auth.Guard
// rejected the cached browser session with a notSent 401 (zero business
// side effects). A business 401 is never refreshed, replayed, or allowed to
// invalidate the valid cached session.
type browserSessionTransport struct {
	base       http.RoundTripper
	rt         *route
	address    string
	bearer     string
	cookieName string
	baseCtx    context.Context
	newAttempt func() context.Context
	body       []byte
	replayable bool
	usedCookie *string

	// Final 401 classification for ModifyResponse.
	guardRejected   bool
	preserveSession bool
}

func (t *browserSessionTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	if !guardRejected401(resp) {
		// The request passed auth.Guard and reached a leaf handler. Its
		// business 401 may follow a completed state change: never replay it
		// and keep the session Guard just accepted in the route cache.
		t.preserveSession = true
		return resp, nil
	}
	staleCookie := *t.usedCookie
	_, newCookie, newPageKey, unauthorized, refreshErr := t.rt.refreshBrowserSession(
		t.baseCtx, t.address, t.bearer, staleCookie)
	if refreshErr != nil || unauthorized {
		t.guardRejected = true
		return resp, nil
	}
	if req.Body != nil && req.Body != http.NoBody && req.ContentLength != 0 && !t.replayable {
		t.guardRejected = true
		return resp, nil
	}
	var body io.ReadCloser
	if req.Body != nil && req.Body != http.NoBody && req.ContentLength != 0 {
		body = io.NopCloser(bytes.NewReader(t.body))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()

	retryReq := req.Clone(t.newAttempt())
	retryReq.Header.Set("Cookie", t.cookieName+"="+newCookie)
	retryReq.Header.Set(auth.PageKeyHeader, newPageKey)
	retryReq.Body = body
	*t.usedCookie = newCookie
	retryResp, retryErr := t.base.RoundTrip(retryReq)
	if retryErr != nil {
		return nil, retryErr
	}
	if retryResp.StatusCode == http.StatusUnauthorized {
		if guardRejected401(retryResp) {
			t.guardRejected = true
		} else {
			// The replay reached a leaf handler; keep the refreshed session.
			t.preserveSession = true
		}
	}
	return retryResp, nil
}
