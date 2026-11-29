package install

import (
	"os"
	"path/filepath"
	"strings"

	"loom/internal/binname"
)

// StablePath is the path that outlives this process and its version directory.
// A managed version under the default store is removed by a later upgrade's
// pruning; the store's Link always names an installed version, so an Agent's
// hooks, its browser MCP server and status line, and a queued task's runner
// must call back through it. Anywhere else (a development build, an install
// with a custom layout) the executable itself is the only stable name, so it is
// returned unchanged.
//
// The Link may point at a newer or older version than the caller. The
// subcommands reached through it (hook, browser mcp, statusline, _agent) keep
// the same stdin/stdout contract and on-disk formats across versions; a
// mismatch only means the older side may know fewer events or tools.
func StablePath(exe string) string {
	l, err := DefaultLayout()
	if err != nil {
		return exe
	}
	if exe == l.LegacyLink() {
		// A record written before the rename (a queued task's executable)
		// names the loomd link, which is gone once nothing needs it.
		if info, err := os.Stat(l.Link); err == nil && !info.IsDir() {
			return l.Link
		}
		return exe
	}
	if !l.Manages(exe) {
		return exe
	}
	if info, err := os.Stat(l.Link); err != nil || info.IsDir() {
		return exe // a broken link is no better than the versioned path
	}
	return l.Link
}

// Manages reports whether exe is the binary of a version directory in this
// store, under either name. A live process can have had its version directory unlinked under it,
// so the path of an already-deleted file still names a managed version
// (paths.Executable drops the kernel's "(deleted)" suffix for this reason).
func (l Layout) Manages(exe string) bool {
	if l.versionDir(exe) != "" {
		return true
	}
	base, err := filepath.EvalSymlinks(l.Base)
	if err != nil {
		if base, err = filepath.Abs(l.Base); err != nil {
			return false
		}
	}
	clean, err := filepath.Abs(strings.TrimSuffix(exe, " (deleted)"))
	if err != nil || !binname.IsPath(clean) {
		return false
	}
	return filepath.Dir(filepath.Dir(clean)) == base
}
