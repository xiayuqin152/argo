package vscode

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLinuxReadyMatchesPayload(t *testing.T) {
	install := filepath.Join(t.TempDir(), "install")
	for _, d := range []string{"bin", "out"} {
		if err := os.MkdirAll(filepath.Join(install, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"bin/openvscode-server", "node", "out/server-main.js"} {
		if err := os.WriteFile(filepath.Join(install, filepath.FromSlash(f)), []byte("x"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	l := Layout{Install: install}
	if !l.Ready() {
		t.Fatal("Linux payload stopped being ready")
	}
}

func TestInstallHintUsesOnlineDefault(t *testing.T) {
	if got := (Layout{}.InstallHint()); got != "argo vscode install" {
		t.Fatalf("InstallHint = %q", got)
	}
}
