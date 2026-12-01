package providers

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// All process IDs, groups, scope members and exits below are data. These tests
// never launch a worker, ask a real user manager, or send an OS signal.
type cleanupScopeFixture struct {
	alive    bool
	signals  []syscall.Signal
	onSignal func(syscall.Signal)
	readErr  error
	killErr  error
}

func (s *cleanupScopeFixture) Populated() (bool, error) { return s.alive, s.readErr }
func (s *cleanupScopeFixture) Signal(_ context.Context, sig syscall.Signal) error {
	s.signals = append(s.signals, sig)
	if s.onSignal != nil {
		s.onSignal(sig)
	}
	return s.killErr
}

func mockTaskCleanup(t *testing.T, scope *cleanupScopeFixture) {
	t.Helper()
	oldOpen, oldAlive := openTaskCleanupScope, taskCleanupGroupAlive
	t.Cleanup(func() {
		openTaskCleanupScope, taskCleanupGroupAlive = oldOpen, oldAlive
	})
	openTaskCleanupScope = func(_ context.Context, unit string) (taskCleanupScope, error) {
		if unit != taskScopeUnit("evidence", "r0") && unit != "loom-task-evidence-r0.scope" {
			t.Fatalf("opened another scope: %s", unit)
		}
		if scope == nil {
			return nil, nil
		}
		return scope, nil
	}
	taskCleanupGroupAlive = func(int) bool { t.Fatal("unexpected PGID probe"); return false }
}

type cleanupGroupFixture struct {
	signal   func(int, syscall.Signal) error
	closed   bool
	empty    bool
	emptyErr error
}

func (g *cleanupGroupFixture) Signal(meta TaskMeta, sig syscall.Signal) error {
	if g.closed {
		return errTaskGroupUnverified
	}
	return g.signal(meta.PID, sig)
}
func (g *cleanupGroupFixture) Close() error         { g.closed = true; return nil }
func (g *cleanupGroupFixture) Empty() (bool, error) { return g.empty, g.emptyErr }

func mockTaskSignals(t *testing.T, signal func(int, syscall.Signal) error) *taskCleanup {
	t.Helper()
	return &taskCleanup{group: &cleanupGroupFixture{signal: signal}}
}

func TestTaskCleanupEarlyReleaseOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, residue := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "group_present_after_release"}[residue], func(t *testing.T) {
			taskTestEnvironment(t)
			meta := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100, ProcessStart: "original", StopRequested: true}
			writeTaskFixture(t, meta, "Wait completed; release an otherwise empty anchored group")
			mockTaskCleanup(t, nil)
			var signals []syscall.Signal
			cleanup := mockTaskSignals(t, func(_ int, sig syscall.Signal) error {
				signals = append(signals, sig)
				return nil
			})
			group := cleanup.group.(*cleanupGroupFixture)
			group.empty = true
			taskCleanupGroupAlive = func(int) bool {
				if !group.closed {
					t.Fatal("absence checked before releasing the anchor")
				}
				return residue // a join or reuse after Empty must not authorize KILL
			}
			done := make(chan error, 1)
			done <- nil
			process := taskProcessResult{pid: meta.PID, done: done, cleanup: cleanup, exitCode: func() int { return 0 }}
			err := waitTaskProcessResult(meta, process, taskStopGrace, nil)
			if residue && !errors.Is(err, errTaskGroupUnverified) || !residue && err != nil {
				t.Fatalf("early completion err=%v, residue=%v", err, residue)
			}
			got := evidenceMeta(t)
			want := TaskCancelled
			if residue {
				want = TaskFailed
				if got.ErrorCode != "task_cleanup_failed" {
					t.Fatalf("residue lost its failure receipt: %+v", got)
				}
			}
			if got.Status != want || got.StopSignaled == nil || got.StopKilled != nil || !group.closed || len(done) != 0 || !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM}) {
				t.Fatalf("early completion status=%s term=%v kill=%v closed=%v signals=%v", got.Status, got.StopSignaled, got.StopKilled, group.closed, signals)
			}
		})
	}
}

func TestTaskCleanupScopeSelectionOffline(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope selection")
	}
	for _, scope := range []string{
		"argo-task-other-r0.scope", "argo-task-evidence-r1.scope", "argo-task-evidence-check.scope",
		"argo-task-evidence-mutation.scope", "argo-runner-evidence-1.scope", "argo-term-evidence.scope",
		"argo-task-*.scope", "../argo-task-evidence-r0.scope",
	} {
		t.Run(scope, func(t *testing.T) {
			mockTaskCleanup(t, nil)
			openTaskCleanupScope = func(context.Context, string) (taskCleanupScope, error) {
				t.Fatal("unowned scope opened")
				return nil, nil
			}
			meta := TaskMeta{ID: "evidence", Scope: scope, StopRequested: true}
			if err := (&taskCleanup{}).checkScopeEmpty(context.Background(), meta); err == nil {
				t.Fatal("accepted unowned scope")
			}
		})
	}
	for _, unit := range []string{taskScopeUnit("evidence", "r0"), "loom-task-evidence-r0.scope"} {
		t.Run(unit, func(t *testing.T) {
			scope := &cleanupScopeFixture{alive: true}
			mockTaskCleanup(t, scope)
			meta := TaskMeta{ID: "evidence", PID: 100, ProcessStart: "original", Scope: unit}
			c := &taskCleanup{}
			if err := c.checkScopeEmpty(context.Background(), meta); err == nil || !strings.Contains(err.Error(), "still has processes") {
				t.Fatalf("populated scope passed: %v", err)
			}
			scope.alive = false
			if err := c.checkScopeEmpty(context.Background(), meta); err != nil {
				t.Fatal(err)
			}
			if len(scope.signals) != 0 {
				t.Fatal("observation signalled a scope")
			}
		})
	}
}

func TestTaskCleanupDeadlineOffline(t *testing.T) {
	// Explicit cancellation reaches the original group only. Detached members
	// remain observable even after the group receives its TERM/KILL sequence.
	scope := &cleanupScopeFixture{alive: true}
	mockTaskCleanup(t, scope)
	meta := TaskMeta{ID: "evidence", PID: 100, ProcessStart: "original", Scope: taskScopeUnit("evidence", "r0"), StopRequested: true}
	var signals []syscall.Signal
	groupAlive := true
	taskCleanupGroupAlive = func(pid int) bool { return pid == 100 && groupAlive }
	cleanup := mockTaskSignals(t, func(pid int, sig syscall.Signal) error {
		if pid != 100 {
			t.Fatalf("wrong PGID: %d", pid)
		}
		signals = append(signals, sig)
		if sig == syscall.SIGKILL {
			groupAlive = false
		}
		return nil
	})
	start := time.Unix(1000, 0)
	step := func(c *taskCleanup, at time.Time, wantDone bool) {
		t.Helper()
		done, err := c.advance(&meta, func() time.Time { return at }, taskStopGrace)
		if done != wantDone || err != nil {
			t.Fatalf("at %v: done=%v err=%v", at.Sub(start), done, err)
		}
	}
	step(cleanup, start, false)
	if meta.StopSignaled == nil || !meta.StopSignaled.Equal(start) {
		t.Fatal("first TERM deadline not recorded")
	}
	resumed := cleanup // reentry by the same owner retains its existing pin
	step(resumed, start.Add(taskStopGrace-time.Nanosecond), false)
	if !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatal("reentry restarted TERM or killed before the deadline")
	}
	step(resumed, start.Add(taskStopGrace), true)
	step(resumed, start.Add(2*taskStopGrace), true)
	if !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) || !meta.StopKilled.Equal(start.Add(taskStopGrace)) {
		t.Fatalf("deadline signals = %v", signals)
	}
	if runtime.GOOS == "linux" {
		if err := resumed.checkScopeEmpty(context.Background(), meta); err == nil {
			t.Fatal("group cancellation incorrectly claimed detached cleanup")
		}
	}
	if !scope.alive || len(scope.signals) != 0 {
		t.Fatal("cancellation widened to detached members")
	}
}

func TestTaskCleanupSignalClockOffline(t *testing.T) {
	mockTaskCleanup(t, nil)
	meta := TaskMeta{ID: "evidence", PID: 100, ProcessStart: "original", StopRequested: true}
	clock := time.Unix(1000, 0)
	now := func() time.Time { return clock }
	var signals []syscall.Signal
	groupAlive := true
	taskCleanupGroupAlive = func(int) bool { return groupAlive }
	cleanup := mockTaskSignals(t, func(_ int, sig syscall.Signal) error {
		clock = clock.Add(2 * time.Second)
		signals = append(signals, sig)
		if sig == syscall.SIGKILL {
			groupAlive = false
		}
		return nil
	})
	step := func(wantDone bool) {
		t.Helper()
		done, err := cleanup.advance(&meta, now, taskStopGrace)
		if done != wantDone || err != nil {
			t.Fatalf("group cancellation: done=%v err=%v", done, err)
		}
	}
	step(false)
	if !meta.StopSignaled.Equal(clock) {
		t.Fatal("TERM command time shortened the grace period")
	}
	clock = meta.StopSignaled.Add(taskStopGrace - time.Nanosecond)
	step(false)
	if len(signals) != 1 {
		t.Fatal("KILL preceded the full TERM grace")
	}
	clock = clock.Add(time.Minute)
	step(true)
	if meta.StopKilled == nil || !meta.StopKilled.Equal(clock) {
		t.Fatal("KILL time was not recorded after the signal")
	}
	step(true)
	if !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
		t.Fatalf("observer reentry repeated signals: %v", signals)
	}
}

func TestTaskCleanupUnscopedOffline(t *testing.T) {
	mockTaskCleanup(t, nil)
	openTaskCleanupScope = func(context.Context, string) (taskCleanupScope, error) {
		t.Fatal("unscoped task contacted manager")
		return nil, nil
	}
	var signals []syscall.Signal
	groupAlive := true
	taskCleanupGroupAlive = func(pid int) bool { return pid == 100 && groupAlive }
	cleanup := mockTaskSignals(t, func(pid int, sig syscall.Signal) error {
		if pid != 100 {
			t.Fatalf("wrong PGID: %d", pid)
		}
		signals = append(signals, sig)
		if sig == syscall.SIGKILL {
			groupAlive = false
		}
		return nil
	})
	meta := TaskMeta{ID: "evidence", PID: 100, ProcessStart: "original", ScopeError: "systemd unavailable", StopRequested: true}
	start := time.Unix(1000, 0)
	c := cleanup
	if done, err := c.advance(&meta, func() time.Time { return start }, taskStopGrace); done || err != nil {
		t.Fatalf("TERM = %v, %v", done, err)
	}
	if done, err := c.advance(&meta, func() time.Time { return start.Add(taskStopGrace - time.Nanosecond) }, taskStopGrace); done || err != nil || len(signals) != 1 {
		t.Fatalf("early KILL: %v, %v, %v", done, err, signals)
	}
	if done, err := c.advance(&meta, func() time.Time { return start.Add(taskStopGrace) }, taskStopGrace); !done || err != nil || !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
		t.Fatalf("legacy KILL = %v, %v, %v", done, err, signals)
	}
	// A normal exit never signals; a stop without live identity reports that
	// cleanup is incomplete even when the metadata still names a group.
	groupAlive = true
	for _, stop := range []bool{false, true} {
		meta.StopRequested, meta.StopSignaled, meta.StopKilled = stop, nil, nil
		if done, err := (&taskCleanup{}).advance(&meta, func() time.Time { return start }, taskStopGrace); done == stop || errors.Is(err, errTaskGroupUnverified) != stop || len(signals) != 2 {
			t.Fatalf("unowned group was used or reported clean: %v, %v", done, err)
		}
	}
}

func TestTaskCleanupReceiptsOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	for _, tc := range []struct {
		name                                string
		stop, populated, failOpen, failRead bool
	}{
		{name: "cancel", stop: true},
		{name: "normal exit"},
		{name: "cancel with detached members", stop: true, populated: true},
		{name: "normal exit with detached members", populated: true},
		{name: "manager unavailable", stop: true, failOpen: true},
		{name: "membership unreadable", failRead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := evidenceStream(t, "codex")
			writeEvidence(t, w, evidenceText("codex", "result", protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})), evidenceTerminal("codex", false))
			meta := evidenceMeta(t)
			meta.PID, meta.Scope, meta.StopRequested = 100, taskScopeUnit(meta.ID, "r0"), tc.stop
			if err := writeTask(meta); err != nil {
				t.Fatal(err)
			}
			scope := &cleanupScopeFixture{alive: tc.populated}
			mockTaskCleanup(t, scope)
			taskCleanupGroupAlive = func(int) bool { return false } // Wait already reaped the worker
			if tc.failOpen {
				openTaskCleanupScope = func(context.Context, string) (taskCleanupScope, error) { return nil, errors.New("manager unavailable") }
			}
			if tc.failRead {
				scope.readErr = errors.New("membership unreadable")
			}
			done := make(chan error, 1)
			done <- nil
			process := taskProcessResult{pid: 100, done: done, exitCode: func() int { return 0 }}
			err := waitTaskProcessResult(meta, process, taskStopGrace, nil)
			failed := tc.populated || tc.failOpen || tc.failRead
			if (err != nil) != failed {
				t.Fatalf("wait error = %v", err)
			}
			got := evidenceMeta(t)
			wantStatus := TaskDone
			if tc.stop {
				wantStatus = TaskCancelled
			}
			if failed {
				wantStatus = TaskFailed
			}
			if got.Status != wantStatus || got.Finished == nil || len(scope.signals) != 0 || scope.alive != tc.populated {
				t.Fatalf("receipt = %+v, signals=%v", got, scope.signals)
			}
			if failed {
				if got.ErrorCode != "task_cleanup_failed" || got.AutoPending || got.StopSignaled != nil || got.StopKilled != nil {
					t.Fatal("cleanup failure hidden by cancellation/continuation")
				}
				return
			}
			if got.ExitCode == nil || *got.ExitCode != 0 || got.Error != "" || !tc.stop && (got.Outcome != OutcomeReportedDone || got.Report == nil) {
				t.Fatalf("completion lost worker exit/report: %+v", got)
			}
			done <- nil
			if err := waitTaskProcessResult(meta, process, taskStopGrace, nil); err != nil || len(scope.signals) != 0 {
				t.Fatalf("reentry = %v, signals=%v", err, scope.signals)
			}
			if next := evidenceMeta(t); !next.Finished.Equal(*got.Finished) {
				t.Fatal("reentry rewrote the receipt")
			}
		})
	}
}

func TestTaskCleanupOrphanOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	for _, stop := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost runner", true: "cancelled"}[stop], func(t *testing.T) {
			taskTestEnvironment(t)
			meta := TaskMeta{ID: "evidence", Status: TaskRunning, Scope: taskScopeUnit("evidence", "r0"), StopRequested: stop}
			writeTaskFixture(t, meta, "fixture only; both original PIDs are gone")
			scope := &cleanupScopeFixture{alive: true}
			mockTaskCleanup(t, scope)
			missing := time.Now().Add(-time.Hour)
			for range 2 {
				cur, err := reconcileTask(meta, &missing)
				if err == nil || cur.Ended() || cur.ErrorCode != "task_cleanup_failed" || cur.StopSignaled != nil || cur.StopKilled != nil || len(scope.signals) != 0 {
					t.Fatalf("orphan observation = %+v, %v, signals=%v", cur, err, scope.signals)
				}
				meta = cur
			}
			// An independent owner finishes/relocates the detached members.
			scope.alive = false
			cur, err := reconcileTask(meta, &missing)
			want := TaskCrashed
			if stop {
				want = TaskCancelled
			}
			if err != nil || cur.Status != want || len(scope.signals) != 0 {
				t.Fatalf("orphan receipt = %+v, %v, signals=%v", cur, err, scope.signals)
			}
			if _, err := reconcileTask(cur, &missing); err != nil || len(scope.signals) != 0 {
				t.Fatal("terminal reentry signalled")
			}
		})
	}
}

func TestTaskCleanupRetryOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	for _, populated := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "unreclaimed"}[populated], func(t *testing.T) {
			w, _ := evidenceStream(t, "codex")
			writeEvidence(t, w, object{"type": "turn.failed", "error": object{"message": "429 Too Many Requests"}})
			meta := evidenceMeta(t)
			meta.PID, meta.ProcessStart, meta.Scope = 100, "original", taskScopeUnit(meta.ID, "r0")
			if err := writeTask(meta); err != nil {
				t.Fatal(err)
			}
			scope := &cleanupScopeFixture{alive: populated}
			mockTaskCleanup(t, scope)
			done := make(chan error, 1)
			done <- errors.New("fixture CLI failed")
			process := taskProcessResult{pid: 100, done: done, exitCode: func() int { return 1 }}
			retried := false
			retry := func(cur *TaskMeta) bool {
				retried = true
				if scope.alive {
					t.Fatal("retry admitted before scope was empty")
				}
				return planTaskRetry(cur)
			}
			err := waitTaskProcessResult(meta, process, taskStopGrace, retry)
			got := evidenceMeta(t)
			if populated {
				if err == nil || retried || got.Status != TaskFailed || got.AutoPending || len(scope.signals) != 0 {
					t.Fatalf("unreclaimed scope retried: %+v, %v", got, err)
				}
				return
			}
			if err != nil || !retried || got.Status != TaskStarting || got.Attempts != 1 || got.RetryAt == nil || got.PID != 0 || got.Scope != "" || got.ProcessStart != "" || got.StopSignaled != nil || got.StopKilled != nil {
				t.Fatalf("retry retained previous identity: %+v, %v", got, err)
			}
		})
	}
}

func TestTaskWaitFlockFastPathAndStopTransitionOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100, ProcessStart: "original"}
	writeTaskFixture(t, meta, "steady running task skips 10 Hz flock until meta changes")
	mockTaskCleanup(t, nil)

	var mu sync.Mutex
	var signals []syscall.Signal
	groupAlive := true
	taskCleanupGroupAlive = func(pid int) bool {
		mu.Lock()
		defer mu.Unlock()
		return pid == 100 && groupAlive
	}
	done := make(chan error, 1)
	cleanup := mockTaskSignals(t, func(pid int, sig syscall.Signal) error {
		mu.Lock()
		signals = append(signals, sig)
		if sig == syscall.SIGKILL {
			groupAlive = false
			done <- nil
		}
		mu.Unlock()
		return nil
	})
	process := taskProcessResult{pid: 100, done: done, cleanup: cleanup, exitCode: func() int { return 0 }}
	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- waitTaskProcessResult(meta, process, 150*time.Millisecond, nil)
	}()

	// Wait past the first tick so lastStamp is populated and subsequent ticks
	// take the stat fast-path without acquiring flock.
	time.Sleep(220 * time.Millisecond)

	// Hold an exclusive lock on the task lock file for 2+ ticks and verify
	// we acquire it immediately and nothing blocks; then request stop under lock.
	lockStart := time.Now()
	err := withTaskLock("evidence", func() error {
		if time.Since(lockStart) > 50*time.Millisecond {
			t.Errorf("withTaskLock waited %v; expected fast-path ticks not to contend", time.Since(lockStart))
		}
		time.Sleep(220 * time.Millisecond)
		cur, err := ReadTask("evidence")
		if err != nil {
			return err
		}
		cur.StopRequested = true
		return writeTask(cur)
	})
	if err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-waitErrCh:
		if err != nil {
			t.Fatalf("waitTaskProcessResult = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waitTaskProcessResult did not observe StopRequested or advance TERM -> KILL")
	}

	mu.Lock()
	gotSignals := append([]syscall.Signal(nil), signals...)
	mu.Unlock()
	if !reflect.DeepEqual(gotSignals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
		t.Fatalf("stop transition signals = %v, want [TERM KILL]", gotSignals)
	}
	if got := evidenceMeta(t); got.Status != TaskCancelled || got.StopSignaled == nil || got.StopKilled == nil {
		t.Fatalf("cancelled receipt = %+v", got)
	}
}

func TestTaskWaitStatFastPathCatchesInPlaceEditOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "evidence", Name: "aaaa", Status: TaskRunning, PID: 100, ProcessStart: "orig-one"}
	dir := writeTaskFixture(t, meta, "same-inode same-size same-mtime identity change")
	metaPath := filepath.Join(dir, "meta.json")
	mockTaskCleanup(t, nil)

	done := make(chan error, 1)
	cleanup := mockTaskSignals(t, func(int, syscall.Signal) error {
		done <- nil
		return nil
	})
	process := taskProcessResult{pid: 100, done: done, cleanup: cleanup, exitCode: func() int { return 0 }}
	waitErrCh := make(chan error, 1)
	go func() {
		waitErrCh <- waitTaskProcessResult(meta, process, taskStopGrace, nil)
	}()

	// Let first tick populate lastStamp.
	time.Sleep(220 * time.Millisecond)

	// In-place same-size, same-mtime edit changing ProcessStart must be caught
	// via ctime in taskMetaStamp on the very next tick.
	before, err := os.Stat(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := bytes.ReplaceAll(raw, []byte(`"orig-one"`), []byte(`"orig-two"`))
	if bytes.Equal(raw, updated) || len(updated) != len(raw) {
		t.Fatal("fixture did not produce a same-size edit")
	}
	if err := os.WriteFile(metaPath, updated, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(metaPath, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-waitErrCh:
		if err == nil || !strings.Contains(err.Error(), "worker identity changed") {
			t.Fatalf("expected identity change failure, got: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("waitTaskProcessResult missed same-inode/same-size/same-mtime meta edit")
	}
}
