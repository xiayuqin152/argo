package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"loom/internal/fetch"
	"loom/internal/rgdist"
	"loom/internal/rgdist/rgtest"
	"loom/internal/testisolate"
)

func setupTestHome(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "loom-setup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	for key, value := range map[string]string{
		"HOME": dir, "XDG_CONFIG_HOME": filepath.Join(dir, "c"), "XDG_DATA_HOME": filepath.Join(dir, "d"),
		"XDG_STATE_HOME": filepath.Join(dir, "s"), "XDG_CACHE_HOME": filepath.Join(dir, "cache"), "XDG_RUNTIME_DIR": filepath.Join(dir, "run"),
		"HTTPS_PROXY": "", "https_proxy": "", "HTTP_PROXY": "", "http_proxy": "", "ALL_PROXY": "", "all_proxy": "",
	} {
		t.Setenv(key, value)
	}
	return dir
}

func TestSetupProxyPersistsExplicitURL(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	path, _ := fetch.ConfigPath()
	os.MkdirAll(filepath.Dir(path), 0700)
	// Older versions allowed an invalid port. An explicit edit can replace it.
	before := []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"name":"keep"}],"custom":1234567890123456789,"network":{"mode":"custom","proxy":"http://proxy.example:65536","terminals":true,"noProxy":["local.test"]}}`)
	os.WriteFile(path, before, 0600)
	var out bytes.Buffer
	if err := setupProxy(&out, "http://user:secret@proxy.example:8080"); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(after, &cfg); err != nil {
		t.Fatal(err)
	}
	var profiles []map[string]string
	var gateway map[string]string
	if json.Unmarshal(cfg["profiles"], &profiles) != nil || len(profiles) != 1 || profiles[0]["name"] != "keep" || string(cfg["custom"]) != "1234567890123456789" || json.Unmarshal(cfg["gateway"], &gateway) != nil || gateway["listen"] != "127.0.0.1:0" {
		t.Fatalf("unrelated config changed: %s", after)
	}
	cur, _ := fetch.LoadNetworkSettings()
	if cur.Mode != fetch.NetworkModeCustom || cur.Proxy != "http://user:secret@proxy.example:8080" || !cur.Terminals || len(cur.NoProxy) != 1 || cur.NoProxy[0] != "local.test" {
		t.Fatalf("saved settings: %+v", cur)
	}
	if strings.Contains(out.String(), "secret") {
		t.Fatalf("password printed: %s", out.String())
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0600 {
		t.Fatalf("permissions %v", st.Mode())
	}
}

func TestSetupProxyRejectsInvalidURL(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	path, _ := fetch.ConfigPath()
	os.MkdirAll(filepath.Dir(path), 0700)
	before := `{"gateway":{"listen":"127.0.0.1:0"}}`
	os.WriteFile(path, []byte(before), 0600)
	var out bytes.Buffer
	for _, bad := range []string{"127.0.0.1:7890", "ftp://proxy.example:21", "http://proxy.example:65536"} {
		err := setupProxy(&out, bad)
		if err == nil || !strings.Contains(err.Error(), "保存远程代理") {
			t.Fatalf("accepted %q: %v", bad, err)
		}
		got, _ := os.ReadFile(path)
		if string(got) != before {
			t.Fatalf("%q rewrote config: %s", bad, got)
		}
	}
}

func TestSetupProxyEnvironmentIsNotPersisted(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	t.Setenv("HTTPS_PROXY", "http://user:password@proxy.invalid:7890")
	var out bytes.Buffer
	if err := setupProxy(&out, ""); err != nil {
		t.Fatal(err)
	}
	path, _ := fetch.ConfigPath()
	if _, err := os.Stat(path); !os.IsNotExist(err) || strings.Contains(out.String(), "password") {
		t.Fatalf("environment persisted or secret printed: %v %s", err, out.String())
	}
}

func TestSetupProxyRejectsMalformedConfig(t *testing.T) {
	if isolate(t) {
		return
	}
	setupTestHome(t)
	path, _ := fetch.ConfigPath()
	os.MkdirAll(filepath.Dir(path), 0700)
	for _, value := range []string{"{broken", "null", "[]"} {
		os.WriteFile(path, []byte(value), 0600)
		if _, err := saveSetupProxy("http://proxy.example:8080"); err == nil {
			t.Fatalf("accepted %q", value)
		}
		after, _ := os.ReadFile(path)
		if string(after) != value {
			t.Fatal("malformed config overwritten")
		}
	}
}

// The real setup command installs itself, reuses the installed rg,
// enables a fake systemd unit and prints a QR through the real daemon.
func TestSetupAndDoctorEndToEnd(t *testing.T) {
	e := newE2E(t)
	home := filepath.Join(e.base, "home")
	data := filepath.Join(e.base, "data")
	e.env = append(e.env, "XDG_DATA_HOME="+data, "XDG_CACHE_HOME="+filepath.Join(e.base, "cache"),
		"XDG_RUNTIME_DIR="+filepath.Join(e.base, "runtime"), "HTTPS_PROXY=http://127.0.0.1:1", "https_proxy=")
	for name, body := range map[string]string{"systemctl": "#!/bin/sh\nexit 0\n", "loginctl": "#!/bin/sh\necho yes\n"} {
		os.WriteFile(filepath.Join(e.base, "bin", name), []byte(body), 0700)
	}
	for _, name := range []string{"claude", "codex"} {
		fakeDoctorCLI(t, filepath.Join(e.base, "bin"), name, "test-version", "--plugin-dir\n--session-id\n--append-system-prompt\n--resume\n--fork-session\n--config\nresume\nfork\nexec\n")
	}
	// FT27-04: a screened wrapper and a configured profile that lost its
	// execute bit, as both entry points (CLI and /api/doctor) must list them.
	os.WriteFile(filepath.Join(e.base, "bin", "gemcc"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0700)
	os.WriteFile(filepath.Join(e.base, "bin", "brokencc"), []byte("#!/bin/sh\nexec claude \"$@\"\n"), 0600)
	os.MkdirAll(filepath.Join(e.base, "config", "loom"), 0700)
	os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"gateway":{"listen":"127.0.0.1:0"},"profiles":[{"command":"brokencc","name":"brokencc","engine":"claude"}]}`), 0600)
	e.env = append(e.env, "LOOM_CLI_PATH="+filepath.Join(e.base, "bin"))
	// e2e's separate binary has the official pins; prepare an already installed
	// fake rg so its setup run remains completely offline. Stage executables
	// before Parallel, then publish them after the daemon's initial rg probe.
	os.MkdirAll(filepath.Join(home, ".local", "bin"), 0700)
	stagedRG := filepath.Join(e.base, "setup-rg")
	stagedBinRG := filepath.Join(e.base, "setup-bin-rg")
	for _, path := range []string{stagedRG, stagedBinRG} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho ripgrep-test\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Parallel()
	e.startDaemon()
	if err := os.Rename(stagedRG, filepath.Join(home, ".local", "bin", "rg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(stagedBinRG, filepath.Join(e.base, "bin", "rg")); err != nil {
		t.Fatal(err)
	}
	var lastSetup string
	for i := 0; i < 2; i++ {
		out, err := e.loomd("setup", "--host", "127.0.0.1")
		if err != nil || !strings.Contains(out, "argo1:") || !strings.Contains(out, "安装完成") || !strings.Contains(out, "▀") && !strings.Contains(out, "█") {
			t.Fatalf("setup: %v\n%s", err, out)
		}
		lastSetup = out
	}
	link := filepath.Join(home, ".local", "bin", "argo")
	target, err := os.Readlink(link)
	if err != nil || !strings.HasPrefix(target, filepath.Join(data, "loom", "bin")+"/") {
		t.Fatalf("link %s: %v", target, err)
	}
	unit, err := os.ReadFile(filepath.Join(e.base, "config", "systemd", "user", "argo.service"))
	if err != nil || !strings.Contains(string(unit), "ExecStart="+link+" serve --daemon") {
		t.Fatalf("unit: %v %s", err, unit)
	}
	assertDoctorE2E(t, e, lastSetup)
}

func TestRGWithoutPinnedRelease(t *testing.T) {
	if isolate(t) {
		return
	}
	home := setupTestHome(t)
	t.Setenv("PATH", home)
	// Simulate a missing release on Linux. On Darwin use the actual release list.
	old, oldBase := rgdist.Releases, rgdist.URLBase
	if runtime.GOOS == "linux" {
		rgdist.Releases = nil
	}
	rgdist.URLBase = "file:///"
	t.Cleanup(func() { rgdist.Releases, rgdist.URLBase = old, oldBase })

	var out bytes.Buffer
	if err := setupDependencies(t.Context(), &out, ""); err != nil || !strings.Contains(out.String(), "PATH") || strings.Contains(out.String(), "后台") {
		t.Fatalf("setup without rg: %v %s", err, out.String())
	}
	c := doctorRG()
	if c.Status != "error" || !strings.Contains(c.Remedy, "PATH") || strings.Contains(c.Remedy, "argo ") {
		t.Fatalf("doctor without rg: %+v", c)
	}
	out.Reset()
	for _, args := range [][]string{{"install", "--progress"}, {"install", "--tarball", "missing"}} {
		err := rgCommand(args, &out)
		if err == nil || !strings.Contains(err.Error(), runtime.GOOS+"/"+runtime.GOARCH) || !strings.Contains(err.Error(), "PATH") || out.Len() != 0 {
			t.Fatalf("rg %v: %v %s", args, err, out.String())
		}
	}
	if err := setupCommand([]string{"--rg-tarball", "missing"}, strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), "PATH") || out.Len() != 0 {
		t.Fatalf("explicit setup: %v %s", err, out.String())
	}

	rg := filepath.Join(home, "rg")
	if err := os.WriteFile(rg, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := setupDependencies(t.Context(), &out, ""); err != nil || !strings.Contains(out.String(), rg) {
		t.Fatalf("setup with rg on PATH: %v %s", err, out.String())
	}
	if c := doctorRG(); c.Status != "ok" || c.Detail != rg || c.Remedy != "" {
		t.Fatalf("doctor with rg on PATH: %+v", c)
	}
}

func TestSetupOfflineRGAndInstallFailure(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("pinned rg tarballs are Linux-only")
	}
	if isolate(t) {
		return
	}
	setupTestHome(t)
	var out bytes.Buffer
	if err := setupDependencies(t.Context(), &out, ""); err != nil || !strings.Contains(out.String(), "后台下载安装") {
		t.Fatalf("setup without rg on Linux: %v %s", err, out.String())
	}
	if c := doctorRG(); c.Remedy != "argo rg install 或 argo setup" {
		t.Fatalf("doctor without rg on Linux: %+v", c)
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	const body = "#!/bin/sh\necho fake-rg\n"
	release, err := rgdist.For(runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	name := "ripgrep-" + rgdist.Version + "-" + release.Triple + "/rg"
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte(body))
	tw.Close()
	gz.Close()
	sum := sha256.Sum256(archive.Bytes())
	old := rgdist.Releases
	rgdist.Releases = map[string]rgdist.Release{runtime.GOARCH: {Triple: release.Triple, SHA256: hex.EncodeToString(sum[:])}}
	t.Cleanup(func() { rgdist.Releases = old })
	path := filepath.Join(t.TempDir(), "rg.tar.gz")
	if err := os.WriteFile(path, archive.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := setupDependencies(t.Context(), &out, path); err != nil {
		t.Fatal(err)
	}
	rg, _ := rgdist.Dest()
	installed, err := os.ReadFile(rg)
	if err != nil || string(installed) != body {
		t.Fatalf("offline rg: %v %s", err, installed)
	}
	// An explicit tarball takes precedence over the installed rg.
	out.Reset()
	err = setupCommand([]string{"--rg-tarball", path + ".missing"}, strings.NewReader(""), &out)
	if err == nil || !strings.Contains(err.Error(), "安装 rg") {
		t.Fatalf("expected rg install failure: %v", err)
	}
	if strings.Contains(out.String(), "argo1:") || strings.Contains(out.String(), "安装完成") {
		t.Fatal(out.String())
	}
}

// A test daemon gets the developer's ripgrep through its private home and
// never downloads one: the download is a real network request, and a search
// that races it answers 503 on a slow machine.
func TestE2EDaemonHasRipgrepWithoutDownloading(t *testing.T) {
	rgtest.Require(t)
	e := newE2E(t)
	e.startDaemon()
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	var health struct {
		RG            bool `json:"rg"`
		Installations map[string]struct {
			State string `json:"state"`
		} `json:"installations"`
	}
	if c := e.api("GET", "/api/health", nil, &health); c != 200 {
		t.Fatalf("health: %d", c)
	}
	if !health.RG || health.Installations["rg"].State != "ready" {
		t.Fatalf("the daemon does not have rg ready: %+v", health)
	}
}

// IN-02: setup still prints the pairing code when rg is missing and serve
// cannot download it in the background.
func TestSetupLeavesDownloadsToServe(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux serve installs rg")
	}
	e := newE2E(t)
	e.env = append(e.env, "XDG_DATA_HOME="+filepath.Join(e.base, "data"), "HTTPS_PROXY=http://127.0.0.1:1", "https_proxy=",
		"PATH="+testisolate.Path(filepath.Join(e.base, "bin")))
	// This test is about a daemon with no ripgrep: drop the one newE2E hands over.
	if err := os.Remove(filepath.Join(e.base, "home", ".local", "bin", "rg")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"systemctl": "#!/bin/sh\nexit 0\n", "loginctl": "#!/bin/sh\necho yes\n"} {
		os.WriteFile(filepath.Join(e.base, "bin", name), []byte(body), 0700)
	}
	t.Parallel()
	e.startDaemon()
	out, err := e.loomd("setup", "--host", "127.0.0.1")
	if err != nil || !strings.Contains(out, "argo1:") || !strings.Contains(out, "安装完成") {
		t.Fatalf("setup did not finish without the downloads: %v\n%s", err, out)
	}
	if !strings.Contains(out, "rg 由 Argo 在后台下载安装") || strings.Contains(out, "安装 rg：") {
		t.Fatalf("setup output:\n%s", out)
	}
	tok, err := e.loomd("token")
	if err != nil {
		t.Fatal(err)
	}
	e.token = strings.TrimSpace(tok)
	var health struct {
		RG            bool `json:"rg"`
		Installations map[string]struct {
			State string `json:"state"`
		} `json:"installations"`
	}
	if c := e.api("GET", "/api/health", nil, &health); c != 200 {
		t.Fatalf("health: %d", c)
	}
	if st := health.Installations["rg"].State; st == "" || st == "idle" || st == "ready" {
		t.Fatalf("rg installation is not serve's: %+v", health)
	}
}

func TestSetupPairTransport(t *testing.T) {
	for _, mode := range []string{"", "direct", "tailcat"} {
		f := flag.NewFlagSet("setup", flag.ContinueOnError)
		value := pairTransportFlag(f)
		var args []string
		expected := "direct"
		if mode != "" {
			args = []string{"--transport", mode}
			expected = mode
		}
		if err := f.Parse(args); err != nil || *value != expected {
			t.Fatalf("transport %q -> %q: %v", mode, *value, err)
		}
	}
	var out bytes.Buffer
	if err := setupCommand([]string{"--transport", "unknown"}, strings.NewReader(""), &out); err == nil || !strings.Contains(err.Error(), "direct or tailcat") {
		t.Fatalf("setup should reject unsupported transport before installing: %v", err)
	}
}
