package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/discover"
	"loom/internal/gitx"
)

func (r Root) savedWorktree() bool {
	return r.Kind == discover.KindWorktree && filepath.IsAbs(r.Repo)
}

func (r Root) asFolder() Root {
	return Root{Path: r.Path, Name: filepath.Base(r.Path), Kind: KindFolder}
}

func (r Root) missing() bool {
	_, err := os.Lstat(r.Path)
	return errors.Is(err, os.ErrNotExist)
}

// Resolve aliases of the parent without following a replacement at the leaf.
func (r Root) registrationPath() string {
	return filepath.Join(gitx.RealPath(filepath.Dir(r.Path)), filepath.Base(r.Path))
}

func (r Root) matchesWorktree(c discover.Checkout) bool {
	admins := filepath.Dir(c.GitDir)
	if !c.Linked || r.Worktree != filepath.Base(c.Path) || filepath.Base(admins) != "worktrees" || filepath.Dir(admins) != c.Common {
		return false
	}
	// LabelRoots can use an explicitly selected primary for a separate
	// Git directory, where the worktree alone only knows the common dir.
	if r.Repo != c.Primary && (c.Primary != c.Common || !SameRepo(r.Repo, c.Path)) {
		return false
	}
	// A selected symlink alias is legitimate, but a new symlink can also
	// hide a separate Git registration at the original path.
	if r.Path != c.Path && r.Worktree == filepath.Base(r.Path) {
		original := r.registrationPath()
		return original == c.Path || (worktreeAdmins{}).admin(r.Repo, original) == ""
	}
	return true
}

// Missing worktrees retain their task context. A different checkout now
// occupying a saved directory must not inherit it. Only edit view copies.
func (p Project) checkRoots(readOnly bool) []int {
	var unresolved []int
	if readOnly {
		// Previews keep saved labels but still need to verify task identity.
		for i, r := range p.Roots {
			if !r.savedWorktree() {
				continue
			}
			if _, ok := r.currentCheckout(); !ok {
				unresolved = append(unresolved, i)
			}
		}
	} else {
		unresolved = labelRoots(p.Roots, nil)
	}
	for _, i := range unresolved {
		r := p.Roots[i]
		if !r.missing() {
			p.Roots[i] = r.asFolder()
		}
	}
	return unresolved
}

// worktreeAdmins indexes each repository once per view. Recheck on the
// next read: prune or a checkout replacement can revoke this relationship.
type worktreeAdmins map[string]*worktreeIndex

type worktreeIndex struct {
	remaining []os.DirEntry
	byPath    map[string]string
}

func (admins worktreeAdmins) registeredMissing(r Root) bool {
	if !r.savedWorktree() || !filepath.IsAbs(r.Path) || r.Worktree != filepath.Base(r.Path) {
		return false
	}
	admin := admins.admin(r.Repo, r.registrationPath())
	if admin == "" {
		return false
	}
	raw, ok := gitx.ReadGitFile(filepath.Join(admin, "commondir"))
	common, _, parsed := gitx.ParseGitPath(admin, raw, "")
	return ok && parsed && common == filepath.Join(r.Repo, ".git") && gitx.HasValidHead(admin)
}

func (admins worktreeAdmins) admin(repo, checkout string) string {
	common := filepath.Join(repo, ".git")
	index, ok := admins[common]
	if !ok {
		index = readWorktreeAdmins(repo)
		admins[common] = index
	}
	if index == nil {
		return ""
	}
	// Administrative IDs can differ from checkout basenames. Stop at the
	// first exact backlink; a later query can resume from the next entry.
	want := filepath.Join(checkout, ".git")
	for index.byPath[want] == "" && len(index.remaining) > 0 {
		entry := index.remaining[0]
		index.remaining = index.remaining[1:]
		if entry.IsDir() {
			admin := filepath.Join(common, "worktrees", entry.Name())
			if path := adminBacklink(admin); path != "" {
				index.byPath[path] = admin
			}
		}
	}
	return index.byPath[want]
}

// A linked root's Repo is a physical primary path. Never follow a replacement
// checkout or a redirected worktrees directory into another common dir.
func readWorktreeAdmins(repo string) *worktreeIndex {
	_, gitDir, common, err := gitx.InspectGitRoot(repo)
	if err != nil || gitDir != common || common != filepath.Join(repo, ".git") {
		return nil
	}
	dir := filepath.Join(common, "worktrees")
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	return &worktreeIndex{remaining: entries, byPath: map[string]string{}}
}

func adminBacklink(admin string) string {
	raw, ok := gitx.ReadGitFile(filepath.Join(admin, "gitdir"))
	if !ok {
		return ""
	}
	path := strings.TrimRight(string(raw), "\r\n")
	if path == "" || strings.ContainsAny(path, "\r\n\x00") {
		return ""
	}
	if !filepath.IsAbs(path) {
		// Git writes relative registrations from the physical admin directory.
		// Accept that spelling even when the endpoint is missing, without
		// collapsing a symlink followed by an embedded "..".
		absolute := filepath.Join(admin, path)
		if relative, err := filepath.Rel(admin, absolute); err == nil && path == relative {
			return absolute
		}
		return ""
	}
	if filepath.Clean(path) != path {
		return ""
	}
	return path
}

// viewRoots supplements the linked cache when the checkout that supplied its
// common directory has disappeared before startup. The primary is view-only.
func (p Project) viewRoots(linked LinkedFunc, unresolved []int) []Root {
	if linked == nil {
		if p.Roots == nil {
			return []Root{}
		}
		return p.Roots
	}
	p.Roots = p.Roots[:len(p.Roots):len(p.Roots)]
	roots := linked(p)
	if len(unresolved) == 0 {
		return roots
	}
	admins := worktreeAdmins{}
	primaries := make(map[string]string, len(unresolved))
	for _, i := range unresolved {
		r := p.Roots[i]
		primary := ""
		if admins.registeredMissing(r) {
			primary = r.Repo
		}
		primaries[r.Path] = primary
	}
	// The linked cache can still hold rows from before a move or prune.
	checked := make([]Root, 0, len(roots)+len(unresolved))
	have := make(map[string]bool, len(roots)+len(unresolved))
	for _, r := range roots {
		if primary, affected := primaries[r.Linked]; affected {
			if primary == "" || r.Repo != primary {
				continue
			}
			if r.Kind == discover.KindMain {
				if r.Path != primary {
					continue
				}
			} else if !r.savedWorktree() {
				continue
			} else if _, ok := r.currentCheckout(); !ok {
				continue
			}
		}
		checked = append(checked, r)
		have[r.Path] = true
		if r.Kind == discover.KindMain || r.Kind == discover.KindRepo {
			have[r.Repo] = true
		}
	}
	for _, i := range unresolved {
		source := p.Roots[i].Path
		primary := primaries[source]
		if primary == "" || have[primary] {
			continue
		}
		label := (discover.Checkout{Path: primary, Primary: primary, HasWorktrees: true}).Root()
		checked = append(checked, Root{Path: primary, Name: label.Name, Kind: label.Kind, Repo: primary, Linked: source})
		have[primary] = true
	}
	return checked
}
