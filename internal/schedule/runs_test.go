package schedule

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func (f *fixture) inflightRun(itemID string) string {
	f.svc.mu.Lock()
	defer f.svc.mu.Unlock()
	return f.svc.inflight[itemID]
}

func findRun(runs []Run, id string) (Run, int) {
	var found Run
	n := 0
	for _, r := range runs {
		if r.ID == id {
			found, n = r, n+1
		}
	}
	return found, n
}

type hookedAgent struct {
	*fakeAgent
	afterStart   func()
	beforeStatus func()
}

func (a hookedAgent) Start(spec AgentSpec) (string, error) {
	id, err := a.fakeAgent.Start(spec)
	if a.afterStart != nil {
		a.afterStart()
	}
	return id, err
}

func (a hookedAgent) Status(id string) (AgentState, error) {
	if a.beforeStatus != nil {
		a.beforeStatus()
	}
	return a.fakeAgent.Status(id)
}

func TestStartupCutoffPrecedesResumeProbe(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("重启核对", func(*Item) {})
	boot := f.clk.Now()
	old := f.seedRunningRound(item, "old-task", boot.Add(-time.Minute))
	f.svc.Close()
	svc, agent := f.restart()
	agent.set(old.TaskID, AgentState{Ended: true})
	live := boot.Add(time.Minute)
	manual := make(chan error, 1)
	svc.opts.TickInterval = time.Millisecond
	svc.opts.Agent = hookedAgent{fakeAgent: agent, beforeStatus: func() {
		// Check the slot while the old target's probe is still in progress.
		_, err := svc.RunNow(item.ID)
		manual <- err
		f.clk.Set(live)
	}}
	svc.Start()
	waitFor(t, "first live slot recorded", func() bool {
		runs, _ := svc.Runs(item.ID, 1)
		return len(runs) == 1 && runs[0].Plan.Equal(live)
	})
	if err := <-manual; !errors.Is(err, ErrBusy) {
		t.Errorf("manual run during recovery probe = %v, want ErrBusy", err)
	}
	svc.Close()
	runs := f.fileState().Runs
	if len(runs) != 3 || runs[0].Status != RunDone || runs[1].Status != RunMissed || !runs[1].Plan.Equal(boot) ||
		runs[2].Status != RunRunning || !runs[2].Plan.Equal(live) || runs[2].Trigger != TriggerSchedule || agent.count() != 1 {
		t.Fatalf("resume probe swallowed a live slot: runs=%+v starts=%d", runs, agent.count())
	}
}

func TestTickRetriesTargetWriteBeforeRestart(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("跨重启巡检", func(it *Item) { it.CatchUp = true })
	var repair func()
	// The running round has been saved and launched. Only the write of its
	// returned task ID fails.
	f.svc.opts.Agent = hookedAgent{fakeAgent: f.agent, afterStart: func() { repair = f.breakSave() }}
	plan := f.clk.Now().Add(time.Minute)
	f.clk.Set(plan)
	f.svc.Tick(plan)
	if f.agent.count() != 1 || f.svc.Running() != 1 {
		t.Fatalf("starts=%d running=%d", f.agent.count(), f.svc.Running())
	}
	f.svc.Tick(plan)
	repair()
	if runs := f.fileState().Runs; len(runs) != 1 || runs[0].TaskID != "" || runs[0].Status != RunRunning {
		t.Fatalf("expected the last committed round without a target, got %+v", runs)
	}
	f.svc.reloadText() // the on-disk ledger still predates the target write
	f.svc.Tick(plan)   // no other change would force a write
	tries := f.saveTries()
	f.svc.Tick(plan)
	if runs := f.fileState().Runs; len(runs) != 1 || runs[0].TaskID != "task-1" || f.agent.count() != 1 || f.saveTries() != tries {
		t.Fatalf("target was not saved exactly once: runs=%+v starts=%d", runs, f.agent.count())
	}

	f.svc.Close()
	svc, agent := f.restart()
	agent.set("task-1", AgentState{})
	svc.resume()
	svc.markMissed(plan.Add(time.Minute))
	if runs, _ := svc.Runs(item.ID, 10); agent.count() != 0 || len(runs) != 3 || runs[0].Status != RunSkipped || runs[2].Status != RunRunning {
		t.Fatalf("restart lost running target: runs=%+v starts=%d", runs, agent.count())
	}
}

// Ledger trimming can leave the catch-up round without its paired missed
// record. After restart, that round still owns the same scheduled minute.
func TestTrimmedCatchUpBlocksLiveReplay(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("补跑", func(it *Item) { it.CatchUp = true })
	other := f.create(agentItem("其他"))
	plan := f.clk.Now().Add(time.Minute)
	f.svc.markMissed(plan)
	st := f.svc.doc.clone()
	for i := range 999 {
		st.Runs = append(st.Runs, Run{ID: fmt.Sprintf("manual-%d", i), ItemID: other.ID, Trigger: TriggerManual, Status: RunDone})
	}
	if err := f.svc.saveLocked(st); err != nil {
		t.Fatal(err)
	}
	f.svc.Close()
	svc, agent := f.restart()
	agent.set("task-1", AgentState{Ended: true})
	svc.resume()
	// The injected clock is back before the plan, and editing resets the cursor.
	cron := "31 * * * *"
	if _, err := svc.Update(item.ID, Patch{Cron: &cron}); err != nil {
		t.Fatal(err)
	}
	svc.Tick(plan)
	if runs, _ := svc.Runs(item.ID, 10); len(runs) != 1 || runs[0].Trigger != TriggerCatchUp || agent.count() != 0 {
		t.Fatalf("live tick replayed a trimmed catch-up: %+v", runs)
	}
}

// BG483-01: 1100 rounds of another item are recorded while a long round
// runs. The ledger trim drops only the oldest finished rounds, so the long
// round still ends with its result, frees the item, and the next slot runs.
func TestRunningRoundSurvivesLedgerTrim(t *testing.T) {
	f := newFixture(t)
	long := f.createWith("长任务", func(*Item) {})
	other := f.create(agentItem("每分钟检查"))
	now := f.clk.Now()
	f.svc.Tick(now.Add(time.Minute))
	runID := f.inflightRun(long.ID)
	if runID == "" {
		t.Fatal("round not started")
	}
	f.svc.mu.Lock()
	next := f.svc.doc.clone()
	for i := range 1100 {
		at := now.Add(time.Duration(i) * time.Second)
		next.Runs = append(next.Runs, Run{ID: fmt.Sprintf("o-%d", i), ItemID: other.ID, Trigger: TriggerManual, Status: RunDone, Started: at, Finished: &at})
	}
	err := f.svc.saveLocked(next)
	f.svc.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

	f.svc.finish(runID, RunDone, "CI 全绿", nil, now.Add(time.Hour))
	runs := f.fileState().Runs
	if r, n := findRun(runs, runID); n != 1 || r.Status != RunDone || r.Summary != "CI 全绿" {
		t.Fatalf("long round = %+v (%d records)", r, n)
	}
	if _, n := findRun(runs, "o-0"); len(runs) != 1000 || n != 0 {
		t.Fatalf("trim kept %d runs, oldest finished kept: %v", len(runs), n == 1)
	}
	f.svc.Tick(now.Add(2 * time.Minute))
	if f.svc.Running() != 1 || f.agent.count() != 2 {
		t.Fatalf("next slot after the trimmed round: running %d starts %d", f.svc.Running(), f.agent.count())
	}
}

// BG483-02: the result writes fail when a scheduled and a manual round end,
// and the retry in the next Tick fails once more. The results stay queued,
// are written exactly once by the Tick after the disk recovers, and that Tick
// frees both items: the scheduled one runs its due slot instead of skipping
// it, the manual one (nothing due) is left idle.
func TestFailedResultWriteIsRetriedByTick(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("巡检", func(it *Item) { it.Notify = NotifyAlways })
	ch, unsubscribe := f.svc.Subscribe(t.Context())
	defer unsubscribe()
	now := f.clk.Now()
	f.svc.Tick(now.Add(time.Minute))
	runID := f.inflightRun(item.ID)
	manual, err := f.svc.RunNow(f.create(agentItem("手动")).ID)
	if err != nil {
		t.Fatal(err)
	}

	repair := f.breakSave()
	f.svc.finish(runID, RunDone, "CI 全绿", nil, now.Add(90*time.Second))
	f.svc.finish(manual.ID, RunDone, "", nil, now.Add(90*time.Second))
	f.svc.Tick(now.Add(2 * time.Minute))
	repair()
	if r, _ := f.svc.Run(runID); r.Status != RunRunning || f.inflightRun(item.ID) != runID || len(ch) != 0 {
		t.Fatalf("failed writes changed state: %+v inflight %q notices %d", r, f.inflightRun(item.ID), len(ch))
	}

	f.svc.Tick(now.Add(3 * time.Minute))
	tries := f.saveTries()
	f.svc.Tick(now.Add(3 * time.Minute))
	if f.saveTries() != tries {
		t.Fatal("written result stayed queued: an idle Tick wrote again")
	}
	st := f.fileState()
	if r, n := findRun(st.Runs, runID); n != 1 || r.Status != RunDone || r.Summary != "CI 全绿" || !r.Finished.Equal(now.Add(90*time.Second)) {
		t.Fatalf("queued result = %+v (%d records)", r, n)
	}
	if r, n := findRun(st.Runs, manual.ID); n != 1 || r.Status != RunDone {
		t.Fatalf("queued manual result = %+v (%d records)", r, n)
	}
	saved, published := 0, 0
	for _, n := range st.Notices {
		if n.RunID == runID {
			saved++
		}
	}
	for len(ch) > 0 {
		if n := <-ch; n.RunID == runID {
			published++
		}
	}
	if saved != 1 || published != 1 {
		t.Fatalf("result notices: file %d published %d", saved, published)
	}
	if f.agent.count() != 3 || f.svc.Running() != 1 || f.inflightRun(item.ID) == runID {
		t.Fatalf("items not freed: starts %d running %d", f.agent.count(), f.svc.Running())
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.path), ".scheduled-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestClosePersistsRecoveredTargetBeforeRestart(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("停止后恢复", func(it *Item) { it.CatchUp = true })
	var repair func()
	f.svc.opts.Agent = hookedAgent{fakeAgent: f.agent, afterStart: func() { repair = f.breakSave() }}
	plan := f.clk.Now().Add(time.Minute)
	f.clk.Set(plan)
	f.svc.Tick(plan)
	if repair == nil || f.agent.count() != 1 {
		t.Fatalf("expected one dispatch before breaking target write, got %d", f.agent.count())
	}
	repair()
	if runs := f.fileState().Runs; len(runs) != 1 || runs[0].TaskID != "" {
		t.Fatalf("expected a committed reservation without its target: %+v", runs)
	}

	f.svc.Close() // Storage is writable again, but there is no intervening tick.
	f.clk.Set(plan.Add(time.Minute))
	svc, agent := f.restart()
	agent.set("task-1", AgentState{}) // The original target survived the restart.
	svc.resume()
	runs, err := svc.Runs(item.ID, 10)
	if err != nil || len(runs) != 3 || runs[0].Status != RunSkipped ||
		runs[2].Status != RunRunning || runs[2].TaskID != "task-1" || agent.count() != 0 {
		t.Fatalf("restart overlapped a surviving target: new starts=%d, runs=%+v, err=%v", agent.count(), runs, err)
	}
}
