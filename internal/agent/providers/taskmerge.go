package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"loom/internal/gitx"
)

// Merging a task branch into an integration worktree (UT-10): the LD merges
// worker branches in its own checkout of the repository (for example
// integrate/argo-next), not in the main checkout.

func mergeTaskOverlapsTarget(t TaskMeta, canonTarget string) (writeOverlap bool, addDir string, checkOverlap bool) {
	if t.Worktree != nil && t.Worktree.RemovedAt != nil {
		return false, "", false
	}
	if !t.Ended() {
		if t.Autonomy != AutonomyReadonly {
			if pathsOverlap(taskCheckRoot(t), canonTarget) {
				writeOverlap = true
			} else {
				for _, dir := range t.AddDirs {
					if pathsOverlap(checkCheckoutRoot(dir, ""), canonTarget) {
						addDir = dir
						break
					}
				}
			}
		}
		if HasCheck(t) && pathsOverlap(taskCheckRoot(t), canonTarget) {
			checkOverlap = true
		}
		return writeOverlap, addDir, checkOverlap
	}
	if CheckInProgress(t) && pathsOverlap(taskCheckRoot(t), canonTarget) {
		checkOverlap = true
	}
	return false, "", checkOverlap
}

// mergeTargetBusyReason reports why merging into target is currently unsafe
// (a live overlapping writer task, a live --add-dir writer, or an unsettled
// Argo --check), returning "" when target is idle. Non-ended overlapping tasks
// are refreshed so dead/crashed tasks do not permanently wedge merges.
func mergeTargetBusyReason(target string, tasks []TaskMeta) string {
	return mergeCheckoutBusyReason("目标", target, tasks)
}

func mergeCheckoutBusyReason(label, target string, tasks []TaskMeta) string {
	canonTarget := checkCheckoutRoot(target, "")
	if canonTarget == "" {
		canonTarget = filepath.Clean(target)
	}
	for _, t := range tasks {
		writeOverlap, addDir, checkOverlap := mergeTaskOverlapsTarget(t, canonTarget)
		if !writeOverlap && addDir == "" && !checkOverlap {
			continue
		}
		if !t.Ended() && t.Status != TaskQueued {
			if fresh, err := RefreshTask(t.ID); err == nil {
				t = fresh
			} else if errors.Is(err, os.ErrNotExist) {
				continue
			} else {
				var incomplete taskCleanupIncompleteError
				if errors.As(err, &incomplete) && !fresh.Ended() {
					t = fresh
				}
			}
			if t.Worktree != nil && t.Worktree.RemovedAt != nil {
				continue
			}
		}
		if !t.Ended() {
			if t.Autonomy == AutonomyReadonly {
				continue
			}
			if writeOverlap {
				return fmt.Sprintf("%s %s 正被任务 %s（%s）写入，等它结束再合并", label, target, t.ID, t.Status)
			}
			if addDir != "" {
				return fmt.Sprintf("%s %s 在运行中任务 %s（%s）的附加目录 %s 里，等它结束再合并", label, target, t.ID, t.Status, addDir)
			}
			continue
		}
		if CheckInProgress(t) && pathsOverlap(taskCheckRoot(t), canonTarget) {
			if checkQueued(t.Check) {
				return fmt.Sprintf("%s %s 中任务 %s 的复核还在排队，等它结束或取消后再合并", label, target, t.ID)
			}
			return fmt.Sprintf("%s %s 中任务 %s 的检查还在运行，等它结束后再合并", label, target, t.ID)
		}
	}
	return ""
}

func checkMergeTargetBusy(target string, tasks []TaskMeta) error {
	if reason := mergeTargetBusyReason(target, tasks); reason != "" {
		return raceConflict("%s", reason)
	}
	return nil
}

// checkMergeInto verifies that into is a checkout of repo's repository on a
// branch, clean, and free of live writer tasks or unsettled Argo --checks. It
// returns the checkout's top level and branch.
func checkMergeInto(repo, into string) (string, string, error) {
	return checkMergeIntoWith(repo, into, ListTasks)
}

func checkMergeIntoWith(repo, into string, loadTasks func() ([]TaskMeta, error)) (string, string, error) {
	abs, err := filepath.Abs(into)
	if err != nil {
		return "", "", err
	}
	top := gitx.Toplevel(abs)
	if top == "" {
		return "", "", raceInvalid("%s 不是 git 检出", into)
	}
	if real, err := filepath.EvalSymlinks(top); err == nil {
		top = real
	}
	common := func(dir string) string {
		out, err := gitTrim(dir, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return ""
		}
		if real, err := filepath.EvalSymlinks(out); err == nil {
			return real
		}
		return out
	}
	if c := common(top); c == "" || c != common(repo) {
		return "", "", raceInvalid("%s 不是仓库 %s 的检出", top, repo)
	}
	ref, err := gitTrim(top, "symbolic-ref", "--quiet", "HEAD")
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if err != nil || !ok || branch == "" {
		return "", "", raceConflict("目标 %s 没有检出分支（detached HEAD），没有可以合并进去的分支", top)
	}
	if dirty, err := gitTrim(top, "status", "--porcelain", "--untracked-files=all"); err != nil {
		return "", "", fmt.Errorf("读取目标 %s 的状态失败：%v", top, err)
	} else if dirty != "" {
		return "", "", raceConflict("目标 %s 有未提交改动，先提交或清理", top)
	}
	if loadTasks == nil {
		loadTasks = ListTasks
	}
	tasks, err := loadTasks()
	if err != nil {
		return "", "", err
	}
	if err := checkMergeTargetBusy(top, tasks); err != nil {
		return "", "", err
	}
	return top, branch, nil
}

// mergeBranch merges the local branch --no-ff into the checkout at path. A
// conflict is aborted, so the checkout is as it was, and named with its
// files. The branch is passed as refs/heads/<branch>: git resolves a short
// name to a same-named tag first (BG62-03).
func mergeBranch(path, branch, msg, manual string) (string, error) {
	_, err := gitx.Run(context.Background(), path, nil, "merge", "--no-ff", "-m", msg, "--end-of-options", "refs/heads/"+branch)
	if err == nil {
		return gitTrim(path, "rev-parse", "HEAD")
	}
	unmerged, _ := gitTrim(path, "diff", "--name-only", "--diff-filter=U")
	note := ""
	if _, e := gitTrim(path, "rev-parse", "-q", "--verify", "MERGE_HEAD"); e == nil {
		if _, e := gitx.Run(context.Background(), path, nil, "merge", "--abort"); e != nil {
			note = fmt.Sprintf("；git merge --abort 也失败了（%v），请在 %s 手动 git merge --abort", e, path)
		} else {
			note = "，已执行 git merge --abort，" + path + " 恢复原样"
		}
	}
	if unmerged != "" {
		return "", raceConflict("合并 %s 冲突%s。冲突文件：%s。什么都没有记录；手动合并：%s", branch, note, strings.Join(strings.Fields(unmerged), ", "), manual)
	}
	return "", fmt.Errorf("合并 %s 失败%s：%v。手动合并：%s", branch, note, err, manual)
}

// TaskMergeResult is what `loomd task merge` did.
type TaskMergeResult struct {
	Family string `json:"family"`
	Branch string `json:"branch"`
	Into   string `json:"into"`
	Target string `json:"target"` // the branch checked out in Into
	Commit string `json:"commit"`
}

// MergeTask merges the family of id into the integration checkout into and
// records the family as merged (UT-09). The family's latest round must have
// ended and its worktree must hold no uncommitted work.
func MergeTask(id, into string) (TaskMergeResult, error) {
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return TaskMergeResult{}, err
	}
	preTarget, err := auth.authorizeTaskReadOnly(id)
	if err != nil {
		return TaskMergeResult{}, err
	}
	if auth.scoped {
		roTasks, err := ListTasksReadOnly()
		if err != nil {
			return TaskMergeResult{}, err
		}
		for _, r := range familyRounds(roTasks, FamilyID(preTarget)) {
			if err := auth.authorizeRun("task", r.ID, r.Run); err != nil {
				return TaskMergeResult{}, err
			}
		}
	}
	t, err := ReadTask(id)
	if err != nil {
		return TaskMergeResult{}, err
	}
	if err := auth.authorizeRun("task", id, t.Run); err != nil {
		return TaskMergeResult{}, err
	}
	family := FamilyID(t)
	tasks, err := ListTasks()
	if err != nil {
		return TaskMergeResult{}, err
	}
	var repo string
	for _, r := range familyRounds(tasks, family) {
		if err := auth.authorizeRun("task", r.ID, r.Run); err != nil {
			return TaskMergeResult{}, err
		}
		if r.Worktree != nil {
			repo = r.Worktree.Repo
		}
	}
	if repo == "" {
		return TaskMergeResult{}, raceInvalid("任务 %s 没有工作树，没有可合并的分支", family)
	}
	unlock, err := LockWorktreeMutation(repo)
	if err != nil {
		return TaskMergeResult{}, err
	}
	defer unlock()
	tasks, err = ListTasks()
	if err != nil {
		return TaskMergeResult{}, err
	}
	rounds := familyRounds(tasks, family)
	if len(rounds) == 0 {
		return TaskMergeResult{}, raceConflict("任务 %s 的记录在合并期间已不存在", family)
	}
	for _, r := range rounds {
		if err := auth.authorizeRun("task", r.ID, r.Run); err != nil {
			return TaskMergeResult{}, err
		}
	}
	last := rounds[len(rounds)-1]
	if !last.Ended() {
		return TaskMergeResult{}, raceConflict("任务 %s 的最新一轮 %s 还在 %s，结束后再合并", family, last.ID, last.Status)
	}
	if CheckInProgress(last) {
		return TaskMergeResult{}, raceConflict("任务 %s 的最新一轮 %s 的复核还在运行，结束后再合并", family, last.ID)
	}
	for _, r := range rounds[:len(rounds)-1] {
		if !r.Ended() && r.Status != TaskQueued {
			if fresh, err := RefreshTask(r.ID); err == nil {
				r = fresh
			} else if errors.Is(err, os.ErrNotExist) {
				continue
			} else {
				var incomplete taskCleanupIncompleteError
				if errors.As(err, &incomplete) && !fresh.Ended() {
					r = fresh
				}
			}
		}
		if err := auth.authorizeRun("task", r.ID, r.Run); err != nil {
			return TaskMergeResult{}, err
		}
		if !r.Ended() {
			return TaskMergeResult{}, raceConflict("任务 %s 的历史轮次 %s 还在 %s，结束后再合并", family, r.ID, r.Status)
		}
		if CheckInProgress(r) {
			return TaskMergeResult{}, raceConflict("任务 %s 的历史轮次 %s 的复核还在运行，结束后再合并", family, r.ID)
		}
	}
	var w *TaskWorktree
	for _, r := range rounds {
		if r.Worktree != nil {
			w = r.Worktree
		}
	}
	if w == nil {
		return TaskMergeResult{}, raceInvalid("任务 %s 没有工作树，没有可合并的分支", family)
	}
	if w.Repo != repo {
		return TaskMergeResult{}, raceConflict("任务 %s 的工作树记录在合并期间发生变化，请重试", family)
	}
	if w.RemovedAt == nil {
		wt := *w
		if err := checkReusableWorktree(&wt); err != nil {
			return TaskMergeResult{}, raceConflict("%v", err)
		}
		if reason := mergeCheckoutBusyReason("任务工作树", w.Path, tasks); reason != "" {
			return TaskMergeResult{}, raceConflict("%s", reason)
		}
		if dirty, err := gitTrim(w.Path, "status", "--porcelain", "--untracked-files=all"); err != nil {
			return TaskMergeResult{}, fmt.Errorf("读取任务工作树状态失败：%v", err)
		} else if dirty != "" {
			return TaskMergeResult{}, raceConflict("任务工作树 %s 还有未提交改动，先在那里提交", w.Path)
		}
	}
	top, target, err := checkMergeIntoWith(w.Repo, into, func() ([]TaskMeta, error) { return tasks, nil })
	if err != nil {
		return TaskMergeResult{}, err
	}
	if filepath.Clean(top) == filepath.Clean(w.Path) {
		return TaskMergeResult{}, raceInvalid("目标就是任务自己的工作树")
	}
	if n, err := gitTrim(top, "rev-list", "--count", "HEAD..refs/heads/"+w.Branch); err != nil {
		return TaskMergeResult{}, fmt.Errorf("读取分支 %s 失败：%v", w.Branch, err)
	} else if n == "0" {
		return TaskMergeResult{}, raceConflict("分支 %s 已经都在 %s 里，没有可合并的内容", w.Branch, target)
	}
	head, _ := gitTrim(top, "rev-parse", "--verify", "--quiet", "refs/heads/"+w.Branch)
	manual := fmt.Sprintf("git -C %s merge --no-ff refs/heads/%s", top, w.Branch) // not a same-named tag (BG74-02)
	commit, err := mergeBranch(top, w.Branch, fmt.Sprintf("Merge %s (task %s)", w.Branch, family), manual)
	if err != nil {
		return TaskMergeResult{}, err
	}
	out := TaskMergeResult{Family: family, Branch: w.Branch, Into: top, Target: target, Commit: commit}
	err = withTaskLock(family, func() error {
		r, err := readTaskReview(family, true)
		if err != nil {
			return err
		}
		if r == nil {
			r = &taskReviewFile{}
		}
		r.State, r.Head, r.Merge, r.Into, r.At = ReviewMerged, head, commit, top, time.Now().UTC()
		return r.write(family, nil)
	})
	if err != nil {
		return out, fmt.Errorf("已把 %s 合并到 %s（%s），但写入审查记录失败：%w", w.Branch, top, commit, err)
	}
	return out, nil
}
