package install

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/binname"
)

// versionDir recognises an existing binary directly inside this version store.
// Resolve aliases and relative links before comparing; a broken link supplies
// no evidence that this installer owns the store's previous installation.
func (l Layout) versionDir(binary string) string {
	base, err := filepath.EvalSymlinks(l.Base)
	if err != nil {
		return ""
	}
	bin, err := filepath.EvalSymlinks(binary)
	if err != nil || !binname.IsPath(bin) || filepath.Dir(filepath.Dir(bin)) != base {
		return ""
	}
	return filepath.Dir(bin)
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// pruningContext refuses to infer ownership from a custom --link. In
// particular `make install INSTALL_DIR=/tmp/...` must never prune HOME's store.
// External XDG stores can still be installed to, but automatic deletion there
// requires an ownership policy beyond the HOME context we can establish here.
func (l Layout) pruningContext() error {
	def, err := DefaultLayout()
	if err != nil {
		return err
	}
	if l.Link != def.Link && l.Link != def.LegacyLink() {
		return errors.New("custom Link cannot establish ownership of the shared version store")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	base, err := filepath.EvalSymlinks(l.Base)
	if err != nil {
		return err
	}
	expected, err := filepath.EvalSymlinks(def.Base)
	if err != nil {
		return fmt.Errorf("Base is outside the current HOME/XDG context: %w", err)
	}
	linkParent, err := filepath.EvalSymlinks(filepath.Dir(l.Link))
	if err != nil {
		return err
	}
	if base != expected || !within(home, base) || !within(home, linkParent) {
		return errors.New("Base and Link do not share the current HOME/XDG context")
	}
	return nil
}

// prune is only called while Install holds the store lock. previous is captured
// BEFORE switching the link; the new link alone cannot authorise deletion.
func (l Layout) prune(previous string, keep ...string) error {
	if err := l.pruningContext(); err != nil {
		return err
	}
	if previous == "" {
		return errors.New("previous Link did not point to an existing version in Base")
	}
	protected := map[string]bool{previous: true}
	for _, dir := range keep {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			protected[resolved] = true
		} else {
			return err
		}
	}
	base, err := filepath.EvalSymlinks(l.Base)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		dir := filepath.Join(base, entry.Name())
		if !entry.IsDir() || protected[dir] || !managedVersion(dir) {
			continue
		}
		release, inUse, err := protectVersion(dir)
		if err != nil {
			return fmt.Errorf("cannot establish whether %s is unused: %w", dir, err)
		}
		if inUse {
			continue
		}
		err = os.RemoveAll(dir)
		release()
		if err != nil {
			return err
		}
	}
	return nil
}

// Unknown directories and symlinks are user data. Only the version/hash layout
// and a matching regular binary provide evidence that Install made a directory.
func managedVersion(dir string) bool {
	name := filepath.Base(dir)
	i := strings.LastIndexByte(name, '-')
	if i <= 0 || len(name[i+1:]) != 8 {
		return false
	}
	bin := versionBinary(dir)
	if bin == "" {
		return false
	}
	sha, err := FileSHA(bin)
	if err != nil {
		return false
	}
	expected, err := DirName(name[:i], sha)
	return err == nil && expected == name
}

// versionBinary is the regular binary file inside a version directory, under
// the current name or the one Argo 1.0.9 used; "" when there is none.
func versionBinary(dir string) string {
	for _, name := range []string{binname.Name, binname.Legacy} {
		bin := filepath.Join(dir, name)
		if info, err := os.Lstat(bin); err == nil && info.Mode().IsRegular() {
			return bin
		}
	}
	return ""
}
