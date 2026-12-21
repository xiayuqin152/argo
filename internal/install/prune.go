package install

import (
	"crypto/sha256"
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

// Only the public install and LocalRuntimePaths' dedicated Mac install can
// prune. The latter owns its exact data and bin paths, not a redirected store.
func (l Layout) pruningContext(def Layout) (base string, mac bool, err error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", false, err
	}
	macRoot := filepath.Join("Library", "Application Support", "Argo", "runtime")
	mac = l.Link == filepath.Join(home, macRoot, "bin", binname.Name) &&
		def.Base == filepath.Join(home, macRoot, "data", "loom", "bin")
	if !mac && l.Link != def.Link && l.Link != def.LegacyLink() {
		return "", false, errors.New("custom Link cannot establish ownership of the shared version store")
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", false, err
	}
	base, err = filepath.EvalSymlinks(l.Base)
	if err != nil {
		return "", false, err
	}
	expected, err := filepath.EvalSymlinks(def.Base)
	if err != nil {
		return "", false, fmt.Errorf("Base is outside the current HOME/XDG context: %w", err)
	}
	linkParent, err := filepath.EvalSymlinks(filepath.Dir(l.Link))
	if err != nil {
		return "", false, err
	}
	if base != expected || !within(home, base) || !within(home, linkParent) {
		return "", false, errors.New("Base and Link do not share the current HOME/XDG context")
	}
	if mac && (base != filepath.Join(home, macRoot, "data", "loom", "bin") || linkParent != filepath.Join(home, macRoot, "bin")) {
		return "", false, errors.New("Mac runtime store or link directory is redirected")
	}
	return base, mac, nil
}

// A version created by Link has .rollback-<link hash> -> ../<previous>
// (or "." for no predecessor). Another link reusing the same directory adds
// a .shared reference instead. Read the references as text, never as paths
// to follow: neither discovery of custom links nor a scan outside Base is needed.
func (l Layout) rollbackName() string {
	return fmt.Sprintf(".rollback-%x", sha256.Sum256([]byte(l.Link)))
}

// publish records the installation before exposing a link to the new binary.
// A previously unrecorded directory, or one owned by another link, can have
// other clients. Reusing its bytes does not make this link its sole owner.
func (l Layout) publish(target, previous string, created bool) error {
	dir := l.versionDir(target)
	if dir == "" {
		return symlinkAtomic(target, l.Link)
	}
	name := l.rollbackName()
	ref := filepath.Join(dir, name)
	old, err := os.Readlink(ref)
	if !created && os.IsNotExist(err) {
		ref = filepath.Join(dir, ".shared"+name)
		old, err = os.Readlink(ref)
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	next := "."
	if previous != "" && previous != dir {
		next = filepath.Join("..", filepath.Base(previous))
	}
	if old != "" {
		if previous == dir || old == next {
			return symlinkAtomic(target, l.Link)
		}
		// A reinstall must not replace the rollback of a live upgrade.
		release, running, err := protectVersion(dir)
		if err != nil {
			return err
		}
		if running {
			return symlinkAtomic(target, l.Link)
		}
		release()
		if err := symlinkAtomic(next, ref); err != nil {
			return err
		}
	} else if err := os.Symlink(next, ref); err != nil {
		return err
	}
	if err := symlinkAtomic(target, l.Link); err != nil {
		if old != "" {
			return errors.Join(err, symlinkAtomic(old, ref))
		}
		return errors.Join(err, os.Remove(ref))
	}
	return nil
}

// prune is only called while Install holds the store lock. previous is captured
// BEFORE switching the link; the new link alone cannot authorise deletion.
func (l Layout) prune(previous, current string, keep ...string) error {
	if previous == "" {
		return errors.New("previous Link did not point to an existing version in Base")
	}
	def, err := DefaultLayout()
	if err != nil {
		return err
	}
	base, mac, err := l.pruningContext(def)
	if err != nil {
		return err
	}
	current = filepath.Join(base, filepath.Base(current))
	protected := map[string]bool{previous: true, current: true}
	for _, exe := range keep {
		protected[l.versionDir(exe)] = true
	}
	// These known names may predate the store's per-link references.
	links := []string{def.Link, def.LegacyLink(), def.macRuntimeLink(), filepath.Join(filepath.Dir(l.Link), "argo-cli")}
	if mac {
		links = append(links, l.LegacyLink())
	}
	for _, link := range links {
		if link != "" && link != l.Link {
			protected[l.versionDir(link)] = true
		}
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return err
	}
	// The supervisor consumes upgrade.json at handover. A running upgrade
	// can still need its predecessor, even after a different link switch.
	ref := l.rollbackName()
	candidates := make(map[string][]os.DirEntry)
	rollback := make(map[string]string)
	for _, entry := range entries {
		name := entry.Name()
		i := strings.LastIndexByte(name, '-')
		if !entry.IsDir() || i <= 0 || len(name[i+1:]) != 8 {
			continue
		}
		dir := filepath.Join(base, name)
		files, old, err := managedVersion(dir, ref, mac)
		if err != nil {
			return err
		}
		if old != "" {
			rollback[dir] = old
		}
		if len(files) != 0 && !protected[dir] {
			candidates[dir] = files
		}
	}
	// On reinstall both link targets are current. Its recorded predecessor
	// is still needed for rollback, even when nothing is running.
	if previous == current {
		delete(candidates, rollback[current])
	}
	for dir, old := range rollback {
		if _, ok := candidates[old]; !ok {
			continue
		}
		release, inUse, err := protectVersion(dir)
		if err != nil {
			return err
		}
		if inUse {
			delete(candidates, old)
			delete(candidates, dir)
		} else {
			release()
		}
	}
	for dir, files := range candidates {
		if err := removeVersion(dir, files); err != nil {
			return err
		}
	}
	return nil
}

// Return only files this link owns exclusively. A shared or modified version
// can still be running and require its rollback target, so keep that separately.
func managedVersion(dir, ref string, dedicated bool) (files []os.DirEntry, previous string, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, "", err
	}
	owned, clean, binary := dedicated, true, false
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case name == ref || name == ".shared"+ref:
			old, err := os.Readlink(filepath.Join(dir, name))
			if err != nil {
				return nil, "", err
			}
			if old != "." {
				previous = filepath.Join(filepath.Dir(dir), filepath.Base(old))
			}
			owned = owned || name == ref
		case binname.Is(name) && entry.Type().IsRegular():
			binary = true
		default:
			clean = false
		}
	}
	if !binary {
		return nil, "", nil
	}
	if owned && clean {
		files = entries
	}
	return files, previous, nil
}

// Hash only the executables eligible for removal. A migrated directory can
// contain both argo and loomd. Verify both before unlinking either one.
func removeVersion(dir string, files []os.DirEntry) error {
	name := filepath.Base(dir)
	version := name[:strings.LastIndexByte(name, '-')]
	for _, file := range files {
		if !binname.Is(file.Name()) {
			continue
		}
		sha, err := FileSHA(filepath.Join(dir, file.Name()))
		if err != nil {
			return err
		}
		if expected, err := DirName(version, sha); err != nil || expected != name {
			return nil
		}
	}
	release, inUse, err := protectVersion(dir)
	if err != nil {
		return fmt.Errorf("cannot establish whether %s is unused: %w", dir, err)
	}
	if inUse {
		return nil
	}
	defer release()
	for _, file := range files {
		if err := os.Remove(filepath.Join(dir, file.Name())); err != nil {
			return err
		}
	}
	return os.Remove(dir)
}
