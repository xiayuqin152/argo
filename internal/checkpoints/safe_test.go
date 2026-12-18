package checkpoints

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/workspace"
)

// stagedBlob is the blob id the real index holds for rel ("" when absent).
func stagedBlob(t *testing.T, repo, rel string) string {
	t.Helper()
	out := gitRun(t, repo, "ls-files", "-s", "--", rel)
	if out == "" {
		return ""
	}
	return strings.Fields(out)[1]
}

func treeBlob(t *testing.T, repo, tree, rel string) string {
	t.Helper()
	out, err := gitTry(t, repo, "rev-parse", tree+":"+rel)
	if err != nil {
		return ""
	}
	return out
}

func repoPlan(t *testing.T, p Plan, path string) RepoPlan {
	t.Helper()
	for _, rp := range p.Repos {
		if rp.Path == path {
			return rp
		}
	}
	t.Fatalf("计划里没有仓库 %s", path)
	return RepoPlan{}
}

// C-01: the snapshot records the staged tree as the commit's second parent
// (like git stash), so it is reachable from the checkpoint ref and survives
// an aggressive gc.
func TestSnapshotRecordsIndexAndBranch(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	writeFile(t, filepath.Join(repo, "a.txt"), "staged\n")
	gitRun(t, repo, "add", "a.txt")
	writeFile(t, filepath.Join(repo, "a.txt"), "worktree\n")
	cp := f.create(TriggerManual)
	r := cp.Repos[0]
	if r.Path != repo {
		r = cp.Repos[1]
	}
	if r.Branch != "refs/heads/main" {
		t.Fatalf("branch = %q", r.Branch)
	}
	if r.Index == "" || r.Index == r.Tree {
		t.Fatalf("index tree 未记录或与工作树相同：index=%q tree=%q", r.Index, r.Tree)
	}
	if got := gitRun(t, repo, "show", r.Index+":a.txt"); got != "staged" {
		t.Fatalf("index tree 的 a.txt = %q", got)
	}
	if got := gitRun(t, repo, "rev-parse", r.Commit+"^2^{tree}"); got != r.Index {
		t.Fatalf("第二父提交的 tree = %s，期望 index %s", got, r.Index)
	}
	if got := gitRun(t, repo, "rev-parse", r.Commit+"^1"); got != r.Head {
		t.Fatalf("第一父提交 = %s，期望 HEAD %s", got, r.Head)
	}
	gitRun(t, repo, "reset", "-q", "--hard")
	gitRun(t, repo, "reflog", "expire", "--expire=now", "--all")
	gitRun(t, repo, "gc", "-q", "--prune=now")
	if got := gitRun(t, repo, "cat-file", "-t", r.Index); got != "tree" {
		t.Fatalf("gc 后 index tree 不可达：%q", got)
	}
	gitRun(t, repo, "checkout", "-q", "--detach")
	cp2 := f.create(TriggerManual)
	for _, r := range cp2.Repos {
		if r.Path == repo && r.Branch != "HEAD" {
			t.Fatalf("detached HEAD 应记录为 HEAD：%q", r.Branch)
		}
	}
}

// C-01: the plan names HEAD/branch drift and every staged path that differs
// from the checkpoint; a plain restore leaves the index, HEAD and branch
// exactly as they are.
func TestPlanReportsIndexAndHeadDrift(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	base := f.create(TriggerManual)
	baseHead := head(t, repo)
	// The Agent commits one change, switches branch and stages another.
	writeFile(t, filepath.Join(repo, "sub", "b.txt"), "agent commit\n")
	gitRun(t, repo, "commit", "-qam", "agent")
	gitRun(t, repo, "checkout", "-q", "-b", "agent-branch")
	writeFile(t, filepath.Join(repo, "a.txt"), "agent staged\n")
	writeFile(t, filepath.Join(repo, "new.txt"), "agent new\n")
	gitRun(t, repo, "add", "a.txt", "new.txt")
	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	rp := repoPlan(t, plan, repo)
	if rp.Head == nil || rp.Head.From != baseHead || rp.Head.To != head(t, repo) || rp.Head.Ahead != 1 ||
		!rp.Head.BranchChanged || rp.Head.FromBranch != "refs/heads/main" || rp.Head.ToBranch != "refs/heads/agent-branch" {
		t.Fatalf("HEAD 漂移不对：%+v", rp.Head)
	}
	if !plan.HeadMoved {
		t.Fatal("plan.headMoved 应为 true")
	}
	got := map[string]StagedChange{}
	for _, c := range rp.Staged {
		got[c.Rel] = c
	}
	if len(got) != 3 || !got["a.txt"].Carried || !got["new.txt"].Carried || got["new.txt"].Status != "A" ||
		got["sub/b.txt"].Carried || got["sub/b.txt"].Status != "M" {
		t.Fatalf("暂存差异不对：%+v", rp.Staged)
	}
	if plan.Staged != 3 {
		t.Fatalf("plan.staged = %d", plan.Staged)
	}
	if other := repoPlan(t, plan, f.repos[1]); other.Head != nil || len(other.Staged) != 0 || other.IndexUnknown {
		t.Fatalf("未改动的仓库不应有漂移：%+v", other)
	}
	idx, br, hd := indexHash(t, repo), branch(t, repo), head(t, repo)
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unstaged) != 0 {
		t.Fatalf("未勾选时不应改暂存区：%+v", res.Unstaged)
	}
	if readFile(t, filepath.Join(repo, "a.txt")) != "one\n" {
		t.Fatal("工作树应恢复")
	}
	if indexHash(t, repo) != idx || branch(t, repo) != br || head(t, repo) != hd {
		t.Fatal("不勾选重置暂存区时，index/HEAD/分支必须不变")
	}
}

// C-01: resetIndex sets only the staged paths to the checkpoint's staged
// content, never HEAD or the branch, and the pre-restore checkpoint undoes it.
func TestRestoreResetIndexAndUndo(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	// At the checkpoint the user had a.txt staged and sub/b.txt modified.
	writeFile(t, filepath.Join(repo, "a.txt"), "user staged\n")
	gitRun(t, repo, "add", "a.txt")
	writeFile(t, filepath.Join(repo, "sub", "b.txt"), "user unstaged\n")
	base := f.create(TriggerManual)
	userA := stagedBlob(t, repo, "a.txt")
	// The Agent overwrites and stages everything, adds a file.
	writeFile(t, filepath.Join(repo, "a.txt"), "agent\n")
	writeFile(t, filepath.Join(repo, "sub", "b.txt"), "agent b\n")
	writeFile(t, filepath.Join(repo, "agent.txt"), "agent new\n")
	gitRun(t, repo, "add", "-A")
	agentA, agentB, agentNew := stagedBlob(t, repo, "a.txt"), stagedBlob(t, repo, "sub/b.txt"), stagedBlob(t, repo, "agent.txt")
	hd, br := head(t, repo), branch(t, repo)
	res, err := f.resetConfirmed(base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Failed) != 0 || len(res.Unstaged) != 3 {
		t.Fatalf("应重置 3 个暂存项：unstaged=%+v failed=%+v", res.Unstaged, res.Failed)
	}
	if stagedBlob(t, repo, "a.txt") != userA {
		t.Fatal("a.txt 的暂存内容应回到检查点时的版本")
	}
	if stagedBlob(t, repo, "sub/b.txt") != treeBlob(t, repo, "HEAD", "sub/b.txt") {
		t.Fatal("sub/b.txt 在检查点时没有暂存，应回到 HEAD 版本")
	}
	if stagedBlob(t, repo, "agent.txt") != "" {
		t.Fatal("agent.txt 在检查点时不在暂存区，应移出暂存区")
	}
	if _, err := os.Stat(filepath.Join(repo, "agent.txt")); !os.IsNotExist(err) {
		t.Fatal("agent.txt 应从工作树删除")
	}
	if readFile(t, filepath.Join(repo, "sub", "b.txt")) != "user unstaged\n" || readFile(t, filepath.Join(repo, "a.txt")) != "user staged\n" {
		t.Fatal("工作树应恢复到检查点")
	}
	if head(t, repo) != hd || branch(t, repo) != br {
		t.Fatal("重置暂存区不得移动 HEAD 或分支")
	}
	if res.PreUnchanged {
		t.Fatal("只有暂存区不同也必须新建恢复前检查点")
	}
	// Undo from the pre-restore checkpoint, index included.
	undo, err := f.resetConfirmed(res.PreCheckpoint.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(undo.Failed) != 0 || stagedBlob(t, repo, "a.txt") != agentA || stagedBlob(t, repo, "sub/b.txt") != agentB || stagedBlob(t, repo, "agent.txt") != agentNew {
		t.Fatalf("撤销应恢复 Agent 的暂存区：%+v", undo)
	}
}

// C-01: a single-file restore with resetIndex touches only that index entry.
func TestRestoreResetIndexSingleFile(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(repo, "a.txt"), "agent a\n")
	writeFile(t, filepath.Join(repo, "sub", "b.txt"), "agent b\n")
	gitRun(t, repo, "add", "-A")
	agentB := stagedBlob(t, repo, "sub/b.txt")
	res, err := f.resetConfirmed(base.ID, repo, []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unstaged) != 1 || res.Unstaged[0].Rel != "a.txt" {
		t.Fatalf("只应重置 a.txt：%+v", res.Unstaged)
	}
	if stagedBlob(t, repo, "a.txt") != treeBlob(t, repo, "HEAD", "a.txt") || stagedBlob(t, repo, "sub/b.txt") != agentB {
		t.Fatal("单文件重置越界")
	}
}

// C-01: when only the index differs, resetIndex still runs (the worktree
// already matches); without it the restore is empty.
func TestRestoreResetIndexWhenOnlyIndexDiffers(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	writeFile(t, filepath.Join(repo, "a.txt"), "edit\n")
	base := f.create(TriggerManual)
	gitRun(t, repo, "add", "a.txt")
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
	if err != nil || !res.Empty {
		t.Fatalf("工作树一致且不重置暂存区时应为空：%+v %v", res, err)
	}
	res, err = f.resetConfirmed(base.ID, "", nil)
	if err != nil || res.Empty || len(res.Unstaged) != 1 {
		t.Fatalf("应只重置暂存区：%+v %v", res, err)
	}
	if stagedBlob(t, repo, "a.txt") != treeBlob(t, repo, "HEAD", "a.txt") {
		t.Fatal("a.txt 应移出暂存区")
	}
}

// C-01: a checkpoint without a recorded index refuses resetIndex explicitly.
func TestResetIndexNeedsRecordedIndex(t *testing.T) {
	f := newFixture(t, Options{})
	base := f.create(TriggerManual)
	st, err := f.svc.readState(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range st.Checkpoints[0].Repos {
		st.Checkpoints[0].Repos[i].Index = ""
	}
	if err := f.svc.writeState(f.ws.ID, st); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "x\n")
	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil || !plan.Repos[0].IndexUnknown {
		t.Fatalf("应标记 indexUnknown：%+v %v", plan.Repos, err)
	}
	if _, err := f.resetConfirmed(base.ID, "", nil); err == nil || !strings.Contains(err.Error(), "没有记录暂存区") {
		t.Fatalf("应拒绝：%v", err)
	}
	if readFile(t, filepath.Join(f.repos[0], "a.txt")) != "x\n" {
		t.Fatal("拒绝时不得改任何文件")
	}
}

// C-02: the interval is per run; a second Agent starting in the same
// workspace gets its own record even when the trees did not change, and the
// record names the Agent.
func TestAutoIsPerRunAndRecordsTheAgent(t *testing.T) {
	long := strings.Repeat("改", 100)
	f := newFixture(t, Options{MinInterval: time.Hour, AgentInfo: func(run string) (AgentInfo, bool) {
		if run == "run2" {
			return AgentInfo{Title: "修 bug", CLI: "codex", Turn: 3, Prompt: "  line one\n  " + long}, true
		}
		return AgentInfo{}, false
	}})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	wait := func(want int) []Checkpoint {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if list, _ := f.svc.List(f.ws.ID); len(list) == want {
				return list
			}
			time.Sleep(10 * time.Millisecond)
		}
		list, _ := f.svc.List(f.ws.ID)
		t.Fatalf("等待 %d 个检查点超时，得到 %d", want, len(list))
		return nil
	}
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	wait(1)
	f.svc.ObserveAgent(f.ws.ID, "run2", "done")
	f.svc.ObserveAgent(f.ws.ID, "run2", "working")
	list := wait(2)
	cp := list[0]
	if cp.Run != "run2" || cp.Agent != "修 bug" || cp.CLI != "codex" || cp.Turn != 3 {
		t.Fatalf("记录的 Agent 不对：%+v", cp)
	}
	if utf8.RuneCountInString(cp.Prompt) != 80 || !strings.HasPrefix(cp.Prompt, "line one 改") || !strings.HasSuffix(cp.Prompt, "…") {
		t.Fatalf("prompt 摘要不对：%q", cp.Prompt)
	}
	if list[1].Run != "run1" || list[1].Agent != "" {
		t.Fatalf("run1 记录不对：%+v", list[1])
	}
	// The same run again with the same trees is still deduplicated.
	f.svc.autoMu.Lock()
	delete(f.svc.lastAuto, autoKey(f.ws.ID, "run2"))
	f.svc.autoMu.Unlock()
	f.svc.ObserveAgent(f.ws.ID, "run2", "done")
	f.svc.ObserveAgent(f.ws.ID, "run2", "working")
	time.Sleep(300 * time.Millisecond)
	wait(2)
	// A removed run forgets its interval mark.
	f.svc.ObserveAgent(f.ws.ID, "run1", "")
	f.svc.autoMu.Lock()
	_, kept := f.svc.lastAuto[autoKey(f.ws.ID, "run1")]
	f.svc.autoMu.Unlock()
	if kept {
		t.Fatal("run 移除后应清掉节流标记")
	}
}

// C-02: the throttle no longer swallows a second run in one workspace.
func TestAutoSecondRunWithinIntervalIsNotThrottled(t *testing.T) {
	var elapsed atomic.Int64
	origin := time.Now()
	f := newFixture(t, Options{MinInterval: 2 * time.Minute, Now: func() time.Time { return origin.Add(time.Duration(elapsed.Load())) }})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	f.svc.ObserveAgent(f.ws.ID, "a", "working")
	elapsed.Store(int64(time.Minute))
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "by a\n")
	f.svc.ObserveAgent(f.ws.ID, "b", "working")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if list, _ := f.svc.List(f.ws.ID); len(list) == 2 && list[0].Run == "b" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	list, _ := f.svc.List(f.ws.ID)
	t.Fatalf("1 分钟后第二个 Agent 应有自己的检查点：%d", len(list))
}

// C-03: the plan warns about working Agents in the restored workspace itself
// (wherever their cwd is) and in other workspaces on the same repository.
func TestPlanWarnsAboutAgentsInThisWorkspace(t *testing.T) {
	var busy []BusyAgent
	f := newFixture(t, Options{Busy: func() ([]BusyAgent, error) { return busy, nil }})
	other, err := f.store.Create("另一个", f.ws.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	base := f.create(TriggerManual)
	busy = []BusyAgent{
		{WorkspaceID: other.ID, Run: "other-same", Title: "别处", Cwd: filepath.Join(f.repos[0], "sub")},
		{WorkspaceID: f.ws.ID, Run: "self-in", Title: "本地", Cwd: f.repos[1]},
		{WorkspaceID: f.ws.ID, Run: "self-out", Title: "根外", Cwd: f.base},
		{WorkspaceID: other.ID, Run: "other-elsewhere", Cwd: f.base},
	}
	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	byRun := map[string]Warning{}
	for _, w := range plan.Warnings {
		byRun[w.Run] = w
	}
	if len(plan.Warnings) != 3 || !plan.Warnings[0].Self || !plan.Warnings[1].Self || plan.Warnings[2].Self {
		t.Fatalf("警告应先列本工作区：%+v", plan.Warnings)
	}
	if w := byRun["self-in"]; !w.Self || w.Repo != "web" || w.WorkspaceID != f.ws.ID {
		t.Fatalf("本工作区 Agent：%+v", w)
	}
	if w := byRun["self-out"]; !w.Self || w.Repo != "" {
		t.Fatalf("cwd 不在仓库内的本工作区 Agent 也要警告：%+v", w)
	}
	if w := byRun["other-same"]; w.Self || w.Repo != "api" {
		t.Fatalf("另一工作区同仓库 Agent：%+v", w)
	}
	if _, ok := byRun["other-elsewhere"]; ok {
		t.Fatal("另一工作区不相关仓库的 Agent 不应警告")
	}
	// BG60-01: an Agent list that cannot be read is no list of none.
	f.svc.busy = func() ([]BusyAgent, error) { return nil, errors.New("ptyd 没有回应") }
	if _, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil); err == nil || !strings.Contains(err.Error(), "ptyd 没有回应") {
		t.Fatalf("plan without the Agent list: %v", err)
	}
}

// worktreeFixture is a workspace whose only root is a linked worktree of a
// main repository (the task layout), plus optionally a second worktree.
func worktreeFixture(t *testing.T, f *fixture, names ...string) (workspace.Workspace, string, []string) {
	t.Helper()
	main := filepath.Join(f.base, "main")
	initRepo(t, main, map[string]string{"m.txt": "main\n"})
	var trees []string
	for _, n := range names {
		wt := filepath.Join(f.base, "wt-"+n)
		gitRun(t, main, "worktree", "add", "-q", "-b", n, wt)
		real, err := filepath.EvalSymlinks(wt)
		if err != nil {
			t.Fatal(err)
		}
		trees = append(trees, real)
	}
	_, ws, err := f.store.CreateProject("任务", trees[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, wt := range trees[1:] {
		if _, _, err := f.store.AddProjectRoot(ws.ProjectID, wt); err != nil {
			t.Fatal(err)
		}
	}
	return ws, main, trees
}

// purgeWorkspace backs a deleted workspace's checkpoints up and purges the
// backup: every ref goes.
func purgeWorkspace(t *testing.T, svc *Service, ws string) {
	t.Helper()
	dir := t.TempDir()
	if err := svc.BackupData(ws, dir, "b1"); err != nil {
		t.Fatal(err)
	}
	if err := svc.PurgeData(ws, dir); err != nil {
		t.Fatal(err)
	}
}

func checkpointRefs(t *testing.T, main string) string {
	t.Helper()
	return gitRun(t, main, "for-each-ref", "--format=%(refname)", "refs/argo/")
}

// C-04: refs of a removed linked worktree live in the main repository and
// are still moved and purged when the workspace goes away.
func TestCleanupDeletesRefsAfterWorktreeRemoval(t *testing.T) {
	f := newFixture(t, Options{})
	ws, main, trees := worktreeFixture(t, f, "task")
	res, err := f.svc.Create(ws.ID, TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	mainGit, _ := filepath.EvalSymlinks(filepath.Join(main, ".git"))
	if res.Checkpoint.Repos[0].CommonDir != mainGit {
		t.Fatalf("commonDir = %q，期望 %q", res.Checkpoint.Repos[0].CommonDir, mainGit)
	}
	writeFile(t, filepath.Join(trees[0], "m.txt"), "changed\n")
	if _, err := f.svc.CompareCheckpoint(ws.ID, res.Checkpoint.ID, ""); err != nil {
		t.Fatal(err)
	}
	if refs := checkpointRefs(t, main); !strings.Contains(refs, res.Checkpoint.ID) || !strings.Contains(refs, "compare/current") {
		t.Fatalf("主仓库里应有检查点和对比引用：%q", refs)
	}
	gitRun(t, main, "worktree", "remove", "--force", trees[0])
	purgeWorkspace(t, f.svc, ws.ID)
	if refs := checkpointRefs(t, main); refs != "" {
		t.Fatalf("删除 worktree 后清理应删到主仓库的引用：%q", refs)
	}
}

// C-04: retention also reaches the main repository after the worktree went.
func TestPruneReachesRemovedWorktreeRefs(t *testing.T) {
	f := newFixture(t, Options{Keep: 1})
	ws, main, trees := worktreeFixture(t, f, "task")
	first, err := f.svc.Create(ws.ID, TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// A second checkpoint from another root spelling of the same project
	// is not possible once the worktree is gone, so drop the old one by an
	// explicit cleanup instead.
	gitRun(t, main, "worktree", "remove", "--force", trees[0])
	if _, err := pruneConfirmed(f, ws.ID, 0); err != nil {
		t.Fatal(err)
	}
	if refs := checkpointRefs(t, main); strings.Contains(refs, first.Checkpoint.ID) {
		t.Fatalf("清理应删掉主仓库里的引用：%q", refs)
	}
}

// C-04: two worktrees of one repository in one workspace share their refs;
// the second must not overwrite the first's checkpoint ref.
func TestTwoWorktreesOfOneRepoKeepBothRefs(t *testing.T) {
	f := newFixture(t, Options{})
	ws, main, trees := worktreeFixture(t, f, "one", "two")
	writeFile(t, filepath.Join(trees[1], "m.txt"), "two\n")
	res, err := f.svc.Create(ws.ID, TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Checkpoint.Repos) != 2 {
		t.Fatalf("应有两个仓库：%+v", res.Checkpoint.Repos)
	}
	for _, r := range res.Checkpoint.Repos {
		ref := repoRef(ws.ID, res.Checkpoint.ID, r)
		if got := gitRun(t, main, "rev-parse", ref); got != r.Commit {
			t.Fatalf("%s 的引用 %s 指向 %s，期望 %s", r.Name, ref, got, r.Commit)
		}
	}
	writeFile(t, filepath.Join(trees[1], "m.txt"), "later\n")
	out, err := f.restoreConfirmed(ws.ID, res.Checkpoint.ID, "", nil, RestoreOptions{})
	if err != nil || len(out.Failed) != 0 || readFile(t, filepath.Join(trees[1], "m.txt")) != "two\n" {
		t.Fatalf("第二个 worktree 应能恢复：%+v %v", out, err)
	}
	purgeWorkspace(t, f.svc, ws.ID)
	if refs := checkpointRefs(t, main); refs != "" {
		t.Fatalf("清理后应无引用：%q", refs)
	}
}

// C-04: usage counts only what the checkpoint refs keep alive; prune keeps
// the newest N per kind and removes the compare ref.
func TestUsageAndPrune(t *testing.T) {
	f := newFixture(t, Options{})
	big := strings.Repeat("0123456789abcdef", 1<<14) // 256 KiB, poorly compressible enough
	for i := 0; i < 3; i++ {
		writeFile(t, filepath.Join(f.repos[0], "big.bin"), big+string(rune('a'+i)))
		f.create(TriggerManual)
	}
	u, err := f.svc.Usage(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u.Refs != 6 || len(u.Repos) != 2 {
		t.Fatalf("引用数应为 6（3 个检查点 × 2 仓库）：%+v", u)
	}
	if u.Bytes <= 0 {
		t.Fatalf("占用应大于 0：%+v", u)
	}
	list, _ := f.svc.List(f.ws.ID)
	if _, err := f.svc.CompareCheckpoint(f.ws.ID, list[0].ID, f.repos[0]); err != nil {
		t.Fatal(err)
	}
	left, err := pruneConfirmed(f, f.ws.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 1 || left[0].ID != list[0].ID {
		t.Fatalf("应只保留最新一个：%+v", left)
	}
	if refs := checkpointRefs(t, f.repos[0]); strings.Count(refs, "\n")+1 != 1 || strings.Contains(refs, "compare") {
		t.Fatalf("清理后 api 仓库应只剩 1 个引用：%q", refs)
	}
	if _, err := pruneConfirmed(f, f.ws.ID, 0); err != nil {
		t.Fatal(err)
	}
	if u, _ := f.svc.Usage(f.ws.ID); u.Refs != 0 || u.Bytes != 0 {
		t.Fatalf("全部清理后应为 0：%+v", u)
	}
	if _, err := f.svc.Prune(f.ws.ID, -1, []string{}, false); err == nil {
		t.Fatal("keep < 0 应拒绝")
	}
}

// C-04: usage leaves out what the user's own refs keep alive: a checkpoint
// with no changes over a HEAD holding a large file costs only its commits.
func TestUsageExcludesUserReachableObjects(t *testing.T) {
	f := newFixture(t, Options{})
	big := make([]byte, 512<<10) // random: zlib cannot shrink it
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repos[0], "big.bin"), big, 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, f.repos[0], "add", "big.bin")
	gitRun(t, f.repos[0], "commit", "-qm", "big")
	f.create(TriggerManual)
	u, err := f.svc.Usage(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u.Refs != 2 || u.Bytes <= 0 || u.Bytes > 16<<10 {
		t.Fatalf("没有改动的检查点只应占用自身的提交对象：%+v", u)
	}
}

// confirmedStaged is the staged list a confirmation dialog for plan shows.
func confirmedStaged(plan Plan) []StagedRef {
	out := []StagedRef{}
	for _, rp := range plan.Repos {
		for _, c := range rp.Staged {
			out = append(out, StagedRef{Repo: rp.Path, Rel: c.Rel})
		}
	}
	return out
}

// resetConfirmed plans and then restores with resetIndex and exactly the
// staged list that plan showed, like the page does.
func (f *fixture) resetConfirmed(cpID, repo string, paths []string) (RestoreResult, error) {
	f.t.Helper()
	plan, err := f.svc.PlanRestore(f.ws.ID, cpID, repo, paths)
	if err != nil {
		return RestoreResult{}, err
	}
	return f.svc.Restore(f.ws.ID, cpID, repo, paths, RestoreOptions{ResetIndex: true, Staged: confirmedStaged(plan), Files: confirmedFiles(plan)})
}

// pruneConfirmed previews a cleanup and confirms exactly its remove list
// (and the second confirmation for keep 0), like the page does.
func pruneConfirmed(f *fixture, wsID string, keep int) ([]Checkpoint, error) {
	f.t.Helper()
	plan, err := f.svc.PlanPrune(wsID, keep)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, it := range plan.Remove {
		ids = append(ids, it.ID)
	}
	return f.svc.Prune(wsID, keep, ids, keep == 0)
}

func TestSeedIndexRemovesTempDestOnLockRace(t *testing.T) {
	gitDir := t.TempDir()
	idxPath := filepath.Join(gitDir, "index")
	if err := syscall.Mkfifo(idxPath, 0600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "temp-index")
	writerDone := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(idxPath, os.O_WRONLY, 0)
		if err != nil {
			writerDone <- err
			return
		}
		_, werr := f.Write([]byte("DIRC-fake-index-bytes"))
		// Create index.lock while seedIndex is reading the index, before EOF.
		lerr := os.WriteFile(filepath.Join(gitDir, "index.lock"), []byte("lock"), 0600)
		cerr := f.Close()
		if werr != nil {
			writerDone <- werr
		} else if lerr != nil {
			writerDone <- lerr
		} else {
			writerDone <- cerr
		}
	}()
	res := seedIndex(gitDir, dest)
	if err := <-writerDone; err != nil {
		t.Fatal(err)
	}
	if res != seedSkipped {
		t.Fatalf("seedIndex result = %v, want seedSkipped", res)
	}
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("seedIndex left copied temp dest behind on index.lock race: %v", err)
	}
}

func TestSnapshotAllowBusyFalseReturnsBusyOnSeedIndexLockRace(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	gitDir := filepath.Join(repo, ".git")
	idxPath := filepath.Join(gitDir, "index")
	origIdx, err := os.ReadFile(idxPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(idxPath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(idxPath, 0600); err != nil {
		_ = os.WriteFile(idxPath, origIdx, 0600)
		t.Skipf("mkfifo: %v", err)
	}
	defer func() {
		_ = os.Remove(filepath.Join(gitDir, "index.lock"))
		_ = os.Remove(idxPath)
		_ = os.WriteFile(idxPath, origIdx, 0600)
	}()

	writerDone := make(chan error, 1)
	go func() {
		w, err := os.OpenFile(idxPath, os.O_WRONLY, 0)
		if err != nil {
			writerDone <- err
			return
		}
		_, werr := w.Write(origIdx)
		// Create index.lock after gitx.BusyReason passed and while seedIndex is copying.
		lerr := os.WriteFile(filepath.Join(gitDir, "index.lock"), []byte("lock"), 0600)
		cerr := w.Close()
		if werr != nil {
			writerDone <- werr
		} else if lerr != nil {
			writerDone <- lerr
		} else {
			writerDone <- cerr
		}
	}()

	_, err = f.svc.snapshot(context.Background(), repo, false)
	if werr := <-writerDone; werr != nil {
		t.Fatal(werr)
	}
	var busy *busyError
	if !errors.As(err, &busy) || !strings.Contains(busy.Reason, "index.lock") {
		t.Fatalf("snapshot(allowBusy=false) on seedIndex lock race = %v, want *busyError mentioning index.lock", err)
	}
}
