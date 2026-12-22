package fetch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func isolate(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "")
	}
	return dir
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

func serve(t *testing.T, body []byte) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	t.Cleanup(s.Close)
	return s
}

func TestDownloadVerifiesAndReuses(t *testing.T) {
	dir := isolate(t)
	body := []byte(strings.Repeat("rg", 1000))
	s := serve(t, body)
	var last int64
	p, err := Download(context.Background(), File{URL: s.URL + "/x.tar.gz", SHA256: sum(body)}, dir, func(d, _ int64) { last = d })
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != string(body) || last != int64(len(body)) {
		t.Fatalf("content or progress wrong: %d", last)
	}
	s.Close()
	if _, err := Download(context.Background(), File{URL: s.URL + "/x.tar.gz", SHA256: sum(body)}, dir, nil); err != nil {
		t.Fatalf("verified file in place should be reused without network: %v", err)
	}
}

func TestDownloadProgressFinishesUnknownLengthAndCachedFiles(t *testing.T) {
	dir := isolate(t)
	body := []byte(strings.Repeat("chunk", 20000))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // force chunked transfer, no Content-Length
		w.Write(body)
	}))
	defer s.Close()
	file := File{URL: s.URL + "/release", SHA256: sum(body)}
	for _, cached := range []bool{false, true} {
		t.Run(map[bool]string{false: "chunked", true: "verified cache"}[cached], func(t *testing.T) {
			var updates [][2]int64
			_, err := Download(context.Background(), file, dir, func(done, total int64) {
				updates = append(updates, [2]int64{done, total})
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(updates) == 0 || updates[len(updates)-1] != [2]int64{int64(len(body)), int64(len(body))} {
				t.Fatalf("verification/install stage never became visible: %v", updates)
			}
			if !cached && updates[0][1] != 0 {
				t.Fatalf("chunked length was known prematurely: %v", updates)
			}
		})
	}
}

func TestDownloadRejectsWrongHash(t *testing.T) {
	dir := isolate(t)
	s := serve(t, []byte("evil"))
	_, err := Download(context.Background(), File{URL: s.URL + "/x.tar.gz", SHA256: sum([]byte("good"))}, dir, nil)
	if !errors.Is(err, ErrChecksum) {
		t.Fatalf("want checksum error, got %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "config" {
			t.Fatalf("left %s behind", e.Name())
		}
	}
}

func TestDownloadSizeLimit(t *testing.T) {
	dir := isolate(t)
	body := []byte(strings.Repeat("a", 100))
	s := serve(t, body)
	if _, err := Download(context.Background(), File{URL: s.URL + "/x", SHA256: sum(body), Max: 10}, dir, nil); err == nil {
		t.Fatal("oversized download accepted")
	}
}

func TestDownloadHTTPError(t *testing.T) {
	dir := isolate(t)
	s := httptest.NewServer(http.NotFoundHandler())
	defer s.Close()
	if _, err := Download(context.Background(), File{URL: s.URL + "/x", SHA256: sum(nil)}, dir, nil); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("got %v", err)
	}
}

func proxyFor(t *testing.T, target string) string {
	t.Helper()
	f, _, err := ProxyFunc()
	if err != nil {
		t.Fatal(err)
	}
	if f == nil {
		return ""
	}
	u, _ := url.Parse(target)
	p, err := f(&http.Request{URL: u})
	if err != nil || p == nil {
		return ""
	}
	return p.String()
}

func writeConfig(t *testing.T, home, body string) {
	t.Helper()
	p := filepath.Join(home, "config", "loom", "config.json")
	os.MkdirAll(filepath.Dir(p), 0700)
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestProxySelection(t *testing.T) {
	home := isolate(t)
	if got := proxyFor(t, "https://github.com/x"); got != "" {
		t.Fatalf("no proxy configured, got %s", got)
	}
	// The old top-level proxy is no longer read; custom network mode is the
	// only way to override the environment from config.json.
	writeConfig(t, home, `{"proxy":"http://127.0.0.1:7890","profiles":[]}`)
	if got := proxyFor(t, "https://github.com/x"); got != "" {
		t.Fatalf("legacy top-level proxy must be ignored: %q", got)
	}
	writeConfig(t, home, `{"network":{"mode":"custom","proxy":"http://config.proxy:3128"},"profiles":[]}`)
	if got := proxyFor(t, "https://github.com/x"); got != "http://config.proxy:3128" {
		t.Fatalf("custom proxy: %q", got)
	}
	t.Setenv("https_proxy", "http://192.0.2.1:3128")
	if got := proxyFor(t, "https://github.com/x"); got != "http://config.proxy:3128" {
		t.Fatalf("custom mode must override the environment: %q", got)
	}
	// Env mode follows env, with HTTPS_PROXY first.
	writeConfig(t, home, `{"network":{"mode":"env"},"profiles":[]}`)
	t.Setenv("HTTPS_PROXY", "http://user:secret@192.0.2.2:3128")
	if got := proxyFor(t, "https://github.com/x"); got != "http://user:secret@192.0.2.2:3128" {
		t.Fatalf("HTTPS_PROXY first: %q", got)
	}
	if _, via, _ := ProxyFunc(); strings.Contains(via, "secret") {
		t.Fatalf("password printed: %s", via)
	}
	t.Setenv("NO_PROXY", "example.com,.github.com")
	if got := proxyFor(t, "https://objects.github.com/x"); got != "" {
		t.Fatalf("NO_PROXY ignored: %q", got)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	writeConfig(t, home, `{"network":{"mode":"off"},"profiles":[]}`)
	if got := proxyFor(t, "https://github.com/x"); got != "" {
		t.Fatalf("off mode used a proxy: %q", got)
	}
}

func TestProxyForTargetNoProxySemantics(t *testing.T) {
	isolate(t)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9000")
	cases := []struct {
		name string
		host string
		port int
		want bool // direct
	}{
		{"wildcard subdomain", "x.corp.example", 443, true},
		{"wildcard star subdomain deeper", "a.b.corp.example", 443, true},
		{"wildcard does not match bare", "corp.example", 443, false},
		{"dot domain subdomain", "x.feishu.cn", 443, true},
		{"dot domain does not match bare", "feishu.cn", 443, false},
		{"plain domain bare", "example.com", 443, true},
		{"plain domain subdomain", "a.example.com", 443, true},
		{"ipv4", "198.51.100.1", 443, true},
		{"cidr", "192.0.2.3", 443, true},
		{"cidr outside", "11.1.2.3", 443, false},
		{"port entry matches", "port.test", 8443, true},
		{"port entry other port", "port.test", 443, false},
		{"outside", "other.test", 443, false},
		{"ipv4 loopback", "127.0.0.1", 1234, true},
		{"ipv6 loopback", "::1", 1234, true},
		{"localhost", "localhost", 1234, true},
	}
	t.Setenv("NO_PROXY", "*.corp.example,.feishu.cn,example.com,198.51.100.1,192.0.2.0/24,port.test:8443")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, _, err := ProxyForTarget(tc.host, tc.port)
			if err != nil {
				t.Fatal(err)
			}
			if direct := u == nil; direct != tc.want {
				t.Fatalf("ProxyForTarget(%s:%d) direct=%v, want %v", tc.host, tc.port, direct, tc.want)
			}
		})
	}
	t.Setenv("NO_PROXY", "*")
	if u, _, err := ProxyForTarget("outside.test", 443); err != nil || u != nil {
		t.Fatalf("NO_PROXY=*: %v %v", u, err)
	}
	t.Setenv("HTTPS_PROXY", "invalid")
	if choose, via, err := ProxyFunc(); err != nil || choose != nil || !strings.Contains(via, "直连") {
		t.Fatalf("NO_PROXY=* should bypass all downloads: %q %v", via, err)
	}
}

func TestProxyForTargetSources(t *testing.T) {
	home := isolate(t)
	cfg := filepath.Join(home, "config", "loom", "config.json")
	writeConfig(t, home, `{"network":{"mode":"custom","proxy":"http://config.proxy:3128"}}`)
	u, via, err := ProxyForTarget("outside.test", 443)
	if err != nil || u == nil || u.String() != "http://config.proxy:3128" || !strings.Contains(via, "config.json") {
		t.Fatalf("config proxy: %v %q %v", u, via, err)
	}
	if err := os.Remove(cfg); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALL_PROXY", "socks5h://socks.proxy:1080")
	u, via, err = ProxyForTarget("outside.test", 443)
	if err != nil || u == nil || u.Scheme != "socks5h" || !strings.Contains(via, "ALL_PROXY") {
		t.Fatalf("ALL_PROXY fallback: %v %q %v", u, via, err)
	}
	t.Setenv("https_proxy", "http://env.proxy:8080")
	u, _, err = ProxyForTarget("outside.test", 443)
	if err != nil || u == nil || u.Host != "env.proxy:8080" {
		t.Fatalf("env wins: %v %v", u, err)
	}
	t.Setenv("ALL_PROXY", "http://ignored.proxy:8080")
	t.Setenv("https_proxy", "")
	if u, _, err := ProxyForTarget("outside.test", 443); err != nil || u != nil {
		t.Fatalf("http ALL_PROXY must be ignored: %v %v", u, err)
	}
}

func TestConfiguredProxyHonorsNoProxy(t *testing.T) {
	home := isolate(t)
	writeConfig(t, home, `{"network":{"mode":"custom","proxy":"http://config.proxy:3128"}}`)
	t.Setenv("NO_PROXY", "*.corp.example,192.0.2.0/24,example.invalid")
	if got := proxyFor(t, "https://x.corp.example/x"); got != "" {
		t.Fatalf("configured proxy ignored NO_PROXY: %q", got)
	}
	if got := proxyFor(t, "https://192.0.2.4/x"); got != "" {
		t.Fatalf("configured proxy ignored CIDR: %q", got)
	}
	if got := proxyFor(t, "https://outside.test/x"); got != "http://config.proxy:3128" {
		t.Fatalf("configured proxy outside NO_PROXY: %q", got)
	}
}

func TestBadProxyConfigIsAnError(t *testing.T) {
	home := isolate(t)
	writeConfig(t, home, `{"network":{"mode":"custom","proxy":"proxy.example:8080"}}`)
	if _, _, err := ProxyFunc(); err == nil {
		t.Fatal("proxy without scheme accepted")
	}
	writeConfig(t, home, `{`)
	if _, _, err := ProxyFunc(); err == nil {
		t.Fatal("broken config.json accepted")
	}
}

// IN-07: a download that fills the disk must keep ENOSPC in its error chain,
// so the installer can say "disk full" instead of "configure a proxy". The
// full filesystem is a 1 MiB tmpfs in a private user+mount namespace.
func TestDownloadOnAFullDiskKeepsTheCause(t *testing.T) {
	root := os.Getenv("LOOM_TEST_TMPFS_ROOT")
	if root == "" {
		unshare, err := exec.LookPath("unshare")
		if err != nil {
			t.Skip("unshare is not available")
		}
		dir := t.TempDir()
		cmd := exec.Command(unshare, "-rm", "sh", "-c", `mount -t tmpfs -o size=1m none "$1" && exec "$2" -test.run '^TestDownloadOnAFullDiskKeepsTheCause$' -test.count=1`, "sh", dir, os.Args[0])
		cmd.Env = append(os.Environ(), "LOOM_TEST_TMPFS_ROOT="+dir)
		out, err := cmd.CombinedOutput()
		if err != nil && strings.Contains(string(out), "mount") && !strings.Contains(string(out), "--- FAIL") {
			t.Skipf("no private tmpfs here: %s", out)
		}
		if err != nil || !strings.Contains(string(out), "PASS") {
			t.Fatalf("child: %v\n%s", err, out)
		}
		return
	}
	isolate(t)
	body := []byte(strings.Repeat("x", 2<<20))
	s := serve(t, body)
	_, err := Download(context.Background(), File{URL: s.URL + "/big.tar.gz", SHA256: sum(body)}, root, nil)
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("err = %v, want ENOSPC in the chain", err)
	}
}
