// Package paths names loomd's private state and config locations.
package paths

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// StateDir is $XDG_STATE_HOME/loom (default ~/.local/state/loom).
func StateDir() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "state")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_STATE_HOME must be an absolute path")
	}
	return filepath.Join(base, "loom"), nil
}

// DataDir is Argo's data root: $XDG_DATA_HOME/loom (default
// ~/.local/share/loom). It must not sit inside a user's code checkout; task
// worktrees default here instead of beside the repository (v1.33).
func DataDir() (string, error) {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "share")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_DATA_HOME must be an absolute path")
	}
	return filepath.Join(base, "loom"), nil
}

// ConfigHome is the user-config base: an explicit absolute XDG_CONFIG_HOME,
// otherwise the platform user-config directory. Darwin's os.UserConfigDir
// ignores XDG_CONFIG_HOME, so honoring it explicitly is what lets the
// standalone app keep its runtime state out of the user's CLI configuration.
// An invalid relative XDG_CONFIG_HOME is an error, not a silent fallback.
func ConfigHome() (string, error) {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		if !filepath.IsAbs(base) {
			return "", errors.New("XDG_CONFIG_HOME must be an absolute path")
		}
		return base, nil
	}
	return os.UserConfigDir()
}

// ConfigDir is the Argo configuration root: ConfigHome()/loom.
func ConfigDir() (string, error) {
	base, err := ConfigHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "loom"), nil
}

// PrivateDir creates dir (mode 0700) when missing and refuses one that other
// users can enter or that belongs to someone else.
func PrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s 不是目录", dir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s 属于其他用户", dir)
	}
	if info.Mode().Perm()&0077 != 0 {
		if err := os.Chmod(dir, 0700); err != nil {
			return err
		}
	}
	return nil
}

// State returns a file in the private state directory, creating the directory.
func State(name string) (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	if err := PrivateDir(dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// UploadsDir holds the files dropped or pasted into terminals (POST
// /api/upload): StateDir()/uploads. It does not create it.
func UploadsDir() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "uploads"), nil
}

// BrowserDownloadsRoot holds the Agent browser downloads of every
// workspace: StateDir()/browser/downloads.
func BrowserDownloadsRoot() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "browser", "downloads"), nil
}

// BrowserDownloads is where files downloaded in workspace ws's Agent browser
// tabs land (one directory per tab below). It does not create it.
func BrowserDownloads(ws string) (string, error) {
	if ws == "" || ws == "." || ws == ".." || len(ws) > 128 || strings.ContainsAny(ws, "/\\\x00\r\n") {
		return "", fmt.Errorf("workspace id 不能用作目录名：%q", ws)
	}
	root, err := BrowserDownloadsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, ws), nil
}

// SessionExports is where 「导出会话」 (FT17-02) writes workspace ws's
// export files for 「下载到 Mac」 to fetch: StateDir()/exports/<ws>. It does
// not create it.
func SessionExports(ws string) (string, error) {
	if ws == "" || ws == "." || ws == ".." || len(ws) > 128 || strings.ContainsAny(ws, "/\\\x00\r\n") {
		return "", fmt.Errorf("workspace id 不能用作目录名：%q", ws)
	}
	root, err := SessionExportsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, ws), nil
}

// SessionExportsRoot holds every workspace's exports directory:
// StateDir()/exports. It does not create it.
func SessionExportsRoot() (string, error) {
	dir, err := StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "exports"), nil
}

// Executable is this binary's path. After an upgrade replaced the file the
// kernel reports "<path> (deleted)"; the path itself names the new binary.
func Executable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	return filepath.Abs(exe)
}

// SocketPathLimit is the usable sun_path length for this platform (including
// the terminating NUL). Linux allows 107 bytes; Darwin and other BSDs 103.
func SocketPathLimit() int {
	if runtime.GOOS == "linux" {
		return 107
	}
	return 103
}

const maxSocketName = 48

// ResolveSocketPath returns the address at which a socket requested at the
// absolute original path is reached. A path that already fits sun_path is
// returned unchanged, so existing short Linux sockets and their manifest
// files stay exactly where they are. Only an oversized full path is addressed
// through a deterministic private alias: /tmp/loom-<uid>-<hash(parent)> is a
// user-owned 0700 symlink to the original parent directory, and the original
// basename is kept. The alias changes addressing only; ptyd manifests and all
// other state stay in the original directory. Pure: it creates nothing.
func ResolveSocketPath(original string) (string, error) {
	return ResolveSocketPathWithHeadroom(original, 0)
}

// ResolveSocketPathWithHeadroom resolves original like ResolveSocketPath while
// reserving headroom bytes below SocketPathLimit() for companion sockets in the
// same directory (for example herdr-core's <stem>.holder.<8hex>.sock).
func ResolveSocketPathWithHeadroom(original string, headroom int) (string, error) {
	if !filepath.IsAbs(original) {
		return "", fmt.Errorf("Unix socket 路径必须是绝对路径：%s", original)
	}
	if headroom < 0 {
		headroom = 0
	}
	limit := SocketPathLimit() - headroom
	if limit <= 0 {
		return "", fmt.Errorf("Unix socket 预留空间过大（%d 字节，上限 %d）", headroom, SocketPathLimit())
	}
	clean := filepath.Clean(original)
	name := filepath.Base(clean)
	if err := validSocketName(name); err != nil {
		return "", err
	}
	if len(clean) <= limit {
		return clean, nil
	}
	reserveName := maxSocketName
	if headroom > 0 {
		reserveName = len(name)
	}
	aliasDir, err := socketAliasDir(filepath.Dir(clean), reserveName, limit)
	if err != nil {
		return "", err
	}
	path := filepath.Join(aliasDir, name)
	if len(path) > limit {
		return "", fmt.Errorf("Unix socket 路径过长（%d 字节，上限 %d）：%s", len(path), limit, path)
	}
	return path, nil
}

// EnsureSocketPath resolves original and ensures the private parent and any
// short alias exist. Concurrent first callers race on atomic symlink creation;
// an existing alias is accepted only if it is a user-owned symlink to exactly
// the original parent. A corrupt/foreign alias is an explicit error.
func EnsureSocketPath(original string) (string, error) {
	return EnsureSocketPathWithHeadroom(original, 0)
}

// EnsureSocketPathWithHeadroom is EnsureSocketPath reserving headroom bytes
// below SocketPathLimit().
func EnsureSocketPathWithHeadroom(original string, headroom int) (string, error) {
	resolved, err := ResolveSocketPathWithHeadroom(original, headroom)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(filepath.Clean(original))
	if err := PrivateDir(parent); err != nil {
		return "", err
	}
	if resolved == filepath.Clean(original) {
		return resolved, nil
	}
	aliasDir := filepath.Dir(resolved)
	for {
		info, err := os.Lstat(aliasDir)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink(parent, aliasDir); err != nil {
				if errors.Is(err, os.ErrExist) {
					continue
				}
				return "", err
			}
			info, err = os.Lstat(aliasDir)
		}
		if err != nil {
			return "", err
		}
		if err := validateSocketAliasInfo(aliasDir, parent, info); err != nil {
			return "", err
		}
		return resolved, nil
	}
}

// ValidateSocketAlias verifies that an existing aliasDir is a symlink owned by
// the current user pointing to exactly filepath.Clean(parent). Pure: creates nothing.
func ValidateSocketAlias(aliasDir, parent string) error {
	info, err := os.Lstat(aliasDir)
	if err != nil {
		return err
	}
	return validateSocketAliasInfo(aliasDir, filepath.Clean(parent), info)
}

func validateSocketAliasInfo(aliasDir, parent string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s 不是安全的 socket 别名（不是符号链接）", aliasDir)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s 属于其他用户", aliasDir)
	}
	dest, err := os.Readlink(aliasDir)
	if err != nil {
		return err
	}
	if filepath.Clean(dest) != parent {
		return fmt.Errorf("%s 指向意外的目录 %s", aliasDir, dest)
	}
	return nil
}

func socketAliasDir(parent string, nameLen, limit int) (string, error) {
	sum := sha256.Sum256([]byte(filepath.Clean(parent)))
	id := hex.EncodeToString(sum[:16])
	name := "loom-" + strconv.Itoa(os.Getuid()) + "-" + id
	for _, base := range []string{os.TempDir(), "/tmp"} {
		if base == "" {
			continue
		}
		candidate := filepath.Join(base, name)
		if len(candidate)+1+nameLen <= limit {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("没有足够短的临时目录可用于 Unix socket（上限 %d）", limit)
}

func validSocketName(name string) error {
	if name == "" || name == "." || name == ".." || len(name) > maxSocketName ||
		strings.ContainsAny(name, "/\\\x00") {
		return fmt.Errorf("非法 Unix socket 名 %q", name)
	}
	return nil
}

// PrivateSocketDir validates the directory containing a socket. A resolved
// long path uses a user-owned symlink to the original private parent; callers
// with a short/original path get the ordinary PrivateDir behavior.
func PrivateSocketDir(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, 0700); err != nil {
			return err
		}
		return PrivateDir(path)
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return PrivateDir(path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("%s 属于其他用户", path)
	}
	target, err := os.Readlink(path)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(target) {
		return fmt.Errorf("%s 指向相对路径 %s", path, target)
	}
	return PrivateDir(target)
}
