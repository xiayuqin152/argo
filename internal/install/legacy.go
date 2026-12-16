package install

import (
	"fmt"
	"os"
	"path/filepath"

	"loom/internal/binname"
)

// Argo 1.0.9 installed the daemon as ~/.local/bin/loomd. An upgrade moves the
// installation to the argo name (Install switches the new link), and what the
// old name left behind is handled here: the link, once nothing started under
// it still calls back through it.

// LegacyLink is where the loomd link of an older Argo sits: next to Link.
// "" when Link is not named like the daemon (a custom --link), which has no
// older name.
func (l Layout) LegacyLink() string {
	if filepath.Base(l.Link) != binname.Name {
		return ""
	}
	return filepath.Join(filepath.Dir(l.Link), binname.Legacy)
}

// DirectAlias checks the next link, not the final image. Separate entries
// pointing into the same version directory can be switched independently.
func DirectAlias(alias, link string) bool {
	target, err := os.Readlink(alias)
	if err != nil {
		return false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(alias), target)
	}
	return SameLink(target, link)
}

// legacyTarget is the absolute target of the legacy link when that link is
// one Argo installed: a symlink to a binary directly inside a directory of
// the version store. A plain file, a link anywhere else and a link that does
// not name a daemon binary belong to the user. The target is compared as text
// so a link whose version was already pruned still counts as ours.
func (l Layout) legacyTarget() (string, bool) {
	link := l.LegacyLink()
	if link == "" {
		return "", false
	}
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		return "", false
	}
	target, err := os.Readlink(link)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	target = filepath.Clean(target)
	if !binname.IsPath(target) {
		return "", false
	}
	if within := l.inStore(filepath.Dir(filepath.Dir(target))); within {
		return target, true
	}
	return "", false
}

// inStore reports whether root is Base, compared as written and with symlinks
// resolved (the data directory is often reached through one).
func (l Layout) inStore(root string) bool {
	names := func(p string) []string {
		out := []string{filepath.Clean(p)}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			out = append(out, r)
		}
		return out
	}
	for _, a := range names(l.Base) {
		for _, b := range names(root) {
			if a == b {
				return true
			}
		}
	}
	return false
}

// legacyVersionDir is the version directory the legacy link points into, ""
// when it is not ours or its target is gone.
func (l Layout) legacyVersionDir() string {
	target, ok := l.legacyTarget()
	if !ok {
		return ""
	}
	return l.versionDir(target)
}

// Legacy is what RetireLegacy found and did.
type Legacy int

const (
	// LegacyNone: there was no loomd link.
	LegacyNone Legacy = iota
	// LegacyRemoved: it was ours and nothing needed it any more.
	LegacyRemoved
	// LegacyKept: it is ours and something started before the rename still
	// calls through it, so it now points at the current binary until that
	// is gone (the next RetireLegacy removes it).
	LegacyKept
	// LegacyForeign: it is not a link Argo installed (a copied binary, a
	// link into someone else's tree); it is left as it is.
	LegacyForeign
)

// RetireLegacy takes the loomd link of an older Argo out of the way. inUse
// says whether a process started before the rename still calls back through
// the link (a running Agent's hooks, MCP servers and status line were written
// with that path and cannot be changed); then the link stays but points at the
// binary Link names, so those calls keep reaching the new version. Nothing
// but a symlink into the version store is ever touched.
func (l Layout) RetireLegacy(inUse func() bool) (Legacy, error) {
	link := l.LegacyLink()
	if link == "" {
		return LegacyNone, nil
	}
	if _, err := os.Lstat(link); os.IsNotExist(err) {
		return LegacyNone, nil
	}
	if _, ok := l.legacyTarget(); !ok {
		return LegacyForeign, nil
	}
	// argo may still be an alias of the loomd link (FollowsLegacy): removing
	// the link would take argo with it.
	if DirectAlias(l.Link, link) {
		return LegacyKept, fmt.Errorf("%s 还是 %s 的别名，不能先删它", l.Link, link)
	}
	if inUse != nil && inUse() {
		current, err := os.Readlink(l.Link)
		if err != nil {
			return LegacyKept, err
		}
		if !filepath.IsAbs(current) {
			current = filepath.Join(filepath.Dir(l.Link), current)
		}
		if old, _ := os.Readlink(link); old != current {
			if err := symlinkAtomic(current, link); err != nil {
				return LegacyKept, err
			}
		}
		return LegacyKept, nil
	}
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return LegacyKept, err
	}
	return LegacyRemoved, nil
}
