package main

import (
	"bytes"
	"loom/internal/vscode"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedInstalledVSCodeLocale(t *testing.T, l vscode.Layout) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(l.Install, "out"), 0755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(l.Install, "product.json"), []byte(`{"commit":"testcommit","version":"`+strings.TrimPrefix(vscode.Version, "v")+`"}`), 0644)
	os.WriteFile(filepath.Join(l.Install, "out", "nls.keys.json"), []byte(`[]`), 0644)
	os.WriteFile(filepath.Join(l.Install, "out", "nls.messages.json"), []byte(`[]`), 0644)
	pack := filepath.Join(l.Extensions, "ms-ceintl.vscode-language-pack-zh-hans-1.108.2026021109")
	if err := os.MkdirAll(filepath.Join(pack, "translations"), 0700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"vscode-language-pack-zh-hans","publisher":"MS-CEINTL","version":"1.108.2026021109","engines":{"vscode":"^1.108.0"},"contributes":{"localizations":[{"languageId":"zh-cn","translations":[{"id":"vscode","path":"./translations/main.i18n.json"}]}]}}`
	os.WriteFile(filepath.Join(pack, "package.json"), []byte(manifest), 0600)
	os.WriteFile(filepath.Join(pack, "translations", "main.i18n.json"), []byte(`{"contents":{}}`), 0600)
}

func TestVSCodeInstallCLIReusesInstalledReleaseAndOfflineErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	dir, err := os.MkdirTemp("", "lvi")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "d"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "s"))
	l, err := vscode.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{l.Binary(), filepath.Join(l.Install, "node"), filepath.Join(l.Install, "out", "server-main.js")} {
		if err := os.MkdirAll(filepath.Dir(f), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	seedInstalledVSCodeLocale(t, l)
	var out bytes.Buffer
	if err := vscodeInstallCommand([]string{"--progress"}, &out); err != nil || out.String() != "ok "+l.Install+"\n" {
		t.Fatalf("already installed: %q %v", out.String(), err)
	}
	if err := vscodeInstallCommand([]string{"extra"}, &out); err == nil {
		t.Fatal("extra argument accepted")
	}
	if err := vscodeInstallCommand([]string{"--tarball", filepath.Join(dir, "missing.tar.gz")}, &out); err == nil {
		t.Fatal("offline tarball was ignored")
	}
}
