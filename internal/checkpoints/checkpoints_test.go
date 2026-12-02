package checkpoints

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/workspace"
)

func TestLock(t *testing.T) {
	f := newFixture(t, Options{})
	t.Run("released workspaces leave no locks", func(t *testing.T) {
		for i := 0; i < 200; i++ {
			unlock := f.svc.lock(fmt.Sprint(i))
			unlock()
		}
		if n := len(f.svc.locks); n != 0 {
			t.Fatalf("retained %d idle workspace locks", n)
		}
	})
	t.Run("waiters keep sharing the same lock", func(t *testing.T) {
		var wg sync.WaitGroup
		var inside, overlaps atomic.Int32
		for i := 0; i < 200; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 10; j++ {
					unlock := f.svc.lock("shared")
					if inside.Add(1) != 1 {
						overlaps.Add(1)
					}
					runtime.Gosched()
					inside.Add(-1)
					unlock()
				}
			}()
		}
		wg.Wait()
		if n := overlaps.Load(); n != 0 {
			t.Fatalf("%d overlapping writers", n)
		}
		if n := len(f.svc.locks); n != 0 {
			t.Fatalf("retained %d locks after waiters finished", n)
		}
	})
}

func TestInvalidSettingsAreBackedUp(t *testing.T) {
	base := t.TempDir()
	for key, dir := range map[string]string{"HOME": "home", "XDG_STATE_HOME": "state", "XDG_DATA_HOME": "data", "XDG_CONFIG_HOME": "config"} {
		t.Setenv(key, filepath.Join(base, dir))
	}
	p := filepath.Join(base, "state/loom/checkpoints/settings.json")
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	input := []byte(`{"auto":true,`)
	if err := os.WriteFile(p, input, 0644); err != nil {
		t.Fatal(err)
	}
	s, err := New(Options{Store: workspace.OpenAt(filepath.Join(base, "workspaces.json"))})
	if err != nil {
		t.Fatalf("optional settings blocked startup: %v", err)
	}
	defer s.Close()
	w := s.StartupWarning()
	if w == nil || w.Reason == "" || !strings.Contains(w.Message, w.Backup) {
		t.Fatalf("warning: %+v", w)
	}
	if got, err := os.ReadFile(w.Backup); err != nil || string(got) != string(input) {
		t.Fatalf("backup: %q %v", got, err)
	}
	if info, err := os.Stat(w.Backup); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("backup mode: %v %v", info, err)
	}
	if cfg := s.Settings(); cfg.Auto || cfg.Keep != DefaultKeep {
		t.Fatalf("reset settings: %+v", cfg)
	}
}

// fixture is a private HOME-shaped state dir, a workspace with two explicit
// repositories and a running checkpoint service.
type fixture struct {
	t     *testing.T
	base  string
	store *workspace.Store
	svc   *Service
	ws    workspace.Workspace
	repos [2]string
}

func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func gitTry(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func initRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "init", "-q", "-b", "main")
	gitRun(t, dir, "config", "user.name", "Test")
	gitRun(t, dir, "config", "user.email", "test@example.com")
	for name, body := range files {
		writeFile(t, filepath.Join(dir, name), body)
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-qm", "init")
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func newFixture(t *testing.T, opts Options) *fixture {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	for _, d := range []string{"state", "config"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{t: t, base: base, store: workspace.OpenAt(filepath.Join(base, "config", "workspaces.json"))}
	f.repos[0] = filepath.Join(base, "api")
	f.repos[1] = filepath.Join(base, "web")
	initRepo(t, f.repos[0], map[string]string{"a.txt": "one\n", "sub/b.txt": "bee\n"})
	initRepo(t, f.repos[1], map[string]string{"w.txt": "web\n"})
	project, ws, err := f.store.CreateProject("项目", f.repos[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.store.AddProjectRoot(project.ID, f.repos[1]); err != nil {
		t.Fatal(err)
	}
	f.ws = ws
	opts.Store = f.store
	if opts.Now == nil {
		opts.Now = time.Now
	}
	svc, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	f.svc = svc
	t.Cleanup(svc.Close)
	return f
}

func (f *fixture) create(trigger string) Checkpoint {
	f.t.Helper()
	res, err := f.svc.Create(f.ws.ID, trigger, "", "")
	if err != nil {
		f.t.Fatalf("Create(%s): %v", trigger, err)
	}
	return res.Checkpoint
}

func head(t *testing.T, repo string) string {
	return gitRun(t, repo, "rev-parse", "HEAD")
}

func branch(t *testing.T, repo string) string {
	return gitRun(t, repo, "rev-parse", "--abbrev-ref", "HEAD")
}

func status(t *testing.T, repo string) string {
	return gitRun(t, repo, "status", "--porcelain=v1", "--untracked-files=all")
}

func indexHash(t *testing.T, repo string) string {
	b, err := os.ReadFile(filepath.Join(repo, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func stashList(t *testing.T, repo string) string {
	return gitRun(t, repo, "stash", "list")
}

func TestCreateDoesNotTouchUserGitState(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	// A non-empty stash must survive checkpoint creation too.
	writeFile(t, filepath.Join(repo, "stashed.txt"), "stash me\n")
	gitRun(t, repo, "add", "stashed.txt")
	gitRun(t, repo, "stash", "push", "-u", "-m", "checkpoint-preserve")
	writeFile(t, filepath.Join(repo, "a.txt"), "dirty\n")
	writeFile(t, filepath.Join(repo, "untracked.txt"), "new\n")
	gitRun(t, repo, "add", "a.txt") // a staged change must stay staged
	writeFile(t, filepath.Join(repo, "staged-only.txt"), "staged\n")
	gitRun(t, repo, "add", "staged-only.txt")

	before := struct{ head, branch, status, index, stash string }{
		head(t, repo), branch(t, repo), status(t, repo), indexHash(t, repo), stashList(t, repo),
	}
	cp := f.create(TriggerManual)
	after := struct{ head, branch, status, index, stash string }{
		head(t, repo), branch(t, repo), status(t, repo), indexHash(t, repo), stashList(t, repo),
	}
	if before != after {
		t.Fatalf("用户 git 状态发生变化：\nbefore=%+v\nafter=%+v", before, after)
	}
	if len(cp.Repos) != 2 {
		t.Fatalf("应记录两个仓库，得到 %d: %+v", len(cp.Repos), cp.Repos)
	}
	for _, r := range cp.Repos {
		if out, err := gitTry(t, r.Path, "rev-parse", "--verify", refName(f.ws.ID, cp.ID)); err != nil {
			t.Fatalf("引用不存在：%v %s", err, out)
		}
	}
}

func TestGitignoreIsRespectedAndOversizeUntrackedSkipped(t *testing.T) {
	f := newFixture(t, Options{MaxFileSize: 16})
	repo := f.repos[0]
	writeFile(t, filepath.Join(repo, ".gitignore"), "ignored.txt\n")
	gitRun(t, repo, "add", ".gitignore")
	gitRun(t, repo, "commit", "-qm", "ignore")
	writeFile(t, filepath.Join(repo, "ignored.txt"), "do not snapshot\n")
	writeFile(t, filepath.Join(repo, "huge.bin"), strings.Repeat("x", 1024))
	writeFile(t, filepath.Join(repo, "small.txt"), "small\n")
	// A large tracked file must still be included.
	writeFile(t, filepath.Join(repo, "tracked-large.bin"), strings.Repeat("y", 4096))
	gitRun(t, repo, "add", "tracked-large.bin")
	gitRun(t, repo, "commit", "-qm", "large tracked")

	cp := f.create(TriggerManual)
	var api Repo
	for _, r := range cp.Repos {
		if r.Path == realPath(t, repo) {
			api = r
		}
	}
	if api.Commit == "" {
		t.Fatalf("没有记录 api 仓库：%+v", cp.Repos)
	}
	files := strings.Split(gitRun(t, repo, "ls-tree", "-r", "--name-only", api.Commit), "\n")
	has := func(name string) bool {
		for _, f := range files {
			if f == name {
				return true
			}
		}
		return false
	}
	if has("ignored.txt") {
		t.Fatal(".gitignore 里的文件不应进入快照")
	}
	if has("huge.bin") {
		t.Fatal("超限未跟踪文件不应进入快照")
	}
	if !has("small.txt") || !has("tracked-large.bin") {
		t.Fatalf("普通未跟踪文件和已跟踪大文件都应进入快照：%v", files)
	}
	found := false
	for _, name := range api.SkippedFiles {
		if name == "huge.bin" {
			found = true
		}
	}
	if !found {
		t.Fatalf("结果应列出被跳过的大文件：%+v", api.SkippedFiles)
	}
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBusyRepositoriesAreSkipped(t *testing.T) {
	f := newFixture(t, Options{})
	lock := filepath.Join(f.repos[0], ".git", "index.lock")
	if err := os.WriteFile(lock, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.Create(f.ws.ID, TriggerManual, "", "")
	if err != nil {
		t.Fatalf("另一个仓库仍应创建：%v", err)
	}
	if len(res.Checkpoint.Repos) != 1 || len(res.Checkpoint.Skipped) != 1 {
		t.Fatalf("应跳过锁定仓库：%+v", res.Checkpoint)
	}
	if !strings.Contains(res.Checkpoint.Skipped[0].Reason, "index.lock") {
		t.Fatalf("跳过原因应说明 index.lock：%q", res.Checkpoint.Skipped[0].Reason)
	}
	os.Remove(lock)

	// A merge in progress is reported distinctly.
	if err := os.WriteFile(filepath.Join(f.repos[0], ".git", "MERGE_HEAD"), []byte(head(t, f.repos[0])+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err = f.svc.Create(f.ws.ID, TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Checkpoint.Skipped[0].Reason, "合并") {
		t.Fatalf("应说明正在合并：%q", res.Checkpoint.Skipped[0].Reason)
	}
	os.Remove(filepath.Join(f.repos[0], ".git", "MERGE_HEAD"))

	// A rebase directory is reported distinctly.
	if err := os.Mkdir(filepath.Join(f.repos[0], ".git", "rebase-merge"), 0700); err != nil {
		t.Fatal(err)
	}
	res, err = f.svc.Create(f.ws.ID, TriggerManual, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Checkpoint.Skipped[0].Reason, "rebase") {
		t.Fatalf("应说明正在 rebase：%q", res.Checkpoint.Skipped[0].Reason)
	}
}

func sameRefCounts(a, b map[string][2]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestDedupeIdenticalTrees(t *testing.T) {
	f := newFixture(t, Options{})
	// Count refs through the same for-each-ref the service uses, plus every
	// ref under refs/argo/ so a stray duplicate cannot hide behind the prefix.
	refCounts := func(t *testing.T) map[string][2]int {
		t.Helper()
		out := map[string][2]int{}
		for _, repo := range f.repos {
			names, err := f.svc.listRefs(context.Background(), repo, f.ws.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw := strings.TrimSpace(gitRun(t, repo, "for-each-ref", "--format=%(refname)", "refs/argo/"))
			n := 0
			if raw != "" {
				n = len(strings.Split(raw, "\n"))
			}
			out[repo] = [2]int{len(names), n}
		}
		return out
	}
	first := f.create(TriggerManual)
	before := refCounts(t)
	for _, repo := range f.repos {
		if before[repo] != [2]int{1, 1} {
			t.Fatalf("第一个检查点应只写一个引用：%s %v", repo, before[repo])
		}
	}
	for i := 0; i < 2; i++ {
		second, err := f.svc.Create(f.ws.ID, TriggerManual, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !second.Unchanged || second.Checkpoint.ID != first.ID {
			t.Fatalf("相同快照不应重复记录：%+v", second)
		}
		if after := refCounts(t); !sameRefCounts(before, after) {
			t.Fatalf("去重分支不得新增引用：before=%v after=%v", before, after)
		}
	}
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "changed\n")
	third := f.create(TriggerManual)
	if third.ID == first.ID {
		t.Fatal("内容变化后应产生新检查点")
	}
	list, err := f.svc.List(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("应只有两个检查点，得到 %d", len(list))
	}
}

func TestRestorePreCheckpointDedupeLeavesNoRef(t *testing.T) {
	f := newFixture(t, Options{})
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "changed\n")
	latest := f.create(TriggerManual)

	before := map[string]int{}
	for _, repo := range f.repos {
		names, err := f.svc.listRefs(context.Background(), repo, f.ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		before[repo] = len(names)
	}
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.PreUnchanged || res.PreCheckpoint.ID != latest.ID {
		t.Fatalf("恢复前快照与上一个检查点相同，应复用上一个检查点：%+v", res)
	}
	for _, repo := range f.repos {
		names, err := f.svc.listRefs(context.Background(), repo, f.ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(names) != before[repo] {
			t.Fatalf("恢复前检查点去重后不得新增引用：%s before=%d after=%d", repo, before[repo], len(names))
		}
	}
}

func TestRetentionPrunesRefs(t *testing.T) {
	f := newFixture(t, Options{Keep: 2})
	var cps []Checkpoint
	for i := 0; i < 3; i++ {
		writeFile(t, filepath.Join(f.repos[0], "a.txt"), strings.Repeat("x", i+1))
		cps = append(cps, f.create(TriggerManual))
	}
	list, err := f.svc.List(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != cps[2].ID || list[1].ID != cps[1].ID {
		t.Fatalf("应保留最近 2 个：%+v", list)
	}
	for _, r := range cps[0].Repos {
		if out, err := gitTry(t, r.Path, "rev-parse", "--verify", refName(f.ws.ID, cps[0].ID)); err == nil {
			t.Fatalf("最旧检查点的引用应被删除：%s %s", r.Path, out)
		}
	}
}

func TestRestoreWholeAndUndo(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	writeFile(t, filepath.Join(repo, ".gitignore"), "ignored.txt\n")
	gitRun(t, repo, "add", ".gitignore")
	gitRun(t, repo, "commit", "-qm", "ignore")
	base := f.create(TriggerManual)
	oldA := readFile(t, filepath.Join(repo, "a.txt"))
	writeFile(t, filepath.Join(repo, "a.txt"), "changed\n")
	writeFile(t, filepath.Join(repo, "sub/b.txt"), "changed\n")
	writeFile(t, filepath.Join(repo, "new.txt"), "new\n")
	writeFile(t, filepath.Join(repo, "ignored.txt"), "keep me\n")

	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var apiPlan *RepoPlan
	for i := range plan.Repos {
		if plan.Repos[i].Path == realPath(t, repo) {
			apiPlan = &plan.Repos[i]
		}
	}
	if apiPlan == nil || len(apiPlan.Rewrite) != 2 || len(apiPlan.Delete) != 1 {
		t.Fatalf("计划应改写 2 个、删除 1 个：%+v", plan.Repos)
	}
	if apiPlan.Delete[0].Rel != "new.txt" {
		t.Fatalf("只应删除检查点里没有的未忽略文件：%+v", apiPlan.Delete)
	}
	// Restore only writes the working tree; capture the user's git identity,
	// branch, index bytes and stash first.
	headBefore, branchBefore, indexBefore, stashBefore := head(t, repo), branch(t, repo), indexHash(t, repo), stashList(t, repo)
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if head(t, repo) != headBefore || branch(t, repo) != branchBefore || indexHash(t, repo) != indexBefore || stashList(t, repo) != stashBefore {
		t.Fatal("恢复只应改工作树：HEAD、分支、index 或 stash 发生变化")
	}
	if res.Failures() {
		t.Fatalf("恢复失败：%+v", res.Failed)
	}
	if readFile(t, filepath.Join(repo, "a.txt")) != oldA {
		t.Fatal("a.txt 应恢复")
	}
	if _, err := os.Stat(filepath.Join(repo, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("检查点里不存在的新文件应被删除")
	}
	if readFile(t, filepath.Join(repo, "ignored.txt")) != "keep me\n" {
		t.Fatal("被 ignore 的文件不应删除")
	}
	if res.PreCheckpoint.Trigger != TriggerRestore || res.PreCheckpoint.RestoreOf != base.ID {
		t.Fatalf("恢复前检查点不正确：%+v", res.PreCheckpoint)
	}
	// The pre-restore checkpoint can undo the restore.
	if _, err := f.restoreConfirmed(f.ws.ID, res.PreCheckpoint.ID, "", nil, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(repo, "a.txt")) != "changed\n" {
		t.Fatal("用恢复前检查点应撤销恢复")
	}
	if readFile(t, filepath.Join(repo, "new.txt")) != "new\n" {
		t.Fatal("恢复前检查点应恢复被删除的新文件")
	}
}

func TestRestoreSingleFileAndSingleRepo(t *testing.T) {
	f := newFixture(t, Options{})
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "api changed\n")
	writeFile(t, filepath.Join(f.repos[0], "sub/b.txt"), "api changed\n")
	writeFile(t, filepath.Join(f.repos[1], "w.txt"), "web changed\n")

	// Single file: only a.txt changes back.
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, f.repos[0], []string{filepath.Join(f.repos[0], "a.txt")}, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rewritten) != 1 || res.Rewritten[0].Rel != "a.txt" {
		t.Fatalf("单文件恢复范围不正确：%+v", res.Rewritten)
	}
	if readFile(t, filepath.Join(f.repos[0], "sub/b.txt")) != "api changed\n" {
		t.Fatal("其他文件不应被单文件恢复影响")
	}
	if readFile(t, filepath.Join(f.repos[0], "a.txt")) != "one\n" {
		t.Fatal("a.txt 应恢复")
	}

	// Single repo: the second repository stays changed.
	res, err = f.restoreConfirmed(f.ws.ID, base.ID, f.repos[0], nil, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rewritten) != 1 || res.Rewritten[0].Rel != "sub/b.txt" {
		t.Fatalf("单仓库恢复范围不正确：%+v", res.Rewritten)
	}
	if readFile(t, filepath.Join(f.repos[1], "w.txt")) != "web changed\n" {
		t.Fatal("另一个仓库不应被单仓库恢复影响")
	}
}

func TestRestoreNeverTouchesCurrentOversizeFile(t *testing.T) {
	f := newFixture(t, Options{MaxFileSize: 16})
	repo := f.repos[0]
	log := filepath.Join(repo, "data.log")
	writeFile(t, log, "small\n") // recorded by the checkpoint
	base := f.create(TriggerManual)
	big := strings.Repeat("z", 1024) // now excluded from the current snapshot
	writeFile(t, log, big)

	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	var apiPlan RepoPlan
	for _, rp := range plan.Repos {
		if rp.Path == realPath(t, repo) {
			apiPlan = rp
		}
	}
	for _, ch := range append(append([]FileChange{}, apiPlan.Rewrite...), apiPlan.Delete...) {
		if ch.Rel == "data.log" {
			t.Fatalf("当前超限文件不得进入改写或删除：%+v", ch)
		}
	}
	skipped := false
	for _, s := range apiPlan.Skipped {
		if s.Rel == "data.log" && strings.Contains(s.Reason, "当前文件超过") {
			skipped = true
		}
	}
	if !skipped || plan.Skipped == 0 {
		t.Fatalf("计划应把当前超限文件列为跳过：%+v", apiPlan.Skipped)
	}
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, log); got != big {
		t.Fatal("恢复改写了当前超限文件，数据丢失")
	}
	found := false
	for _, s := range res.Skipped {
		if s.Rel == "data.log" {
			found = true
		}
	}
	if !found {
		t.Fatalf("恢复结果也应列出跳过项：%+v", res.Skipped)
	}
	// The same guarantee holds for an explicit single-file restore.
	res, err = f.restoreConfirmed(f.ws.ID, base.ID, repo, []string{log}, RestoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty || len(res.Rewritten) != 0 || readFile(t, log) != big {
		t.Fatalf("单文件恢复也不能触超限文件：%+v", res)
	}
}

func TestRestoreNeverDeletesFileOversizeAtCheckpoint(t *testing.T) {
	f := newFixture(t, Options{MaxFileSize: 16})
	repo := f.repos[0]
	log := filepath.Join(repo, "data.log")
	writeFile(t, log, strings.Repeat("z", 1024)) // skipped by the checkpoint
	base := f.create(TriggerManual)
	var cpRepo Repo
	for _, r := range base.Repos {
		if r.Path == realPath(t, repo) {
			cpRepo = r
		}
	}
	if len(cpRepo.SkippedFiles) != 0 {
		writeFile(t, log, "now small\n")

		plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		var apiPlan RepoPlan
		for _, rp := range plan.Repos {
			if rp.Path == realPath(t, repo) {
				apiPlan = rp
			}
		}
		for _, ch := range apiPlan.Delete {
			if ch.Rel == "data.log" {
				t.Fatalf("检查点里因超限未记录的路径不得删除")
			}
		}
		skipped := false
		for _, s := range apiPlan.Skipped {
			if s.Rel == "data.log" && strings.Contains(s.Reason, "创建检查点") {
				skipped = true
			}
		}
		if !skipped {
			t.Fatalf("计划应把检查点跳过的大文件列为跳过：%+v", apiPlan.Skipped)
		}
		res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if readFile(t, log) != "now small\n" {
			t.Fatal("检查点未记录的大文件被恢复删除或改写")
		}
		if len(res.Skipped) == 0 {
			t.Fatalf("恢复结果应保留跳过说明：%+v", res)
		}
	} else {
		t.Fatal("检查点应把超限未跟踪文件记入 skippedFiles")
	}
}

func TestSnapshotRecordsWorktreeNotStagedVersion(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	writeFile(t, filepath.Join(repo, "a.txt"), "staged version\n")
	gitRun(t, repo, "add", "a.txt")
	writeFile(t, filepath.Join(repo, "a.txt"), "worktree version\n")
	cp := f.create(TriggerManual)
	var apiRepo Repo
	for _, r := range cp.Repos {
		if r.Path == realPath(t, repo) {
			apiRepo = r
		}
	}
	if got := gitRun(t, repo, "show", apiRepo.Commit+":a.txt"); got != "worktree version" {
		t.Fatalf("快照必须记录工作树版本，得到 %q", got)
	}
	// The user's index still holds the staged version.
	if got := gitRun(t, repo, "show", ":a.txt"); got != "staged version" {
		t.Fatalf("真实 index 不应被改动，得到 %q", got)
	}
}

func TestSnapshotWithSplitIndex(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	gitRun(t, repo, "update-index", "--split-index")
	writeFile(t, filepath.Join(repo, "a.txt"), "split changed\n")
	cp := f.create(TriggerManual)
	var apiRepo Repo
	for _, r := range cp.Repos {
		if r.Path == realPath(t, repo) {
			apiRepo = r
		}
	}
	if apiRepo.Commit == "" {
		t.Fatal("split-index 仓库未创建快照")
	}
	if got := gitRun(t, repo, "show", apiRepo.Commit+":a.txt"); got != "split changed" {
		t.Fatalf("split-index 快照内容不正确：%q", got)
	}
}

func TestDropUnrecordedProtectsPathsChangedAfterPlan(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	base := f.create(TriggerManual)
	// These files exist now but are absent from the pre-restore checkpoint
	// tree (they appeared after it, or would be too large to record).
	writeFile(t, filepath.Join(repo, "late.txt"), "late\n")
	writeFile(t, filepath.Join(repo, "late-del.txt"), "late delete\n")
	var preRepo Repo
	for _, r := range base.Repos {
		if r.Path == realPath(t, repo) {
			preRepo = r
		}
	}
	plans := []RepoPlan{{
		Root: f.repos[0], Path: preRepo.Path, Name: preRepo.Name,
		Rewrite: []FileChange{{Path: filepath.Join(repo, "late.txt"), Rel: "late.txt", Status: "M"}},
		Delete:  []FileChange{{Path: filepath.Join(repo, "late-del.txt"), Rel: "late-del.txt", Status: "A"}},
	}}
	if err := f.svc.dropUnrecorded(context.Background(), plans, base); err != nil {
		t.Fatal(err)
	}
	if len(plans[0].Rewrite) != 0 || len(plans[0].Delete) != 0 {
		t.Fatalf("未进入恢复前检查点的路径必须被移出改写/删除：%+v", plans[0])
	}
	if len(plans[0].Skipped) != 2 {
		t.Fatalf("应把两个路径列入跳过：%+v", plans[0].Skipped)
	}
	for _, s := range plans[0].Skipped {
		if !strings.Contains(s.Reason, "未记录当前内容") {
			t.Fatalf("跳过原因应说明未记录：%+v", s)
		}
	}
}

func TestRestoreRefusesBusyRepo(t *testing.T) {
	f := newFixture(t, Options{})
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "dirty\n")
	if err := os.WriteFile(filepath.Join(f.repos[0], ".git", "index.lock"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := f.svc.PlanRestore(f.ws.ID, base.ID, f.repos[0], nil)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("进行中的 git 操作应明确拒绝恢复，得到 %v", err)
	}
	os.Remove(filepath.Join(f.repos[0], ".git", "index.lock"))
}

func TestCompareSpecAndCurrentSnapshot(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "compare me\n")
	indexBefore := indexHash(t, f.repos[0])
	cmp, err := f.svc.CompareCheckpoint(f.ws.ID, cp.ID, f.repos[0])
	if err != nil {
		t.Fatal(err)
	}
	if indexHash(t, f.repos[0]) != indexBefore {
		t.Fatal("对比不应改动真实 index")
	}
	if cmp.Spec.Kind != "refs" || cmp.Spec.Mode != "direct" || cmp.Spec.Base == "" || cmp.Spec.Head == "" {
		t.Fatalf("对比 spec 不正确：%+v", cmp.Spec)
	}
	if cmp.BaseCommit != cp.Repos[0].Commit && cmp.BaseCommit != cp.Repos[1].Commit {
		t.Fatalf("base 应是检查点提交：%+v", cmp)
	}
	if got := gitRun(t, f.repos[0], "show", cmp.Spec.Head+":a.txt"); got != "compare me" {
		t.Fatalf("对比的当前快照内容不正确：%q", got)
	}
	if out, err := gitTry(t, f.repos[0], "rev-parse", "--verify", "refs/argo/checkpoints/"+f.ws.ID+"/"+compareRef); err != nil {
		t.Fatalf("compare ref 不存在：%v %s", err, out)
	}
	// Multi-repo compare needs an explicit repository.
	if _, err := f.svc.CompareCheckpoint(f.ws.ID, cp.ID, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("多仓库对比应要求选择仓库，得到 %v", err)
	}
}

func TestCreateDoesNotResurrectADeletedWorkspace(t *testing.T) {
	f := newFixture(t, Options{})
	entered, release := make(chan struct{}), make(chan struct{})
	afterCreateGet = func(string) {
		close(entered)
		<-release
	}
	t.Cleanup(func() { afterCreateGet = func(string) {} })
	done := make(chan error, 1)
	go func() {
		_, err := f.svc.Create(f.ws.ID, TriggerManual, "", "")
		done <- err
	}()
	<-entered // Create has read the workspace but has not taken its lock
	if err := f.store.Delete(f.ws.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.BackupData(f.ws.ID, t.TempDir(), "b1"); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; !errors.Is(err, workspace.ErrNotFound) {
		t.Fatalf("Create on a workspace deleted while it waited: %v", err)
	}
	path, err := f.svc.statePath(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("deleted workspace's checkpoint state came back: %v", err)
	}
}

func TestAutoErrorForADeletedWorkspaceIsDropped(t *testing.T) {
	f := newFixture(t, Options{})
	f.svc.recordAuto(f.ws.ID, "", errors.New("snapshot failed"))
	if _, ok := f.svc.Settings().AutoErrors[f.ws.ID]; !ok {
		t.Fatal("fixture error was not recorded")
	}
	f.svc.recordAuto(f.ws.ID, "", workspace.ErrNotFound)
	if _, ok := f.svc.Settings().AutoErrors[f.ws.ID]; ok {
		t.Fatal("a deleted workspace kept an automatic-checkpoint failure row")
	}
}

func TestCloseStopsTheAutomaticWorker(t *testing.T) {
	f := newFixture(t, Options{MinInterval: 10 * time.Millisecond})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	f.svc.ObserveAgent(f.ws.ID, "run1", "done") // idle edge
	f.svc.Close()
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	// A closed service must not even record the transition, let alone queue a
	// snapshot after the daemon began shutting down.
	f.svc.autoMu.Lock()
	seen, pending := f.svc.seenAgents["run1"], f.svc.pending[autoKey(f.ws.ID, "run1")]
	f.svc.autoMu.Unlock()
	if seen != "done" || pending {
		t.Fatalf("closed service accepted a trigger: seen=%q pending=%v", seen, pending)
	}
	f.svc.Close() // idempotent (t.Cleanup calls it again)
}

func TestAutoTriggerIntervalAndBackground(t *testing.T) {
	var elapsed atomic.Int64
	origin := time.Now()
	f := newFixture(t, Options{MinInterval: time.Minute, Now: func() time.Time {
		return origin.Add(time.Duration(elapsed.Load()))
	}})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	waitCount := func(want int) []Checkpoint {
		f.t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			list, err := f.svc.List(f.ws.ID)
			if err == nil && len(list) == want {
				return list
			}
			time.Sleep(10 * time.Millisecond)
		}
		list, _ := f.svc.List(f.ws.ID)
		f.t.Fatalf("等待 %d 个检查点超时，得到 %d", want, len(list))
		return nil
	}
	// Unknown → working is a start of work too (loomd restarted, or the
	// switch was turned on while the Agent works).
	start := time.Now()
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("自动触发不应阻塞调用方，耗时 %s", d)
	}
	waitCount(1)
	// Within the interval a second transition of the same run does nothing,
	// even with changes.
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "changed\n")
	f.svc.ObserveAgent(f.ws.ID, "run1", "done")
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	time.Sleep(300 * time.Millisecond)
	if list, _ := f.svc.List(f.ws.ID); len(list) != 1 {
		t.Fatalf("同一 run 在最小间隔内不应重复创建：%d", len(list))
	}
	// waiting → working after the interval: the Agent goes on after the user
	// answered, and that continuation gets its own checkpoint.
	elapsed.Store(int64(2 * time.Minute))
	f.svc.ObserveAgent(f.ws.ID, "run1", "waiting")
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	waitCount(2)
	// error → working (a retry) after the interval as well.
	writeFile(t, filepath.Join(f.repos[0], "a.txt"), "changed again\n")
	elapsed.Store(int64(4 * time.Minute))
	f.svc.ObserveAgent(f.ws.ID, "run1", "error")
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	waitCount(3)
	// working → working is not a transition.
	elapsed.Store(int64(6 * time.Minute))
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	time.Sleep(150 * time.Millisecond)
	list := waitCount(3)
	for _, cp := range list {
		if cp.Trigger != TriggerAuto || cp.Run != "run1" {
			t.Fatalf("触发方式与 run 应为 auto/run1：%q %q", cp.Trigger, cp.Run)
		}
	}
}

func TestAutoFailureIsRecordedOnce(t *testing.T) {
	f := newFixture(t, Options{MinInterval: 10 * time.Millisecond})
	auto := true
	if _, err := f.svc.UpdateSettings(&auto, nil, false); err != nil {
		t.Fatal(err)
	}
	// Both repositories are busy: automatic creation fails explicitly.
	for _, repo := range f.repos {
		if err := os.WriteFile(filepath.Join(repo, ".git", "index.lock"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.svc.ObserveAgent(f.ws.ID, "run1", "done")
	f.svc.ObserveAgent(f.ws.ID, "run1", "working")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := f.svc.Settings()
		if e, ok := st.AutoErrors[f.ws.ID]; ok && strings.Contains(e.Message, "index.lock") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("自动检查点失败应记录在设置状态里：%+v", f.svc.Settings().AutoErrors)
}

func TestMissingProjectRootIsSkippedExplicitly(t *testing.T) {
	f := newFixture(t, Options{})
	if err := os.RemoveAll(f.repos[0]); err != nil {
		t.Fatal(err)
	}
	res, err := f.svc.Create(f.ws.ID, TriggerManual, "missing root", "")
	if err != nil {
		t.Fatalf("one missing repo should not fail the checkpoint: %v", err)
	}
	if len(res.Checkpoint.Repos) != 1 || len(res.Checkpoint.Skipped) != 1 ||
		!strings.Contains(res.Checkpoint.Skipped[0].Reason, "不可用") {
		t.Fatalf("result = %+v", res.Checkpoint)
	}
	// With every root gone the failure is explicit, with one reason per repo.
	if err := os.RemoveAll(f.repos[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Create(f.ws.ID, TriggerManual, "", ""); !errors.Is(err, ErrAllFailed) || !strings.Contains(err.Error(), f.repos[0]) {
		t.Fatalf("all roots missing: %v", err)
	}
}

func TestNewCleansStaleSnapshotIndexes(t *testing.T) {
	f := newFixture(t, Options{})
	tmp := filepath.Join(f.base, "state", "loom", "checkpoints", "tmp")
	stale := filepath.Join(tmp, "index-123456")
	if err := os.WriteFile(stale, []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale+".lock", []byte("lock"), 0600); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(tmp, "unrelated")
	if err := os.WriteFile(keep, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Store: f.store}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale index survived: %v", err)
	}
	if _, err := os.Stat(stale + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale index lock survived: %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("unrelated file was removed: %v", err)
	}
}

func TestPruneLockedIndependentRetention(t *testing.T) {
	s := &Service{keep: 30}
	st := stateFile{}
	for i := 0; i < 31; i++ {
		st.Checkpoints = append(st.Checkpoints, Checkpoint{ID: fmt.Sprintf("auto-%d", i), Trigger: TriggerAuto})
	}
	st.Checkpoints = append(st.Checkpoints, Checkpoint{ID: "manual-old", Trigger: TriggerManual})
	if err := s.pruneLocked("ws", &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Checkpoints) != 31 || st.Checkpoints[30].ID != "manual-old" {
		t.Fatalf("manual checkpoint lost: %+v", st.Checkpoints)
	}
}

func TestDropUnrecordedSpecialFilenamesGitlinkAndDirReplacement(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]

	// Create special pathspec-magic filenames and a directory with a child.
	specials := []string{":colon.txt", ":(bad)file.txt", ":!excl.txt"}
	for _, name := range specials {
		writeFile(t, filepath.Join(repo, name), "recorded\n")
	}
	writeFile(t, filepath.Join(repo, "sub/inside.txt"), "inside\n")

	// Create an embedded git repository (gitlink, mode 160000, IsDir() == true on disk).
	submod := filepath.Join(repo, "submod")
	initRepo(t, submod, map[string]string{"m.txt": "mod\n"})
	gitRun(t, repo, "add", "submod")
	gitRun(t, repo, "commit", "-qm", "add submod")

	pre := f.create(TriggerManual)
	var preRepo Repo
	for _, r := range pre.Repos {
		if r.Path == realPath(t, repo) {
			preRepo = r
		}
	}

	// Add an unrecorded special filename that is NOT in pre.Tree.
	writeFile(t, filepath.Join(repo, ":unrecorded.txt"), "later\n")

	plans := []RepoPlan{{
		Root: f.repos[0], Path: preRepo.Path, Name: preRepo.Name,
		Rewrite: []FileChange{
			{Path: filepath.Join(repo, ":colon.txt"), Rel: ":colon.txt", Status: "M"},
			{Path: filepath.Join(repo, ":(bad)file.txt"), Rel: ":(bad)file.txt", Status: "M"},
			{Path: filepath.Join(repo, ":!excl.txt"), Rel: ":!excl.txt", Status: "M"},
			{Path: filepath.Join(repo, "submod"), Rel: "submod", Status: "M"},
			// Directory in tree (`040000 tree`): must NOT count as a recorded file.
			{Path: filepath.Join(repo, "sub"), Rel: "sub", Status: "T"},
			// Invalid/synthetic path: must not cause git ls-tree exit 128.
			{Path: filepath.Join(repo, "a.txt"), Rel: "../synthetic", Status: "M"},
		},
		Delete: []FileChange{
			{Path: filepath.Join(repo, ":unrecorded.txt"), Rel: ":unrecorded.txt", Status: "A"},
			// Already missing on disk: dropped cleanly from Delete.
			{Path: filepath.Join(repo, "already-gone.txt"), Rel: "already-gone.txt", Status: "A"},
		},
	}}
	if err := f.svc.dropUnrecorded(context.Background(), plans, pre); err != nil {
		t.Fatalf("dropUnrecorded failed: %v", err)
	}
	kept := map[string]bool{}
	for _, c := range plans[0].Rewrite {
		kept[c.Rel] = true
	}
	for _, want := range append(specials, "submod") {
		if !kept[want] {
			t.Fatalf("expected %q to stay in Rewrite, got %+v", want, plans[0].Rewrite)
		}
	}
	if kept["sub"] {
		t.Fatalf("040000 tree entry 'sub' must be skipped, not kept: %+v", plans[0].Rewrite)
	}
	if kept["../synthetic"] {
		t.Fatalf("invalid synthetic path must be skipped, not kept: %+v", plans[0].Rewrite)
	}
	if len(plans[0].Delete) != 0 {
		t.Fatalf("expected Delete to be empty, got %+v", plans[0].Delete)
	}
	skipped := map[string]bool{}
	for _, s := range plans[0].Skipped {
		skipped[s.Rel] = true
	}
	for _, want := range []string{"sub", "../synthetic", ":unrecorded.txt"} {
		if !skipped[want] {
			t.Fatalf("expected %q in Skipped, got %+v", want, plans[0].Skipped)
		}
	}

	// Empty-need path: files absent on disk skip git ls-tree but still run compaction and sortSkipped.
	emptyPlans := []RepoPlan{{
		Root: f.repos[0], Path: preRepo.Path, Name: preRepo.Name,
		Rewrite: []FileChange{{Path: filepath.Join(repo, "absent-rw.txt"), Rel: "absent-rw.txt", Status: "D"}},
		Delete:  []FileChange{{Path: filepath.Join(repo, "absent-del.txt"), Rel: "absent-del.txt", Status: "A"}},
		Skipped: []SkippedFile{{Rel: "z.txt"}, {Rel: "a.txt"}},
	}}
	if err := f.svc.dropUnrecorded(context.Background(), emptyPlans, pre); err != nil {
		t.Fatalf("dropUnrecorded empty-need failed: %v", err)
	}
	if len(emptyPlans[0].Rewrite) != 1 || len(emptyPlans[0].Delete) != 0 {
		t.Fatalf("empty-need compaction mismatch: %+v", emptyPlans[0])
	}
	if emptyPlans[0].Skipped[0].Rel != "a.txt" || emptyPlans[0].Skipped[1].Rel != "z.txt" {
		t.Fatalf("empty-need did not sort Skipped: %+v", emptyPlans[0].Skipped)
	}
}

func TestDropUnrecordedStreamingFallback(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	const total = maxScopedLsTreePaths + 10
	for i := 0; i < total; i++ {
		writeFile(t, filepath.Join(repo, fmt.Sprintf("bulk/f-%03d.txt", i)), fmt.Sprintf("%d\n", i))
	}
	pre := f.create(TriggerManual)
	var preRepo Repo
	for _, r := range pre.Repos {
		if r.Path == realPath(t, repo) {
			preRepo = r
		}
	}
	// Add 2 unrecorded files after the pre-restore checkpoint.
	writeFile(t, filepath.Join(repo, "bulk/unrec-1.txt"), "x\n")
	writeFile(t, filepath.Join(repo, "bulk/unrec-2.txt"), "y\n")

	rewrite := make([]FileChange, 0, total+1)
	for i := 0; i < total; i++ {
		rel := fmt.Sprintf("bulk/f-%03d.txt", i)
		rewrite = append(rewrite, FileChange{Path: filepath.Join(repo, filepath.FromSlash(rel)), Rel: rel, Status: "M"})
	}
	rewrite = append(rewrite, FileChange{Path: filepath.Join(repo, "bulk/unrec-1.txt"), Rel: "bulk/unrec-1.txt", Status: "M"})
	plans := []RepoPlan{{
		Root: f.repos[0], Path: preRepo.Path, Name: preRepo.Name,
		Rewrite: rewrite,
		Delete:  []FileChange{{Path: filepath.Join(repo, "bulk/unrec-2.txt"), Rel: "bulk/unrec-2.txt", Status: "A"}},
	}}
	if err := f.svc.dropUnrecorded(context.Background(), plans, pre); err != nil {
		t.Fatalf("streaming fallback dropUnrecorded failed: %v", err)
	}
	if len(plans[0].Rewrite) != total || len(plans[0].Delete) != 0 {
		t.Fatalf("expected %d kept rewrites and 0 deletes, got %d / %d", total, len(plans[0].Rewrite), len(plans[0].Delete))
	}
	if len(plans[0].Skipped) != 2 || plans[0].Skipped[0].Rel != "bulk/unrec-1.txt" || plans[0].Skipped[1].Rel != "bulk/unrec-2.txt" {
		t.Fatalf("expected 2 unrecorded files skipped, got %+v", plans[0].Skipped)
	}
}
