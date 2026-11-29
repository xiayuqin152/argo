package vscode

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestE2ERealVSCodeLocale runs the real workbench with the official cached
// language pack and verifies the native NLS language, visible Chinese menu,
// preserved extensions/settings, and an offline restart with network blocked.
//
//	LOOM_VSCODE_E2E=1 LOOM_VSCODE_TARBALL=... LOOM_VSCODE_CHROME=... \
//	LOOM_VSCODE_LANGPACK=<official .vsix> go test -run E2ERealVSCodeLocale ./internal/vscode
func TestE2ERealVSCodeLocale(t *testing.T) {
	tarball, chrome, pack := e2eWorkbenchInputs(t)
	blockExternalNetwork(t)
	l := testEnv(t)
	if _, err := Install(l, tarball); err != nil {
		t.Fatal(err)
	}
	seedLanguagePack(t, pack)
	home := os.Getenv("HOME")
	repo := filepath.Join(home, "repo")
	os.MkdirAll(repo, 0755)
	ws := map[string][]Root{"w1": {{Path: repo, Name: "repo", Kind: "repo"}}}
	ts := newTestServer(t, Options{Roots: rootsOf(ws), Command: supervisorCommand(t)})
	url := workbenchURL(t, ts)
	page, chromeProc := launchRealWorkbench(t, chrome, ts, url)
	checkChineseWorkbench(t, page)
	checkKeyedEditor(t, ts)
	checkNoWelcome(t, page)
	checkBrowserExternalBlocked(t, page)
	checkLocaleInstall(t, l)
	page.shot("/tmp/t20-locale-workbench.png")

	// Offline restart: cached pack + generated NLS must be enough. Network is
	// pointed at a closed port so a gallery attempt cannot succeed.
	ts.srv.Close()
	ts.m.Close()
	if err := StopServer(l, 20*time.Second); err != nil {
		t.Fatal(err)
	}
	ts2 := newTestServer(t, Options{Roots: rootsOf(ws), Command: supervisorCommand(t)})
	url2 := workbenchURL(t, ts2)
	navigateKeyed(t, page, ts2, url2)
	checkChineseWorkbench(t, page)
	checkBrowserExternalBlocked(t, page)
	checkLocaleInstall(t, l)
	page.shot("/tmp/t20-locale-offline.png")
	if err := syscall.Kill(-chromeProc.Process.Pid, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
		t.Logf("chrome cleanup: %v", err)
	}
	_ = chromeProc.Wait()
}

// checkKeyedEditor: the real workbench, opened under /vscode/~<editor key>/,
// built all its requests under that prefix (BG27-01): its remote
// WebSocket opened there, nothing under /vscode/ was refused, and no
// request it made carried the page key (SEC-L5).
func checkKeyedEditor(t *testing.T, ts *testServer) {
	t.Helper()
	sockets := 0
	for _, r := range ts.requests() {
		if !strings.HasPrefix(r.path, "/vscode/") {
			continue
		}
		if !strings.HasPrefix(r.path, "/vscode/~") || r.status == http.StatusUnauthorized || len(ts.pageKey) != 64 || strings.Contains(r.path, ts.pageKey) {
			t.Errorf("editor request outside the keyed prefix or refused: %s %d", r.path, r.status)
		}
		if r.status == http.StatusSwitchingProtocols {
			sockets++
		}
	}
	if sockets == 0 {
		t.Fatalf("the workbench opened no WebSocket under the keyed prefix: %v", ts.requests())
	}
	t.Logf("keyed editor: %d WebSockets, %d requests", sockets, len(ts.requests()))
}

// e2eWorkbenchInputs requires the standard real-workbench opt-in and returns
// the explicitly provided tarball, Chromium and official language-pack VSIX.
func e2eWorkbenchInputs(t *testing.T) (tarball, chrome, pack string) {
	t.Helper()
	if os.Getenv("LOOM_VSCODE_E2E") != "1" {
		t.Skip("set LOOM_VSCODE_E2E=1 with LOOM_VSCODE_TARBALL, LOOM_VSCODE_CHROME and LOOM_VSCODE_LANGPACK")
	}
	tarball, chrome, pack = os.Getenv("LOOM_VSCODE_TARBALL"), os.Getenv("LOOM_VSCODE_CHROME"), os.Getenv("LOOM_VSCODE_LANGPACK")
	if tarball == "" || chrome == "" || pack == "" {
		t.Skip("LOOM_VSCODE_TARBALL, LOOM_VSCODE_CHROME and LOOM_VSCODE_LANGPACK are required")
	}
	return tarball, chrome, pack
}

// seedLanguagePack verifies the official VSIX against the pinned hash and
// seeds the private download cache that EnsureLocale installs from offline.
func seedLanguagePack(t *testing.T, pack string) {
	t.Helper()
	b, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	if got := sha(b); got != languagePackSHA256 {
		t.Fatalf("language pack hash %s, want pinned %s", got, languagePackSHA256)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	downloads := filepath.Join(cache, "loom", "downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	// fetch.Download names the cached file after the URL's base name.
	if err := os.WriteFile(filepath.Join(downloads, filepath.Base(languagePackURL)), b, 0600); err != nil {
		t.Fatal(err)
	}
}

// blockExternalNetwork points every proxy at a closed local port and proves
// the Go side cannot reach the public network. A missing cached pack then
// fails immediately instead of waiting on marketplace DNS/connect timeouts.
func blockExternalNetwork(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(k, "http://127.0.0.1:1")
	}
	probeServerExternalBlocked(t, os.Environ())
}

func checkChineseWorkbench(t *testing.T, c *cdp) {
	t.Helper()
	c.waitTrue("workbench", `!!document.querySelector('.monaco-workbench .part.editor')`, 90*time.Second)
	time.Sleep(2 * time.Second)
	lang := c.evalString(`globalThis._VSCODE_NLS_LANGUAGE || ''`)
	if lang != languagePackLocale {
		t.Fatalf("workbench NLS language %q, want %q", lang, languagePackLocale)
	}
	t.Logf("workbench runtime NLS language = %s", lang)
	labels := c.evalString(`[...document.querySelectorAll('[aria-label]')].map((e) => e.getAttribute('aria-label')).filter(Boolean).join('\n')`)
	body := c.evalString(`document.body.innerText`)
	for _, want := range []string{"资源管理器", "源代码管理", "扩展"} {
		if !strings.Contains(labels, want) && !strings.Contains(body, want) {
			t.Fatalf("Chinese workbench UI missing %q; labels=%s", want, labels[:min(len(labels), 1000)])
		}
	}
}

// checkNoWelcome: on a fresh profile the defaults Loom serves are in effect,
// so neither the (English) Welcome page / walkthrough nor the Chat side bar
// opens (visual_audit #1).
func checkNoWelcome(t *testing.T, c *cdp) {
	t.Helper()
	if got := c.evalString(`String(!!document.querySelector('.gettingStartedContainer') || [...document.querySelectorAll('.tabs-container .tab')].some((e) => /Welcome|Walkthrough|欢迎|演练/.test(e.getAttribute('aria-label') || e.textContent)))`); got != "false" {
		t.Fatalf("Welcome / walkthrough editor opened on startup: %s", c.evalString(`[...document.querySelectorAll('.tabs-container .tab')].map((e) => e.getAttribute('aria-label')).join(' | ')`))
	}
	if got := c.evalString(`String(!!document.querySelector('.part.auxiliarybar') && document.querySelector('.part.auxiliarybar').offsetParent !== null)`); got != "false" {
		t.Fatal("secondary side bar (Chat) visible on startup")
	}
}

func checkLocaleInstall(t *testing.T, l Layout) {
	t.Helper()
	dir := languagePackDir(l)
	var p localePack
	if err := readJSON(filepath.Join(dir, "package.json"), &p); err != nil {
		t.Fatalf("language pack manifest: %v", err)
	}
	if err := p.validForServer(); err != nil {
		t.Fatal(err)
	}
	var ext []map[string]any
	if err := readJSON(filepath.Join(l.Extensions, "extensions.json"), &ext); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range ext {
		if ident, _ := e["identifier"].(map[string]any); strings.EqualFold(stringValue(ident["id"]), languagePackID) {
			found = true
			if stringValue(e["version"]) != languagePackVersion {
				t.Fatalf("registered pack version %v, want %s", e["version"], languagePackVersion)
			}
		}
	}
	if !found {
		t.Fatalf("language pack not registered: %v", ext)
	}
	t.Logf("official language pack %s@%s registered; NLS cache present", languagePackID, languagePackVersion)
	commit, version, err := productInfo(l)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(nlsCachePath(l, commit, version)); err != nil {
		t.Fatalf("NLS cache: %v", err)
	}
}

func probeServerExternalBlocked(t *testing.T, env []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "curl", "-sS", "--max-time", "5", "https://example.com/t20-server-probe")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("server-side external network was reachable: %s", out)
	}
	t.Logf("server-side external probe blocked: %v (%s)", err, strings.TrimSpace(string(out)))
}

func checkBrowserExternalBlocked(t *testing.T, c *cdp) {
	t.Helper()
	var probe struct {
		State  string `json:"state"`
		Type   string `json:"type"`
		Status int    `json:"status"`
		Error  string `json:"error"`
	}
	// no-cors makes a reachable cross-origin response an opaque success
	// instead of a CORS read error. A timeout is explicitly unverified and
	// fails; only a rejected fetch proves the closed proxy blocked it.
	raw := c.eval(`Promise.race([
		fetch('https://example.com/t20-browser-probe-'+Date.now(), {mode:'no-cors', cache:'no-store'})
			.then((r) => ({state:'reachable', type:r.type, status:r.status}))
			.catch((e) => ({state:'blocked', error:String(e)})),
		new Promise((r) => setTimeout(() => r({state:'timeout'}), 5000))
	])`)
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("browser-side external probe result unreadable: %s (%v)", raw, err)
	}
	switch probe.State {
	case "blocked":
		t.Logf("browser-side external probe blocked: %s", probe.Error)
	case "reachable":
		t.Fatalf("browser-side external network was reachable: type=%s status=%d", probe.Type, probe.Status)
	case "timeout":
		t.Fatalf("browser-side external probe timed out: network block unverified")
	default:
		t.Fatalf("browser-side external probe returned %+v", probe)
	}
}

func workbenchURL(t *testing.T, ts *testServer) string {
	t.Helper()
	status, body, _ := ts.get("/api/vscode/url?ws=w1&context=" + "root:" + filepath.Join(os.Getenv("HOME"), "repo") + "&roots=" + filepath.Join(os.Getenv("HOME"), "repo") + "&frame=locale-e2e")
	if status != 200 {
		t.Fatalf("url: %d %s", status, body)
	}
	var res struct{ URL string }
	if err := json.Unmarshal(body, &res); err != nil || res.URL == "" {
		t.Fatalf("url response %s: %v", body, err)
	}
	return res.URL
}

func launchRealWorkbench(t *testing.T, chrome string, ts *testServer, appURL string) (*cdp, *exec.Cmd) {
	t.Helper()
	port := freePort(t)
	profile := t.TempDir()
	cmd := exec.Command(chrome, "--proxy-server=http://127.0.0.1:1", "--proxy-bypass-list=127.0.0.1;localhost", "--no-sandbox", "--disable-gpu",
		"--remote-debugging-port="+strconv.Itoa(port), "--user-data-dir="+profile, "--window-size=1440,900", "about:blank")
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(name, "http_proxy") || strings.EqualFold(name, "https_proxy") || strings.EqualFold(name, "all_proxy") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); cmd.Wait() })
	c := dialCDP(t, port)
	c.call("Page.enable", nil)
	c.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false})
	navigateKeyed(t, c, ts, appURL)
	return c, cmd
}
