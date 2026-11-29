package worktreesetup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// U175: a worktree's init script runs in a login shell whose files may set
// PATH afresh; the user's ~/.local/bin is still found.
func TestInitScriptFindsUserTools(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	local := filepath.Join(home, ".local", "bin")
	os.MkdirAll(local, 0700)
	os.WriteFile(filepath.Join(local, "argo-tool"), []byte("#!/bin/sh\n"), 0700)
	os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("PATH=/usr/bin:/bin\n"), 0600)
	for k, v := range map[string]string{"HOME": home, "SHELL": "/bin/bash", "PATH": "/usr/bin:/bin",
		"XDG_STATE_HOME": filepath.Join(base, "state"), "XDG_CONFIG_HOME": filepath.Join(base, "config")} {
		t.Setenv(k, v)
	}
	wt := filepath.Join(base, "wt")
	os.MkdirAll(wt, 0700)
	log, _ := os.Create(filepath.Join(base, "log"))
	defer log.Close()
	if code, err := runShell(context.Background(), wt, wt, "command -v argo-tool > found", Allocation{}, log); err != nil || code == nil || *code != 0 {
		b, _ := os.ReadFile(filepath.Join(base, "log"))
		t.Fatalf("init: %v %v %s", code, err, b)
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "found")); strings.TrimSpace(string(b)) != filepath.Join(local, "argo-tool") {
		t.Fatalf("found %q", b)
	}
}
