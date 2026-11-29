package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// queuedCheck runs a blocking check "c-busy" in busyDir in the one slot
// (checks:1), once, and starts the runner of check id in dir, which then
// waits; it returns a channel closed when that runner returns.
func queuedCheck(t *testing.T, busyDir, dir, id string) <-chan struct{} {
	t.Helper()
	old := checkQueuePoll
	checkQueuePoll = 20 * time.Millisecond
	t.Cleanup(func() { checkQueuePoll = old })
	if _, err := os.Stat(filepath.Join(busyDir, "busy")); err != nil {
		busy, gate := holdCheck(t, busyDir, "c-busy", "busy")
		startTaskTestCheck(t, busy, gate)
		awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(busyDir, "busy")); return err == nil })
	}
	waiting := checkFixture(t, dir, id, `touch ran-`+id, "")
	done := startTaskTestCheck(t, waiting, nil)
	awaitTaskCondition(t, func() bool { c := mustRead(t, id).Check; return c != nil && c.QueueMessage != "" })
	return done
}

func awaitClosed(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: the waiting runner did not return", what)
	}
}

// BG192-01: a queued check can be cancelled (loomd task check cancel, the
// card's button, and stopping the ended task); its runner returns at once
// without running it, waiters return, and a check already running cannot be
// cancelled this way.
func TestQueuedCheckCanBeCancelled(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"checks":1}}`)
	for _, c := range []struct {
		id     string
		cancel func(id string) error
		why    string
	}{
		{"c-cancel", func(id string) error { _, err := CancelTaskCheck(id, ""); return err }, "已取消"},
		{"c-stop", StopTask, "任务已停止"},
	} {
		done := queuedCheck(t, dir, dir, c.id)
		if err := c.cancel(c.id); err != nil {
			t.Fatalf("%s: %v", c.id, err)
		}
		awaitClosed(t, done, c.id)
		m := mustRead(t, c.id)
		if _, err := os.Stat(filepath.Join(dir, "ran-"+c.id)); err == nil || m.Check.State != CheckStateCancelled || !strings.Contains(m.Check.Error, c.why) {
			t.Fatalf("%s: %+v", c.id, m.Check)
		}
		if v := TaskCheckView(m); v.State != CheckStateCancelled || v.Queue != "" {
			t.Fatalf("%s view: %+v", c.id, v)
		}
		if _, err := WaitTaskResults([]string{c.id}, time.Second); err != nil {
			t.Fatalf("%s: wait after cancel: %v", c.id, err)
		}
	}
	if _, err := CancelTaskCheck("c-busy", ""); !errors.Is(err, ErrCheckNotQueued) {
		t.Fatalf("cancel a running check: %v", err)
	}
}

// BG192-01: a check gives up after tasks.checkWait in the queue.
func TestQueuedCheckGivesUp(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"checks":1,"checkWait":"1h"}}`)
	done := queuedCheck(t, dir, dir, "c-late")
	// First observe the queued condition, then expire its recorded age.
	// The fixture need not beat the queue's timeout to observe that state.
	if _, err := updateTask("c-late", func(m *TaskMeta) bool {
		past := time.Now().UTC().Add(-time.Hour - time.Second)
		m.Check.Queued = &past
		return true
	}); err != nil {
		t.Fatal(err)
	}
	awaitClosed(t, done, "checkWait")
	if c := mustRead(t, "c-late").Check; c.State != CheckStateCancelled || !strings.Contains(c.Error, "排队超过 1h0m0s") {
		t.Fatalf("gave up: %+v", c)
	}
}

// BG192-01: send/--again into a checkout whose check only waits in the
// queue may go ahead: the check of its own family is handed back to be
// cancelled once the continuation is sent (TestContinuationCancelsTheCheckOnlyOnceSent);
// a check that already runs still refuses, and says so.
func TestContinuationCancelsAQueuedCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"checks":1}}`)
	other := t.TempDir()
	queuedCheck(t, other, dir, "c-mine")
	ids, err := checkWorktreeChecksIdle(dir, "c-mine")
	if err != nil || len(ids) != 1 || ids[0] != "c-mine" {
		t.Fatalf("a queued check of the family: %v %v", ids, err)
	}
	if c := mustRead(t, "c-mine").Check; !checkQueued(c) {
		t.Fatalf("checking cancelled it: %+v", c)
	}
	if _, err := checkWorktreeChecksIdle(other, "c-busy"); !errors.Is(err, ErrCheckRunning) || !strings.Contains(err.Error(), "还在运行") {
		t.Fatalf("a running check: %v", err)
	}
	// Under the queue lock the start checks again: a check that got its
	// slot between the first look and the lock refuses.
	if err := supersededChecksQueued([]string{"c-busy"}); !errors.Is(err, ErrCheckRunning) {
		t.Fatalf("a check that started meanwhile: %v", err)
	}
	if _, err := CancelTaskCheck("c-mine", ""); err != nil {
		t.Fatal(err)
	}
}

// BG192-02: a drain that cannot write tasks/.admitted keeps going: the next
// queued task still gets its reason (the gap, from the time kept in memory).
// The time lives only in this process, so no other process may drain: the
// runner is /bin/false, which is also the queue waker DrainQueue starts for
// the held task and the runner that would drain when its task ends. A real
// one reads the unwritable file as "never admitted" and starts the second
// task whenever it gets to run, which is not this test's question.
func TestDrainKeepsGoingWhenTheAdmissionRecordFails(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	loadEnv(t, dir, `{"tasks":{"limit":2,"maxLoad":0.5,"admitGap":"20s"}}`)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	now := time.Now()
	for _, id := range []string{"busy-1", "busy-2"} {
		writeTaskFixture(t, TaskMeta{ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: t.TempDir(), Status: TaskRunning, Created: now, Started: &now, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}, "p")
	}
	var ids []string
	for _, name := range []string{"one", "two"} {
		task, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: name, Workdir: dir, Prompt: name}, "/bin/false")
		if err != nil || task.QueueReason != QueueLimitTotal {
			t.Fatalf("%s: %+v %v", name, task, err)
		}
		ids = append(ids, task.ID)
	}
	path, _ := admittedPath()
	if err := os.MkdirAll(filepath.Join(path, "x"), 0700); err != nil { // rename onto a non-empty directory fails
		t.Fatal(err)
	}
	for _, id := range []string{"busy-1", "busy-2"} {
		if _, err := updateTask(id, func(m *TaskMeta) bool { m.Status, m.Finished = TaskDone, &now; return true }); err != nil {
			t.Fatal(err)
		}
	}
	if err := DrainQueue(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	first, second := mustRead(t, ids[0]), mustRead(t, ids[1])
	if first.Status == TaskQueued || second.Status != TaskQueued || second.QueueReason != QueueGap {
		t.Fatalf("after a failed record: %s/%s %s/%s", first.Status, first.QueueReason, second.Status, second.QueueReason)
	}
}

// BG217-01: a send/--again cancels its own family's queued check only once
// the continuation is really sent; one that fails on the way (here its
// runner cannot start) leaves the check queued. Another task's queued check
// in the same checkout is not this continuation's to cancel: it refuses and
// says how to cancel it.
func TestContinuationCancelsTheCheckOnlyOnceSent(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"checks":1}}`)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	busy := t.TempDir()
	mine := queuedCheck(t, busy, dir, "c-mine")
	if _, err := AgainTask("c-mine", TaskSpec{AutoLimit: -1}, filepath.Join(dir, "no-such-runner")); err == nil {
		t.Fatal("the continuation started without a runner")
	}
	if c := mustRead(t, "c-mine").Check; !checkQueued(c) {
		t.Fatalf("a failed --again cancelled the check: %+v", c)
	}
	next, err := AgainTask("c-mine", TaskSpec{AutoLimit: -1}, testRunner(t, dir))
	if err != nil {
		t.Fatalf("--again: %v", err)
	}
	awaitClosed(t, mine, "sent")
	if c := mustRead(t, "c-mine").Check; c.State != CheckStateCancelled || !strings.Contains(c.Error, "续接") {
		t.Fatalf("after --again: %+v", c)
	}
	if _, err := waitTask(next.ID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	// Another family's queued check in the same checkout.
	theirs := queuedCheck(t, busy, dir, "c-theirs")
	_, err = AgainTask("c-mine", TaskSpec{AutoLimit: -1}, testRunner(t, dir))
	if !errors.Is(err, ErrCheckRunning) || !strings.Contains(err.Error(), "argo task check cancel c-theirs") {
		t.Fatalf("another task's queued check: %v", err)
	}
	if c := mustRead(t, "c-theirs").Check; !checkQueued(c) {
		t.Fatalf("another task's check was cancelled: %+v", c)
	}
	if _, err := CancelTaskCheck("c-theirs", ""); err != nil {
		t.Fatal(err)
	}
	awaitClosed(t, theirs, "theirs")
	// A continuation that queues (the slot is taken) is sent too.
	writeTaskConfig(t, `{"tasks":{"checks":1,"limit":1}}`)
	now := time.Now()
	sleeper := exec.Command("sleep", "30") // the slot's owner, not this process (which would then be capped as that task)
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sleeper.Process.Kill(); sleeper.Wait() })
	pid := sleeper.Process.Pid
	writeTaskFixture(t, TaskMeta{ID: "busy-task", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: t.TempDir(), Status: TaskRunning, Created: now, Started: &now, RunnerPID: pid, RunnerStart: ProcessStart(pid)}, "p")
	again := queuedCheck(t, busy, dir, "c-again")
	queued, err := AgainTask("c-again", TaskSpec{AutoLimit: -1}, testRunner(t, dir))
	if err != nil || queued.Status != TaskQueued {
		t.Fatalf("queued --again: %+v %v", queued, err)
	}
	awaitClosed(t, again, "queued continuation")
	if c := mustRead(t, "c-again").Check; c.State != CheckStateCancelled {
		t.Fatalf("after a queued --again: %+v", c)
	}
	_ = StopTask(queued.ID)
}
