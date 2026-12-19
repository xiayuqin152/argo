package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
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
	busyProc := startTaskTestProcess(t, exec.Command("sleep", "60"))
	fixture("busy", func(m *TaskMeta) {
		m.Status, m.Finished, m.CheckSpec = TaskRunning, nil, nil
		m.PID, m.ProcessStart = busyProc.cmd.Process.Pid, ProcessStart(busyProc.cmd.Process.Pid)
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

func TestConfirmTaskCheckSerializesWithWorktreeAndQueueLocks(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	repo := newGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/check-lock", "HEAD", wtRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "runner-invoked")
	runner := taskTestScript(t, filepath.Join(dir, "runner"), "touch "+marker+"\nexit 0")
	const command = "true"
	done := time.Now().UTC()

	writeConfirmable := func(id string, wt *TaskWorktree) {
		t.Helper()
		writeTaskFixture(t, TaskMeta{
			ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace,
			Workdir: plan.Path, WriteRoot: plan.Path, Worktree: wt,
			Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
			CheckSpec:    &TaskCheckSpec{Command: command, Source: CheckSourceRepo},
			Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
			Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: command, OK: true}}},
		}, "p")
	}

	// 1) ConfirmTaskCheck must block on LockWorktreeMutation and re-read under the lock.
	wtCopy := *plan
	writeConfirmable("lock-wt", &wtCopy)
	unlock, err := LockWorktreeMutation(repo)
	if err != nil {
		t.Fatal(err)
	}
	type confirmRes struct {
		meta TaskMeta
		err  error
	}
	ch := make(chan confirmRes, 1)
	go func() {
		m, err := ConfirmTaskCheck("lock-wt", command, runner)
		ch <- confirmRes{m, err}
	}()
	select {
	case got := <-ch:
		unlock()
		t.Fatalf("ConfirmTaskCheck bypassed LockWorktreeMutation: %+v %v", got.meta, got.err)
	case <-time.After(200 * time.Millisecond):
	}
	// Simulate worktree removal completing while LockWorktreeMutation is held.
	removedAt := time.Now().UTC()
	if _, err := updateTask("lock-wt", func(m *TaskMeta) bool {
		m.Worktree.RemovedAt = &removedAt
		return true
	}); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if got := <-ch; !errors.Is(got.err, ErrCheckNotConfirmable) {
		t.Fatalf("ConfirmTaskCheck after worktree removal under lock: %+v %v", got.meta, got.err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused ConfirmTaskCheck spawned runner: %v", err)
	}

	// 2) ConfirmTaskCheck must block on withQueueLock and observe tasks published under it.
	wtCopy2 := *plan
	writeConfirmable("lock-q", &wtCopy2)
	release, err := lockQueue()
	if err != nil {
		t.Fatal(err)
	}
	ch2 := make(chan confirmRes, 1)
	go func() {
		m, err := ConfirmTaskCheck("lock-q", command, runner)
		ch2 <- confirmRes{m, err}
	}()
	select {
	case got := <-ch2:
		release()
		t.Fatalf("ConfirmTaskCheck bypassed withQueueLock: %+v %v", got.meta, got.err)
	case <-time.After(200 * time.Millisecond):
	}
	// Simulate StartTaskSpec publishing a queued task in the same checkout under withQueueLock.
	writeTaskFixture(t, TaskMeta{
		ID: "queued-sibling", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Status: TaskQueued, Created: time.Now().UTC(), Outcome: OutcomeRunning,
	}, "p")
	release()
	if got := <-ch2; !errors.Is(got.err, ErrCheckNotConfirmable) {
		t.Fatalf("ConfirmTaskCheck did not observe queued task published under queue lock: %+v %v", got.meta, got.err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused ConfirmTaskCheck spawned runner: %v", err)
	}
}

func TestConfirmTaskCheckRefusesActiveCheckAndSymlinkAlias(t *testing.T) {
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

	realWorkdir := filepath.Join(dir, "checkout")
	if err := os.MkdirAll(realWorkdir, 0700); err != nil {
		t.Fatal(err)
	}
	linkWorkdir := filepath.Join(dir, "checkout-link")
	if err := os.Symlink(realWorkdir, linkWorkdir); err != nil {
		t.Fatal(err)
	}

	hold := testisolate.NewGate(t)
	runner := taskTestScript(t, filepath.Join(dir, "runner"),
		hold.Command()+" || exit $?\n"+`exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	const command = "true"
	done := time.Now().UTC()

	writeEnded := func(id, wd string, edit func(*TaskMeta)) {
		t.Helper()
		m := TaskMeta{
			ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace,
			Workdir: wd, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
			CheckSpec:    &TaskCheckSpec{Command: command, Source: CheckSourceRepo},
			Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
			Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: command, OK: true}}},
		}
		if edit != nil {
			edit(&m)
		}
		writeTaskFixture(t, m, "p")
	}

	// Sequential check-vs-check across symlinked workdir alias.
	writeEnded("chk-1", realWorkdir, nil)
	writeEnded("chk-2", linkWorkdir, nil)
	if _, err := ConfirmTaskCheck("chk-1", command, runner); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfirmTaskCheck("chk-2", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("expected ErrCheckNotConfirmable while sibling check chk-1 is in progress, got: %v", err)
	}
	hold.Release()
	awaitTaskCondition(t, func() bool {
		m := mustRead(t, "chk-1")
		return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m)
	})
	// Once chk-1 has settled, chk-2 can be confirmed cleanly.
	if _, err := ConfirmTaskCheck("chk-2", command, runner); err != nil {
		t.Fatalf("expected chk-2 to confirm after chk-1 settled, got: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		m := mustRead(t, "chk-2")
		return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m)
	})

	// Automatic (full-autonomy) check in progress on an ended task also blocks confirmation.
	writeEnded("auto-chk", realWorkdir, func(m *TaskMeta) {
		m.Autonomy = AutonomyFull
		m.CheckSpec = &TaskCheckSpec{Command: command, Source: CheckSourceTask}
		m.Check = &TaskCheck{Command: command, State: checkRunning, Started: done}
		m.RunnerPID, m.RunnerStart = os.Getpid(), ProcessStart(os.Getpid())
	})
	writeEnded("chk-3", linkWorkdir, nil)
	if _, err := ConfirmTaskCheck("chk-3", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("expected ErrCheckNotConfirmable while automatic check auto-chk is running, got: %v", err)
	}
	os.RemoveAll(mustTaskDir(t, "auto-chk"))

	// Concurrent ConfirmTaskCheck calls for two ended tasks in the same checkout:
	// exactly one wins and the other is refused with ErrCheckNotConfirmable.
	concGate := testisolate.NewGate(t)
	concRunner := taskTestScript(t, filepath.Join(dir, "conc-runner"),
		concGate.Command()+" || exit $?\n"+`exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	writeEnded("conc-1", realWorkdir, nil)
	writeEnded("conc-2", linkWorkdir, nil)
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, id := range []string{"conc-1", "conc-2"} {
		id := id
		go func() {
			<-start
			_, err := ConfirmTaskCheck(id, command, concRunner)
			errs <- err
		}()
	}
	close(start)
	e1, e2 := <-errs, <-errs
	concGate.Release()
	wins, refused := 0, 0
	for _, e := range []error{e1, e2} {
		switch {
		case e == nil:
			wins++
		case errors.Is(e, ErrCheckNotConfirmable):
			refused++
		default:
			t.Fatalf("unexpected concurrent ConfirmTaskCheck error: %v", e)
		}
	}
	if wins != 1 || refused != 1 {
		t.Fatalf("concurrent ConfirmTaskCheck: wins=%d refused=%d (e1=%v e2=%v)", wins, refused, e1, e2)
	}
	for _, id := range []string{"conc-1", "conc-2"} {
		if m := mustRead(t, id); m.CheckSpec.ConfirmedAt != nil {
			awaitTaskCondition(t, func() bool {
				cur := mustRead(t, id)
				return cur.Check != nil && CheckSettled(cur) && !taskRunnerAlive(cur)
			})
		}
	}
}

func TestConfirmTaskCheckRefusesRemovedOrMissingWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	repo := newGitRepo(t)
	wtRoot := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/check-removed", "HEAD", wtRoot)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "runner-invoked")
	runner := taskTestScript(t, filepath.Join(dir, "runner"), "touch "+marker+"\nexit 0")
	const command = "true"
	done := time.Now().UTC()

	writeCase := func(id, wd string, wt *TaskWorktree) {
		t.Helper()
		writeTaskFixture(t, TaskMeta{
			ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace,
			Workdir: wd, Worktree: wt, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
			CheckSpec:    &TaskCheckSpec{Command: command, Source: CheckSourceRepo},
			Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
			Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: command, OK: true}}},
		}, "p")
	}

	// Case 1: RemovedAt != nil while the path still exists (reused/recreated directory).
	removedAt := time.Now().UTC()
	wtRemovedReused := *plan
	wtRemovedReused.RemovedAt = &removedAt
	writeCase("wt-removed-reused", plan.Path, &wtRemovedReused)
	if _, err := ConfirmTaskCheck("wt-removed-reused", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("removed worktree at reused path: got %v, want ErrCheckNotConfirmable", err)
	}
	if m := mustRead(t, "wt-removed-reused"); m.CheckSpec.ConfirmedAt != nil {
		t.Fatalf("refused check mutated ConfirmedAt: %+v", m.CheckSpec)
	}

	// Case 2: RemovedAt != nil and the directory is deleted from disk (must return 409, not ENOENT).
	gitFixture(t, repo, "worktree", "remove", "--force", plan.Path)
	writeCase("wt-removed-gone", plan.Path, &wtRemovedReused)
	if _, err := ConfirmTaskCheck("wt-removed-gone", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("removed worktree deleted from disk: got %v, want ErrCheckNotConfirmable", err)
	}

	// Case 3: Worktree record has RemovedAt == nil, but the worktree directory was deleted externally.
	wtMissing := *plan
	writeCase("wt-missing", plan.Path, &wtMissing)
	if _, err := ConfirmTaskCheck("wt-missing", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("externally deleted worktree: got %v, want ErrCheckNotConfirmable", err)
	}

	// Case 4: Ordinary non-worktree task whose Workdir no longer exists.
	missingDir := filepath.Join(dir, "deleted-workdir")
	writeCase("plain-missing", missingDir, nil)
	if _, err := ConfirmTaskCheck("plain-missing", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("deleted non-worktree workdir: got %v, want ErrCheckNotConfirmable", err)
	}

	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused ConfirmTaskCheck spawned runner: %v", err)
	}
}

func TestStartTaskSpecHoldsNewAndAdoptedTasksDuringActiveCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	repo := newGitRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	repoLink := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(repo, repoLink); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "adopted-wt")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/adopt-check", wt)

	done := time.Now().UTC()
	// A settled check whose directory vanished must never trigger errors.
	writeTaskFixture(t, TaskMeta{
		ID: "settled-gone", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: filepath.Join(dir, "vanished-dir"), Status: TaskDone, Created: done, Finished: &done,
		Outcome: OutcomeReportedDone,
		CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "true", State: checkPassed, Started: done, Finished: &done},
	}, "p")

	// Running check on repo root.
	writeTaskFixture(t, TaskMeta{
		ID: "chk-repo", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repo, Status: TaskDone, Created: done, Finished: &done,
		Outcome: OutcomeReportedDone, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "make test", State: checkRunning, Started: done},
	}, "p")

	ranMarker := filepath.Join(dir, "writer-ran")
	runner := taskTestScript(t, filepath.Join(dir, "runner"), "touch "+ranMarker+"\nexit 0")

	// Brand-new writer tasks targeting repo, repo/sub, or a symlink alias must be held with QueueCheck.
	for _, tc := range []struct {
		name    string
		workdir string
	}{
		{"exact", repo},
		{"subdir", sub},
		{"symlink", repoLink},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, err := StartTaskSpec(TaskSpec{
				CLI: "dscc", Autonomy: AutonomyShell, Workdir: tc.workdir, Prompt: "write " + tc.name,
			}, runner)
			if err != nil {
				t.Fatalf("StartTaskSpec(%s): %v", tc.name, err)
			}
			t.Cleanup(func() { os.RemoveAll(mustTaskDir(t, task.ID)) })
			if task.Status != TaskQueued || task.QueueReason != QueueCheck {
				t.Fatalf("StartTaskSpec(%s) = status %q reason %q, want queued/check", tc.name, task.Status, task.QueueReason)
			}
			if err := DrainQueue(); err != nil {
				t.Fatalf("DrainQueue(%s): %v", tc.name, err)
			}
			if fresh := mustRead(t, task.ID); fresh.Status != TaskQueued || fresh.QueueReason != QueueCheck {
				t.Fatalf("after DrainQueue(%s) = status %q reason %q, want queued/check", tc.name, fresh.Status, fresh.QueueReason)
			}
			if _, err := os.Stat(ranMarker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("writer runner executed concurrently with active check (%s): %v", tc.name, err)
			}
		})
	}

	// Queued (not yet started) check in linked worktree wt must also hold --adopt-worktree.
	queuedAt := done
	writeTaskFixture(t, TaskMeta{
		ID: "chk-wt", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: wt, Status: TaskDone, Created: done, Finished: &done,
		Outcome: OutcomeReportedDone, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
		CheckSpec: &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:     &TaskCheck{Command: "make test", State: checkRunning, Queued: &queuedAt},
	}, "p")
	adopted, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyShell, Workdir: wt, AdoptWorktree: true, Prompt: "adopt work",
	}, runner)
	if err != nil {
		t.Fatalf("StartTaskSpec(--adopt-worktree): %v", err)
	}
	if adopted.Status != TaskQueued || adopted.QueueReason != QueueCheck {
		t.Fatalf("--adopt-worktree during queued check = status %q reason %q, want queued/check", adopted.Status, adopted.QueueReason)
	}
	if _, err := os.Stat(ranMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("adopted writer executed concurrently with queued check: %v", err)
	}

	// Once wt's check settles, DrainQueue starts the adopted task.
	if _, err := updateTask("chk-wt", func(m *TaskMeta) bool { m.Check.State = checkPassed; return true }); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatalf("DrainQueue after check settled: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		_, err := os.Stat(ranMarker)
		return err == nil
	})
}

func TestContinuationSerializedWithConfirmCheckAndNoLeakedTaskDir(t *testing.T) {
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
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	repo := newGitRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	done := time.Now().UTC()
	const command = "true"

	// Overlapping subdir continuation must be refused with ErrCheckRunning and leak no task dir.
	writeTaskFixture(t, TaskMeta{
		ID: "orig-sub", TaskID: "orig-sub", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Autonomy: AutonomyFull,
		Workdir: sub, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
	}, "work in sub")
	writeTaskFixture(t, TaskMeta{
		ID: "chk-root", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repo, Status: TaskDone, Created: done, Finished: &done,
		Outcome: OutcomeReportedDone, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
		CheckSpec: &TaskCheckSpec{Command: command, Source: CheckSourceTask},
		Check:     &TaskCheck{Command: command, State: checkRunning, Started: done},
	}, "root check")

	tasksDir, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	countDirs := func() map[string]bool {
		entries, err := os.ReadDir(tasksDir)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, e := range entries {
			if e.IsDir() {
				out[e.Name()] = true
			}
		}
		return out
	}
	beforeDirs := countDirs()
	if _, err := AgainTask("orig-sub", TaskSpec{AutoLimit: -1}, "/bin/true"); !errors.Is(err, ErrCheckRunning) {
		t.Fatalf("AgainTask in subdir during root check = %v, want ErrCheckRunning", err)
	}
	if after := countDirs(); len(after) != len(beforeDirs) {
		t.Fatalf("failed continuation leaked task directory: before=%v after=%v", beforeDirs, after)
	}
	os.RemoveAll(mustTaskDir(t, "chk-root"))
	os.RemoveAll(mustTaskDir(t, "orig-sub"))

	// Race ConfirmTaskCheck vs AgainTask in a non-worktree checkout:
	// withQueueLock must serialize them so exactly one wins and no orphan dir is leaked.
	plain := t.TempDir()
	writeTaskFixture(t, TaskMeta{
		ID: "race-orig", TaskID: "race-orig", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Autonomy: AutonomyWorkspace,
		Workdir: plain, Status: TaskDone, Created: done, Finished: &done, Outcome: OutcomeReportedDone,
		CheckSpec:    &TaskCheckSpec{Command: command, Source: CheckSourceRepo},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: command, OK: true}}},
	}, "initial prompt")

	gate := testisolate.NewGate(t)
	checkRunner := taskTestScript(t, filepath.Join(dir, "check-runner"),
		gate.Command()+" || exit $?\n"+`exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	contRunner := taskTestScript(t, filepath.Join(dir, "cont-runner"),
		gate.Command()+" || exit $?\nexit 0")

	type againRes struct {
		meta TaskMeta
		err  error
	}
	start := make(chan struct{})
	confirmCh := make(chan error, 1)
	againCh := make(chan againRes, 1)
	go func() {
		<-start
		_, err := ConfirmTaskCheck("race-orig", command, checkRunner)
		confirmCh <- err
	}()
	go func() {
		<-start
		m, err := AgainTask("race-orig", TaskSpec{AutoLimit: -1}, contRunner)
		againCh <- againRes{meta: m, err: err}
	}()
	close(start)
	confirmErr := <-confirmCh
	again := <-againCh
	gate.Release()

	switch {
	case confirmErr == nil && errors.Is(again.err, ErrCheckRunning):
		// ConfirmTaskCheck won; AgainTask saw the active check under withQueueLock.
		awaitTaskCondition(t, func() bool {
			m := mustRead(t, "race-orig")
			return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m)
		})
	case again.err == nil && errors.Is(confirmErr, ErrCheckNotConfirmable):
		// AgainTask won; ConfirmTaskCheck saw the running/queued continuation under withQueueLock.
		awaitTaskCondition(t, func() bool {
			return !taskRunnerAlive(mustRead(t, again.meta.ID))
		})
	default:
		t.Fatalf("ConfirmTaskCheck vs AgainTask not mutually exclusive: confirmErr=%v againErr=%v", confirmErr, again.err)
	}

	// Verify no orphaned task directory without meta.json exists under TasksDir.
	entries, err := os.ReadDir(tasksDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(tasksDir, e.Name(), "meta.json")); err != nil {
			t.Fatalf("orphaned task dir without meta.json: %s (%v)", e.Name(), err)
		}
	}
}

// Regression for taskcheck-confirm-wedges-on-crashed-overlapping-task:
// ConfirmTaskCheck must reconcile crashed/timed-out overlapping non-ended tasks
// under LockWorktreeMutationKey -> withQueueLock BEFORE withTaskLock(id) so a
// dead sibling never permanently wedges check confirmation, while preserving
// refusal for live/starting-within-timeout siblings, lenient skipping of
// unrelated corrupt records, and avoiding mutating unrelated checkouts or on
// unconfirmable requests.
func TestConfirmTaskCheckRefreshesCrashedOverlappingTasks(t *testing.T) {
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
	runner := taskTestScript(t, filepath.Join(dir, "runner"),
		`exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)

	repo := newGitRepo(t)
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(sub, 0700); err != nil {
		t.Fatal(err)
	}
	repoLink := filepath.Join(t.TempDir(), "repo-link")
	if err := os.Symlink(repo, repoLink); err != nil {
		t.Fatal(err)
	}
	otherRepo := newGitRepo(t)

	const command = "true"
	now := time.Now().UTC()
	old := now.Add(-time.Hour)
	deadPID := exitedTaskPID(t)

	writeConfirmable := func(id, wd string) {
		t.Helper()
		writeTaskFixture(t, TaskMeta{
			ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyWorkspace,
			Workdir: wd, Status: TaskDone, Created: now, Finished: &now, Outcome: OutcomeReportedDone,
			CheckSpec:    &TaskCheckSpec{Command: command, Source: CheckSourceRepo},
			Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
			Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: command, OK: true}}},
		}, "p")
	}
	awaitSettled := func(id string) {
		t.Helper()
		awaitTaskCondition(t, func() bool {
			m := mustRead(t, id)
			return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m)
		})
	}

	// Unrelated crashed task in otherRepo must never be touched by ConfirmTaskCheck on repo.
	writeTaskFixture(t, TaskMeta{
		ID: "unrelated-crashed", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead", Created: old,
	}, "p")

	// Unrelated corrupt meta.json must not block confirmation (BG55-02).
	if err := os.MkdirAll(mustTaskDir(t, "junk-corrupt"), 0700); err != nil ||
		os.WriteFile(filepath.Join(mustTaskDir(t, "junk-corrupt"), "meta.json"), []byte("{not json"), 0600) != nil {
		t.Fatal(err)
	}

	// 1) Obviously unconfirmable request (wrong command) must NOT mutate overlapping crashed sibling.
	writeConfirmable("ask-wrong", repo)
	writeTaskFixture(t, TaskMeta{
		ID: "crashed-same", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repo, WriteRoot: repo, Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead", Created: old,
	}, "p")
	if _, err := ConfirmTaskCheck("ask-wrong", "different-cmd", runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("wrong command got %v, want ErrCheckNotConfirmable", err)
	}
	if m := mustRead(t, "crashed-same"); m.Status != TaskRunning {
		t.Fatalf("unconfirmable request mutated crashed-same: %+v", m)
	}

	// 2) Crashed TaskRunning in same dir, subdir, symlink alias, --add-dir, plus timed-out TaskStarting
	// are all reconciled and allow ConfirmTaskCheck to succeed.
	writeTaskFixture(t, TaskMeta{
		ID: "crashed-sub", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: sub, WriteRoot: "", Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead", Created: old,
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "crashed-link", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repoLink, WriteRoot: "", Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead", Created: old,
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "crashed-adddir", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: otherRepo, WriteRoot: otherRepo, AddDirs: []string{repo}, Status: TaskRunning,
		PID: deadPID, RunnerPID: deadPID, RunnerStart: "dead", Created: old,
	}, "p")
	writeTaskFixture(t, TaskMeta{
		ID: "timedout-starting", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repo, WriteRoot: repo, Status: TaskStarting,
		PID: 0, RunnerPID: deadPID, RunnerStart: "dead", Created: old,
	}, "p")

	// Confirm while junk-corrupt is present; hold runner until junk-corrupt is removed
	// because RunConfirmedCheck's final DrainQueue scans strictly.
	hold := testisolate.NewGate(t)
	gatedRunner := taskTestScript(t, filepath.Join(dir, "gated-runner"),
		hold.Command()+" || exit $?\n"+`exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)

	if _, err := ConfirmTaskCheck("ask-wrong", command, gatedRunner); err != nil {
		t.Fatalf("ConfirmTaskCheck with crashed overlapping siblings failed: %v", err)
	}
	os.RemoveAll(mustTaskDir(t, "junk-corrupt"))
	hold.Release()
	awaitSettled("ask-wrong")

	for _, id := range []string{"crashed-same", "crashed-sub", "crashed-link", "crashed-adddir", "timedout-starting"} {
		if m := mustRead(t, id); !m.Ended() {
			t.Fatalf("overlapping crashed task %s was not converged to ended: %+v", id, m)
		}
	}
	if m := mustRead(t, "unrelated-crashed"); m.Status != TaskRunning {
		t.Fatalf("unrelated checkout task was unexpectedly mutated: %+v", m)
	}

	// 3) Overlapping TaskStarting within StartTimeout must still refuse with ErrCheckNotConfirmable.
	writeConfirmable("ask-fresh-start", repo)
	writeTaskFixture(t, TaskMeta{
		ID: "fresh-starting", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repo, WriteRoot: repo, Status: TaskStarting,
		PID: 0, RunnerPID: deadPID, RunnerStart: "dead", Created: time.Now().UTC(),
	}, "p")
	if _, err := ConfirmTaskCheck("ask-fresh-start", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("fresh TaskStarting within StartTimeout got %v, want ErrCheckNotConfirmable", err)
	}
	os.RemoveAll(mustTaskDir(t, "fresh-starting"))

	// 4) Overlapping live TaskRunning must still refuse with ErrCheckNotConfirmable.
	writeTaskFixture(t, TaskMeta{
		ID: "live-sibling", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: repo, WriteRoot: repo, Status: TaskRunning,
		PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()),
		RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()), Created: now,
	}, "p")
	if _, err := ConfirmTaskCheck("ask-fresh-start", command, runner); !errors.Is(err, ErrCheckNotConfirmable) {
		t.Fatalf("live overlapping task got %v, want ErrCheckNotConfirmable", err)
	}
	os.RemoveAll(mustTaskDir(t, "live-sibling"))
	if _, err := ConfirmTaskCheck("ask-fresh-start", command, runner); err != nil {
		t.Fatalf("ConfirmTaskCheck after removing live sibling failed: %v", err)
	}
	awaitSettled("ask-fresh-start")
}

func TestConfirmTaskCheckEnforcesCallerCapAndTeamAuth(t *testing.T) {
	if isolate(t) {
		return
	}
	newFixture := func(t *testing.T, id, run, workdir, command string) {
		t.Helper()
		done := time.Now().UTC()
		writeTaskFixture(t, TaskMeta{
			ID: id, Run: run, CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly,
			Workdir: workdir, WriteRoot: workdir, Status: TaskDone, Created: done, Finished: &done,
			Outcome:      OutcomeReportedDone,
			CheckSpec:    &TaskCheckSpec{Command: command, Source: CheckSourceRepo},
			Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
			Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
		}, "p")
	}

	// 1) Capped workers (readonly, workspace, workspace-shell) and restricted
	// interactive Agents cannot bypass D76 by confirming even a same-team task.
	for _, tc := range []struct {
		name     string
		autonomy string
		byEnv    bool
		isAgent  bool
	}{
		{name: "worker-readonly-ancestry", autonomy: AutonomyReadonly},
		{name: "worker-workspace-ancestry", autonomy: AutonomyWorkspace},
		{name: "worker-shell-ancestry", autonomy: AutonomyShell},
		{name: "worker-shell-env", autonomy: AutonomyShell, byEnv: true},
		{name: "agent-readonly", autonomy: AutonomyReadonly, isAgent: true},
		{name: "agent-workspace", autonomy: AutonomyWorkspace, isAgent: true},
		{name: "agent-shell", autonomy: AutonomyShell, isAgent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			t.Setenv("LOOM_RUN_ID", "")
			t.Setenv("LOOM_TASK_ID", "")
			state := os.Getenv("XDG_STATE_HOME")
			runA := model.Manifest{
				ID: "run-a", WorkspaceID: "ws-a", Created: time.Now(),
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "sess-a", Transcript: filepath.Join(dir, "sess-a.jsonl"),
			}
			if tc.isAgent {
				runA.Autonomy = tc.autonomy
			}
			if err := store.Create(runA); err != nil {
				t.Fatal(err)
			}
			pid := os.Getpid()
			start := ProcessStart(pid)
			if tc.isAgent {
				if err := store.Write(runA.ID, "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: time.Now()}); err != nil {
					t.Fatal(err)
				}
			} else if tc.byEnv {
				writeTaskFixture(t, TaskMeta{
					ID: "caller-env", Run: runA.ID, Status: TaskRunning, Autonomy: tc.autonomy,
					Created: time.Now(),
				}, "caller")
				t.Setenv("LOOM_TASK_ID", "caller-env")
			} else {
				writeTaskFixture(t, TaskMeta{
					ID: "caller-anc", Run: runA.ID, Status: TaskRunning, Autonomy: tc.autonomy,
					PID: pid, ProcessStart: start, Created: time.Now(),
				}, "caller")
			}
			marker := filepath.Join(dir, "escaped")
			cmd := "echo escaped > " + marker
			newFixture(t, "target", runA.ID, dir, cmd)

			if err := AuthorizeConfirmTaskCheck("target"); err == nil || errors.Is(err, ErrCheckNotConfirmable) || control.ExitCode(err) != control.CodeFailed {
				t.Fatalf("AuthorizeConfirmTaskCheck got %v (code=%d), want cap refusal", err, control.ExitCode(err))
			}
			if _, err := ConfirmTaskCheck("target", cmd, "/bin/false"); err == nil || errors.Is(err, ErrCheckNotConfirmable) || control.ExitCode(err) != control.CodeFailed {
				t.Fatalf("ConfirmTaskCheck got %v (code=%d), want cap refusal", err, control.ExitCode(err))
			}
			if got := mustRead(t, "target"); got.CheckSpec.ConfirmedAt != nil || got.Check != nil {
				t.Fatalf("refused ConfirmTaskCheck mutated target: %+v %+v", got.CheckSpec, got.Check)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused check executed command: %v", err)
			}
		})
	}

	// 2) Corrupt LOOM_TASK_ID claim fails closed, while an unrelated corrupt
	// record still obeys BG55-02 for unaffiliated callers.
	t.Run("corrupt-claimed-vs-unrelated", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		t.Setenv("LOOM_RUN_ID", "")
		t.Setenv("LOOM_TASK_ID", "")
		newFixture(t, "ask-bg55", "", dir, "true")
		if err := os.MkdirAll(mustTaskDir(t, "junk-corrupt"), 0700); err != nil ||
			os.WriteFile(filepath.Join(mustTaskDir(t, "junk-corrupt"), "meta.json"), []byte("{not json"), 0600) != nil {
			t.Fatal(err)
		}
		if err := AuthorizeConfirmTaskCheck("ask-bg55"); err != nil {
			t.Fatalf("BG55-02: unrelated corrupt record blocked unaffiliated AuthorizeConfirmTaskCheck: %v", err)
		}
		t.Setenv("LOOM_TASK_ID", "junk-corrupt")
		if err := AuthorizeConfirmTaskCheck("ask-bg55"); err == nil || errors.Is(err, ErrCheckNotConfirmable) {
			t.Fatalf("corrupt claimed LOOM_TASK_ID must fail closed, got: %v", err)
		}
		if _, err := ConfirmTaskCheck("ask-bg55", "true", "/bin/false"); err == nil || errors.Is(err, ErrCheckNotConfirmable) {
			t.Fatalf("ConfirmTaskCheck with corrupt claimed LOOM_TASK_ID must fail closed, got: %v", err)
		}
	})

	// 3) Full-autonomy callers (agent, task, task-without-run) are team-scoped;
	// unaffiliated terminal stays unrestricted and preserves 404/409 semantics.
	for _, caller := range []string{"agent", "task", "task-without-run", "terminal"} {
		t.Run("team-"+caller, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			state := os.Getenv("XDG_STATE_HOME")
			t.Setenv("LOOM_RUN_ID", "")
			t.Setenv("LOOM_TASK_ID", "")

			orig := model.Manifest{
				ID: "team-a-orig", WorkspaceID: "ws-a", Created: time.Now().Add(-time.Hour),
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "native-a", Transcript: filepath.Join(dir, "native-a.jsonl"),
			}
			resumed := orig
			resumed.ID, resumed.Resume, resumed.Created = "team-a-resumed", true, time.Now()
			teamB := model.Manifest{
				ID: "team-b", WorkspaceID: "ws-b", Created: time.Now(),
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "native-b", Transcript: filepath.Join(dir, "native-b.jsonl"),
			}
			for _, m := range []model.Manifest{orig, resumed, teamB} {
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
			}
			pid := os.Getpid()
			start := ProcessStart(pid)
			switch caller {
			case "agent":
				if err := store.Write(resumed.ID, "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: time.Now()}); err != nil {
					t.Fatal(err)
				}
			case "task", "task-without-run":
				callerRun := resumed.ID
				if caller == "task-without-run" {
					callerRun = ""
				}
				writeTaskFixture(t, TaskMeta{
					ID: "caller-full", Run: callerRun, Status: TaskRunning, Autonomy: AutonomyFull,
					Workdir: filepath.Join(dir, "caller-wd"), WriteRoot: filepath.Join(dir, "caller-wd"),
					PID: pid, ProcessStart: start, Created: time.Now(),
				}, "caller")
			}
			// Spoof env vars to team-b to prove kernel identity overrides env claims.
			t.Setenv("LOOM_RUN_ID", teamB.ID)
			t.Setenv("LOOM_TASK_ID", "nonexistent-claim")

			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
			t.Setenv("TASK_TEST_EXECUTABLE", binary)
			runner := taskTestScript(t, filepath.Join(dir, "runner"),
				`exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)

			for _, targetRun := range []string{orig.ID, teamB.ID, ""} {
				allowed := caller == "terminal" ||
					(caller == "task-without-run" && targetRun == "") ||
					((caller == "agent" || caller == "task") && targetRun == orig.ID)
				tag := strings.ReplaceAll(firstNonEmpty(targetRun, "standalone"), "-", "")
				wd := filepath.Join(dir, "wd-"+tag)
				if err := os.MkdirAll(wd, 0700); err != nil {
					t.Fatal(err)
				}
				id := "chk-" + tag
				newFixture(t, id, targetRun, wd, "true")

				authErr := AuthorizeConfirmTaskCheck(id)
				confirmed, err := ConfirmTaskCheck(id, "true", runner)
				if !allowed {
					for name, gotErr := range map[string]error{"AuthorizeConfirmTaskCheck": authErr, "ConfirmTaskCheck": err} {
						if gotErr == nil || !strings.Contains(gotErr.Error(), "caller's team") ||
							errors.Is(gotErr, ErrCheckNotConfirmable) || control.ExitCode(gotErr) != control.CodeFailed {
							t.Fatalf("%s(%s) caller=%s: got %v (code=%d), want caller's team failure", name, targetRun, caller, gotErr, control.ExitCode(gotErr))
						}
					}
					if got := mustRead(t, id); got.CheckSpec.ConfirmedAt != nil || got.Check != nil {
						t.Fatalf("foreign ConfirmTaskCheck mutated %s: %+v", id, got)
					}
				} else {
					if authErr != nil {
						t.Fatalf("AuthorizeConfirmTaskCheck(%s) caller=%s: %v", targetRun, caller, authErr)
					}
					if err != nil {
						t.Fatalf("ConfirmTaskCheck(%s) caller=%s: %v", targetRun, caller, err)
					}
					awaitTaskCondition(t, func() bool {
						m := mustRead(t, confirmed.ID)
						return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m)
					})
				}
			}

			if caller == "terminal" {
				if _, err := ConfirmTaskCheck("no-such-task", "true", runner); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("unaffiliated missing task got %v, want os.ErrNotExist", err)
				}
			}
		})
	}
}
