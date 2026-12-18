package desktop

import (
	"bufio"
	"context"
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

	mu            sync.Mutex
	address       string
	bearer        string
	browserCookie string
	closed        bool
	conns         map[*routeConn]struct{}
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
	rt.bearer, rt.address, rt.browserCookie = "", "", ""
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

// remoteBrowserSession obtains or reuses a route-owned browser session on the
// remote daemon without leaking local credentials or churn on web-sessions.json.
func (rt *route) remoteBrowserSession(ctx context.Context, address, bearer string) (cookieName, cookieVal, pageKey string, unauthorized bool, err error) {
	cookieName = auth.CookieName(address)
	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return "", "", "", false, context.Canceled
	}
	reqCookie := rt.browserCookie
	rt.mu.Unlock()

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
		return "", "", "", false, errBrowserSession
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
			return "", "", "", false, context.Canceled
		case errors.Is(err, context.DeadlineExceeded), errors.Is(hctx.Err(), context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
			return "", "", "", false, context.DeadlineExceeded
		case errors.Is(err, context.Canceled):
			return "", "", "", false, context.Canceled
		default:
			return "", "", "", false, errBrowserSession
		}
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
	}()

	if resp.StatusCode == http.StatusUnauthorized {
		rt.mu.Lock()
		rt.browserCookie = ""
		rt.mu.Unlock()
		return "", "", "", true, nil
	}
	if resp.StatusCode != http.StatusSeeOther {
		return "", "", "", false, errBrowserSession
	}

	loc := resp.Header.Get("Location")
	if loc == "" || strings.ContainsAny(loc, "\\\r\n") {
		return "", "", "", false, errBrowserSession
	}
	redirect, err := url.Parse(loc)
	if err != nil || redirect.IsAbs() || redirect.Scheme != "" || redirect.Host != "" || redirect.User != nil ||
		redirect.Opaque != "" || redirect.Path != "/" || redirect.RawQuery != "" || redirect.ForceQuery || redirect.Fragment == "" {
		return "", "", "", false, errBrowserSession
	}
	fields, err := url.ParseQuery(redirect.Fragment)
	if err != nil || len(fields) != 1 || len(fields["loom-key"]) != 1 {
		return "", "", "", false, errBrowserSession
	}
	pageKey = fields["loom-key"][0]
	if !auth.ValidToken(pageKey) {
		return "", "", "", false, errBrowserSession
	}

	nextCookie := reqCookie
	if len(resp.Header.Values("Set-Cookie")) > 0 {
		var issued *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == cookieName {
				if issued != nil {
					return "", "", "", false, errBrowserSession
				}
				issued = c
			}
		}
		if issued == nil || !issued.HttpOnly || issued.Path != "/" || (issued.Domain != "" && issued.Domain != "127.0.0.1") || issued.MaxAge < 0 || !auth.ValidToken(issued.Value) {
			return "", "", "", false, errBrowserSession
		}
		nextCookie = issued.Value
	}
	if !auth.ValidToken(nextCookie) {
		return "", "", "", false, errBrowserSession
	}

	rt.mu.Lock()
	if rt.closed {
		rt.mu.Unlock()
		return "", "", "", false, context.Canceled
	}
	rt.browserCookie = nextCookie
	rt.mu.Unlock()
	return cookieName, nextCookie, pageKey, false, nil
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
	var acquisitions atomic.Uint32
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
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
	proxy := &httputil.ReverseProxy{
		Transport: rt.transport,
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
				if useBrowserSession {
					rt.mu.Lock()
					if rt.browserCookie == browserCookie {
						rt.browserCookie = ""
					}
					rt.mu.Unlock()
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
	proxy.ServeHTTP(&streamWriter{ResponseWriter: w, route: rt}, r.WithContext(ctx))
}
