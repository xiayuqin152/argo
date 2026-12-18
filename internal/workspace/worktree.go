package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"loom/internal/gitx"
	"loom/internal/worktreesetup"
)

// TaskDir is the worktree directory name of a branch: "/" becomes "-".
func TaskDir(branch string) string { return strings.ReplaceAll(branch, "/", "-") }

// WorktreeDest is where a root's worktree for branch goes: next to a
// repos/<repo>/main checkout under worktrees/, else under <root>-worktrees/.
func WorktreeDest(root, branch string) string {
	name := TaskDir(branch)
	if filepath.Base(root) == "main" {
		return filepath.Join(filepath.Dir(root), "worktrees", name)
	}
	return filepath.Join(root+"-worktrees", name)
}

// testHook lets tests change the repositories between planning and
// creation, and before a rollback (WT-RB). No-op in production.
var testHook = func(stage string) {}

// ErrInvalid marks a request the client must fix.
var ErrInvalid = errors.New("请求无效")

// Created is one worktree made by AddRepoWorktrees.
type Created struct {
	Root      string `json:"root"`      // the repository checkout it was made from
	Path      string `json:"path"`      // the new worktree
	Branch    string `json:"branch"`    // checked out there
	Base      string `json:"base"`      // what the branch started from: the given base, the repo's current branch, or the branch itself when it existed
	Commit    string `json:"commit"`    // the commit checked out
	NewBranch bool   `json:"newBranch"` // false: an existing branch was checked out
	// Sparse is the directory set this worktree was created with (2026-11);
	// empty means a full checkout.
	Sparse     []string `json:"sparse,omitempty"`
	checkoutID string
}

// isTopLevel reports whether root is the top level of a git work tree.
func isTopLevel(root string) bool {
	top := gitx.Toplevel(root)
	if top == "" {
		return false
	}
	realTop, err1 := filepath.EvalSymlinks(top)
	realRoot, err2 := filepath.EvalSymlinks(root)
	return err1 == nil && err2 == nil && realTop == realRoot
}

// revCommit is the full commit id rev names in the repo at dir.
func revCommit(dir, rev string) (string, error) {
	out, err := gitx.Run(context.Background(), dir, nil, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// currentBranch is the branch checked out at dir, "HEAD" when detached.
// Uses full symbolic-ref (not --short) so a same-named tag does not cause git
// to return "heads/<branch>".
func currentBranch(dir string) string {
	out, err := gitx.Run(context.Background(), dir, nil, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "HEAD"
	}
	if branch, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "refs/heads/"); ok && branch != "" {
		return branch
	}
	return "HEAD"
}

func remoteRefExists(dir, ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return false
	}
	_, err := gitx.Run(context.Background(), dir, nil, "show-ref", "--verify", "--quiet", "refs/remotes/"+ref)
	return err == nil
}

// resolveBaseRef qualifies ref so a same-named tag cannot shadow a local branch
// or remote-tracking ref (git resolves refs/tags/ before refs/heads/ and
// refs/remotes/). Explicit full refs (refs/...), HEAD, tag-only names, and
// commit OIDs pass through unchanged.
func resolveBaseRef(dir, ref string) string {
	if ref == "" || ref == "HEAD" || strings.HasPrefix(ref, "refs/") {
		return ref
	}
	if gitx.BranchExists(dir, ref) {
		return "refs/heads/" + ref
	}
	if remoteRefExists(dir, ref) {
		return "refs/remotes/" + ref
	}
	return ref
}

// AddRepoWorktrees makes a worktree on branch for every root, each the top
// level of a git work tree, at WorktreeDest; every checkout is full.
func AddRepoWorktrees(roots []string, branch string, bases []string) ([]Created, error) {
	return AddRepoWorktreesSparse(roots, branch, bases, nil)
}

// AddRepoWorktreesSparse is AddRepoWorktrees with an optional sparse directory
// set per root (sparse[i] for roots[i]; nil or empty: a full checkout). The
// sets are repository-relative paths and are validated before anything is
// created, so a bad set never leaves a half-made task behind. An existing
// branch is checked out as it is; otherwise the branch starts at bases[i]
// (missing or empty: the repo's current branch), which must exist in that
// repo. Branch, bases, sparse sets and every destination are checked before
// anything is created; when one repo fails, the worktrees and branches this
// call created are removed again.
func AddRepoWorktreesSparse(roots []string, branch string, bases []string, sparse [][]string) ([]Created, error) {
	if !gitx.ValidBranch(branch) {
		return nil, fmt.Errorf("%w：分支名不合法 %q", ErrInvalid, branch)
	}
	for _, base := range bases {
		if base != "" && !gitx.ValidBranch(base) {
			return nil, fmt.Errorf("%w：base 不合法 %q", ErrInvalid, base)
		}
	}
	plans := make([]Created, len(roots))
	seen := map[string]bool{}
	for i, root := range roots {
		base := ""
		if i < len(bases) {
			base = bases[i]
		}
		if !isTopLevel(root) {
			return nil, fmt.Errorf("%w：%s 不是 git 仓库的顶层目录", ErrInvalid, root)
		}
		var dirs []string
		if i < len(sparse) {
			dirs = sparse[i]
		}
		dirs, err := gitx.ValidateSparseDirs(root, dirs)
		if err != nil {
			return nil, fmt.Errorf("%w：仓库 %s：%v", ErrInvalid, root, err)
		}
		d := WorktreeDest(root, branch)
		if _, err := os.Lstat(d); err == nil {
			return nil, fmt.Errorf("%w：%s", ErrConflict, d)
		}
		if seen[d] {
			return nil, fmt.Errorf("%w：两个仓库的 worktree 都会放在 %s", ErrConflict, d)
		}
		seen[d] = true
		p := Created{Root: root, Path: d, Branch: branch, Sparse: dirs}
		var rev string
		if gitx.BranchExists(root, branch) {
			p.Base = branch
			rev = "refs/heads/" + branch
		} else {
			p.NewBranch = true
			if base == "" {
				p.Base = currentBranch(root)
				rev = "HEAD"
				if p.Base != "HEAD" {
					rev = "refs/heads/" + p.Base
				}
			} else {
				p.Base = base
				rev = resolveBaseRef(root, base)
			}
		}
		commit, err := revCommit(root, rev)
		if err != nil {
			return nil, fmt.Errorf("%w：仓库 %s 里没有 %s", ErrInvalid, root, p.Base)
		}
		p.Commit = commit
		plans[i] = p
	}
	var done []Created
	// rollback removes what this call made. A branch is deleted only while it
	// is still the commit this call created it at and checked out nowhere
	// (WT-RB): one the user created or moved in the meantime stays. What
	// could not be undone is reported, never dropped.
	rollback := func() []string {
		var left []string
		for j := len(done) - 1; j >= 0; j-- {
			c := done[j]
			if err := gitx.CheckWorktreeID(c.Path, c.checkoutID); err == nil {
				if _, err := gitx.Run(context.Background(), c.Root, nil, "worktree", "remove", "--force", c.Path); err != nil {
					left = append(left, fmt.Sprintf("worktree %s 没能删除（%v）", c.Path, err))
					continue
				}
			} else if _, statErr := os.Lstat(c.Path); !errors.Is(statErr, os.ErrNotExist) {
				left = append(left, fmt.Sprintf("无法确认工作树 %s 仍属于本次创建，保留", c.Path))
				continue
			}
			if c.NewBranch {
				kept, err := gitx.DeleteCreatedBranchFor(context.Background(), c.Root, c.Branch, c.Commit, c.checkoutID)
				switch {
				case err != nil:
					left = append(left, fmt.Sprintf("%s 的分支 %s 没能删除（%v）", c.Root, c.Branch, err))
				case kept != "":
					left = append(left, c.Root+" 的"+kept)
				}
			}
		}
		return left
	}
	testHook("planned")
	for _, p := range plans {
		args := []string{p.Path, p.Branch}
		// Re-checked right before git runs: a branch that appeared since
		// planning is the user's, whatever git does with -b.
		existed := p.NewBranch && gitx.BranchExists(p.Root, p.Branch)
		if p.NewBranch {
			args = []string{"-b", p.Branch, p.Path, p.Commit}
		}
		id, err := gitx.AddWorktreeID(context.Background(), p.Root, p.Path, args, p.Sparse)
		p.checkoutID = id
		if err != nil {
			// Only a completed add proves ownership of a new branch or path.
			if id != "" {
				done = append(done, p)
			}
			testHook("rollback")
			var suffix string
			if existed {
				suffix += fmt.Sprintf("；分支 %s 在创建过程中已被别处建立，没有动它", p.Branch)
			}
			if left := rollback(); len(left) > 0 {
				suffix += "；回滚未完成：" + strings.Join(left, "；") + "，请手动处理"
			}
			// git's own error is wrapped, not flattened: the response names a
			// branch in use as such (git_branch_in_use, 409) with git's text as
			// detail, instead of calling every git failure 「目标已存在」.
			return nil, fmt.Errorf("为 %s 创建 worktree 失败，已回滚本次创建的 worktree 和分支：%w%s", p.Root, err, suffix)
		}
		done = append(done, p)
		// WF-10: a new branch remembers where it started, so the task's
		// review compares against this commit instead of guessing a default
		// branch. An existing branch has no start Argo knows of.
		if p.NewBranch {
			if err := gitx.SetBranchBase(p.Root, p.Branch, p.Commit); err != nil {
				fmt.Fprintf(os.Stderr, "task base: %s: %v\n", p.Root, err)
			}
		}
	}
	// Every Argo-created worktree gets a port segment and, when configured,
	// its initialisation. This is the same implementation as the LD task path
	// (providers.createTaskWorktree); the worktree stays usable while it runs.
	for _, c := range done {
		if err := gitx.CheckWorktreeID(c.Path, c.checkoutID); err != nil {
			var suffix string
			if left := rollback(); len(left) > 0 {
				suffix = "；回滚未完成：" + strings.Join(left, "；")
			}
			return nil, fmt.Errorf("初始化工作树失败：%w%s", err, suffix)
		}
	}
	for _, c := range done {
		if _, err := worktreesetup.Begin(c.Root, c.Path); err != nil {
			fmt.Fprintf(os.Stderr, "worktree setup: %s: %v\n", c.Path, err)
		}
	}
	return done, nil
}
