package gateway

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	xproxy "golang.org/x/net/proxy"

	"loom/internal/fetch"
)

const maxConnectResponse = 64 << 10

// validConnectHost accepts bare IPv4/IPv6 literals (without zone suffixes) or
// ASCII hostnames of 1..255 bytes drawn from [A-Za-z0-9._-]. Rejecting CR, LF,
// whitespace, control characters, and IPv6 zones prevents HTTP CONNECT header
// injection and request smuggling.
func validConnectHost(host string) bool {
	if host == "" || len(host) > 255 {
		return false
	}
	for i := 0; i < len(host); i++ {
		if host[i] <= 0x20 || host[i] >= 0x7f {
			return false
		}
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	for i := 0; i < len(host); i++ {
		b := host[i]
		isAlpha := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
		isDigit := b >= '0' && b <= '9'
		if !isAlpha && !isDigit && b != '.' && b != '-' && b != '_' {
			return false
		}
	}
	return true
}

// dialBrowserTarget is the dev-machine egress of a browser `connect` stream.
// It honors the same network setting as downloads (env/custom/off, with
// NO_PROXY); loopback connects directly. A proxy failure is returned immediately with its source
// so the Mac can show an error page instead of spinning.
func dialBrowserTarget(ctx context.Context, addr string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("目标地址无效：%v", err)
	}
	if !validConnectHost(host) {
		return nil, fmt.Errorf("目标主机名无效：%q", host)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return nil, fmt.Errorf("目标端口无效：%s", portText)
	}
	pu, via, err := fetch.ProxyForTarget(host, port)
	if err != nil {
		return nil, fmt.Errorf("读取代理配置失败：%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if pu == nil {
		return (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", addr)
	}
	conn, err := dialThroughProxy(ctx, pu, host, port)
	if err != nil {
		return nil, fmt.Errorf("经 %s 连接 %s 失败：%w", via, addr, err)
	}
	return conn, nil
}

func dialThroughProxy(ctx context.Context, pu *url.URL, host string, port int) (net.Conn, error) {
	switch pu.Scheme {
	case "http", "https":
		return dialViaHTTPConnect(ctx, pu, host, port)
	case "socks5", "socks5h":
		return dialViaSOCKS5(ctx, pu, host, port)
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q", pu.Scheme)
	}
}

func proxyAddress(pu *url.URL, fallback string) string {
	if pu.Port() != "" {
		return pu.Host
	}
	return net.JoinHostPort(pu.Hostname(), fallback)
}

// dialViaHTTPConnect opens an HTTP/HTTPS proxy tunnel with CONNECT. TLS to an
// https proxy is verified normally; the tunneled target is the caller's own
// TLS session and is never terminated here.
func dialViaHTTPConnect(ctx context.Context, pu *url.URL, host string, port int) (net.Conn, error) {
	if !validConnectHost(host) {
		return nil, fmt.Errorf("目标主机名无效：%q", host)
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("目标端口无效：%d", port)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fallback := "80"
	if pu.Scheme == "https" {
		fallback = "443"
	}
	proxyAddr := proxyAddress(pu, fallback)
	conn, err := (&net.Dialer{Timeout: dialTimeout}).DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, fmt.Errorf("连接代理 %s 失败：%v", proxyAddr, err)
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	if pu.Scheme == "https" {
		tc := tls.Client(conn, &tls.Config{ServerName: pu.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tc.HandshakeContext(ctx); err != nil {
			return nil, fmt.Errorf("代理 %s 的 TLS 握手失败：%v", proxyAddr, err)
		}
		conn = tc
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(dialTimeout)
	if d, hasDeadline := ctx.Deadline(); hasDeadline && d.Before(deadline) {
		deadline = d
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, err
	}
	cancelled := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(cancelled)
		_ = conn.SetDeadline(time.Unix(1, 0))
	})
	var stopOnce sync.Once
	var stopped bool
	stopCancel := func() bool {
		stopOnce.Do(func() {
			stopped = stop()
			if !stopped {
				<-cancelled
			}
		})
		return stopped
	}
	defer stopCancel()

	target := net.JoinHostPort(host, strconv.Itoa(port))
	var req strings.Builder
	fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if pu.User != nil {
		user := pu.User.Username()
		password, _ := pu.User.Password()
		if strings.ContainsAny(user, "\r\n\x00") || strings.ContainsAny(password, "\r\n\x00") {
			return nil, fmt.Errorf("代理认证凭据包含非法控制字符")
		}
		token := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
		fmt.Fprintf(&req, "Proxy-Authorization: Basic %s\r\n", token)
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("写入 CONNECT 请求失败：%v", err)
	}
	lr := &io.LimitedReader{R: conn, N: maxConnectResponse + 1}
	br := bufio.NewReader(lr)
	line, err := br.ReadString('\n')
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lr.N == 0 {
			return nil, fmt.Errorf("代理 CONNECT 响应超过 %d 字节上限", maxConnectResponse)
		}
		return nil, fmt.Errorf("读取 CONNECT 响应失败：%v", err)
	}
	fields := strings.Fields(strings.TrimSpace(line))
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return nil, fmt.Errorf("代理返回了无效的 CONNECT 响应：%q", truncateLine(line))
	}
	code, err := strconv.Atoi(fields[1])
	if err != nil {
		return nil, fmt.Errorf("代理返回了无效的 CONNECT 状态：%q", truncateLine(line))
	}
	tp := textproto.NewReader(br)
	if _, err := tp.ReadMIMEHeader(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lr.N == 0 {
			return nil, fmt.Errorf("代理 CONNECT 响应头超过 %d 字节上限", maxConnectResponse)
		}
		return nil, fmt.Errorf("读取 CONNECT 响应头失败：%v", err)
	}
	consumed := (maxConnectResponse + 1) - lr.N - int64(br.Buffered())
	if consumed > maxConnectResponse {
		return nil, fmt.Errorf("代理 CONNECT 响应超过 %d 字节上限", maxConnectResponse)
	}
	if code != 200 {
		return nil, fmt.Errorf("代理拒绝 CONNECT：HTTP %d %s", code, httpStatusText(code))
	}
	var rest []byte
	if n := br.Buffered(); n > 0 {
		rest = make([]byte, n)
		if _, err := io.ReadFull(br, rest); err != nil {
			return nil, err
		}
	}
	if !stopCancel() {
		return nil, ctx.Err()
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	ok = true
	if len(rest) == 0 {
		return conn, nil
	}
	return &bufferedConn{Conn: conn, rest: rest}, nil
}

// captureDialer wraps *net.Dialer to record the underlying transport net.Conn
// dialed for a SOCKS5 tunnel while implementing both xproxy.Dialer and
// xproxy.ContextDialer so xproxy.SOCKS5 invokes DialContext directly.
type captureDialer struct {
	*net.Dialer
	conn net.Conn
}

func (d *captureDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := d.Dialer.DialContext(ctx, network, addr)
	if err == nil {
		d.conn = c
	}
	return c, err
}

func (d *captureDialer) Dial(network, addr string) (net.Conn, error) {
	c, err := d.Dialer.Dial(network, addr)
	if err == nil {
		d.conn = c
	}
	return c, err
}

// halfCloseConn restores CloseWrite on a wrapped net.Conn (such as x/net's
// *socks.Conn) when the underlying transport supports half-close.
type halfCloseConn struct {
	net.Conn
	closeWrite func() error
}

func (c *halfCloseConn) CloseWrite() error { return c.closeWrite() }

// dialViaSOCKS5 opens a SOCKS5 tunnel. socks5h hands the hostname to the
// proxy; socks5 resolves it here first, matching curl's distinction. Both
// honor the proxy URL's username/password.
func dialViaSOCKS5(ctx context.Context, pu *url.URL, host string, port int) (net.Conn, error) {
	var auth *xproxy.Auth
	if pu.User != nil {
		auth = &xproxy.Auth{User: pu.User.Username()}
		auth.Password, _ = pu.User.Password()
	}
	forward := &captureDialer{Dialer: &net.Dialer{Timeout: dialTimeout}}
	d, err := xproxy.SOCKS5("tcp", proxyAddress(pu, "1080"), auth, forward)
	if err != nil {
		return nil, err
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))
	if pu.Scheme == "socks5" && net.ParseIP(host) == nil {
		lookupCtx, cancel := context.WithTimeout(ctx, dialTimeout)
		ips, err := net.DefaultResolver.LookupHost(lookupCtx, host)
		cancel()
		if err != nil {
			return nil, fmt.Errorf("SOCKS5 本地解析 %s 失败（socks5h 会交给代理解析）：%v", host, err)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("SOCKS5 本地解析 %s 没有结果", host)
		}
		target = net.JoinHostPort(ips[0], strconv.Itoa(port))
	}
	var conn net.Conn
	if cd, ok := d.(xproxy.ContextDialer); ok {
		conn, err = cd.DialContext(ctx, "tcp", target)
	} else {
		conn, err = d.Dial("tcp", target)
	}
	if err != nil {
		return nil, err
	}
	if _, ok := conn.(interface{ CloseWrite() error }); !ok {
		if cw, ok := forward.conn.(interface{ CloseWrite() error }); ok {
			return &halfCloseConn{Conn: conn, closeWrite: cw.CloseWrite}, nil
		}
	}
	return conn, nil
}

func httpStatusText(code int) string { return http.StatusText(code) }

// bufferedConn preserves bytes the CONNECT response reader buffered after the
// header block; the tunnel's first bytes may already be there.
type bufferedConn struct {
	net.Conn
	rest []byte
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	if len(c.rest) > 0 {
		n := copy(p, c.rest)
		c.rest = c.rest[n:]
		if len(c.rest) == 0 {
			c.rest = nil
		}
		return n, nil
	}
	return c.Conn.Read(p)
}

// CloseWrite keeps Pipe's half-close behavior; without it a CONNECT tunnel
// would be fully closed as soon as one direction ended.
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func truncateLine(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 120 {
		return s[:120] + "…"
	}
	return s
}
