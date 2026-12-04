package usagestats

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"loom/internal/gitx"
)

// repoInfo is one transcript cwd resolved without running git: the work tree
// that contains it and the primary repository a linked worktree belongs to.
type repoInfo struct {
	cwd      string // RealPath the identity was resolved from
	worktree string
	repo     string
	ok       bool
}

// repoCache remembers the git identity of each cwd. The usage page asks for
// every bucket on each read, and most buckets share a handful of cwds; the
// cache keeps the ancestor walk to the work-tree root from running again. A
// cached entry is re-validated against the full gitdir/commondir identity
// chain, so retargeting a worktree (even without changing .git's mtime) or
// losing its administrative directory re-resolves on the next read.
type repoCache struct {
	mu      sync.Mutex
	entries map[string]repoEntry
}

type repoEntry struct {
	worktree string
	repo     string
	gitPath  string
	gitMod   time.Time
	gitDir   string // directory the worktree's .git resolves to
	common   string // resolved commondir (equals gitDir for a plain checkout)
}

// repoOf resolves cwd to its work tree and primary repository. ok is false
// for a missing cwd (a cleaned worktree) and for a directory outside every
// git checkout: the caller then falls back to the path rule.
func (c *repoCache) repoOf(cwd string) repoInfo {
	if cwd == "" {
		return repoInfo{}
	}
	cwd = filepath.Clean(cwd)
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		// A cleaned worktree keeps the explicit missing-cwd fallback; never
		// guess its identity from a symlink that no longer resolves.
		return repoInfo{}
	}
	// Normalise through the real path before lookup and WorkTreeOf: a symlink
	// to the repository root or one of its subdirectories must share the main
	// checkout's identity, and retargeting the link to another repository then
	// lands on a different key and is re-resolved.
	key := gitx.RealPath(cwd)
	c.mu.Lock()
	entry, found := c.entries[key]
	c.mu.Unlock()
	if found && c.entryValid(entry) {
		return repoInfo{cwd: key, worktree: entry.worktree, repo: entry.repo, ok: true}
	}
	info, fresh, ok := resolveRepo(key)
	if !ok {
		return repoInfo{}
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]repoEntry{}
	}
	if len(c.entries) >= 4096 {
		clear(c.entries)
	}
	c.entries[key] = fresh
	c.mu.Unlock()
	return info
}

// entryValid re-checks the whole identity the cached answer depends on. The
// .git mtime is a cheap first cut, but mtime alone cannot see a commondir
// rewritten in place or a gitdir target that was deleted: re-resolve through
// gitx and compare the gitdir/common paths, then confirm the target is still a
// real git directory.
func (c *repoCache) entryValid(e repoEntry) bool {
	if gi, err := os.Stat(e.gitPath); err != nil || !gi.ModTime().Equal(e.gitMod) {
		return false
	}
	gitDir, common, ok := gitx.Dirs(e.worktree)
	if !ok || gitDir != e.gitDir || common != e.common {
		return false
	}
	return gitx.IsGitDir(gitDir, common)
}

// resolveRepo finds the nearest work tree of cwd and, for a linked worktree,
// reads gitdir → commondir to name the main repository. The returned entry
// records every path in that identity chain for cache validation.
func resolveRepo(cwd string) (repoInfo, repoEntry, bool) {
	if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
		return repoInfo{}, repoEntry{}, false
	}
	worktree := gitx.WorkTreeOf(cwd)
	if worktree == "" {
		return repoInfo{}, repoEntry{}, false
	}
	gitPath := filepath.Join(worktree, ".git")
	gitInfo, err := os.Stat(gitPath)
	if err != nil {
		return repoInfo{}, repoEntry{}, false
	}
	gitDir, common, ok := gitx.Dirs(worktree)
	if !ok {
		return repoInfo{}, repoEntry{}, false
	}
	if !gitx.IsGitDir(gitDir, common) {
		return repoInfo{}, repoEntry{}, false
	}
	repo := worktree
	if common != "" && filepath.Base(common) == ".git" {
		repo = filepath.Dir(common)
	} else if common != "" {
		repo = common
	}
	entry := repoEntry{
		worktree: worktree, repo: repo,
		gitPath: gitPath, gitMod: gitInfo.ModTime(),
		gitDir: gitDir, common: common,
	}
	return repoInfo{cwd: cwd, worktree: worktree, repo: repo, ok: true}, entry, true
}

// repoName is the row label. The workspace's checkout layout names a
// repository's main worktree "main" below repos/<name>/; showing "main" would
// hide which repository the row is about, so the directory above it is used.
func repoName(repo string) string {
	base := filepath.Base(repo)
	// Only the established checkout layout repos/<name>/main relabels the row:
	// main's parent is <name> and its grandparent is "repos". An ordinary
	// "/work/main" (or a bare "repos/main" with no name) keeps the basename.
	if base == "main" {
		nameDir := filepath.Dir(repo)
		if filepath.Base(filepath.Dir(nameDir)) == "repos" {
			if name := filepath.Base(nameDir); name != "" && name != string(filepath.Separator) && name != "." {
				return name
			}
		}
	}
	return base
}

// worktreeName labels one worktree of a repository: relative to the
// repository's directory (main, worktrees/feat-x) when it lives there, else
// the same ~/… or absolute form the page uses for directories.
func (t topLevel) worktreeName(repo, worktree string) string {
	parent := filepath.Dir(repo)
	if rel, err := filepath.Rel(parent, worktree); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return filepath.ToSlash(rel)
	}
	return t.short(worktree)
}
