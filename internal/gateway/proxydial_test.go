package gateway

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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
