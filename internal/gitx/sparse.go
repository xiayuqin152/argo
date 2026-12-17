package gitx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Sparse worktrees (2026-11). A linked worktree can be created with only a
// chosen set of repository-relative directories on disk: git's cone-mode
// sparse checkout keeps the index complete (entries outside the set carry the
// skip-worktree bit), so `git status`, `git diff` and commits see the whole
// tree while the working tree holds only the set. Both Argo worktree creation
// paths — the page's workspace tasks and loomd's background tasks — use
// AddWorktree, so there is one implementation, one validation and one
// failure behaviour.

// ErrSparseInvalid marks a directory set a client must fix.
var ErrSparseInvalid = errors.New("稀疏检出目录不合法")

// ValidateSparseDirs checks a sparse directory set for repo and returns the
// cleaned, de-duplicated list. Entries are repository-relative paths: empty
// entries, absolute paths, "." , ".." anywhere, .git components, git's
// cone-mode pattern characters and symlinks resolving outside the repository
// are refused. A missing path is kept: it may exist in the branch being
// checked out (the working tree of repo is not that branch).
func ValidateSparseDirs(repo string, dirs []string) ([]string, error) {
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return nil, fmt.Errorf("%w：无法解析仓库 %s：%v", ErrSparseInvalid, repo, err)
	}
	var out []string
	seen := map[string]bool{}
	for _, raw := range dirs {
		p := strings.TrimSpace(raw)
		switch {
		case p == "":
			return nil, fmt.Errorf("%w：目录不能为空", ErrSparseInvalid)
		case strings.ContainsAny(p, "\x00\r\n"):
			return nil, fmt.Errorf("%w：%q 含控制字符", ErrSparseInvalid, raw)
		case filepath.IsAbs(p):
			return nil, fmt.Errorf("%w：%q 是绝对路径，需要仓库相对路径", ErrSparseInvalid, p)
		}
		slashed := filepath.ToSlash(p)
		for _, comp := range strings.Split(slashed, "/") {
			if comp == ".." {
				return nil, fmt.Errorf("%w：%q 含 ..，不能指向仓库外", ErrSparseInvalid, raw)
			}
		}
		p = path.Clean(slashed)
		switch {
		case p == ".":
			return nil, fmt.Errorf("%w：%q 是仓库根目录；完整检出请不选目录集", ErrSparseInvalid, raw)
		case hasGitComponent(p):
			return nil, fmt.Errorf("%w：%q 不能包含 .git", ErrSparseInvalid, raw)
		case strings.ContainsAny(p, `*?[]\`) || strings.HasPrefix(p, "!"):
			// Cone mode interprets these as a pattern instead of one literal
			// directory and refuses them without --skip-checks; a set that
			// silently widened to other directories would be worse.
			return nil, fmt.Errorf("%w：%q 含稀疏模式保留字符（* ? [ ] \\ 或以 ! 开头）", ErrSparseInvalid, raw)
		}
		if err := sparseInsideRepo(realRepo, p); err != nil {
			return nil, err
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// hasGitComponent reports whether the relative path runs through .git.
func hasGitComponent(p string) bool {
	for _, comp := range strings.Split(p, "/") {
		if comp == ".git" {
			return true
		}
	}
	return false
}

// sparseInsideRepo refuses a relative path that resolves outside repo through
// a symlink. Every existing component along the way is resolved; a component
// that does not exist ends the walk (nothing below it can escape). A dangling
// link is judged by its target, which also decides that case.
func sparseInsideRepo(realRepo, rel string) error {
	cur := realRepo
	for _, comp := range strings.Split(rel, "/") {
		cur = filepath.Join(cur, comp)
		fi, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("%w：%q 无法解析：%v", ErrSparseInvalid, rel, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			continue
		}
		real, err := filepath.EvalSymlinks(cur)
		if err != nil {
			target, rerr := os.Readlink(cur)
			if rerr != nil {
				return fmt.Errorf("%w：%q 的软链无法读取：%v", ErrSparseInvalid, rel, rerr)
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(cur), target)
			}
			if !insidePath(realRepo, filepath.Clean(target)) {
				return fmt.Errorf("%w：%q 通过软链指向仓库外（%s）", ErrSparseInvalid, rel, target)
			}
			return nil
		}
		if !insidePath(realRepo, real) {
			return fmt.Errorf("%w：%q 通过软链指向仓库外（%s）", ErrSparseInvalid, rel, real)
		}
		cur = real
	}
	return nil
}

func insidePath(repo, p string) bool {
	return p == repo || strings.HasPrefix(p, repo+string(filepath.Separator))
}

// AddWorktree adds a linked worktree of repo at dest. args are the arguments
// of `git worktree add` after the subcommand; they name dest and the branch
// or commit. dirs, when non-empty, makes it a partial checkout: the worktree
// is added without a checkout, the cone-mode sparse set is written, and only
// then is the checkout materialised.
func AddWorktree(ctx context.Context, repo, dest string, args, dirs []string) error {
	_, err := AddWorktreeID(ctx, repo, dest, args, dirs)
	return err
}

// AddWorktreeID is AddWorktree returning a non-empty identity for the checkout
// this call created, including when a later sparse step fails so the caller
// only rolls back its own checkout.
func AddWorktreeID(ctx context.Context, repo, dest string, args, dirs []string) (string, error) {
	// Reserve and pin the empty directory across Git's post-checkout hook.
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return "", err
	}
	if err := os.Mkdir(dest, 0777); err != nil {
		return "", err
	}
	dir, err := os.Open(dest)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	owned, err := dir.Stat()
	if err != nil {
		return "", err
	}
	add := []string{"worktree", "add"}
	if len(dirs) > 0 {
		add = append(add, "--no-checkout")
	}
	_, err = Run(ctx, repo, nil, append(add, args...)...)
	current, statErr := os.Lstat(dest)
	if statErr != nil || !os.SameFile(owned, current) {
		return "", errors.Join(err, statErr, fmt.Errorf("创建期间工作树目录已变化：%s", dest))
	}
	if err != nil {
		// Only the empty reservation is ours after a failed add.
		return "", errors.Join(err, os.Remove(dest))
	}
	id, err := WorktreeID(dest)
	if err != nil || len(dirs) == 0 {
		return id, err
	}
	if _, err := Run(ctx, dest, nil, append([]string{"sparse-checkout", "set", "--cone", "--"}, dirs...)...); err != nil {
		return id, fmt.Errorf("设置稀疏检出失败：%w", err)
	}
	if err := CheckWorktreeID(dest, id); err != nil {
		return "", err
	}
	if _, err := Run(ctx, dest, nil, "checkout"); err != nil {
		return id, fmt.Errorf("检出稀疏目录失败：%w", err)
	}
	if err := CheckWorktreeID(dest, id); err != nil {
		return "", err
	}
	return id, nil
}

// SparseDirs reports the directory set of a sparse worktree, nil for a full
// checkout. A worktree without a sparse-checkout file answers without running
// git, so a caller may read this for every checkout it lists.
func SparseDirs(ctx context.Context, dir string) ([]string, error) {
	gitDir, err := worktreeGitDir(dir)
	if err != nil {
		return nil, err
	}
	fi, err := os.Stat(filepath.Join(gitDir, "info", "sparse-checkout"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if fi.Size() == 0 {
		return nil, nil
	}
	out, err := Run(ctx, dir, nil, "sparse-checkout", "list")
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			dirs = append(dirs, line)
		}
	}
	return dirs, nil
}

// worktreeGitDir is the private git directory of the work tree at dir: dir
// itself when it is a work tree's top level, else the nearest enclosing one.
// A linked worktree's .git is a "gitdir: <path>" file.
func worktreeGitDir(dir string) (string, error) {
	cur := filepath.Clean(dir)
	for {
		dot := filepath.Join(cur, ".git")
		if fi, err := os.Lstat(dot); err == nil {
			if fi.IsDir() {
				return dot, nil
			}
			b, err := ReadGitFileWithError(dot)
			if err != nil {
				return "", err
			}
			gitDir, ok := ParseGitFile(cur, b)
			if !ok {
				return "", fmt.Errorf("%s 不是 git 工作树", dir)
			}
			return gitDir, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("%s 不是 git 工作树", dir)
		}
		cur = parent
	}
}
