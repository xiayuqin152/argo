package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/procid"
	"loom/internal/testisolate"
)

// FT109-01 / FT115-01 knobs: defaults, configured values, broken values.
func TestLoadTaskLimitsQueueKnobs(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	l, err := LoadTaskLimits()
	if err != nil || l.Checks != 2 || l.AgeAfter != 15*time.Minute || l.AdmitGap != 20*time.Second || l.CheckWait != 30*time.Minute {
		t.Fatalf("defaults: %+v %v", l, err)
	}
	writeTaskConfig(t, `{"tasks":{"checks":4,"ageAfter":"1h","admitGap":"0s","checkWait":"0s"}}`)
	if l, err = LoadTaskLimits(); err != nil || l.Checks != 4 || l.AgeAfter != time.Hour || l.AdmitGap != 0 || l.CheckWait != 0 {
		t.Fatalf("configured: %+v %v", l, err)
	}
	for _, bad := range []string{`{"tasks":{"checks":0}}`, `{"tasks":{"ageAfter":"soon"}}`, `{"tasks":{"admitGap":"-1s"}}`, `{"tasks":{"admitGap":20}}`, `{"tasks":{"checkWait":"never"}}`} {
		writeTaskConfig(t, bad)
		if _, err := LoadTaskLimits(); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// admittedAgo moves the last admission into the past.
func admittedAgo(t *testing.T, d time.Duration) {
	t.Helper()
	path, err := admittedPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(time.Now().Add(-d).UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		t.Fatal(err)
	}
}

// loadEnv turns maxLoad on with a test load file that runners and the
// queue waker read too.
func loadEnv(t *testing.T, dir, config string) string {
	t.Helper()
	writeTaskConfig(t, config)
	load := filepath.Join(dir, "load")
	writeTestLoad(t, load, 1, 48)
	t.Setenv("LOOM_TASK_TEST_LOAD", load)
	old := readTaskLoad
	t.Cleanup(func() { readTaskLoad = old })
	readTaskLoad = func() (TaskLoad, error) { return readTestLoad(load) }
	return load
}

// FT109-01: once the load lets tasks in, the queue starts them high
// priority first (a normal task queued for ageAfter counts as high, older
// first), one per admitGap: the next waits with reason gap until the gap
// has passed, and the waker starts it then without any other command.
func TestQueueStartsByPriorityOneAtATime(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	load := loadEnv(t, dir, `{"tasks":{"maxLoad":0.5,"admitGap":"20s","ageAfter":"15m"}}`)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	runner := testRunner(t, dir)
	writeTestLoad(t, load, 30, 48)
	start := func(name, priority string) TaskMeta {
		t.Helper()
		task, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: name, Workdir: dir, Prompt: name, Priority: priority}, runner)
		if err != nil || task.QueueReason != QueueLoad {
			t.Fatalf("%s: %+v %v", name, task, err)
		}
		return task
	}
	normal, aged, high := start("normal", ""), start("aged", "normal"), start("high", "high")
	if high.Priority != PriorityHigh || aged.Priority != "" {
		t.Fatalf("priorities: %q %q", high.Priority, aged.Priority)
	}
	// aged has waited 16 minutes. Under the queue lock, so no drain round
	// that listed the tasks before the change reads the low load after it.
	if err := withQueueLock(func() error {
		_, err := updateTask(aged.ID, func(m *TaskMeta) bool { m.Created = m.Created.Add(-16 * time.Minute); return true })
		return err
	}); err != nil {
		t.Fatal(err)
	}
	started := func(id string) bool { return mustRead(t, id).Status != TaskQueued }
	order := []TaskMeta{aged, high, normal}
	writeTestLoad(t, load, 1, 48)
	for i, next := range order {
		deadline := time.Now().Add(6 * time.Second)
		for !started(next.ID) {
			if time.Now().After(deadline) {
				for _, o := range order {
					m := mustRead(t, o.ID)
					t.Logf("%s %s %s %s", o.Name, m.Status, m.QueueReason, m.QueueMessage)
				}
				t.Fatalf("%s did not start", next.Name)
			}
			time.Sleep(20 * time.Millisecond)
		}
		for _, later := range order[i+1:] {
			if cur := mustRead(t, later.ID); cur.Status != TaskQueued {
				t.Fatalf("%s started together with %s: %+v", later.Name, next.Name, cur)
			}
		}
		if i+1 < len(order) {
			awaitTaskCondition(t, func() bool { return mustRead(t, order[i+1].ID).QueueReason == QueueGap })
			if msg := mustRead(t, order[i+1].ID).QueueMessage; !strings.Contains(msg, "两次放行至少隔 20s") {
				t.Fatalf("gap message: %q", msg)
			}
			// The waker sees the gap has passed. Under the queue lock, after
			// the drain that started next recorded its admission.
			if err := withQueueLock(func() error { admittedAgo(t, 21*time.Second); return nil }); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, task := range order {
		if _, err := waitTask(task.ID, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	awaitNoWaker(t)
}

// awaitNoWaker waits for the queue waker to exit with the queue, before the
// test's cleanup removes its directory.
func awaitNoWaker(t *testing.T) {
	t.Helper()
	dir, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	awaitTaskCondition(t, func() bool {
		tasks, err := ListTasks()
		if err != nil {
			t.Fatal(err)
		}
		for _, meta := range tasks {
			if meta.RunnerPID != os.Getpid() && taskRunnerAlive(meta) {
				return false // it can still start another waker
			}
		}
		f, ok, err := tryQueueFile(".drain.lock")
		if ok {
			f.Close()
		}
		if err != nil || !ok {
			return false
		}
		// A spawned waker may not have taken the lock yet, or may have
		// released it while finishing its queue round. Join every _drain
		// process in this private store, including an adopted duplicate.
		for _, pid := range procid.Tree(1) {
			if procid.Zombie(pid) {
				continue
			}
			args := procid.Args(pid)
			isDrain := len(args) > 0 && args[len(args)-1] == "_drain" ||
				len(args) > 1 && args[len(args)-2] == "_drain" && args[len(args)-1] == "--once"
			if isDrain && procid.Cwd(pid) == dir {
				return false
			}
		}
		return true
	})
}

func TestAwaitNoWakerWaitsForAStartingProcess(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	tasks, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasks, 0700); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(dir, "ready")
	gate := testisolate.NewGate(t)
	// ensureQueueWaker starts with this cwd/argv before RunQueueWaker can
	// acquire its lock. Keep that process alive with the lock still free.
	cmd := exec.Command("sh", "-c", `: > "$1"; exec `+gate.Command()+` _drain`, "waker", ready)
	cmd.Dir = tasks
	waker := startTaskTestProcess(t, cmd)
	awaitTaskCondition(t, func() bool { _, err := os.Stat(ready); return err == nil })
	checking, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); close(checking); awaitNoWaker(t) }()
	t.Cleanup(func() {
		if err := gate.Close(); err != nil {
			t.Error(err)
		}
		awaitClosed(t, waker.done, "waker cleanup")
		awaitClosed(t, done, "waker waiter cleanup")
	})
	<-checking
	select {
	case <-done:
		t.Error("a free drain lock was mistaken for the waker's exit")
	case <-time.After(100 * time.Millisecond): // negative observation while the process is held
	}
	gate.Release()
	awaitClosed(t, waker.done, "waker exit")
	awaitClosed(t, done, "waker waiter")
}

// Where a task's priority comes from: the flag, else the role; send and
// --again keep the original's, also over a role that changed since.
func TestTaskPrioritySources(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	load := loadEnv(t, dir, `{"tasks":{"maxLoad":0.5}}`)
	writeTestLoad(t, load, 30, 48) // everything queues: no runner needed
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	writeRoles(t, []Role{{Name: "ci", CLI: "dscc", Autonomy: AutonomyReadonly, Priority: PriorityHigh}})
	start := func(spec TaskSpec) (TaskMeta, error) {
		spec.Workdir, spec.Prompt = dir, "x"
		return StartTaskSpec(spec, "/bin/false")
	}
	for _, c := range []struct {
		spec TaskSpec
		want string
	}{
		{TaskSpec{Role: "ci"}, PriorityHigh},
		{TaskSpec{Role: "ci", Priority: "normal"}, ""},
		{TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Priority: "high"}, PriorityHigh},
		{TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly}, ""},
	} {
		if got, err := start(c.spec); err != nil || got.Priority != c.want {
			t.Errorf("%+v: %q %v", c.spec, got.Priority, err)
		}
	}
	if _, err := start(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Priority: "urgent"}); err == nil || !strings.Contains(err.Error(), "--priority") {
		t.Fatalf("bad priority: %v", err)
	}
	if err := ValidateRoles([]Role{{Name: "x", CLI: "dscc", Autonomy: AutonomyFull, Priority: "urgent"}}); err == nil {
		t.Fatal("a role with a bad priority was accepted")
	}
	done := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "hi-done", CLI: "dscc", Engine: "claude", Role: "ci", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: done, Finished: &done, Priority: PriorityHigh, SessionID: "s", HomeSource: "native-default", NativeHome: filepath.Join(dir, ".claude")}, "p")
	writeTaskFixture(t, TaskMeta{ID: "lo-done", CLI: "dscc", Engine: "claude", Role: "ci", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: done, Finished: &done}, "p")
	if next, err := AgainTask("hi-done", TaskSpec{AutoLimit: -1}, "/bin/false"); err != nil || next.Priority != PriorityHigh {
		t.Errorf("again keeps high: %q %v", next.Priority, err)
	}
	if next, err := AgainTask("lo-done", TaskSpec{AutoLimit: -1}, "/bin/false"); err != nil || next.Priority != "" {
		t.Errorf("again keeps normal over the role's high: %q %v", next.Priority, err)
	}
}

// checkFixture is a reported_done task of this process with a check.
func checkFixture(t *testing.T, dir, id, command, priority string) TaskMeta {
	t.Helper()
	done := time.Now()
	writeTaskFixture(t, TaskMeta{
		ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskDone, Created: done, Finished: &done,
		Outcome: OutcomeReportedDone, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()), Priority: priority,
		CheckSpec:    &TaskCheckSpec{Command: command, Source: CheckSourceTask, Timeout: "2s"},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: command, OK: true}}},
	}, "p")
	return mustRead(t, id)
}

// holdCheck takes its slot until the owned gate is released, after touching
// dir/<touch> (if set). Its limit is a minute: checkFixture's 2 s
// can end it on a loaded machine while the test still counts on its slot
// (int45: c-normal ran once c-first timed out).
func holdCheck(t *testing.T, dir, id, touch string) (TaskMeta, *testisolate.Gate) {
	t.Helper()
	gate := testisolate.NewGate(t)
	command := "exec " + gate.Command()
	if touch != "" {
		command = "touch " + touch + "; " + command
	}
	m := checkFixture(t, dir, id, command, "")
	m.CheckSpec.Timeout = "1m"
	if err := writeTask(m); err != nil {
		t.Fatal(err)
	}
	return mustRead(t, id), gate
}

// Every asynchronous check has a cleanup/join before HOME or its queue knobs
// are restored. Closing the gate aborts a running check; queued ones use the
// existing cancellation API. runTaskCheck owns the command's sole Cmd.Wait.
func startTaskTestCheck(t *testing.T, meta TaskMeta, gate *testisolate.Gate) <-chan struct{} {
	t.Helper()
	done := make(chan struct{})
	t.Cleanup(func() {
		if gate != nil {
			if err := gate.Close(); err != nil {
				t.Error(err)
			}
		}
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			// A failure may happen before runTaskCheck claims the record.
			// Keep cancellation live through that transition as well.
			select {
			case <-done:
				return
			default:
			}
			if _, err := CancelTaskCheck(meta.ID, "fixture cleanup"); err != nil && !errors.Is(err, ErrCheckNotQueued) {
				t.Error(err)
			}
			select {
			case <-done:
				return
			case <-deadline.C:
				t.Errorf("check fixture %s did not return", meta.ID)
				return
			case <-tick.C:
			}
		}
	})
	go func() { runTaskCheck(meta); close(done) }()
	return done
}

// FT115-01: an Argo check waits for one of tasks.checks slots, in priority
// order; while it waits it is checking with the reason (card, wait), and its
// time limit starts only once it runs.
func TestCheckWaitsForItsSlot(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"checks":1}}`)
	old := checkQueuePoll
	checkQueuePoll = 20 * time.Millisecond
	t.Cleanup(func() { checkQueuePoll = old })
	first, gate := holdCheck(t, dir, "c-first", "first")
	normal := checkFixture(t, dir, "c-normal", `touch normal`, "")
	high := checkFixture(t, dir, "c-high", `touch high`, PriorityHigh)
	done := make(chan string, 3)
	run := func(m TaskMeta, gate *testisolate.Gate) {
		finished := startTaskTestCheck(t, m, gate)
		go func() { <-finished; done <- m.ID }()
	}
	run(first, gate)
	awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(dir, "first")); return err == nil })
	run(normal, nil)
	awaitTaskCondition(t, func() bool { c := mustRead(t, normal.ID).Check; return c != nil && c.QueueMessage != "" })
	run(high, nil)
	awaitTaskCondition(t, func() bool { c := mustRead(t, high.ID).Check; return c != nil && c.QueueMessage != "" })
	time.Sleep(1500 * time.Millisecond) // longer than the waiters' poll; shorter than the 2 s limit
	for _, id := range []string{normal.ID, high.ID} {
		m := mustRead(t, id)
		if _, err := os.Stat(filepath.Join(dir, strings.TrimPrefix(id, "c-"))); err == nil || m.Check.State != checkRunning || !m.Check.Started.IsZero() {
			t.Fatalf("%s ran without a slot: %+v", id, m.Check)
		}
		if v := TaskCheckView(m); v.State != "checking" || !strings.Contains(v.Queue, "等复核名额（已运行 1/1）") {
			t.Fatalf("%s view: %+v", id, v)
		}
		if _, err := WaitTaskResults([]string{id}, 50*time.Millisecond); err != ErrWaitTimeout {
			t.Fatalf("%s: wait returned while the check waited: %v", id, err)
		}
	}
	if msg := mustRead(t, normal.ID).Check.QueueMessage; !strings.HasPrefix(msg, "前面 1 个 · ") {
		t.Fatalf("the high check is not ahead of the normal one: %q", msg)
	}
	gate.Release()
	var order []string
	for range 3 {
		order = append(order, <-done)
	}
	if strings.Join(order, ",") != "c-first,c-high,c-normal" {
		t.Fatalf("order: %v", order)
	}
	for _, id := range order {
		c := mustRead(t, id).Check
		// The 1.5 s spent waiting is not part of the 2 s limit.
		if c.State != checkPassed || c.Queued == nil || c.Started.Before(*c.Queued) || id != "c-first" && c.Started.Sub(*c.Queued) < time.Second {
			t.Fatalf("%s: %+v", id, c)
		}
	}
}

// FT115-01 with FT109-01: a check and a task are admissions of the same
// gate, so the slot a finishing worker frees and its check do not start
// together: whichever goes first, the other waits admitGap.
func TestCheckAndTaskAdmissionsAreSpaced(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	loadEnv(t, dir, `{"tasks":{"maxLoad":0.5,"admitGap":"20s"}}`)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	old := checkQueuePoll
	checkQueuePoll = 20 * time.Millisecond
	t.Cleanup(func() { checkQueuePoll = old })
	// The check goes first; a new task then waits for the gap.
	runTaskCheck(checkFixture(t, dir, "c-gate", "true", ""))
	if c := mustRead(t, "c-gate").Check; c == nil || c.State != checkPassed {
		t.Fatalf("check: %+v", c)
	}
	task, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: "after-check", Workdir: dir, Prompt: "x"}, "/bin/false")
	if err != nil || task.QueueReason != QueueGap {
		t.Fatalf("a task right after a check: %+v %v", task, err)
	}
	if err := StopTask(task.ID); err != nil {
		t.Fatal(err)
	}
	// A task started directly is an admission too.
	admittedAgo(t, 21*time.Second)
	if first, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: "direct", Workdir: dir, Prompt: "x"}, "/bin/false"); err != nil || first.Status == TaskQueued {
		t.Fatalf("direct start: %+v %v", first, err)
	}
	if next, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: "next", Workdir: t.TempDir(), Prompt: "x"}, "/bin/false"); err != nil || next.QueueReason != QueueGap {
		t.Fatalf("right after a direct start: %+v %v", next, err)
	} else if err := StopTask(next.ID); err != nil {
		t.Fatal(err)
	}
	// A task was just admitted; the next check waits for the gap too.
	admittedAgo(t, 0)
	waiting := checkFixture(t, dir, "c-wait", "true", "")
	finished := startTaskTestCheck(t, waiting, nil)
	awaitTaskCondition(t, func() bool {
		c := mustRead(t, waiting.ID).Check
		return c != nil && strings.Contains(c.QueueMessage, "两次放行至少隔 20s")
	})
	if err := withQueueLock(func() error { admittedAgo(t, 21*time.Second); return nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("the check did not start once the gap passed")
	}
	awaitNoWaker(t)
}

// The slot a finished worker frees goes to the queue while its check runs:
// a queued task never waits behind a long check.
func TestQueuedTaskDoesNotWaitForACheck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	worker, gate := holdCheck(t, dir, "c-long", "")
	worker.Status, worker.Finished, worker.PID, worker.ProcessStart = TaskRunning, nil, os.Getpid(), ProcessStart(os.Getpid())
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	queued, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: "next", Workdir: t.TempDir(), Prompt: "x"}, testRunner(t, dir))
	if err != nil || queued.QueueReason != QueueLimitTotal {
		t.Fatalf("queued behind the worker: %+v %v", queued, err)
	}
	finished := time.Now()
	worker.Status, worker.Finished, worker.PID = TaskDone, &finished, 0
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	done := startTaskTestCheck(t, mustRead(t, worker.ID), gate)
	awaitTaskCondition(t, func() bool { return mustRead(t, queued.ID).Status != TaskQueued })
	if c := mustRead(t, worker.ID).Check; c == nil || c.State != checkRunning || c.Started.IsZero() {
		t.Fatalf("the check is not running: %+v", c)
	}
	gate.Release()
	<-done
	if _, err := waitTask(queued.ID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}
