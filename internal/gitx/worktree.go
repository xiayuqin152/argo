package gitx

import (
	"os"
	"path/filepath"
	"strings"
)

// Which work tree a path is in, without running git: the drawer asks this
// for every changed file and every run on each refresh (FT84-01, FT87-01).

// Dirs resolves the git directory of the work tree at root and its common
// directory (linked worktrees share refs and packed-refs through
// "commondir"), by stat and reads only.
func Dirs(root string) (gitDir, commonDir string, ok bool) {
	p := filepath.Join(root, ".git")
	info, err := os.Stat(p)
	if err != nil {
		return "", "", false
	}
	dir := p
	if !info.IsDir() {
		raw, err := os.ReadFile(p)
		if err != nil {
			return "", "", false
		}
		target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
		if !ok {
			return "", "", false
		}
		target = strings.TrimSpace(target)
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		dir = filepath.Clean(target)
	}
	common := dir
	if raw, err := os.ReadFile(filepath.Join(dir, "commondir")); err == nil {
		c := strings.TrimSpace(string(raw))
		if !filepath.IsAbs(c) {
			c = filepath.Join(dir, c)
		}
		common = filepath.Clean(c)
	}
	return dir, common, true
}

// WorkTreeOf is the work tree root containing the resolved path p (RealPath) ("" when none):
// the nearest ancestor whose .git is a git directory (or a gitdir: file
// pointing at one), the same discovery git does. A stray empty .git (seen as
// /tmp/.git on the dev host) is not one: git walks past it, and so does this.
func WorkTreeOf(p string) string {
	for dir := p; ; {
		if gitDir, common, ok := Dirs(dir); ok && IsGitDir(gitDir, common) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// IsGitDir is git's own test (setup.c is_git_directory): a HEAD file and the
// objects and refs directories, the last two shared through commondir.
func IsGitDir(gitDir, common string) bool {
	if info, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil || info.IsDir() {
		return false
	}
	for _, d := range []string{"objects", "refs"} {
		if info, err := os.Stat(filepath.Join(common, d)); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

// RealPath resolves symlinks of p's longest existing ancestor (a deleted or
// not yet written file keeps its own name), so /tmp on macOS and a
// symlinked checkout compare with git's resolved top level.
func RealPath(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for dir := p; ; {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}
