package providers

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"testing"
	"time"
)

func observationLockFDs(t *testing.T, lock string) (descriptors int) {
	t.Helper()
	if runtime.GOOS == "linux" {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if target, _ := os.Readlink(filepath.Join("/proc/self/fd", entry.Name())); target == lock {
				descriptors++
			}
		}
	}
	return
}

func observationResources(t *testing.T, lock string) (descriptors, waiters int) {
	t.Helper()
	descriptors = observationLockFDs(t, lock)
	var stacks bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err != nil {
		t.Fatal(err)
	}
	for _, stack := range strings.Split(stacks.String(), "\n\n") {
		if strings.Contains(stack, "providers.EventsTask(") || strings.Contains(stack, "providers.waitTasks(") {
			waiters++
		}
	}
	return
}

func TestTaskObservationTimeoutReleasesContendedRefresh(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "observation-timeout", Status: TaskStarting, Created: time.Now().Add(-StartTimeout - time.Second)}
	dir := writeTaskFixture(t, meta, "fixture")
	before, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	release := holdTranscriptLock(t, meta.ID, syscall.LOCK_EX)
	lock := filepath.Join(dir, "lock")
	baseFD, baseWaiters := observationResources(t, lock)
	type result struct {
		name string
		err  error
	}
	done := make(chan result, 6)
	const timeout = 25 * time.Millisecond
	for range 2 {
		for name, observe := range map[string]func() error{
			"events": func() error { _, err := EventsTask(meta.ID, 0, timeout); return err },
			"wait":   func() error { _, err := WaitTaskResults([]string{meta.ID}, timeout); return err },
			"any":    func() error { _, err := WaitAnyTask([]string{meta.ID}, timeout, false); return err },
		} {
			go func() { done <- result{name, observe()} }()
		}
	}
	returned := 0
	watchdog := time.NewTimer(500 * time.Millisecond)
	defer watchdog.Stop()
collect:
	for returned < cap(done) {
		select {
		case result := <-done:
			returned++
			if !errors.Is(result.err, ErrWaitTimeout) {
				t.Errorf("%s observation: %v, want ErrWaitTimeout", result.name, result.err)
			}
		case <-watchdog.C:
			t.Errorf("observation deadline did not release refresh lock wait: returned %d/6", returned)
			break collect
		}
	}
	deadlineFD, deadlineWaiters := observationResources(t, lock)
	t.Logf("resources while lock held: baseline descriptors/waiters=%d/%d; after deadlines=%d/%d; returned=%d/6", baseFD, baseWaiters, deadlineFD, deadlineWaiters, returned)
	if deadlineFD != baseFD || deadlineWaiters != baseWaiters {
		t.Errorf("timed-out observations retained resources: descriptors %+d, waiters %+d", deadlineFD-baseFD, deadlineWaiters-baseWaiters)
	}
	after, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Errorf("timed-out observer changed task metadata: %v", err)
	}
	// Always release and join even on the unfixed implementation; no blocked
	// goroutine or descriptor is left for the test process to clean up.
	release()
	cleanup := time.NewTimer(2 * time.Second)
	defer cleanup.Stop()
	for returned < cap(done) {
		select {
		case <-done:
			returned++
		case <-cleanup.C:
			t.Fatal("observation did not finish after fixture lock release")
		}
	}
	endFD, endWaiters := observationResources(t, lock)
	t.Logf("resources after release/join: descriptors/waiters=%d/%d", endFD, endWaiters)
	if endFD != 0 || endWaiters != baseWaiters {
		t.Fatalf("observation resources survived cleanup: %d/%d", endFD, endWaiters)
	}
}

func TestTaskObservationTimeoutSnapshots(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	stale := TaskMeta{ID: "stale", Status: TaskStarting, Created: time.Now().Add(-StartTimeout - time.Second)}
	writeTaskFixture(t, stale, "fixture")
	live := TaskMeta{ID: "live", Status: TaskRunning, PID: os.Getpid(), Created: time.Now()}
	writeTaskFixture(t, live, "fixture")
	release := holdTranscriptLock(t, stale.ID, syscall.LOCK_EX)
	defer release()
	rows, err := WaitAnyTask([]string{stale.ID, live.ID}, time.Nanosecond, false)
	if !errors.Is(err, ErrWaitTimeout) || len(rows) != 2 {
		t.Fatalf("timeout snapshot: %+v %v", rows, err)
	}
	for i, want := range []string{stale.ID, live.ID} {
		if rows[i].ID != want || TaskReady(rows[i], false) {
			t.Fatalf("--any lost pending identity: row %d = %+v", i, rows[i])
		}
	}
	// A result can be receipted and acknowledged while its native process is
	// still running. Later progress has its own sequence, not another ack.
	live.Run = "lead"
	live.Coordination = &TaskCoordination{
		Sequence: 2, AckedThrough: 1,
		Messages: []TaskMessage{{
			TaskFrame: TaskFrame{Version: 1, Kind: "result", Report: successfulReport()},
			ID:        live.ID + ":r0:1", Seq: 1,
		}},
		Progress: &TaskMessage{TaskFrame: TaskFrame{Version: 1, Kind: "progress", Summary: "latest"}, ID: live.ID + ":r0:2", Seq: 2},
	}
	writeTaskFixture(t, live, "fixture")
	view, err := EventsTask(live.ID, 2, time.Nanosecond)
	if !errors.Is(err, ErrWaitTimeout) || view.ID != live.ID || view.Cursor != 2 || view.AckedThrough != 1 || len(view.Messages) != 0 || view.Progress == nil || view.Progress.Seq != 2 {
		t.Fatalf("events timeout lost cursor/ack snapshot: %+v %v", view, err)
	}
	if _, err := AckTask(live.ID, live.ID+":r0:1", "lead"); err != nil {
		t.Fatal(err)
	}
	view, err = EventsTask(live.ID, 0, 0)
	if err != nil || view.Cursor != 2 || view.AckedThrough != 1 || len(view.Messages) != 1 || view.Messages[0].Seq != 1 {
		t.Fatalf("ack changed sequence or hid receipt: %+v %v", view, err)
	}
	if _, err := EventsTask(live.ID, 3, time.Nanosecond); err == nil || !strings.Contains(err.Error(), "cursor is ahead") {
		t.Fatalf("future cursor changed into a timeout: %v", err)
	}
}

func TestTaskWaitDeadlineBeforeRunnerRelease(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "settling", Status: TaskDone, Report: successfulReport(),
		Coordination: &TaskCoordination{NativeComplete: true}}, "fixture")
	lock, err := taskRunnerLock("settling")
	if err != nil {
		t.Fatal(err)
	}
	// Release after the observation deadline but before a full 100ms poll.
	released := make(chan error, 1)
	timer := time.AfterFunc(65*time.Millisecond, func() { released <- lock.Close() })
	rows, err := WaitTaskExecutions([]string{"settling"}, 10*time.Millisecond, false, false)
	if timer.Stop() {
		released <- lock.Close()
	}
	if closeErr := <-released; closeErr != nil {
		t.Fatal(closeErr)
	}
	if !errors.Is(err, ErrWaitTimeout) || len(rows) != 1 || TaskExecutionReady(rows[0], false) {
		t.Fatalf("wait accepted a runner release after its deadline: %v", err)
	}
}

func TestTaskWaitEarlierPeerReadyDuringRefresh(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("generation-lock FD barrier requires Linux")
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "peer", Status: TaskRunning, PID: os.Getpid()}, "fixture")
	dir := writeTaskFixture(t, TaskMeta{ID: "stale", Status: TaskStarting, Created: time.Now().Add(-2 * StartTimeout)}, "fixture")
	release := holdTranscriptLock(t, "stale", syscall.LOCK_EX)
	done := make(chan observationResult, 2)
	var results []observationResult
	defer func() {
		release()
		if !collectObservations(done, &results, 2, 2*time.Second) {
			t.Error("observers did not join after lock release")
		}
	}()
	for _, timeout := range []time.Duration{0, 500 * time.Millisecond} {
		go func() {
			rows, err := WaitAnyTask([]string{"peer", "stale"}, timeout, false)
			done <- observationResult{name: timeout.String(), rows: rows, err: err}
		}()
	}
	// The first record was already read when the second refresh blocked.
	if !awaitObservationLock(t, filepath.Join(dir, "lock"), 3) {
		t.Fatal("observers did not enter the second refresh")
	}
	_, err := updateTask("peer", func(m *TaskMeta) bool {
		m.Status, m.Report, m.Coordination.NativeComplete = TaskDone, successfulReport(), true
		return true
	})
	if !collectObservations(done, &results, 2, time.Second) {
		t.Error("ready peer waited for another writer to release its lock")
	}
	for _, r := range results {
		if err != nil || r.err != nil || len(r.rows) != 2 || r.rows[0].Outcome != OutcomeReportedDone || TaskReady(r.rows[1], false) {
			t.Errorf("earlier ready peer lost: publish=%v wait=%v timeout=%s rows=%v", err, r.err, r.name, r.rows)
		}
	}
}

func TestTaskWaitQueueLockDeadline(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, lock := range []string{"queue", "queued-record", "dispatch"} {
		t.Run(lock, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			if lock != "dispatch" {
				writeTaskConfig(t, `{"tasks":{"limit":1}}`)
			}
			writeTaskFixture(t, TaskMeta{ID: "busy", Status: TaskRunning, PID: os.Getpid()}, "fixture")
			writeTaskFixture(t, TaskMeta{ID: "queued", Status: TaskQueued, Workdir: dir,
				Autonomy: AutonomyReadonly, Executable: filepath.Join(dir, "never-run")}, "fixture")
			var release func()
			if lock == "queue" {
				var err error
				if release, err = lockQueue(); err != nil {
					t.Fatal(err)
				}
			} else {
				release = holdTranscriptLock(t, "queued", syscall.LOCK_EX)
			}
			defer release()
			done := make(chan observationResult, 1)
			go func() {
				rows, err := WaitTaskResults([]string{"busy", "queued"}, 30*time.Millisecond)
				done <- observationResult{rows: rows, err: err}
			}()
			select {
			case r := <-done:
				if !errors.Is(r.err, ErrWaitTimeout) || len(r.rows) != 2 || r.rows[1].Status != TaskQueued {
					t.Fatalf("queued observation: %v %v", r.rows, r.err)
				}
				if m := mustRead(t, "queued"); m.Status != TaskQueued || m.Dispatched != nil || m.RunnerPID != 0 {
					t.Fatalf("timed-out observation dispatched or failed the task: %+v", m)
				}
			case <-time.After(500 * time.Millisecond):
				release()
				<-done
				t.Fatal("queue drain held the observer past its deadline")
			}
		})
	}
}

func TestTaskWaitQueueLockReleased(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "failed", Status: TaskFailed}, "fixture")
	writeTaskFixture(t, TaskMeta{ID: "queued", Status: TaskQueued, After: []string{"failed"}}, "fixture")
	release, err := lockQueue()
	if err != nil {
		t.Fatal(err)
	}
	// A contended poll is not a completed drain. Once the lock clears,
	// the observer must not defer all queue work for another two seconds.
	released := make(chan struct{})
	time.AfterFunc(160*time.Millisecond, func() {
		release()
		close(released)
	})
	rows, err := WaitTaskResults([]string{"queued"}, time.Second)
	<-released
	if err != nil || len(rows) != 1 || rows[0].Outcome != OutcomeBlocked {
		t.Fatalf("did not recheck dependency after queue lock release: %v %v", err, rows)
	}
}

func TestTaskWaitReadyPeerSettlesQueuedStop(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "peer", Status: TaskDone, Report: successfulReport(),
		Coordination: &TaskCoordination{NativeComplete: true}}, "fixture")
	writeTaskFixture(t, TaskMeta{ID: "queued", Status: TaskQueued, StopRequested: true}, "fixture")
	// An interrupted drain can already have published the first cancellation.
	writeTaskFixture(t, TaskMeta{ID: "later", Status: TaskQueued, StopRequested: true, Created: time.Now()}, "fixture")
	holdTranscriptLock(t, "later", syscall.LOCK_EX)
	rows, err := WaitAnyTask([]string{"peer", "queued"}, time.Second, false)
	if err != nil || len(rows) != 2 || rows[0].Outcome != OutcomeReportedDone {
		t.Fatalf("ready peer: %v %v", rows, err)
	}
	if got := mustRead(t, "queued"); got.Status != TaskCancelled || got.Dispatched != nil {
		t.Fatalf("ready peer skipped queued cancellation: %s", got.Status)
	}
	if rows[1].Status != TaskCancelled || rows[1].Outcome != OutcomeCancelled || !TaskReady(rows[1], false) {
		t.Fatalf("wait returned pre-cancellation snapshot: %s/%s", rows[1].Status, rows[1].Outcome)
	}
}

func TestTaskWaitQueueCleanupDeadline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("Linux scope lifecycle")
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "evidence", Status: TaskRunning, StopRequested: true,
		Scope: taskScopeUnit("evidence", "r0")}, "fixture")
	writeTaskFixture(t, TaskMeta{ID: "dependent", Status: TaskQueued, After: []string{"evidence"}}, "fixture")
	mockTaskCleanup(t, nil)
	open := openTaskCleanupScope
	interrupted := false
	openTaskCleanupScope = func(ctx context.Context, unit string) (taskCleanupScope, error) {
		select {
		case <-ctx.Done():
			interrupted = true
			return nil, ctx.Err()
		case <-time.After(time.Second):
			return nil, errors.New("prerequisite cleanup ignored the wait deadline")
		}
	}
	_, err := WaitTaskResults([]string{"dependent"}, 40*time.Millisecond)
	got := mustRead(t, "evidence")
	if !errors.Is(err, ErrWaitTimeout) || !interrupted || got.Status != TaskRunning || got.ErrorCode != "" {
		t.Fatalf("interrupted cleanup: %v interrupted=%t status=%s code=%s", err, interrupted, got.Status, got.ErrorCode)
	}

	// Even with no overall timeout, don't hold a ready result while the
	// next orphan is being checked. Its cleanup can resume on the next wait.
	writeTaskFixture(t, TaskMeta{ID: "peer", Status: TaskDone, Report: successfulReport(),
		Coordination: &TaskCoordination{NativeComplete: true}}, "fixture")
	if err := writeTaskWithObservation(got, time.Now().Add(-taskMissingGrace)); err != nil {
		t.Fatal(err)
	}
	interrupted = false
	rows, err := WaitAnyTask([]string{"peer", "evidence"}, 0, false)
	if err != nil || !interrupted || len(rows) != 2 || rows[0].Outcome != OutcomeReportedDone || rows[1].ErrorCode != "" {
		t.Fatalf("ready peer during cleanup: %v interrupted=%t rows=%v", err, interrupted, rows)
	}
	openTaskCleanupScope = open
	rows, err = WaitTaskResults([]string{"dependent"}, time.Second)
	if err != nil || len(rows) != 1 || rows[0].Outcome != OutcomeBlocked || mustRead(t, "evidence").Status != TaskCancelled {
		t.Fatalf("did not finish cancellation on the next wait: %v %v", rows, err)
	}
}

type observationResult struct {
	name string
	rows []TaskMeta
	view TaskEvents
	err  error
}

func collectObservations(done <-chan observationResult, rows *[]observationResult, count int, budget time.Duration) bool {
	timer := time.NewTimer(budget)
	defer timer.Stop()
	for len(*rows) < count {
		select {
		case r := <-done:
			*rows = append(*rows, r)
		case <-timer.C:
			return false
		}
	}
	return true
}

// Wait until every observer has entered the real generation lock before the
// fixture publishes new state. This barrier only runs in Linux tests.
func awaitObservationLock(t *testing.T, lock string, want int) bool {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	for {
		if observationLockFDs(t, lock) == want {
			return true
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			return false
		}
	}
}

func TestTaskObservationReadyPublishedBeforeDeadline(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("lock-specific FD barrier requires Linux")
	}
	taskTestEnvironment(t)
	const id = "published-ready"
	meta := TaskMeta{ID: id, Status: TaskStarting, Created: time.Now().Add(-StartTimeout - time.Second)}
	dir := writeTaskFixture(t, meta, "private fixture")
	release := holdTranscriptLock(t, meta.ID, syscall.LOCK_EX)
	done := make(chan observationResult, 3)
	results := []observationResult{}
	defer func() {
		release()
		if !collectObservations(done, &results, 3, 2*time.Second) {
			t.Error("observers did not join after lock release")
		}
	}()
	lock := filepath.Join(dir, "lock")
	baseFD, baseWaiters := observationResources(t, lock)
	const budget = 600 * time.Millisecond
	started := time.Now()
	go func() {
		rows, err := WaitTaskResults([]string{id}, budget)
		done <- observationResult{name: "wait", rows: rows, err: err}
	}()
	go func() {
		rows, err := WaitAnyTask([]string{id}, budget, false)
		done <- observationResult{name: "any", rows: rows, err: err}
	}()
	go func() {
		view, err := EventsTask(id, 0, budget)
		done <- observationResult{name: "events", view: view, err: err}
	}()
	if !awaitObservationLock(t, filepath.Join(dir, "lock"), 4) {
		t.Fatal("observers did not all reach the contended generation lock")
	}
	meta, err := ReadTask(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	meta.Status, meta.PID = TaskRunning, os.Getpid()
	appendTaskMessage(&meta, TaskFrame{Version: 1, Kind: "question", Summary: "ready before deadline", Question: &TaskQuestion{Text: "choose format", Blocking: true}}, TaskSource{})
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	meta, err = ReadTask(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !TaskReady(meta, false) || time.Since(started) >= budget/2 {
		t.Fatal("fixture did not publish real semantic readiness before the deadline")
	}
	t.Logf("ready published after %s with all three observers already waiting on the lock; budget=%s", time.Since(started), budget)
	// Observers must finish on their own deadline using the published result,
	// even while the publishing writer still holds the generation lock.
	if !collectObservations(done, &results, 3, 900*time.Millisecond) {
		t.Error("observers exceeded their deadline while the generation lock remained held")
	}
	deadlineFD, deadlineWaiters := observationResources(t, lock)
	t.Logf("resources while lock held: baseline descriptors/waiters=%d/%d; after deadlines=%d/%d; returned=%d/3", baseFD, baseWaiters, deadlineFD, deadlineWaiters, len(results))
	if deadlineFD != baseFD || deadlineWaiters != baseWaiters {
		t.Errorf("deadline reread retained resources: descriptors %+d, waiters %+d", deadlineFD-baseFD, deadlineWaiters-baseWaiters)
	}
	release()
	if !collectObservations(done, &results, 3, 2*time.Second) {
		t.Fatal("observers did not finish after release")
	}
	for _, r := range results {
		if r.name == "events" {
			if r.err != nil || r.view.Cursor != 1 || r.view.AckedThrough != 0 || len(r.view.Messages) != 1 || r.view.Messages[0].Seq != 1 || r.view.Messages[0].Kind != "question" {
				t.Errorf("events lost published readiness: %+v", r)
			}
			continue
		}
		if r.err != nil || len(r.rows) != 1 || r.rows[0].ID != meta.ID || r.rows[0].Outcome != OutcomeBlocked || !TaskReady(r.rows[0], false) {
			t.Errorf("REVIEW_PUBLISHED_READY_LOST: %s returned err=%v rows=%+v after a ready record was persisted before its deadline", r.name, r.err, r.rows)
		}
	}
	fresh, err := ReadTask(meta.ID)
	if err != nil || fresh.Coordination.Sequence != 1 || fresh.Coordination.AckedThrough != 0 || fresh.Status != TaskRunning {
		t.Fatalf("observation consumed or overwrote the ready record: %+v %v", fresh, err)
	}
}

// Hold the initial runner probe after the terminal parent was read. A
// successor first seen on the reread still owns its independent runner lock.
func TestTaskWaitLateHandoff(t *testing.T) {
	if isolate(t) {
		return
	}
	workdir := taskTestEnvironment(t)
	const id = "late-parent"
	dir := writeTaskFixture(t, TaskMeta{ID: id, CLI: "codex", Engine: "codex", Workdir: workdir,
		Status: TaskDone, AutoContinue: 1, SessionID: "native", Created: time.Now()}, "prompt")
	parent := mustRead(t, id)
	next := parent
	next.ID, next.Prev, next.AutoReason, next.Resume = "late-successor", id, autoUnreported, true
	next.Status, next.AutoContinue = TaskCrashed, 0
	probe := filepath.Join(dir, "runner.lock")
	if err := syscall.Mkfifo(probe, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan observationResult, 1)
	go func() {
		rows, err := WaitTaskResults([]string{id}, 500*time.Millisecond)
		done <- observationResult{rows: rows, err: err}
	}()
	// Unblock the probe and join the observer even on fixture failure.
	defer func() {
		gate, err := os.OpenFile(probe, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer gate.Close()
		select {
		case r := <-done:
			if !errors.Is(r.err, ErrWaitTimeout) || len(r.rows) != 1 || r.rows[0].ID != next.ID || TaskReady(r.rows[0], false) {
				t.Fatalf("late handoff returned before successor released runner.lock: err=%v", r.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("late handoff observer did not return")
		}
	}()
	awaitTaskCondition(t, func() bool {
		var stack bytes.Buffer
		if err := pprof.Lookup("goroutine").WriteTo(&stack, 2); err != nil {
			t.Fatal(err)
		}
		return bytes.Contains(stack.Bytes(), []byte("providers.runnerBusy("))
	})
	writeTaskFixture(t, next, "prompt")
	runner, err := taskRunnerLock(next.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	parent.AutoNext = next.ID
	if err := writeTask(parent); err != nil {
		t.Fatal(err)
	}
}

func TestTaskObservationDeadlineFollowsPublishedSuccessor(t *testing.T) {
	if isolate(t) {
		return
	}
	if runtime.GOOS != "linux" {
		t.Skip("lock-specific FD barrier requires Linux")
	}
	for _, scenario := range []struct {
		name                   string
		settling, releaseEarly bool
	}{
		{"ready", false, false},
		{"runner-settling", true, false},
		{"released-ready", false, true},
		{"released-runner-settling", true, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			workdir := taskTestEnvironment(t)
			const id, successor, live = "published-parent", "published-successor", "pending-peer"
			dir := writeTaskFixture(t, TaskMeta{
				ID: id, Status: TaskStarting, Created: time.Now().Add(-StartTimeout - time.Second),
				CLI: "codex", Engine: "codex", SessionID: "private-session", AutoContinue: 1, Workdir: workdir,
			}, "private fixture")
			writeTaskFixture(t, TaskMeta{ID: live, Status: TaskRunning, PID: os.Getpid(), Created: time.Now()}, "private fixture")
			// The starting parent cannot expose its successor yet. Prepare
			// the child and its lock outside the observation budget.
			meta := mustRead(t, id)
			next := meta
			next.ID, next.Prev, next.AutoReason, next.Resume = successor, id, autoUnreported, true
			next.Status, next.AutoContinue = TaskCrashed, 0
			writeTaskFixture(t, next, "private fixture")
			settling := scenario.settling
			if settling {
				runner, err := taskRunnerLock(successor)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = runner.Close() })
			}
			meta.Status, meta.AutoNext = TaskDone, successor
			meta.Report, meta.Coordination.NativeComplete = successfulReport(), true
			release := holdTranscriptLock(t, id, syscall.LOCK_EX)
			done := make(chan observationResult, 2)
			results := []observationResult{}
			defer func() {
				release()
				if !collectObservations(done, &results, 2, 2*time.Second) {
					t.Error("observers did not join after lock release")
				}
			}()
			lock := filepath.Join(dir, "lock")
			baseFD, baseWaiters := observationResources(t, lock)
			const budget = 600 * time.Millisecond
			started := time.Now()
			go func() {
				rows, err := WaitTaskResults([]string{id, live}, budget)
				done <- observationResult{name: "wait", rows: rows, err: err}
			}()
			go func() {
				rows, err := WaitAnyTask([]string{id, live}, budget, false)
				done <- observationResult{name: "any", rows: rows, err: err}
			}()
			if !awaitObservationLock(t, lock, 3) {
				t.Fatal("waiters did not both reach the contended generation lock")
			}
			if err := writeTask(meta); err != nil {
				t.Fatal(err)
			}
			published := mustRead(t, successor)
			if published.Outcome != OutcomeFailed || TaskReady(published, false) == settling || time.Since(started) >= budget/2 {
				t.Fatalf("successor after %s: outcome=%s ready=%t settling=%t", time.Since(started), published.Outcome, TaskReady(published, false), settling)
			}
			t.Logf("successor published after %s; runner settling=%t; budget=%s", time.Since(started), settling, budget)
			if scenario.releaseEarly {
				// A successful locked reread must follow the same successor
				// and observe the same runner hold as a deadline reread.
				release()
				baseFD--
			}
			if !collectObservations(done, &results, 2, 900*time.Millisecond) {
				t.Fatal("waiters exceeded their deadline after successor publication")
			}
			deadlineFD, deadlineWaiters := observationResources(t, lock)
			t.Logf("baseline descriptors/waiters=%d/%d; after observation=%d/%d; returned=%d/2", baseFD, baseWaiters, deadlineFD, deadlineWaiters, len(results))
			if deadlineFD != baseFD || deadlineWaiters != baseWaiters {
				t.Errorf("deadline reread retained resources: descriptors %+d, waiters %+d", deadlineFD-baseFD, deadlineWaiters-baseWaiters)
			}
			for _, r := range results {
				if settling && !errors.Is(r.err, ErrWaitTimeout) || !settling && r.err != nil {
					t.Errorf("%s readiness while runner settling=%t: %v", r.name, settling, r.err)
				}
				if len(r.rows) != 2 || r.rows[0].ID != successor || r.rows[0].Outcome != OutcomeFailed || TaskReady(r.rows[0], false) == settling || r.rows[1].ID != live || TaskReady(r.rows[1], false) {
					t.Errorf("%s lost the published successor or pending peer: %+v", r.name, r.rows)
				}
			}
		})
	}
}
