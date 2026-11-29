package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/hostenv"
	"loom/internal/testisolate"
)

// FT64-04: loomd doctor compares ptyd's environment with the login shell's
// the same way the session info compares an Agent's.
func TestDoctorEnv(t *testing.T) {
	env := func(e ...string) func() ([]string, error) { return func() ([]string, error) { return e, nil } }
	fail := func() ([]string, error) { return nil, errors.New("no ptyd") }
	for _, tc := range []struct {
		name          string
		ptyd, login   func() ([]string, error)
		status, words string
	}{
		{"same", env("PATH=/usr/bin", "EDITOR=vim", "LANG=C.UTF-8"), env("PATH=/usr/bin", "EDITOR=vim"), "ok", "一致"},
		{"stale and inherited", env("PATH=/usr/bin", "ORCA_PANE_KEY=p", "PAGER=cat", "https_proxy=http://u:pw@old:1"),
			env("PATH=/home/u/go/bin:/usr/bin", "GOPATH=/home/u/go", "https_proxy=http://new:2"), "warn",
			"少了：GOPATH；不同：PATH（少了 /home/u/go/bin）、https_proxy（Agent：http://***@old:1 · 登录 shell：http://new:2）；继承自启动它的终端或会话：ORCA_PANE_KEY、PAGER"},
		{"no ptyd", fail, env("PATH=/usr/bin"), "unknown", "读不到终端守护进程"},
		{"no login shell", env("PATH=/usr/bin"), fail, "unknown", "读不到登录 shell"},
	} {
		c := doctorEnv(tc.ptyd, tc.login)
		if c.Status != tc.status || !strings.Contains(c.Detail, tc.words) || strings.Contains(c.Detail, "pw@") {
			t.Errorf("%s: %+v", tc.name, c)
		}
		if tc.status == "warn" && c.Remedy == "" {
			t.Errorf("%s: no remedy", tc.name)
		}
	}
}

// The environment check says where PATH comes from: ptyd keeps the PATH it
// was started with, Argo's own process (serve) follows the login shell in the
// background when an rc file changes.
func TestDoctorEnvNamesTheProcessPathSource(t *testing.T) {
	env := func(e ...string) func() ([]string, error) { return func() ([]string, error) { return e, nil } }
	ptyd := env("PATH=/usr/bin")
	if c := doctorEnv(ptyd, env("PATH=/home/u/tools/bin:/usr/bin")); !strings.Contains(c.Detail, "serve") || !strings.Contains(c.Detail, "登录 shell 的条目在前") {
		t.Fatalf("differing: %+v", c)
	}
	if c := doctorEnv(ptyd, ptyd); !strings.Contains(c.Detail, "登录 shell 的条目在前") {
		t.Fatalf("same: %+v", c)
	}
	if c := doctorEnv(ptyd, func() ([]string, error) { return nil, errors.New("timeout") }); !strings.Contains(c.Detail, "保持启动时的 PATH") {
		t.Fatalf("no login shell: %+v", c)
	}
}

// FT158-02: loomd's own proxy variables against the login shell's.
func TestDoctorProxyEnv(t *testing.T) {
	login := func(e ...string) func() ([]string, error) { return func() ([]string, error) { return e, nil } }
	if c := doctorProxyEnv([]string{"https_proxy=http://p:1", "PATH=/x"}, login("https_proxy=http://p:1", "PATH=/y")); c.Status != "ok" {
		t.Errorf("same: %+v", c)
	}
	c := doctorProxyEnv([]string{"ALL_PROXY=socks5h://u:pw@old:1"}, login("https_proxy=http://new:2"))
	if c.Status != "warn" || !strings.Contains(c.Detail, "少了：https_proxy") || !strings.Contains(c.Detail, "只有 Argo 进程有：ALL_PROXY") || strings.Contains(c.Detail, "pw") {
		t.Errorf("differ: %+v", c)
	}
	if c := doctorProxyEnv(nil, func() ([]string, error) { return nil, errors.New("timeout") }); c.Status != "unknown" || !strings.Contains(c.Detail, "Argo 进程自己的变量") {
		t.Errorf("no shell: %+v", c)
	}
}

// BG246-02: loomd doctor says whether terminals get a UTF-8 locale.
func TestDoctorLocale(t *testing.T) {
	for _, tc := range []struct {
		process []string
		utf8    string
		status  string
		detail  string
	}{
		{[]string{"LANG=zh_CN.UTF-8"}, "", "ok", "LANG=zh_CN.UTF-8"},
		{[]string{"LANG=", "LC_ALL=C"}, "C.utf8", "ok", "LC_ALL=C"},
		{[]string{"PATH=/bin"}, "C.utf8", "ok", "补 LANG=C.utf8"},
		{[]string{"LANG="}, "", "warn", "C locale"},
	} {
		c := doctorLocale(tc.process, tc.utf8)
		if c.Status != tc.status || !strings.Contains(c.Detail, tc.detail) || tc.status == "warn" && c.Remedy == "" {
			t.Errorf("%q %q: %+v", tc.process, tc.utf8, c)
		}
	}
}

// U175: loomd doctor resolves the common CLIs and the profiles' commands in
// the PATH an Agent gets — here the systemd /usr/bin:/bin with the tool
// directories put back — and says where each is or that it is missing.
func TestDoctorToolCLIs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	local := filepath.Join(home, ".local", "bin")
	os.MkdirAll(local, 0700)
	extTools := []string{"acme-cli", "tool-a", "tool-b", "tool-c"}
	for _, n := range append(append([]string(nil), extTools...), "mycc") {
		os.WriteFile(filepath.Join(local, n), []byte("#!/bin/sh\n"), 0700)
	}
	path := hostenv.ToolPath("/usr/bin:/bin")
	c := doctorToolCLIs(path, "登录 shell", extTools, []string{"mycc"})
	if c.Status != "ok" || !strings.Contains(c.Detail, "acme-cli（~/.local/bin/acme-cli）") || !strings.Contains(c.Detail, "mycc（~/.local/bin/mycc）") {
		t.Fatalf("all found: %+v", c)
	}
	os.Remove(filepath.Join(local, "tool-b"))
	c = doctorToolCLIs(path, "登录 shell", extTools, []string{"mycc", "/opt/none/dscc"})
	if c.Status != "warn" || !strings.Contains(c.Detail, "找不到：tool-b、/opt/none/dscc") || !strings.Contains(c.Remedy, "~/.local/bin") {
		t.Fatalf("missing: %+v", c)
	}
	// Without the tool directories (what the fix adds) nothing is found.
	if c := doctorToolCLIs("/usr/bin:/bin", "Argo 进程", extTools, nil); c.Status != "warn" || !strings.Contains(c.Detail, "找不到：acme-cli、tool-a、tool-b、tool-c") {
		t.Fatalf("bare PATH: %+v", c)
	}
}

// BG348-01: without extensions active, doctorTools() returns empty and a
// machine without external CLIs stays green on the profiles' commands alone.
func TestDoctorToolsEmptyWithoutExtension(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("PATH", testisolate.Path())
	local := filepath.Join(home, ".local", "bin")
	os.MkdirAll(local, 0700)
	os.WriteFile(filepath.Join(local, "mycc"), []byte("#!/bin/sh\n"), 0700)
	path := hostenv.ToolPath("/usr/bin:/bin")
	c := doctorToolCLIs(path, "登录 shell", doctorTools(), []string{"mycc"})
	if c.Status != "ok" || !strings.Contains(c.Detail, "mycc（~/.local/bin/mycc）") {
		t.Errorf("without extension: %+v", c)
	}
}
