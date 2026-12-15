package herdrcore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/paths"
)

func TestResolveSocketOwnedShortensWithHolderHeadroom(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "hc-sock-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	// Construct a path near sun_path limit so .holder.<8hex>.sock would overflow without +16 headroom.
	limit := paths.SocketPathLimit()
	pad := limit - len(base) - len("/default.sock") - 4
	if pad < 1 {
		pad = 1
	}
	nearLimit := filepath.Join(base, strings.Repeat("d", pad), "default.sock")
	t.Setenv("ARGO_HC_SOCKET", nearLimit)
	t.Setenv("HC_SOCKET", filepath.Join(base, "shared.sock"))

	sock, owned, err := ResolveSocket()
	if err != nil {
		t.Fatalf("ResolveSocket: %v", err)
	}
	if filepath.Dir(sock) != filepath.Dir(nearLimit) {
		t.Cleanup(func() { _ = os.Remove(filepath.Dir(sock)) })
	}
	if !owned {
		t.Fatal("expected owned=true when ARGO_HC_SOCKET is set")
	}
	maxMain := limit - 16
	if len(sock) > maxMain {
		t.Fatalf("sock %q len=%d exceeds headroom limit %d", sock, len(sock), maxMain)
	}
	holder := strings.TrimSuffix(sock, ".sock") + ".holder.1234abcd.sock"
	if len(holder) > limit {
		t.Fatalf("holder %q len=%d exceeds sun_path limit %d", holder, len(holder), limit)
	}
	if got, owned, err := ResolveSocketReadOnly(); err != nil || !owned || got != sock {
		t.Fatalf("ResolveSocketReadOnly() = (%q, %v, %v), want (%q, true, nil)", got, owned, err, sock)
	}
}

func TestResolveSocketHCOverrideStaysShared(t *testing.T) {
	base, err := os.MkdirTemp("/tmp", "hc-shared-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	// The external socket fits sun_path and needs no Argo holder headroom.
	pad := paths.SocketPathLimit() - len(base) - len("/external.sock") - 2
	sock := filepath.Join(base, strings.Repeat("d", pad), "external.sock")
	t.Setenv("ARGO_HC_SOCKET", "")
	t.Setenv("HC_SOCKET", " "+sock+" ")
	for name, resolve := range map[string]func() (string, bool, error){
		"ResolveSocket":         ResolveSocket,
		"ResolveSocketReadOnly": ResolveSocketReadOnly,
	} {
		if got, owned, err := resolve(); err != nil || owned || got != sock {
			t.Errorf("%s() = (%q, %v, %v), want (%q, false, nil)", name, got, owned, err, sock)
			if target, _ := os.Readlink(filepath.Dir(got)); target == filepath.Dir(sock) {
				_ = os.Remove(filepath.Dir(got))
			}
		}
	}
	if _, err := os.Stat(filepath.Dir(sock)); !os.IsNotExist(err) {
		t.Fatalf("shared socket directory should not be created, stat err = %v", err)
	}
}

func TestResolveSocketUserDefaultAndMacLocalRuntimeBypass(t *testing.T) {
	home := t.TempDir()
	argoRuntime := filepath.Join(home, "Library", "Application Support", "Argo", "runtime")
	for _, sub := range []string{"config/herdr-core", "state", "run"} {
		if err := os.MkdirAll(filepath.Join(argoRuntime, sub), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Even if someone wrote a config.toml inside Argo's redirected runtime config,
	// owned==false MUST ignore it and use the user's real HOME!
	if err := os.WriteFile(filepath.Join(argoRuntime, "config", "herdr-core", "config.toml"), []byte("socket = \"/wrong/argo-runtime.sock\"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	envMap := map[string]string{
		"XDG_CONFIG_HOME": filepath.Join(argoRuntime, "config"),
		"XDG_STATE_HOME":  filepath.Join(argoRuntime, "state"),
		"XDG_RUNTIME_DIR": filepath.Join(argoRuntime, "run"),
	}
	getenv := func(k string) string { return envMap[k] }

	// 1. macOS (no /run/user/<uid>): resolves ~/.local/state/herdr-core/default/default.sock
	gotDarwin, err := userDefaultSocketPath("darwin", 501, home, getenv, func(string) bool { return false })
	if err != nil {
		t.Fatalf("darwin userDefaultSocketPath: %v", err)
	}
	wantDarwin := filepath.Join(home, ".local", "state", "herdr-core", "default", "default.sock")
	if gotDarwin != wantDarwin {
		t.Fatalf("darwin socket = %q, want %q", gotDarwin, wantDarwin)
	}

	// 2. Linux with /run/user/1001 present: resolves /run/user/1001/herdr-core/default.sock
	gotLinux, err := userDefaultSocketPath("linux", 1001, home, getenv, func(d string) bool {
		return d == "/run/user/1001"
	})
	if err != nil {
		t.Fatalf("linux userDefaultSocketPath: %v", err)
	}
	if want := "/run/user/1001/herdr-core/default.sock"; gotLinux != want {
		t.Fatalf("linux socket = %q, want %q", gotLinux, want)
	}

	// 3. Top-level socket in real ~/.config/herdr-core/config.toml wins, while [table] socket does not.
	realCfgDir := filepath.Join(home, ".config", "herdr-core")
	if err := os.MkdirAll(realCfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realCfgDir, "config.toml"), []byte("[other]\nsocket = \"/ignored.sock\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gotTableOnly, err := userDefaultSocketPath("darwin", 501, home, getenv, func(string) bool { return false })
	if err != nil || gotTableOnly != wantDarwin {
		t.Fatalf("table socket should be ignored: got %q, err %v", gotTableOnly, err)
	}

	if err := os.WriteFile(filepath.Join(realCfgDir, "config.toml"), []byte("socket = \"/Users/alice/.hc/custom.sock\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gotTopCfg, err := userDefaultSocketPath("darwin", 501, home, getenv, func(string) bool { return false })
	if err != nil || gotTopCfg != "/Users/alice/.hc/custom.sock" {
		t.Fatalf("top-level config.toml socket = %q %v, want /Users/alice/.hc/custom.sock", gotTopCfg, err)
	}

	// 4. Invalid HC_SESSION fails explicitly.
	if err := os.Remove(filepath.Join(realCfgDir, "config.toml")); err != nil {
		t.Fatal(err)
	}
	envMap["HC_SESSION"] = "../escape"
	if _, err := userDefaultSocketPath("darwin", 501, home, getenv, func(string) bool { return false }); err == nil {
		t.Fatal("expected error for invalid HC_SESSION")
	}
}

func TestResolveSocketDisabledSentinelBlocksHostFallback(t *testing.T) {
	t.Setenv("ARGO_HC_DISABLED", "1")
	t.Setenv("ARGO_HC_SOCKET", "")
	t.Setenv("HC_SOCKET", "")
	if _, _, err := ResolveSocket(); err != ErrDisabled {
		t.Fatalf("ResolveSocket() err = %v, want ErrDisabled", err)
	}
	if _, _, err := ResolveSocketReadOnly(); err != ErrDisabled {
		t.Fatalf("ResolveSocketReadOnly() err = %v, want ErrDisabled", err)
	}
}
