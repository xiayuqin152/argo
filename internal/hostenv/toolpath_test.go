package hostenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// toolHome is a HOME with ~/.local/bin/argo-tool and, when npm, an empty
// ~/.npm-global/bin.
func toolHome(t *testing.T, npm bool) (home, local, global string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	local, global = filepath.Join(home, ".local", "bin"), filepath.Join(home, ".npm-global", "bin")
	os.MkdirAll(local, 0700)
	os.WriteFile(filepath.Join(local, "argo-tool"), []byte("#!/bin/sh\necho tool\n"), 0700)
	if npm {
		os.MkdirAll(global, 0700)
	}
	return home, local, global
}

// U175: the tool directories go in front of a PATH that lacks them (the
// /usr/bin:/bin of a systemd or launchd start), once, only when they exist.
func TestToolPath(t *testing.T) {
	_, local, global := toolHome(t, true)
	for _, tc := range []struct{ in, want string }{
		{"/usr/bin:/bin", local + ":" + global + ":/usr/bin:/bin"},
		{"/usr/bin:" + local, global + ":/usr/bin:" + local},
		{local + ":" + global + ":/bin", local + ":" + global + ":/bin"},
		{"", local + ":" + global},
	} {
		if got := ToolPath(tc.in); got != tc.want {
			t.Errorf("ToolPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	os.Remove(global)
	if got := ToolPath("/bin"); got != local+":/bin" {
		t.Fatalf("missing npm dir added: %q", got)
	}
	if env := ToolPathEnv([]string{"A=1", "PATH=/bin"}); env[1] != "PATH="+local+":/bin" || env[0] != "A=1" { // testisolate:data an expected value, not a subprocess PATH
		t.Fatalf("ToolPathEnv = %q", env)
	}
	if LookPath("argo-tool", ToolPath("/usr/bin:/bin")) != filepath.Join(local, "argo-tool") || LookPath("argo-tool", "/usr/bin:/bin") != "" {
		t.Fatal("LookPath")
	}
}

// The login shell's PATH goes in front of the process's own: its order is
// kept, a directory appears once (trailing slashes included), and the tool
// directories stay the fallback ToolPath provides.
func TestLoginPath(t *testing.T) {
	_, local, global := toolHome(t, true)
	own := ToolPath("/usr/bin:/bin") // what serve starts with after EnsureToolPath
	if got, want := LoginPath("/opt/go/bin:/usr/bin:"+local, own), "/opt/go/bin:/usr/bin:"+local+":"+global+":/bin"; got != want {
		t.Errorf("LoginPath = %q, want %q", got, want)
	}
	t.Setenv("HOME", t.TempDir()) // no tool directories to fall back to
	if got := LoginPath("/usr/bin/:/bin:/bin", "/usr/bin:/bin"); got != "/usr/bin:/bin" {
		t.Errorf("duplicates: %q", got)
	}
	if got := LoginPath("", ""); got != "" {
		t.Errorf("empty: %q", got)
	}
}

// The shell form after an rc that sets PATH afresh (Debian /etc/profile):
// the tool is found, nothing is added twice, an empty PATH gets no ':' (the
// current directory).
func TestToolPathShell(t *testing.T) {
	home, local, global := toolHome(t, true)
	run := func(path string) string {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", ToolPathShell+ToolPathShell+`printf '%s|%s' "$PATH" "$(command -v argo-tool)"`)
		cmd.Env = []string{"HOME=" + home, "PATH=" + path}
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got, want := run("/usr/bin:/bin"), local+":"+global+":/usr/bin:/bin|"+filepath.Join(local, "argo-tool"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := run(""); !strings.HasPrefix(got, local+":"+global+"|") {
		t.Fatalf("empty PATH: %q", got)
	}
}
