package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/fetch"
)

func networkEnv(t *testing.T) (home string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(k, "")
	}
	return dir
}

func writeNetworkConfig(t *testing.T, home, body string) {
	t.Helper()
	p := filepath.Join(home, "config", "loom", "config.json")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func networkHTTPRequest(t *testing.T, method string, body any) *http.Request {
	t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	return httptest.NewRequest(method, "/api/network/proxy", strings.NewReader(string(raw)))
}

func TestNetworkGetRedactsPassword(t *testing.T) {
	home := networkEnv(t)
	writeNetworkConfig(t, home, `{"gateway":{"listen":"127.0.0.1:3430"},"network":{"mode":"custom","proxy":"http://user:supersecret@proxy.test:8080","noProxyMode":"append","noProxy":["198.51.100.0/24"]}}`)
	w := httptest.NewRecorder()
	(&Server{}).getNetworkProxy(w, networkHTTPRequest(t, http.MethodGet, nil))
	if w.Code != 200 {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	if strings.Contains(body, "supersecret") {
		t.Fatalf("GET leaked password: %s", body)
	}
	var v networkView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Mode != fetch.NetworkModeCustom || !v.HasPassword || v.EffectiveSource != "config" || len(v.NoProxy) != 1 {
		t.Fatalf("view: %+v", v)
	}
	if !strings.Contains(v.Proxy, "%2A%2A%2A") && !strings.Contains(v.Proxy, "***") {
		t.Fatalf("proxy is not masked: %q", v.Proxy)
	}
}

func TestNetworkPutValidatesAndPreservesConfig(t *testing.T) {
	home := networkEnv(t)
	writeNetworkConfig(t, home, `{"gateway":{"listen":"127.0.0.1:3430"},"profiles":[{"name":"keep"}],"big":1234567890123456789}`)
	w := httptest.NewRecorder()
	(&Server{}).putNetworkProxy(w, networkHTTPRequest(t, http.MethodPut, map[string]any{
		"mode": "custom", "proxy": "socks5h://user:pass@proxy.test:1080",
		"noProxyMode": "replace", "noProxy": []string{"*.example.com", "198.51.100.0/24"},
	}))
	if w.Code != 200 {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	b, err := os.ReadFile(filepath.Join(home, "config", "loom", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "127.0.0.1:3430") || !strings.Contains(string(b), `"keep"`) || !strings.Contains(string(b), "1234567890123456789") {
		t.Fatalf("other fields lost:\n%s", b)
	}
	info, _ := os.Stat(filepath.Join(home, "config", "loom", "config.json"))
	if info.Mode().Perm() != 0600 {
		t.Fatalf("config mode %v", info.Mode())
	}

	for _, tc := range []struct {
		name string
		body map[string]any
		want string
	}{
		{"missing mode", map[string]any{"proxy": "http://p:1"}, "缺少 mode"},
		{"bad mode", map[string]any{"mode": "maybe"}, "代理模式"},
		{"custom empty", map[string]any{"mode": "custom", "proxy": ""}, "自定义模式需要"},
		{"bad scheme", map[string]any{"mode": "custom", "proxy": "ftp://p:21"}, "协议只能"},
		{"bad noProxy", map[string]any{"mode": "custom", "proxy": "http://p:1", "noProxy": []string{"198.51.100.0/99"}}, "CIDR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			(&Server{}).putNetworkProxy(w, networkHTTPRequest(t, http.MethodPut, tc.body))
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), tc.want) {
				t.Fatalf("PUT %v = %d %s", tc.body, w.Code, w.Body)
			}
		})
	}
}

func TestNetworkPutKeepsMaskedPassword(t *testing.T) {
	home := networkEnv(t)
	writeNetworkConfig(t, home, `{"network":{"mode":"custom","proxy":"http://user:supersecret@proxy.test:8080"}}`)
	// Saving the redacted form must not replace the password with the mask.
	masked := (&Server{}).networkView(fetch.NetworkSettings{Mode: fetch.NetworkModeCustom, Proxy: "http://user:supersecret@proxy.test:8080"})
	w := httptest.NewRecorder()
	(&Server{}).putNetworkProxy(w, networkHTTPRequest(t, http.MethodPut, map[string]any{
		"mode": "custom", "proxy": masked.Proxy, "noProxyMode": "append",
	}))
	if w.Code != 200 {
		t.Fatalf("PUT = %d %s", w.Code, w.Body)
	}
	st, err := fetch.LoadNetworkSettings()
	if err != nil || st.Proxy != "http://user:supersecret@proxy.test:8080" {
		t.Fatalf("password not preserved: %+v %v", st, err)
	}
}

func TestNetworkTestEndpoint(t *testing.T) {
	home := networkEnv(t)
	writeNetworkConfig(t, home, `{"network":{"mode":"env"}}`)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			http.Error(w, "not used", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(proxy.Close)
	w := httptest.NewRecorder()
	(&Server{}).testNetworkProxy(w, networkHTTPRequest(t, http.MethodPost, map[string]any{
		"mode": "custom", "proxy": proxy.URL, "target": "http://checks.test/",
	}))
	if w.Code != 200 {
		t.Fatalf("test POST = %d %s", w.Code, w.Body)
	}
	var res fetch.TargetTest
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.OK || res.Via != "proxy" || res.Source != "config" || res.Ms < 0 {
		t.Fatalf("test result: %+v", res)
	}
	// A closed proxy port must be a fast failure with a reason, not a hang.
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	w = httptest.NewRecorder()
	(&Server{}).testNetworkProxy(w, networkHTTPRequest(t, http.MethodPost, map[string]any{
		"mode": "custom", "proxy": closedURL, "target": "http://checks.test/",
	}))
	if w.Code != 200 {
		t.Fatalf("failure POST = %d %s", w.Code, w.Body)
	}
	res = fetch.TargetTest{}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.OK || res.Error == "" {
		t.Fatalf("closed proxy result: %+v", res)
	}
}
