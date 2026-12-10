package desktop

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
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

	mu      sync.Mutex
	address string
	bearer  string
	closed  bool
	conns   map[*routeConn]struct{}
	editor  *editor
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
	state, origin := "online", ""
	if rt.closed {
		state = "offline"
	}
	if rt.editor != nil {
		origin = rt.editor.origin
	}
	return Host{ID: rt.id, Name: rt.name, Kind: rt.kind, State: state, Capabilities: append([]string{}, rt.caps...), EditorOrigin: origin}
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
	rt.bearer, rt.address = "", ""
	connections := make([]*routeConn, 0, len(rt.conns))
	for conn := range rt.conns {
		connections = append(connections, conn)
	}
	ed := rt.editor
	rt.editor = nil
	rt.mu.Unlock()
	// Stop the editor origin before ending its streams: once a client sees a
	// stream end, that origin must already refuse new connections.
	if ed != nil {
		ed.close()
	}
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
// Unwrap lets ResponseController retain ordinary flushing and deadlines.
type streamWriter struct {
	http.ResponseWriter
	route *route
}

func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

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

// location only accepts relative references inside the same host API/editor.
// Relative API redirects get the host prefix, so a redirect cannot hit the
// local leaf API after leaving a remote host's route.
func location(value string, request *http.Request, hostID string, editor bool) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.IsAbs() || u.Host != "" || u.User != nil || u.Opaque != "" || strings.ContainsAny(value, "\\\r\n") {
		return "", errLocation
	}
	resolved := request.URL.ResolveReference(u)
	path := resolved.Path
	if editor {
		if !strings.HasPrefix(path, "/vscode/") {
			return "", errLocation
		}
	} else {
		if !strings.HasPrefix(path, "/api/") || IsPath(path) {
			return "", errLocation
		}
		path = prefix + "/" + hostID + strings.TrimPrefix(path, "/api")
	}
	resolved.Scheme, resolved.Host = "", ""
	resolved.Path, resolved.RawPath = path, ""
	q := resolved.Query()
	q.Del("t")
	resolved.RawQuery = q.Encode()
	return resolved.String(), nil
}

func (rt *route) proxy(w http.ResponseWriter, r *http.Request, isEditor bool) {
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
			if slowResponse(r, isEditor) {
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
			pr.Out.Header.Set("Authorization", "Bearer "+bearer)
			pr.Out.Header.Set("Origin", "http://"+address)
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
				resp.Header.Set("X-Loom-Remote-Host", rt.id)
			}
			if v := resp.Header.Get("Location"); v != "" {
				v, err := location(v, resp.Request, rt.id, isEditor)
				if err != nil {
					return err
				}
				resp.Header.Set("Location", v)
			}
			if isEditor {
				framePolicy(resp.Header, rt.owner.origin)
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
