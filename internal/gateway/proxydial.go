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
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	xproxy "golang.org/x/net/proxy"

	"loom/internal/fetch"
)

// dialBrowserTarget is the dev-machine egress of a browser `connect` stream.
// It honors the same network setting as downloads (env/custom/off, with
// NO_PROXY); loopback connects directly. A proxy failure is returned immediately with its source
// so the Mac can show an error page instead of spinning.
func dialBrowserTarget(ctx context.Context, addr string) (net.Conn, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("目标地址无效：%v", err)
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
	if err := conn.SetDeadline(time.Now().Add(dialTimeout)); err != nil {
		return nil, err
	}
	target := net.JoinHostPort(host, strconv.Itoa(port))
	var req strings.Builder
	fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if pu.User != nil {
		user := pu.User.Username()
		password, _ := pu.User.Password()
		token := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
		fmt.Fprintf(&req, "Proxy-Authorization: Basic %s\r\n", token)
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		return nil, fmt.Errorf("写入 CONNECT 请求失败：%v", err)
	}
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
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
		return nil, fmt.Errorf("读取 CONNECT 响应头失败：%v", err)
	}
	if code != 200 {
		return nil, fmt.Errorf("代理拒绝 CONNECT：HTTP %d %s", code, httpStatusText(code))
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, err
	}
	ok = true
	return &bufferedConn{Conn: conn, r: br}, nil
}

// dialViaSOCKS5 opens a SOCKS5 tunnel. socks5h hands the hostname to the
// proxy; socks5 resolves it here first, matching curl's distinction. Both
// honor the proxy URL's username/password.
func dialViaSOCKS5(ctx context.Context, pu *url.URL, host string, port int) (net.Conn, error) {
	var auth *xproxy.Auth
	if pu.User != nil {
		auth = &xproxy.Auth{User: pu.User.Username()}
		auth.Password, _ = pu.User.Password()
	}
	forward := &net.Dialer{Timeout: dialTimeout}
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
	if cd, ok := d.(xproxy.ContextDialer); ok {
		return cd.DialContext(ctx, "tcp", target)
	}
	return d.Dial("tcp", target)
}

func httpStatusText(code int) string { return http.StatusText(code) }

// bufferedConn preserves bytes the CONNECT response reader buffered after the
// header block; the tunnel's first bytes may already be there.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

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
