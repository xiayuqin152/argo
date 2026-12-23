package providers

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/workspace"
)

const raceReportFrame = "```argo-task\n" + `{"v":1,"kind":"result","report":{"status":"done","summary":"%s 完成","changed":[],"commits":[],"verified":[{"cmd":"fake","ok":true}],"assumptions":[],"blockers":[]}}` + "\n```"

// raceCLI writes a fake Claude-engine CLI: it runs effect in its working
// directory (the member's worktree), then reports done.
func raceCLI(t *testing.T, path, name, effect string, exit int) {
	t.Helper()
	frame := fmt.Sprintf(raceReportFrame, name)
	events := jsonLines(t,
		object{"type": "assistant", "message": object{"content": []any{object{"type": "text", "text": frame}}}},
		object{"type": "result", "is_error": false, "result": frame})
	taskTestScript(t, path, "cat >/dev/null\n"+effect+"\ncat <<'LOOM_OUT'\n"+events+"LOOM_OUT\nexit "+fmt.Sprint(exit))
}

const fakeCommit = `git add -A && git -c user.name=fake -c user.email=fake@invalid commit -qm "fake change"`

type raceEnvironment struct {
	dir, repo, runner string
}

func raceEnv(t *testing.T) raceEnvironment {
	t.Helper()
	dir := taskTestEnvironment(t)
	for k, v := range map[string]string{"GIT_AUTHOR_NAME": "fixture", "GIT_AUTHOR_EMAIL": "fixture@invalid", "GIT_COMMITTER_NAME": "fixture", "GIT_COMMITTER_EMAIL": "fixture@invalid"} {
		t.Setenv(k, v)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfg := `{"profiles":[
	{"name":"DeepSeek CC","engine":"claude","command":"dscc"},
	{"name":"Claude Code","engine":"claude","command":"claude"},
	{"name":"Codex","engine":"codex","command":"codex"},
	{"name":"Gemini CC","engine":"claude","command":"gemcc"},
	{"name":"Ghost","engine":"claude","command":"ghostcli"}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	repo := newGitRepo(t)
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}
	return raceEnvironment{dir: dir, repo: repo, runner: testRunner(t, dir)}
}

// startRace starts a race and registers cleanup of the runners it spawned.
func (e raceEnvironment) startRace(t *testing.T, spec RaceSpec) (RaceRecord, error) {
	t.Helper()
	if spec.Workdir == "" {
		spec.Workdir = e.repo
	}
	if spec.Prompt == "" {
		spec.Prompt = "实现导出"
	}
	rec, err := StartRace(spec, e.runner)
	t.Cleanup(func() {
		tasks, _ := ListTasks()
		for _, m := range tasks {
			if m.Race == nil {
				continue
			}
			if m.PID > 0 {
				_ = signalTaskGroup(m.PID, syscall.SIGKILL)
			}
			if m.RunnerPID > 0 {
				_ = syscall.Kill(m.RunnerPID, syscall.SIGKILL)
				_, _ = syscall.Wait4(m.RunnerPID, nil, 0, nil)
			}
		}
	})
	return rec, err
}

func awaitRaceSettled(t *testing.T, id string) RaceView {
	t.Helper()
	deadline := time.Now().Add(40 * time.Second)
	for {
		v, err := RaceStatus(id)
		if err != nil {
			t.Fatal(err)
		}
		if v.Settled {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("race %s did not settle: %+v", id, v)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func memberView(t *testing.T, v RaceView, name string) RaceMemberView {
	t.Helper()
	for _, m := range v.Members {
		if m.Name == name {
			return m
		}
	}
	t.Fatalf("no member %s in %+v", name, v.Members)
	return RaceMemberView{}
}

func TestRaceStartComparesMembersAgainstOneBase(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", `printf 'a\nb\nc\n' > dscc.txt; `+fakeCommit, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", `printf 'one\n' > claude.txt; `+fakeCommit+`; printf 'x\ny\n' > scratch.txt`, 0)
	raceCLI(t, filepath.Join(e.dir, "gemcc"), "gemcc", `printf 'p\nq\n' > g.txt; `+fakeCommit+`; printf 'r\n' >> g.txt`, 0)
	gitFixture(t, e.repo, "branch", "-M", "main")
	rec, err := e.startRace(t, RaceSpec{Name: "export", CLIs: []string{"dscc", "Claude Code", "gemcc"}, Base: "main"})
	if err != nil {
		t.Fatal(err)
	}
	baseCommit := gitFixture(t, e.repo, "rev-parse", "main")
	if rec.ID != "export" || rec.Repo != e.repo || rec.Base != "main" || rec.BaseCommit != baseCommit || len(rec.Members) != 3 {
		t.Fatalf("record: %+v", rec)
	}
	if info, err := os.Stat(filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "races", "export.json")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("race record: %v %v", info, err)
	}
	for _, m := range rec.Members {
		task, err := ReadTask(m.Task)
		if err != nil {
			t.Fatal(err)
		}
		if m.Branch != "race/export/"+m.Name || task.Race == nil || task.Race.ID != "export" || task.Race.Member != m.Name || strings.Join(task.Race.Members, ",") != "dscc,claude,gemcc" ||
			task.Worktree == nil || task.Worktree.Branch != m.Branch || task.Worktree.BaseCommit != baseCommit || task.Worktree.Base != "main" {
			t.Fatalf("member %s: %+v / %+v", m.Name, m, task)
		}
	}
	v := awaitRaceSettled(t, "export")
	type want struct {
		commits                       int
		committed, uncommitted, total RaceChange
	}
	for name, w := range map[string]want{
		"dscc":     {1, RaceChange{1, 3, 0}, RaceChange{}, RaceChange{1, 3, 0}},
		"claude":   {1, RaceChange{1, 1, 0}, RaceChange{1, 2, 0}, RaceChange{2, 3, 0}},
		"gemcc": {1, RaceChange{1, 2, 0}, RaceChange{1, 1, 0}, RaceChange{1, 3, 0}},
	} {
		m := memberView(t, v, name)
		if m.State != TaskDone || m.Outcome != OutcomeReportedDone || m.Commits != w.commits || m.Committed != w.committed || m.Uncommitted != w.uncommitted || m.Total != w.total || m.Error != "" {
			t.Fatalf("%s: %+v want %+v", name, m, w)
		}
		if m.Summary != name+" 完成" || m.Check.State != "none" || m.Winner || m.WorktreeRemoved {
			t.Fatalf("%s summary/check: %+v", name, m)
		}
	}
	if v.Winner != "" || v.Base != "main" || v.BaseCommit != baseCommit {
		t.Fatalf("view: %+v", v)
	}
}

func TestRaceCheckRunsOnceAfterReportedDone(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", `echo pass > verdict.txt; `+fakeCommit, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", `echo fail > verdict.txt; `+fakeCommit, 0)
	// A member that fails never reports done: its check must not run.
	raceCLI(t, filepath.Join(e.dir, "gemcc"), "gemcc", `echo pass > verdict.txt; `+fakeCommit, 3)
	if _, err := e.startRace(t, RaceSpec{Name: "chk", CLIs: []string{"dscc", "claude", "gemcc"}, Check: "echo ran >> ran.log; seq 1 30; grep -q pass verdict.txt"}); err != nil {
		t.Fatal(err)
	}
	v := awaitRaceSettled(t, "chk")
	ok := memberView(t, v, "dscc")
	if ok.Check.State != "passed" || ok.Check.ExitCode == nil || *ok.Check.ExitCode != 0 || ok.Outcome != OutcomeReportedDone {
		t.Fatalf("passing check: %+v", ok)
	}
	if len(ok.Check.Tail) != 20 || ok.Check.Tail[0] != "11" || ok.Check.Tail[19] != "30" {
		t.Fatalf("tail: %q", ok.Check.Tail)
	}
	task, _ := ReadTask(ok.Task)
	if filepath.Dir(task.Check.Log) != mustTaskDir(t, ok.Task) || task.Check.Command == "" || task.Check.Finished == nil || task.Check.DurationMs < 0 {
		t.Fatalf("meta check: %+v", task.Check)
	}
	if b, _ := os.ReadFile(task.Check.Log); !strings.HasPrefix(string(b), "1\n") || !strings.Contains(string(b), "\n30\n") {
		t.Fatalf("log does not hold the whole output: %q", b)
	}
	// Exit 1 is a failed check, shown in the comparison; the task itself is unchanged.
	bad := memberView(t, v, "claude")
	if bad.Check.State != "failed" || bad.Check.ExitCode == nil || *bad.Check.ExitCode != 1 || bad.Outcome != OutcomeReportedDone || bad.State != TaskDone {
		t.Fatalf("failing check: %+v", bad)
	}
	skipped := memberView(t, v, "gemcc")
	if skipped.Check.State != "skipped" || skipped.State != TaskFailed {
		t.Fatalf("failed member: %+v", skipped)
	}
	// Once: the check appended one line to the worktree's own log.
	for _, name := range []string{"dscc", "claude"} {
		m := memberView(t, v, name)
		b, err := os.ReadFile(filepath.Join(m.Path, "ran.log"))
		if err != nil || string(b) != "ran\n" {
			t.Fatalf("%s check ran %q times: %v", name, b, err)
		}
	}
	if _, err := os.Stat(filepath.Join(memberView(t, v, "gemcc").Path, "ran.log")); !os.IsNotExist(err) {
		t.Fatalf("the check ran for a failed member: %v", err)
	}
}

func TestRaceCheckTimeoutKillsTheWholeProcessGroup(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "echo x > f.txt; "+fakeCommit, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", "echo y > g.txt; "+fakeCommit, 0)
	if _, err := e.startRace(t, RaceSpec{Name: "slow", CLIs: []string{"dscc", "claude"}, Check: "sleep 60 & echo $! > ../child-$$.pid; wait", CheckTimeout: "600ms"}); err != nil {
		t.Fatal(err)
	}
	v := awaitRaceSettled(t, "slow")
	for _, m := range v.Members {
		if m.Check.State != "timeout" || m.Check.ExitCode != nil || !strings.Contains(m.Check.Error, "未结束") || m.Outcome != OutcomeReportedDone {
			t.Fatalf("%s: %+v", m.Name, m.Check)
		}
	}
	pids, _ := filepath.Glob(filepath.Join(filepath.Dir(memberView(t, v, "dscc").Path), "child-*.pid"))
	// A timeout may fire before the shell starts its child. Check every
	// child it did create; group signalling after a ready event is also
	// covered by TestWaitTaskProcess/groupOutlivesLeader=true.
	for _, p := range pids {
		b, _ := os.ReadFile(p)
		var pid int
		fmt.Sscan(strings.TrimSpace(string(b)), &pid)
		t.Cleanup(func() {
			if pid > 0 && !processExited(pid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		})
		deadline := time.Now().Add(3 * time.Second)
		for pid > 0 && syscall.Kill(pid, 0) == nil && !processExited(pid) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		if pid > 0 && syscall.Kill(pid, 0) == nil && !processExited(pid) {
			t.Fatalf("check child %d survived the timeout", pid)
		}
	}
}

// The comparison view reads a member and then probes its runner's liveness.
// The runner can claim or record the check between those two steps; the result
// it wrote is the answer, not "the runner exited". These tests model exactly
// that interleaving with a stale in-memory task and the finished record on
// disk. Mutation: drop the re-read in checkViewAt → both turn red.
func TestRaceCheckViewRereadsAResultRecordedAsTheRunnerExits(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	rec := RaceRecord{ID: "r", Check: "make test"}
	finished := TaskMeta{ID: "reread-running", Status: TaskDone, RunnerPID: 1 << 30,
		Check: &TaskCheck{State: checkPassed, Command: rec.Check}}
	writeTaskFixture(t, finished, "prompt")
	// The caller's snapshot predates the result write: the check looks running.
	stale := finished
	stale.Check = &TaskCheck{State: checkRunning, Command: rec.Check, Started: time.Now().UTC()}
	if v := raceCheckView(rec, stale); v.State != checkPassed || v.Error != "" {
		t.Fatalf("finished result was not reread: %+v", v)
	}
}

func TestRaceCheckViewRereadsACheckClaimedAsTheRunnerExits(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	rec := RaceRecord{ID: "r", Check: "make test"}
	code := 1
	finished := TaskMeta{ID: "reread-nil", Status: TaskDone, RunnerPID: 1 << 30,
		Check: &TaskCheck{State: checkFailed, Command: rec.Check, ExitCode: &code}}
	writeTaskFixture(t, finished, "prompt")
	// The snapshot predates the claim: no TaskCheck at all.
	stale := TaskMeta{ID: "reread-nil", Status: TaskDone, Outcome: OutcomeReportedDone, RunnerPID: 1 << 30}
	if v := raceCheckView(rec, stale); v.State != checkFailed || v.Error != "" {
		t.Fatalf("claimed check was not reread: %+v", v)
	}
}

// A check that is still unfinished on the second read is a real interruption;
// the message names the runner and carries the tail of its log, where its exit
// reason (or panic) is the only record.
func TestRaceCheckViewReportsAGenuineInterruption(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	rec := RaceRecord{ID: "r", Check: "make test"}
	meta := TaskMeta{ID: "interrupted", Status: TaskDone, RunnerPID: 1 << 30,
		Coordination: &TaskCoordination{NativeComplete: true, Messages: []TaskMessage{}},
		Report:       &TaskReport{Status: "done", Verified: []VerifiedStep{{Cmd: "x", OK: true}}}}
	dir := writeTaskFixture(t, meta, "prompt")
	if cur, err := ReadTask(meta.ID); err != nil || cur.Outcome != OutcomeReportedDone {
		t.Fatalf("fixture outcome: %+v %v", cur, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runner.log"), []byte("argo: boom\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stale := meta
	stale.Outcome = OutcomeReportedDone
	v := raceCheckView(rec, stale)
	if v.State != checkError || !strings.Contains(v.Error, "中断") || !strings.Contains(v.Error, "runner") || !strings.Contains(v.Error, "boom") {
		t.Fatalf("genuine interruption: %+v", v)
	}
}

func TestRaceCheckStateBeforeItFinishes(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	rec := RaceRecord{ID: "r", Check: "make test"}
	view := func(t TaskMeta) RaceCheckView { return raceCheckView(rec, t) }
	if s := view(TaskMeta{ID: "a", Status: TaskRunning, Outcome: OutcomeRunning}).State; s != "waiting" {
		t.Fatalf("running member: %s", s)
	}
	// Reported done but no result yet: counted as checking, not as passed.
	if s := view(TaskMeta{ID: "b", Status: TaskDone, Outcome: OutcomeReportedDone}).State; s != "checking" {
		t.Fatalf("reported_done without a result: %s", s)
	}
	// The runner can die after recording reported_done but before it claims
	// the check. That must not read as "checking" forever.
	deadBeforeCheck := TaskMeta{ID: "b2", Status: TaskDone, Outcome: OutcomeReportedDone, RunnerPID: 1 << 30}
	if v := view(deadBeforeCheck); v.State != "error" || !strings.Contains(v.Error, "中断") {
		t.Fatalf("dead runner before the check: %+v", v)
	}
	if v := view(TaskMeta{ID: "c", Status: TaskFailed, Outcome: OutcomeFailed}); v.State != "skipped" || v.Error == "" {
		t.Fatalf("failed member: %+v", v)
	}
	if s := raceCheckView(RaceRecord{ID: "r"}, TaskMeta{ID: "d", Status: TaskDone, Outcome: OutcomeReportedDone}).State; s != "none" {
		t.Fatalf("no --check: %s", s)
	}
	// A running check whose runner is gone is an explicit error, not "checking" forever.
	dead := TaskMeta{ID: "e", Status: TaskDone, Outcome: OutcomeReportedDone, RunnerPID: 1 << 30, Check: &TaskCheck{State: checkRunning, Command: "make test"}}
	if v := view(dead); v.State != "error" || !strings.Contains(v.Error, "中断") {
		t.Fatalf("dead runner: %+v", v)
	}
	alive := dead
	alive.RunnerPID = os.Getpid()
	if s := view(alive).State; s != "checking" {
		t.Fatalf("live runner: %s", s)
	}
}

func branchList(t *testing.T, repo string) string {
	return gitFixture(t, repo, "branch", "--list", "race/*")
}

func TestRaceStartRefusesInvalidRequestsWithoutSideEffects(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	for _, name := range []string{"dscc", "claude"} {
		raceCLI(t, filepath.Join(e.dir, name), name, "true", 0)
	}
	// A directory and a branch somebody else already owns.
	worktreeRoot := filepath.Dir(workspace.WorktreeDest(e.repo, "x"))
	taken := func(member string) string {
		dest, err := worktreeDest(e.repo, raceBranch("dir-taken", member), "")
		if err != nil {
			t.Fatal(err)
		}
		return dest
	}
	if err := os.MkdirAll(taken("claude"), 0700); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, e.repo, "branch", "race/branch-taken/dscc")
	if err := saveRace(RaceRecord{ID: "known", Repo: e.repo}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		spec RaceSpec
		want string
	}{
		{"repeated cli", RaceSpec{Name: "x1", CLIs: []string{"dscc", "dscc"}}, "重复"},
		{"same profile by name and command", RaceSpec{Name: "x2", CLIs: []string{"dscc", "DeepSeek CC"}}, "重复"},
		{"unknown cli", RaceSpec{Name: "x3", CLIs: []string{"dscc", "nosuchcli"}}, "nosuchcli"},
		{"unknown role", RaceSpec{Name: "x4", Role: "nosuchrole", Count: 2}, "nosuchrole"},
		{"one cli", RaceSpec{Name: "x5", CLIs: []string{"dscc"}}, "至少需要 2 个"},
		{"role count 1", RaceSpec{Name: "x6", Role: "coder", Count: 1}, "至少需要 2 个"},
		{"role count 0", RaceSpec{Name: "x7", Role: "coder"}, "至少需要 2 个"},
		{"no members", RaceSpec{Name: "x8"}, "--cli"},
		{"cli and role", RaceSpec{Name: "x9", CLIs: []string{"dscc", "claude"}, Role: "coder", Count: 2}, "只能选一个"},
		{"count with cli", RaceSpec{Name: "x10", CLIs: []string{"dscc", "claude"}, Count: 3}, "--count"},
		{"too many", RaceSpec{Name: "x11", Role: "coder", Count: 9}, "最多"},
		{"existing branch", RaceSpec{Name: "branch-taken", CLIs: []string{"dscc", "claude"}}, "已存在"},
		{"existing directory", RaceSpec{Name: "dir-taken", CLIs: []string{"dscc", "claude"}}, "目录已存在"},
		{"existing race", RaceSpec{Name: "known", CLIs: []string{"dscc", "claude"}}, "已存在"},
		{"bad name", RaceSpec{Name: "a/b", CLIs: []string{"dscc", "claude"}}, "不合法"},
		{"option-like name", RaceSpec{Name: "-x", CLIs: []string{"dscc", "claude"}}, "不合法"},
		{"bad base", RaceSpec{Name: "x12", CLIs: []string{"dscc", "claude"}, Base: "no-such-ref"}, "no-such-ref"},
		{"no prompt", RaceSpec{Name: "x13", CLIs: []string{"dscc", "claude"}, Prompt: " "}, "提示词"},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec := c.spec
			if spec.Prompt == "" {
				spec.Prompt = "实现导出"
			}
			spec.Workdir = e.repo
			_, err := StartRace(spec, e.runner)
			var re *RaceError
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if !errors.As(err, &re) {
				t.Fatalf("not a RaceError: %T", err)
			}
		})
	}
	// The only things left are the ones the test itself created.
	if out := branchList(t, e.repo); out != "race/branch-taken/dscc" {
		t.Fatalf("branches: %q", out)
	}
	if out := gitFixture(t, e.repo, "worktree", "list", "--porcelain"); strings.Count(out, "worktree ") != 1 {
		t.Fatalf("worktrees:\n%s", out)
	}
	if entries, _ := os.ReadDir(worktreeRoot); len(entries) != 1 {
		t.Fatalf("worktree root: %v", entries)
	}
	tasks, _ := ListTasks()
	if len(tasks) != 0 {
		t.Fatalf("tasks were created: %d", len(tasks))
	}
}

func TestRaceStartRollsBackOnlyWhatThisRunCreated(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	// dscc starts for real; Ghost is configured but not installed, so the
	// second member fails after the first already has a task and a worktree.
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "sleep 30", 0)
	// An unrelated branch and worktree must survive the rollback.
	gitFixture(t, e.repo, "branch", "race/keep/mine")
	other := filepath.Join(e.dir, "other-wt")
	gitFixture(t, e.repo, "worktree", "add", "-q", "-b", "unrelated", other)
	_, err := e.startRace(t, RaceSpec{Name: "boom", CLIs: []string{"dscc", "Ghost"}})
	if err == nil || !strings.Contains(err.Error(), "ghost") && !strings.Contains(err.Error(), "Ghost") {
		t.Fatalf("expected the second member's failure, got %v", err)
	}
	if out := branchList(t, e.repo); out != "race/keep/mine" {
		t.Fatalf("branches after rollback: %q", out)
	}
	list := gitFixture(t, e.repo, "worktree", "list", "--porcelain")
	if strings.Count(list, "worktree ") != 2 || !strings.Contains(list, other) {
		t.Fatalf("worktrees after rollback:\n%s", list)
	}
	if out := gitFixture(t, e.repo, "branch", "--list", "unrelated"); out == "" {
		t.Fatal("unrelated branch was deleted")
	}
	if _, err := LoadRace("boom"); err == nil {
		t.Fatal("record written for a failed start")
	}
	if tasks, _ := ListTasks(); len(tasks) != 0 {
		t.Fatalf("tasks left behind: %+v", tasks)
	}
	if entries, _ := os.ReadDir(filepath.Join(os.Getenv("XDG_DATA_HOME"), "loom", "worktrees")); len(entries) > 0 {
		for _, en := range entries {
			if kids, _ := os.ReadDir(filepath.Join(os.Getenv("XDG_DATA_HOME"), "loom", "worktrees", en.Name(), "race", "boom")); len(kids) > 0 {
				t.Fatalf("worktree directories left behind: %v", kids)
			}
		}
	}
}

func TestConcurrentRaceStartWithSameNameWaitsForTheRecord(t *testing.T) {
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "sleep 30", 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", "sleep 30", 0)
	spec := RaceSpec{Name: "dup", CLIs: []string{"dscc", "claude"}, Workdir: e.repo, Prompt: "实现导出"}
	paused, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	afterRaceMember = func(int) {
		once.Do(func() {
			close(paused)
			<-release
		})
	}
	t.Cleanup(func() { afterRaceMember = func(int) {} })

	type result struct {
		rec RaceRecord
		err error
	}
	first := make(chan result, 1)
	go func() {
		rec, err := e.startRace(t, spec)
		first <- result{rec, err}
	}()
	<-paused // the first start has one member and has not saved the record
	second := make(chan result, 1)
	go func() {
		rec, err := e.startRace(t, spec)
		second <- result{rec, err}
	}()
	select {
	case got := <-second:
		t.Fatalf("the second start returned while the first was still creating members: %v", got.err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if got := <-first; got.err != nil {
		t.Fatalf("first start: %v", got.err)
	}
	got := <-second
	if got.err == nil || !strings.Contains(got.err.Error(), "已存在") {
		t.Fatalf("second start = %v, want the existing-race refusal", got.err)
	}
	races, err := ListRaces()
	if err != nil || len(races) != 1 || races[0].ID != "dup" {
		t.Fatalf("races after concurrent starts: %+v %v", races, err)
	}
}

func TestRaceStartPinsOneBaseCommitForEveryMember(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	for _, name := range []string{"dscc", "claude"} {
		raceCLI(t, filepath.Join(e.dir, name), name, "true", 0)
	}
	gitFixture(t, e.repo, "branch", "-M", "main")
	pinned := gitFixture(t, e.repo, "rev-parse", "main")
	// The branch moves while the race is starting (after the first member).
	afterRaceMember = func(i int) {
		if i == 0 {
			gitFixture(t, e.repo, "commit", "--allow-empty", "-qm", "moved")
		}
	}
	t.Cleanup(func() { afterRaceMember = func(int) {} })
	rec, err := e.startRace(t, RaceSpec{Name: "pin", CLIs: []string{"dscc", "claude"}})
	if err != nil {
		t.Fatal(err)
	}
	if moved := gitFixture(t, e.repo, "rev-parse", "main"); moved == pinned {
		t.Fatal("the fixture did not move the base")
	}
	for _, m := range rec.Members {
		task, _ := ReadTask(m.Task)
		if task.Worktree.BaseCommit != pinned || gitFixture(t, m.Path, "merge-base", "HEAD", pinned) != pinned {
			t.Fatalf("member %s did not start from the commit resolved once: %+v", m.Name, task.Worktree)
		}
	}
	if rec.BaseCommit != pinned {
		t.Fatalf("record base = %s want %s", rec.BaseCommit, pinned)
	}
}

func TestRaceStartRoleMembersAndSharedRules(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "true", 0)
	if err := SaveRoles([]Role{{Name: "coder", CLI: "DeepSeek CC", Desc: "写代码", Autonomy: AutonomyWorkspace}}); err != nil {
		t.Fatal(err)
	}
	rules := filepath.Join(e.dir, "rules.md")
	os.WriteFile(rules, []byte("规则一\n"), 0600)
	rec, err := e.startRace(t, RaceSpec{Name: "roles", Role: "coder", Count: 2, With: []string{rules}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Members) != 2 || rec.Members[0].Name != "coder-1" || rec.Members[1].Name != "coder-2" || rec.Members[0].Branch != "race/roles/coder-1" {
		t.Fatalf("members: %+v", rec.Members)
	}
	var hashes []string
	for _, m := range rec.Members {
		task, _ := ReadTask(m.Task)
		if task.Role != "coder" || task.Autonomy != AutonomyWorkspace || task.CLI != "dscc" || len(task.With) != 1 {
			t.Fatalf("task: %+v", task)
		}
		hashes = append(hashes, task.With[0].SHA256)
		b, _ := os.ReadFile(filepath.Join(mustTaskDir(t, m.Task), "prompt.md"))
		if !strings.Contains(string(b), "规则一") || !strings.Contains(string(b), "实现导出") {
			t.Fatalf("prompt: %s", b)
		}
	}
	if hashes[0] != hashes[1] {
		t.Fatalf("members got different rule bytes: %v", hashes)
	}
	awaitRaceSettled(t, "roles")
}

func TestLeadPromptExplainsWhenToUseTaskRace(t *testing.T) {
	t.Parallel()
	for _, want := range []string{"task race start", "task race pick", "值得让几个 CLI 各写一版", "日常任务"} {
		if !strings.Contains(defaultLeadPrompt, want) {
			t.Fatalf("the built-in lead prompt lacks %q", want)
		}
	}
}

func TestListRacesReadsNewestFirstAndSkipsBrokenFiles(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	older := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	newer := older.Add(24 * time.Hour)
	if err := saveRace(RaceRecord{ID: "older", Created: older}); err != nil {
		t.Fatal(err)
	}
	if err := saveRace(RaceRecord{ID: "newer", Created: newer}); err != nil {
		t.Fatal(err)
	}
	dir, err := raceDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	recs, err := ListRaces()
	if err == nil || !strings.Contains(err.Error(), "broken.json") {
		t.Fatalf("broken file must be reported: %v", err)
	}
	if len(recs) != 2 || recs[0].ID != "newer" || recs[1].ID != "older" {
		t.Fatalf("races = %#v", recs)
	}
}

func TestCorruptRaceRecordIsActionable(t *testing.T) {
	taskTestEnvironment(t)
	id := "corrupt-race"
	path, err := racePath(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRace(id); err == nil || !strings.Contains(err.Error(), "argo state restore runs") || !strings.Contains(err.Error(), path) {
		t.Fatalf("LoadRace error = %v", err)
	}
}

func TestRaceStatusUsesRepositoryNameForMainCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	parent := filepath.Join(e.dir, "orders")
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(parent, "main")
	if err := os.Rename(e.repo, checkout); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, checkout, "worktree", "add", "-b", "feature", filepath.Join(parent, "worktrees", "feature"))
	if err := saveRace(RaceRecord{ID: "names", Repo: checkout}); err != nil {
		t.Fatal(err)
	}
	view, err := RaceStatus("names")
	if err != nil {
		t.Fatal(err)
	}
	if view.RepoName != "orders" {
		t.Fatalf("repository name = %q, want orders", view.RepoName)
	}
}

// FT56-03: the one end decision behind the off-machine summary and the Mac
// notice. A race settles only when every named member has a record, ended,
// and has no check left to run; the headline counts what the members did.
func TestTallyRacesSettlesOnlyWhenEveryMemberAndCheckEnded(t *testing.T) {
	at := time.Date(2026, 11, 6, 2, 10, 0, 0, time.UTC)
	later := at.Add(time.Minute)
	pass, fail := &TaskCheck{State: checkPassed}, &TaskCheck{State: checkFailed}
	member := func(name, status, outcome string, finished *time.Time, check *TaskCheck, cmd string) TaskMeta {
		return TaskMeta{ID: "t-" + name, Status: status, Outcome: outcome, Finished: finished, Check: check,
			Worktree: &TaskWorktree{Repo: "/repo"},
			Race:     &TaskRace{ID: "r", Member: name, Members: []string{"a", "b", "c"}, Check: cmd}}
	}
	done := func(name string, check *TaskCheck) TaskMeta {
		return member(name, TaskDone, OutcomeReportedDone, &at, check, "make test")
	}
	checking := done("c", &TaskCheck{State: checkRunning})
	checking.RunnerPID = os.Getpid() // its runner is alive: the check may still finish
	cases := []struct {
		name     string
		tasks    []TaskMeta
		settled  bool
		headline string
	}{
		{"all done, checks ran", []TaskMeta{done("a", pass), done("b", pass), done("c", fail)}, true, "3 个都做完了，2 个检查通过"},
		{"one still running", []TaskMeta{done("a", pass), done("b", pass), member("c", TaskRunning, "", nil, nil, "make test")}, false, ""},
		{"a member record is gone", []TaskMeta{done("a", pass), done("b", pass)}, false, ""},
		{"a check still running", []TaskMeta{done("a", pass), done("b", pass), checking}, false, ""},
		{"failed and cancelled, no check", []TaskMeta{
			member("a", TaskDone, OutcomeReportedDone, &at, nil, ""), member("b", TaskFailed, OutcomeFailed, &later, nil, ""),
			member("c", TaskCancelled, OutcomeCancelled, &at, nil, "")}, true, "3 个都结束了：1 个完成，1 个失败，1 个取消"},
	}
	for _, tc := range cases {
		got := TallyRaces(append([]TaskMeta{{ID: "plain"}}, tc.tasks...))
		if len(got) != 1 || got[0].ID != "r" || got[0].Repo != "/repo" {
			t.Fatalf("%s: tallies = %+v", tc.name, got)
		}
		if got[0].Settled != tc.settled {
			t.Fatalf("%s: settled = %v, want %v", tc.name, got[0].Settled, tc.settled)
		}
		if tc.settled && got[0].Headline() != tc.headline {
			t.Fatalf("%s: headline = %q, want %q", tc.name, got[0].Headline(), tc.headline)
		}
	}
	last := TallyRaces([]TaskMeta{member("a", TaskDone, OutcomeReportedDone, &at, nil, ""), member("b", TaskFailed, OutcomeFailed, &later, nil, "")})[0]
	if !last.Finished.Equal(later) {
		t.Fatalf("finished = %v, want the last member's end %v", last.Finished, later)
	}
	if c := TallyRaces([]TaskMeta{done("a", fail), done("b", nil), done("c", pass)})[0].CheckText(); c != "失败 1，未运行 1" {
		t.Fatalf("check text = %q", c)
	}
}

// FT56-05: what 「把它的改动发给胜者作参考」 sends: member B's committed
// branch diff (or only the files matching the user's patterns), framed as a
// reference. A literal name keeps its brackets; a glob matches anywhere; a
// diff over the limit is replaced by the branch, the file list and the
// command to read it, never cut in the middle.
func TestRaceShareFramesAMembersBranchDiff(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", `mkdir -p lib && printf 'func TestA() {}\n' > a_test.go && printf 'package lib // 中文\n' > lib/b.go && printf 'x\n' > 'x[1]_test.go' && printf 'y\n' > x1_test.go; `+fakeCommit+`; printf 'wip\n' > wip.go`, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", `printf 'one\n' > c.go; `+fakeCommit, 0)
	if _, err := e.startRace(t, RaceSpec{Name: "share", CLIs: []string{"dscc", "Claude Code"}}); err != nil {
		t.Fatal(err)
	}
	v := awaitRaceSettled(t, "share")
	base := v.BaseCommit
	for _, tc := range []struct {
		name, patterns string
		files          []string
	}{
		{"all", "", []string{"a_test.go", "lib/b.go", "x1_test.go", "x[1]_test.go"}},
		{"glob anywhere", "*_test.go", []string{"a_test.go", "x1_test.go", "x[1]_test.go"}},
		// As a glob x[1] would also match x1_test.go.
		{"literal brackets, two patterns", "x[1]_test.go, lib/*.go", []string{"lib/b.go", "x[1]_test.go"}},
		{"nothing matches", "*.md", nil},
	} {
		s, err := RaceShare("share", "dscc", "claude", tc.patterns)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if strings.Join(s.Files, ",") != strings.Join(tc.files, ",") || s.Full != (len(tc.files) > 0) {
			t.Fatalf("%s: files %v full %v", tc.name, s.Files, s.Full)
		}
		for _, want := range []string{"同题对比 share", "dscc", "只作参考", "race/share/dscc", base[:8], "1 个未提交"} {
			if !strings.Contains(s.Text, want) {
				t.Fatalf("%s: text lacks %q:\n%s", tc.name, want, s.Text)
			}
		}
		for _, f := range []string{"a_test.go", "lib/b.go"} {
			if strings.Contains(s.Text, "+++ b/"+f) != slices.Contains(tc.files, f) {
				t.Fatalf("%s: diff of %s present = %v:\n%s", tc.name, f, !slices.Contains(tc.files, f), s.Text)
			}
		}
		if strings.Contains(s.Text, "wip.go") || strings.Contains(s.Text, "c.go") {
			t.Fatalf("%s: uncommitted or other member's file in the reference:\n%s", tc.name, s.Text)
		}
	}

	defer func(n int) { raceShareMax = n }(raceShareMax)
	raceShareMax = 64
	s, err := RaceShare("share", "dscc", "claude", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.Full || strings.Contains(s.Text, "+++ b/") || !strings.Contains(s.Text, "git diff "+base+"..race/share/dscc") || !strings.Contains(s.Text, "lib/b.go") {
		t.Fatalf("over the limit: full %v\n%s", s.Full, s.Text)
	}

	for _, bad := range []struct{ from, to, patterns, want string }{
		{"dscc", "dscc", "", "自己"}, {"nobody", "claude", "", "没有成员"}, {"dscc", "ghost", "", "没有成员"},
		{"dscc", "claude", ":(top)x", "不能以"}, {"dscc", "claude", "-p", "不能以"},
	} {
		var re *RaceError
		if _, err := RaceShare("share", bad.from, bad.to, bad.patterns); !errors.As(err, &re) || re.Kind != "invalid" || !strings.Contains(err.Error(), bad.want) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
}

func mustTaskFile(t *testing.T, id string) string {
	t.Helper()
	path, err := TaskFile(id, "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// FT56-05: sending goes through the ordinary task send to the target's
// latest execution, and only what the user previewed: changes made to the
// source after the preview, or a target that started running again, refuse
// the send and leave no task behind.
func TestRaceShareSendDeliversOnlyThePreviewedReference(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", `printf 'func TestA() {}\n' > a_test.go; `+fakeCommit, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", `printf 'one\n' >> c.go; `+fakeCommit, 0)
	if _, err := e.startRace(t, RaceSpec{Name: "send", CLIs: []string{"dscc", "Claude Code"}}); err != nil {
		t.Fatal(err)
	}
	v := awaitRaceSettled(t, "send")
	src, dst := memberView(t, v, "dscc"), memberView(t, v, "claude")
	preview, err := RaceShare("send", "dscc", "claude", "*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	count := func() int { tasks, _ := ListTasks(); return len(tasks) }
	before := count()

	// The source branch moved after the preview: refused, nothing sent.
	if err := os.WriteFile(filepath.Join(src.Path, "b_test.go"), []byte("func TestB() {}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, src.Path, "add", "-A")
	gitFixture(t, src.Path, "-c", "user.name=f", "-c", "user.email=f@invalid", "commit", "-qm", "more")
	var re *RaceError
	if _, err := RaceShareSend("send", "dscc", "claude", "*_test.go", preview.Head, e.runner); !errors.As(err, &re) || re.Kind != "conflict" || !strings.Contains(err.Error(), "重新预览") {
		t.Fatalf("changed source: %v", err)
	}
	preview, _ = RaceShare("send", "dscc", "claude", "*_test.go")
	if len(preview.Files) != 2 {
		t.Fatalf("new preview: %v", preview.Files)
	}

	// The target runs again (a send of its own started): refused.
	running, err := ReadTask(dst.Task)
	if err != nil {
		t.Fatal(err)
	}
	// A live stand-in runner (the cleanup kills recorded runners: never this test's pid).
	sleeper := exec.Command("sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() }()
	running.ID, running.Prev, running.Status, running.RunnerPID, running.PID = dst.Task+"-next", dst.Task, TaskRunning, sleeper.Process.Pid, 0
	running.RunnerStart, running.Finished = ProcessStart(sleeper.Process.Pid), nil
	running.Created = time.Now().UTC()
	if err := os.MkdirAll(filepath.Dir(mustTaskFile(t, running.ID)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(running); err != nil {
		t.Fatal(err)
	}
	if _, err := RaceShareSend("send", "dscc", "claude", "*_test.go", preview.Head, e.runner); !errors.As(err, &re) || re.Kind != "conflict" || !strings.Contains(err.Error(), dst.Task+"-next") {
		t.Fatalf("running target: %v", err)
	}
	if n := count(); n != before+1 { // only the fixture added above
		t.Fatalf("a refused send left tasks behind: %d → %d", before, n)
	}
	running.Status, running.RunnerPID, running.RunnerStart = TaskDone, 0, ""
	now := time.Now().UTC()
	running.Finished = &now
	if err := os.MkdirAll(filepath.Dir(mustTaskFile(t, running.ID)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(running); err != nil {
		t.Fatal(err)
	}

	sent, err := RaceShareSend("send", "dscc", "claude", "*_test.go", preview.Head, e.runner)
	if err != nil {
		t.Fatal(err)
	}
	// The continuation runs a real runner; let it end inside the test's home.
	t.Cleanup(func() { _, _ = WaitTasks([]string{sent.ID}, 30*time.Second) })
	prompt, _ := os.ReadFile(filepath.Join(filepath.Dir(mustTaskFile(t, sent.ID)), "prompt.md"))
	if sent.Prev != dst.Task+"-next" || sent.SessionID != running.SessionID || !strings.Contains(string(prompt), "+++ b/b_test.go") || !strings.Contains(string(prompt), "只作参考") {
		t.Fatalf("sent %+v prompt:\n%s", sent, prompt)
	}
}

// FT56-05: an --again round has no Prev link, but it is still the latest
// execution of its family. A race share sent after the target was continued
// with --again must reach that round instead of the stale first one (which
// the continuation guard now rejects as a non-latest execution).
func TestRaceShareSendAfterAgainTargetsTheAgainRound(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", `printf 'func TestA() {}\n' > a_test.go; `+fakeCommit, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", `printf 'one\n' >> c.go; `+fakeCommit, 0)
	if _, err := e.startRace(t, RaceSpec{Name: "again", CLIs: []string{"dscc", "Claude Code"}}); err != nil {
		t.Fatal(err)
	}
	v := awaitRaceSettled(t, "again")
	dst := memberView(t, v, "claude")

	// The target member gets an --again round: same family, Again link only.
	first := tasker{t}.await(ReadTask(dst.Task))
	again := tasker{t}.await(AgainTask(first.ID, TaskSpec{}, e.runner))
	if again.Again != first.ID || again.Prev != "" || again.TaskID != firstNonEmpty(first.TaskID, first.ID) {
		t.Fatalf("--again round binding: %+v", again)
	}
	if latest, err := ResolveTaskRef(TaskRef{Family: dst.Task}); err != nil || latest.ID != again.ID {
		t.Fatalf("family latest = %+v, %v; want %s", latest, err, again.ID)
	}

	preview, err := RaceShare("again", "dscc", "claude", "*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := RaceShareSend("again", "dscc", "claude", "*_test.go", preview.Head, e.runner)
	if err != nil {
		t.Fatalf("share after --again must reach the latest round: %v", err)
	}
	t.Cleanup(func() { _, _ = WaitTasks([]string{sent.ID}, 30*time.Second) })
	if sent.Prev != again.ID || sent.TaskID != again.TaskID {
		t.Fatalf("share continuation bound to %+v; want Prev %s", sent, again.ID)
	}
	prompt, _ := os.ReadFile(filepath.Join(filepath.Dir(mustTaskFile(t, sent.ID)), "prompt.md"))
	if !strings.Contains(string(prompt), "+++ b/a_test.go") || !strings.Contains(string(prompt), "只作参考") {
		t.Fatalf("share prompt lost the reference:\n%s", prompt)
	}
}

// B23: When a later race member fails after creating its task directory but
// before publishing meta.json, rollbackRace must not let WaitTasks abort on
// os.ErrNotExist and leak earlier running members' worktrees and branches.
func TestRaceRollbackCleansEarlierMembersWhenLaterMemberUnpublished(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "sleep 30", 0)
	// Start member 0 for real with a worktree and live runner.
	m0, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyFull, Name: "rb/m0",
		Workdir: e.repo, Prompt: "member 0", Worktree: raceBranch("rb", "m0"),
		Race: &TaskRace{ID: "rb", Member: "m0", Members: []string{"m0", "m1"}},
	}, e.runner)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate member 1 having failed after createTaskDir + prompt.md write,
	// before writeTask published meta.json (its worktree already rolled back).
	unpubID, unpubDir, err := createTaskDir(func() string { return "t-unpublished-m1" })
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unpubDir, "prompt.md"), []byte("member 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	m1 := TaskMeta{ID: unpubID}

	cause := errors.New("member 1 writeTask failed")
	rbErr := rollbackRace([]TaskMeta{m0, m1}, cause)
	if !errors.Is(rbErr, cause) {
		t.Fatalf("rollbackRace error = %v, want cause wrapped", rbErr)
	}
	if strings.Contains(rbErr.Error(), "没有结束或无法读取") || strings.Contains(rbErr.Error(), "no such file") {
		t.Fatalf("rollbackRace failed to wait/clean published member due to unpublished member: %v", rbErr)
	}
	if _, err := os.Stat(m0.Worktree.Path); !os.IsNotExist(err) {
		t.Fatalf("member 0 worktree leaked at %s: %v", m0.Worktree.Path, err)
	}
	if out := branchList(t, e.repo); strings.Contains(out, raceBranch("rb", "m0")) {
		t.Fatalf("member 0 branch leaked: %q", out)
	}
	if _, err := os.Stat(unpubDir); !os.IsNotExist(err) {
		t.Fatalf("unpublished member directory leaked at %s: %v", unpubDir, err)
	}
	if tasks, _ := ListTasks(); len(tasks) != 0 {
		t.Fatalf("tasks leaked after rollback: %+v", tasks)
	}
}

func TestRaceShareIgnoresSameNamedTag(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", `printf 'func TestShareTag() {}\n' > share_test.go; `+fakeCommit, 0)
	raceCLI(t, filepath.Join(e.dir, "claude"), "claude", `printf 'one\n' > c.go; `+fakeCommit, 0)
	if _, err := e.startRace(t, RaceSpec{Name: "sharetag", CLIs: []string{"dscc", "Claude Code"}}); err != nil {
		t.Fatal(err)
	}
	v := awaitRaceSettled(t, "sharetag")
	// A tag sharing the member branch name at base must not hide the member's commits.
	gitFixture(t, e.repo, "tag", "race/sharetag/dscc", v.BaseCommit)
	wantHead := gitFixture(t, e.repo, "rev-parse", "refs/heads/race/sharetag/dscc")
	s, err := RaceShare("sharetag", "dscc", "claude", "")
	if err != nil {
		t.Fatalf("RaceShare with same-named tag failed: %v", err)
	}
	if s.Head != wantHead || len(s.Files) != 1 || s.Files[0] != "share_test.go" || !strings.Contains(s.Text, "+++ b/share_test.go") {
		t.Fatalf("RaceShare resolved tag instead of branch: %+v", s)
	}
}

func TestRaceRollbackPreservesTaskDirWhenWorktreeRollbackFails(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	if err := os.WriteFile(filepath.Join(e.repo, ".gitignore"), []byte(".env.local\n"), 0600); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, e.repo, "add", "-A")
	gitFixture(t, e.repo, "commit", "-qm", "add gitignore")

	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "sleep 30", 0)
	var m0 TaskMeta
	afterRaceMember = func(i int) {
		if i != 0 {
			return
		}
		tasks, err := ListTasks()
		if err != nil || len(tasks) != 1 || tasks[0].Worktree == nil {
			return
		}
		m0 = tasks[0]
		_ = os.WriteFile(filepath.Join(m0.Worktree.Path, ".env.local"), []byte("secret\n"), 0600)
	}
	t.Cleanup(func() { afterRaceMember = func(int) {} })

	// Ghost is configured but not installed, so member 1 fails and triggers rollbackRace.
	_, err := e.startRace(t, RaceSpec{Name: "rb-ign", CLIs: []string{"dscc", "Ghost"}})
	if err == nil || !strings.Contains(err.Error(), "保留不删") {
		t.Fatalf("expected rollback refusal for ignored file, got %v", err)
	}
	if m0.ID == "" || m0.Worktree == nil {
		t.Fatal("member 0 was not captured")
	}
	if _, statErr := os.Stat(filepath.Join(m0.Worktree.Path, ".env.local")); statErr != nil {
		t.Fatalf("member 0 worktree/ignored file was removed: %v", statErr)
	}
	if _, readErr := ReadTask(m0.ID); readErr != nil {
		t.Fatalf("member 0 task record was deleted despite retained worktree: %v", readErr)
	}
	if _, statErr := os.Stat(mustTaskFile(t, m0.ID)); statErr != nil {
		t.Fatalf("member 0 meta.json missing: %v", statErr)
	}
}

func TestRaceRollbackPreservesTaskDirWhileCheckRunning(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	startedFile := filepath.Join(e.dir, "check-started")
	releaseFile := filepath.Join(e.dir, "check-release")
	t.Cleanup(func() { _ = os.WriteFile(releaseFile, []byte("go\n"), 0600) })

	// Member 0 reports done immediately and enters a live --check gated by releaseFile.
	raceCLI(t, filepath.Join(e.dir, "dscc"), "dscc", "true", 0)
	var m0 TaskMeta
	afterRaceMember = func(i int) {
		if i != 0 {
			return
		}
		awaitTaskCondition(t, func() bool {
			if _, err := os.Stat(startedFile); err != nil {
				return false
			}
			tasks, err := ListTasks()
			if err != nil || len(tasks) != 1 {
				return false
			}
			cur := tasks[0]
			if cur.Check == nil || cur.Check.State != checkRunning || cur.Check.Started.IsZero() {
				return false
			}
			m0 = cur
			return true
		})
	}
	t.Cleanup(func() { afterRaceMember = func(int) {} })

	checkCmd := fmt.Sprintf(`: > %q; while [ ! -e %q ]; do sleep 0.05; done`, startedFile, releaseFile)
	_, err := e.startRace(t, RaceSpec{
		Name:  "rb-chk",
		CLIs:  []string{"dscc", "Ghost"},
		Check: checkCmd,
	})
	if err == nil || !strings.Contains(err.Error(), "复核或 runner 仍在运行") {
		t.Fatalf("expected rollback refusal while check is running, got %v", err)
	}
	if m0.ID == "" || m0.Worktree == nil {
		t.Fatal("member 0 was not captured")
	}
	if _, statErr := os.Stat(m0.Worktree.Path); statErr != nil {
		t.Fatalf("member 0 worktree deleted while check was running: %v", statErr)
	}
	if _, statErr := os.Stat(mustTaskFile(t, m0.ID)); statErr != nil {
		t.Fatalf("member 0 meta.json deleted while check was running: %v", statErr)
	}
	// Release the check and verify it finishes cleanly into the preserved task directory.
	if err := os.WriteFile(releaseFile, []byte("go\n"), 0600); err != nil {
		t.Fatal(err)
	}
	awaitTaskCondition(t, func() bool {
		cur, err := ReadTask(m0.ID)
		return err == nil && cur.Check != nil && cur.Check.State == checkPassed && !runnerBusy(m0.ID)
	})
}
