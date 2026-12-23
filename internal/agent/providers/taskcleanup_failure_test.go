package providers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"loom/internal/statefile"
)

// The launched worker, its exit and every signal here are mock data. Only the
// private task store is real, so the waiter's first lock/read can actually fail.
func TestTaskCleanupInitialFailureOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	for _, tc := range []struct {
		name                    string
		lock, waiting, pipeHeld bool
		cleanupFailure          string
		unscoped                bool
		keepUnreadable          bool
		identityFailure         string
	}{
		{name: "read after exit"},
		{name: "read before Wait", waiting: true},
		{name: "lock after exit", lock: true},
		{name: "lock before Wait", lock: true, waiting: true},
		{name: "scope read failure", cleanupFailure: "read"},
		{name: "inherited pipe after worker exit", waiting: true, pipeHeld: true},
		{name: "scope unavailable", cleanupFailure: "open"},
		{name: "unscoped before Wait", unscoped: true, waiting: true},
		{name: "store remains unreadable", keepUnreadable: true},
		{name: "read failure without anchor after PID reuse", waiting: true, identityFailure: "reused"},
		{name: "read failure without anchor and unreadable PID", waiting: true, identityFailure: "unreadable"},
		{name: "read failure without anchor after PGID change", waiting: true, identityFailure: "group"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskTestEnvironment(t)
			// An inherited claim cannot supply or replace the launched scope.
			t.Setenv("LOOM_TASK_ID", "another-task")
			launched := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100,
				ProcessStart: "fixture-start", Scope: taskScopeUnit("evidence", "r0"), StopRequested: true}
			if tc.unscoped {
				launched.Scope, launched.ScopeError = "", "fixture manager unavailable at launch"
			}
			dir := writeTaskFixture(t, launched, "offline first-read failure")
			metaFile := filepath.Join(dir, "meta.json")
			original, err := os.ReadFile(metaFile)
			if err != nil {
				t.Fatal(err)
			}
			lockFile := filepath.Join(dir, "lock")
			if tc.lock {
				if err := os.Mkdir(lockFile, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(metaFile, []byte("{fixture-read-failure"), 0600); err != nil {
				t.Fatal(err)
			}
			restore := func() {
				if tc.keepUnreadable {
					return
				}
				if tc.lock {
					if err := os.Remove(lockFile); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(metaFile, original, 0600); err != nil {
					t.Fatal(err)
				}
			}
			scope := &cleanupScopeFixture{alive: true}
			mockTaskCleanup(t, scope)
			taskCleanupGroupAlive = func(int) bool { return tc.waiting && !tc.pipeHeld }
			cleanupErr := errors.New("fixture scope cleanup failure")
			if tc.cleanupFailure == "read" {
				scope.readErr = cleanupErr
			}
			open := openTaskCleanupScope
			openTaskCleanupScope = func(ctx context.Context, unit string) (taskCleanupScope, error) {
				if tc.unscoped {
					t.Fatal("environment claim supplied an unrecorded scope")
				}
				s, err := open(ctx, unit) // verifies the exact launched execution/attempt
				restore()
				if tc.cleanupFailure == "open" {
					return nil, cleanupErr
				}
				return s, err
			}
			workerErr := errors.New("fixture worker exit")
			done := make(chan error, 1)
			if tc.pipeHeld {
				taskCleanupGroupAlive = func(int) bool {
					done <- workerErr // inherited pipe drains during the failed-read cleanup
					return false
				}
			}
			if tc.identityFailure != "" {
				taskCleanupGroupAlive = func(int) bool {
					done <- workerErr // the original worker finishes independently
					return true       // an unrelated or unidentified group remains
				}
			}

			groupKills := 0
			cleanup := &taskCleanup{}
			if tc.waiting && !tc.pipeHeld && tc.identityFailure == "" {
				cleanup = mockTaskSignals(t, func(pid int, sig syscall.Signal) error {
					if pid != launched.PID || sig != syscall.SIGKILL {
						t.Fatalf("wrong direct-child group: %d %v", pid, sig)
					}
					groupKills++
					if tc.unscoped {
						restore()
					}
					done <- workerErr
					return nil
				})
			} else if !tc.waiting {
				done <- workerErr
			}
			process := taskProcessResult{pid: launched.PID, done: done, cleanup: cleanup,
				exitCode: func() int { t.Fatal("failed wait published an exit receipt"); return 0 }}
			err = waitTaskProcessResult(launched, process, taskStopGrace, nil)
			if !errors.Is(err, workerErr) || len(done) != 0 {
				t.Fatalf("lost worker Wait/error: err=%v pending=%d", err, len(done))
			}
			if tc.lock {
				var locked *os.PathError
				if !errors.As(err, &locked) || locked.Path != lockFile || !errors.Is(err, syscall.EISDIR) {
					t.Fatalf("lost initial lock error: %v", err)
				}
			} else {
				var unreadable *statefile.UnreadableError
				if !errors.As(err, &unreadable) || unreadable.Path != metaFile {
					t.Fatalf("lost initial metadata error: %v", err)
				}
			}
			if errors.Is(err, cleanupErr) != (tc.cleanupFailure != "") {
				t.Fatalf("lost scope cleanup error: %v", err)
			}
			if (groupKills == 1) != (tc.waiting && !tc.pipeHeld && tc.identityFailure == "") || groupKills > 1 {
				t.Fatalf("direct-child group signals = %d", groupKills)
			}
			if tc.identityFailure != "" && !errors.Is(err, errTaskGroupUnverified) {
				t.Fatalf("lost unverified identity error: %v", err)
			}
			if len(scope.signals) != 0 || !scope.alive {
				t.Fatalf("initial read/lock failure widened cleanup: alive=%v signals=%v", scope.alive, scope.signals)
			}
			if tc.keepUnreadable {
				if _, readErr := ReadTask(launched.ID); readErr == nil {
					t.Fatal("unreadable store unexpectedly produced a receipt")
				}
				return
			}
			got := evidenceMeta(t)
			if got.Status != TaskFailed || got.ErrorCode != "task_cleanup_failed" || got.Error != err.Error() || got.Finished == nil {
				t.Fatalf("cleanup failure receipt = %+v, err=%v", got, err)
			}
			if err := StopTask(launched.ID); err != nil {
				t.Fatal(err)
			}
			after := evidenceMeta(t)
			if after.Error != got.Error || !after.Finished.Equal(*got.Finished) || len(scope.signals) != 0 {
				t.Fatal("stop reentry changed failure receipt or signalled again")
			}
		})
	}
}

func TestTaskCleanupLaunchIdentityOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	for _, tc := range []struct {
		name   string
		change func(*TaskMeta)
	}{
		{"execution", func(m *TaskMeta) { m.ID, m.Scope = "other", taskScopeUnit("other", "r0") }},
		{"PID", func(m *TaskMeta) { m.PID = 200 }},
		{"start", func(m *TaskMeta) { m.ProcessStart = "replacement" }},
		{"attempt", func(m *TaskMeta) { m.Attempts, m.Scope = 1, taskScopeUnit(m.ID, "r1") }},
		{"scope", func(m *TaskMeta) { m.Scope = "loom-task-evidence-r0.scope" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskTestEnvironment(t)
			launched := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100,
				ProcessStart: "fixture-start", Scope: taskScopeUnit("evidence", "r0"), StopRequested: true}
			dir := writeTaskFixture(t, launched, "offline identity replacement")
			replacement := launched
			tc.change(&replacement)
			data, err := json.Marshal(taskFile{Version: taskKind.Current, TaskMeta: replacement})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "meta.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			scope := &cleanupScopeFixture{alive: true}
			mockTaskCleanup(t, scope)
			open := openTaskCleanupScope
			openTaskCleanupScope = func(ctx context.Context, unit string) (taskCleanupScope, error) {
				if unit != launched.Scope {
					t.Fatalf("metadata replaced launched scope: %s", unit)
				}
				if err := writeTask(launched); err != nil {
					t.Fatal(err)
				}
				return open(ctx, unit)
			}
			done := make(chan error, 1)
			done <- nil
			process := taskProcessResult{pid: launched.PID, done: done,
				exitCode: func() int { t.Fatal("replaced worker produced an exit receipt"); return 0 }}
			err = waitTaskProcessResult(launched, process, taskStopGrace, nil)
			changed := err != nil && strings.Contains(err.Error(), "changed")
			if replacement.ID != launched.ID {
				// ReadTask rejects the wrong execution before the waiter can
				// compare the remaining launch identity fields.
				changed = errors.Is(err, errTaskIDMismatch)
			}
			if !changed || !scope.alive || len(scope.signals) != 0 {
				t.Fatalf("identity change escaped the launched target: err=%v alive=%v signals=%v", err, scope.alive, scope.signals)
			}
		})
	}
}
