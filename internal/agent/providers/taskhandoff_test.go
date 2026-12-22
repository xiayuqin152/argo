package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// UT-11: --again --handoff gives another CLI the family's state instead of
// the original prompt, in the same worktree, once the latest round ended.
func TestAgainWithHandoff(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/h", "HEAD", filepath.Join(dir, "wt"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(plan.Path, "done.go"), []byte("package x\n"), 0600)
	gitFixture(t, plan.Path, "add", "-A")
	gitFixture(t, plan.Path, "commit", "-qm", "first half")
	os.WriteFile(filepath.Join(plan.Path, "草稿 [1]*.md"), []byte("x\n"), 0600) // untracked, odd name
	report := &TaskReport{Status: "partial", Summary: "做了一半", Changed: []string{}, Commits: []string{}, Verified: []VerifiedStep{{Cmd: "go test ./x", OK: false}}, Assumptions: []string{"沿用旧接口"}, Blockers: []string{"缺 fixture"}}
	at := time.Now().Add(-time.Hour)
	// BG63-02: the next CLI may not read Argo's state directory, so the
	// original task text and a report Argo keeps in the task's own
	// directory go inline (BG74-01: nothing else is read, see below).
	writeTaskFixture(t, TaskMeta{ID: "h1", Name: "接手", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Outcome: OutcomePartial, Report: &TaskReport{Status: "partial", Summary: "首轮旧报告"}, Created: at}, "原始任务书：把导出改成流式")
	inTaskDir := filepath.Join(mustTaskDir(t, "h1"), "长报告.md")
	os.WriteFile(inTaskDir, []byte("第一节：已经核对的接口清单\n"), 0600)
	writeTaskFixture(t, TaskMeta{ID: "h2", TaskID: "h1", Prev: "h1", Name: "接手", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskRunning, PID: os.Getpid(), Created: at.Add(time.Minute)}, "继续")
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "dscc"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	if _, err := AgainTask("h1", TaskSpec{CLI: "dscc", Handoff: true}, runner); err == nil || !strings.Contains(err.Error(), "h2") || !strings.Contains(err.Error(), "再换 CLI 接手") {
		t.Fatalf("handoff while the latest round runs: %v", err)
	}
	writeTaskFixture(t, TaskMeta{ID: "h2", TaskID: "h1", Prev: "h1", Name: "接手", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Outcome: OutcomePartial, Report: report, ReportFile: inTaskDir, Created: at.Add(time.Minute)}, "续跑指令：核对接口")

	next := tasker{t}.await(AgainTask("h2", TaskSpec{CLI: "dscc", Handoff: true}, runner))
	if next.CLI != "dscc" || next.Workdir != plan.Path || next.TaskID != "h1" || next.Worktree == nil {
		t.Fatalf("handoff task: %+v", next)
	}
	in := recorded(t, rec, "stdin", 0)
	for _, want := range []string{"换 CLI 接手", "2 轮", "原始任务书：把导出改成流式", "做了一半", "缺 fixture", "沿用旧接口", "未通过的验证：go test ./x", "第一节：已经核对的接口清单", "done.go", "草稿 [1]*.md", "feat/h"} {
		if !strings.Contains(in, want) {
			t.Fatalf("handoff lacks %q:\n%s", want, in)
		}
	}
	for _, unwanted := range []string{"续跑指令：核对接口", "首轮旧报告"} {
		if strings.Contains(in, unwanted) {
			t.Fatalf("handoff included %q:\n%s", unwanted, in)
		}
	}
	if old, _ := taskDir("h1"); strings.Contains(in, old) {
		t.Fatalf("the handoff points the new CLI at the old task's state directory:\n%s", in)
	}
}

// Inlined text is cut on rune boundaries and says how much is missing.
func TestClipRunes(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"短", 5, "短"},
		{"任务书原文", 2, "任务\n…（共 5 字，后面 3 字没有附上）"},
	} {
		if got := clipRunes(c.in, c.n); got != c.want {
			t.Errorf("clipRunes(%q, %d) = %q", c.in, c.n, got)
		}
	}
}

// BG74-01: a report_file is worker-authored, so loomd inlines only a file
// inside the family's own task directories (after resolving symlinks);
// anything else — a key under ~/.ssh, a symlink in the task directory that
// points out of it — is named by path and never read.
func TestHandoffReadsOnlyReportsInTheTaskDirectory(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	secret := "-----BEGIN OPENSSH PRIVATE KEY-----"
	key := filepath.Join(dir, ".ssh", "id_x")
	os.MkdirAll(filepath.Dir(key), 0700)
	os.WriteFile(key, []byte(secret+"\n"), 0600)
	writeTaskFixture(t, TaskMeta{ID: "r1", CLI: "claude", Engine: "claude", Workdir: dir, Status: TaskDone, Created: time.Now()}, "x")
	own := mustTaskDir(t, "r1")
	os.WriteFile(filepath.Join(own, "report.md"), []byte("自己的报告\n"), 0600)
	link := filepath.Join(own, "link.md")
	if err := os.Symlink(key, link); err != nil {
		t.Fatal(err)
	}
	rel, _ := filepath.Rel(own, key)
	escape := own + string(filepath.Separator) + rel // <task dir>/../../…/.ssh/id_x
	for _, c := range []struct {
		file, inline string
	}{
		{filepath.Join(own, "report.md"), "自己的报告"},
		{key, ""},
		{link, ""},
		{escape, ""},
		{"/etc/hostname", ""},
	} {
		text := handoffReport(TaskMeta{ID: "r1", Workdir: filepath.Join(dir, "work"), ReportFile: c.file}, []TaskMeta{{ID: "r1"}})
		if strings.Contains(text, secret) || c.inline != "" && !strings.Contains(text, c.inline) || c.inline == "" && !strings.Contains(text, c.file) {
			t.Errorf("%s: %q", c.file, text)
		}
	}
}
