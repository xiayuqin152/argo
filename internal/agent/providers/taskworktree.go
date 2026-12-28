package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

// TaskWorktree is one Argo-managed checkout of a background task (v1.33).
// It is created by `task start --worktree <branch>` and reused by send and
// --again. Removing it is explicit: `loomd task worktree remove <id>`.
type TaskWorktree struct {
	Repo       string     `json:"repo"`        // repository top level the worktree belongs to
	Branch     string     `json:"branch"`      // branch checked out there
	Base       string     `json:"base"`        // ref the branch started from (or the branch itself)
	BaseCommit string     `json:"base_commit"` // resolved commit of Base
	Path       string     `json:"path"`        // the worktree directory
	RemovedAt  *time.Time `json:"removed_at,omitempty"`
	// GitDir identifies the linked checkout even if another worktree takes
	// over both its old directory and its branch.
	GitDir string `json:"git_dir,omitempty"`
	// Sparse is the directory set this checkout was created with (2026-11);
	// empty means a full checkout. The live state is git's own
	// (core.sparseCheckout per worktree).
	// statefile:discard-safe task-meta: 旧版本丢弃此字段是安全的：它只是创建时的记录，复用/续接按路径与 git 状态判断；工作树的真实 sparse 规则在 Git 里。
	Sparse []string `json:"sparse,omitempty"`
	// Adopted marks a linked worktree the user created before the task
	// (task start --adopt-worktree, UT-04). Argo never removes it, and its
	// changes are measured from the merge-base of Base and Branch at read
	// time: such branches are often reset onto a newer base between rounds.
	Adopted bool `json:"adopted,omitempty"`
	// Legacy task records can be bound only after checking repo and branch.
	// statefile:discard-safe task-meta: 旧版丢弃后回退按路径、仓库、分支与 git_dir 核对归属并在下次使用时补回检出身份，不扩大权限或误删替换工作树。
	CheckoutID string `json:"checkout_id,omitempty"`
}

func (w *TaskWorktree) recordCheckout() error {
	c, err := discover.Inspect(w.Path)
	if err != nil {
		return err
	}
	if !c.Linked {
		return fmt.Errorf("%s 不是已登记的 Git 工作树", w.Path)
	}
	w.GitDir = c.GitDir
	return nil
}

// MatchesCheckoutPath checks the resolved root and its Git registration.
// Only a managed worktree can have an alias in its configured root.
func (w *TaskWorktree) MatchesCheckoutPath(root, admin string) bool {
	if w.Adopted && root != w.Path {
		return false
	}
	if w.GitDir == "" {
		return true
	}
	real, err := filepath.EvalSymlinks(admin)
	return err == nil && real == w.GitDir
}

// baseOf is the commit w's changes are measured from: the recorded base
// commit, or for an adopted worktree the current merge-base of its base ref
// and branch (falling back to the recorded commit when git cannot tell).
func (w *TaskWorktree) baseOf() string {
	base := w.BaseCommit
	if base == "" {
		base = resolveBaseRef(w.Repo, w.Base)
	}
	if !w.Adopted {
		return base
	}
	if sha, err := gitTrim(w.Repo, "merge-base", "--end-of-options", resolveBaseRef(w.Repo, w.Base), "refs/heads/"+w.Branch); err == nil && sha != "" {
		return sha
	}
	return base
}

// mainWorktree is the main checkout of the repository dir belongs to: the
// first entry of `git worktree list`.
func mainWorktree(dir string) (string, error) {
	out, err := gitTrim(dir, "worktree", "list", "--porcelain")
	if err != nil {
		return "", fmt.Errorf("读取 %s 的 worktree 列表失败：%v", dir, err)
	}
	first, _, _ := strings.Cut(out, "\n")
	path, ok := strings.CutPrefix(first, "worktree ")
	if !ok || path == "" {
		return "", fmt.Errorf("读取 %s 的 worktree 列表失败：没有主检出", dir)
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	return path, nil
}

// A tag with the same name makes symbolic-ref --short return heads/<name>.
// Store and compare the branch name from the full local ref instead.
func taskWorktreeBranch(dir string) (string, error) {
	// GIT_DIR can select another checkout while --show-toplevel still
	// names dir. The worker must operate on dir's own HEAD and repository.
	if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_COMMON_DIR") != "" {
		dirs, err := gitTrim(dir, "rev-parse", "--path-format=absolute", "--git-dir", "--git-common-dir")
		if err != nil {
			return "", err
		}
		selected, shared, _ := strings.Cut(dirs, "\n")
		local, common, ok := gitx.Dirs(dir)
		if !ok || !paths.SameDir(selected, local) || !paths.SameDir(shared, common) {
			return "", fmt.Errorf("Git 环境与工作树 %s 不匹配，请检查 GIT_DIR 和 GIT_COMMON_DIR", dir)
		}
	}
	ref, err := gitTrim(dir, "symbolic-ref", "--quiet", "HEAD")
	if gitx.ExitCode(err) == 1 {
		return "", fmt.Errorf("工作树 %s 没有检出分支（detached HEAD）", dir)
	}
	if err != nil {
		return "", fmt.Errorf("读取工作树 %s 的当前分支失败：%w", dir, err)
	}
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if !ok {
		return "", fmt.Errorf("工作树 %s 的 HEAD 指向 %q，未检出本地分支", dir, ref)
	}
	return branch, nil
}

// planAdoptedWorktree records an existing linked worktree as the task's
// checkout (task start -w <worktree> --adopt-worktree [--base <ref>]). dir
// must be the worktree's top level with a branch checked out; base defaults
// to the main checkout's current branch.
func planAdoptedWorktree(dir, base string) (*TaskWorktree, error) {
	if base != "" && strings.HasPrefix(base, "-") {
		return nil, fmt.Errorf("base 不合法 %q", base)
	}
	top := gitx.Toplevel(dir)
	if top == "" {
		return nil, fmt.Errorf("%s 不是 git 工作树", dir)
	}
	real, err := filepath.EvalSymlinks(top)
	if err != nil {
		return nil, err
	}
	if real != dir {
		return nil, fmt.Errorf("--adopt-worktree 需要 -w 指向工作树根目录 %s，而不是其中的子目录", real)
	}
	repo, err := mainWorktree(dir)
	if err != nil {
		return nil, err
	}
	if repo == dir {
		return nil, fmt.Errorf("%s 是仓库的主检出，不是 linked worktree；--adopt-worktree 只接管 git worktree add 建出的工作树", dir)
	}
	branch, err := taskWorktreeBranch(dir)
	if err != nil {
		return nil, err
	}
	if base == "" {
		base = currentBranchRef(repo)
	}
	resolvedBase := resolveBaseRef(repo, base)
	if _, err := gitTrim(repo, "rev-parse", "--verify", "--quiet", "--end-of-options", resolvedBase+"^{commit}"); err != nil {
		return nil, fmt.Errorf("仓库 %s 里没有 base %q", repo, base)
	}
	commit, err := gitTrim(repo, "merge-base", "--end-of-options", resolvedBase, "refs/heads/"+branch)
	if err != nil || commit == "" {
		return nil, fmt.Errorf("分支 %s 和 base %s 没有共同祖先；用 --base 指定它的来源分支", branch, base)
	}
	id, err := gitx.WorktreeID(dir)
	if err != nil {
		return nil, err
	}
	w := &TaskWorktree{Repo: repo, Branch: branch, Base: base, BaseCommit: commit, Path: dir, Adopted: true, CheckoutID: id}
	if err := w.recordCheckout(); err != nil {
		return nil, err
	}
	return w, nil
}

// TaskWithFile is one shared-rule file prepended to a task prompt.
type TaskWithFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// TaskContextFile is one read-only context snapshot attached with --context-file.
// Snapshot is an immutable 0400 copy under tasks/<id>/context/.
type TaskContextFile struct {
	Source   string `json:"source"`
	Snapshot string `json:"snapshot"`
	SHA256   string `json:"sha256"`
	Bytes    int64  `json:"bytes"`
}

// TaskReviewTarget records the task family and committed snapshot targeted by a
// blind review task (--review-task).
type TaskReviewTarget struct {
	TaskID     string `json:"task_id"`
	RoundID    string `json:"round_id"`
	Head       string `json:"head,omitempty"`
	TreeSHA    string `json:"tree_sha,omitempty"`
	BaseCommit string `json:"base_commit,omitempty"`
}

// LoadTaskWorktreeRoot reads tasks.worktreeRoot from config.json. Empty means
// the page's rule (worktreeDest).
func LoadTaskWorktreeRoot() (string, error) {
	path, err := ConfigPath()
	if err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var top struct {
		Tasks json.RawMessage `json:"tasks"`
	}
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &top); err != nil {
			return "", fmt.Errorf("读取 %s 失败：%v", path, err)
		}
	}
	if len(top.Tasks) == 0 || string(top.Tasks) == "null" {
		return "", nil
	}
	var cfg struct {
		WorktreeRoot string `json:"worktreeRoot"`
	}
	if err := json.Unmarshal(top.Tasks, &cfg); err != nil {
		return "", fmt.Errorf("%s 里的 \"tasks\" 格式不对：%v", path, err)
	}
	root := strings.TrimSpace(cfg.WorktreeRoot)
	if root == "" {
		return "", nil
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%s 里的 tasks.worktreeRoot 必须是绝对路径", path)
	}
	return paths.CleanParentPath(context.Background(), root)
}

func gitTrim(dir string, args ...string) (string, error) {
	out, err := gitx.Run(context.Background(), dir, nil, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func currentBranchRef(repo string) string {
	if ref, err := gitTrim(repo, "symbolic-ref", "--quiet", "HEAD"); err == nil {
		if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok && branch != "" {
			return branch
		}
	}
	return "HEAD"
}

// resolveBaseRef qualifies ref as refs/heads/<ref> (or refs/remotes/<ref>) when
// a matching branch exists so a same-named tag cannot shadow it (git resolves
// refs/tags/ before refs/heads/ and refs/remotes/). Explicit full refs
// (refs/...), HEAD, @, rev expressions, tag-only names and commit hashes pass
// through unchanged.
func resolveBaseRef(repo, ref string) string {
	return resolveBaseRefContext(context.Background(), repo, ref)
}

func isHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

func resolveBaseRefContext(ctx context.Context, repo, ref string) string {
	if ref == "" || ref == "HEAD" || ref == "@" ||
		strings.HasPrefix(ref, "refs/") || strings.HasPrefix(ref, "-") ||
		isHexOID(ref) ||
		strings.ContainsAny(ref, "^~:") || strings.Contains(ref, "@{") || strings.Contains(ref, "..") {
		return ref
	}
	if _, err := gitx.Run(ctx, repo, nil, "show-ref", "--verify", "--quiet", "--", "refs/heads/"+ref); err == nil {
		return "refs/heads/" + ref
	}
	if _, err := gitx.Run(ctx, repo, nil, "show-ref", "--verify", "--quiet", "--", "refs/remotes/"+ref); err == nil {
		return "refs/remotes/" + ref
	}
	return ref
}

// worktreeDest is where a task's checkout for branch goes (FT111-01). By
// default it is the page's rule, workspace.WorktreeDest: beside a
// repos/<repo>/main checkout under worktrees/, else under <repo>-worktrees/,
// so in a WorkspaceKit layout the worker sits inside the workspace (and reads
// its CLAUDE.md) and the sidebar groups the checkout with the page's
// worktrees of the same branch. An explicit tasks.worktreeRoot keeps
// <root>/<repo>-<sha256(real repo path)[:8]>/, so two repositories with the
// same last path element never share a directory. Either way the directory
// is one level, workspace.TaskDir(branch) ("/" becomes "-").
func worktreeDest(repo, branch, root string) (string, error) {
	if root == "" {
		return workspace.WorktreeDest(repo, branch), nil
	}
	sum := sha256.Sum256([]byte(repo))
	name := filepath.Base(repo) + "-" + hex.EncodeToString(sum[:])[:8]
	return filepath.Join(root, name, workspace.TaskDir(branch)), nil
}

// planTaskWorktree validates everything before any directory or branch is
// created. An existing branch is an explicit error: Loom never overwrites it.
func planTaskWorktree(repoDir, branch, base, root string) (*TaskWorktree, error) {
	return planTaskWorktreeSparse(repoDir, branch, base, root, "")
}

// planTaskWorktreeSparse is planTaskWorktree for a task created with
// --sparse: sparse is a saved preset's name or a comma-separated directory
// list, resolved and validated against the repository here (a full checkout
// is the empty value).
func planTaskWorktreeSparse(repoDir, branch, base, root, sparse string) (*TaskWorktree, error) {
	return planTaskWorktreeAtSparse(repoDir, branch, base, "", root, sparse)
}

// planTaskWorktreeAt is planTaskWorktree with the base commit already
// resolved: a same-task race resolves --base once and pins every member to it.
func planTaskWorktreeAt(repoDir, branch, base, pinned, root string) (*TaskWorktree, error) {
	return planTaskWorktreeAtSparse(repoDir, branch, base, pinned, root, "")
}

func isCheckoutLocalRef(ref string) bool {
	return ref == "HEAD" || ref == "@" ||
		strings.HasPrefix(ref, "HEAD^") || strings.HasPrefix(ref, "HEAD~") || strings.HasPrefix(ref, "HEAD@") ||
		strings.HasPrefix(ref, "@^") || strings.HasPrefix(ref, "@~") || strings.HasPrefix(ref, "@{")
}

func planTaskWorktreeAtSparse(repoDir, branch, base, pinned, root, sparse string) (*TaskWorktree, error) {
	if !gitx.ValidBranch(branch) {
		return nil, fmt.Errorf("分支名不合法 %q", branch)
	}
	if base != "" && strings.HasPrefix(base, "-") {
		return nil, fmt.Errorf("base 不合法 %q", base)
	}
	top := gitx.Toplevel(repoDir)
	if top == "" {
		return nil, fmt.Errorf("%s 不是 git 仓库", repoDir)
	}
	checkoutTop, err := filepath.EvalSymlinks(top)
	if err != nil {
		return nil, fmt.Errorf("解析仓库路径失败：%v", err)
	}
	repo, err := mainWorktree(checkoutTop)
	if err != nil {
		return nil, err
	}
	if gitx.BranchExists(repo, branch) {
		return nil, fmt.Errorf("分支 %s 已存在；--worktree 不会覆盖已有分支，请换一个分支名", branch)
	}
	sparseDirs, err := worktreesetup.ResolveSparse(checkoutTop, sparse)
	if err != nil {
		return nil, fmt.Errorf("--sparse：%v", err)
	}
	dest, err := worktreeDest(repo, branch, root)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(dest); err == nil {
		return nil, fmt.Errorf("工作树目录已存在：%s", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	baseRef := strings.TrimSpace(base)
	if baseRef == "" {
		baseRef = currentBranchRef(checkoutTop)
	}
	commit := pinned
	if commit == "" {
		var err error
		if commit, err = gitTrim(checkoutTop, "rev-parse", "--verify", "--quiet", "--end-of-options", resolveBaseRef(checkoutTop, baseRef)+"^{commit}"); err != nil || commit == "" {
			return nil, fmt.Errorf("仓库 %s 里没有 base %q", repo, baseRef)
		}
	}
	if checkoutTop != repo && isCheckoutLocalRef(baseRef) {
		baseRef = commit
	}
	return &TaskWorktree{Repo: repo, Branch: branch, Base: baseRef, BaseCommit: commit, Path: dest, Sparse: sparseDirs}, nil
}

func gitWorktreeEnvClean() bool {
	for _, name := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_CEILING_DIRECTORIES"} {
		if os.Getenv(name) != "" {
			return false
		}
	}
	return true
}

func worktreeMutationLockKey(dir string) string {
	if dir != "" {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			return dir
		}
		if gitWorktreeEnvClean() {
			if abs, err := filepath.Abs(dir); err == nil {
				real := abs
				if r, err := filepath.EvalSymlinks(abs); err == nil {
					real = r
				}
				if !gitx.IsGitDir(real, real) {
					if top := gitx.WorkTreeOf(real); top != "" {
						if gitDir, common, ok := gitx.Dirs(top); ok && gitx.IsGitDir(gitDir, common) {
							if r, err := filepath.EvalSymlinks(common); err == nil {
								common = r
							}
							return filepath.Clean(common)
						}
					}
				}
			}
		}
	}
	if out, err := gitTrim(dir, "rev-parse", "--git-common-dir"); err == nil && out != "" {
		if !filepath.IsAbs(out) {
			out = filepath.Join(dir, out)
		}
		if real, err := filepath.EvalSymlinks(out); err == nil {
			out = real
		}
		return filepath.Clean(out)
	} else if top := gitx.Toplevel(dir); top != "" {
		if real, err := filepath.EvalSymlinks(top); err == nil {
			return real
		}
		return top
	}
	return dir
}

// WorktreeMutationLockKey returns the canonical lock key used by
// LockWorktreeMutation for dir (the repository's common git directory when dir
// is inside a repository, or dir itself otherwise).
func WorktreeMutationLockKey(dir string) string {
	return worktreeMutationLockKey(dir)
}

// LockWorktreeMutationKey acquires the exclusive worktree mutation lock for a
// key previously computed by WorktreeMutationLockKey.
func LockWorktreeMutationKey(key string) (func(), error) {
	return lockWorktreeKey(context.Background(), key, syscall.LOCK_EX)
}

// LockWorktreeMutation serializes task-worktree creation and deletion for the
// repository containing dir, across the CLI and loomd. A start holds it from
// planning until the task record is written; `worktree remove` holds it while
// it validates and deletes. Without it a remove can delete a checkout between
// `git worktree add` and the task becoming visible, and two starts on the same
// branch can delete each other's branch after a failed add.
//
// The key is the repository's common git directory, so every linked worktree
// of one repository shares the lock. A path outside any repository falls back
// to its clean spelling, which still serializes callers for that path.
func LockWorktreeMutation(dir string) (func(), error) {
	return lockWorktree(context.Background(), dir, syscall.LOCK_EX)
}

// HoldWorktree lets concurrent launches share a checkout while excluding
// removal until their terminals are visible.
func HoldWorktree(ctx context.Context, dir string) (func(), error) {
	return lockWorktree(ctx, dir, syscall.LOCK_SH)
}

func lockWorktree(ctx context.Context, dir string, mode int) (func(), error) {
	return lockWorktreeKey(ctx, worktreeMutationLockKey(dir), mode)
}

func lockWorktreeKey(ctx context.Context, key string, mode int) (func(), error) {
	tasks, err := TasksDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(tasks, 0700); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(key))
	lockPath := filepath.Join(tasks, ".worktrees-"+hex.EncodeToString(sum[:])[:8]+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := flockTask(ctx, f, mode); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// lockWorktreeTargets acquires deduplicated worktree locks in sorted
// lexicographic key order so multi-repo launches never self-deadlock on
// duplicate keys or AB-BA deadlock across repositories.
func lockWorktreeTargets(ctx context.Context, modes map[string]int) (func(), error) {
	if len(modes) == 0 {
		return func() {}, nil
	}
	keys := make([]string, 0, len(modes))
	for key := range modes {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	unlocks := make([]func(), 0, len(keys))
	release := func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	for _, key := range keys {
		unlock, err := lockWorktreeKey(ctx, key, modes[key])
		if err != nil {
			release()
			return nil, err
		}
		unlocks = append(unlocks, unlock)
	}
	return release, nil
}

func createTaskWorktree(w *TaskWorktree) error {
	ctx := context.Background()
	existed := gitx.BranchExists(w.Repo, w.Branch)
	id, err := gitx.AddWorktreeID(ctx, w.Repo, w.Path, []string{"-b", w.Branch, w.Path, w.BaseCommit}, w.Sparse)
	w.CheckoutID = id
	if err != nil {
		// Only a later sparse step can fail with an identified checkout.
		if id != "" {
			cleanupErr := checkReusableWorktree(w)
			if cleanupErr == nil {
				_, cleanupErr = gitx.Run(ctx, w.Repo, nil, "worktree", "remove", "--force", w.Path)
			}
			if cleanupErr == nil && !existed {
				_, cleanupErr = gitx.DeleteCreatedBranchFor(ctx, w.Repo, w.Branch, w.BaseCommit, w.CheckoutID)
			}
			err = errors.Join(err, cleanupErr)
		}
		return fmt.Errorf("为 %s 创建 worktree 失败：%w", w.Repo, err)
	}
	if !existed {
		// WF-10: the task's review compares against the commit it started from.
		if err := gitx.SetBranchBase(w.Repo, w.Branch, w.BaseCommit); err != nil {
			fmt.Fprintf(os.Stderr, "task base: %s: %v\n", w.Repo, err)
		}
	}
	return nil
}

// prepareTaskWorktree applies the repository's configured initialisation to a
// freshly created checkout. A failure is explicit and includes the log tail;
// the caller removes the worktree and never starts the Agent.
func prepareTaskWorktree(w *TaskWorktree, skip bool) error {
	if err := gitx.CheckWorktreeID(w.Path, w.CheckoutID); err != nil {
		return err
	}
	if err := w.recordCheckout(); err != nil {
		return err
	}
	if skip {
		_, err := worktreesetup.Skip(w.Repo, w.Path)
		return err
	}
	st, err := worktreesetup.RunSync(w.Repo, w.Path)
	if err != nil {
		if st.LogTail != "" {
			return fmt.Errorf("%w\n日志尾部：\n%s", err, st.LogTail)
		}
		return err
	}
	return nil
}

// rollbackTaskWorktree removes only a worktree this start attempt created and
// whose task was never recorded. It takes the same repository lock as creation
// and explicit removal, so the cleanup cannot race either.
func rollbackTaskWorktree(w *TaskWorktree) error {
	if w == nil {
		return nil
	}
	unlock, err := LockWorktreeMutation(w.Repo)
	if err != nil {
		return err
	}
	defer unlock()
	return rollbackTaskWorktreeLocked(w)
}

// rollbackTaskWorktreeLocked is rollbackTaskWorktree for a caller that already
// holds LockWorktreeMutation for w.Repo.
func rollbackTaskWorktreeLocked(w *TaskWorktree) error {
	if w == nil {
		return nil
	}
	// This cleanup is automatic (a start failed before its task record was
	// published), so it must not destroy files the user cannot get back.
	// Files matched by .gitignore are invisible to a cleanliness check but
	// `git worktree remove` deletes them; keep the checkout and say why.
	if _, err := os.Stat(w.Path); err == nil {
		st, err := worktreesetup.ReadWorkTreeStatus(context.Background(), w.Path, 0, 0)
		if err != nil {
			return fmt.Errorf("回滚：读取工作树 %s 的状态失败，保留不删：%v", w.Path, err)
		}
		if st.Ignored > 0 {
			return fmt.Errorf("回滚：工作树 %s 包含 %d 个被 .gitignore 忽略的文件，保留不删", w.Path, st.Ignored)
		}
	}
	// The rollback has no human confirmation: any outside process, unknown
	// table or running setup keeps the directory for the user to inspect. Run
	// this before the archive and shared-link detach so a refusal leaves the
	// checkout exactly as it was.
	if err := checkRollbackWorktreeUse(w); err != nil {
		return err
	}
	// Do not let a capped caller (workspace / workspace-shell / readonly)
	// trigger unsandboxed repo archive hooks by intentionally failing a
	// `--worktree` launch after creation (D76).
	cap, capErr := callerTaskCapReadOnly()
	if capErr != nil {
		return fmt.Errorf("回滚：无法校验调用方权限，保留工作树 %s：%w", w.Path, capErr)
	}
	if cap.limit == "" || cap.limit == AutonomyFull {
		if err := worktreesetup.BeforeRemove(w.Path); err != nil {
			return err
		}
		// The archive can take time. A setup or outside process that appeared
		// while it ran needs the same refusal before any shared links are detached.
		if err := checkRollbackWorktreeUse(w); err != nil {
			return err
		}
	}
	if err := w.detachShared(); err != nil {
		return err
	}
	if _, err := gitx.Run(context.Background(), w.Repo, nil, "worktree", "remove", "--force", w.Path); err != nil {
		if _, statErr := os.Lstat(w.Path); statErr == nil {
			return fmt.Errorf("回滚：工作树 %s 没能删除：%v", w.Path, err)
		}
	}
	releaseErr := worktreesetup.Release(w.Path)
	// WT-RB: only the branch as this start created it; work committed on it
	// since, or a checkout elsewhere, keeps it.
	var branchErr error
	kept, err := gitx.DeleteCreatedBranchFor(context.Background(), w.Repo, w.Branch, w.BaseCommit, w.CheckoutID)
	if err != nil {
		branchErr = fmt.Errorf("回滚：分支 %s 没能删除：%v", w.Branch, err)
	} else if kept != "" {
		branchErr = fmt.Errorf("回滚：%s", kept)
	}
	return errors.Join(releaseErr, branchErr)
}

func (w *TaskWorktree) detachShared() error {
	if _, err := os.Lstat(w.Path); errors.Is(err, os.ErrNotExist) {
		return nil // only the registration remains
	}
	if err := gitx.CheckWorktreeID(w.Path, w.CheckoutID); err != nil {
		return err
	}
	if err := worktreesetup.DetachSharedLinks(w.Path); err != nil {
		return err
	}
	return gitx.CheckWorktreeID(w.Path, w.CheckoutID)
}

func checkRollbackWorktreeUse(w *TaskWorktree) error {
	path := w.Path
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err := checkReusableWorktree(w); err != nil {
			return fmt.Errorf("回滚保留工作树 %s：%w", path, err)
		}
	}
	if busy, busyErr := worktreesetup.Busy(path); busy || busyErr != nil {
		return fmt.Errorf("回滚保留工作树 %s：初始化仍在进行或状态未知", path)
	}
	agents, others, occErr := checkWorktreeOccupants(context.Background(), path, nil)
	if len(agents) > 0 || len(others) > 0 || occErr != nil {
		return fmt.Errorf("回滚保留工作树 %s：里面还有进程或占用未知，未自动删除", path)
	}
	return nil
}

// ErrCheckRunning reports that a task's Argo check (a race member's or an
// ordinary task's --check) is still running; send/--again must wait so the
// check never shares the checkout with a new CLI round.
var ErrCheckRunning = errors.New("Argo 复核命令还在运行")

// projectAdopted reports whether any Project recorded path as an adopted
// external worktree (the worktree page's 「接管」). Such a checkout is never
// deleted by Argo, exactly like a task's own --adopt-worktree record. A store
// that cannot be read is an error, so the caller refuses instead of guessing.
func projectAdopted(path string) (bool, error) {
	store, err := workspace.Open()
	if err != nil {
		return false, err
	}
	adopted, err := store.AdoptedWorktreePaths()
	if err != nil {
		return false, err
	}
	return adopted[paths.Canonical(path)], nil
}

type checkClaim struct {
	id   string
	root string
}

// checkCheckoutRoot resolves the canonical checkout root for check overlap
// comparisons. Callers invoke this only for unsettled checks so vanished
// directories of settled tasks never cause extra work or errors.
func checkCheckoutRoot(dir, recordedWriteRoot string) string {
	if recordedWriteRoot != "" {
		if canon := SessionDir(recordedWriteRoot); canon != "" {
			return canon
		}
		return filepath.Clean(recordedWriteRoot)
	}
	if dir == "" {
		return ""
	}
	phys := SessionDir(dir)
	if phys == "" {
		phys = filepath.Clean(dir)
	}
	if root, err := checkoutWriteRoot(phys); err == nil && root != "" {
		return root
	}
	return phys
}

func taskCheckRoot(t TaskMeta) string {
	return checkCheckoutRoot(t.Workdir, t.WriteRoot)
}

func newCheckClaim(t TaskMeta) checkClaim {
	return checkClaim{id: t.ID, root: taskCheckRoot(t)}
}

func checkRootOverlapsTask(checkRoot string, next TaskMeta) bool {
	if checkRoot == "" {
		return false
	}
	if pathsOverlap(checkRoot, taskCheckRoot(next)) {
		return true
	}
	if next.Autonomy != AutonomyReadonly {
		for _, dir := range next.AddDirs {
			if pathsOverlap(checkRoot, checkCheckoutRoot(dir, "")) {
				return true
			}
		}
	}
	return false
}

func matchingCheckClaim(claims []checkClaim, next TaskMeta) string {
	if len(claims) == 0 {
		return ""
	}
	nextRoot := taskCheckRoot(next)
	var addRoots []string
	if next.Autonomy != AutonomyReadonly && len(next.AddDirs) > 0 {
		addRoots = make([]string, 0, len(next.AddDirs))
		for _, dir := range next.AddDirs {
			addRoots = append(addRoots, checkCheckoutRoot(dir, ""))
		}
	}
	for _, c := range claims {
		if c.root == "" {
			continue
		}
		if pathsOverlap(c.root, nextRoot) {
			return c.id
		}
		for _, dir := range addRoots {
			if pathsOverlap(c.root, dir) {
				return c.id
			}
		}
	}
	return ""
}

// activeCheckForTask reports the ID of an ended task whose unsettled Argo check
// overlaps next's checkout, or empty when no check holds next.
func activeCheckForTask(tasks []TaskMeta, next TaskMeta) string {
	var claims []checkClaim
	for _, t := range tasks {
		if t.ID == next.ID || !t.Ended() || t.Worktree != nil && t.Worktree.RemovedAt != nil {
			continue
		}
		if !HasCheck(t) || CheckSettled(t) {
			continue
		}
		claims = append(claims, newCheckClaim(t))
	}
	return matchingCheckClaim(claims, next)
}

// checkWorktreeChecksIdle refuses to reuse path while any task working in an
// overlapping checkout has an Argo check in progress. CheckSettled also reports
// a vanished runner as settled, so a crashed check does not block continuation
// forever.
//
// A check that only waits for its slot would test the old code next to the
// new writer, so a continuation of the same task family may go ahead: those
// checks are returned, and the start cancels them once the continuation is
// really sent (cancelSupersededChecks, BG192-01/BG217-01). A queued check of
// another task in the checkout is not this continuation's to cancel.
func checkWorktreeChecksIdle(path, family string) ([]string, error) {
	tasks, err := ListTasks()
	if err != nil {
		return nil, err
	}
	return checkWorktreeChecksIdleTasks(tasks, TaskMeta{Workdir: path, Autonomy: AutonomyReadonly}, family)
}

func checkWorktreeChecksIdleTasks(tasks []TaskMeta, next TaskMeta, family string) ([]string, error) {
	var nextRoot string
	var addRoots []string
	resolved := false
	overlaps := func(t TaskMeta) bool {
		if !resolved {
			nextRoot = taskCheckRoot(next)
			if next.Autonomy != AutonomyReadonly && len(next.AddDirs) > 0 {
				addRoots = make([]string, 0, len(next.AddDirs))
				for _, dir := range next.AddDirs {
					addRoots = append(addRoots, checkCheckoutRoot(dir, ""))
				}
			}
			resolved = true
		}
		checkRoot := taskCheckRoot(t)
		if checkRoot == "" {
			return false
		}
		if pathsOverlap(checkRoot, nextRoot) {
			return true
		}
		for _, dir := range addRoots {
			if pathsOverlap(checkRoot, dir) {
				return true
			}
		}
		return false
	}
	var queued []string
	for _, t := range tasks {
		if t.ID == next.ID || t.Worktree != nil && t.Worktree.RemovedAt != nil {
			continue
		}
		if !HasCheck(t) || CheckSettled(t) {
			continue
		}
		if !overlaps(t) {
			continue
		}
		switch {
		case checkQueued(t.Check) && family != "" && firstNonEmpty(t.TaskID, t.ID) == family:
			queued = append(queued, t.ID)
		case checkQueued(t.Check):
			return nil, fmt.Errorf("%w：任务 %s 的复核在这个目录排队；取消它（argo task check cancel %s）或等它结束后再试", ErrCheckRunning, t.ID, t.ID)
		default:
			return nil, fmt.Errorf("%w：任务 %s 的检查还在运行；等检查结束后再试", ErrCheckRunning, t.ID)
		}
	}
	return queued, nil
}

// supersededChecksQueued checks, under the queue lock (no check is admitted
// meanwhile), that the checks a continuation will cancel still only wait.
func supersededChecksQueued(ids []string) error {
	for _, id := range ids {
		t, err := ReadTask(id)
		if err != nil {
			return err
		}
		if !checkQueued(t.Check) && !CheckSettled(t) {
			return fmt.Errorf("%w：任务 %s 的检查已经开始运行；等检查结束后再试", ErrCheckRunning, id)
		}
	}
	return nil
}

// cancelSupersededChecks cancels them once the continuation was sent.
func cancelSupersededChecks(ids []string) {
	for _, id := range ids {
		if _, err := cancelTaskCheck(id, "已续接（send/--again），排队中的复核取消（没有运行）"); err != nil && !errors.Is(err, ErrCheckNotQueued) {
			fmt.Fprintln(os.Stderr, "argo task: cancel superseded check:", err)
		}
	}
}

// checkReusableWorktree verifies that the recorded path still checks out the
// task's branch in the recorded repository.
func checkReusableWorktree(w *TaskWorktree) error {
	if w == nil {
		return nil
	}
	if w.RemovedAt != nil {
		return fmt.Errorf("任务的工作树已删除：%s；请用 --worktree 新建一个分支", w.Path)
	}
	info, err := os.Stat(w.Path)
	if err != nil {
		return fmt.Errorf("任务的工作树不存在：%s", w.Path)
	}
	if !info.IsDir() {
		return fmt.Errorf("任务的工作树不是目录：%s", w.Path)
	}
	want, err := filepath.EvalSymlinks(w.Path)
	if err != nil {
		return err
	}
	top := gitx.Toplevel(want)
	if top == "" {
		return fmt.Errorf("%s 不是 git 工作树", w.Path)
	}
	real, err := filepath.EvalSymlinks(top)
	if err != nil {
		return err
	}
	if real != want {
		return fmt.Errorf("任务的工作树路径已变化：%s", w.Path)
	}
	common := w.Repo // a bare primary is itself the common directory
	if repo, err := discover.Inspect(w.Repo); err == nil {
		common = repo.Common
	}
	// The primary checkout can be on the old branch after removal. It
	// must never stand in for the task's linked worktree.
	checkout, err := discover.Inspect(want)
	if err != nil || !checkout.Linked || !filepath.IsAbs(w.Repo) || !paths.SameDir(checkout.Common, common) {
		return fmt.Errorf("无法确认工作树 %s 属于登记仓库 %s", w.Path, w.Repo)
	}
	if !w.MatchesCheckoutPath(want, checkout.GitDir) {
		return fmt.Errorf("任务登记的工作树已被替换：%s", w.Path)
	}
	id, err := gitx.WorktreeIDFromDirs(want, checkout.GitDir, checkout.Common)
	if err != nil {
		return err
	}
	if w.CheckoutID != "" && w.CheckoutID != id {
		return fmt.Errorf("任务的工作树已被替换：%s", w.Path)
	}
	branch, err := taskWorktreeBranch(want)
	if err != nil {
		return fmt.Errorf("无法确认任务分支 %q：%w", w.Branch, err)
	}
	if branch != w.Branch {
		return fmt.Errorf("工作树 %s 当前分支为 %q，任务分支为 %q；请检出任务分支后重试", w.Path, branch, w.Branch)
	}
	if w.CheckoutID == "" {
		w.CheckoutID = id
	}
	return nil
}

// RemoveTaskWorktree deletes the checkout only when the task has ended, the
// worktree has no changes, its branch is already merged into base and no
// non-Git work would be lost. The branch itself is kept. o.Force acknowledges
// that files matched by .gitignore are deleted with the checkout;
// o.IgnoreProtection acknowledges the keep reasons a refusal listed.
func RemoveTaskWorktree(id string, o RemoveOptions) (TaskMeta, error) {
	if err := checkCallerFullAutonomyReadOnly("删除任务工作树"); err != nil {
		return TaskMeta{}, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return TaskMeta{}, err
	}
	if _, err := auth.authorizeTaskReadOnly(id); err != nil {
		return TaskMeta{}, err
	}
	return removeTaskWorktreeWithAuth(id, true, o, &auth)
}

// checkTaskWorktreeRemovable is the refusal list of `task worktree remove`:
// the task ended, the checkout exists and is clean and, when requireMerged,
// its branch is merged into base. A same-task race drops requireMerged for the
// losers (their branches are kept, never merged). Ignored files do not make a
// checkout dirty, so they are refused separately unless o.Force says the user
// confirmed losing them. Non-Git work is read from the same protection
// snapshot as the worktree manager; an unreadable snapshot always refuses.
func taskOwnCheckoutOverlapsWorktree(other TaskMeta, canonTarget string, bidirectional bool) bool {
	if canonTarget == "" || (other.Worktree != nil && other.Worktree.RemovedAt != nil) {
		return false
	}
	match := func(p string) bool {
		canon := paths.Canonical(p)
		if canon == "" {
			return false
		}
		if within(canonTarget, canon) {
			return true
		}
		return bidirectional && within(canon, canonTarget)
	}
	if other.Worktree != nil && match(other.Worktree.Path) {
		return true
	}
	if match(other.Workdir) {
		return true
	}
	if bidirectional && match(other.WriteRoot) {
		return true
	}
	return false
}

func taskAddDirsOverlapWorktree(other TaskMeta, canonTarget string, bidirectional bool) bool {
	if canonTarget == "" {
		return false
	}
	for _, dir := range other.AddDirs {
		canon := paths.Canonical(dir)
		if canon == "" {
			continue
		}
		if within(canonTarget, canon) {
			return true
		}
		if bidirectional && within(canon, canonTarget) {
			return true
		}
	}
	return false
}

// taskCheckOverlapsWorktree reports whether an ended task's unsettled Argo
// --check (which runs in other.Workdir, not other.AddDirs) overlaps canonTarget.
func taskCheckOverlapsWorktree(other TaskMeta, canonTarget string) bool {
	if !CheckInProgress(other) {
		return false
	}
	return taskOwnCheckoutOverlapsWorktree(other, canonTarget, true)
}

func taskUsesWorktreePath(other TaskMeta, target string) bool {
	if other.Ended() {
		if !CheckInProgress(other) {
			return false
		}
		return taskCheckOverlapsWorktree(other, paths.Canonical(target))
	}
	canonTarget := paths.Canonical(target)
	if canonTarget == "" {
		return false
	}
	writer := other.Autonomy != AutonomyReadonly
	if taskOwnCheckoutOverlapsWorktree(other, canonTarget, writer) {
		return true
	}
	return taskAddDirsOverlapWorktree(other, canonTarget, writer)
}

// TaskWorktreeUse describes one active, queued, or check-in-progress task that
// overlaps a canonical worktree path via its worktree, workdir, write root, or
// add-dirs. CheckBusy is true only when the task's own unsettled Argo --check
// overlaps the target path (never when matched solely through AddDirs).
type TaskWorktreeUse struct {
	Task      TaskMeta
	CheckBusy bool
}

type taskWorktreeMatcherEntry struct {
	task          TaskMeta
	liveOrQueued  bool
	checking      bool
	writer        bool
	worktreeCanon string
	workdirCanon  string
	writeRoot     string
	addDirs       []string
}

// TaskWorktreeMatcher indexes active, queued, and check-in-progress tasks once
// with canonicalized paths so callers can evaluate worktree overlap across many
// worktrees read-only without repeated EvalSymlinks calls.
type TaskWorktreeMatcher struct {
	entries []taskWorktreeMatcherEntry
}

// NewTaskWorktreeMatcher pre-filters and pre-canonicalizes active, queued, and
// check-in-progress tasks for read-only worktree usage queries.
func NewTaskWorktreeMatcher(tasks []TaskMeta) *TaskWorktreeMatcher {
	var entries []taskWorktreeMatcherEntry
	var canonCache map[string]string
	canonOf := func(raw string) string {
		if raw == "" {
			return ""
		}
		if v, ok := canonCache[raw]; ok {
			return v
		}
		v := paths.Canonical(raw)
		if canonCache == nil {
			canonCache = make(map[string]string, 16)
		}
		canonCache[raw] = v
		return v
	}
	for _, t := range tasks {
		liveOrQueued := TaskWorking(t) || t.Status == TaskQueued
		checking := CheckInProgress(t)
		if !liveOrQueued && !checking {
			continue
		}
		e := taskWorktreeMatcherEntry{
			task:         t,
			liveOrQueued: liveOrQueued,
			checking:     checking,
			writer:       t.Autonomy != AutonomyReadonly,
		}
		if t.Worktree == nil || t.Worktree.RemovedAt == nil {
			if t.Worktree != nil && t.Worktree.Path != "" {
				e.worktreeCanon = canonOf(t.Worktree.Path)
			}
			if t.Workdir != "" {
				e.workdirCanon = canonOf(t.Workdir)
			}
			if t.WriteRoot != "" {
				e.writeRoot = canonOf(t.WriteRoot)
			}
		}
		if liveOrQueued && len(t.AddDirs) > 0 {
			e.addDirs = make([]string, 0, len(t.AddDirs))
			for _, d := range t.AddDirs {
				if canon := canonOf(d); canon != "" {
					e.addDirs = append(e.addDirs, canon)
				}
			}
		}
		entries = append(entries, e)
	}
	return &TaskWorktreeMatcher{entries: entries}
}

func (e taskWorktreeMatcherEntry) ownOverlaps(canonTarget string, bidirectional bool) bool {
	if canonTarget == "" {
		return false
	}
	match := func(canon string) bool {
		if canon == "" {
			return false
		}
		if within(canonTarget, canon) {
			return true
		}
		return bidirectional && within(canon, canonTarget)
	}
	if match(e.worktreeCanon) || match(e.workdirCanon) {
		return true
	}
	return bidirectional && match(e.writeRoot)
}

func (e taskWorktreeMatcherEntry) addDirsOverlap(canonTarget string, bidirectional bool) bool {
	if canonTarget == "" {
		return false
	}
	for _, canon := range e.addDirs {
		if within(canonTarget, canon) {
			return true
		}
		if bidirectional && within(canon, canonTarget) {
			return true
		}
	}
	return false
}

// MatchCanon returns all indexed active/queued/checking tasks that overlap the
// already-canonicalized worktree path canonTarget, matching taskUsesWorktreePath
// and taskCheckOverlapsWorktree semantics read-only.
func (m *TaskWorktreeMatcher) MatchCanon(canonTarget string) []TaskWorktreeUse {
	if m == nil || canonTarget == "" || len(m.entries) == 0 {
		return nil
	}
	var out []TaskWorktreeUse
	for _, e := range m.entries {
		if e.task.Ended() || !e.liveOrQueued {
			if e.checking && e.ownOverlaps(canonTarget, true) {
				out = append(out, TaskWorktreeUse{Task: e.task, CheckBusy: true})
			}
			continue
		}
		ownMatch := e.ownOverlaps(canonTarget, e.writer)
		addMatch := !ownMatch && e.addDirsOverlap(canonTarget, e.writer)
		if !ownMatch && !addMatch {
			continue
		}
		checkBusy := e.checking && e.ownOverlaps(canonTarget, true)
		out = append(out, TaskWorktreeUse{Task: e.task, CheckBusy: checkBusy})
	}
	return out
}

// reconcileWorktreeSiblingTasks lists tasks and refreshes overlapping non-ended,
// non-queued siblings BEFORE acquiring withTaskLock(t.ID) so withTaskLock(other.ID)
// is never nested inside withTaskLock(t.ID).
func reconcileWorktreeSiblingTasks(t TaskMeta, path string) ([]TaskMeta, error) {
	tasks, err := ListTasks()
	if err != nil {
		return nil, fmt.Errorf("检查工作树占用失败：%v", err)
	}
	if tasks == nil {
		tasks = []TaskMeta{}
	}
	for i := range tasks {
		other := tasks[i]
		if other.ID == "" || other.ID == t.ID || other.Ended() || other.Status == TaskQueued {
			continue
		}
		if !taskUsesWorktreePath(other, path) {
			continue
		}
		if fresh, err := RefreshTask(other.ID); err == nil {
			tasks[i] = fresh
		} else if errors.Is(err, os.ErrNotExist) {
			tasks[i].ID = ""
		} else {
			var incomplete taskCleanupIncompleteError
			if errors.As(err, &incomplete) && !fresh.Ended() {
				tasks[i] = fresh
			}
		}
	}
	return tasks, nil
}

// checkWorktreeSiblingTasks refuses removing a checkout while any other task
// sharing that directory is still queued/starting/running or has a queued or
// running Argo --check. When tasks is nil, ListTasks is read fresh (and fails
// closed on error) so removeTaskWorktree re-verifies under LockWorktreeMutation.
func checkWorktreeSiblingTasks(t TaskMeta, path string, tasks []TaskMeta) error {
	return checkWorktreeSiblingTasksMode(t, path, tasks, true)
}

func checkWorktreeSiblingTasksMode(t TaskMeta, path string, tasks []TaskMeta, refresh bool) error {
	if tasks == nil {
		var err error
		if tasks, err = ListTasks(); err != nil {
			return fmt.Errorf("检查工作树占用失败：%v", err)
		}
	}
	canonTarget := paths.Canonical(path)
	var live []string
	for _, other := range tasks {
		if other.ID == "" || other.ID == t.ID || (other.Ended() && !CheckInProgress(other)) {
			continue
		}
		if !taskUsesWorktreePath(other, path) {
			continue
		}
		if refresh && !other.Ended() && other.Status != TaskQueued {
			if fresh, err := RefreshTask(other.ID); err == nil {
				other = fresh
			} else if errors.Is(err, os.ErrNotExist) {
				continue
			} else {
				var incomplete taskCleanupIncompleteError
				if errors.As(err, &incomplete) && !fresh.Ended() {
					other = fresh
				}
			}
		}
		if !other.Ended() {
			if taskUsesWorktreePath(other, path) {
				live = append(live, other.ID)
			}
			continue
		}
		if taskCheckOverlapsWorktree(other, canonTarget) {
			return fmt.Errorf("%w：工作树 %s 中任务 %s 的复核还在排队或运行，等复核结束后再删除工作树", ErrCheckRunning, path, other.ID)
		}
	}
	if len(live) > 0 {
		return fmt.Errorf("工作树 %s 仍被任务 %s 使用；先等它结束或 task stop", path, strings.Join(live, ", "))
	}
	return nil
}

func checkTaskWorktreeRemovable(ctx context.Context, t TaskMeta, requireMerged bool, o RemoveOptions, archived bool) error {
	return checkTaskWorktreeRemovableWith(ctx, t, requireMerged, o, archived, nil)
}

func checkTaskWorktreeRemovableWith(ctx context.Context, t TaskMeta, requireMerged bool, o RemoveOptions, archived bool, tasks []TaskMeta) error {
	return checkTaskWorktreeRemovableMode(ctx, t, requireMerged, o, archived, tasks, true)
}

func checkTaskWorktreeRemovableMode(ctx context.Context, t TaskMeta, requireMerged bool, o RemoveOptions, archived bool, tasks []TaskMeta, refreshSiblings bool) error {
	w := t.Worktree
	if w == nil {
		return errors.New("这个任务没有 Argo 工作树")
	}
	if w.Adopted {
		return fmt.Errorf("工作树 %s 是接管的已有工作树（--adopt-worktree），Argo 不删除它；需要时用 git worktree remove 自己删除", w.Path)
	}
	// The page's 「接管」 (2026-11-10) protects a worktree from every Argo
	// deletion path too, including task cleanup and race loser removal.
	if ok, err := projectAdopted(w.Path); err != nil {
		return fmt.Errorf("无法读取工作区接管记录，拒绝删除工作树 %s：%v", w.Path, err)
	} else if ok {
		return fmt.Errorf("工作树 %s 已在工作区接管（Argo 不删除）；需要时用 git worktree remove 自己删除", w.Path)
	}
	if !t.Ended() {
		return fmt.Errorf("任务仍为 %s；结束后才能删除工作树", t.Status)
	}
	if w.RemovedAt != nil {
		return fmt.Errorf("任务的工作树已经删除（%s）", w.RemovedAt.Format(time.RFC3339))
	}
	if _, err := os.Stat(w.Path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if !requireMerged {
				// A race loser whose checkout the user already removed has
				// nothing left to delete; refusing would make the race
				// permanently unpickable. git worktree remove accepts a
				// missing directory and drops the stale registration.
				return nil
			}
			return fmt.Errorf("工作树目录不存在：%s", w.Path)
		}
		return err
	}
	if err := checkReusableWorktree(w); err != nil {
		return err
	}
	if err := checkWorktreeSiblingTasksMode(t, w.Path, tasks, refreshSiblings); err != nil {
		return err
	}
	if err := checkWorktreeProtection(ctx, []string{w.Path}, o.IgnoreProtection); err != nil {
		return err
	}
	st, err := worktreesetup.ReadWorkTreeStatus(context.Background(), w.Path, 0, 5)
	if err != nil {
		return fmt.Errorf("读取工作树状态失败：%v", err)
	}
	if st.Tracked > 0 || (st.Untracked > 0 && !archived) {
		return fmt.Errorf("工作树有未提交改动，拒绝删除：%s", w.Path)
	}
	if st.Ignored > 0 && !o.Force {
		hint := strings.Join(st.IgnoredTop, "、")
		if st.Ignored > len(st.IgnoredTop) {
			hint += "…"
		}
		if hint != "" {
			hint = "（如 " + hint + "）"
		}
		entry := IgnoredWorktree{Task: t.ID, Path: w.Path, Ignored: st.Ignored, IgnoredSample: st.IgnoredTop}
		if t.Race != nil {
			entry.Member = t.Race.Member
		}
		return &IgnoredFilesError{
			Msg:   fmt.Sprintf("工作树包含 %d 个被 .gitignore 忽略的文件%s，删除后无法恢复；确认删除请加 --force", st.Ignored, hint),
			Files: []IgnoredWorktree{entry},
		}
	}
	// An Argo --check is a live use of the checkout even after the task itself
	// ended. CheckSettled is the reuse semantics; deletion refuses every check
	// that can still run.
	if CheckInProgress(t) {
		return fmt.Errorf("%w：任务 %s 的复核还在排队或运行，等复核结束后再删除工作树", ErrCheckRunning, t.ID)
	}
	// A setup/init command writes into the checkout; force never covers it.
	if busy, busyErr := worktreesetup.Busy(w.Path); busy || busyErr != nil {
		if busyErr != nil {
			return fmt.Errorf("%w：%v", ErrWorktreeSetupUnknown, busyErr)
		}
		return fmt.Errorf("%w：等初始化结束再删除工作树", ErrWorktreeInitializing)
	}
	// Outside processes: Agent is always refused; normal/unknown needs the
	// separate --ignore-occupants confirmation (never --force alone).
	agents, others, occErr := checkWorktreeOccupants(ctx, w.Path, taskOccupantExclude(t))
	if len(agents) > 0 {
		return &WorktreeOccupantsError{Path: w.Path, Agents: agents}
	}
	if (len(others) > 0 || occErr != nil) && !o.IgnoreOccupants {
		return &WorktreeOccupantsError{Path: w.Path, Others: others, Unknown: occErr}
	}
	if err := checkNoTerminalsIn(w.Path); err != nil {
		return err
	}
	if !requireMerged {
		return nil
	}
	// "Merged into base" means the base ref as it is now, not only the
	// commit the branch started from (a later merge advances the base).
	baseCommit := w.BaseCommit
	if w.Base != "" {
		if sha, err := gitTrim(w.Repo, "rev-parse", "--verify", "--quiet", "--end-of-options", resolveBaseRef(w.Repo, w.Base)+"^{commit}"); err == nil && sha != "" {
			baseCommit = sha
		}
	}
	if _, err := gitTrim(w.Repo, "merge-base", "--is-ancestor", "--end-of-options", "refs/heads/"+w.Branch, baseCommit); err != nil {
		return fmt.Errorf("分支 %s 尚未合入 base %s，拒绝删除工作树", w.Branch, w.Base)
	}
	return nil
}

func removeTaskWorktree(id string, requireMerged bool, o RemoveOptions) (TaskMeta, error) {
	return removeTaskWorktreeWithAuth(id, requireMerged, o, nil)
}

// releaseGoneWorktree forgets a deleted checkout's port allocation and setup
// logs idempotently. It only acts when the directory is definitively gone, so
// a live checkout is never released here.
func releaseGoneWorktree(path string) error {
	if path == "" {
		return nil
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return worktreesetup.Release(path)
}

func removeTaskWorktreeWithAuth(id string, requireMerged bool, o RemoveOptions, auth *taskTeamAuth) (TaskMeta, error) {
	var out TaskMeta
	first, err := ReadTask(id)
	if err != nil {
		return out, err
	}
	if err := auth.authorizeRun("task", id, first.Run); err != nil {
		return out, err
	}
	if first.Worktree == nil {
		return out, checkTaskWorktreeRemovable(context.Background(), first, requireMerged, o, false)
	}
	// Follow the global lock hierarchy (LockWorktreeMutation -> withQueueLock
	// -> withTaskLock). Run pre-archive checks and user archive scripts under
	// LockWorktreeMutation without holding withQueueLock or withTaskLock(id) so
	// archive hooks cannot stall the global queue or deadlock on argo task CLI
	// calls, then take withQueueLock -> sibling refresh -> withTaskLock(id) for
	// the post-archive recheck and forced removal.
	unlock, err := LockWorktreeMutation(first.Worktree.Repo)
	if err != nil {
		return out, err
	}
	defer unlock()
	pre, err := ReadTask(id)
	if err != nil {
		return out, err
	}
	if err := auth.authorizeRun("task", id, pre.Run); err != nil {
		return out, err
	}
	if pre.Worktree != nil && pre.Worktree.Repo != first.Worktree.Repo {
		return out, errors.New("任务的工作树记录在删除期间发生变化，请重试")
	}
	var cleanupErr error
	if err := checkTaskWorktreeRemovable(context.Background(), pre, requireMerged, o, false); err != nil {
		// The caller passed authorization, but the task refused removal (for
		// example the directory is already gone or was removed outside Argo).
		// Release a vanished checkout's stale port row idempotently; Release
		// itself refuses while its setup is still running.
		if pre.Worktree != nil {
			cleanupErr = releaseGoneWorktree(pre.Worktree.Path)
		}
		return out, errors.Join(err, cleanupErr)
	}
	w := pre.Worktree
	// A previous removal may have deleted the directory but failed to release
	// its port segment, or the checkout may have been removed outside Argo
	// (git worktree remove / rm -rf). Clean up idempotently in both cases.
	cleanupErr = releaseGoneWorktree(w.Path)
	// BG2-02: the checks above judged a quiet checkout. The user may
	// resume the task or open a terminal there while the archive runs, so
	// HEAD, the status and live terminals are read again after it, right
	// before the forced removal.
	head, headErr := gitTrim(w.Path, "rev-parse", "--verify", "--quiet", "HEAD")
	if headErr != nil {
		// A race loser whose checkout the user already removed has no
		// HEAD to compare; checkQuietAfterArchive below accepts that the
		// directory is gone and the removal only drops the registration.
		if _, statErr := os.Stat(w.Path); !errors.Is(statErr, os.ErrNotExist) {
			return out, fmt.Errorf("无法读取 HEAD，保留不删：%v", headErr)
		}
	}
	cfg, _, cfgErr := worktreesetup.LoadConfig(w.Path)
	archives := strings.TrimSpace(cfg.Archive) != ""
	// The archive command runs before anything is deleted; a failure
	// keeps the worktree and is reported to the caller.
	if cfgErr != nil || archives {
		if err := worktreesetup.BeforeRemove(w.Path); err != nil {
			return out, err
		}
	}
	var releaseErr error
	var removed bool
	err = withQueueLock(func() error {
		// Reconcile overlapping sibling tasks under LockWorktreeMutation ->
		// withQueueLock BEFORE acquiring withTaskLock(id) so RefreshTask(other.ID)
		// never nests withTaskLock(other.ID) inside withTaskLock(id).
		var tasks []TaskMeta
		if _, statErr := os.Stat(w.Path); statErr == nil {
			var listErr error
			tasks, listErr = reconcileWorktreeSiblingTasks(pre, w.Path)
			if listErr != nil {
				return listErr
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		return withTaskLock(id, func() error {
			t, err := ReadTask(id)
			if err != nil {
				return err
			}
			if err := auth.authorizeRun("task", id, t.Run); err != nil {
				return err
			}
			if t.Worktree == nil {
				return checkTaskWorktreeRemovableMode(context.Background(), t, requireMerged, o, archives, tasks, false)
			}
			if t.Worktree.Repo != first.Worktree.Repo {
				return errors.New("任务的工作树记录在删除期间发生变化，请重试")
			}
			if !t.Ended() {
				return fmt.Errorf("任务仍为 %s；结束后才能删除工作树", t.Status)
			}
			if t.Worktree.RemovedAt != nil {
				return fmt.Errorf("任务的工作树已经删除（%s）", t.Worktree.RemovedAt.Format(time.RFC3339))
			}
			if err := checkQuietAfterArchiveWith(context.Background(), w.Path, head, archives, pre, &t, requireMerged, o, tasks, false); err != nil {
				return err
			}
			if t.Worktree.CheckoutID == "" {
				t.Worktree.CheckoutID = pre.Worktree.CheckoutID
			}
			// The archive command may create its own temporary files; the
			// cleanliness/merge checks above already ran, so force is limited to
			// whatever the archive itself produced.
			if err := t.Worktree.detachShared(); err != nil {
				return err
			}
			if _, err := gitx.Run(context.Background(), t.Worktree.Repo, nil, "worktree", "remove", "--force", t.Worktree.Path); err != nil {
				return fmt.Errorf("删除工作树失败：%v", err)
			}
			removed = true
			releaseErr = worktreesetup.Release(t.Worktree.Path)
			now := time.Now().UTC()
			t.Worktree.RemovedAt = &now
			out = t
			return writeTask(t)
		})
	})
	if !removed {
		return out, errors.Join(err, cleanupErr)
	}
	writeErr := err
	// All rounds sharing this checkout must remember its removal, even if
	// the same branch is later checked out at the same path. Keep the repo
	// lock, but release the individual task lock before updating siblings.
	var markErr error
	if writeErr == nil {
		_, markErr = MarkWorktreeRemoved(out.Worktree.Path)
	}
	return out, errors.Join(writeErr, markErr, releaseErr, cleanupErr)
}

// TerminalsIn lists the live terminals (ptyd) whose start or current
// directory is inside path. cmd/loomd sets it for every process (the CLI and
// serve read the same ptyd socket); nil means no terminal source.
var TerminalsIn func(path string) ([]string, error)

func checkNoTerminalsIn(path string) error {
	if TerminalsIn == nil {
		return nil
	}
	names, err := TerminalsIn(path)
	if err != nil {
		return fmt.Errorf("无法读取运行中的终端，拒绝删除工作树：%v", err)
	}
	if len(names) > 0 {
		return fmt.Errorf("工作树里还有运行中的终端（%s），拒绝删除：%s", strings.Join(names, "、"), path)
	}
	return nil
}

// checkQuietAfterArchive refuses when, since the checks before the archive,
// HEAD moved, a tracked file changed, or a terminal opened in the checkout.
// New untracked files refuse too unless an archive command ran: those may
// be its own output (worktree setup's documented contract), like ignored
// files, which stay covered by force.
func checkQuietAfterArchive(ctx context.Context, path, head string, archived bool, t TaskMeta, requireMerged bool, o RemoveOptions) error {
	return checkQuietAfterArchiveWith(ctx, path, head, archived, t, nil, requireMerged, o, nil, true)
}

func checkQuietAfterArchiveWith(ctx context.Context, path, head string, archived bool, prev TaskMeta, freshPtr *TaskMeta, requireMerged bool, o RemoveOptions, tasks []TaskMeta, refreshSiblings bool) error {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		// Already gone (a race loser the user removed by hand): nothing in
		// it can be lost, the removal only drops the registration.
		return nil
	}
	now, err := gitTrim(path, "rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		return fmt.Errorf("归档后无法读取 HEAD，保留不删：%v", err)
	}
	if now != head {
		return fmt.Errorf("归档期间工作树有了新提交（%.8s → %.8s），保留不删：%s", head, now, path)
	}
	var fresh TaskMeta
	if freshPtr != nil {
		fresh = *freshPtr
	} else {
		var err error
		fresh, err = ReadTask(prev.ID)
		if err != nil {
			return fmt.Errorf("归档后读取任务记录失败，保留不删：%v", err)
		}
	}
	w := fresh.Worktree
	if w == nil || filepath.Clean(w.Path) != filepath.Clean(path) ||
		w.Repo != prev.Worktree.Repo || w.Branch != prev.Worktree.Branch ||
		w.GitDir != "" && prev.Worktree.GitDir != "" && w.GitDir != prev.Worktree.GitDir ||
		w.CheckoutID != "" && w.CheckoutID != prev.Worktree.CheckoutID {
		return fmt.Errorf("归档期间任务的工作树记录变了，保留不删：%s", path)
	}
	wCopy := *w
	wCopy.CheckoutID = prev.Worktree.CheckoutID
	fresh.Worktree = &wCopy
	// Re-apply the complete refusal set: setup, check, occupants, protection,
	// status, merge and task identity. The archived flag allows the archive
	// command's own untracked output, exactly as the pre-archive check does not.
	return checkTaskWorktreeRemovableMode(ctx, fresh, requireMerged, o, archived, tasks, refreshSiblings)
}

// MarkWorktreeRemoved records that an explicitly removed (or pruned) checkout
// is gone. It matches task records by the worktree path and returns the ids it
// changed, so race views (which derive worktreeRemoved from the task record)
// and task cards agree with the directory state.
func MarkWorktreeRemoved(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	clean := filepath.Clean(path)
	tasks, err := ListTasks()
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, t := range tasks {
		if t.Worktree == nil || filepath.Clean(t.Worktree.Path) != clean || t.Worktree.RemovedAt != nil {
			continue
		}
		err := withTaskLock(t.ID, func() error {
			cur, err := ReadTask(t.ID)
			if err != nil {
				return err
			}
			if cur.Worktree == nil || filepath.Clean(cur.Worktree.Path) != clean || cur.Worktree.RemovedAt != nil {
				return nil
			}
			if _, err := os.Lstat(clean); !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("无法确认工作树已删除，保留任务记录：%s", clean)
			}
			now := time.Now().UTC()
			cur.Worktree.RemovedAt = &now
			return writeTask(cur)
		})
		if err != nil {
			return ids, err
		}
		ids = append(ids, t.ID)
	}
	return ids, nil
}
