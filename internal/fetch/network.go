package fetch

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpproxy"

	"loom/internal/configfile"
)

// Dev-machine network settings (U132/D40). One proxy serves dependency
// downloads and the browser's gateway connect. The value is stored under
// config.json "network"; a legacy top-level "proxy" is not read or migrated and
// stays in the file as any other unknown field.
const (
	NetworkModeEnv    = "env"
	NetworkModeCustom = "custom"
	NetworkModeOff    = "off"

	NoProxyAppend  = "append"
	NoProxyReplace = "replace"

	// SecretMask is what GET returns for a stored password. PUT with the same
	// mask keeps the existing password instead of replacing it with "***".
	SecretMask = "***"

	defaultTestTarget = "https://www.google.com"
)

// NetworkSettings is the user's dev-machine proxy configuration.
type NetworkSettings struct {
	Mode        string   `json:"mode,omitempty"`
	Proxy       string   `json:"proxy,omitempty"`
	NoProxyMode string   `json:"noProxyMode,omitempty"`
	NoProxy     []string `json:"noProxy,omitempty"`
	// Terminals also gives the custom proxy to new terminals and Agents
	// (FT158-01): TerminalProxyEnv.
	Terminals bool `json:"terminals,omitempty"`
}

// ShellEnv is the user's login-shell environment (serve: the loginenv
// snapshot's Last), the source of 「跟随开发机环境」 (FT158-02): a loomd
// started by systemd has none of the rc's proxy variables, so reading its
// own environment made the same setting mean something else after a reboot.
// nil (the loomd CLI, tests) or no snapshot yet: this process's environment.
var ShellEnv func() ([]string, bool)

// envLookup reads environment variables from the login shell when it is
// known, else from this process; source is "shell" or "process".
func envLookup() (get func(string) string, source string) {
	if ShellEnv != nil {
		if env, ok := ShellEnv(); ok {
			m := make(map[string]string, len(env))
			for _, e := range env {
				if k, v, ok := strings.Cut(e, "="); ok {
					m[k] = v
				}
			}
			return func(k string) string { return m[k] }, "shell"
		}
	}
	return os.Getenv, "process"
}

// EnvSource says where 「跟随开发机环境」 reads the proxy variables now:
// "shell" (the user's login shell) or "process" (loomd's own environment,
// when the shell's could not be read).
func EnvSource() string {
	_, source := envLookup()
	return source
}

// proxyKeys are the variables TerminalProxyEnv sets; tools read either case.
var proxyKeys = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"}

// IsProxyKey reports whether key is one of the variables TerminalProxyEnv
// sets (NO_PROXY/no_proxy included).
func IsProxyKey(key string) bool {
	switch strings.ToUpper(key) {
	case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
		return true
	}
	return false
}

// TerminalProxyEnv is what new terminals and Agents get when the user turned
// on Terminals with a custom proxy: the proxy (with its password: the tools
// need it; the page never shows it) and NO_PROXY with TerminalNoProxy.
// Entries go before the user's rc runs, so a proxy the rc exports wins.
func (s NetworkSettings) TerminalProxyEnv(gateways []string) []string {
	s = s.normalized()
	if !s.Terminals || s.Mode != NetworkModeCustom || s.Proxy == "" {
		return nil
	}
	env := make([]string, 0, len(proxyKeys)+2)
	for _, k := range proxyKeys {
		env = append(env, k+"="+s.Proxy)
	}
	no := strings.Join(s.TerminalNoProxy(gateways), ",")
	return append(env, "NO_PROXY="+no, "no_proxy="+no)
}

// TerminalNoProxy are the hosts new terminals and Agents reach directly:
// loopback, the NO_PROXY list of this page and the model gateways the Agent
// CLIs are configured with (BG236-01: a gateway inside the company network
// is not reachable through an outside proxy), each once.
func (s NetworkSettings) TerminalNoProxy(gateways []string) []string {
	out := []string{}
	for _, h := range slices.Concat([]string{"localhost", "127.0.0.1", "::1"}, s.NoProxyList(), gateways) {
		if h != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

func defaultNetworkSettings() NetworkSettings {
	return NetworkSettings{Mode: NetworkModeEnv, NoProxyMode: NoProxyAppend, NoProxy: []string{}}
}

// NormalizeNetworkSettings validates and fills defaults. It never returns a
// password: the caller keeps the raw value in the file.
func NormalizeNetworkSettings(s NetworkSettings) (NetworkSettings, error) {
	s.Mode = strings.TrimSpace(s.Mode)
	if s.Mode == "" {
		s.Mode = NetworkModeEnv
	}
	switch s.Mode {
	case NetworkModeEnv, NetworkModeCustom, NetworkModeOff:
	default:
		return NetworkSettings{}, fmt.Errorf("代理模式必须是 env、custom 或 off")
	}
	s.NoProxyMode = strings.TrimSpace(s.NoProxyMode)
	if s.NoProxyMode == "" {
		s.NoProxyMode = NoProxyAppend
	}
	switch s.NoProxyMode {
	case NoProxyAppend, NoProxyReplace:
	default:
		return NetworkSettings{}, fmt.Errorf("不走代理的地址模式必须是 append 或 replace")
	}
	s.Proxy = strings.TrimSpace(s.Proxy)
	if s.Proxy != "" {
		if _, err := parseProxy(s.Proxy); err != nil {
			return NetworkSettings{}, err
		}
	}
	if s.Mode == NetworkModeCustom && s.Proxy == "" {
		return NetworkSettings{}, errors.New("自定义模式需要填写代理地址，如 http://127.0.0.1:7890")
	}
	entries := make([]string, 0, len(s.NoProxy))
	for _, raw := range s.NoProxy {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		if err := validateNoProxyEntry(e); err != nil {
			return NetworkSettings{}, err
		}
		entries = append(entries, e)
	}
	if len(entries) > 200 {
		return NetworkSettings{}, errors.New("不走代理的地址最多 200 条")
	}
	s.NoProxy = entries
	return s, nil
}

func validateNoProxyEntry(e string) error {
	if len(e) > 255 {
		return fmt.Errorf("不走代理的地址过长（最多 255 字节）：%s", e)
	}
	if strings.ContainsAny(e, " \t\r\n") || strings.ContainsFunc(e, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("不走代理的地址不能包含空白或控制字符：%q", e)
	}
	if e == "*" {
		return nil
	}
	if strings.Contains(e, "/") {
		if _, _, err := net.ParseCIDR(e); err != nil {
			return fmt.Errorf("不走代理的 CIDR 无效：%s", e)
		}
		return nil
	}
	host, port := e, ""
	if h, p, err := net.SplitHostPort(e); err == nil {
		host, port = h, p
	} else if strings.HasPrefix(e, "[") && strings.HasSuffix(e, "]") {
		host = strings.Trim(e, "[]")
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("不走代理的地址端口无效：%s", e)
		}
	}
	host = strings.TrimPrefix(host, "*.")
	host = strings.TrimPrefix(host, ".")
	if host == "" || strings.Contains(host, ":") && net.ParseIP(strings.Trim(host, "[]")) == nil {
		return fmt.Errorf("不走代理的地址无效：%s", e)
	}
	return nil
}

// LoadNetworkSettings reads config.json without writing it. A file that only
// has the old top-level "proxy" is not migrated: the field stays untouched and
// the effective settings are the defaults.
func LoadNetworkSettings() (NetworkSettings, error) {
	m, _, err := configfile.Read()
	if err != nil {
		return NetworkSettings{}, err
	}
	s, err := decodeNetworkSettings(m)
	if err != nil {
		return NetworkSettings{}, err
	}
	s, err = NormalizeNetworkSettings(s)
	if err != nil {
		return NetworkSettings{}, fmt.Errorf("%s 里的 network %w", configPathName(), err)
	}
	return s, nil
}

// Edits validate the merged settings, so they can replace a bad saved proxy.
func decodeNetworkSettings(m map[string]json.RawMessage) (NetworkSettings, error) {
	s := defaultNetworkSettings()
	if raw, ok := m["network"]; ok {
		if err := json.Unmarshal(raw, &s); err != nil {
			return NetworkSettings{}, fmt.Errorf("%s 里的 network 无效：%v", configPathName(), err)
		}
	}
	return s, nil
}

func (s NetworkSettings) store(m map[string]json.RawMessage) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	m["network"] = raw
	return nil
}

// SaveNetworkSettings validates and atomically replaces the network object,
// preserving every other config.json field. It shares the read-modify-write
// lock with agent profiles, ext switches and the loomd CLI.
func SaveNetworkSettings(s NetworkSettings) (NetworkSettings, error) {
	s, err := NormalizeNetworkSettings(s)
	if err != nil {
		return NetworkSettings{}, err
	}
	if err := configfile.Update(s.store); err != nil {
		return NetworkSettings{}, err
	}
	return s, nil
}

// UpdateNetworkSettings applies a partial edit to the latest settings under
// the config lock. The edit returns the validated settings or an error.
func UpdateNetworkSettings(ctx context.Context, edit func(NetworkSettings) (NetworkSettings, error)) (NetworkSettings, error) {
	if err := ctx.Err(); err != nil {
		return NetworkSettings{}, err
	}
	var saved NetworkSettings
	err := configfile.Update(func(m map[string]json.RawMessage) error {
		cur, err := decodeNetworkSettings(m)
		if err != nil {
			return err
		}
		saved, err = edit(cur)
		if err != nil {
			return err
		}
		if err := saved.store(m); err != nil {
			return err
		}
		// A cancellation while waiting for the lock must abort the write.
		return ctx.Err()
	})
	if err != nil {
		return NetworkSettings{}, err
	}
	return saved, nil
}

func configPathName() string {
	path, err := configfile.Path()
	if err != nil {
		return "config.json"
	}
	return path
}

// RedactedProxy is the custom proxy with any password replaced by SecretMask.
func (s NetworkSettings) RedactedProxy() string {
	if s.Proxy == "" {
		return ""
	}
	u, err := url.Parse(s.Proxy)
	if err != nil || u.User == nil {
		return s.Proxy
	}
	if _, ok := u.User.Password(); ok {
		u.User = url.UserPassword(u.User.Username(), SecretMask)
		return u.String()
	}
	return s.Proxy
}

// RedactProxyURL removes a password from a proxy URL for display.
func RedactProxyURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	if u.User != nil {
		if _, ok := u.User.Password(); ok {
			u = &url.URL{Scheme: u.Scheme, User: url.UserPassword(u.User.Username(), SecretMask), Host: u.Host}
		}
	}
	return u.String()
}

// HasPassword reports whether the custom proxy carries a password.
func (s NetworkSettings) HasPassword() bool {
	u, err := url.Parse(s.Proxy)
	if err != nil || u.User == nil {
		return false
	}
	_, ok := u.User.Password()
	return ok
}

// WithStoredSecret replaces a SecretMask password in incoming with the saved
// password only when scheme, host (including port), and username match the
// saved proxy, so saving an unchanged redacted form does not erase it while
// changing scheme/host/port/account never leaks the stored secret.
func (s NetworkSettings) WithStoredSecret(incoming string) string {
	trimmed := strings.TrimSpace(incoming)
	u, err := url.Parse(trimmed)
	if err != nil || u.User == nil {
		return incoming
	}
	password, ok := u.User.Password()
	if !ok || password != SecretMask {
		return incoming
	}
	clearMask := func() string {
		if u.User.Username() == "" {
			u.User = nil
		} else {
			u.User = url.User(u.User.Username())
		}
		return u.String()
	}
	old, err := url.Parse(strings.TrimSpace(s.Proxy))
	if err != nil || old.User == nil {
		return clearMask()
	}
	saved, ok := old.User.Password()
	if !ok {
		return clearMask()
	}
	if old.Scheme == "" || old.Host == "" || old.Scheme != u.Scheme || old.Host != u.Host || old.User.Username() != u.User.Username() {
		// Scheme, host/port, or account changed; the old password does not apply.
		return clearMask()
	}
	u.User = url.UserPassword(u.User.Username(), saved)
	return u.String()
}

// NoProxyList is the effective NO_PROXY list: the environment list plus the
// user's appended entries, or only the user's list in replace mode.
func (s NetworkSettings) NoProxyList() []string {
	s = s.normalized()
	out := []string{}
	if s.NoProxyMode == NoProxyAppend {
		out = append(out, EnvNoProxy()...)
	}
	out = append(out, s.NoProxy...)
	return out
}

func (s NetworkSettings) normalized() NetworkSettings {
	if s.Mode == "" {
		s.Mode = NetworkModeEnv
	}
	if s.NoProxyMode == "" {
		s.NoProxyMode = NoProxyAppend
	}
	return s
}

// Configured resolves the mode's proxy without applying NO_PROXY. source is
// "env", "config" or "none"; via is password-free for UI and logs.
func (s NetworkSettings) Configured() (*url.URL, string, string, error) {
	s = s.normalized()
	switch s.Mode {
	case NetworkModeOff:
		return nil, "none", "不使用代理", nil
	case NetworkModeCustom:
		u, err := parseProxy(s.Proxy)
		if err != nil {
			return nil, "", "", err
		}
		return u, "config", "config.json 代理 " + redact(s.Proxy), nil
	}
	if raw := envProxy(); raw != "" {
		u, err := parseProxy(raw)
		if err != nil {
			return nil, "", "", fmt.Errorf("HTTPS_PROXY %w", err)
		}
		return u, "env", "HTTPS_PROXY " + redact(raw), nil
	}
	if raw := allProxy(); raw != "" {
		u, err := parseProxy(raw)
		if err != nil {
			return nil, "", "", fmt.Errorf("ALL_PROXY %w", err)
		}
		return u, "env", "ALL_PROXY " + redact(raw), nil
	}
	return nil, "none", "直连", nil
}

// Effective chooses the proxy for one target, applying NO_PROXY/loopback.
func (s NetworkSettings) Effective(host string, port int) (*url.URL, string, string, error) {
	s = s.normalized()
	if s.bypass(host, port) {
		return nil, "none", "直连（NO_PROXY 或本地地址）", nil
	}
	return s.Configured()
}

func (s NetworkSettings) bypass(host string, port int) bool {
	if port <= 0 {
		port = 443
	}
	cfg := httpproxy.Config{HTTPSProxy: "http://proxy.invalid", NoProxy: strings.Join(s.NoProxyList(), ",")}
	target := &url.URL{Scheme: "https", Host: net.JoinHostPort(host, strconv.Itoa(port))}
	p, err := cfg.ProxyFunc()(target)
	return err != nil || p == nil
}

// EnvNoProxy is NO_PROXY, else no_proxy, split into entries.
func EnvNoProxy() []string {
	get, _ := envLookup()
	v := get("NO_PROXY")
	if v == "" {
		v = get("no_proxy")
	}
	out := []string{}
	for _, e := range strings.Split(v, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

func envProxy() string {
	get, _ := envLookup()
	if v := get("HTTPS_PROXY"); v != "" {
		return v
	}
	return get("https_proxy")
}

func allProxy() string {
	get, _ := envLookup()
	v := get("ALL_PROXY")
	if v == "" {
		v = get("all_proxy")
	}
	if v == "" {
		return ""
	}
	u, err := parseProxy(v)
	if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return ""
	}
	return v
}

// ProxyForTarget is the shared selection used by downloads and gateway
// connect. It reads the file each time, so saving settings takes effect
// without restarting serve.
func ProxyForTarget(host string, port int) (*url.URL, string, error) {
	s, err := LoadNetworkSettings()
	if err != nil {
		return nil, "", err
	}
	u, _, via, err := s.Effective(host, port)
	return u, via, err
}

// ProxyFunc returns the proxy chooser used for downloads and a description
// of the effective source for error messages.
func ProxyFunc() (func(*http.Request) (*url.URL, error), string, error) {
	s, err := LoadNetworkSettings()
	if err != nil {
		return nil, "", err
	}
	// Only a wildcard bypasses every download. Match other exceptions
	// against each request's actual destination, including redirects.
	if slices.Contains(s.NoProxyList(), "*") {
		return nil, "直连（NO_PROXY 或本地地址）", nil
	}
	u, _, via, err := s.Configured()
	if err != nil {
		return nil, "", err
	}
	if u == nil {
		return nil, via, nil
	}
	return func(r *http.Request) (*url.URL, error) {
		port := 0
		if p := r.URL.Port(); p != "" {
			port, _ = strconv.Atoi(p)
		} else if r.URL.Scheme == "http" {
			port = 80
		}
		ui, _, _, err := s.Effective(r.URL.Hostname(), port)
		return ui, err
	}, via, nil
}

// TargetTest is the result of POST /api/network/proxy/test.
type TargetTest struct {
	OK     bool   `json:"ok"`
	Ms     int64  `json:"ms"`
	Via    string `json:"via"`    // proxy | direct
	Source string `json:"source"` // env | config | none
	Proxy  string `json:"proxy,omitempty"`
	Status int    `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

// TestTarget performs a HEAD request with the given settings. It returns no
// page content and never persists the draft settings. An empty target uses
// https://www.google.com.
func TestTarget(ctx context.Context, s NetworkSettings, target string) TargetTest {
	if strings.TrimSpace(target) == "" {
		target = defaultTestTarget
	}
	started := time.Now()
	fail := func(source, via, proxy, reason string) TargetTest {
		return TargetTest{Ms: time.Since(started).Milliseconds(), Via: via, Source: source, Proxy: proxy, Error: reason}
	}
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fail("none", "direct", "", "目标地址必须是 http:// 或 https:// URL")
	}
	port := 0
	if p := u.Port(); p != "" {
		port, _ = strconv.Atoi(p)
	} else if u.Scheme == "http" {
		port = 80
	} else {
		port = 443
	}
	proxy, source, via, err := s.Effective(u.Hostname(), port)
	if err != nil {
		return fail(source, "direct", "", "读取代理设置失败："+s.scrub(err.Error()))
	}
	viaKind := "direct"
	proxyText := ""
	if proxy != nil {
		viaKind = "proxy"
		proxyText = redact(proxy.String())
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	defer tr.CloseIdleConnections()
	if proxy != nil {
		tr.Proxy = http.ProxyURL(proxy)
	} else {
		tr.Proxy = nil
	}
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	tr.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	tr.TLSHandshakeTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = 10 * time.Second
	client := &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return fail(source, viaKind, proxyText, "目标地址无效："+err.Error())
	}
	resp, err := client.Do(req)
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		return TargetTest{Ms: elapsed, Via: viaKind, Source: source, Proxy: proxyText, Error: "连接失败（" + via + "）：" + s.scrub(err.Error())}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusProxyAuthRequired:
		return TargetTest{Ms: elapsed, Via: viaKind, Source: source, Proxy: proxyText, Status: resp.StatusCode, Error: "代理要求认证（HTTP 407）"}
	case resp.StatusCode >= 500:
		return TargetTest{Ms: elapsed, Via: viaKind, Source: source, Proxy: proxyText, Status: resp.StatusCode, Error: fmt.Sprintf("连接成功但返回 HTTP %d", resp.StatusCode)}
	default:
		return TargetTest{OK: true, Ms: elapsed, Via: viaKind, Source: source, Proxy: proxyText, Status: resp.StatusCode}
	}
}

// scrub removes a custom proxy password from text before it is shown.
func (s NetworkSettings) scrub(text string) string {
	u, err := url.Parse(s.Proxy)
	if err != nil || u.User == nil {
		return text
	}
	password, ok := u.User.Password()
	if !ok || password == "" {
		return text
	}
	return strings.ReplaceAll(text, password, SecretMask)
}
