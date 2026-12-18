package providers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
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
	primary := &TaskWorktree{Repo: repo, Path: repo, Branch: gitFixture(t, repo, "branch", "--show-current")}
	if err := checkReusableWorktree(primary); err == nil {
		t.Fatal("primary checkout accepted in place of a linked worktree")
	}
	// A tag with the same name must not change the recorded branch.
	gitFixture(t, repo, "tag", plan.Branch)
	if adopted, err := planAdoptedWorktree(gitx.RealPath(plan.Path), "HEAD"); err != nil || adopted.Branch != plan.Branch {
		t.Errorf("adopt with same-named tag: %+v %v", adopted, err)
	}
	t.Run("local gitdir", func(t *testing.T) {
		t.Setenv("GIT_DIR", ".git")
		if err := checkReusableWorktree(plan); err != nil {
			t.Fatalf("explicit local gitdir: %v", err)
		}
	})
	foreign := *plan
	foreign.Path = newGitRepo(t)
	gitFixture(t, foreign.Path, "checkout", "-qb", plan.Branch)
	if err := checkReusableWorktree(&foreign); err == nil || !strings.Contains(err.Error(), "登记仓库") {
		t.Errorf("another repository on the same branch name: %v", err)
	}
	t.Run("foreign common directory", func(t *testing.T) {
		t.Setenv("GIT_COMMON_DIR", filepath.Join(foreign.Path, ".git"))
		if err := checkReusableWorktree(plan); err == nil {
			t.Fatal("inherited GIT_COMMON_DIR redirected the checkout")
		}
	})
	gitFixture(t, plan.Path, "checkout", "--detach", "-q")
	if err := checkReusableWorktree(plan); err == nil || !strings.Contains(err.Error(), "detached HEAD") {
		t.Errorf("detached worktree: %v", err)
	}
	t.Run("foreign gitdir", func(t *testing.T) {
		t.Setenv("GIT_DIR", filepath.Join(foreign.Path, ".git"))
		if err := checkReusableWorktree(plan); err == nil {
			t.Fatal("inherited GIT_DIR hid the detached checkout")
		}
	})
	now := time.Now()
	plan.RemovedAt = &now
	if err := checkReusableWorktree(plan); err == nil || !strings.Contains(err.Error(), "已删除") {
		t.Fatalf("removed worktree: %v", err)
	}
}

func TestTaskWorktreeRemovalAppliesToEveryRound(t *testing.T) {
	if isolate(t) {
		return
	}
	first, wt := newRemovableTaskWorktree(t, "original")
	next := first
	next.ID, next.TaskID, next.Prev = "next", first.ID, first.ID
	writeTaskFixture(t, next, "more")

	gitFixture(t, wt.Path, "checkout", "-qb", "replacement")
	if _, err := RemoveTaskWorktree(first.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "replacement") {
		t.Fatalf("removal did not reject the other branch: %v", err)
	}
	gitFixture(t, wt.Path, "checkout", "-q", wt.Branch)
	if _, err := RemoveTaskWorktree(first.ID, RemoveOptions{}); err != nil {
		t.Fatal(err)
	}
	// Even the original branch and path no longer belong to these rounds.
	gitFixture(t, wt.Repo, "worktree", "add", "-q", wt.Path, wt.Branch)
	if _, err := AgainTask(next.ID, TaskSpec{}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "已删除") {
		t.Fatalf("retry after removal through an older round: %v", err)
	}
}

func TestTaskWorkdirRedirectWhileQueued(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	taskTestScript(t, filepath.Join(dir, "claude"), "exit 0")
	runner := testRunner(t, dir)
	holder := TaskMeta{ID: "holder", Status: TaskRunning, Autonomy: AutonomyReadonly, RunnerPID: os.Getpid(), Created: time.Now()}
	writeTaskFixture(t, holder, "hold")
	original := filepath.Join(gitx.RealPath(dir), "original")
	link := filepath.Join(dir, "link")
	if err := os.MkdirAll(filepath.Join(original, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(original, "sub"), link); err != nil {
		t.Fatal(err)
	}
	queued, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: link + "/..", Autonomy: AutonomyShell, Prompt: "work"}, runner)
	if err != nil || queued.Status != TaskQueued || queued.Workdir != original || queued.WriteRoot != original {
		t.Fatalf("queued in %q, write root %q, status %q: %v", queued.Workdir, queued.WriteRoot, queued.Status, err)
	}
	if err := os.Rename(original, original+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), original); err != nil {
		t.Fatal(err)
	}
	holder.Status = TaskDone
	writeTaskFixture(t, holder, "hold")
	done, err := waitTask(queued.ID, 10*time.Second)
	if err != nil || done.Status != TaskFailed || done.PID != 0 || !strings.Contains(done.Error, "工作目录已变化") {
		t.Fatalf("redirected launch: %s, pid=%d, %s, %v", done.Status, done.PID, done.Error, err)
	}
	if _, err := SendTask(done.ID, "more", runner); err == nil || !strings.Contains(err.Error(), "工作目录已变化") {
		t.Fatalf("send after redirection: %v", err)
	}
}

func TestAdoptedWorktreeRedirectWhileWaitingForDependency(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	taskTestScript(t, filepath.Join(e.dir, "claude"), "exit 0")
	a, b := filepath.Join(e.dir, "a"), filepath.Join(e.dir, "b")
	gitFixture(t, e.repo, "worktree", "add", "-qb", "one", a)
	gitFixture(t, e.repo, "worktree", "add", "-qb", "two", b)
	dep := TaskMeta{ID: "prerequisite", Status: TaskRunning, RunnerPID: os.Getpid(), Autonomy: AutonomyReadonly, Created: time.Now()}
	writeTaskFixture(t, dep, "first")
	queued, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: a, AdoptWorktree: true, Prompt: "second",
		Autonomy: AutonomyReadonly, After: []string{dep.ID}}, e.runner)
	if err != nil || queued.Status != TaskQueued || queued.QueueReason != QueueAfter {
		t.Fatalf("dependent: %s %s (%v)", queued.Status, queued.QueueReason, err)
	}
	// Move the branch to an existing checkout in the same repository.
	gitFixture(t, a, "checkout", "--detach", "-q")
	gitFixture(t, b, "checkout", "-q", "one")
	gitFixture(t, e.repo, "worktree", "move", a, a+".moved")
	gitFixture(t, e.repo, "worktree", "move", b, a)
	dep.Status = TaskDone
	dep.Coordination = &TaskCoordination{NativeComplete: true}
	dep.Report = &TaskReport{Status: "done", Summary: "ready", Verified: []VerifiedStep{{Cmd: "fixture", OK: true}}}
	writeTaskFixture(t, dep, "first")
	done, err := waitTask(queued.ID, 10*time.Second)
	if err != nil || done.Status != TaskFailed || done.PID != 0 || !strings.Contains(done.Error, "工作树已被替换") {
		t.Fatalf("redirected launch: %s pid=%d %s (%v)", done.Status, done.PID, done.Error, err)
	}
}

func TestTaskWorktreeReuseBarePrimary(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	bare, linked := filepath.Join(e.dir, "primary.git"), filepath.Join(e.dir, "linked")
	gitFixture(t, e.dir, "clone", "--local", "--bare", "-q", e.repo, bare)
	gitFixture(t, bare, "worktree", "add", "-q", "-b", "feat/adopt", linked)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "adopt", "true", 0)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "dscc", Workdir: linked, AdoptWorktree: true, Autonomy: AutonomyReadonly, Prompt: "read"}, e.runner))
	if done.Status != TaskDone {
		t.Fatalf("bare primary: status=%s err=%s", done.Status, done.Error)
	}
}

func TestTaskWorktreeAgainRejectsBranchDrift(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	const branch, other = "feat/again-original", "feat/again-other"
	wt := filepath.Join(gitx.RealPath(e.dir), "worktree")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", branch, wt)
	w, err := planAdoptedWorktree(wt, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	orig := TaskMeta{ID: "cancelled-round", CLI: "claude", Engine: "claude", SessionID: "native", Autonomy: AutonomyShell,
		Workdir: wt, WriteRoot: wt, Worktree: w, Status: TaskCancelled, Created: time.Now()}
	writeTaskFixture(t, orig, "work")
	raceCLI(t, filepath.Join(e.dir, "claude"), "again", "git branch --show-current > worker.txt", 0)
	gitFixture(t, wt, "checkout", "-qb", other)
	if repeated, err := AgainTask(orig.ID, TaskSpec{}, e.runner); err == nil || repeated.ID != "" || !strings.Contains(err.Error(), branch) || !strings.Contains(err.Error(), other) {
		if repeated.ID != "" {
			_, _ = waitTask(repeated.ID, 10*time.Second)
		}
		t.Fatalf("--again did not refuse with both branch names: id=%q err=%v", repeated.ID, err)
	}
	if sent, err := SendTask(orig.ID, "more", e.runner); err == nil || sent.ID != "" || !strings.Contains(err.Error(), branch) {
		t.Fatalf("send accepted a different checkout: id=%q err=%v", sent.ID, err)
	}
	if got := gitFixture(t, wt, "branch", "--show-current"); got != other {
		t.Fatalf("rejection switched the checkout to %q", got)
	}
	if _, err := os.Stat(filepath.Join(wt, "worker.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected task wrote in the checkout: %v", err)
	}

	// A new tip or uncommitted edits on the original branch are fine.
	gitFixture(t, wt, "checkout", "-q", branch)
	gitFixture(t, wt, "commit", "--allow-empty", "-qm", "registered branch work")
	if err := os.WriteFile(filepath.Join(wt, "local.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	done := tasker{t}.await(AgainTask(orig.ID, TaskSpec{}, e.runner))
	written, err := os.ReadFile(filepath.Join(wt, "worker.txt"))
	if done.Status != TaskDone || err != nil || strings.TrimSpace(string(written)) != branch {
		t.Fatalf("--again after restoring branch: status=%s branch=%q err=%v", done.Status, written, err)
	}
}

func TestTaskWorktreeRetryRechecksBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	const branch, other = "feat/retry", "feat/other"
	wt := filepath.Join(e.dir, "linked")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", branch, wt)
	t.Setenv("LOOM_TEST_TASK_RETRY_BASE", "1s")
	t.Setenv("ATTEMPTS", filepath.Join(e.dir, "attempts"))
	taskTestScript(t, filepath.Join(e.dir, "dscc"), `git branch --show-current >> "$ATTEMPTS"
if [ "$(wc -l < "$ATTEMPTS")" -eq 1 ]; then
  echo "API Error: 429 Too Many Requests" >&2
  exit 1
fi
echo recovered`)
	meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Workdir: wt, AdoptWorktree: true, Autonomy: AutonomyReadonly, Prompt: "read"}, e.runner)
	if err != nil {
		t.Fatal(err)
	}
	awaitTaskCondition(t, func() bool { return mustRead(t, meta.ID).RetryAt != nil })
	gitFixture(t, wt, "checkout", "-qb", other)
	done, err := waitTask(meta.ID, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if attempts, err := os.ReadFile(os.Getenv("ATTEMPTS")); err != nil || string(attempts) != branch+"\n" {
		t.Fatalf("worker launches by branch: %q %v", attempts, err)
	}
	if done.Status != TaskFailed || done.Attempts != 1 || done.RetryAt != nil || !strings.Contains(done.Error, other) {
		t.Fatalf("refused retry: status=%s attempts=%d retry_at=%v error=%q", done.Status, done.Attempts, done.RetryAt, done.Error)
	}
}

func TestTaskWorktreeAgainRechecksQueuedBranchAtLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	raceCLI(t, filepath.Join(e.dir, "claude"), "again", "git branch --show-current > worker.txt", 0)

	const branch = "feat/queued-original"
	const other = "feat/queued-other"
	wt := filepath.Join(e.dir, "worktree")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", branch, wt)
	base := gitFixture(t, e.repo, "rev-parse", "HEAD")
	worktree := &TaskWorktree{Repo: e.repo, Path: wt, Branch: branch, Base: "HEAD", BaseCommit: base}
	orig := TaskMeta{ID: "cancelled-round", CLI: "claude", Engine: "claude", Autonomy: AutonomyShell,
		Workdir: wt, WriteRoot: wt, Worktree: worktree, Status: TaskCancelled, Created: time.Now()}
	writeTaskFixture(t, orig, "work")

	holder := TaskMeta{ID: "holder", Status: TaskRunning, Autonomy: AutonomyReadonly, RunnerPID: os.Getpid(), Created: time.Now()}
	writeTaskFixture(t, holder, "hold")
	queued, err := AgainTask(orig.ID, TaskSpec{}, e.runner)
	if err != nil || queued.Status != TaskQueued || queued.QueueReason != QueueLimitTotal || queued.RunnerPID != 0 {
		t.Fatalf("--again was not queued behind the holder: status = %s, reason = %s, err = %v", queued.Status, queued.QueueReason, err)
	}
	gitFixture(t, wt, "checkout", "-qb", other)
	holder.Status = TaskDone
	writeTaskFixture(t, holder, "hold")
	done, err := waitTask(queued.ID, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if written, err := os.ReadFile(filepath.Join(wt, "worker.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("queued --again wrote on %q (read error %v)", strings.TrimSpace(string(written)), err)
	}
	if done.Status != TaskFailed || done.Outcome != OutcomeFailed || done.PID != 0 || !strings.Contains(done.Error, branch) || !strings.Contains(done.Error, other) {
		t.Fatalf("queued --again did not reject branch drift: status = %s, pid = %d, error = %q", done.Status, done.PID, done.Error)
	}
	if got := gitFixture(t, wt, "branch", "--show-current"); got != other {
		t.Fatalf("queued --again switched the checkout to %q", got)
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
	// in a different temp directory so the target is resolved from the real checkout.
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
	if err := checkReusableWorktree(&TaskWorktree{Repo: repo, Branch: "feat/reuse", Path: linkDir}); err != nil {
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

func TestTaskWorktreeRecreatedOnSameBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	meta, w := newRemovableTaskWorktree(t, "recreated")
	record := mustReadTask(t, meta.ID)
	if err := checkReusableWorktree(record.Worktree); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, w.Repo, "worktree", "remove", w.Path)
	gitFixture(t, w.Repo, "worktree", "add", "-q", w.Path, w.Branch)
	record = mustReadTask(t, meta.ID)
	if err := checkReusableWorktree(record.Worktree); err == nil {
		t.Error("queued task accepted the replacement")
	}
	record.Outcome = OutcomeReportedDone
	record.CheckSpec = &TaskCheckSpec{Source: CheckSourceTask, Command: ": > check-ran"}
	writeTaskFixture(t, record, "do work")
	runTaskCheck(record)
	if check := mustReadTask(t, meta.ID).Check; check == nil || check.State != checkError || !strings.Contains(check.Error, "已被替换") {
		t.Errorf("queued check on replacement: %+v", check)
	}
	if _, err := os.Stat(filepath.Join(w.Path, "check-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ran the check command in the replacement")
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil {
		t.Fatal("task cleanup removed the replacement")
	}
	if err := rollbackTaskWorktree(w); err == nil {
		t.Fatal("rollback accepted the replacement")
	}
	if _, err := MarkWorktreeRemoved(w.Path); err == nil || mustReadTask(t, meta.ID).Worktree.RemovedAt != nil {
		t.Error("late cleanup marked a live path removed")
	}
	if _, err := os.Stat(filepath.Join(w.Path, "f.txt")); err != nil {
		t.Fatalf("replacement not preserved: %v", err)
	}
}

func blockWorktreeSetupRelease(t *testing.T, wtPath string) {
	t.Helper()
	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
	abs, err := filepath.Abs(wtPath)
	if err != nil {
		t.Fatal(err)
	}
	canon := paths.Canonical(abs)
	sum := sha256.Sum256([]byte(canon))
	logDir := filepath.Join(stateDir, "worktree-setup", hex.EncodeToString(sum[:])[:16]+"-init.log")
	if err := os.MkdirAll(filepath.Join(logDir, "blocker"), 0700); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveTaskWorktreeRecordsRemovalWhenSetupReleaseFails(t *testing.T) {
	if isolate(t) {
		return
	}
	meta, w := newRemovableTaskWorktree(t, "release-fail")
	sibling := meta
	sibling.ID = "release-fail-sibling"
	siblingWT := *w
	sibling.Worktree = &siblingWT
	writeTaskFixture(t, sibling, "sibling round")

	blockWorktreeSetupRelease(t, w.Path)

	out, err := RemoveTaskWorktree(meta.ID, RemoveOptions{})
	if err == nil {
		t.Fatal("expected worktreesetup.Release error to be reported")
	}
	if _, statErr := os.Lstat(w.Path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("worktree path still exists after removal: %v", statErr)
	}
	if out.Worktree == nil || out.Worktree.RemovedAt == nil {
		t.Fatalf("returned task missing RemovedAt: %+v", out.Worktree)
	}
	if got := mustReadTask(t, meta.ID); got.Worktree == nil || got.Worktree.RemovedAt == nil {
		t.Fatalf("persisted task missing RemovedAt: %+v", got.Worktree)
	}
	if got := mustReadTask(t, sibling.ID); got.Worktree == nil || got.Worktree.RemovedAt == nil {
		t.Fatalf("sibling task missing RemovedAt: %+v", got.Worktree)
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "已经删除") {
		t.Fatalf("second RemoveTaskWorktree error = %v, want 已经删除", err)
	}
}

func TestRollbackTaskWorktreeDeletesBranchWhenSetupReleaseFails(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("GIT_AUTHOR_NAME", "t")
	t.Setenv("GIT_AUTHOR_EMAIL", "t@x")
	t.Setenv("GIT_COMMITTER_NAME", "t")
	t.Setenv("GIT_COMMITTER_EMAIL", "t@x")
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/rb-release-fail", "HEAD", filepath.Join(t.TempDir(), "wt-root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := plan.recordCheckout(); err != nil {
		t.Fatal(err)
	}
	if !gitx.BranchExists(repo, plan.Branch) {
		t.Fatalf("branch %s not created", plan.Branch)
	}
	blockWorktreeSetupRelease(t, plan.Path)

	err = rollbackTaskWorktree(plan)
	if err == nil {
		t.Fatal("expected rollback to report worktreesetup.Release error")
	}
	if _, statErr := os.Lstat(plan.Path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("rollback left worktree directory: %v", statErr)
	}
	if gitx.BranchExists(repo, plan.Branch) {
		t.Fatalf("rollback orphaned created branch %s after Release failure", plan.Branch)
	}

	// When both Release fails and the branch has a new commit (kept refusal),
	// both errors are joined while preserving the committed branch.
	keptPlan, err := planTaskWorktree(repo, "feat/rb-release-kept", "HEAD", filepath.Join(t.TempDir(), "wt-root-kept"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(keptPlan); err != nil {
		t.Fatal(err)
	}
	if err := keptPlan.recordCheckout(); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, keptPlan.Path, "commit", "--allow-empty", "-qm", "user work")
	blockWorktreeSetupRelease(t, keptPlan.Path)

	err = rollbackTaskWorktree(keptPlan)
	if err == nil || !strings.Contains(err.Error(), "回滚：") || !strings.Contains(err.Error(), "init.log") {
		t.Fatalf("rollback error = %v, want both Release error and kept branch refusal", err)
	}
	if !gitx.BranchExists(repo, keptPlan.Branch) {
		t.Fatalf("rollback deleted committed branch %s", keptPlan.Branch)
	}
}

func TestRunTaskCheckLegacyRecordGuardsWorktreeWhileQueued(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("removed and recreated with MarkWorktreeRemoved while queued", func(t *testing.T) {
		meta, w := newRemovableTaskWorktree(t, "chk-legacy-marked")
		writeTaskConfig(t, `{"tasks":{"checks":1,"admitGap":"0s"}}`)
		oldPoll := checkQueuePoll
		checkQueuePoll = 20 * time.Millisecond
		t.Cleanup(func() { checkQueuePoll = oldPoll })

		blockerDir := t.TempDir()
		blocker, gate := holdCheck(t, blockerDir, "chk-blocker-1", "running")
		blockerDone := startTaskTestCheck(t, blocker, gate)
		awaitTaskCondition(t, func() bool {
			_, err := os.Stat(filepath.Join(blockerDir, "running"))
			return err == nil
		})

		record := mustReadTask(t, meta.ID)
		record.Worktree.CheckoutID = "" // legacy/downgraded record
		record.Outcome = OutcomeReportedDone
		record.RunnerPID = os.Getpid()
		record.RunnerStart = ProcessStart(os.Getpid())
		record.CheckSpec = &TaskCheckSpec{Source: CheckSourceTask, Command: ": > check-ran"}
		writeTaskFixture(t, record, "do work")

		done := startTaskTestCheck(t, record, nil)
		awaitTaskCondition(t, func() bool {
			c := mustReadTask(t, meta.ID).Check
			return checkQueued(c)
		})

		gitFixture(t, w.Repo, "worktree", "remove", w.Path)
		if ids, err := MarkWorktreeRemoved(w.Path); err != nil || len(ids) != 1 || ids[0] != meta.ID {
			t.Fatalf("MarkWorktreeRemoved = (%v, %v), want [%s]", ids, err, meta.ID)
		}
		gitFixture(t, w.Repo, "worktree", "add", "-q", w.Path, w.Branch)

		if err := gate.Close(); err != nil {
			t.Fatal(err)
		}
		<-blockerDone
		<-done

		if check := mustReadTask(t, meta.ID).Check; check == nil || check.State != checkError || !strings.Contains(check.Error, "已删除") {
			t.Fatalf("check after queued MarkWorktreeRemoved = %+v, want checkError mentioning 已删除", check)
		}
		if _, err := os.Stat(filepath.Join(w.Path, "check-ran")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("check command ran in replacement worktree after MarkWorktreeRemoved")
		}
	})

	t.Run("removed and recreated without MarkWorktreeRemoved while queued", func(t *testing.T) {
		meta, w := newRemovableTaskWorktree(t, "chk-legacy-replaced")
		writeTaskConfig(t, `{"tasks":{"checks":1,"admitGap":"0s"}}`)
		oldPoll := checkQueuePoll
		checkQueuePoll = 20 * time.Millisecond
		t.Cleanup(func() { checkQueuePoll = oldPoll })

		blockerDir := t.TempDir()
		blocker, gate := holdCheck(t, blockerDir, "chk-blocker-2", "running")
		blockerDone := startTaskTestCheck(t, blocker, gate)
		awaitTaskCondition(t, func() bool {
			_, err := os.Stat(filepath.Join(blockerDir, "running"))
			return err == nil
		})

		record := mustReadTask(t, meta.ID)
		record.Worktree.CheckoutID = "" // legacy/downgraded record
		record.Outcome = OutcomeReportedDone
		record.RunnerPID = os.Getpid()
		record.RunnerStart = ProcessStart(os.Getpid())
		record.CheckSpec = &TaskCheckSpec{Source: CheckSourceTask, Command: ": > check-ran"}
		writeTaskFixture(t, record, "do work")

		done := startTaskTestCheck(t, record, nil)
		awaitTaskCondition(t, func() bool {
			c := mustReadTask(t, meta.ID).Check
			return checkQueued(c)
		})

		gitFixture(t, w.Repo, "worktree", "remove", w.Path)
		gitFixture(t, w.Repo, "worktree", "add", "-q", w.Path, w.Branch)

		if err := gate.Close(); err != nil {
			t.Fatal(err)
		}
		<-blockerDone
		<-done

		if check := mustReadTask(t, meta.ID).Check; check == nil || check.State != checkError || !strings.Contains(check.Error, "已被替换") {
			t.Fatalf("check after queued replacement = %+v, want checkError mentioning 已被替换", check)
		}
		if _, err := os.Stat(filepath.Join(w.Path, "check-ran")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("check command ran in replacement worktree")
		}
	})

	t.Run("already marked removed fails immediately before queueing", func(t *testing.T) {
		meta, w := newRemovableTaskWorktree(t, "chk-already-removed")
		writeTaskConfig(t, `{"tasks":{"checks":1,"admitGap":"0s"}}`)
		oldPoll := checkQueuePoll
		checkQueuePoll = 20 * time.Millisecond
		t.Cleanup(func() { checkQueuePoll = oldPoll })

		blockerDir := t.TempDir()
		blocker, gate := holdCheck(t, blockerDir, "chk-blocker-3", "running")
		blockerDone := startTaskTestCheck(t, blocker, gate)
		awaitTaskCondition(t, func() bool {
			_, err := os.Stat(filepath.Join(blockerDir, "running"))
			return err == nil
		})

		now := time.Now().UTC()
		record := mustReadTask(t, meta.ID)
		record.Worktree.RemovedAt = &now
		record.Outcome = OutcomeReportedDone
		record.RunnerPID = os.Getpid()
		record.RunnerStart = ProcessStart(os.Getpid())
		record.CheckSpec = &TaskCheckSpec{Source: CheckSourceTask, Command: ": > check-ran"}
		writeTaskFixture(t, record, "do work")

		// Must finish immediately even while blocker holds the only check slot.
		runTaskCheck(record)
		if check := mustReadTask(t, meta.ID).Check; check == nil || check.State != checkError || !strings.Contains(check.Error, "已删除") {
			t.Fatalf("check on already-removed worktree = %+v, want checkError mentioning 已删除", check)
		}
		if _, err := os.Stat(filepath.Join(w.Path, "check-ran")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("check command ran on already-removed worktree")
		}
		if err := gate.Close(); err != nil {
			t.Fatal(err)
		}
		<-blockerDone
	})
}

func TestTaskWorktreeSameNamedTagGuardsRemovalAndBaseResolution(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	gitFixture(t, repo, "branch", "-M", "main")
	c0 := gitFixture(t, repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "base.go"), []byte("package base // nolint\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "advance main")
	c1 := gitFixture(t, repo, "rev-parse", "HEAD")
	// Tag named "main" at the older commit c0 shadows refs/heads/main for unqualified refs
	// and makes `git symbolic-ref --short HEAD` output "heads/main".
	gitFixture(t, repo, "tag", "main", c0)

	if got := currentBranchRef(repo); got != "main" {
		t.Fatalf("currentBranchRef = %q, want main", got)
	}
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/x", "", root)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Base != "main" || plan.BaseCommit != c1 {
		t.Fatalf("implicit base plan = (%q, %s), want (main, %s)", plan.Base, plan.BaseCommit, c1)
	}
	explicit, err := planTaskWorktree(repo, "feat/x2", "main", root)
	if err != nil {
		t.Fatal(err)
	}
	if explicit.BaseCommit != c1 {
		t.Fatalf("explicit base plan commit = %s, want %s (branch tip, not tag %s)", explicit.BaseCommit, c1, c0)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plan.Path, "work.txt"), []byte("work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "unmerged work")
	// Same-named tag at base commit must not trick RemoveTaskWorktree into treating feat/x as merged.
	gitFixture(t, repo, "tag", "feat/x", c1)

	meta := TaskMeta{
		ID: "wt-tag-guard", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan,
		Status: TaskDone, Created: time.Now(),
	}
	writeTaskFixture(t, meta, "do work")
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "尚未合入 base") {
		t.Fatalf("unmerged branch with same-named tag at base: got %v, want 尚未合入 base refusal", err)
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatalf("unmerged worktree was deleted: %v", err)
	}

	// After merging refs/heads/feat/x into main, removal must resolve refs/heads/main
	// (not the older refs/tags/main at c0) and succeed.
	gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge feat/x", "refs/heads/feat/x")
	removed, err := RemoveTaskWorktree(meta.ID, RemoveOptions{})
	if err != nil {
		t.Fatalf("merged removal with same-named base tag at older commit failed: %v", err)
	}
	if removed.Worktree == nil || removed.Worktree.RemovedAt == nil {
		t.Fatalf("removed_at not recorded: %+v", removed.Worktree)
	}
	if _, err := os.Stat(plan.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("merged worktree still exists: %v", err)
	}

	// Adopted worktree, baseOf, InspectTaskDiffSource, taskGuard, and MergePreflight
	// must all resolve local branch "main" instead of refs/tags/main at c0.
	mainHead := gitFixture(t, repo, "rev-parse", "refs/heads/main")
	wtAdopted := filepath.Join(t.TempDir(), "adopted-wt")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/adopted", wtAdopted, "refs/heads/main")
	if err := os.WriteFile(filepath.Join(wtAdopted, "clean.go"), []byte("package clean\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, wtAdopted, "add", "-A")
	gitFixture(t, wtAdopted, "commit", "-qm", "adopted work")
	adoptedHead := gitFixture(t, wtAdopted, "rev-parse", "HEAD")

	adopted, err := planAdoptedWorktree(wtAdopted, "")
	if err != nil {
		t.Fatal(err)
	}
	if adopted.Base != "main" || adopted.BaseCommit != mainHead {
		t.Fatalf("planAdoptedWorktree = (%q, %s), want (main, %s)", adopted.Base, adopted.BaseCommit, mainHead)
	}
	if got := adopted.baseOf(); got != mainHead {
		t.Fatalf("baseOf = %s, want %s", got, mainHead)
	}
	diffSrc := InspectTaskDiffSource(context.Background(), adopted, &TaskReport{Commits: []string{adoptedHead}})
	if diffSrc.BaseCommit != mainHead || diffSrc.Status != "match" {
		t.Fatalf("InspectTaskDiffSource = %+v, want BaseCommit=%s Status=match", diffSrc, mainHead)
	}
	// Without BaseCommit, taskGuard uses merge-base(main, HEAD); resolving refs/tags/main
	// at c0 would falsely include c1's base.go `// nolint` hit.
	guard := taskGuard(&TaskWorktree{Repo: repo, Branch: "feat/adopted", Base: "main", Path: wtAdopted, Adopted: true})
	if guard.Error != "" || len(guard.Hits) != 0 {
		t.Fatalf("taskGuard with same-named base tag = %+v, want 0 hits", guard)
	}
	pf := MergePreflight([]BoardRow{{
		Family: "adopted-fam", Name: "adopted", State: TaskDone,
		Worktree: &BoardDiff{Repo: repo, Branch: "feat/adopted", Base: "main", Path: wtAdopted},
	}}, "")
	if !pf.Supported || len(pf.Rows) != 1 || pf.Rows[0].IntoCommit != mainHead || pf.Rows[0].Error != "" {
		t.Fatalf("MergePreflight with same-named base tag = %+v, want IntoCommit=%s", pf, mainHead)
	}
}

// Regression for starttask-loadtasklimits-orphans-worktree: when LoadTaskLimits
// fails (e.g. invalid tasks.limit or tasks.maxCPU in config.json), StartTaskSpec
// and StartRace must not leak a newly created git worktree, branch, or
// worktreesetup allocation/init state, must leave pre-existing worktrees
// untouched, and must allow retrying the same --worktree branch once fixed.
func TestStartTaskSpecInvalidTaskLimitsDoesNotOrphanWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name  string
		tasks map[string]any
		want  string
	}{
		{name: "limit_zero", tasks: map[string]any{"limit": 0}, want: "tasks.limit"},
		{name: "maxCPU_zero", tasks: map[string]any{"maxCPU": 0}, want: "tasks.maxCPU"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
			taskTestScript(t, filepath.Join(dir, "claude"), "exit 0")
			taskTestScript(t, filepath.Join(dir, "codex"), "exit 0")

			repo := newGitRepo(t)
			wtRoot := filepath.Join(dir, "worktrees")

			// Pre-existing worktree in the same repo must never be touched on failure.
			existingPath := filepath.Join(dir, "existing-wt")
			gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/preexisting", existingPath)
			existingMarker := filepath.Join(existingPath, "keep.txt")
			if err := os.WriteFile(existingMarker, []byte("keep\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			setupMarker := filepath.Join(dir, "setup-ran")
			t.Setenv("ORPHAN_TEST_SETUP_MARKER", setupMarker)
			if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
				Init: `printf ran > "$ORPHAN_TEST_SETUP_MARKER"`,
			}); err != nil {
				t.Fatal(err)
			}

			writeConfig := func(tasksCfg map[string]any) {
				t.Helper()
				var cfg map[string]any
				if err := json.Unmarshal([]byte(taskTestConfig), &cfg); err != nil {
					t.Fatal(err)
				}
				merged := map[string]any{"worktreeRoot": wtRoot}
				for k, v := range tasksCfg {
					merged[k] = v
				}
				cfg["tasks"] = merged
				b, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				configPath, err := ConfigPath()
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(configPath, b, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			writeConfig(tc.tasks)
			worktreesBefore := gitFixture(t, repo, "worktree", "list", "--porcelain")

			planned, err := planTaskWorktree(repo, "feat-orphan", "", wtRoot)
			if err != nil {
				t.Fatal(err)
			}

			// 1. StartTaskSpec with --worktree fails cleanly without creating worktree/branch/setup.
			if got, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyFull, Workdir: repo, Worktree: "feat-orphan", Prompt: "test",
			}, "/bin/false"); err == nil || got.ID != "" || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("StartTaskSpec with invalid limits = (%+v, %v), want error mentioning %q", got, err, tc.want)
			}
			if _, err := os.Stat(planned.Path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("orphaned worktree directory left behind at %s: %v", planned.Path, err)
			}
			if got := gitFixture(t, repo, "branch", "--list", "feat-orphan"); got != "" {
				t.Fatalf("orphaned branch left behind: %q", got)
			}
			if got := gitFixture(t, repo, "worktree", "list", "--porcelain"); got != worktreesBefore {
				t.Fatalf("git worktree list changed:\ngot:\n%s\nwant:\n%s", got, worktreesBefore)
			}
			if _, err := os.Stat(setupMarker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("worktreesetup init ran despite invalid task limits: %v", err)
			}
			if st, _ := worktreesetup.StatusForDir(planned.Path); st.State != worktreesetup.StateNone {
				t.Fatalf("worktreesetup allocation leaked: %+v", st)
			}

			// 2. StartRace with invalid limits also leaves zero orphaned worktrees/branches.
			if _, err := StartRace(RaceSpec{
				Name: "race-orphan", CLIs: []string{"claude", "codex"},
				Autonomy: AutonomyFull, Workdir: repo, Prompt: "race test",
			}, "/bin/false"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("StartRace with invalid limits = %v, want error mentioning %q", err, tc.want)
			}
			if got := gitFixture(t, repo, "worktree", "list", "--porcelain"); got != worktreesBefore {
				t.Fatalf("StartRace leaked worktrees:\ngot:\n%s\nwant:\n%s", got, worktreesBefore)
			}
			if got := gitFixture(t, repo, "branch", "--list", "race/race-orphan/*"); got != "" {
				t.Fatalf("StartRace leaked branches: %q", got)
			}

			// 3. Pre-existing worktrees (--adopt-worktree / ReuseWorktree) remain untouched on failure.
			adoptedPlan, err := planAdoptedWorktree(existingPath, "")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyFull, Workdir: existingPath, AdoptWorktree: true, Prompt: "test",
			}, "/bin/false"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("StartTaskSpec --adopt-worktree with invalid limits = %v", err)
			}
			if _, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyFull, Workdir: existingPath, ReuseWorktree: adoptedPlan, Prompt: "test",
			}, "/bin/false"); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("StartTaskSpec ReuseWorktree with invalid limits = %v", err)
			}
			if b, err := os.ReadFile(existingMarker); err != nil || string(b) != "keep\n" {
				t.Fatalf("pre-existing worktree was modified or removed: %q %v", b, err)
			}
			if got := gitFixture(t, repo, "branch", "--list", "feat/preexisting"); got == "" {
				t.Fatal("pre-existing worktree branch was deleted")
			}

			// 4. Fixing config.json lets the exact same --worktree branch succeed cleanly.
			writeConfig(map[string]any{"limit": 2})
			runner := testRunner(t, dir)
			started, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: AutonomyFull, Workdir: repo, Worktree: "feat-orphan", Prompt: "retry test",
			}, runner)
			if err != nil {
				t.Fatalf("retry StartTaskSpec after fixing config.json: %v", err)
			}
			if _, err := waitTask(started.ID, 10*time.Second); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Regression companion: any pre-persist validation failure that occurs AFTER
// createTaskWorktree and prepareTaskWorktree have already created a new git
// worktree, branch, and worktreesetup allocation must roll them all back via
// the guarded defer while leaving pre-existing worktrees untouched.
func TestStartTaskSpecPostWorktreePrePersistValidationRollsBackNewWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	taskTestScript(t, filepath.Join(dir, "claude"), "exit 0")
	repo := newGitRepo(t)
	wtRoot := filepath.Join(dir, "worktrees")

	// Pre-existing worktree must stay intact across any rollback.
	existingPath := filepath.Join(dir, "preexisting")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/keep-me", existingPath)
	worktreesBefore := gitFixture(t, repo, "worktree", "list", "--porcelain")

	var cfg map[string]any
	if err := json.Unmarshal([]byte(taskTestConfig), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["tasks"] = map[string]any{"worktreeRoot": wtRoot}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	configPath, err := ConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "true"}); err != nil {
		t.Fatal(err)
	}

	// Case A: failure between createTaskWorktree+prepareTaskWorktree and withQueueLock
	// (empty prompt with send != nil after no pending review notes).
	orig := TaskMeta{
		ID: "orig-send", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Status: TaskDone, Created: time.Now().UTC(), Workdir: repo,
	}
	writeTaskFixture(t, orig, "orig prompt")

	planSend, err := planTaskWorktree(repo, "feat-rollback-send", "", wtRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := startTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyFull, Workdir: repo, Worktree: "feat-rollback-send", Prompt: "",
	}, "/bin/false", &orig); err == nil || got.ID != "" || !strings.Contains(err.Error(), "prompt") {
		t.Fatalf("startTaskSpec empty prompt with send = (%+v, %v), want prompt error", got, err)
	}
	if _, err := os.Stat(planSend.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree not rolled back on pre-queue validation error: %v", err)
	}
	if got := gitFixture(t, repo, "branch", "--list", "feat-rollback-send"); got != "" {
		t.Fatalf("branch not rolled back on pre-queue validation error: %q", got)
	}
	if st, _ := worktreesetup.StatusForDir(planSend.Path); st.State != worktreesetup.StateNone {
		t.Fatalf("worktreesetup allocation not released on pre-queue validation error: %+v", st)
	}

	// Case B: failure inside withQueueLock before task persistence (missing --after dependency).
	planAfter, err := planTaskWorktree(repo, "feat-rollback-after", "", wtRoot)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyFull, Workdir: repo, Worktree: "feat-rollback-after",
		Prompt: "wait for missing", After: []string{"no-such-task"},
	}, "/bin/false"); err == nil || got.ID != "" {
		t.Fatalf("StartTaskSpec with missing --after = (%+v, %v), want refusal", got, err)
	}
	if _, err := os.Stat(planAfter.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree not rolled back on withQueueLock error: %v", err)
	}
	if got := gitFixture(t, repo, "branch", "--list", "feat-rollback-after"); got != "" {
		t.Fatalf("branch not rolled back on withQueueLock error: %q", got)
	}
	if st, _ := worktreesetup.StatusForDir(planAfter.Path); st.State != worktreesetup.StateNone {
		t.Fatalf("worktreesetup allocation not released on withQueueLock error: %+v", st)
	}

	// Pre-existing worktree is completely untouched and rolled-back branch names are reusable.
	if got := gitFixture(t, repo, "worktree", "list", "--porcelain"); got != worktreesBefore {
		t.Fatalf("git worktree list changed:\ngot:\n%s\nwant:\n%s", got, worktreesBefore)
	}
	runner := testRunner(t, dir)
	reused, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyFull, Workdir: repo, Worktree: "feat-rollback-send", Prompt: "retry ok",
	}, runner)
	if err != nil {
		t.Fatalf("retry rolled-back branch failed: %v", err)
	}
	if _, err := waitTask(reused.ID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}
