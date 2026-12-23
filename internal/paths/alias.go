package paths

import "path/filepath"

// Canonical returns an absolute, cleaned path with symlinks resolved. When
// path does not exist, its nearest existing ancestor is resolved and the
// missing suffix is joined back. An empty path stays empty.
func Canonical(path string) string {
	real, _ := CanonicalWithStatus(path)
	return real
}

// CanonicalWithStatus also reports whether the entire path resolved. A
// missing suffix may hide a symlink even when the spelling hasn't changed.
func CanonicalWithStatus(path string) (real string, complete bool) {
	if path == "" {
		return "", false
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return canonicalClean(filepath.Clean(path))
}

// SameDir reports whether two non-empty paths name the same directory, even
// when one uses a symlink alias or a suffix below a missing directory.
func SameDir(a, b string) bool {
	return a != "" && b != "" && Canonical(a) == Canonical(b)
}

// Spellings is a directory's cleaned path plus, when it differs, the same
// directory with every symlink resolved. Native CLIs record the resolved cwd
// (getcwd), while a saved root may keep the symlinked spelling the user
// picked, e.g. /home/u → /real/home/u. A root that no longer exists (a
// removed task worktree) is resolved through its nearest existing ancestor.
func Spellings(root string) []string {
	root = filepath.Clean(root)
	if real, _ := canonicalClean(root); real != root {
		return []string{root, real}
	}
	return []string{root}
}

func canonicalClean(root string) (string, bool) {
	rest := ""
	for dir := root; ; {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest), dir == root
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return root, false
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}
