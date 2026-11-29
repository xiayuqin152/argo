package herdrcore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"loom/internal/paths"
)

const (
	argoHCSocketEnv   = "ARGO_HC_SOCKET"
	argoHCDisabledEnv = "ARGO_HC_DISABLED"
	hcSocketEnv       = "HC_SOCKET"
	hcSessionEnv      = "HC_SESSION"

	argoLocalRuntimeMarker = "/Library/Application Support/Argo/runtime"
)

// ErrDisabled indicates herdr-core access is explicitly disabled in this
// environment (e.g., restricted non-full-autonomy headless tasks).
var ErrDisabled = errors.New("herdr-core access is disabled in this environment")

func isHCDisabled() bool {
	v := strings.TrimSpace(os.Getenv(argoHCDisabledEnv))
	return v != "" && v != "0" && !strings.EqualFold(v, "false")
}

// HolderSocketHeadroom is the sun_path byte margin herdr-core needs beside its
// main socket for <stem>.holder.<8hex>.sock (16 bytes when original ends in
// ".sock", 21 bytes otherwise).
func HolderSocketHeadroom(original string) int {
	if strings.HasSuffix(filepath.Clean(original), ".sock") {
		return 16
	}
	return 21
}

// IsArgoLocalRuntimePath reports whether p lies inside macOS LocalRuntime.swift's
// private ~/Library/Application Support/Argo/runtime XDG redirection tree.
func IsArgoLocalRuntimePath(p string) bool {
	if p == "" {
		return false
	}
	for _, candidate := range []string{filepath.Clean(p), paths.Canonical(p)} {
		slash := filepath.ToSlash(candidate)
		if strings.HasSuffix(slash, argoLocalRuntimeMarker) || strings.Contains(slash, argoLocalRuntimeMarker+"/") {
			return true
		}
	}
	return false
}

// ResolveSocket resolves the herdr-core Unix socket path and whether Argo owns
// that isolated instance:
//   - If ARGO_HC_SOCKET or HC_SOCKET is non-empty, shorten it via
//     paths.EnsureSocketPathWithHeadroom (+16/+21 bytes for .holder.<8hex>.sock)
//     and return owned = true.
//   - Otherwise (owned = false, shared with Persona and Herdr App), resolve the
//     exact user-default herdr-core socket while ignoring any XDG_* variable
//     redirected into ~/Library/Application Support/Argo/runtime/.
func shortenOwnedSocket(raw string) (string, error) {
	headroom := HolderSocketHeadroom(raw)
	short, err := paths.ResolveSocketPathWithHeadroom(raw, headroom)
	if err != nil {
		return "", err
	}
	if short != filepath.Clean(raw) {
		return paths.EnsureSocketPathWithHeadroom(raw, headroom)
	}
	return short, nil
}

// ResolveSocketReadOnly resolves the herdr-core Unix socket path without
// creating any directories or short-socket symlinks on disk (for doctor/status).
func ResolveSocketReadOnly() (sockPath string, owned bool, err error) {
	if isHCDisabled() {
		return "", false, ErrDisabled
	}
	for _, key := range []string{argoHCSocketEnv, hcSocketEnv} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			headroom := HolderSocketHeadroom(raw)
			short, err := paths.ResolveSocketPathWithHeadroom(raw, headroom)
			if err != nil {
				return "", true, fmt.Errorf("resolve %s: %w", key, err)
			}
			return short, true, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false, fmt.Errorf("resolve user home for herdr-core socket: %w", err)
	}
	sock, err := userDefaultSocketPath(runtime.GOOS, os.Getuid(), home, os.Getenv, isDir)
	if err != nil {
		return "", false, err
	}
	return sock, false, nil
}

func ResolveSocket() (sockPath string, owned bool, err error) {
	if isHCDisabled() {
		return "", false, ErrDisabled
	}
	for _, key := range []string{argoHCSocketEnv, hcSocketEnv} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			short, err := shortenOwnedSocket(raw)
			if err != nil {
				return "", true, fmt.Errorf("resolve %s: %w", key, err)
			}
			return short, true, nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false, fmt.Errorf("resolve user home for herdr-core socket: %w", err)
	}
	sock, err := userDefaultSocketPath(runtime.GOOS, os.Getuid(), home, os.Getenv, isDir)
	if err != nil {
		return "", false, err
	}
	return sock, false, nil
}

func userDefaultSocketPath(
	goos string,
	uid int,
	home string,
	getenv func(string) string,
	dirExists func(string) bool,
) (string, error) {
	_ = goos
	xdg := func(key, fallback string) string {
		if d := strings.TrimSpace(getenv(key)); d != "" && !IsArgoLocalRuntimePath(d) {
			return d
		}
		if home == "" {
			return ""
		}
		return filepath.Join(home, fallback)
	}

	if cfg := xdg("XDG_CONFIG_HOME", ".config"); cfg != "" {
		if p := configSocket(filepath.Join(cfg, "herdr-core", "config.toml")); p != "" {
			return p, nil
		}
	}

	session := validSessionName(getenv(hcSessionEnv))
	if session == "" {
		return "", fmt.Errorf("invalid %s %q", hcSessionEnv, getenv(hcSessionEnv))
	}

	run := strings.TrimSpace(getenv("XDG_RUNTIME_DIR"))
	if IsArgoLocalRuntimePath(run) {
		run = ""
	}
	if run == "" {
		if d := "/run/user/" + strconv.Itoa(uid); dirExists(d) {
			run = d
		}
	}
	if run != "" {
		return filepath.Join(run, "herdr-core", session+".sock"), nil
	}

	state := xdg("XDG_STATE_HOME", filepath.Join(".local", "state"))
	if state == "" {
		return "", errors.New("cannot resolve herdr-core state directory")
	}
	return filepath.Join(state, "herdr-core", session, session+".sock"), nil
}

func validSessionName(raw string) string {
	session := strings.TrimSpace(raw)
	if session == "" {
		session = "default"
	}
	if strings.ContainsAny(session, `/\:*?"<>|`) || session == "." || session == ".." {
		return ""
	}
	return session
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// configSocket reads the top-level `socket = "..."` string of hc's config.toml.
// Keys inside a [table] do not count.
func configSocket(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var cfg map[string]any
	if err := toml.Unmarshal(b, &cfg); err != nil {
		return ""
	}
	s, _ := cfg["socket"].(string)
	return strings.TrimSpace(s)
}
