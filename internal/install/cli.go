package install

import (
	"fmt"
	"os"
	"path/filepath"

	"loom/internal/binname"
)

// FollowsLegacy reports whether Link is the loomd link of Argo 1.0.9: the one
// a supervisor of that version rolls back. While such a supervisor runs the
// daemon, that link stays the one an upgrade switches, and the public names
// are aliases of it (EnsureCLI), so a rollback moves all of them together.
func (l Layout) FollowsLegacy() bool { return filepath.Base(l.Link) == binname.Legacy }

// EnsureCLI gives every successful install the public names that follow Link:
// argo-cli, and argo too while Link is still the loomd link (FollowsLegacy).
// It never replaces an unrelated file or link already owned by the user; the
// names Argo made for an older install (argo-cli → loomd, or argo and
// argo-cli the other way round) are moved to follow Link.
func (l Layout) EnsureCLI() error {
	var err error
	l.Link, err = AbsPath(l.Link)
	if err != nil {
		return err
	}
	names := []string{"argo-cli"}
	if l.FollowsLegacy() {
		names = append(names, binname.Name)
	}
	var first error
	for _, name := range names {
		if err := l.ensureAlias(filepath.Join(filepath.Dir(l.Link), name)); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (l Layout) ensureAlias(alias string) error {
	if alias == l.Link {
		return nil
	}
	target := filepath.Base(l.Link)
	err := os.Symlink(target, alias)
	if !os.IsExist(err) {
		return err
	}
	old, readErr := os.Readlink(alias)
	if readErr != nil {
		return fmt.Errorf("%s 已存在，保留原文件", alias)
	}
	if old == target || old == l.Link {
		return nil
	}
	// A custom installation can provide a missing CLI, but it does not
	// own the existing alias of a separate installation in this directory.
	if binname.IsPath(l.Link) && l.madeByArgo(old) {
		return symlinkAtomic(target, alias)
	}
	return fmt.Errorf("%s 已存在，保留原文件", alias)
}

// madeByArgo is whether a symlink target is what an Argo install put there:
// one of the two names of the daemon next to Link (as the bare name or the
// full path), or, for the argo name itself, a binary in the version store.
func (l Layout) madeByArgo(target string) bool {
	dir := filepath.Dir(l.Link)
	for _, name := range []string{binname.Name, binname.Legacy} {
		if target == name || target == filepath.Join(dir, name) {
			return true
		}
	}
	return filepath.IsAbs(target) && l.Manages(target)
}
