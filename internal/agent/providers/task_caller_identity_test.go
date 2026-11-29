package providers

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestTaskCallerUsesVerifiedExecution(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	rt := callerFixtureProcess(t, "task", "_run", "verified")
	meta := TaskMeta{ID: "verified", Run: "recorded-team", CLI: "codex", Engine: "codex", Autonomy: AutonomyFull,
		Status: TaskRunning, RunnerPID: rt.PID, RunnerStart: rt.ProcessStart, Workdir: dir, Created: time.Now()}
	writeTaskFixture(t, meta, "")
	claim := meta
	claim.ID, claim.Run, claim.RunnerPID, claim.RunnerStart = "claimed", "foreign-team", 0, ""
	writeTaskFixture(t, claim, "")
	t.Setenv("LOOM_TASK_ID", claim.ID)
	owner, err := TaskCallerOf(rt.PID)
	if err != nil || owner == nil || owner.ID != meta.ID || owner.Run != meta.Run {
		t.Fatalf("claim overrode the recorded runner: %+v %v", owner, err)
	}
	if owner, err := TaskCallerOf(os.Getpid()); err != nil || owner != nil {
		t.Fatalf("environment alone established identity: %+v %v", owner, err)
	}
	// Reparented children stay bound after task failure/exit through their
	// cgroup. No live PID or environment is needed for this evidence.
	meta.Status, meta.RunnerPID, meta.RunnerStart = TaskFailed, 0, ""
	writeTaskFixture(t, meta, "")
	standInCgroups(t, map[int]string{rt.PID: cgroupV2(taskScopeUnit(meta.ID, "r0"))})
	t.Setenv("LOOM_TASK_ID", "")
	owner, err = TaskCallerOf(rt.PID)
	if err != nil || owner == nil || owner.ID != meta.ID || owner.Run != meta.Run {
		t.Fatalf("ended task's scoped child lost identity: %+v %v", owner, err)
	}
}

func TestTaskCallerRefusesAmbiguousExecution(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, id := range []string{"first", "second"} {
		writeTaskFixture(t, TaskMeta{ID: id, Run: "same-team", CLI: "codex", Engine: "codex", Autonomy: AutonomyFull,
			Status: TaskRunning, PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Workdir: dir, Created: time.Now()}, "")
	}
	if owner, err := TaskCallerOf(os.Getpid()); err == nil || owner != nil || !strings.Contains(err.Error(), "ambiguous task caller") {
		t.Fatalf("ambiguous execution was guessed: %+v %v", owner, err)
	}
}
