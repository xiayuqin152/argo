package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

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
	f, unlock, err := s.beginUpdate()
	if err != nil {
		return Project{}, nil, err
	}
	defer unlock()
	for i := range f.Projects {
		p := &f.Projects[i]
		if p.ID != id {
			continue
		}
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
		added := false
		for j, path := range paths {
			if !filepath.IsAbs(path) {
				return Project{}, nil, fmt.Errorf("%w：目录必须是绝对路径：%s", ErrInvalid, path)
			}
			if saved, ok := savedRoot(p.Roots, path); ok {
				selected[j] = saved
				continue
			}
			path = filepath.Clean(path)
			root, err := MakeRoot(path)
			if err != nil {
				return Project{}, nil, fmt.Errorf("%w：%v", ErrInvalid, err)
			}
			real, err := filepath.EvalSymlinks(path)
			if err != nil {
				return Project{}, nil, fmt.Errorf("%w：%v", ErrInvalid, err)
			}
			if existing, ok := byReal[real]; ok {
				selected[j] = existing
				continue
			}
			p.Roots = append(p.Roots, root)
			byReal[real] = root.Path
			selected[j] = root.Path
			added = true
		}
		if !added {
			return *p, selected, nil
		}
		refreshRootMetadata(p.Roots)
		if err := s.write(f); err != nil {
			return Project{}, nil, err
		}
		return *p, selected, nil
	}
	return Project{}, nil, ErrNotFound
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
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("目录必须是绝对路径：%s", p)
		}
		p = filepath.Clean(p)
		real, resolveErr := filepath.EvalSymlinks(p)
		if prev, ok := byPath[p]; ok {
			// Historical aliases may each own a context. Keep each existing path.
			roots = append(roots, prev)
			if resolveErr == nil {
				seenReal[real] = true
			}
			continue
		}
		if resolveErr == nil {
			if prev, ok := byReal[real]; ok {
				roots = append(roots, prev)
				seenReal[real] = true
				continue
			}
		}
		root, err := MakeRoot(p)
		if err != nil {
			return nil, err
		}
		if !seenReal[real] {
			roots = append(roots, root)
			seenReal[real] = true
		}
	}

	return LabelManualRoots(roots), nil
}

// LabelManualRoots refreshes available Git metadata and distinguishes display
// names. Paths are the context identity; unavailable existing roots stay intact.
func LabelManualRoots(roots []Root) []Root {
	out := dedupe(roots)
	var checkouts []discover.Checkout
	var indexes []int
	for i, r := range out {
		real, err := evalSymlinksForLabel(r.Path)
		if err != nil {
			continue
		}
		if c, err := inspectCached(real); err == nil {
			checkouts = append(checkouts, c)
			indexes = append(indexes, i)
		}
	}
	for j, r := range discover.LabelRoots(checkouts) {
		i := indexes[j]
		out[i] = Root{Path: out[i].Path, Name: r.Name, Repo: r.Repo, Kind: r.Kind, Worktree: r.Worktree}
	}
	counts := map[string]int{}
	for _, r := range out {
		counts[r.Name]++
	}
	for i, r := range out {
		if counts[r.Name] > 1 {
			out[i].Name = r.Path
		}
	}
	return out
}

// refreshRootMetadata applies current checkout metadata to the saved paths.
// Historical aliases keep their own context identities.
func refreshRootMetadata(roots []Root) {
	labeled := LabelManualRoots(roots)
	byPath := make(map[string]int, len(labeled))
	for i, r := range labeled {
		byPath[r.Path] = i
	}
	for i := range roots {
		r := labeled[byPath[roots[i].Path]]
		roots[i].Name = r.Name
		roots[i].Repo = r.Repo
		roots[i].Kind = r.Kind
		roots[i].Worktree = r.Worktree
	}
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
	mode   os.FileMode
	exists bool
}

type inspected struct {
	stamp gitStampVal
	c     discover.Checkout
	err   error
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
	info, err := os.Lstat(p)
	if err != nil {
		return gitStampVal{}, err
	}
	var ino uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		ino = st.Ino
	}
	return gitStampVal{
		ino:    ino,
		mod:    info.ModTime().UnixNano(),
		size:   info.Size(),
		mode:   info.Mode(),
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

func inspectCached(real string) (discover.Checkout, error) {
	stamp := gitStamp(real)
	inspectMu.RLock()
	hit, ok := inspectCache[real]
	inspectMu.RUnlock()
	if ok && hit.stamp == stamp {
		return hit.c, hit.err
	}
	c, err := inspect(real)
	inspectMu.Lock()
	if len(inspectCache) >= maxInspectCache {
		inspectCache = map[string]inspected{}
	}
	inspectCache[real] = inspected{stamp: stamp, c: c, err: err}
	inspectMu.Unlock()
	return c, err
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
