package schedule

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// agentProbe is one scripted Status answer.
type agentProbe struct {
	state AgentState
	err   error
}

// scriptedStatusAgent answers Status from a per-task queue; once the queue is
// drained it reports drainErr for that task when set, otherwise a
// still-running task. It also records every Start so the tests can assert no
// duplicate round was dispatched.
type scriptedStatusAgent struct {
	mu       sync.Mutex
	starts   []AgentSpec
	probes   map[string][]agentProbe
	drainErr map[string]error
	calls    map[string]int
}

func newScriptedStatusAgent() *scriptedStatusAgent {
	return &scriptedStatusAgent{probes: map[string][]agentProbe{}, drainErr: map[string]error{}, calls: map[string]int{}}
}

func (a *scriptedStatusAgent) Start(spec AgentSpec) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.starts = append(a.starts, spec)
	id := fmt.Sprintf("task-%d", len(a.starts))
	return id, nil
}

func (a *scriptedStatusAgent) Status(id string) (AgentState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls[id]++
	if q := a.probes[id]; len(q) > 0 {
		p := q[0]
		a.probes[id] = q[1:]
		return p.state, p.err
	}
	if err := a.drainErr[id]; err != nil {
		return AgentState{}, err
	}
	return AgentState{}, nil // default: alive, not ended
}

func (a *scriptedStatusAgent) startCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.starts)
}

func (a *scriptedStatusAgent) statusCalls(id string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.calls[id]
}

// setProbes and setDrainErr take the same mutex as Status, so a test can
// re-script an agent while a watcher goroutine is already polling it.
func (a *scriptedStatusAgent) setProbes(id string, probes []agentProbe) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.probes[id] = probes
}

func (a *scriptedStatusAgent) setDrainErr(id string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.drainErr[id] = err
}

// seedRunningRound stores one running round bound to old-task and points the
// cursor at its plan, like a daemon that died while the round was running.
func (f *fixture) seedRunningRound(item Item, taskID string, plan time.Time) Run {
	f.t.Helper()
	old := Run{ID: "old-run-" + taskID, ItemID: item.ID, Plan: plan, Trigger: TriggerSchedule,
		Status: RunRunning, Started: plan, TaskID: taskID}
	state := f.svc.doc.clone()
	state.Runs = append(state.Runs, old)
	state.Cursors[item.ID] = plan
	if err := f.svc.saveLocked(state); err != nil {
		f.t.Fatal(err)
	}
	return old
}

func TestReconcileRetriesResultAndMissedTogether(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("状态恢复后补跑", func(it *Item) { it.CatchUp = true })
	now := f.clk.Now()
	old := f.seedRunningRound(item, "old-task", now.Add(-5*time.Minute))
	agent.setProbes(old.TaskID, []agentProbe{
		{err: errors.New("transient")},
		{state: AgentState{Ended: true}},
	})
	repair := f.breakSave()
	f.svc.resume()
	f.svc.markMissed(now)
	waitFor(t, "reconciled result queued for retry", func() bool {
		f.svc.mu.Lock()
		defer f.svc.mu.Unlock()
		return len(f.svc.unsaved) == 1
	})
	if f.inflightRun(item.ID) != old.ID || agent.startCount() != 0 || len(f.svc.Notices()) != 0 {
		t.Fatal("reconcile released the slot before saving the result")
	}
	repair()
	f.svc.Tick(now)
	f.svc.Tick(now)
	runs := f.fileState().Runs
	if len(runs) != 3 || runs[0].Status != RunDone || runs[1].Status != RunMissed ||
		runs[2].Trigger != TriggerCatchUp || runs[2].Status != RunRunning || !runs[2].Plan.Equal(now) ||
		agent.startCount() != 1 || f.inflightRun(item.ID) != runs[2].ID {
		t.Fatalf("reconciled catch-up lost on retry: runs=%+v starts=%d", runs, agent.startCount())
	}
}

func TestReenableWhileStatusUnknownStartsFreshSchedule(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("重新启用", func(*Item) {})
	now := f.clk.Now()
	old := f.seedRunningRound(item, "old-task", now.Add(-5*time.Minute))
	agent.setDrainErr(old.TaskID, errors.New("transient"))
	f.svc.resume()
	f.svc.markMissed(now)
	off := false
	if _, err := f.svc.Update(item.ID, Patch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	f.enable(item.ID)
	live := now.Add(time.Minute)
	f.clk.Set(live)
	agent.setProbes(old.TaskID, []agentProbe{{state: AgentState{Ended: true}}})
	waitFor(t, "old round reconciled", func() bool {
		run, _ := f.svc.Run(old.ID)
		return run.Status == RunDone
	})
	f.svc.Tick(live)
	if got := f.fileState().Runs; len(got) != 2 || got[1].Status != RunRunning || !got[1].Plan.Equal(live) || agent.startCount() != 1 {
		t.Fatalf("old probe consumed a newly enabled slot: %+v", got)
	}
}

// A transient Status failure after restart must not turn the surviving task
// into a failure or free its concurrency slot. Once an authoritative ended
// observation arrives, the round closes normally and the missed slot is
// caught up exactly once.
func TestResumeUnknownStatusKeepsSlotThenCatchesUpOnce(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("跨重启长任务", func(it *Item) { it.CatchUp = true })
	now := f.clk.Now()
	old := f.seedRunningRound(item, "old-task", now.Add(-5*time.Minute))
	agent.setProbes("old-task", []agentProbe{
		{err: errors.New("transient task-store read failure")},
		{state: AgentState{Ended: true, Outcome: "reported_done", Summary: "补完了"}},
	})

	f.svc.resume()

	got, _ := f.svc.Run(old.ID)
	if got.Status != RunRunning {
		t.Fatalf("temporary Status error changed the surviving task to %s", got.Status)
	}
	f.svc.mu.Lock()
	held := f.svc.inflight[item.ID] == old.ID
	unknown := f.svc.unknown[item.ID] == old.ID
	f.svc.mu.Unlock()
	if !held || !unknown {
		t.Fatalf("slot not held while liveness unknown: inflight=%v unknown=%v", held, unknown)
	}
	// markMissed runs while the truth is still unknown: no cursor move, no
	// catch-up dispatch.
	f.svc.markMissed(now)
	if agent.startCount() != 0 {
		t.Fatalf("catch-up started while liveness was unknown: %d starts", agent.startCount())
	}

	// The reconcile goroutine retries, observes the authoritative ending,
	// closes the old round and then catches the missed slot up once.
	waitFor(t, "old round finished after status recovered", func() bool {
		r, _ := f.svc.Run(old.ID)
		return r.Status == RunDone
	})
	waitFor(t, "one catch-up round started", func() bool { return agent.startCount() == 1 })
	runs, _ := f.svc.Runs(item.ID, 10)
	var catchUps int
	for _, r := range runs {
		if r.Trigger == TriggerCatchUp {
			catchUps++
			if r.Status != RunRunning {
				t.Fatalf("catch-up round = %s, want running", r.Status)
			}
		}
	}
	if catchUps != 1 {
		t.Fatalf("catch-up rounds = %d, want exactly 1: %+v", catchUps, runs)
	}
	f.svc.mu.Lock()
	_, stillUnknown := f.svc.unknown[item.ID]
	f.svc.mu.Unlock()
	if stillUnknown {
		t.Fatal("unknown marker was not cleared after reconciliation")
	}
	// A second markMissed must not replay the slot (cursor advanced, plan key).
	f.svc.markMissed(now)
	if agent.startCount() != 1 {
		t.Fatalf("missed slot replayed: %d starts", agent.startCount())
	}
}

// While liveness is unknown, normal scheduled ticks must neither dispatch a
// new round nor move the cursor.
func TestTickDefersWhileLivenessUnknown(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("未知状态长任务", func(it *Item) { it.CatchUp = true })
	now := f.clk.Now()
	old := f.seedRunningRound(item, "old-task", now.Add(-5*time.Minute))
	// The status read keeps failing for the whole test: liveness never becomes
	// known, no matter how often the reconcile goroutine retries.
	agent.setDrainErr("old-task", errors.New("persistent task-store failure"))

	f.svc.resume()
	for i := 1; i <= 3; i++ {
		f.svc.Tick(now.Add(time.Duration(i) * time.Minute))
	}
	got, _ := f.svc.Run(old.ID)
	if got.Status != RunRunning || agent.startCount() != 0 {
		t.Fatalf("unknown liveness ended the round or dispatched a duplicate: status=%s starts=%d",
			got.Status, agent.startCount())
	}
	f.svc.mu.Lock()
	cursor := f.svc.doc.Cursors[item.ID]
	f.svc.mu.Unlock()
	if !cursor.Equal(old.Plan) {
		t.Fatalf("cursor advanced while liveness unknown: %s -> %s", old.Plan, cursor)
	}
}

// A not-found observation is authoritative: the round fails as a terminal
// state and the missed slot is caught up once, with no retry marker left.
func TestResumeNotFoundIsTerminalAndCatchesUp(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) { o.Agent = agent })
	item := f.createWith("记录消失的任务", func(it *Item) { it.CatchUp = true })
	now := f.clk.Now()
	old := f.seedRunningRound(item, "gone-task", now.Add(-5*time.Minute))
	agent.setProbes("gone-task", []agentProbe{{err: os.ErrNotExist}})

	f.svc.resume()
	f.svc.markMissed(now)

	got, _ := f.svc.Run(old.ID)
	if got.Status != RunFailed || got.Error == "" {
		t.Fatalf("not-found round = %+v, want failed with a reason", got)
	}
	if agent.startCount() != 1 {
		t.Fatalf("catch-up starts = %d, want 1", agent.startCount())
	}
	f.svc.mu.Lock()
	_, unknown := f.svc.unknown[item.ID]
	heldBy := f.svc.inflight[item.ID]
	f.svc.mu.Unlock()
	if unknown {
		t.Fatalf("terminal not-found left an unknown marker: %v", unknown)
	}
	if heldBy == old.ID {
		t.Fatal("the failed old round still holds the concurrency slot")
	}
}

// When the retry proves the old task is still alive, no second round may
// start: the missed slot's catch-up is recorded as skipped against the held
// slot, and a normal watcher takes over until the task ends.
func TestResumeUnknownThenAliveSkipsCatchUpAndKeepsWatching(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("活着的长任务", func(it *Item) { it.CatchUp = true })
	now := f.clk.Now()
	old := f.seedRunningRound(item, "old-task", now.Add(-5*time.Minute))
	agent.setProbes("old-task", []agentProbe{
		{err: errors.New("transient failure")},
		{state: AgentState{}}, // still alive
		{state: AgentState{Ended: true, Outcome: "reported_done"}},
	})

	f.svc.resume()
	waitFor(t, "reconcile observed the alive task and recorded the skipped catch-up", func() bool {
		runs, _ := f.svc.Runs(item.ID, 10)
		for _, r := range runs {
			if r.Trigger == TriggerCatchUp && r.Status == RunSkipped {
				return true
			}
		}
		return false
	})
	f.svc.mu.Lock()
	_, unknown := f.svc.unknown[item.ID]
	f.svc.mu.Unlock()
	if unknown {
		t.Fatal("unknown marker was not cleared once the task proved alive")
	}
	if agent.startCount() != 0 {
		t.Fatalf("alive task must not start a catch-up round: %d starts", agent.startCount())
	}
	runs, _ := f.svc.Runs(item.ID, 10)
	var skippedCatchUp bool
	for _, r := range runs {
		if r.Trigger == TriggerCatchUp && r.Status == RunSkipped {
			skippedCatchUp = true
		}
	}
	if !skippedCatchUp {
		t.Fatalf("missed slot not recorded as skipped catch-up: %+v", runs)
	}
	// The watcher started by reconcile observes the later ended probe.
	waitFor(t, "watcher closed the still-alive round after it ended", func() bool {
		r, _ := f.svc.Run(old.ID)
		return r.Status == RunDone
	})
	if agent.startCount() != 0 {
		t.Fatalf("the original round was duplicated: %d starts", agent.startCount())
	}
}

// The steady-state watcher must also survive more than five consecutive read
// failures (the old threshold) instead of failing the round and freeing the
// slot; it closes the round normally when the reads recover.
func TestWatcherRetriesThroughPersistentReadFailures(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("抖动的长任务", func(*Item) {})
	now := f.clk.Now()
	f.svc.Tick(now.Add(time.Minute)) // starts task-1 and its watcher
	if agent.startCount() != 1 {
		t.Fatalf("round did not start: %d", agent.startCount())
	}
	var probes []agentProbe
	for i := 0; i < 8; i++ { // well beyond the old five-strike threshold
		probes = append(probes, agentProbe{err: errors.New("transient status failure")})
	}
	probes = append(probes, agentProbe{state: AgentState{Ended: true, Outcome: "reported_done"}})
	// The watcher goroutine started by the Tick above is already polling, so the
	// script must go through the mutex instead of writing the map directly.
	agent.setProbes("task-1", probes)

	// A later slot must be skipped while the round stays running.
	f.svc.Tick(now.Add(2 * time.Minute))
	waitFor(t, "round finished after the status reads recovered", func() bool {
		runs, _ := f.svc.Runs(item.ID, 10)
		for _, r := range runs {
			if r.TaskID == "task-1" && r.Status == RunDone {
				return true
			}
		}
		return false
	})
	if agent.startCount() != 1 {
		t.Fatalf("read failures released the slot and started a duplicate: %d", agent.startCount())
	}
	if agent.statusCalls("task-1") < 8 {
		t.Fatalf("watcher did not keep retrying: %d status calls", agent.statusCalls("task-1"))
	}
}

// Shell rounds get the same guarantee: a transient ptyd read failure keeps
// the round and its slot until an authoritative Alive:false answer arrives.
func TestResumeShellUnknownStatusKeepsSlot(t *testing.T) {
	agent := newScriptedStatusAgent()
	shell := newScriptedShell()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.Shell = shell
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("Shell 长任务", func(it *Item) {
		it.Mode, it.CLI, it.Autonomy, it.Prompt, it.Command = ModeShell, "", "", "", "./check.sh"
		it.CatchUp = true
	})
	now := f.clk.Now()
	oldRun := Run{ID: "old-shell-run", ItemID: item.ID, Plan: now.Add(-5 * time.Minute), Trigger: TriggerSchedule,
		Status: RunRunning, Started: now.Add(-5 * time.Minute), TerminalID: "old-term"}
	state := f.svc.doc.clone()
	state.Runs = append(state.Runs, oldRun)
	state.Cursors[item.ID] = oldRun.Plan
	if err := f.svc.saveLocked(state); err != nil {
		t.Fatal(err)
	}
	shell.setProbes("old-term", []shellProbe{
		{err: errors.New("ptyd temporarily unreachable")},
		{state: ShellState{}}, // authoritative: not alive, no exit code -> failed
	})

	f.svc.resume()
	got, _ := f.svc.Run(oldRun.ID)
	if got.Status != RunRunning {
		t.Fatalf("shell round changed to %s while its status was unreadable", got.Status)
	}
	if shell.startCount() != 0 {
		t.Fatalf("shell catch-up dispatched while liveness was unknown: %d", shell.startCount())
	}
	waitFor(t, "shell round settled after the read recovered", func() bool {
		r, _ := f.svc.Run(oldRun.ID)
		return r.Status == RunFailed
	})
	waitFor(t, "shell catch-up started once", func() bool { return shell.startCount() == 1 })
}

// A round stuck in the unknown state stays visible to the user: the settings
// snapshot still lists it as a running last round and Running() keeps counting
// it, so an unreadable status can never hide the round from the page.
func TestUnknownRoundStaysVisibleInSnapshot(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("持续不可读的任务", func(it *Item) { it.CatchUp = true })
	now := f.clk.Now()
	old := f.seedRunningRound(item, "old-task", now.Add(-5*time.Minute))
	agent.setDrainErr("old-task", errors.New("persistent task-store failure"))

	f.svc.resume()
	// Let the reconcile goroutine retry at least once while the read keeps failing.
	time.Sleep(20 * time.Millisecond)

	if f.svc.Running() != 1 {
		t.Fatalf("unknown round not counted as running: %d", f.svc.Running())
	}
	snap := f.svc.Snapshot()
	if len(snap.Items) != 1 || snap.Items[0].LastRun == nil {
		t.Fatalf("snapshot lost the unknown round: %+v", snap.Items)
	}
	if got := snap.Items[0].LastRun; got.ID != old.ID || got.Status != RunRunning {
		t.Fatalf("last run = %+v, want the unknown round still running", got)
	}
}

// Undo preserves the probe and its slot. A Tick cannot consume the missed
// plans while the restored round's liveness is still unknown.
func TestUnknownRoundFinishesAfterDeleteRestore(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("删除后撤销的未知轮次", func(*Item) {})
	old := f.seedRunningRound(item, "old-task", f.clk.Now().Add(-5*time.Minute))
	agent.setDrainErr("old-task", errors.New("task store unavailable"))

	f.svc.resume()
	f.svc.markMissed(f.clk.Now())
	if err := f.svc.Delete(item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Restore(item.ID); err != nil {
		t.Fatal(err)
	}
	f.svc.Tick(f.clk.Now())
	if got := f.fileState().Cursors[item.ID]; !got.Equal(old.Plan) {
		t.Fatalf("undo let a tick advance an unresolved cursor to %v", got)
	}
	agent.setProbes("old-task", []agentProbe{{state: AgentState{Ended: true, Outcome: "reported_done"}}})

	waitFor(t, "restored unknown round finished", func() bool {
		r, _ := f.svc.Run(old.ID)
		return r.Status == RunDone
	})
	if held := f.inflightRun(item.ID); held != "" {
		t.Fatalf("finished restored round still holds slot: %q", held)
	}
	if runs := f.fileState().Runs; len(runs) != 2 || runs[1].Status != RunMissed || agent.startCount() != 0 {
		t.Fatalf("undo lost the missed slot: %+v", runs)
	}
}

// A permanent read failure has a bounded automatic retry budget. The round is
// not misreported as failed: it becomes explicitly unknown, releases its slot,
// and emits an actionable notice even for an item that silences result notices.
func TestPersistentStatusFailureReleasesSlotAsUnknown(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("永久不可读的轮次", func(it *Item) { it.Notify = NotifyOff })
	old := f.seedRunningRound(item, "old-task", f.clk.Now().Add(-5*time.Minute))
	agent.setDrainErr("old-task", errors.New("permanent task-store read failure"))

	f.svc.resume()
	waitFor(t, "unknown terminal state after bounded retries", func() bool {
		r, _ := f.svc.Run(old.ID)
		return r.Status == RunUnknown
	})
	got, _ := f.svc.Run(old.ID)
	if got.Finished == nil || !strings.Contains(got.Error, "状态未知") {
		t.Fatalf("unknown round is not an actionable finished state: %+v", got)
	}
	if f.svc.Running() != 0 || f.inflightRun(item.ID) != "" {
		t.Fatalf("unknown round still holds its slot: running=%d held=%q", f.svc.Running(), f.inflightRun(item.ID))
	}
	f.svc.mu.Lock()
	_, retrying := f.svc.unknown[item.ID]
	f.svc.mu.Unlock()
	if retrying {
		t.Fatal("retry marker survived the terminal unknown state")
	}
	var notice *Notice
	notices := f.svc.Notices()
	for i := range notices {
		if notices[i].RunID == old.ID {
			notice = &notices[i]
			break
		}
	}
	if notice == nil || !strings.Contains(notice.Title, "状态未知") || !strings.Contains(notice.Body, "argo task stop old-task") || notice.TaskID != old.TaskID {
		t.Fatalf("unknown round notice = %+v", notice)
	}
	next, err := f.svc.RunNow(item.ID)
	if err != nil || next.Status != RunRunning {
		t.Fatalf("slot was not reusable after unknown: run=%+v err=%v", next, err)
	}
}

type shellProbe struct {
	state ShellState
	err   error
}

type scriptedShell struct {
	mu     sync.Mutex
	starts []ShellSpec
	probes map[string][]shellProbe
}

func newScriptedShell() *scriptedShell {
	return &scriptedShell{probes: map[string][]shellProbe{}}
}

func (s *scriptedShell) Start(spec ShellSpec) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts = append(s.starts, spec)
	return fmt.Sprintf("term-%d", len(s.starts)), nil
}

func (s *scriptedShell) Status(id string) (ShellState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.probes[id]; len(q) > 0 {
		p := q[0]
		s.probes[id] = q[1:]
		return p.state, p.err
	}
	return ShellState{Alive: true}, nil
}

func (s *scriptedShell) Kill(id string) error { return nil }

func (s *scriptedShell) setProbes(id string, probes []shellProbe) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probes[id] = probes
}

func (s *scriptedShell) startCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.starts)
}

// Bug #29: reconcileUnknown runs while the daemon is live and must only run
// missed-slot bookkeeping for its own item, never marking unrelated due items
// as missed before the next Tick fires.
func TestReconcileUnknownDoesNotMarkUnrelatedItemMissed(t *testing.T) {
	cases := []struct {
		name      string
		probes    []agentProbe
		drainErr  error
		wantState RunStatus
	}{
		{
			name:      "ended",
			probes:    []agentProbe{{err: errors.New("transient")}, {state: AgentState{Ended: true, Outcome: "reported_done"}}},
			wantState: RunDone,
		},
		{
			name:      "gone",
			probes:    []agentProbe{{err: errors.New("transient")}, {err: os.ErrNotExist}},
			wantState: RunFailed,
		},
		{
			name:      "alive",
			probes:    []agentProbe{{err: errors.New("transient")}, {state: AgentState{Ended: false}}},
			wantState: RunRunning,
		},
		{
			name:      "exhausted",
			drainErr:  errors.New("permanent"),
			wantState: RunUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := newScriptedStatusAgent()
			f := newFixture(t, func(o *Options) {
				o.Agent = agent
				o.PollInterval = time.Millisecond
			})
			itemA := f.createWith("待对账任务A", func(it *Item) {
				it.Cron = "* * * * *"
				it.CatchUp = false
			})
			itemB := f.createWith("无关定时任务B", func(it *Item) {
				it.Cron = "* * * * *"
				it.CatchUp = false
			})

			start := f.clk.Now()
			old := f.seedRunningRound(itemA, "old-task", start.Add(-5*time.Minute))
			// Seed B's cursor at start so nothing is missed at startup.
			f.svc.mu.Lock()
			st := f.svc.doc.clone()
			st.Cursors[itemB.ID] = start
			if err := f.svc.saveLocked(st); err != nil {
				f.svc.mu.Unlock()
				t.Fatal(err)
			}
			f.svc.mu.Unlock()

			if tc.drainErr != nil {
				agent.setDrainErr("old-task", tc.drainErr)
			} else {
				// Hold reconcileUnknown on transient failures until we advance the clock.
				agent.setDrainErr("old-task", errors.New("transient"))
			}

			f.svc.resume()
			f.svc.markMissed(start)

			// Advance wall clock to itemB's next scheduled minute before Tick runs.
			dueAt := start.Add(time.Minute)
			f.clk.Set(dueAt)

			if tc.drainErr == nil {
				agent.setProbes("old-task", tc.probes[1:])
				agent.setDrainErr("old-task", nil)
			}

			waitFor(t, "reconcileUnknown finished for itemA", func() bool {
				f.svc.mu.Lock()
				_, stillUnknown := f.svc.unknown[itemA.ID]
				f.svc.mu.Unlock()
				if tc.wantState == RunRunning {
					if stillUnknown {
						return false
					}
					// For alive, wait until itemA's missed slot has been recorded.
					runs, _ := f.svc.Runs(itemA.ID, 10)
					for _, r := range runs {
						if r.Status == RunMissed {
							return true
						}
					}
					return false
				}
				r, _ := f.svc.Run(old.ID)
				return !stillUnknown && r.Status == tc.wantState
			})

			// Unrelated itemB must NOT have been marked missed.
			runsB, err := f.svc.Runs(itemB.ID, 10)
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range runsB {
				if r.Status == RunMissed {
					t.Fatalf("unrelated itemB was falsely marked missed: %+v", r)
				}
			}
			for _, n := range f.svc.Notices() {
				if strings.Contains(n.Body, itemB.Name) {
					t.Fatalf("unrelated itemB appeared in missed notice: %+v", n)
				}
			}

			// The next live Tick must dispatch itemB normally.
			f.svc.Tick(dueAt)
			wantLive := RunRunning
			if tc.wantState == RunRunning {
				wantLive = RunSkipped // only a surviving target still owns the slot
			}
			runsA, err := f.svc.Runs(itemA.ID, 10)
			if err != nil || len(runsA) != 3 || runsA[1].Status != RunMissed || !runsA[1].Plan.Equal(start) ||
				!runsA[0].Plan.Equal(dueAt) || runsA[0].Status != wantLive || runsA[0].Trigger != TriggerSchedule {
				t.Fatalf("probe changed the startup cutoff: runs=%+v err=%v", runsA, err)
			}
			runsB, err = f.svc.Runs(itemB.ID, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(runsB) != 1 || runsB[0].Status != RunRunning {
				t.Fatalf("unrelated itemB did not run on Tick after reconcileUnknown: %+v", runsB)
			}
		})
	}
}

func TestStartupSkipsDispatchAfterClose(t *testing.T) {
	agent := newScriptedStatusAgent()
	f := newFixture(t, func(o *Options) {
		o.Agent = agent
		o.PollInterval = time.Millisecond
	})
	item := f.createWith("关闭后不补跑", func(it *Item) {
		it.Cron = "* * * * *"
		it.CatchUp = true
	})
	now := f.clk.Now()
	f.svc.mu.Lock()
	st := f.svc.doc.clone()
	st.Cursors[item.ID] = now.Add(-5 * time.Minute)
	if err := f.svc.saveLocked(st); err != nil {
		f.svc.mu.Unlock()
		t.Fatal(err)
	}
	f.svc.queueMissedLocked(now)
	f.svc.mu.Unlock()

	f.svc.Close()
	f.svc.resumeRounds()

	if agent.startCount() != 0 {
		t.Fatalf("startup dispatched %d starts after Close()", agent.startCount())
	}
	runs, _ := f.svc.Runs(item.ID, 10)
	if len(runs) != 0 {
		t.Fatalf("startup mutated runs after Close(): %+v", runs)
	}
}
