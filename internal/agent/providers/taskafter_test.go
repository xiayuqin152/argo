package providers

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestValidateTaskAfterRejectsUnknownDuplicateSelfAndCycles(t *testing.T) {
	t.Parallel()
	a := TaskMeta{ID: "a", After: []string{"b"}}
	b := TaskMeta{ID: "b", After: []string{"a"}}
	next := TaskMeta{ID: "next", After: []string{"c"}}
	c := TaskMeta{ID: "c", After: []string{"a"}}
	tasks := []TaskMeta{a, b, c}
	if err := validateTaskAfter(tasks, next); err == nil || !strings.Contains(err.Error(), "成环") {
		t.Fatalf("cycle: %v", err)
	}
	if err := validateTaskAfter([]TaskMeta{a}, TaskMeta{ID: "next", After: []string{"missing"}}); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("unknown: %v", err)
	}
	if err := validateTaskAfter([]TaskMeta{a}, TaskMeta{ID: "next", After: []string{"a", "a"}}); err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("duplicate: %v", err)
	}
	if err := validateTaskAfter([]TaskMeta{a}, TaskMeta{ID: "next", After: []string{"next"}}); err == nil || !strings.Contains(err.Error(), "自己") {
		t.Fatalf("self: %v", err)
	}
	if err := validateTaskAfter([]TaskMeta{a}, TaskMeta{ID: "next", After: []string{"a"}}); err != nil {
		t.Fatalf("valid chain: %v", err)
	}
}

func TestAfterStateRequiresReportedDone(t *testing.T) {
	t.Parallel()
	byID := map[string]TaskMeta{
		"ok":       {ID: "ok", Outcome: OutcomeReportedDone},
		"running":  {ID: "running", Outcome: OutcomeRunning},
		"failed":   {ID: "failed", Outcome: OutcomeFailed},
		"cancel":   {ID: "cancel", Outcome: OutcomeCancelled},
		"blocked":  {ID: "blocked", Outcome: OutcomeBlocked},
		"partial":  {ID: "partial", Outcome: OutcomePartial},
		"unreport": {ID: "unreport", Outcome: OutcomeUnreported},
		"protocol": {ID: "protocol", Outcome: OutcomeProtocolError},
		"old":      {ID: "old", Outcome: OutcomeUnsupported},
	}
	if ready, why := afterState(TaskMeta{After: []string{"ok"}}, byID); !ready || why != "" {
		t.Fatalf("reported_done: %v %s", ready, why)
	}
	if ready, why := afterState(TaskMeta{After: []string{"ok", "running"}}, byID); ready || why != "" {
		t.Fatalf("running should wait: %v %s", ready, why)
	}
	for _, id := range []string{"failed", "cancel", "blocked", "partial", "unreport", "protocol", "old"} {
		ready, why := afterState(TaskMeta{After: []string{id}}, byID)
		if ready || why == "" || !strings.Contains(why, id) {
			t.Fatalf("%s: ready=%v why=%q", id, ready, why)
		}
	}
	if ready, why := afterState(TaskMeta{After: []string{"missing"}}, byID); ready || !strings.Contains(why, "不存在") {
		t.Fatalf("missing: %v %s", ready, why)
	}
}

func TestDrainAfterConvergesAndRechecks(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("lost prerequisite", func(t *testing.T) {
		taskTestEnvironment(t)
		first := TaskMeta{ID: "after-lost", Status: TaskStarting, Created: time.Now().Add(-StartTimeout - time.Second)}
		writeTaskFixture(t, first, "first")
		second := TaskMeta{ID: "after-dependent", Status: TaskQueued, Created: time.Now(), After: []string{first.ID}}
		writeTaskFixture(t, second, "second")
		if _, _, err := drainQueueLocked(context.Background()); err != nil {
			t.Fatal(err)
		}
		first, err := ReadTask(first.ID)
		if err != nil || first.Status != TaskCrashed {
			t.Fatalf("stale prerequisite was not converged: %+v %v", first, err)
		}
		second, err = ReadTask(second.ID)
		if err != nil || second.Outcome != OutcomeBlocked || !strings.Contains(second.BlockedReason, first.ID) || second.RunnerPID != 0 {
			t.Fatalf("dependent did not observe terminal prerequisite: %+v %v", second, err)
		}
	})
	t.Run("live prerequisite", func(t *testing.T) {
		taskTestEnvironment(t)
		first := TaskMeta{ID: "after-live", Status: TaskRunning, RunnerPID: os.Getpid(), Created: time.Now()}
		writeTaskFixture(t, first, "first")
		second := TaskMeta{ID: "after-waiting", Status: TaskQueued, Created: time.Now(), After: []string{first.ID}}
		writeTaskFixture(t, second, "second")
		held, wake, err := drainQueueLocked(context.Background())
		if err != nil || held == nil || held.ID != second.ID || wake.IsZero() || time.Until(wake) <= 0 || time.Until(wake) > taskLoadRecheck {
			t.Fatalf("after hold has no bounded recheck: held=%+v wake=%v err=%v", held, wake, err)
		}
		second, err = ReadTask(second.ID)
		if err != nil || second.QueueReason != QueueAfter {
			t.Fatalf("after reason: %+v %v", second, err)
		}
		if recorded := timeHeldRecorded(); recorded == nil || recorded.ID != second.ID {
			t.Fatalf("failed drain would lose the after waker: %+v", recorded)
		}
	})
}

func TestTaskAfterSuccessChainRunsWithoutManualStart(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	doneReport := strings.ReplaceAll(reportBlock, `"ok":false`, `"ok":true`)
	fakeCLI(t, dir+"/claude", dir+"/rec", jsonLines(t, claudeStream(doneReport, false)...), "", "", 0)
	runner := testRunner(t, dir)
	first := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "first"}, runner))
	if first.Outcome != OutcomeReportedDone {
		t.Fatalf("prerequisite: %+v", first)
	}
	second, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "second", After: []string{first.ID}}, testRunner(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := WaitTaskResults([]string{second.ID}, 10*time.Second)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("dependent wait: %v %+v", err, tasks)
	}
	second = tasks[0]
	if second.Status != TaskDone || second.Outcome != OutcomeReportedDone || len(second.After) != 1 {
		t.Fatalf("dependent task did not start: %+v", second)
	}
}

func TestTaskAfterFailureAndCancellationBlockTheDependent(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// A failing prerequisite.
	fakeCLI(t, dir+"/claude", dir+"/rec", jsonLines(t, claudeStream("boom", true)...), "", "", 1)
	runner := testRunner(t, dir)
	bad := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "bad"}, runner))
	if bad.Status != TaskFailed {
		t.Fatalf("prerequisite: %+v", bad)
	}
	dep, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "dep", After: []string{bad.ID}}, testRunner(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	dep, err = ReadTask(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dep.Status != TaskQueued || dep.Outcome != OutcomeBlocked || !strings.Contains(dep.BlockedReason, bad.ID) {
		t.Fatalf("failure propagation: %+v", dep)
	}
	if dep.Ended() {
		t.Fatal("a dependency-blocked task must stay queued, not end its process")
	}

	// A cancelled prerequisite in its own checkout (the blocked dependent
	// above still reserves its writer root).
	slowDir, depDir := t.TempDir(), t.TempDir()
	fakeCLI(t, dir+"/claude", dir+"/rec2", jsonLines(t, claudeStream("", true)...), "", "sleep 30", 1)
	slow, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: slowDir, Prompt: "slow"}, testRunner(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	dep2, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: depDir, Prompt: "dep2", After: []string{slow.ID}}, testRunner(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	// The detached runner starts the CLI asynchronously. Cancel a running
	// CLI, not a task that is still starting: StartTimeout is the product's
	// own allowance for that phase.
	waitTaskRunning(t, slow.ID)
	// While the prerequisite runs, the dependent counts as continuing.
	if tasks, err := WaitTaskResults([]string{dep2.ID}, 100*time.Millisecond); err != ErrWaitTimeout || len(tasks) != 1 || tasks[0].Status != TaskQueued {
		t.Fatalf("queued wait: %v %+v", err, tasks)
	}
	if err := StopTask(slow.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		m, err := RefreshTask(slow.ID)
		return err == nil && m.Status == TaskCancelled
	})
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	dep2, err = ReadTask(dep2.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dep2.BlockedReason == "" || !strings.Contains(dep2.BlockedReason, "cancelled") {
		t.Fatalf("cancel propagation: %+v", dep2)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	// The task runner signals through files; under a parallel race run the
	// whole suite competes for CPU, so the bound is generous, not a sleep.
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out")
}

// waitTaskRunning waits for the detached runner to publish the running state.
func waitTaskRunning(t *testing.T, id string) {
	t.Helper()
	deadline := time.Now().Add(StartTimeout + 5*time.Second)
	var last TaskMeta
	for {
		m, err := ReadTask(id)
		if err == nil {
			last = m
			if m.Status == TaskRunning && m.PID > 0 {
				return
			}
			if m.Ended() {
				t.Fatalf("task %s ended before it started: %+v", id, m)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s never started: %+v (%v)", id, last, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
