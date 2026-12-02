package providers

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

func gitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, b)
	}
	return strings.TrimSpace(string(b))
}

func newGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitFixture(t, dir, "init", "-q")
	gitFixture(t, dir, "commit", "--allow-empty", "-qm", "base")
	return dir
}

func TestTaskWorktreeCreateRefusesExistingBranchAndRemovesSafely(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/work", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(plan.Repo))
	want := filepath.Join(root, filepath.Base(plan.Repo)+"-"+hex.EncodeToString(sum[:])[:8], "feat-work")
	if plan.Path != want || plan.Base != "HEAD" || plan.BaseCommit == "" {
		t.Fatalf("plan: %+v want %s", plan, want)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(plan.Path, ".git")); err != nil {
		t.Fatalf("worktree: %v", err)
	}
	if _, err := planTaskWorktree(repo, "feat/work", "HEAD", root); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("existing branch: %v", err)
	}
	// The task records the worktree and is finished.
	meta := TaskMeta{ID: "wt-task", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")

	// 1) A running task cannot lose its checkout.
	running := meta
	running.ID, running.Status, running.Finished = "wt-running", TaskRunning, nil
	writeTaskFixture(t, running, "still running")
	if _, err := RemoveTaskWorktree(running.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "结束") {
		t.Fatalf("running removal: %v", err)
	}
	// 2) A dirty worktree is refused.
	if err := os.WriteFile(filepath.Join(plan.Path, "dirty.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "未提交改动") {
		t.Fatalf("dirty removal: %v", err)
	}
	if err := os.Remove(filepath.Join(plan.Path, "dirty.txt")); err != nil {
		t.Fatal(err)
	}
	// 3) An unmerged branch is refused.
	gitFixture(t, plan.Path, "commit", "--allow-empty", "-qm", "work")
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "尚未合入") {
		t.Fatalf("unmerged removal: %v", err)
	}
	// Merged and clean: removal succeeds, the branch stays.
	gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge work", plan.Branch)
	removed, err := RemoveTaskWorktree(meta.ID, RemoveOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if removed.Worktree.RemovedAt == nil {
		t.Fatal("removed_at not recorded")
	}
	if _, err := os.Stat(plan.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if out := gitFixture(t, repo, "branch", "--list", plan.Branch); out == "" {
		t.Fatal("branch was deleted")
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "已经") {
		t.Fatalf("second removal: %v", err)
	}
}

func TestTaskWorktreeIgnoredFilesNeedConfirmation(t *testing.T) {
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env.local\nnode_modules/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "ignore")
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/ignored", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "wt-ignored", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")

	_, err = RemoveTaskWorktree(meta.ID, RemoveOptions{})
	if err == nil || !strings.Contains(err.Error(), "被 .gitignore 忽略") || !strings.Contains(err.Error(), ".env.local") {
		t.Fatalf("ignored removal without confirmation: %v", err)
	}
	var ignored *IgnoredFilesError
	if !errors.As(err, &ignored) || len(ignored.Files) != 1 {
		t.Fatalf("refusal is not structured: %#v", err)
	}
	if f := ignored.Files[0]; f.Task != meta.ID || f.Path != plan.Path || f.Ignored != 1 || strings.Join(f.IgnoredSample, ",") != ".env.local" {
		t.Fatalf("structured refusal = %+v", f)
	}
	if _, err := os.Stat(filepath.Join(plan.Path, ".env.local")); err != nil {
		t.Fatal("ignored file disappeared on refusal")
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true}); err != nil {
		t.Fatalf("confirmed removal: %v", err)
	}
	if _, err := os.Stat(plan.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
}

func TestAutomaticRollbackKeepsAWorktreeWithIgnoredFiles(t *testing.T) {
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env.local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "ignore")
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/rollback", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err = rollbackTaskWorktree(plan)
	if err == nil || !strings.Contains(err.Error(), "保留不删") {
		t.Fatalf("rollback with ignored files: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(plan.Path, ".env.local")); statErr != nil {
		t.Fatal("automatic rollback deleted an ignored file")
	}
}

func TestTaskWorktreeFailedAddKeepsABranchAnotherStartOwns(t *testing.T) {
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	// A start plans the branch while it is free, then a concurrent start
	// creates the branch first. The stale plan's add fails; its cleanup must
	// not delete the branch that now belongs to the other start.
	plan, err := planTaskWorktree(repo, "shared", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "branch", "shared", plan.BaseCommit)
	if err := createTaskWorktree(plan); err == nil {
		t.Fatal("create should fail: the branch now exists")
	}
	if sha := gitFixture(t, repo, "rev-parse", "--verify", "refs/heads/shared"); sha == "" {
		t.Fatal("the failed add deleted a branch it did not create")
	}
}

func TestStartTaskHoldsTheWorktreeMutationLock(t *testing.T) {
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "true", 0)
	unlock, err := LockWorktreeMutation(e.repo)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		meta TaskMeta
		err  error
	}
	done := make(chan result, 1)
	go func() {
		meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Workdir: e.repo, Prompt: "实现导出", Worktree: "locktest"}, e.runner)
		done <- result{meta, err}
	}()
	select {
	case got := <-done:
		unlock()
		t.Fatalf("start did not wait for the worktree mutation lock: %+v", got.err)
	case <-time.After(300 * time.Millisecond):
	}
	if gitx.BranchExists(e.repo, "locktest") {
		unlock()
		t.Fatal("the branch was created while the mutation lock was held")
	}
	unlock()
	var got result
	select {
	case got = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("start did not resume after the lock was released")
	}
	if got.err != nil {
		t.Fatalf("start after unlock: %v", got.err)
	}
	t.Cleanup(func() {
		_ = StopTask(got.meta.ID)
		_, _ = WaitTasks([]string{got.meta.ID}, 10*time.Second)
	})
	if !gitx.BranchExists(e.repo, "locktest") {
		t.Fatal("the branch was not created after the lock was released")
	}
}

func TestTaskWorktreeReuseRequiresTheSameCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/reuse", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkReusableWorktree(plan); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("missing worktree: %v", err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := checkReusableWorktree(plan); err != nil {
		t.Fatalf("fresh worktree: %v", err)
	}
	now := time.Now()
	plan.RemovedAt = &now
	if err := checkReusableWorktree(plan); err == nil || !strings.Contains(err.Error(), "已删除") {
		t.Fatalf("removed worktree: %v", err)
	}
}

// FT111-01: without tasks.worktreeRoot a task checkout goes where the page
// puts it (workspace.WorktreeDest): repos/<repo>/worktrees/ beside a
// repos/<repo>/main checkout, else <repo>-worktrees/, one directory named
// TaskDir(branch). An explicit root keeps <root>/<repo>-<hash>/ with the
// same flat name.
func TestTaskWorktreeUsesThePageRule(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	sp := filepath.Join(base, "repos", "loom", "main")
	plain := filepath.Join(base, "code", "loom")
	sum := sha256.Sum256([]byte(sp))
	for _, c := range []struct{ repo, branch, root, want string }{
		{sp, "feat/x", "", filepath.Join(base, "repos", "loom", "worktrees", "feat-x")},
		{plain, "feat/x", "", filepath.Join(base, "code", "loom-worktrees", "feat-x")},
		{sp, "race/7/dscc", "", filepath.Join(base, "repos", "loom", "worktrees", "race-7-dscc")},
		{sp, "feat/x", "/cfg", filepath.Join("/cfg", "main-"+hex.EncodeToString(sum[:])[:8], "feat-x")},
	} {
		got, err := worktreeDest(c.repo, c.branch, c.root)
		if err != nil || got != c.want {
			t.Errorf("%s %s root=%q: %s %v, want %s", c.repo, c.branch, c.root, got, err, c.want)
		}
		if c.root == "" && got != workspace.WorktreeDest(c.repo, c.branch) {
			t.Errorf("%s: not the page's destination %s", got, workspace.WorktreeDest(c.repo, c.branch))
		}
	}
}

// FT111-01 end to end: `loomd task start --worktree` in a WorkspaceKit
// layout puts the worker under the workspace (so it reads the workspace's
// CLAUDE.md going up) and the sidebar names the checkout as the page does.
func TestTaskWorktreeLandsInTheWorkspace(t *testing.T) {
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "true", 0)
	ws := filepath.Join(t.TempDir(), "demo_workspace")
	repo := filepath.Join(ws, "repos", "loom", "main")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "init", "-q")
	gitFixture(t, repo, "commit", "--allow-empty", "-qm", "base")
	if err := os.WriteFile(filepath.Join(ws, "CLAUDE.md"), []byte("charter"), 0600); err != nil {
		t.Fatal(err)
	}
	meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Workdir: repo, Prompt: "x", Worktree: "feat/ws-rule"}, e.runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = WaitTasks([]string{meta.ID}, 10*time.Second) })
	real, _ := filepath.EvalSymlinks(ws)
	want := filepath.Join(real, "repos", "loom", "worktrees", "feat-ws-rule")
	if meta.Worktree == nil || meta.Worktree.Path != want || meta.Workdir != want {
		t.Fatalf("checkout: %+v %s, want %s", meta.Worktree, meta.Workdir, want)
	}
	c, err := discover.Inspect(want)
	if err != nil || c.Root().Worktree != workspace.TaskDir("feat/ws-rule") {
		t.Fatalf("sidebar task name: %+v %v", c.Root(), err)
	}
}

func TestTaskWorktreeConfiguredRootSeparatesSameNamedRepos(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Two different repositories whose last path element is both "main" must
	// not share <root>/main/<branch>.
	first := filepath.Join(t.TempDir(), "one", "main")
	second := filepath.Join(t.TempDir(), "two", "main")
	a, err := worktreeDest(first, "feat", root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := worktreeDest(second, "feat", root)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("same-named repos collide at %s", a)
	}
	for _, dest := range []string{a, b} {
		if filepath.Dir(filepath.Dir(dest)) != root {
			t.Fatalf("configured dest is not directly under %s: %s", root, dest)
		}
		if name := filepath.Base(filepath.Dir(dest)); !strings.HasPrefix(name, "main-") || len(name) != len("main-")+8 {
			t.Fatalf("repo directory lacks its 8-char path hash: %s", name)
		}
	}
	// The same real repository always maps to the same destination.
	again, err := worktreeDest(first, "feat", root)
	if err != nil || again != a {
		t.Fatalf("destination not stable: %s vs %s (%v)", again, a, err)
	}
}

// WT-RB: a start's rollback deletes its branch only as it created it; work
// committed on it in the meantime keeps the branch and says so.
func TestTaskWorktreeRollbackKeepsABranchWithNewWork(t *testing.T) {
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/rb", "HEAD", filepath.Join(t.TempDir(), "wt-root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "commit", "-q", "--allow-empty", "-m", "work")
	err = rollbackTaskWorktree(plan)
	if err == nil || !strings.Contains(err.Error(), "已不在创建时的提交") {
		t.Fatalf("rollback: %v", err)
	}
	if !gitx.BranchExists(repo, "feat/rb") {
		t.Fatal("the branch with new work was deleted")
	}
	if _, statErr := os.Stat(plan.Path); statErr == nil {
		t.Fatal("the worktree was left behind")
	}
}

// WF-FF: `task start --worktree` with the switch on fetches origin's default
// branch before it resolves the default base, fast-forwards the matching
// local branch and starts the new worktree from that new tip. The outcome is
// recorded on the task so the CLI can print it.
func TestTaskStartWorktreeFastForwardsTheLocalDefaultBranch(t *testing.T) {
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "true", 0)
	gitFixture(t, e.repo, "branch", "-m", "trunk")
	origin := filepath.Join(t.TempDir(), "origin.git")
	gitFixture(t, e.dir, "clone", "-q", "--bare", e.repo, origin)
	gitFixture(t, e.repo, "remote", "add", "origin", origin)
	gitFixture(t, e.repo, "fetch", "-q", "origin")
	gitFixture(t, e.repo, "remote", "set-head", "origin", "trunk")
	other := filepath.Join(t.TempDir(), "other")
	gitFixture(t, e.dir, "clone", "-q", origin, other)
	if err := os.WriteFile(filepath.Join(other, "later.txt"), []byte("y"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, other, "add", "-A")
	gitFixture(t, other, "commit", "-qm", "later")
	gitFixture(t, other, "push", "-q", "origin", "trunk")
	newer := gitFixture(t, other, "rev-parse", "HEAD")
	old := gitFixture(t, e.repo, "rev-parse", "trunk")

	if err := workspace.SetLocalMainFastForward(true); err != nil {
		t.Fatal(err)
	}
	meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Workdir: e.repo, Prompt: "x", Worktree: "feat/ff"}, e.runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = StopTask(meta.ID)
		_, _ = WaitTasks([]string{meta.ID}, 10*time.Second)
	})
	if ff := meta.FastForward; ff == nil || !ff.Updated || ff.Branch != "trunk" || ff.From != old || ff.To != newer {
		t.Fatalf("fast-forward on the task: %+v", meta.FastForward)
	}
	if got := gitFixture(t, e.repo, "rev-parse", "trunk"); got != newer {
		t.Fatalf("local trunk: %s, want %s", got, newer)
	}
	if meta.Worktree == nil {
		t.Fatal("no worktree recorded")
	}
	if got := gitFixture(t, meta.Worktree.Path, "rev-parse", "HEAD"); got != newer {
		t.Fatalf("the worktree started at %s, want the fast-forwarded %s", got, newer)
	}
}

func TestTaskWorktreeMutationLockKeyParity(t *testing.T) {
	repo := newGitRepo(t)
	wt := filepath.Join(t.TempDir(), "linked-wt")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/lockkey", wt)
	sub := filepath.Join(wt, "nested", "dir")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	linkWT := filepath.Join(t.TempDir(), "wt-symlink")
	if err := os.Symlink(wt, linkWT); err != nil {
		t.Fatal(err)
	}

	wantCommon, err := filepath.EvalSymlinks(filepath.Join(repo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	wantCommon = filepath.Clean(wantCommon)

	for name, dir := range map[string]string{
		"main":    repo,
		"linked":  wt,
		"subdir":  sub,
		"symlink": linkWT,
	} {
		if got := worktreeMutationLockKey(dir); got != wantCommon {
			t.Errorf("%s (%s): lock key = %q, want %q", name, dir, got, wantCommon)
		}
	}

	// Deleted/missing directory skips git spawns and keeps dir as key.
	missing := filepath.Join(t.TempDir(), "already-deleted")
	if got := worktreeMutationLockKey(missing); got != missing {
		t.Errorf("missing dir: lock key = %q, want %q", got, missing)
	}

	// Nested bare repo inside a worktree must resolve to itself, not the outer worktree.
	nestedBare := filepath.Join(repo, "sub", "nested.git")
	if err := os.MkdirAll(nestedBare, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, nestedBare, "init", "--bare", "-q")
	wantBare, err := filepath.EvalSymlinks(nestedBare)
	if err != nil {
		t.Fatal(err)
	}
	wantBare = filepath.Clean(wantBare)
	if got := worktreeMutationLockKey(nestedBare); got != wantBare {
		t.Errorf("nested bare repo: lock key = %q, want %q", got, wantBare)
	}

	// GIT_DIR override disables the fast path and falls back to git.
	otherRepo := newGitRepo(t)
	otherGitDir, err := filepath.EvalSymlinks(filepath.Join(otherRepo, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", otherGitDir)
	if gitWorktreeEnvClean() {
		t.Fatal("gitWorktreeEnvClean() must be false when GIT_DIR is set")
	}
	if got := worktreeMutationLockKey(wt); got != filepath.Clean(otherGitDir) {
		t.Errorf("with GIT_DIR override: lock key = %q, want %q", got, filepath.Clean(otherGitDir))
	}
}

func TestTaskWorktreeCheckReusableSymlinkAndRelativeGitdir(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "init", "-q")
	gitFixture(t, repo, "commit", "--allow-empty", "-qm", "base")

	wt := filepath.Join(base, "wt-rel")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/reuse", wt)

	// Rewrite .git file to use a relative gitdir: path, then access via a symlink
	// in a different temp directory so resolving symlinks BEFORE gitx.Dirs is essential.
	gitFile := filepath.Join(wt, ".git")
	raw, err := os.ReadFile(gitFile)
	if err != nil {
		t.Fatal(err)
	}
	target := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "gitdir:"))
	relTarget, err := filepath.Rel(wt, target)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gitFile, []byte("gitdir: "+relTarget+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	linkDir := filepath.Join(t.TempDir(), "wt-link")
	if err := os.Symlink(wt, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := checkReusableWorktree(&TaskWorktree{Path: linkDir}); err != nil {
		t.Fatalf("symlinked relative-gitdir worktree failed: %v", err)
	}

	// Subdirectory of worktree must fail with path-changed error.
	sub := filepath.Join(wt, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkReusableWorktree(&TaskWorktree{Path: sub}); err == nil || !strings.Contains(err.Error(), "路径已变化") {
		t.Fatalf("subdir reuse error = %v, want 路径已变化", err)
	}

	// Non-git directory must fail.
	nonGit := t.TempDir()
	if err := checkReusableWorktree(&TaskWorktree{Path: nonGit}); err == nil || !strings.Contains(err.Error(), "不是 git 工作树") {
		t.Fatalf("non-git reuse error = %v, want 不是 git 工作树", err)
	}
}
