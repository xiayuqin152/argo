package gitx

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"loom/internal/paths"
)

const maxGitFileBytes = 4 << 10 // 4 KiB

// WorktreeID survives edits and branch changes. The directory, repository
// and (for linked worktrees) Git registration can each be replaced separately.
func WorktreeID(root string) (string, error) {
	gitDir, common, ok := Dirs(root)
	if !ok {
		return "", fmt.Errorf("无法识别工作树 %s 的 Git 目录", root)
	}
	return WorktreeIDFromDirs(root, gitDir, common)
}

// WorktreeIDFromDirs uses the directories already resolved by discovery.
func WorktreeIDFromDirs(root, gitDir, common string) (string, error) {
	dir, err := paths.StatID(root)
	if err != nil {
		return "", err
	}
	store, err := paths.StatID(common)
	if err != nil {
		return "", err
	}
	id := store.String() + "/" + dir.String()
	if gitDir != common {
		marker, err := paths.StatID(filepath.Join(gitDir, "commondir"))
		if err != nil {
			return "", err
		}
		id += "/" + marker.String()
	}
	return id, nil
}

// SameRefStore works even after removal of a linked checkout.
func SameRefStore(common, checkoutID string) bool {
	id, err := paths.StatID(common)
	return err == nil && strings.HasPrefix(checkoutID, id.String()+"/")
}

func CheckWorktreeID(root, expected string) error {
	id, err := WorktreeID(root)
	if err != nil {
		return err
	}
	if id != expected {
		return fmt.Errorf("工作树已被替换：%s", root)
	}
	return nil
}

// NewWorktreeDirCheck checks slash-separated, root-relative directories
// without following symlinks below root. A tracked file may still appear in
// ls-files after its parent is replaced. Cache only for one listing or batch.
func NewWorktreeDirCheck(root string) func(string) bool {
	checked := map[string]bool{".": true}
	var check func(string) bool
	check = func(dir string) bool {
		if ok, seen := checked[dir]; seen {
			return ok
		}
		local := filepath.FromSlash(dir)
		if !filepath.IsLocal(local) || !check(path.Dir(dir)) {
			checked[dir] = false
			return false
		}
		info, err := os.Lstat(filepath.Join(root, local))
		ok := err == nil && info.IsDir()
		checked[dir] = ok
		return ok
	}
	return check
}

// ReadGitFileWithError is ReadGitFile with I/O errors preserved for callers
// that distinguish a missing metadata file from an unreadable one.
func ReadGitFileWithError(path string) ([]byte, error) {
	// A FIFO or a pointer swapped for one must never stall a workspace read.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular git file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxGitFileBytes+1))
	if len(b) > maxGitFileBytes {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, maxGitFileBytes)
	}
	return b, err
}

// ReadGitFile reads a regular git metadata file up to maxGitFileBytes without
// blocking on non-regular files such as FIFOs or devices.
func ReadGitFile(path string) ([]byte, bool) {
	b, err := ReadGitFileWithError(path)
	return b, err == nil
}

// ParseGitFile resolves a .git pointer relative to the physical checkout
// directory. Spaces after Git's single separator belong to the path.
func ParseGitFile(root string, raw []byte) (string, bool) {
	path, _, ok := ParseGitPath(root, raw, "gitdir: ")
	return path, ok
}

// ParseGitPath resolves a gitfile or commondir line. Keep the original
// lookup path too: moving a directory can change what ".." points to
// without changing the pointer file itself.
func ParseGitPath(base string, raw []byte, prefix string) (path, lookup string, ok bool) {
	target, ok := strings.CutPrefix(strings.TrimRight(string(raw), "\r\n"), prefix)
	if !ok || target == "" || strings.ContainsAny(target, "\r\n\x00") {
		return "", "", false
	}
	lookup = target
	if !filepath.IsAbs(target) {
		// Join would collapse ".." before the filesystem follows symlinks.
		lookup = base + string(filepath.Separator) + target
	}
	if filepath.Clean(target) != target {
		resolved, err := filepath.EvalSymlinks(lookup)
		return resolved, lookup, err == nil
	}
	if !filepath.IsAbs(target) {
		return filepath.Join(RealPath(base), target), lookup, true
	}
	return target, lookup, true
}

// Which work tree a path is in, without running git: the drawer asks this
// for every changed file and every run on each refresh (FT84-01, FT87-01).

// Dirs resolves the git directory of the work tree at root and its common
// directory (linked worktrees share refs and packed-refs through
// "commondir"), by stat and bounded reads only.
func Dirs(root string) (gitDir, commonDir string, ok bool) {
	p := filepath.Join(root, ".git")
	info, err := os.Stat(p)
	if err != nil {
		return "", "", false
	}
	dir := p
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return "", "", false
		}
		raw, ok := ReadGitFile(p)
		if !ok {
			return "", "", false
		}
		dir, ok = ParseGitFile(root, raw)
		if !ok {
			return "", "", false
		}
		if targetInfo, err := os.Stat(dir); err != nil || !targetInfo.IsDir() {
			return "", "", false
		}
	}
	common := dir
	cp := filepath.Join(dir, "commondir")
	if _, err := os.Lstat(cp); err == nil {
		raw, ok := ReadGitFile(cp)
		if !ok {
			return "", "", false
		}
		common, _, ok = ParseGitPath(dir, raw, "")
		if !ok {
			return "", "", false
		}
		if commonInfo, err := os.Stat(common); err != nil || !commonInfo.IsDir() {
			return "", "", false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", false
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
	if info, err := os.Stat(filepath.Join(gitDir, "HEAD")); err != nil || !info.Mode().IsRegular() {
		return false
	}
	for _, d := range []string{"objects", "refs"} {
		if info, err := os.Stat(filepath.Join(common, d)); err != nil || !info.IsDir() {
			return false
		}
	}
	return true
}

func isValidHeadSymref(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") {
		return false
	}
	for i := 0; i < len(ref); i++ {
		c := ref[i]
		if c <= 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	for _, seg := range strings.Split(ref, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// HasValidHead reports whether gitDir/HEAD is a regular file containing either
// a valid symbolic ref ("ref: refs/<name>") or a 40/64-char hex object id.
func HasValidHead(gitDir string) bool {
	raw, ok := ReadGitFile(filepath.Join(gitDir, "HEAD"))
	if !ok {
		return false
	}
	s := strings.TrimRight(string(raw), " \t\r\n")
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return false
	}
	if ref, ok := strings.CutPrefix(s, "ref:"); ok {
		ref = strings.TrimLeft(ref, " \t")
		return isValidHeadSymref(ref)
	}
	return isHexOID(strings.ToLower(s))
}

// InspectGitRoot checks ONLY root's own .git entry without climbing to ancestor
// repositories and without spawning git. A plain folder without .git returns
// (false, "", "", nil). When .git exists but is structurally invalid, it
// returns (true, "", "", err).
func InspectGitRoot(root string) (hasDotGit bool, gitDir, commonDir string, err error) {
	root = RealPath(root)
	p := filepath.Join(root, ".git")
	if _, err := os.Lstat(p); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return false, "", "", nil
		}
		return false, "", "", err
	}
	info, err := os.Stat(p)
	if err != nil {
		return true, "", "", fmt.Errorf(".git is invalid: %v", err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return true, "", "", errors.New(".git is not a directory or regular file")
	}
	gitDir, commonDir, ok := Dirs(root)
	if !ok {
		return true, "", "", errors.New(".git does not point to a valid git directory")
	}
	if !IsGitDir(gitDir, commonDir) {
		return true, "", "", errors.New(".git is not a valid git repository (missing HEAD, objects, or refs)")
	}
	if !HasValidHead(gitDir) {
		return true, "", "", errors.New(".git/HEAD is empty or invalid")
	}
	return true, gitDir, commonDir, nil
}

// CeilingEnv returns a GIT_CEILING_DIRECTORIES env entry that prevents git
// invoked in dir from climbing into an ancestor repository, or nil when dir is
// the filesystem root or its parent contains filepath.ListSeparator.
func CeilingEnv(dir string) []string {
	real := RealPath(dir)
	parent := filepath.Dir(real)
	if parent == "" || parent == real || strings.ContainsRune(parent, filepath.ListSeparator) {
		return nil
	}
	return []string{"GIT_CEILING_DIRECTORIES=" + parent}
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
