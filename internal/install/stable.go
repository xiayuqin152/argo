package install

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/binname"
)

// StablePath is the path that outlives this process and its version directory.
// A later upgrade can prune a managed version. An Agent's hooks, its browser
// MCP server and status line, and a queued task's runner call back through the
// default install link or the Mac local runtime's private install link. Other
// executables, including development builds, keep their original paths.
//
// The Link may point at a newer or older version than the caller. The
// subcommands reached through it (hook, browser mcp, statusline, _agent) keep
// the same stdin/stdout contract and on-disk formats across versions; a
// mismatch only means the older side may know fewer events or tools.
func StablePath(exe string) string {
	path, err := ResolveRecordedPath(exe)
	if err != nil {
		// A running build can still use its own executable.
		return exe
	}
	return path
}

// ResolveRecordedPath resolves a saved executable for later execution. Unlike
// a running build, a queued task cannot trust a saved link after an upgrade.
func ResolveRecordedPath(exe string) (string, error) {
	l, err := DefaultLayout()
	if err != nil {
		return "", err
	}
	private := l.macRuntimeLink()
	// Pre-rename records may name loomd. Older private records sometimes
	// named the public argo link, even though its target belonged to the CLI.
	savedLink := exe == l.Link || exe == l.LegacyLink() || (private != "" && exe == private)
	if !savedLink && !l.Manages(exe) {
		return exe, nil
	}
	if private != "" {
		// Public installs can use sibling XDG roots, too. If neither link
		// works, the original version may still be in the same store.
		for _, path := range []string{private, l.Link, exe} {
			if l.usableManagedBinary(path) {
				return path, nil
			}
		}
		// With no version store, a plain executable at a conventional
		// install path is just an unmanaged build.
		if _, err := os.Stat(l.Base); os.IsNotExist(err) && savedLink {
			if info, err := os.Lstat(exe); err == nil && info.Mode().IsRegular() {
				return exe, nil
			}
		}
		return "", fmt.Errorf("无法在版本目录 %s 中验证任务执行文件 %s", l.Base, exe)
	}
	if info, err := os.Stat(l.Link); err != nil || info.IsDir() {
		return exe, nil
	}
	return l.Link, nil
}

// LocalRuntimePaths supplies sibling data and state roots and installs through
// bin/argo in the same runtime directory. The XDG roots survive in detached
// task processes, including when resolving an already-pruned executable.
func (l Layout) macRuntimeLink() string {
	data := filepath.Dir(filepath.Dir(l.Base)) // XDG_DATA_HOME, above loom/bin
	root := filepath.Dir(data)
	if filepath.Base(data) != "data" || filepath.Clean(os.Getenv("XDG_STATE_HOME")) != filepath.Join(root, "state") {
		return ""
	}
	return filepath.Join(root, "bin", binname.Name)
}

func (l Layout) usableManagedBinary(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 && l.versionDir(path) != ""
}

// Manages reports whether exe is the binary of a version directory in this
// store, under either name. A live process can have had its version directory unlinked under it,
// so the path of an already-deleted file still names a managed version
// (paths.Executable drops the kernel's "(deleted)" suffix for this reason).
func (l Layout) Manages(exe string) bool {
	if l.versionDir(exe) != "" {
		return true
	}
	clean, err := filepath.Abs(strings.TrimSuffix(exe, " (deleted)"))
	if err != nil || !binname.IsPath(clean) {
		return false
	}
	return l.inStore(filepath.Dir(filepath.Dir(clean)))
}
