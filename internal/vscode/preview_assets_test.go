package vscode

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPreviewAssetsInstalled(t *testing.T) {
	dir := t.TempDir()
	if err := installExtensionFS(dir, embeddedBridge(), "loom-bridge"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"markdown-preview.js", "markdown-preview.css", "mermaid.min.js", "MERMAID_VERSION", "mermaid-LICENSE.txt", "mermaid-NOTICE.txt"} {
		source, err := fs.ReadFile(embeddedBridge(), "loom-bridge/"+name)
		if err != nil {
			t.Fatal(err)
		}
		files, err := filepath.Glob(filepath.Join(dir, "loom.loom-bridge-*", name))
		if err != nil || len(files) != 1 {
			t.Fatalf("asset %s not installed: %v %v", name, files, err)
		}
		got, err := os.ReadFile(files[0])
		if err != nil || !bytes.Equal(source, got) {
			t.Fatalf("asset %s differs: %v", name, err)
		}
	}
}

func TestCommandAndControlSocketEnv(t *testing.T) {
	l := testEnv(t)
	t.Setenv("LOOM_PTYD_SOCKET", "/foreign/ptyd.sock")
	t.Setenv("LOOM_CONTROL_SOCKET", "/foreign/control.sock")
	env := strings.Join(serverEnv(l), "\n")
	if strings.Contains(env, "/foreign/") {
		t.Fatal("foreign sockets inherited")
	}
	for _, pair := range []string{
		"LOOM_PTYD_SOCKET=" + l.PTYDSocket,
		"LOOM_CONTROL_SOCKET=" + l.ControlSocket,
	} {
		if !strings.Contains(env, pair) {
			t.Fatalf("missing %s", pair)
		}
	}
}
