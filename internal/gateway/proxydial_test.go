package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func cleanProxyEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy", "HTTP_PROXY", "http_proxy"} {
		t.Setenv(k, "")
	}
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	return ln
}

func echoOnce(t *testing.T, ln net.Listener) {
	t.Helper()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(c, c)
	}()
}

func pipeBoth(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		if c, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = c.CloseWrite()
		}
	}
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
}

func TestBrowserConnectUsesHTTPProxy(t *testing.T) {
	cleanProxyEnv(t)
	target := listen(t)
	echoOnce(t, target)
	targetPort := target.Addr().(*net.TCPAddr).Port

	proxy := listen(t)
	var mu sync.Mutex
	var seen string
	go func() {
		c, err := proxy.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil {
			return
		}
		mu.Lock()
		seen = req.Method + " " + req.RequestURI + " " + req.Proto
		mu.Unlock()
		if req.Method != http.MethodConnect {
			fmt.Fprint(c, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
			return
		}
		up, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)))
		if err != nil {
			fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			return
		}
		defer up.Close()
		fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		pipeBoth(c, up)
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

	conn, err := dialBrowserTarget(context.Background(), "target.test:"+strconv.Itoa(targetPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("tunnel echo = %q %v", buf, err)
	}
	mu.Lock()
	got := seen
	mu.Unlock()
	if got != "CONNECT target.test:"+strconv.Itoa(targetPort)+" HTTP/1.1" {
		t.Fatalf("proxy saw %q", got)
	}
}

func TestBrowserConnectProxyHalfClose(t *testing.T) {
	cleanProxyEnv(t)
	target := listen(t)
	go func() {
		c, err := target.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.ReadAll(c) // waits for the tunnel's half-close
		_, _ = io.WriteString(c, "after-eof")
	}()
	targetPort := target.Addr().(*net.TCPAddr).Port
	proxy := listen(t)
	go func() {
		c, err := proxy.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		up, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)))
		if err != nil {
			return
		}
		defer up.Close()
		fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		pipeBoth(c, up)
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())
	conn, err := dialBrowserTarget(context.Background(), "half.test:"+strconv.Itoa(targetPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "request"); err != nil {
		t.Fatal(err)
	}
	cw, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("proxy tunnel has no half-close")
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, len("after-eof"))
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "after-eof" {
		t.Fatalf("reply after half-close = %q %v", buf, err)
	}
}

func TestBrowserConnectUsesCustomConfigMode(t *testing.T) {
	cleanProxyEnv(t)
	target := listen(t)
	echoOnce(t, target)
	targetPort := target.Addr().(*net.TCPAddr).Port
	proxy := listen(t)
	go func() {
		c, err := proxy.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		up, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)))
		if err != nil {
			return
		}
		defer up.Close()
		fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		pipeBoth(c, up)
	}()
	// A broken environment proxy must be ignored in custom mode.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"gateway":{"listen":"127.0.0.1:0"},"network":{"mode":"custom","proxy":"http://%s"}}`, proxy.Addr())
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	conn, err := dialBrowserTarget(context.Background(), "custom.test:"+strconv.Itoa(targetPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "m"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "m" {
		t.Fatalf("custom-mode echo = %q %v", buf, err)
	}
}

func TestBrowserConnectLoopbackStaysDirect(t *testing.T) {
	cleanProxyEnv(t)
	target := listen(t)
	echoOnce(t, target)
	// A proxy that would fail the test if it were used.
	bad := listen(t)
	go func() {
		c, err := bad.Accept()
		if err == nil {
			c.Close()
		}
	}()
	t.Setenv("HTTPS_PROXY", "http://"+bad.Addr().String())
	conn, err := dialBrowserTarget(context.Background(), target.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "ok"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ok" {
		t.Fatalf("loopback direct = %q %v", buf, err)
	}
}

func TestBrowserConnectProxyRefusalIsImmediate(t *testing.T) {
	cleanProxyEnv(t)
	proxy := listen(t)
	go func() {
		c, err := proxy.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		if _, err := http.ReadRequest(br); err != nil {
			return
		}
		fmt.Fprint(c, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\n\r\n")
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())
	start := time.Now()
	_, err := dialBrowserTarget(context.Background(), "outside.test:443")
	if err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("proxy refusal = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("refusal took %s", elapsed)
	}
}

// socksProxy is a minimal SOCKS5 server: no auth, CONNECT to the recorded
// target through a mapper. It reports the request address type and host.
func socksProxy(t *testing.T, ln net.Listener, mapTarget func(host string, port int) string) <-chan string {
	t.Helper()
	seen := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 5 {
			return
		}
		methods := make([]byte, int(hdr[1]))
		if _, err := io.ReadFull(c, methods); err != nil {
			return
		}
		if _, err := c.Write([]byte{5, 0}); err != nil {
			return
		}
		req := make([]byte, 4)
		if _, err := io.ReadFull(c, req); err != nil || req[0] != 5 || req[1] != 1 {
			return
		}
		var host string
		switch req[3] {
		case 1:
			b := make([]byte, 4)
			if _, err := io.ReadFull(c, b); err != nil {
				return
			}
			host = net.IP(b).String()
		case 3:
			l := make([]byte, 1)
			if _, err := io.ReadFull(c, l); err != nil {
				return
			}
			b := make([]byte, int(l[0]))
			if _, err := io.ReadFull(c, b); err != nil {
				return
			}
			host = string(b)
		default:
			return
		}
		p := make([]byte, 2)
		if _, err := io.ReadFull(c, p); err != nil {
			return
		}
		port := int(p[0])<<8 | int(p[1])
		seen <- fmt.Sprintf("atyp=%d host=%s port=%d", req[3], host, port)
		up, err := net.Dial("tcp", mapTarget(host, port))
		if err != nil {
			_, _ = c.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
			return
		}
		defer up.Close()
		_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
		pipeBoth(c, up)
	}()
	return seen
}

func TestGatewayConnectUsesTheDevProxyForTheMac(t *testing.T) {
	cleanProxyEnv(t)
	target := listen(t)
	echoOnce(t, target)
	targetPort := target.Addr().(*net.TCPAddr).Port
	proxy := listen(t)
	go func() {
		c, err := proxy.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		req, err := http.ReadRequest(br)
		if err != nil || req.Method != http.MethodConnect {
			return
		}
		up, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort)))
		if err != nil {
			fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
			return
		}
		defer up.Close()
		fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		pipeBoth(c, up)
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

	e := newEnv(t, nil)
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "connect", "host": "mac-egress.test", "port": targetPort})
	if _, err := io.WriteString(o, "hello"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_ = o.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(o, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("gateway tunnel = %q %v", buf, err)
	}
}

func TestBrowserConnectUsesSOCKS5hWithDomain(t *testing.T) {
	cleanProxyEnv(t)
	target := listen(t)
	echoOnce(t, target)
	targetPort := target.Addr().(*net.TCPAddr).Port
	proxy := listen(t)
	seen := socksProxy(t, proxy, func(string, int) string {
		return net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort))
	})
	t.Setenv("ALL_PROXY", "socks5h://"+proxy.Addr().String())
	conn, err := dialBrowserTarget(context.Background(), "socks.test:"+strconv.Itoa(targetPort))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "hi"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2)
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hi" {
		t.Fatalf("socks echo = %q %v", buf, err)
	}
	select {
	case got := <-seen:
		if got != "atyp=3 host=socks.test port="+strconv.Itoa(targetPort) {
			t.Fatalf("socks request = %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("proxy saw no SOCKS request")
	}
}

func TestBrowserConnectSOCKS5ResolvesLocally(t *testing.T) {
	cleanProxyEnv(t)
	proxy := listen(t)
	socksProxy(t, proxy, func(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) })
	t.Setenv("ALL_PROXY", "socks5://"+proxy.Addr().String())
	_, err := dialBrowserTarget(context.Background(), "does-not-resolve.invalid:80")
	if err == nil || !strings.Contains(err.Error(), "本地解析") {
		t.Fatalf("socks5 local resolution = %v", err)
	}
}

func TestBrowserConnectSOCKS5HalfClose(t *testing.T) {
	halfCloseTarget := func(t *testing.T) (int, <-chan string) {
		t.Helper()
		target := listen(t)
		gotReq := make(chan string, 1)
		go func() {
			c, err := target.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			b, err := io.ReadAll(c) // blocks until client half-closes the tunnel
			if err != nil {
				return
			}
			gotReq <- string(b)
			_, _ = io.WriteString(c, "after-eof")
		}()
		return target.Addr().(*net.TCPAddr).Port, gotReq
	}

	t.Run("direct_dialBrowserTarget", func(t *testing.T) {
		cleanProxyEnv(t)
		targetPort, gotReq := halfCloseTarget(t)
		proxy := listen(t)
		seen := socksProxy(t, proxy, func(string, int) string {
			return net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort))
		})
		t.Setenv("ALL_PROXY", "socks5h://"+proxy.Addr().String())

		conn, err := dialBrowserTarget(context.Background(), "half-socks.test:"+strconv.Itoa(targetPort))
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "request"); err != nil {
			t.Fatal(err)
		}
		cw, ok := conn.(interface{ CloseWrite() error })
		if !ok {
			t.Fatal("SOCKS5 tunnel conn does not implement CloseWrite")
		}
		if err := cw.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		reply, err := io.ReadAll(conn)
		if err != nil || string(reply) != "after-eof" {
			t.Fatalf("reply after SOCKS5 half-close = %q %v, want %q", reply, err, "after-eof")
		}
		select {
		case req := <-gotReq:
			if req != "request" {
				t.Fatalf("target received %q, want %q", req, "request")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("target did not observe half-close EOF")
		}
		select {
		case got := <-seen:
			if got != "atyp=3 host=half-socks.test port="+strconv.Itoa(targetPort) {
				t.Fatalf("socks request = %q", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("proxy saw no SOCKS request")
		}
	})

	t.Run("gateway_connect_pipe", func(t *testing.T) {
		cleanProxyEnv(t)
		targetPort, gotReq := halfCloseTarget(t)
		proxy := listen(t)
		seen := socksProxy(t, proxy, func(string, int) string {
			return net.JoinHostPort("127.0.0.1", strconv.Itoa(targetPort))
		})
		t.Setenv("ALL_PROXY", "socks5h://"+proxy.Addr().String())

		e := newEnv(t, nil)
		c := e.pair()
		o := c.mustOpen(map[string]any{"op": "connect", "host": "half-gw-socks.test", "port": targetPort})
		if _, err := io.WriteString(o, "request"); err != nil {
			t.Fatal(err)
		}
		if err := o.conn.CloseWrite(); err != nil {
			t.Fatalf("client CloseWrite: %v", err)
		}
		_ = o.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		reply, err := io.ReadAll(o)
		if err != nil || string(reply) != "after-eof" {
			t.Fatalf("gateway SOCKS5 reply after half-close = %q %v, want %q", reply, err, "after-eof")
		}
		select {
		case req := <-gotReq:
			if req != "request" {
				t.Fatalf("target received %q, want %q", req, "request")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("target did not observe half-close EOF")
		}
		select {
		case got := <-seen:
			if got != "atyp=3 host=half-gw-socks.test port="+strconv.Itoa(targetPort) {
				t.Fatalf("socks request = %q", got)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("proxy saw no SOCKS request")
		}
	})
}

func TestValidConnectHostAndInjectionRejection(t *testing.T) {
	for _, host := range []string{
		"example.com",
		"sub_1.example-host.test",
		"localhost",
		"127.0.0.1",
		"::1",
		"2001:db8::1",
	} {
		if !validConnectHost(host) {
			t.Errorf("validConnectHost(%q) = false, want true", host)
		}
	}

	invalidHosts := []string{
		"",
		strings.Repeat("a", 256),
		"evil.test\r\nX-Injected: 1",
		"evil.test\nGET / HTTP/1.1",
		"evil.test HTTP/1.1",
		"evil.test\tbad",
		"evil.test\x00",
		"evil.test\x7f",
		"evil.test:443",
		"evil.test/path",
		"user@evil.test",
		"fe80::1%eth0",
		"fe80::1%\r\nX-Injected: 1",
		"[::1]",
	}
	for _, host := range invalidHosts {
		if validConnectHost(host) {
			t.Errorf("validConnectHost(%q) = true, want false", host)
		}
	}

	// Verify neither dialBrowserTarget nor Gateway.handle connects to the proxy
	// when given crafted hosts.
	cleanProxyEnv(t)
	var hits atomic.Int32
	proxy := listen(t)
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			c.Close()
		}
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

	for _, host := range invalidHosts {
		if host == "" {
			continue
		}
		if _, err := dialBrowserTarget(context.Background(), net.JoinHostPort(host, "443")); err == nil {
			t.Errorf("dialBrowserTarget(%q) succeeded, want error", host)
		}
	}

	e := newEnv(t, nil)
	c := e.pair()
	for _, host := range []string{
		"evil.test\r\nX-Injected: 1",
		"evil.test HTTP/1.1",
		"fe80::1%eth0",
		"fe80::1%\r\nX-Injected: 1",
	} {
		r, _ := c.open(map[string]any{"op": "connect", "host": host, "port": 443})
		if r.reply["code"] != CodeBadRequest {
			t.Errorf("gateway connect host %q: code = %v, want %v", host, r.reply["code"], CodeBadRequest)
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("proxy received %d connections for rejected hosts, want 0", got)
	}

	// Proxy credentials containing CR/LF must also be rejected.
	pu := &url.URL{
		Scheme: "http",
		Host:   proxy.Addr().String(),
		User:   url.UserPassword("user\r\nX-Bad: 1", "pass"),
	}
	if _, err := dialViaHTTPConnect(context.Background(), pu, "example.com", 443); err == nil {
		t.Fatal("dialViaHTTPConnect accepted CRLF in proxy username")
	}
}

func TestHTTPConnectCancellationAndGatewayClose(t *testing.T) {
	t.Run("context_cancel_aborts_stalled_connect", func(t *testing.T) {
		cleanProxyEnv(t)
		proxy := listen(t)
		accepted := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		go func() {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			_, _ = http.ReadRequest(br)
			close(accepted)
			<-release
		}()
		t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-accepted
			cancel()
		}()
		start := time.Now()
		_, err := dialBrowserTarget(ctx, "stalled.test:443")
		elapsed := time.Since(start)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("dialBrowserTarget err = %v, want context.Canceled", err)
		}
		if elapsed > time.Second {
			t.Fatalf("cancelled CONNECT took %v, want < 1s", elapsed)
		}
	})

	t.Run("gateway_close_aborts_stalled_connect", func(t *testing.T) {
		cleanProxyEnv(t)
		proxy := listen(t)
		accepted := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		go func() {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			_, _ = http.ReadRequest(br)
			close(accepted)
			<-release
		}()
		t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

		e := newEnv(t, nil)
		c := e.pair()
		openDone := make(chan struct{})
		go func() {
			defer close(openDone)
			_, _ = c.open(map[string]any{"op": "connect", "host": "stalled-gw.test", "port": 443})
		}()

		select {
		case <-accepted:
		case <-time.After(3 * time.Second):
			t.Fatal("proxy did not receive CONNECT request")
		}
		start := time.Now()
		e.g.Close()
		elapsed := time.Since(start)
		if elapsed > time.Second {
			t.Fatalf("Gateway.Close took %v while CONNECT was stalled, want < 1s", elapsed)
		}
		select {
		case <-openDone:
		case <-time.After(2 * time.Second):
			t.Fatal("client open did not exit after Gateway.Close")
		}
	})
}

func TestHTTPConnectBoundedResponseAndLargeTunnelTransfer(t *testing.T) {
	t.Run("oversized_connect_response_rejected", func(t *testing.T) {
		cleanProxyEnv(t)
		proxy := listen(t)
		go func() {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			if _, err := http.ReadRequest(br); err != nil {
				return
			}
			_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n")
			pad := "X-Pad: " + strings.Repeat("A", 1024) + "\r\n"
			for range 80 {
				if _, err := io.WriteString(c, pad); err != nil {
					return
				}
			}
			_, _ = io.WriteString(c, "\r\n")
		}()
		t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

		_, err := dialBrowserTarget(context.Background(), "oversized.test:443")
		if err == nil || !strings.Contains(err.Error(), "上限") {
			t.Fatalf("oversized CONNECT err = %v, want size-limit error", err)
		}
	})

	t.Run("tunnel_reads_past_64KiB_and_preserves_buffered_prefix", func(t *testing.T) {
		cleanProxyEnv(t)
		proxy := listen(t)
		payload := bytes.Repeat([]byte("0123456789abcdef"), 8192) // 128 KiB > maxConnectResponse
		go func() {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			defer c.Close()
			br := bufio.NewReader(c)
			if _, err := http.ReadRequest(br); err != nil {
				return
			}
			// Send CONNECT 200 and first tunnel bytes together in one write so
			// bufio.Reader pre-buffers tunnel bytes during header parsing.
			var combined bytes.Buffer
			combined.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n")
			combined.Write(payload[:128])
			if _, err := c.Write(combined.Bytes()); err != nil {
				return
			}
			if _, err := c.Write(payload[128:]); err != nil {
				return
			}
			if cw, ok := c.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
			// Wait for client half-close to verify CloseWrite works on bufferedConn.
			_, _ = io.ReadAll(c)
		}()
		t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())

		conn, err := dialBrowserTarget(context.Background(), "large.test:443")
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		got, err := io.ReadAll(conn)
		if err != nil {
			t.Fatalf("read tunnel payload: %v", err)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("tunnel payload len = %d, want %d (prefix match=%v)", len(got), len(payload), bytes.HasPrefix(got, payload[:16]))
		}
		cw, ok := conn.(interface{ CloseWrite() error })
		if !ok {
			t.Fatal("returned conn does not implement CloseWrite")
		}
		if err := cw.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
	})
}
