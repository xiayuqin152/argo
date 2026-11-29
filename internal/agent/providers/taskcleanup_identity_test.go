package providers

import (
	"errors"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Only private task metadata is real. All worker identities, groups, scope
// membership and signals are data; no worker or systemctl is started.
func TestReviewReusedCancelGroupOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, pipeHeld := range []bool{false, true} {
		t.Run(map[bool]string{false: "wait_complete", true: "inherited_pipe"}[pipeHeld], func(t *testing.T) {
			taskTestEnvironment(t)
			meta := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100,
				ProcessStart: "original", Scope: taskScopeUnit("evidence", "r0"), StopRequested: true}
			writeTaskFixture(t, meta, "reaped worker; number reused by an unrelated group")
			scope := &cleanupScopeFixture{}
			mockTaskCleanup(t, scope)
			done := make(chan error, 1)
			if !pipeHeld {
				done <- nil
			}
			var signals []syscall.Signal
			probes := 0
			taskCleanupGroupAlive = func(pid int) bool {
				if pid != 100 {
					t.Fatalf("unexpected PGID %d", pid)
				}
				probes++
				if pipeHeld && probes == 1 {
					done <- nil // model inherited pipe finishing after the first poll
				}
				return true // this number now belongs to the replacement group
			}
			mockTaskSignals(t, func(_ int, sig syscall.Signal) error {
				signals = append(signals, sig)
				return nil
			})
			process := taskProcessResult{pid: 100, done: done,
				exitCode: func() int { return 0 }}
			err := waitTaskProcessResult(meta, process, 0, nil)
			t.Logf("reaped=true replacement_start=replacement anchor_present=false signals=%v wait_error=%v", signals, err)
			if !errors.Is(err, errTaskGroupUnverified) || len(done) != 0 {
				t.Fatalf("ownership failure/Wait was not accounted for: err=%v pending=%d", err, len(done))
			}
			got := evidenceMeta(t)
			if got.Status != TaskFailed || got.ErrorCode != "task_cleanup_failed" || got.StopSignaled != nil || got.StopKilled != nil {
				t.Fatalf("unverified cancellation reported success: %+v", got)
			}
			if len(signals) != 0 {
				t.Errorf("REVIEW_F1: cancellation signalled a reused PGID after the original worker was reaped: %v", signals)
			}
		})
	}
}

func TestReviewExplicitCancelControlOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100,
		ProcessStart: "original", Scope: taskScopeUnit("evidence", "r0"), StopRequested: true}
	writeTaskFixture(t, meta, "current owned worker cancellation control")
	scope := &cleanupScopeFixture{alive: true}
	mockTaskCleanup(t, scope)
	done := make(chan error, 1)
	var signals []syscall.Signal
	taskCleanupGroupAlive = func(pid int) bool { return pid == 100 && scope.alive }
	cleanup := mockTaskSignals(t, func(pid int, sig syscall.Signal) error {
		if pid != 100 {
			t.Fatalf("cancel widened to %d", pid)
		}
		signals = append(signals, sig)
		if sig == syscall.SIGKILL {
			scope.alive = false
			done <- nil
		}
		return nil
	})
	process := taskProcessResult{pid: 100, done: done, cleanup: cleanup,
		exitCode: func() int { return 0 }}
	if err := waitTaskProcessResult(meta, process, 0, nil); err != nil {
		t.Fatal(err)
	}
	got := evidenceMeta(t)
	if got.Status != TaskCancelled || !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) || len(scope.signals) != 0 || len(done) != 0 {
		t.Fatalf("explicit cancel changed: status=%s signals=%v scope_signals=%v", got.Status, signals, scope.signals)
	}
	t.Log("owned current PGID received TERM then KILL; direct-child wait reaped; no whole-scope signal")
}

func TestTaskCleanupPendingWaitOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100, ProcessStart: "original", StopRequested: true}
	writeTaskFixture(t, meta, "unknown identity; direct-child Wait remains pending")
	mockTaskCleanup(t, nil)
	taskCleanupGroupAlive = func(int) bool { return true }
	oldLimit := taskCleanupWaitLimit
	taskCleanupWaitLimit = time.Millisecond
	t.Cleanup(func() { taskCleanupWaitLimit = oldLimit })
	done := make(chan error, 1)
	process := taskProcessResult{pid: 100, done: done, exitCode: func() int { t.Fatal("unreaped worker reported an exit"); return 0 }}
	start := time.Now()
	err := waitTaskProcessResult(meta, process, 0, nil)
	if !errors.Is(err, errTaskGroupUnverified) || !strings.Contains(err.Error(), "Wait still pending") || time.Since(start) > time.Second {
		t.Fatalf("unverified worker wait was not bounded/reported: %v", err)
	}
	got := evidenceMeta(t)
	if got.Status != TaskFailed || got.ErrorCode != "task_cleanup_failed" || got.ExitCode != nil || got.StopKilled != nil {
		t.Fatalf("pending Wait produced a recovery receipt: %+v", got)
	}
}
