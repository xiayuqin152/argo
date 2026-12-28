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
	"loom/internal/paths"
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
	return mergeCheckoutBusyReason("目标", target, tasks, "")
}

func mergeCheckoutBusyReason(label, target string, tasks []TaskMeta, exemptTaskID string) string {
	canonTarget := checkCheckoutRoot(target, "")
	if canonTarget == "" {
		canonTarget = filepath.Clean(target)
	}
	for _, t := range tasks {
		if exemptTaskID != "" && t.ID == exemptTaskID {
			continue
		}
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
	return checkMergeTargetBusyExempt(target, tasks, "")
}

func checkMergeTargetBusyExempt(target string, tasks []TaskMeta, exemptTaskID string) error {
	if reason := mergeCheckoutBusyReason("目标", target, tasks, exemptTaskID); reason != "" {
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
	top, err := resolveMergeIntoTop(repo, into)
	if err != nil {
		return "", "", err
	}
	branch, err := checkMergeIntoTop(top, loadTasks, "")
	if err != nil {
		return "", "", err
	}
	return top, branch, nil
}

func resolveMergeIntoTop(repo, into string) (string, error) {
	abs, err := filepath.Abs(into)
	if err != nil {
		return "", err
	}
	top := gitx.Toplevel(abs)
	if top == "" {
		return "", raceInvalid("%s 不是 git 检出", into)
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
		return "", raceInvalid("%s 不是仓库 %s 的检出", top, repo)
	}
	return top, nil
}

func checkMergeIntoTop(top string, loadTasks func() ([]TaskMeta, error), exemptTaskID string) (string, error) {
	ref, err := gitTrim(top, "symbolic-ref", "--quiet", "HEAD")
	branch, ok := strings.CutPrefix(ref, "refs/heads/")
	if err != nil || !ok || branch == "" {
		return "", raceConflict("目标 %s 没有检出分支（detached HEAD），没有可以合并进去的分支", top)
	}
	if dirty, err := gitTrim(top, "status", "--porcelain", "--untracked-files=all"); err != nil {
		return "", fmt.Errorf("读取目标 %s 的状态失败：%v", top, err)
	} else if dirty != "" {
		return "", raceConflict("目标 %s 有未提交改动，先提交或清理", top)
	}
	if loadTasks == nil {
		loadTasks = ListTasks
	}
	tasks, err := loadTasks()
	if err != nil {
		return "", err
	}
	if err := checkMergeTargetBusyExempt(top, tasks, exemptTaskID); err != nil {
		return "", err
	}
	return branch, nil
}

func isDirectChildFamily(rounds []TaskMeta, self TaskMeta, tasks []TaskMeta) bool {
	if len(rounds) == 0 || self.ID == "" {
		return false
	}
	selfRounds := map[string]bool{self.ID: true}
	selfFam := FamilyID(self)
	if selfFam != "" {
		for _, t := range tasks {
			if t.ID != "" && FamilyID(t) == selfFam {
				selfRounds[t.ID] = true
			}
		}
	}
	for _, r := range rounds {
		if r.ParentTaskID == nil || *r.ParentTaskID == "" || !selfRounds[*r.ParentTaskID] {
			return false
		}
	}
	return true
}

func mergeTargetIsSelfWorktree(top string, self TaskMeta, mainRepo string) bool {
	if self.Worktree == nil || self.Worktree.RemovedAt != nil || self.Worktree.Path == "" {
		return false
	}
	if mainRepo != "" && paths.SameDir(top, mainRepo) {
		return false
	}
	if !paths.SameDir(top, self.Worktree.Path) {
		return false
	}
	swt := *self.Worktree
	return checkReusableWorktree(&swt) == nil
}

func mergeTargetMatchesSelfWorktree(into string, self TaskMeta) bool {
	if self.Worktree == nil || self.Worktree.RemovedAt != nil || self.Worktree.Repo == "" || self.Worktree.Path == "" {
		return false
	}
	top, err := resolveMergeIntoTop(self.Worktree.Repo, into)
	if err != nil {
		return false
	}
	mainRepo, err := mainWorktree(self.Worktree.Repo)
	if err != nil {
		return false
	}
	return mergeTargetIsSelfWorktree(top, self, mainRepo)
}

func subLeaderMergeEligible(self *TaskMeta) bool {
	return self != nil && !self.Ended() && self.Level != nil && *self.Level >= 1 && *self.Level <= 2 &&
		self.Worktree != nil && self.Worktree.RemovedAt == nil && self.Worktree.Path != ""
}

func subLeaderMergeRefusal(c callerCap) error {
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），无权合并任务分支；请由用户或 full 自主级别的负责人执行", c.from, c.limit)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），仅能将直属下级任务合并到自身特性工作树；跨级或合入其他检出请由上层 full 负责人执行", c.from, c.limit)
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
func hierarchyTaskCaller(peer int) (*TaskMeta, error) {
	owners, err := verifiedTaskCapOwners(peer)
	if err != nil || len(owners) == 0 {
		return nil, err
	}
	samePIDCollision := false
	for _, owner := range owners[1:] {
		if err := taskRunMatches(TaskMeta{ID: owner.entry.id, Run: owner.entry.run}, owners[0].entry.run); err != nil {
			return nil, fmt.Errorf("ambiguous task caller identity: %w", err)
		}
		if owner.pid == owners[0].pid && owner.entry.id != owners[0].entry.id {
			samePIDCollision = true
		}
	}
	if samePIDCollision {
		for _, owner := range owners {
			if owner.pid != owners[0].pid {
				break
			}
			if full, rerr := ReadTaskReadOnly(owner.entry.dirID); rerr == nil && (full.ParentTaskID != nil || full.Level != nil) {
				return nil, fmt.Errorf("ambiguous task caller identity at pid %d", owners[0].pid)
			}
		}
		return nil, nil
	}
	if full, err := ReadTaskReadOnly(owners[0].entry.dirID); err == nil {
		return &full, nil
	}
	meta := owners[0].entry.toOwnerMeta()
	return &meta, nil
}

// MergeOptions controls optional merge gates such as requiring a fresh
// accepted review matching the branch's current tree SHA.
type MergeOptions struct {
	RequireReviewed bool
}

// MergeTask merges the family of id into the integration checkout into and
// records the family as merged (UT-09).
func MergeTask(id, into string) (TaskMergeResult, error) {
	return MergeTaskWithOptions(id, into, MergeOptions{})
}

func isHierarchyTaskCaller(self *TaskMeta) bool {
	return self != nil && (self.ParentTaskID != nil || (self.Level != nil && *self.Level >= 1))
}

func hierarchyMergeRefusal(self *TaskMeta) error {
	lvl := 1
	if self != nil && self.Level != nil {
		lvl = *self.Level
	}
	id := ""
	if self != nil {
		id = self.ID
	}
	return fmt.Errorf("L%d 任务 %s 仅能将直属下级任务合并到自身活跃特性工作树；跨子树或合入其他检出请由上层负责人执行", lvl, id)
}

func MergeTaskWithOptions(id, into string, opts MergeOptions) (TaskMergeResult, error) {
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return TaskMergeResult{}, err
	}
	selfTask, err := hierarchyTaskCaller(os.Getpid())
	if err != nil {
		return TaskMergeResult{}, err
	}
	if cap.restricted() {
		if cap.limit != AutonomyShell || !subLeaderMergeEligible(selfTask) {
			return TaskMergeResult{}, cap.fullAutonomyRefusal("合并任务分支")
		}
		if !mergeTargetMatchesSelfWorktree(into, *selfTask) {
			return TaskMergeResult{}, subLeaderMergeRefusal(cap)
		}
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return TaskMergeResult{}, err
	}
	preTarget, err := auth.authorizeTaskReadOnly(id)
	if err != nil {
		return TaskMergeResult{}, err
	}
	if isHierarchyTaskCaller(selfTask) && !cap.restricted() {
		if !subLeaderMergeEligible(selfTask) || !mergeTargetMatchesSelfWorktree(into, *selfTask) {
			return TaskMergeResult{}, hierarchyMergeRefusal(selfTask)
		}
	}
	if auth.scoped || cap.restricted() || isHierarchyTaskCaller(selfTask) {
		roTasks, err := ListTasksReadOnly()
		if err != nil {
			return TaskMergeResult{}, err
		}
		roByID := make(map[string]TaskMeta, len(roTasks))
		for _, rt := range roTasks {
			roByID[rt.ID] = rt
		}
		roRounds := familyRounds(roTasks, FamilyID(preTarget))
		for _, r := range roRounds {
			if err := auth.authorizeTaskRecord(r, roByID, false); err != nil {
				return TaskMergeResult{}, err
			}
		}
		if isHierarchyTaskCaller(selfTask) && !isDirectChildFamily(roRounds, *selfTask, roTasks) {
			if cap.restricted() {
				return TaskMergeResult{}, subLeaderMergeRefusal(cap)
			}
			return TaskMergeResult{}, hierarchyMergeRefusal(selfTask)
		}
		if cap.limit == AutonomyShell {
			for _, r := range roRounds {
				if err := cap.checkTargetAutonomy("合并任务分支", r); err != nil {
					return TaskMergeResult{}, err
				}
			}
		}
	}
	t, err := ReadTask(id)
	if err != nil {
		return TaskMergeResult{}, err
	}
	if err := auth.authorizeTaskRecord(t, nil, false); err != nil {
		return TaskMergeResult{}, err
	}
	family := FamilyID(t)
	tasks, err := ListTasks()
	if err != nil {
		return TaskMergeResult{}, err
	}
	preByID := make(map[string]TaskMeta, len(tasks))
	for _, tk := range tasks {
		preByID[tk.ID] = tk
	}
	var repo string
	for _, r := range familyRounds(tasks, family) {
		if err := auth.authorizeTaskRecord(r, preByID, false); err != nil {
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
	var out TaskMergeResult
	err = withQueueLock(func() error {
		tasks, err := ListTasks()
		if err != nil {
			return err
		}
		byID := make(map[string]TaskMeta, len(tasks))
		for _, tk := range tasks {
			byID[tk.ID] = tk
		}
		var curSelf *TaskMeta
		if selfTask != nil {
			for i := range tasks {
				if tasks[i].ID == selfTask.ID {
					curSelf = &tasks[i]
					break
				}
			}
			if curSelf == nil {
				return fmt.Errorf("当前调用任务 %s 记录已不存在，拒绝合并", selfTask.ID)
			}
		}
		rounds := familyRounds(tasks, family)
		if len(rounds) == 0 {
			return raceConflict("任务 %s 的记录在合并期间已不存在", family)
		}
		for _, r := range rounds {
			if err := auth.authorizeTaskRecord(r, byID, false); err != nil {
				return err
			}
		}
		last := rounds[len(rounds)-1]
		if !last.Ended() {
			return raceConflict("任务 %s 的最新一轮 %s 还在 %s，结束后再合并", family, last.ID, last.Status)
		}
		if CheckInProgress(last) {
			return raceConflict("任务 %s 的最新一轮 %s 的复核还在运行，结束后再合并", family, last.ID)
		}
		for _, r := range rounds[:len(rounds)-1] {
			if !r.Ended() && r.Status != TaskQueued {
				if fresh, err := RefreshTask(r.ID); err == nil {
					r = fresh
					byID[r.ID] = r
				} else if errors.Is(err, os.ErrNotExist) {
					continue
				} else {
					var incomplete taskCleanupIncompleteError
					if errors.As(err, &incomplete) && !fresh.Ended() {
						r = fresh
						byID[r.ID] = r
					}
				}
			}
			if err := auth.authorizeTaskRecord(r, byID, false); err != nil {
				return err
			}
			if !r.Ended() {
				return raceConflict("任务 %s 的历史轮次 %s 还在 %s，结束后再合并", family, r.ID, r.Status)
			}
			if CheckInProgress(r) {
				return raceConflict("任务 %s 的历史轮次 %s 的复核还在运行，结束后再合并", family, r.ID)
			}
		}
		var w *TaskWorktree
		for _, r := range rounds {
			if r.Worktree != nil {
				w = r.Worktree
			}
		}
		if w == nil {
			return raceInvalid("任务 %s 没有工作树，没有可合并的分支", family)
		}
		if w.Repo != repo {
			return raceConflict("任务 %s 的工作树记录在合并期间发生变化，请重试", family)
		}
		if w.RemovedAt == nil {
			wt := *w
			if err := checkReusableWorktree(&wt); err != nil {
				return raceConflict("%v", err)
			}
			if reason := mergeCheckoutBusyReason("任务工作树", w.Path, tasks, ""); reason != "" {
				return raceConflict("%s", reason)
			}
			if dirty, err := gitTrim(w.Path, "status", "--porcelain", "--untracked-files=all"); err != nil {
				return fmt.Errorf("读取任务工作树状态失败：%v", err)
			} else if dirty != "" {
				return raceConflict("任务工作树 %s 还有未提交改动，先在那里提交", w.Path)
			}
		}
		top, err := resolveMergeIntoTop(w.Repo, into)
		if err != nil {
			return err
		}
		mainRepo, err := mainWorktree(w.Repo)
		if err != nil {
			return err
		}
		if curSelf != nil && curSelf.Level != nil && *curSelf.Level >= 1 && mainRepo != "" && paths.SameDir(top, mainRepo) {
			return fmt.Errorf("L%d 任务 %s 不能直接合并到主检出 %s；请合并到自己的特性工作树，由上层负责人合入主检出", *curSelf.Level, curSelf.ID, mainRepo)
		}
		directChild := curSelf != nil && isDirectChildFamily(rounds, *curSelf, tasks)
		intoSelfWT := curSelf != nil && !curSelf.Ended() && mergeTargetIsSelfWorktree(top, *curSelf, mainRepo)
		if isHierarchyTaskCaller(curSelf) && (!subLeaderMergeEligible(curSelf) || !directChild || !intoSelfWT) {
			if cap.restricted() {
				return subLeaderMergeRefusal(cap)
			}
			return hierarchyMergeRefusal(curSelf)
		}
		if cap.restricted() {
			if cap.limit != AutonomyShell || !subLeaderMergeEligible(curSelf) || !directChild || !intoSelfWT {
				return subLeaderMergeRefusal(cap)
			}
			for _, r := range rounds {
				if err := cap.checkTargetAutonomy("合并任务分支", r); err != nil {
					return err
				}
			}
		}
		exemptTaskID := ""
		if directChild && intoSelfWT {
			exemptTaskID = curSelf.ID
		}
		target, err := checkMergeIntoTop(top, func() ([]TaskMeta, error) { return tasks, nil }, exemptTaskID)
		if err != nil {
			return err
		}
		if filepath.Clean(top) == filepath.Clean(w.Path) {
			return raceInvalid("目标就是任务自己的工作树")
		}
		if n, err := gitTrim(top, "rev-list", "--count", "HEAD..refs/heads/"+w.Branch); err != nil {
			return fmt.Errorf("读取分支 %s 失败：%v", w.Branch, err)
		} else if n == "0" {
			return raceConflict("分支 %s 已经都在 %s 里，没有可合并的内容", w.Branch, target)
		}
		return withTaskLock(family, func() error {
			head, _ := gitTrim(top, "rev-parse", "--verify", "--quiet", "refs/heads/"+w.Branch)
			headTree, _ := gitTreeSHA(top, head)
			rev, err := readTaskReview(family, true)
			if err != nil {
				return err
			}
			if opts.RequireReviewed {
				if rev == nil {
					return raceConflict("任务 %s 尚未审查验收（无审查记录）；请先执行 argo task review %s --state accepted 后再合并", family, family)
				}
				if rev.State != ReviewAccepted {
					return raceConflict("任务 %s 的审查状态是 %s（需要 accepted）；请先验收后再合并", family, rev.State)
				}
				if stale, reason := checkReviewFreshnessAgainst(w.Repo, &rev.TaskReview, head, headTree); stale {
					return raceConflict("任务 %s 的审查验收已失效（%s）；请重新审查并执行 argo task review %s --state accepted", family, reason, family)
				}
			}
			manual := fmt.Sprintf("git -C %s merge --no-ff refs/heads/%s", top, w.Branch) // not a same-named tag (BG74-02)
			commit, err := mergeBranch(top, w.Branch, fmt.Sprintf("Merge %s (task %s)", w.Branch, family), manual)
			if err != nil {
				return err
			}
			out = TaskMergeResult{Family: family, Branch: w.Branch, Into: top, Target: target, Commit: commit}
			if rev == nil {
				rev = &taskReviewFile{}
			}
			rev.State, rev.Head, rev.TreeSHA, rev.Merge, rev.Into, rev.At = ReviewMerged, head, headTree, commit, top, time.Now().UTC()
			if err := rev.write(family, nil); err != nil {
				return fmt.Errorf("已把 %s 合并到 %s（%s），但写入审查记录失败：%w", w.Branch, top, commit, err)
			}
			return nil
		})
	})
	return out, err
}
