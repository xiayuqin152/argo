package providers

import (
	"context"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

// A scope records origin, not exclusive ownership: it can contain both a
// private detached child and a shared worker whose lifetime belongs elsewhere.
func TestTaskCleanupSharedNormalExitOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	w, _ := evidenceStream(t, "codex")
	writeEvidence(t, w, evidenceText("codex", "result", protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})), evidenceTerminal("codex", false))
	meta := evidenceMeta(t)
	meta.PID, meta.ProcessStart, meta.Scope = 100, "original", taskScopeUnit(meta.ID, "r0")
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	scope := &cleanupScopeFixture{alive: true}
	mockTaskCleanup(t, scope)
	// The old implementation exits promptly but demonstrably kills both kinds
	// of member. All members/signals are data; no user process is involved.
	scope.onSignal = func(syscall.Signal) { scope.alive = false }
	done := make(chan error, 1)
	done <- nil
	process := taskProcessResult{pid: 100, done: done, exitCode: func() int { return 0 }}
	err := waitTaskProcessResult(meta, process, 0, nil)
	if len(scope.signals) != 0 || !scope.alive {
		t.Fatalf("scope membership authorized termination: signals=%v remaining=%v", scope.signals, scope.alive)
	}
	got := evidenceMeta(t)
	if err == nil || !strings.Contains(err.Error(), "still has processes") || got.Status != TaskFailed ||
		got.ErrorCode != "task_cleanup_failed" || got.AutoPending || got.StopSignaled != nil || got.StopKilled != nil {
		t.Fatalf("unreclaimed members must stay visible: task=%+v err=%v", got, err)
	}
}

func TestTaskCleanupManagedSharedServiceOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "cancel"}[stop], func(t *testing.T) {
			w, _ := evidenceStream(t, "codex")
			writeEvidence(t, w, evidenceText("codex", "result", protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})), evidenceTerminal("codex", false))
			meta := evidenceMeta(t)
			meta.PID, meta.ProcessStart, meta.Scope, meta.StopRequested = 100, "original", taskScopeUnit(meta.ID, "r0"), stop
			if err := writeTask(meta); err != nil {
				t.Fatal(err)
			}
			// The independent service manager owns this other unit. Its state
			// is deliberately absent from the task's termination authority.
			shared := &cleanupScopeFixture{alive: true}
			private := &cleanupScopeFixture{alive: stop}
			mockTaskCleanup(t, private)
			openTaskCleanupScope = func(_ context.Context, unit string) (taskCleanupScope, error) {
				if unit != meta.Scope {
					t.Fatalf("observed an unrelated service: %s", unit)
				}
				return private, nil
			}
			done := make(chan error, 1)
			if !stop {
				done <- nil
			}
			groupSignals := 0
			taskCleanupGroupAlive = func(pid int) bool { return pid == meta.PID && private.alive }
			cleanup := mockTaskSignals(t, func(pid int, sig syscall.Signal) error {
				if pid != meta.PID || sig != syscall.SIGTERM && sig != syscall.SIGKILL {
					t.Fatalf("signal outside the private group: %d %v", pid, sig)
				}
				groupSignals++
				private.alive = false
				if sig == syscall.SIGTERM {
					done <- nil
				}
				return nil
			})
			process := taskProcessResult{pid: 100, done: done, cleanup: cleanup, exitCode: func() int { return 0 }}
			if err := waitTaskProcessResult(meta, process, 0, nil); err != nil {
				t.Fatal(err)
			}
			want := TaskDone
			if stop {
				want = TaskCancelled
			}
			if got := evidenceMeta(t); got.Status != want || private.alive || !shared.alive || len(private.signals)+len(shared.signals) != 0 || (groupSignals == 2) != stop {
				t.Fatalf("service/private boundary changed: task=%+v private=%+v shared=%+v groupSignals=%d", got, private, shared, groupSignals)
			}
		})
	}
}
