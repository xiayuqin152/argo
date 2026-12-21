package fetch

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoadNetworkSettingsDoesNotWrite(t *testing.T) {
	home := isolate(t)
	body := `{"gateway":{"listen":"127.0.0.1:0"},"proxy":"http://user:secret@127.0.0.1:8888","custom":1234567890123456789}`
	writeConfig(t, home, body)
	path, _ := ConfigPath()
	// A distinctive timestamp makes any rewrite observable.
	stamp := time.Unix(1600000000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := LoadNetworkSettings()
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode != NetworkModeEnv || st.Proxy != "" {
		t.Fatalf("旧的顶层 proxy 不应再被读取：%+v", st)
	}
	if _, err := LoadNetworkSettings(); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("只读调用改写了 config.json：%v → %v", before.ModTime(), after.ModTime())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("只读调用改写了 config.json：\n%s", got)
	}
}

func TestSaveNetworkPreservesOtherConfig(t *testing.T) {
	home := isolate(t)
	writeConfig(t, home, `{"gateway":{"listen":"127.0.0.1:3430"},"profiles":[{"name":"keep"}],"big":1234567890123456789}`)
	_, err := SaveNetworkSettings(NetworkSettings{
		Mode: NetworkModeCustom, Proxy: "socks5h://user:pass@proxy.test:1080",
		NoProxyMode: NoProxyReplace, NoProxy: []string{"*.example.com", "198.51.100.0/24"},
	})
	if err != nil {
		t.Fatal(err)
	}
	path, _ := ConfigPath()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"127.0.0.1:3430", `"keep"`, "1234567890123456789", "socks5h://user:pass@proxy.test:1080"} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("saved config lost %q:\n%s", want, b)
		}
	}
	st, err := LoadNetworkSettings()
	if err != nil || st.Mode != NetworkModeCustom || st.NoProxyMode != NoProxyReplace || len(st.NoProxy) != 2 {
		t.Fatalf("reload: %+v %v", st, err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".config-*")); len(leftovers) != 0 {
		t.Fatalf("temp files left: %v", leftovers)
	}
}

func TestNetworkValidationAndSecretHandling(t *testing.T) {
	isolate(t)
	bad := []struct {
		name string
		st   NetworkSettings
		want string
	}{
		{"mode", NetworkSettings{Mode: "sometimes"}, "代理模式"},
		{"custom empty", NetworkSettings{Mode: NetworkModeCustom}, "自定义模式需要"},
		{"scheme", NetworkSettings{Mode: NetworkModeCustom, Proxy: "ftp://proxy.test:21"}, "协议只能"},
		{"empty host", NetworkSettings{Mode: NetworkModeCustom, Proxy: "http://:8080"}, "代理地址"},
		{"zero port", NetworkSettings{Mode: NetworkModeCustom, Proxy: "http://proxy.test:0"}, "端口"},
		{"large port", NetworkSettings{Mode: NetworkModeCustom, Proxy: "socks5h://proxy.test:65536"}, "端口"},
		{"noProxyMode", NetworkSettings{Mode: NetworkModeEnv, NoProxyMode: "both"}, "append 或 replace"},
		{"cidr", NetworkSettings{Mode: NetworkModeEnv, NoProxy: []string{"198.51.100.0/99"}}, "CIDR"},
		{"port", NetworkSettings{Mode: NetworkModeEnv, NoProxy: []string{"host.test:99999"}}, "端口"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NormalizeNetworkSettings(tc.st); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
	secret := "http://user:supersecret@proxy.test:8080"
	st := NetworkSettings{Mode: NetworkModeCustom, Proxy: secret}
	redacted := st.RedactedProxy()
	ru, _ := url.Parse(redacted)
	if strings.Contains(redacted, "supersecret") {
		t.Fatalf("redacted proxy = %q", redacted)
	}
	if pw, _ := ru.User.Password(); pw != SecretMask {
		t.Fatalf("masked password = %q (%s)", pw, redacted)
	}
	if !st.HasPassword() {
		t.Fatal("password not reported")
	}
	masked := st.RedactedProxy()
	if kept := st.WithStoredSecret(masked); kept != secret {
		t.Fatalf("mask did not keep the password: %q", kept)
	}
	changed := st.WithStoredSecret("http://other:" + SecretMask + "@proxy.test:8080")
	if strings.Contains(changed, SecretMask) || strings.Contains(changed, "supersecret") {
		t.Fatalf("changing the account kept a stale/masked password: %q", changed)
	}
	// A validation error must not leak the submitted password.
	for _, proxy := range []string{"http://user:supersecret@", "http://user:supersecret@proxy.test:bad"} {
		_, err := NormalizeNetworkSettings(NetworkSettings{Mode: NetworkModeCustom, Proxy: proxy})
		if err == nil || strings.Contains(err.Error(), "supersecret") {
			t.Fatalf("validation leaked a password: %v", err)
		}
	}
}

func TestNetworkModes(t *testing.T) {
	isolate(t)
	t.Setenv("HTTPS_PROXY", "http://env.proxy:3128")
	st, err := LoadNetworkSettings()
	if err != nil {
		t.Fatal(err)
	}
	if u, source, _, err := st.Effective("outside.test", 443); err != nil || u == nil || u.Host != "env.proxy:3128" || source != "env" {
		t.Fatalf("env mode: %v %q %v", u, source, err)
	}
	custom, err := SaveNetworkSettings(NetworkSettings{Mode: NetworkModeCustom, Proxy: "http://custom.proxy:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if u, source, _, err := custom.Effective("outside.test", 443); err != nil || u == nil || u.Host != "custom.proxy:8080" || source != "config" {
		t.Fatalf("custom mode: %v %q %v", u, source, err)
	}
	off, err := SaveNetworkSettings(NetworkSettings{Mode: NetworkModeOff, Proxy: "http://custom.proxy:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if u, source, _, err := off.Effective("outside.test", 443); err != nil || u != nil || source != "none" {
		t.Fatalf("off mode: %v %q %v", u, source, err)
	}
	if u, _, _, err := off.Effective("127.0.0.1", 8080); err != nil || u != nil {
		t.Fatalf("loopback must stay direct: %v %v", u, err)
	}
}

func TestNoProxyAppendAndReplace(t *testing.T) {
	isolate(t)
	t.Setenv("NO_PROXY", "env.test,*.corp.example,192.0.2.0/24")
	t.Setenv("HTTPS_PROXY", "http://env.proxy:3128")
	appendMode, err := SaveNetworkSettings(NetworkSettings{
		Mode: NetworkModeEnv, NoProxyMode: NoProxyAppend, NoProxy: []string{"user.test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if u, _, _, _ := appendMode.Effective("x.corp.example", 443); u != nil {
		t.Fatal("environment NO_PROXY was not appended")
	}
	if u, _, _, _ := appendMode.Effective("user.test", 443); u != nil {
		t.Fatal("user NO_PROXY entry was not appended")
	}
	if u, _, _, _ := appendMode.Effective("other.test", 443); u == nil {
		t.Fatal("other.test should use the proxy")
	}
	replaceMode, err := SaveNetworkSettings(NetworkSettings{
		Mode: NetworkModeEnv, NoProxyMode: NoProxyReplace, NoProxy: []string{"user.test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if u, _, _, _ := replaceMode.Effective("env.test", 443); u == nil {
		t.Fatal("replace mode still used the environment list")
	}
	if u, _, _, _ := replaceMode.Effective("user.test", 443); u != nil {
		t.Fatal("replace list entry was ignored")
	}
}

// testProxy is an HTTP proxy that answers one absolute-form HEAD/GET itself,
// so the target host never needs to resolve on the dev machine.
func testProxy(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			http.Error(w, "CONNECT not used in this test", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDownloadUsesNetworkProxy(t *testing.T) {
	for _, mode := range []string{"custom", "env"} {
		t.Run(mode, func(t *testing.T) {
			isolate(t)
			body := []byte("proxied-download")
			proxy := testProxy(t, string(body))
			if mode == "custom" {
				if _, err := SaveNetworkSettings(NetworkSettings{Mode: NetworkModeCustom, Proxy: proxy.URL}); err != nil {
					t.Fatal(err)
				}
			} else {
				t.Setenv("HTTPS_PROXY", proxy.URL)
			}
			p, err := Download(context.Background(), File{URL: "http://download.test/file.bin", SHA256: sum(body)}, t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(p)
			if string(got) != string(body) {
				t.Fatalf("downloaded %q", got)
			}
		})
	}
}

func TestTestTargetUsesDraftProxy(t *testing.T) {
	isolate(t)
	proxy := testProxy(t, "")
	draft := NetworkSettings{Mode: NetworkModeCustom, Proxy: proxy.URL}
	res := TestTarget(context.Background(), draft, "http://checks.test/")
	if !res.OK || res.Via != "proxy" || res.Source != "config" || res.Status != http.StatusOK {
		t.Fatalf("test target = %+v", res)
	}
	if res.Ms < 0 {
		t.Fatalf("negative duration: %+v", res)
	}
	off := NetworkSettings{Mode: NetworkModeOff}
	if res := TestTarget(context.Background(), off, "http://does-not-resolve.invalid/"); res.OK {
		t.Fatalf("off mode unexpectedly reached an external target: %+v", res)
	}
}

func TestTestTargetRejectsNonHTTP(t *testing.T) {
	isolate(t)
	if res := TestTarget(context.Background(), NetworkSettings{Mode: NetworkModeOff}, "file:///etc/passwd"); res.OK || !strings.Contains(res.Error, "http") {
		t.Fatalf("non-http target accepted: %+v", res)
	}
}

func TestTestTargetDoesNotLeakPassword(t *testing.T) {
	isolate(t)
	res := TestTarget(context.Background(), NetworkSettings{Mode: NetworkModeCustom, Proxy: "http://user:supersecret@127.0.0.1:1"}, "http://outside.test/")
	if res.OK || strings.Contains(res.Error+res.Proxy, "supersecret") {
		t.Fatalf("test result leaked password: %+v", res)
	}
}

// socksForward is a minimal SOCKS5 server that resolves any target to a fixed
// local address, so a download can only succeed through the proxy.
func socksForward(t *testing.T, target string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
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
		if _, err := io.ReadFull(c, req); err != nil || req[1] != 1 {
			return
		}
		switch req[3] {
		case 1:
			_, _ = io.CopyN(io.Discard, c, 4)
		case 3:
			l := make([]byte, 1)
			if _, err := io.ReadFull(c, l); err != nil {
				return
			}
			_, _ = io.CopyN(io.Discard, c, int64(l[0]))
		case 4:
			_, _ = io.CopyN(io.Discard, c, 16)
		}
		_, _ = io.CopyN(io.Discard, c, 2)
		up, err := net.Dial("tcp", target)
		if err != nil {
			_, _ = c.Write([]byte{5, 4, 0, 1, 0, 0, 0, 0, 0, 0})
			return
		}
		defer up.Close()
		_, _ = c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
		var wg sync.WaitGroup
		wg.Add(2)
		cp := func(dst, src net.Conn) {
			defer wg.Done()
			_, _ = io.Copy(dst, src)
			if cw, ok := dst.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			}
		}
		go cp(c, up)
		go cp(up, c)
		wg.Wait()
	}()
	return ln.Addr().String()
}

func TestDownloadUsesSOCKSProxy(t *testing.T) {
	isolate(t)
	body := []byte("socks-download")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		_, _ = w.Write(body)
	}))
	t.Cleanup(target.Close)
	targetAddr := strings.TrimPrefix(target.URL, "http://")
	proxyAddr := socksForward(t, targetAddr)
	if _, err := SaveNetworkSettings(NetworkSettings{Mode: NetworkModeCustom, Proxy: "socks5h://" + proxyAddr}); err != nil {
		t.Fatal(err)
	}
	port := targetAddr[strings.LastIndex(targetAddr, ":")+1:]
	p, err := Download(context.Background(), File{URL: "http://download.test:" + port + "/file.bin", SHA256: sum(body)}, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != string(body) {
		t.Fatalf("downloaded %q", got)
	}
}

// FT158-02: 「跟随开发机环境」 reads the login shell's variables when they
// are known, loomd's own only when they are not, and says which.
func TestEnvModeFollowsTheLoginShell(t *testing.T) {
	isolate(t)
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("https_proxy", "")
	t.Setenv("NO_PROXY", "process.test")
	shell := []string{"HTTPS_PROXY=http://shell.proxy:3128", "NO_PROXY=shell.test"}
	ready := false
	ShellEnv = func() ([]string, bool) { return shell, ready }
	t.Cleanup(func() { ShellEnv = nil })
	st := NetworkSettings{Mode: NetworkModeEnv}
	if u, source, _, err := st.Configured(); err != nil || u != nil || source != "none" || EnvSource() != "process" {
		t.Fatalf("no snapshot yet: %v %q %q %v", u, source, EnvSource(), err)
	}
	ready = true
	if u, source, _, err := st.Configured(); err != nil || u == nil || u.Host != "shell.proxy:3128" || source != "env" || EnvSource() != "shell" {
		t.Fatalf("login shell: %v %q %q %v", u, source, EnvSource(), err)
	}
	if got := EnvNoProxy(); strings.Join(got, ",") != "shell.test" {
		t.Fatalf("NO_PROXY from %q", got)
	}
}

// FT158-01: only a custom proxy with the switch on reaches new terminals,
// with its password (tools need it) and the loopback names direct.
func TestTerminalProxyEnv(t *testing.T) {
	isolate(t)
	custom := NetworkSettings{Mode: NetworkModeCustom, Proxy: "http://u:pw@p:7890", NoProxy: []string{"corp.test"}, NoProxyMode: NoProxyReplace}
	gateways := []string{"gw.corp.test", "corp.test", "localhost"}
	if env := custom.TerminalProxyEnv(gateways); env != nil {
		t.Fatalf("switch off: %q", env)
	}
	custom.Terminals = true
	// BG236-01: the Agent CLIs' model gateways go direct too, once each.
	env := custom.TerminalProxyEnv(gateways)
	for _, want := range []string{"HTTPS_PROXY=http://u:pw@p:7890", "http_proxy=http://u:pw@p:7890", "ALL_PROXY=http://u:pw@p:7890", "NO_PROXY=localhost,127.0.0.1,::1,corp.test,gw.corp.test", "no_proxy=localhost,127.0.0.1,::1,corp.test,gw.corp.test"} {
		if !strings.Contains(strings.Join(env, "\n")+"\n", want+"\n") {
			t.Errorf("missing %s in %q", want, env)
		}
	}
	for _, mode := range []string{NetworkModeEnv, NetworkModeOff} {
		s := custom
		s.Mode = mode
		if env := s.TerminalProxyEnv(gateways); env != nil {
			t.Errorf("%s mode: %q", mode, env)
		}
	}
}

func TestWithStoredSecretScopesToSchemeHostPortAndUser(t *testing.T) {
	saved := NetworkSettings{Mode: NetworkModeCustom, Proxy: "https://user:supersecret@proxy.test:8080"}
	if got := saved.WithStoredSecret("  https://user:" + SecretMask + "@proxy.test:8080  "); got != "https://user:supersecret@proxy.test:8080" {
		t.Fatalf("exact match (trimmed) should keep password: %q", got)
	}
	for name, incoming := range map[string]string{
		"scheme downgrade http":   "http://user:" + SecretMask + "@proxy.test:8080",
		"scheme change socks5":    "socks5://user:" + SecretMask + "@proxy.test:8080",
		"host changed":            "https://user:" + SecretMask + "@attacker.test:8080",
		"port changed":            "https://user:" + SecretMask + "@proxy.test:9090",
		"username changed":        "https://other:" + SecretMask + "@proxy.test:8080",
		"whitespace + host spoof": "  http://user:" + SecretMask + "@attacker.test:8080  ",
	} {
		t.Run(name, func(t *testing.T) {
			got := saved.WithStoredSecret(incoming)
			if strings.Contains(got, "supersecret") || strings.Contains(got, SecretMask) || strings.Contains(got, "%2A") {
				t.Fatalf("WithStoredSecret(%q) = %q, must strip mask and never reattach stored secret", incoming, got)
			}
			u, err := url.Parse(got)
			if err != nil {
				t.Fatalf("invalid output URL %q: %v", got, err)
			}
			if u.User != nil {
				if _, hasPW := u.User.Password(); hasPW {
					t.Fatalf("unexpected password left in %q", got)
				}
			}
		})
	}
	// When no saved password exists, SecretMask is stripped instead of kept literally.
	empty := NetworkSettings{Mode: NetworkModeCustom, Proxy: "http://proxy.test:8080"}
	if got := empty.WithStoredSecret("http://user:" + SecretMask + "@proxy.test:8080"); got != "http://user@proxy.test:8080" {
		t.Fatalf("no saved password should strip mask: %q", got)
	}
	if got := empty.WithStoredSecret("http://:" + SecretMask + "@proxy.test:8080"); got != "http://proxy.test:8080" {
		t.Fatalf("empty username with mask should drop userinfo: %q", got)
	}
}
