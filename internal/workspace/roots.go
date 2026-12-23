package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/discover"
)

// savedRoot prefers the literal saved identity, then its normalized spelling.
// Existing offline members remain selectable without filesystem access.
func savedRoot(roots []Root, path string) (string, bool) {
	if !filepath.IsAbs(path) {
		return "", false
	}
	for _, r := range roots {
		if r.Path == path {
			return r.Path, true
		}
	}
	clean := filepath.Clean(path)
	for _, r := range roots {
		if filepath.Clean(r.Path) == clean {
			return r.Path, true
		}
	}
	return "", false
}

// AddProjectRoot atomically appends one user-selected directory, without
// scanning children or changing any workspace's session identity.
func (s *Store) AddProjectRoot(id, path string) (Project, string, error) {
	p, selected, err := s.AddProjectRoots(id, []string{path})
	if err != nil {
		return Project{}, "", err
	}
	return p, selected[0], nil
}

// AddProjectRoots appends several user-selected directories in one write:
// either every path is valid and the file is replaced once, or nothing is
// written. selected[i] is the saved identity for paths[i] (an existing root
// or alias is reused, like AddProjectRoot). No directory's children are read.
func (s *Store) AddProjectRoots(id string, paths []string) (Project, []string, error) {
	if len(paths) == 0 {
		return Project{}, nil, fmt.Errorf("%w：没有选择目录", ErrInvalid)
	}
	f, unlock, writeErr := s.beginUpdate()
	var p *Project
	switch {
	case writeErr == nil:
		defer unlock()
		for i := range f.Projects {
			if f.Projects[i].ID == id {
				p = &f.Projects[i]
				break
			}
		}
		if p == nil {
			return Project{}, nil, ErrNotFound
		}
	case errors.Is(writeErr, os.ErrPermission), errors.Is(writeErr, unix.EROFS):
		// Re-selecting a saved directory (including an alias) is a read.
		// Only resolve against a private snapshot when we cannot take the lock.
		snapshot, err := s.GetProjectReadOnly(id)
		if err != nil {
			return Project{}, nil, err
		}
		p = &snapshot
	default:
		return Project{}, nil, writeErr
	}
	selected, added, err := p.selectRoots(paths)
	if err != nil {
		return Project{}, nil, err
	}
	if len(added) == 0 {
		return p.withRootMetadata(), selected, nil
	}
	if writeErr != nil {
		return Project{}, nil, writeErr
	}
	unresolved := labelRoots(p.Roots, added)
	if err := s.write(f); err != nil {
		return Project{}, nil, err
	}
	return p.withVerifiedRepos(unresolved), selected, nil
}

func (p *Project) selectRoots(paths []string) ([]string, map[string]discover.Checkout, error) {
	// Resolve the existing roots once: a batch of hundreds must not
	// re-resolve every saved root for every new path.
	byReal := map[string]string{}
	for _, previous := range p.Roots {
		if existing, err := filepath.EvalSymlinks(previous.Path); err == nil {
			if _, ok := byReal[existing]; !ok {
				byReal[existing] = previous.Path
			}
		}
	}
	selected := make([]string, len(paths))
	added := make(map[string]discover.Checkout, len(paths))
	for j, path := range paths {
		if !filepath.IsAbs(path) {
			return nil, nil, fmt.Errorf("%w：目录必须是绝对路径：%s", ErrInvalid, path)
		}
		if saved, ok := savedRoot(p.Roots, path); ok {
			selected[j] = saved
			continue
		}
		root, checkout, err := makeRoot(path)
		if err != nil {
			return nil, nil, fmt.Errorf("%w：%v", ErrInvalid, err)
		}
		if existing, ok := byReal[checkout.Path]; ok {
			selected[j] = existing
			continue
		}
		p.Roots = append(p.Roots, root)
		byReal[checkout.Path] = root.Path
		selected[j] = root.Path
		added[root.Path] = checkout
	}
	return selected, added, nil
}

// ManualRoots validates a full, explicitly selected membership list. Retained
// roots keep their path spelling and remain present while temporarily offline.
// No directory's children are enumerated.
func ManualRoots(paths []string, previous []Root) ([]Root, error) {
	byPath, byReal := map[string]Root{}, map[string]Root{}
	for _, r := range previous {
		byPath[filepath.Clean(r.Path)] = r
		if real, err := filepath.EvalSymlinks(r.Path); err == nil {
			if _, ok := byReal[real]; !ok {
				byReal[real] = r
			}
		}
	}
	roots := make([]Root, 0, len(paths))
	seenReal := map[string]bool{}
	added := make(map[string]discover.Checkout, len(paths))
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("目录必须是绝对路径：%s", p)
		}
		p = filepath.Clean(p)
		if prev, ok := byPath[p]; ok {
			// Historical aliases may each own a context. Keep each existing path.
			roots = append(roots, prev)
			continue
		}
		if len(byReal) != 0 {
			if real, err := filepath.EvalSymlinks(p); err == nil {
				if prev, ok := byReal[real]; ok {
					roots = append(roots, prev)
					continue
				}
			}
		}
		root, checkout, err := makeRoot(p)
		if err != nil {
			return nil, err
		}
		if !seenReal[checkout.Path] {
			roots = append(roots, root)
			seenReal[checkout.Path] = true
			added[p] = checkout
		}
	}
	roots = dedupe(roots)
	labelRoots(roots, added)
	return roots, nil
}

// LabelManualRoots refreshes available Git metadata and distinguishes display
// names. Paths are the context identity; unavailable existing roots stay intact.
func LabelManualRoots(roots []Root) []Root {
	out := dedupe(roots)
	labelRoots(out, nil)
	return out
}

// labelRoots refreshes a private slice. Keep the saved identity of an
// unavailable worktree so a registration edit cannot replace it with a label
// from a different checkout. View callers can handle those indices separately.
func labelRoots(roots []Root, added map[string]discover.Checkout) (unresolved []int) {
	// Only linked checkouts need a second pass: a later selected primary
	// can supply their label when the Git directory lives elsewhere.
	type linkedRoot struct {
		index    int
		checkout discover.Checkout
	}
	var linked []linkedRoot
	primary := make(map[string]string)
	label := func(i int, c discover.Checkout) {
		r := c.Root()
		root := &roots[i]
		root.Name, root.Repo, root.Kind, root.Worktree = r.Name, r.Repo, r.Kind, r.Worktree
	}
	for i, r := range roots {
		c, ok := added[r.Path]
		if !ok {
			c, ok = r.currentCheckout()
		}
		if !ok {
			if r.savedWorktree() {
				unresolved = append(unresolved, i)
			}
			continue
		}
		if c.Common == "" {
			continue
		}
		if c.Linked {
			linked = append(linked, linkedRoot{i, c})
		} else {
			primary[c.Common] = c.Path
			label(i, c)
		}
	}
	for _, l := range linked {
		c := l.checkout
		if p, ok := primary[c.Common]; ok {
			c.Primary = p
		}
		label(l.index, c)
	}
	if len(roots) < 2 {
		return unresolved
	}
	names := make(map[string]string, len(roots))
	for _, r := range roots {
		if path, known := names[r.Name]; known && path != r.Path {
			names[r.Name] = ""
		} else {
			names[r.Name] = r.Path
		}
	}
	for i, r := range roots {
		if names[r.Name] == "" {
			roots[i].Name = r.Path
		}
	}
	return unresolved
}

func (r Root) currentCheckout() (discover.Checkout, bool) {
	real, err := evalSymlinksForLabel(r.Path)
	if err != nil {
		return discover.Checkout{}, false
	}
	c, err := InspectCheckout(real)
	return c, err == nil && (!r.savedWorktree() || r.matchesWorktree(c))
}

// inspect reads a checkout's git metadata (a seam for the cache test).
var inspect = discover.Inspect

// W-03: every Store read labels every saved root, and Inspect costs about ten
// system calls per root (400 roots: 78 ms per read). A root's answer is kept
// while its own .git entry is unchanged: inode, mtime, size and mode of one
// lstat. Creating or removing .git/worktrees moves the .git directory's
// mtime, re-initialising replaces its inode, and a linked worktree's .git
// file is rewritten when it moves; each of those inspects again.
type gitStampVal struct {
	ino    uint64
	mod    int64
	size   int64
	mode   uint32
	exists bool
}

type inspected struct {
	stamp gitStampVal
	admin *worktreeAdminFiles
	c     discover.Checkout
	err   error
}

type worktreeAdminFiles struct {
	paths  [3]string
	stamps [3]fileStatStamp
}

type labelRealEntry struct {
	stamp     gitStampVal
	real      string
	expiresAt int64
}

var (
	inspectMu     sync.RWMutex
	inspectCache  = map[string]inspected{}
	labelRealMu   sync.RWMutex
	labelRealPath = map[string]labelRealEntry{}
)

const (
	maxInspectCache = 10000
	labelRealTTL    = 2 * time.Second
)

func lstatStamp(p string) (gitStampVal, error) {
	var st unix.Stat_t
	err := unix.Lstat(p, &st)
	for err == unix.EINTR {
		err = unix.Lstat(p, &st)
	}
	if err != nil {
		return gitStampVal{}, err
	}
	return gitStampVal{
		ino:    uint64(st.Ino),
		mod:    st.Mtim.Nano(),
		size:   st.Size,
		mode:   uint32(st.Mode),
		exists: true,
	}, nil
}

func gitStamp(dir string) gitStampVal {
	v, err := lstatStamp(filepath.Join(dir, ".git"))
	if err != nil {
		return gitStampVal{}
	}
	return v
}

// evalSymlinksForLabel resolves symlinks for display labeling only (never
// authorization checks), caching the resolved path for a short TTL validated
// against os.Lstat(path) so deletions or leaf repoints take effect immediately.
func evalSymlinksForLabel(path string) (string, error) {
	stamp, err := lstatStamp(path)
	if err != nil {
		labelRealMu.Lock()
		delete(labelRealPath, path)
		labelRealMu.Unlock()
		return "", err
	}
	now := time.Now().UnixNano()
	labelRealMu.RLock()
	hit, ok := labelRealPath[path]
	labelRealMu.RUnlock()
	if ok && hit.stamp == stamp && now <= hit.expiresAt {
		return hit.real, nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		labelRealMu.Lock()
		delete(labelRealPath, path)
		labelRealMu.Unlock()
		return "", err
	}
	labelRealMu.Lock()
	if len(labelRealPath) >= maxInspectCache {
		labelRealPath = map[string]labelRealEntry{}
	}
	labelRealPath[path] = labelRealEntry{
		stamp:     stamp,
		real:      real,
		expiresAt: now + int64(labelRealTTL),
	}
	labelRealMu.Unlock()
	setRootHint(path, real)
	return real, nil
}

// InspectCheckout inspects a canonical checkout path, sharing the metadata
// cache between saved roots and linked worktree refreshes. It grants no access.
func InspectCheckout(real string) (discover.Checkout, error) {
	stamp := gitStamp(real)
	inspectMu.RLock()
	hit, ok := inspectCache[real]
	inspectMu.RUnlock()
	if ok && hit.stamp == stamp && (hit.admin == nil || hit.admin.unchanged()) {
		return hit.c, hit.err
	}
	c, err := inspect(real)
	if c.Indirect {
		return c, err // the stamps below would only cover the old targets
	}
	var admin *worktreeAdminFiles
	if err == nil && c.Linked {
		// Changes to the registration don't rewrite the checkout's .git file.
		// Capture the dependency stamps around the inspection we will cache.
		admin = stampWorktreeAdmin(c.GitDir)
		confirmed, checkErr := inspect(real)
		if checkErr != nil {
			return confirmed, checkErr
		}
		if c != confirmed || !admin.unchanged() {
			return confirmed, nil // metadata changed mid-inspection; return fresh result without caching
		}
	}
	if err != nil && stamp.exists && stamp.mode&unix.S_IFMT == unix.S_IFREG {
		// A gitfile can start working again after its target is repaired.
		return c, err
	}
	inspectMu.Lock()
	if len(inspectCache) >= maxInspectCache {
		inspectCache = map[string]inspected{}
	}
	inspectCache[real] = inspected{stamp: stamp, admin: admin, c: c, err: err}
	inspectMu.Unlock()
	return c, err
}

func stampWorktreeAdmin(dir string) *worktreeAdminFiles {
	admin := &worktreeAdminFiles{}
	for i, file := range [...]string{"HEAD", "commondir", "gitdir"} {
		admin.paths[i] = filepath.Join(dir, file)
		admin.stamps[i], _ = statFileStamp(admin.paths[i])
	}
	return admin
}

func (admin *worktreeAdminFiles) unchanged() bool {
	for i, path := range admin.paths {
		if stamp, err := statFileStamp(path); err != nil || stamp != admin.stamps[i] {
			return false
		}
	}
	return true
}

// SameRepo compares real Git identities instead of possibly ambiguous names.
func SameRepo(a, b string) bool {
	ar, ae := filepath.EvalSymlinks(a)
	br, be := filepath.EvalSymlinks(b)
	if ae != nil || be != nil {
		return false
	}
	ac, ae := discover.Inspect(ar)
	bc, be := discover.Inspect(br)
	return ae == nil && be == nil && ac.Common == bc.Common
}
