package providers

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
	"loom/internal/worktreesetup"
)

func TestTaskCheckViewPreservesTail(t *testing.T) {
	const raw = "\x1b[31mfailed\x1b[0m"
	m := TaskMeta{Status: TaskDone, CheckSpec: &TaskCheckSpec{Command: "test"},
		Check: &TaskCheck{State: checkFailed, Tail: []string{raw}}}
	view := TaskCheckView(m)
	if !slices.Equal(view.Tail, []string{"failed"}) || m.Check.Tail[0] != raw {
		t.Fatalf("check view changed shared evidence: view=%q original=%q", view.Tail, m.Check.Tail)
	}
}

// Which check a new execution gets. Mutations: let the role win over the
// repository, or drop the recorded explicit-empty opt-out → red.
func TestResolveTaskCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	plain := t.TempDir() // not a repository: no repository default
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Check: "make test"}); err != nil {
		t.Fatal(err)
	}
	role := Role{Name: "coder", Check: "go vet ./..."}
	for _, c := range []struct {
		name string
		spec TaskSpec
		dir  string
		want *TaskCheckSpec
	}{
		{"task beats repo", TaskSpec{Check: &TaskCheckSpec{Command: " go test ./x ", Timeout: "2m"}}, repo, &TaskCheckSpec{Command: "go test ./x", Timeout: "2m", Source: CheckSourceTask}},
		{"repo beats role", TaskSpec{}, repo, &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo}},
		{"role outside a repository", TaskSpec{}, plain, &TaskCheckSpec{Command: "go vet ./...", Source: CheckSourceRole}},
		{"explicit empty turns it off", TaskSpec{Check: &TaskCheckSpec{}}, repo, &TaskCheckSpec{Source: CheckSourceOff}},
		{"an inherited off stays off (BG33-03)", TaskSpec{Check: &TaskCheckSpec{Source: CheckSourceOff}}, repo, &TaskCheckSpec{Source: CheckSourceOff}},
		{"readonly records the default, unconfirmed", TaskSpec{Autonomy: AutonomyReadonly}, repo, &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo}},
		{"a race member keeps its race's", TaskSpec{Race: &TaskRace{ID: "r"}}, repo, nil},
		{"a resumed session only inherits", TaskSpec{Resume: true}, repo, nil},
		{"an inherited check keeps its source", TaskSpec{Resume: true, Check: &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo}}, plain, &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo}},
	} {
		got, err := resolveTaskCheck(c.spec, role, c.dir)
		if err != nil || (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Errorf("%s: %+v %v, want %+v", c.name, got, err, c.want)
		}
	}
	for _, bad := range []*TaskCheckSpec{{Command: "x", Timeout: "soon"}, {Command: "x", Timeout: "-1m"}, {Timeout: "1m"}} {
		if _, err := resolveTaskCheck(TaskSpec{Check: bad}, role, repo); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// task wait returns the check's final state: it holds a reported_done task
// while its live runner has not recorded the check, and stops holding when
// that runner is gone (a crash mid-check must not hang the waiter).
// Mutations: drop checkPending from waitTasks → the live case returns at
// once; skip tasks without a worktree in checkWorktreeChecksIdle → red.
func TestWaitHoldsForTheCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, c := range []struct {
		name   string
		runner int
		check  *TaskCheck
		holds  bool
	}{
		{"not claimed yet, live runner", os.Getpid(), nil, true},
		{"running, live runner", os.Getpid(), &TaskCheck{State: checkRunning, Started: time.Now()}, true},
		{"running, runner gone", exitedTaskPID(t), &TaskCheck{State: checkRunning, Started: time.Now()}, false},
		{"recorded", os.Getpid(), &TaskCheck{State: checkFailed}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := "chk-" + filepath.Base(t.Name())
			done := time.Now()
			writeTaskFixture(t, TaskMeta{
				ID: id, CLI: "dscc", Engine: "claude", Workdir: dir, Status: TaskDone, Created: done, Finished: &done,
				Outcome: OutcomeReportedDone, RunnerPID: c.runner, RunnerStart: ProcessStart(c.runner),
				CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask}, Check: c.check,
				Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
				Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}},
			}, "p")
			_, err := WaitTaskResults([]string{id}, 300*time.Millisecond)
			if held := err == ErrWaitTimeout; held != c.holds {
				t.Fatalf("held=%v err=%v", held, err)
			}
			if ready := TaskReady(mustRead(t, id), false); ready == c.holds {
				t.Fatalf("TaskReady=%v", ready)
			}
			// The same state refuses send/--again into that ordinary checkout.
			if _, err := checkWorktreeChecksIdle(dir, ""); errors.Is(err, ErrCheckRunning) != c.holds {
				t.Fatalf("continuation: %v", err)
			}
			os.RemoveAll(mustTaskDir(t, id))
		})
	}
}

func mustRead(t *testing.T, id string) TaskMeta {
	t.Helper()
	m, err := ReadTask(id)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// D76 per engine × autonomy × source: which defaults run by themselves,
// which wait for the user, and which run in the Codex task's sandbox.
// Mutations: let workspace run a default, sandbox a full Codex task, or run
// an explicit check unconfirmed-only → red.
func TestCheckTierRules(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	confirmed := time.Now()
	for _, c := range []struct {
		engine, autonomy, source string
		confirmedLive            bool
		awaits, sandboxed, runs  bool
	}{
		{"claude", AutonomyFull, CheckSourceRepo, false, false, false, true},
		{"claude", AutonomyShell, CheckSourceRole, false, false, false, true},
		{"claude", AutonomyWorkspace, CheckSourceRepo, false, true, false, false},
		{"claude", AutonomyReadonly, CheckSourceRole, false, true, false, false},
		{"codex", AutonomyShell, CheckSourceRepo, false, false, true, true},
		{"codex", AutonomyFull, CheckSourceRepo, false, false, false, true},
		{"codex", AutonomyWorkspace, CheckSourceTask, false, false, false, true},
		{"codex", AutonomyWorkspace, CheckSourceRepo, true, false, false, true},
		{"codex", AutonomyShell, CheckSourceOff, false, false, false, false},
	} {
		spec := &TaskCheckSpec{Command: "make test", Source: c.source}
		if c.source == CheckSourceOff {
			spec.Command = ""
		}
		tm := TaskMeta{Engine: c.engine, Autonomy: c.autonomy, CheckSpec: spec}
		if c.confirmedLive {
			spec.ConfirmedAt = &confirmed
			tm.RunnerPID, tm.RunnerStart = os.Getpid(), ProcessStart(os.Getpid())
		}
		cmd, _ := tm.checkCommand()
		if got := [3]bool{CheckAwaitsConfirm(tm), checkSandboxed(tm), cmd != ""}; got != [3]bool{c.awaits, c.sandboxed, c.runs} {
			t.Errorf("%s/%s/%s confirmed=%v: awaits,sandboxed,runs=%v", c.engine, c.autonomy, c.source, c.confirmedLive, got)
		}
	}
}

// A sandboxed default runs as `<codex> sandbox -P :workspace -C DIR -- sh -c
// CMD` with the task's identity; an ordinary one is plain sh -c.
func TestCheckProcessUsesTheTaskSandbox(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	codex := taskTestScript(t, filepath.Join(dir, "codex"), "exit 0")
	tm := TaskMeta{ID: "sbx", CLI: "codex", Profile: "Codex", Engine: "codex", Autonomy: AutonomyShell, Workdir: dir,
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo}}
	cmd, err := checkProcess(tm, "make test")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{codex, "sandbox", "-P", ":workspace", "-C", dir, "--", "/bin/sh", "-c", "make test"}
	if strings.Join(cmd.Args, "\x00") != strings.Join(want, "\x00") || !slices.Contains(cmd.Env, "LOOM_TASK_ID=sbx") {
		t.Fatalf("argv %q env has id %v", cmd.Args, slices.Contains(cmd.Env, "LOOM_TASK_ID=sbx"))
	}
	tm.CheckSpec.Source = CheckSourceTask
	if cmd, _ = checkProcess(tm, "make test"); cmd.Args[0] != "/bin/sh" {
		t.Fatalf("explicit check sandboxed: %q", cmd.Args)
	}
}

// The user's run of an unconfirmed default (D76) through the detached
// `task _check` runner: refused while the dialog is stale (another command,
// a continuation now running in the checkout, already run), retried after a
// runner that died before recording. Mutations: skip the busy-checkout,
// queued-task or command check, list tasks strictly again, never re-offer
// an interrupted confirmation, or drop the runner's final drain → red.
func TestConfirmTaskCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	// The runner is detached: it lists the queue strictly as soon as it runs,
	// so a test that needs a record to exist only while it is confirming
	// holds the runner at an owned gate until the record is gone.
	hold := testisolate.NewGate(t)
	runner := taskTestScript(t, filepath.Join(dir, "runner"),
		hold.Command()+" || exit $?\n"+`exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	const command = "printf ran >> checked; exit 3"
	done := time.Now()
	fixture := func(id string, edit func(*TaskMeta)) {
		m := TaskMeta{ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace, Workdir: dir, Status: TaskDone, Created: done, Finished: &done,
			Outcome: OutcomeReportedDone, CheckSpec: &TaskCheckSpec{Command: command, Source: CheckSourceRepo},
			Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
			Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}}}
		if edit != nil {
			edit(&m)
		}
		writeTaskFixture(t, m, "p")
	}
	settled := func(id string) TaskMeta {
		t.Helper()
		var m TaskMeta
		// A recorded result precedes the runner's final queue drain. Wait
		// for that writer to exit before reusing or removing its files.
		awaitTaskCondition(t, func() bool { m = mustRead(t, id); return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m) })
		m, err := RereadSettledCheck(m)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	refused := func(id, cmd, why string) {
		t.Helper()
		if _, err := ConfirmTaskCheck(id, cmd, runner); !errors.Is(err, ErrCheckNotConfirmable) {
			t.Fatalf("%s: %v", why, err)
		}
	}
	fixture("ask", nil)
	if v := TaskCheckView(mustRead(t, "ask")); v.State != CheckStateUnconfirmed || v.Command != command {
		t.Fatalf("view %+v", v)
	}
	refused("ask", "make test", "a command the user was not shown")
	fixture("busy", func(m *TaskMeta) {
		m.Status, m.Finished, m.CheckSpec = TaskRunning, nil, nil
		m.PID, m.ProcessStart = os.Getpid(), ProcessStart(os.Getpid())
	})
	refused("ask", command, "a continuation started in the checkout after the dialog opened")
	os.RemoveAll(mustTaskDir(t, "busy"))
	// BG55-02: a queued task for this checkout would start during the check.
	fixture("next", func(m *TaskMeta) {
		m.Status, m.Finished, m.Outcome, m.CheckSpec, m.After = TaskQueued, nil, OutcomeRunning, nil, []string{"ask"}
	})
	refused("ask", command, "a queued task for the same checkout")
	os.RemoveAll(mustTaskDir(t, "next"))
	// BG55-02: an unrelated unreadable record must not block every confirmation.
	if err := os.MkdirAll(mustTaskDir(t, "junk"), 0700); err != nil || os.WriteFile(filepath.Join(mustTaskDir(t, "junk"), "meta.json"), []byte("{not json"), 0600) != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmTaskCheck("ask", command, runner); err != nil {
		t.Fatal(err)
	}
	os.RemoveAll(mustTaskDir(t, "junk")) // the queue itself still lists strictly
	hold.Release()
	if m := settled("ask"); m.Check.State != checkFailed || *m.Check.ExitCode != 3 {
		t.Fatalf("confirmed check: %+v", m.Check)
	}
	refused("ask", command, "a second confirmation")
	// A task queued for this checkout while a confirmed check runs waits for
	// it, and the check's runner starts it when it ends (no other drain).
	// The check runs until the test releases the gate: a fixed sleep ended
	// before DrainQueue on a loaded machine.
	slow := testisolate.NewGate(t)
	gated := "exec " + slow.Command()
	fixture("slowchk", func(m *TaskMeta) { m.CheckSpec.Command = gated })
	if _, err := ConfirmTaskCheck("slowchk", gated, runner); err != nil {
		t.Fatal(err)
	}
	fixture("later", func(m *TaskMeta) {
		m.Status, m.Finished, m.Outcome, m.CheckSpec, m.Executable = TaskQueued, nil, OutcomeRunning, nil, runner
	})
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	if m := mustRead(t, "later"); m.Status != TaskQueued || m.QueueReason != QueueCheck {
		t.Fatalf("queued during the check: %s %q", m.Status, m.QueueReason)
	}
	slow.Release()
	settled("slowchk")
	awaitTaskCondition(t, func() bool {
		m, _ := RefreshTask("later")
		return m.Status != TaskQueued && m.Ended() && !taskRunnerAlive(m)
	})
	os.RemoveAll(mustTaskDir(t, "later"))
	// Mid-run failure: the confirmed runner died before recording.
	os.Remove(filepath.Join(dir, "checked"))
	fixture("retry", func(m *TaskMeta) {
		m.CheckSpec.ConfirmedAt = &done
		m.Check = &TaskCheck{Command: command, State: checkRunning, Started: done}
		m.RunnerPID = exitedTaskPID(t)
	})
	if v := TaskCheckView(mustRead(t, "retry")); v.State != CheckStateUnconfirmed || !strings.Contains(v.Error, "可以再确认一次") {
		t.Fatalf("interrupted view %+v", v)
	}
	if _, err := ConfirmTaskCheck("retry", command, runner); err != nil {
		t.Fatal(err)
	}
	if m := settled("retry"); m.Check.State != checkFailed {
		t.Fatalf("retried check: %+v", m.Check)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "checked")); string(b) != "ran" {
		t.Fatalf("retry ran %q", b)
	}
}

// A waiter (task wait, task check --yes, the card) that read a running
// check just before the runner recorded the result and exited must show the
// result, not the stale claim; a re-read that fails is reported as such.
// Mutations: return t unchanged, gate the re-read on HasCheck again, or
// drop the read error → red.
func TestRereadSettledCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	done, code := time.Now(), 3
	final := &TaskCheck{Command: "make test", State: checkFailed, ExitCode: &code}
	// A confirmed default of a workspace task: on the stale read it looks
	// interrupted, so this is the case HasCheck would have hidden.
	writeTaskFixture(t, TaskMeta{ID: "late", CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace, Workdir: dir, Status: TaskDone, Created: done, Finished: &done,
		Outcome: OutcomeReportedDone, RunnerPID: exitedTaskPID(t), CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo, ConfirmedAt: &done}, Check: final,
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}}}, "p")
	stale := mustRead(t, "late")
	stale.Check = &TaskCheck{Command: "make test", State: checkRunning}
	if !CheckSettled(stale) {
		t.Fatal("fixture: the runner should look gone")
	}
	if got, err := RereadSettledCheck(stale); err != nil || got.Check.State != checkFailed {
		t.Fatalf("stale claim returned: %+v %v", got.Check, err)
	}
	if v := TaskCheckView(stale); v.State != checkFailed {
		t.Fatalf("card view of the stale read: %+v", v)
	}
	// BG60-06: when the re-read itself fails, say so instead of 「中断」.
	if err := os.WriteFile(filepath.Join(mustTaskDir(t, "late"), "meta.json"), []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RereadSettledCheck(stale); err == nil {
		t.Fatal("a failed re-read was swallowed")
	}
	if v := TaskCheckView(stale); v.State != checkError || !strings.Contains(v.Error, "读取任务记录失败") || strings.Contains(v.Error, "中断") {
		t.Fatalf("card view after a failed re-read: %+v", v)
	}
}

// BG55-02: while a check runs in a checkout (an automatic one, or one the
// user confirmed), the queue keeps a task for that checkout waiting and a
// continuation into it is refused; once the check is recorded both go on.
// Mutations: drop the queue hold, or the continuation guard → red.
func TestCheckHoldsTheCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	other := t.TempDir()
	done := time.Now()
	confirmed := done
	writeTaskFixture(t, TaskMeta{ID: "chk", CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace, Workdir: dir, Status: TaskDone, Created: done, Finished: &done,
		Outcome: OutcomeReportedDone, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo, ConfirmedAt: &confirmed}, Check: &TaskCheck{Command: "make test", State: checkRunning, Started: done},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}}}, "p")
	for id, wd := range map[string]string{"same": dir, "elsewhere": other} {
		// Only dispatch is under test. An omitted executable would launch
		// this test binary as loomd and recursively run the whole suite.
		writeTaskFixture(t, TaskMeta{ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: wd, Status: TaskQueued, Created: done, Outcome: OutcomeRunning, Executable: "/bin/true"}, "p")
	}
	if _, err := checkWorktreeChecksIdle(dir, ""); !errors.Is(err, ErrCheckRunning) {
		t.Fatal("a continuation may start while the confirmed check runs")
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	if m := mustRead(t, "same"); m.Status != TaskQueued || m.QueueReason != QueueCheck {
		t.Fatalf("same checkout: %s %q", m.Status, m.QueueReason)
	}
	if m := mustRead(t, "elsewhere"); m.Status == TaskQueued {
		t.Fatalf("another checkout was held: %q", m.QueueReason)
	}
	if _, err := updateTask("chk", func(m *TaskMeta) bool { m.Check.State = checkPassed; return true }); err != nil {
		t.Fatal(err)
	}
	if _, err := checkWorktreeChecksIdle(dir, ""); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	if m := mustRead(t, "same"); m.QueueReason == QueueCheck {
		t.Fatal("still held after the check")
	}
}
