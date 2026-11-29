package providers

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// BG34-01: a background task keeps this machine busy while it can still do
// work here; a stale record of a runner that is gone does not.
func TestTaskBusy(t *testing.T) {
	now := time.Now()
	self, selfStart := os.Getpid(), ProcessStart(os.Getpid())
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	checking := &TaskCheck{State: checkRunning, Started: now}
	for _, c := range []struct {
		name string
		task TaskMeta
		want bool
	}{
		{"queued for a slot", TaskMeta{Status: TaskQueued, QueueReason: QueueLoad}, true},
		{"queued but blocked by a failed dependency", TaskMeta{Status: TaskQueued, Outcome: OutcomeBlocked}, false},
		{"starting", TaskMeta{Status: TaskStarting, Created: now.Add(-time.Second)}, true},
		{"starting past StartTimeout without a runner", TaskMeta{Status: TaskStarting, Created: now.Add(-StartTimeout - time.Second)}, false},
		{"running", TaskMeta{Status: TaskRunning, RunnerPID: self, RunnerStart: selfStart}, true},
		{"running, runner gone", TaskMeta{Status: TaskRunning, RunnerPID: dead}, false},
		{"running, no runner recorded", TaskMeta{Status: TaskRunning}, false},
		{"done, race check still running", TaskMeta{Status: TaskDone, Check: checking, RunnerPID: self, RunnerStart: selfStart}, true},
		{"done, Argo check queued for a slot", TaskMeta{Status: TaskDone, Check: &TaskCheck{State: checkRunning}, RunnerPID: self, RunnerStart: selfStart}, true},
		{"done, race check runner gone", TaskMeta{Status: TaskDone, Check: checking, RunnerPID: dead}, false},
		{"done", TaskMeta{Status: TaskDone, Check: &TaskCheck{State: "passed"}, RunnerPID: self, RunnerStart: selfStart}, false},
		{"failed", TaskMeta{Status: TaskFailed}, false},
	} {
		if c.task.Outcome == "" {
			c.task.Outcome = taskOutcome(c.task)
		}
		if got := c.task.Busy(now); got != c.want {
			t.Errorf("%s: Busy = %v, want %v", c.name, got, c.want)
		}
	}
}
