package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

type stage62ScopeFixture struct {
	unit            string
	invocation      string
	invocationCalls int
	invocationAfter int
	alive           bool
	signals         []syscall.Signal
	stops           int
	polls           int
	emptyAfterPolls int
	readErr         error
	signalErr       error
	stopErr         error
	onSignal        func(syscall.Signal)
	onStop          func()
}

func (s *stage62ScopeFixture) Populated() (bool, error) {
	s.polls++
	if s.readErr != nil {
		return false, s.readErr
	}
	if s.emptyAfterPolls > 0 && s.polls >= s.emptyAfterPolls {
		s.alive = false
	}
	return s.alive, nil
}

func (s *stage62ScopeFixture) InvocationID() string {
	s.invocationCalls++
	if s.invocationAfter > 0 && s.invocationCalls > s.invocationAfter {
		return "inv-2"
	}
	return s.invocation
}
func (s *stage62ScopeFixture) Unit() string { return s.unit }

func (s *stage62ScopeFixture) Signal(_ context.Context, sig syscall.Signal) error {
	s.signals = append(s.signals, sig)
	if s.onSignal != nil {
		s.onSignal(sig)
	}
	return s.signalErr
}

func (s *stage62ScopeFixture) Stop(context.Context) error {
	s.stops++
	if s.onStop != nil {
		s.onStop()
	}
	return s.stopErr
}

func mockStage62Scope(t *testing.T, fixture *stage62ScopeFixture) {
	t.Helper()
	oldOpen, oldAlive := openTaskCleanupScope, taskCleanupGroupAlive
	t.Cleanup(func() {
		openTaskCleanupScope, taskCleanupGroupAlive = oldOpen, oldAlive
	})
	openTaskCleanupScope = func(_ context.Context, unit string) (taskCleanupScope, error) {
		if fixture == nil {
			return nil, nil
		}
		if unit != fixture.unit {
			t.Fatalf("opened another scope: %s, want %s", unit, fixture.unit)
		}
		return fixture, nil
	}
	taskCleanupGroupAlive = func(int) bool { t.Fatal("unexpected PGID probe"); return false }
}

func shortenStage62ScopeTimers(t *testing.T) {
	t.Helper()
	oldGrace, oldGracePoll, oldReap, oldReapPoll := taskScopeGraceWait, taskScopeGracePoll, taskScopeReapWait, taskScopeReapPoll
	taskScopeGraceWait, taskScopeGracePoll = 30*time.Millisecond, 2*time.Millisecond
	taskScopeReapWait, taskScopeReapPoll = 30*time.Millisecond, 2*time.Millisecond
	t.Cleanup(func() {
		taskScopeGraceWait, taskScopeGracePoll = oldGrace, oldGracePoll
		taskScopeReapWait, taskScopeReapPoll = oldReap, oldReapPoll
	})
}

func stage62ReportedTask(t *testing.T, mutate func(*TaskMeta)) (TaskMeta, string) {
	t.Helper()
	w, _ := evidenceStream(t, "codex")
	writeEvidence(t, w, evidenceText("codex", "result", protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})), evidenceTerminal("codex", false))
	meta := evidenceMeta(t)
	meta.PID, meta.ProcessStart = 100, "original"
	meta.Scope = taskScopeUnit(meta.ID, "r0")
	if mutate != nil {
		mutate(&meta)
	}
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	return meta, meta.Scope
}

func TestStage62OwnedScopeGracefulExitPreservesReportedDone(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	meta, unit := stage62ReportedTask(t, func(m *TaskMeta) {
		m.ScopeOwned, m.ScopeInvocationID = true, "inv-1"
	})
	fixture := &stage62ScopeFixture{unit: unit, invocation: "inv-1", alive: true, emptyAfterPolls: 3}
	mockStage62Scope(t, fixture)
	shortenStage62ScopeTimers(t)
	done := make(chan error, 1)
	done <- nil
	process := taskProcessResult{pid: meta.PID, done: done, exitCode: func() int { return 0 }}
	if err := waitTaskProcessResult(meta, process, taskStopGrace, nil); err != nil {
		t.Fatal(err)
	}
	got := evidenceMeta(t)
	if got.Status != TaskDone || got.Outcome != OutcomeReportedDone || got.Report == nil || got.ErrorCode != "" || got.CleanupWarning != "" {
		t.Fatalf("graceful child exit changed receipt: %+v", got)
	}
	if len(fixture.signals) != 0 || fixture.stops != 0 || fixture.alive {
		t.Fatalf("graceful child exit was signalled: signals=%v stops=%d alive=%v", fixture.signals, fixture.stops, fixture.alive)
	}
}

func TestStage62OwnedScopeReapsResidualChildren(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	meta, unit := stage62ReportedTask(t, func(m *TaskMeta) {
		m.ScopeOwned, m.ScopeInvocationID = true, "inv-1"
	})
	fixture := &stage62ScopeFixture{unit: unit, invocation: "inv-1", alive: true}
	fixture.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGTERM {
			fixture.alive = false
		}
	}
	mockStage62Scope(t, fixture)
	shortenStage62ScopeTimers(t)
	done := make(chan error, 1)
	done <- nil
	process := taskProcessResult{pid: meta.PID, done: done, exitCode: func() int { return 0 }}
	if err := waitTaskProcessResult(meta, process, taskStopGrace, nil); err != nil {
		t.Fatal(err)
	}
	got := evidenceMeta(t)
	if got.Status != TaskDone || got.Outcome != OutcomeReportedDone || got.Report == nil || got.CleanupWarning != "" || got.ErrorCode != "" {
		t.Fatalf("owned scope reap lost report: %+v", got)
	}
	if len(fixture.signals) != 1 || fixture.signals[0] != syscall.SIGTERM || fixture.stops != 0 || fixture.alive {
		t.Fatalf("reap signals=%v stops=%d alive=%v", fixture.signals, fixture.stops, fixture.alive)
	}
}

func TestStage62OwnedScopeEscalatesToKillAndStop(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	meta, unit := stage62ReportedTask(t, func(m *TaskMeta) {
		m.ScopeOwned, m.ScopeInvocationID = true, "inv-1"
	})
	fixture := &stage62ScopeFixture{unit: unit, invocation: "inv-1", alive: true}
	fixture.onSignal = func(sig syscall.Signal) {
		if sig == syscall.SIGKILL {
			fixture.alive = false
		}
	}
	fixture.onStop = func() { fixture.alive = false }
	mockStage62Scope(t, fixture)
	shortenStage62ScopeTimers(t)
	done := make(chan error, 1)
	done <- nil
	process := taskProcessResult{pid: meta.PID, done: done, exitCode: func() int { return 0 }}
	if err := waitTaskProcessResult(meta, process, taskStopGrace, nil); err != nil {
		t.Fatal(err)
	}
	got := evidenceMeta(t)
	if got.Status != TaskDone || got.Outcome != OutcomeReportedDone || got.Report == nil || got.CleanupWarning != "" || got.ErrorCode != "" {
		t.Fatalf("escalated reap lost report: %+v", got)
	}
	if len(fixture.signals) != 2 || fixture.signals[0] != syscall.SIGTERM || fixture.signals[1] != syscall.SIGKILL || fixture.stops != 1 || fixture.alive {
		t.Fatalf("escalation signals=%v stops=%d alive=%v", fixture.signals, fixture.stops, fixture.alive)
	}
}

func TestStage62OwnedScopeResidualPreservesTerminalReport(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	meta, unit := stage62ReportedTask(t, func(m *TaskMeta) {
		m.ScopeOwned, m.ScopeInvocationID = true, "inv-1"
	})
	fixture := &stage62ScopeFixture{unit: unit, invocation: "inv-1", alive: true}
	mockStage62Scope(t, fixture)
	shortenStage62ScopeTimers(t)
	done := make(chan error, 1)
	done <- nil
	process := taskProcessResult{pid: meta.PID, done: done, exitCode: func() int { return 0 }}
	if err := waitTaskProcessResult(meta, process, taskStopGrace, nil); err != nil {
		t.Fatal(err)
	}
	got := evidenceMeta(t)
	if got.Status != TaskDone || got.Outcome != OutcomeReportedDone || got.Report == nil || got.ErrorCode != "" {
		t.Fatalf("residual owned scope overwrote terminal report: %+v", got)
	}
	if !strings.Contains(got.CleanupWarning, "still has processes after SIGKILL and stop") {
		t.Fatalf("cleanup warning = %q", got.CleanupWarning)
	}
	if len(fixture.signals) != 2 || fixture.signals[0] != syscall.SIGTERM || fixture.signals[1] != syscall.SIGKILL || fixture.stops != 1 {
		t.Fatalf("residual reap signals=%v stops=%d", fixture.signals, fixture.stops)
	}
}

func TestStage62OwnedScopeResidualWithoutTerminalReportFails(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	for _, tc := range []struct {
		name     string
		waitErr  error
		exitCode int
	}{
		{"failed_exit", errors.New("fixture CLI failed"), 1},
		{"unreported_exit", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := evidenceStream(t, "codex")
			_ = w
			meta := evidenceMeta(t)
			meta.PID, meta.ProcessStart = 100, "original"
			meta.Scope, meta.ScopeOwned, meta.ScopeInvocationID = taskScopeUnit(meta.ID, "r0"), true, "inv-1"
			if err := writeTask(meta); err != nil {
				t.Fatal(err)
			}
			fixture := &stage62ScopeFixture{unit: meta.Scope, invocation: "inv-1", alive: true}
			mockStage62Scope(t, fixture)
			shortenStage62ScopeTimers(t)
			done := make(chan error, 1)
			done <- tc.waitErr
			process := taskProcessResult{pid: meta.PID, done: done, exitCode: func() int { return tc.exitCode }}
			err := waitTaskProcessResult(meta, process, taskStopGrace, nil)
			if err == nil {
				t.Fatal("residual owned scope without terminal report passed")
			}
			got := evidenceMeta(t)
			if got.Status != TaskFailed || got.ErrorCode != "task_cleanup_failed" || got.CleanupWarning != "" {
				t.Fatalf("cleanup failure receipt = %+v, err=%v", got, err)
			}
		})
	}
}

func TestStage62UnverifiedScopeNeverSignalled(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope selection")
	}
	unit := taskScopeUnit("evidence", "r0")
	for _, tc := range []struct {
		name           string
		owned          bool
		recordedInv    string
		currentInv     string
		expectedReason string
	}{
		{"unowned", false, "", "inv-1", "exclusive ownership is unknown, left untouched"},
		{"owned_mismatch", true, "inv-old", "inv-new", "exclusive ownership is unknown, left untouched"},
		{"owned_empty_recorded", true, "", "inv-1", "exclusive ownership is unknown, left untouched"},
		{"owned_empty_current", true, "inv-1", "", "exclusive ownership is unknown, left untouched"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &stage62ScopeFixture{unit: unit, invocation: tc.currentInv, alive: true}
			mockStage62Scope(t, fixture)
			shortenStage62ScopeTimers(t)
			meta := TaskMeta{ID: "evidence", PID: 100, ProcessStart: "original", Scope: unit,
				ScopeOwned: tc.owned, ScopeInvocationID: tc.recordedInv}
			err := (&taskCleanup{}).checkScopeEmpty(context.Background(), meta)
			if err == nil || !strings.Contains(err.Error(), tc.expectedReason) {
				t.Fatalf("unverified scope error = %v", err)
			}
			if len(fixture.signals) != 0 || fixture.stops != 0 || !fixture.alive {
				t.Fatalf("unverified scope signalled: signals=%v stops=%d alive=%v", fixture.signals, fixture.stops, fixture.alive)
			}
		})
	}
}

func TestStage62ScopeOwnershipProofHelpers(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope ownership")
	}
	oldExists, oldOpen := taskScopeUnitExists, openTaskCleanupScope
	t.Cleanup(func() { taskScopeUnitExists, openTaskCleanupScope = oldExists, oldOpen })
	const unit = "argo-task-evidence-r0.scope"
	for _, tc := range []struct {
		name   string
		exists bool
		err    error
		want   bool
	}{
		{"new", false, nil, false},
		{"preexisting", true, nil, true},
		{"unknown", false, errors.New("manager unavailable"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taskScopeUnitExists = func(context.Context, string) (bool, error) { return tc.exists, tc.err }
			if got := taskScopePreexists(unit); got != tc.want {
				t.Fatalf("taskScopePreexists = %v, want %v", got, tc.want)
			}
		})
	}
	fixture := &stage62ScopeFixture{unit: unit, invocation: "inv-1"}
	openTaskCleanupScope = func(_ context.Context, got string) (taskCleanupScope, error) {
		if got != unit {
			t.Fatalf("opened %s", got)
		}
		return fixture, nil
	}
	if got := taskScopeCreatedInvocation(unit); got != "inv-1" {
		t.Fatalf("created invocation = %q", got)
	}
	// A failed Start never claims ownership, even if the name resolves now.
	if owned, inv := taskScopeCreatedOwnership(unit, "", false, false); owned || inv != "" {
		t.Fatalf("unstarted scope claimed ownership: %v %q", owned, inv)
	}
	if owned, inv := taskScopeCreatedOwnership(unit, "", true, true); owned || inv != "" {
		t.Fatalf("preexisting scope claimed ownership: %v %q", owned, inv)
	}
	if owned, inv := taskScopeCreatedOwnership(unit, "scope error", false, true); owned || inv != "" {
		t.Fatalf("scope error claimed ownership: %v %q", owned, inv)
	}
	if owned, inv := taskScopeCreatedOwnership(unit, "", false, true); !owned || inv != "inv-1" {
		t.Fatalf("created scope ownership = %v %q", owned, inv)
	}
	// A transient unit that registers a few milliseconds after Start is read
	// by retrying Open at 20ms intervals.
	oldDelay, oldWindow := taskScopeInvocationRetryDelay, taskScopeInvocationRetryWindow
	t.Cleanup(func() {
		taskScopeInvocationRetryDelay, taskScopeInvocationRetryWindow = oldDelay, oldWindow
	})
	calls := 0
	openTaskCleanupScope = func(context.Context, string) (taskCleanupScope, error) {
		calls++
		if calls < 3 {
			return nil, nil
		}
		return fixture, nil
	}
	if got := taskScopeCreatedInvocation(unit); got != "inv-1" || calls != 3 {
		t.Fatalf("retried invocation = %q after %d calls", got, calls)
	}
	taskScopeInvocationRetryDelay, taskScopeInvocationRetryWindow = time.Millisecond, 5*time.Millisecond
	calls = 0
	openTaskCleanupScope = func(context.Context, string) (taskCleanupScope, error) {
		calls++
		return nil, nil
	}
	if got := taskScopeCreatedInvocation(unit); got != "" || calls < 2 {
		t.Fatalf("missing invocation retry = %q after %d calls", got, calls)
	}
	fixture.invocation = ""
	openTaskCleanupScope = func(context.Context, string) (taskCleanupScope, error) { return fixture, nil }
	if got := taskScopeCreatedInvocation(unit); got != "" {
		t.Fatalf("empty invocation accepted: %q", got)
	}
	fixture.invocation, fixture.unit = "inv-1", "argo-task-other-r0.scope"
	if got := taskScopeCreatedInvocation(unit); got != "" {
		t.Fatalf("wrong unit accepted: %q", got)
	}
}

func TestStage62LiveInvocationChangeAbortsReap(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope selection")
	}
	unit := taskScopeUnit("evidence", "r0")
	for _, tc := range []struct {
		name            string
		invocationAfter int
		wantSignals     []syscall.Signal
	}{
		{"before_any_signal", 1, nil},
		{"after_term_before_kill", 3, []syscall.Signal{syscall.SIGTERM}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &stage62ScopeFixture{unit: unit, invocation: "inv-1", invocationAfter: tc.invocationAfter, alive: true}
			mockStage62Scope(t, fixture)
			shortenStage62ScopeTimers(t)
			meta := TaskMeta{ID: "evidence", PID: 100, ProcessStart: "original", Scope: unit,
				ScopeOwned: true, ScopeInvocationID: "inv-1"}
			if err := (&taskCleanup{}).checkScopeEmpty(context.Background(), meta); err != nil {
				t.Fatalf("recreated unit aborted cleanup with error: %v", err)
			}
			if len(fixture.signals) != len(tc.wantSignals) {
				t.Fatalf("signals = %v, want %v", fixture.signals, tc.wantSignals)
			}
			for i, sig := range tc.wantSignals {
				if fixture.signals[i] != sig {
					t.Fatalf("signals = %v, want %v", fixture.signals, tc.wantSignals)
				}
			}
			if fixture.stops != 0 || !fixture.alive {
				t.Fatalf("recreated unit received stop/cleanup: stops=%d alive=%v", fixture.stops, fixture.alive)
			}
		})
	}
}

func TestStage62TaskListedCacheLargeDirectoryAndQueuedScan(t *testing.T) {
	if taskListedCacheMax != 16384 {
		t.Fatalf("taskListedCacheMax = %d, want 16384", taskListedCacheMax)
	}
	t.Run("growAboveDefaultWithoutSelfEviction", func(t *testing.T) {
		var cache taskMetaCache
		total := taskListedCacheMax + 100
		cache.grow(total)
		for i := 0; i < total; i++ {
			p := fmt.Sprintf("/tasks/t-%05d/meta.json", i)
			cache.set(p, "s1", TaskMeta{ID: fmt.Sprintf("t-%05d", i), Run: "r1"})
		}
		cache.mu.Lock()
		nTasks, nOrder := len(cache.tasks), cache.order.Len()
		cache.mu.Unlock()
		if nTasks != total || nOrder != total {
			t.Fatalf("cache size = %d (order=%d), want %d", nTasks, nOrder, total)
		}
		if _, ok := cache.getRaw("/tasks/t-00000/meta.json", "s1"); !ok {
			t.Fatal("oldest entry evicted during a single grown scan")
		}
	})

	t.Run("scanRetainsOverOldCapacityAndQueuedFastPath", func(t *testing.T) {
		if isolate(t) {
			return
		}
		taskTestEnvironment(t)
		taskListedCache.clear()
		t.Cleanup(func() { taskListedCache.clear() })
		root, err := TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Second)
		const count = 1100 // above the old 1024-entry capacity
		for i := 0; i < count; i++ {
			id := fmt.Sprintf("t-%04d", i)
			dir := filepath.Join(root, id)
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			meta := TaskMeta{ID: id, Name: id, Status: TaskDone, Created: now}
			if i == 500 {
				meta.Status = TaskQueued
			}
			data, err := json.Marshal(taskFile{Version: taskKind.Current, TaskMeta: meta})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "meta.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		tasks, err := ListTasks()
		if err != nil || len(tasks) != count {
			t.Fatalf("first ListTasks = %d, %v", len(tasks), err)
		}
		taskListedCache.mu.Lock()
		cached := len(taskListedCache.tasks)
		taskListedCache.mu.Unlock()
		if cached != count {
			t.Fatalf("cache retained %d of %d records", cached, count)
		}
		if !hasQueuedTasks() {
			t.Fatal("hasQueuedTasks missed the queued record")
		}
		tasks, err = ListTasks()
		if err != nil || len(tasks) != count {
			t.Fatalf("second ListTasks = %d, %v", len(tasks), err)
		}
		taskListedCache.mu.Lock()
		cachedAfter := len(taskListedCache.tasks)
		taskListedCache.mu.Unlock()
		if cachedAfter != count {
			t.Fatalf("second scan cache = %d, want %d", cachedAfter, count)
		}
		// Updating the queued record invalidates its stamp and clears the queue flag.
		path := filepath.Join(root, "t-0500", "meta.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var tf taskFile
		if err := json.Unmarshal(data, &tf); err != nil {
			t.Fatal(err)
		}
		tf.BlockedReason = "waiting on dependency"
		data, err = json.Marshal(tf)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Millisecond)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if hasQueuedTasks() {
			t.Fatal("hasQueuedTasks ignored the blocked update")
		}
	})
}
