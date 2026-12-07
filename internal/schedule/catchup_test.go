package schedule

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// restart opens a second service on the same state file, as the next loomd.
func (f *fixture) restart() (*Service, *fakeAgent) {
	f.t.Helper()
	agent := newFakeAgent()
	svc, err := New(Options{StateFile: f.path, Now: f.clk.Now, TickInterval: time.Hour, PollInterval: time.Hour,
		Validate: fakeValidator{}, Agent: agent, Shell: newFakeShell()})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(svc.Close)
	return svc, agent
}

func (f *fixture) createWith(name string, edit func(*Item)) Item {
	f.t.Helper()
	it := agentItem(name)
	edit(&it)
	item := f.create(it)
	f.enable(item.ID)
	return item
}

// FT55-01: loomd was down 10:31–10:35. A catch-up item runs the 10:35 slot
// once; one notice lists every item that missed, except a silenced one; the
// next loomd neither repeats the catch-up nor the notice.
func TestRestartCatchesUpLatestMissedRoundOnce(t *testing.T) {
	f := newFixture(t)
	ci := f.createWith("每日 CI 巡检", func(it *Item) { it.CatchUp = true })
	weekly := f.createWith("周报", func(*Item) {})
	f.createWith("静默", func(it *Item) { it.CatchUp, it.Notify = true, NotifyOff })
	down := f.clk.Now().Add(5 * time.Minute)
	f.svc.markMissed(down)

	if f.agent.count() != 2 || f.agent.starts[0].Name != "定时 · 每日 CI 巡检" || f.agent.starts[0].Prompt != "检查一遍" {
		t.Fatalf("catch-up starts = %+v", f.agent.starts)
	}
	runs, _ := f.svc.Runs(ci.ID, 10)
	if len(runs) != 2 || runs[0].Trigger != TriggerCatchUp || !runs[0].Plan.Equal(down) || runs[0].TaskID != "task-1" ||
		runs[1].Status != RunMissed || runs[1].Summary != "错过 5 轮（最近计划 11-02 10:35），已补跑" {
		t.Fatalf("catch-up item runs = %+v", runs)
	}
	if runs, _ := f.svc.Runs(weekly.ID, 10); len(runs) != 1 || runs[0].Summary != "错过 5 轮（最近计划 11-02 10:35）" {
		t.Fatalf("plain item runs = %+v", runs)
	}
	notices := f.svc.Notices()
	if len(notices) != 1 || notices[0].Title != "2 个定时任务错过了" ||
		notices[0].Body != "每日 CI 巡检（10:35）错过 5 轮，已补跑；周报（10:35）错过 5 轮，未补跑" {
		t.Fatalf("notices = %+v", notices)
	}
	if got := f.fileState().Notices; len(got) != 1 || got[0].ID != notices[0].ID {
		t.Fatalf("missed notice not persisted for reconnecting pages: %+v", got)
	}

	svc2, agent2 := f.restart()
	// Both catch-up tasks finished while loomd was down again (failure level
	// and notify off: neither announces a clean finish).
	agent2.set("task-1", AgentState{Ended: true})
	agent2.set("task-2", AgentState{Ended: true})
	svc2.resume()
	svc2.markMissed(down.Add(30 * time.Second))
	svc2.Tick(down.Add(30 * time.Second))
	if agent2.count() != 0 || len(svc2.Notices()) != 1 {
		t.Fatalf("restart repeated the catch-up: starts %d notices %+v", agent2.count(), svc2.Notices())
	}
	// A clock rollback plus an edit can reset the cursor before the slot;
	// the plan key still refuses a second catch-up, duplicate RunMissed, or notice.
	svc2.mu.Lock()
	svc2.doc.Cursors[ci.ID] = down.Add(-5 * time.Minute)
	svc2.mu.Unlock()
	svc2.markMissed(down.Add(30 * time.Second))
	if agent2.count() != 0 {
		t.Fatalf("cursor reset repeated the catch-up: %d", agent2.count())
	}
	if runs, _ := svc2.Runs(ci.ID, 10); len(runs) != 2 {
		t.Fatalf("cursor reset appended duplicate missed run: %+v", runs)
	}
	if got := svc2.Notices(); len(got) != 1 {
		t.Fatalf("cursor reset appended false missed notice: %+v", got)
	}
}

// A failed ledger write dispatches nothing, announces nothing and leaves no
// temp file; the next start catches up exactly once.
func TestCatchUpWriteFailureRetriesOnNextStart(t *testing.T) {
	f := newFixture(t)
	f.createWith("每日 CI 巡检", func(it *Item) { it.CatchUp = true })
	ch, unsubscribe := f.svc.Subscribe(t.Context())
	defer unsubscribe()
	repair := f.breakSave()
	down := f.clk.Now().Add(5 * time.Minute)
	f.svc.markMissed(down)
	if f.agent.count() != 0 || len(f.svc.inflight) != 0 || len(f.svc.Notices()) != 0 || len(ch) != 0 {
		t.Fatalf("failed write still acted: starts %d inflight %v", f.agent.count(), f.svc.inflight)
	}
	repair()
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.path), ".scheduled-*")); len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
	f.svc.mu.Lock()
	err := f.svc.saveLocked(f.svc.doc) // the file as it was before the failed write
	f.svc.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	svc2, agent2 := f.restart()
	svc2.markMissed(down)
	if agent2.count() != 1 || len(svc2.Notices()) != 1 {
		t.Fatalf("retry: starts %d notices %+v", agent2.count(), svc2.Notices())
	}
}

// The round that was running when loomd stopped survived it: the catch-up is
// recorded as skipped instead of starting a second round of the same item.
func TestCatchUpSkipsWhileResumedRoundStillRuns(t *testing.T) {
	f := newFixture(t)
	item := f.createWith("每日 CI 巡检", func(it *Item) { it.CatchUp = true })
	now := f.clk.Now()
	state := f.svc.doc.clone()
	state.Runs = append(state.Runs, Run{ID: "run-1", ItemID: item.ID, Plan: now.Add(time.Minute), Trigger: TriggerSchedule,
		Status: RunRunning, Started: now, TaskID: "task-9"})
	state.Cursors[item.ID] = now.Add(time.Minute)
	if err := f.svc.saveLocked(state); err != nil {
		t.Fatal(err)
	}
	f.agent.set("task-9", AgentState{}) // still working
	f.svc.resume()
	f.svc.markMissed(now.Add(5 * time.Minute))
	runs, _ := f.svc.Runs(item.ID, 10)
	if f.agent.count() != 0 || len(runs) != 3 || runs[0].Trigger != TriggerCatchUp || runs[0].Status != RunSkipped {
		t.Fatalf("starts %d runs %+v", f.agent.count(), runs)
	}
	if n := f.svc.Notices(); len(n) != 1 || !strings.Contains(n[0].Body, "错过 4 轮，上一轮仍在运行，未补跑") {
		t.Fatalf("notices = %+v", n)
	}
}

// FT55-02: loomd, not the page, decides whether a finished round is
// announced. Every round is recorded either way.
func TestNotifyLevelDecidesInLoomd(t *testing.T) {
	cases := []struct {
		name   string
		level  string
		shell  bool
		failed bool
		manual bool
		want   bool
	}{
		{"always shell ok", NotifyAlways, true, false, false, true},
		{"failure shell exit 0", NotifyFailure, true, false, false, false},
		{"failure shell exit 2", NotifyFailure, true, true, false, true},
		{"failure agent done", NotifyFailure, false, false, false, false},
		{"failure agent failed", NotifyFailure, false, true, false, true},
		{"off shell exit 2", NotifyOff, true, true, false, false},
		{"off manual round answers the click", NotifyOff, false, false, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
			item := f.createWith("巡检", func(it *Item) {
				if tc.shell {
					it.Mode, it.CLI, it.Autonomy, it.Prompt, it.Command = ModeShell, "", "", "", "./check.sh"
				}
				it.Notify = tc.level
			})
			if tc.manual {
				if _, err := f.svc.RunNow(item.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				f.svc.Tick(f.clk.Now().Add(time.Minute))
			}
			want := RunDone
			switch {
			case tc.shell:
				code := 0
				if tc.failed {
					code, want = 2, RunFailed
				}
				waitFor(t, "shell started", func() bool { return f.shell.count() == 1 })
				f.shell.set("term-1", ShellState{ExitCode: intp(code)})
			default:
				if tc.failed {
					want = RunFailed
				}
				waitFor(t, "task started", func() bool { return f.agent.count() == 1 })
				f.agent.set("task-1", AgentState{Ended: true, Failed: tc.failed, Outcome: "reported_done"})
			}
			waitFor(t, "round recorded", func() bool {
				runs, _ := f.svc.Runs(item.ID, 1)
				return len(runs) == 1 && runs[0].Status == want
			})
			if got := len(f.svc.Notices()) == 1; got != tc.want {
				t.Fatalf("notified = %v, want %v: %+v", got, tc.want, f.svc.Notices())
			}
		})
	}
}

func TestNotifyAndCatchUpFields(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	if item.Notify != NotifyFailure || item.CatchUp {
		t.Fatalf("new item = notify %q catchUp %v", item.Notify, item.CatchUp)
	}
	on, off := true, NotifyOff
	got, err := f.svc.Update(item.ID, Patch{CatchUp: &on, Notify: &off})
	if err != nil || !got.CatchUp || got.Notify != NotifyOff {
		t.Fatalf("update = %+v %v", got, err)
	}
	for _, bad := range []string{"", "sometimes"} { // "" exists only in version 1 files
		if _, err := f.svc.Update(item.ID, Patch{Notify: &bad}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("level %q err = %v", bad, err)
		}
	}
}

func TestMarkMissedSameDaemonRollbackNoDuplicateDispatchOrNotice(t *testing.T) {
	f := newFixture(t)
	ci := f.createWith("同进程补跑", func(it *Item) { it.CatchUp = true })
	plain := f.createWith("同进程普通", func(*Item) {})
	down := f.clk.Now().Add(5 * time.Minute)
	f.svc.markMissed(down)

	if f.agent.count() != 1 || len(f.svc.Notices()) != 1 {
		t.Fatalf("initial markMissed: starts=%d notices=%+v", f.agent.count(), f.svc.Notices())
	}
	// Finish the catch-up round so inflight is empty, then roll both cursors back
	// in the SAME daemon process without restarting.
	f.svc.mu.Lock()
	delete(f.svc.inflight, ci.ID)
	f.svc.doc.Cursors[ci.ID] = down.Add(-5 * time.Minute)
	f.svc.doc.Cursors[plain.ID] = down.Add(-5 * time.Minute)
	f.svc.mu.Unlock()

	f.svc.markMissed(down.Add(30 * time.Second))
	if f.agent.count() != 1 {
		t.Fatalf("same-daemon markMissed re-dispatched catch-up: starts=%d", f.agent.count())
	}
	if runs, _ := f.svc.Runs(ci.ID, 10); len(runs) != 2 {
		t.Fatalf("same-daemon markMissed duplicated ci runs: %+v", runs)
	}
	if runs, _ := f.svc.Runs(plain.ID, 10); len(runs) != 1 {
		t.Fatalf("same-daemon markMissed duplicated plain runs: %+v", runs)
	}
	if len(f.svc.Notices()) != 1 {
		t.Fatalf("same-daemon markMissed duplicated notice: %+v", f.svc.Notices())
	}

	// Rolling back again and running Tick must also refuse the already-seen slot.
	f.svc.mu.Lock()
	f.svc.doc.Cursors[ci.ID] = down.Add(-5 * time.Minute)
	f.svc.doc.Cursors[plain.ID] = down.Add(-5 * time.Minute)
	f.svc.mu.Unlock()
	f.svc.Tick(down.Add(30 * time.Second))
	if f.agent.count() != 1 {
		t.Fatalf("Tick after markMissed rollback re-dispatched: starts=%d", f.agent.count())
	}
}

func TestMarkMissedAfterTickRollbackSkipsAlreadySeenSlot(t *testing.T) {
	f := newFixture(t)
	ci := f.createWith("已跑过槽位", func(it *Item) { it.CatchUp = true })
	plan := f.clk.Now().Add(time.Minute)
	f.clk.Set(plan)
	f.svc.Tick(plan)
	if f.agent.count() != 1 {
		t.Fatalf("Tick did not dispatch: %d", f.agent.count())
	}
	f.svc.mu.Lock()
	delete(f.svc.inflight, ci.ID)
	f.svc.doc.Cursors[ci.ID] = plan.Add(-time.Minute)
	f.svc.mu.Unlock()

	f.svc.markMissed(plan.Add(30 * time.Second))
	if f.agent.count() != 1 {
		t.Fatalf("markMissed caught up an already-ticked slot: starts=%d", f.agent.count())
	}
	if runs, _ := f.svc.Runs(ci.ID, 10); len(runs) != 1 {
		t.Fatalf("markMissed recorded RunMissed for an already-ticked slot: %+v", runs)
	}
	if len(f.svc.Notices()) != 0 {
		t.Fatalf("markMissed emitted notice for an already-ticked slot: %+v", f.svc.Notices())
	}
	f.svc.mu.Lock()
	cur := f.svc.doc.Cursors[ci.ID]
	f.svc.mu.Unlock()
	if !cur.Equal(plan) {
		t.Fatalf("cursor not advanced past already-seen slot: got %v, want %v", cur, plan)
	}
}

func TestMarkMissedWriteFailureDoesNotPolluteSeenOnSameService(t *testing.T) {
	f := newFixture(t)
	ci := f.createWith("写失败重试", func(it *Item) { it.CatchUp = true })
	repair := f.breakSave()
	down := f.clk.Now().Add(5 * time.Minute)

	f.svc.markMissed(down)
	if f.agent.count() != 0 || len(f.svc.Notices()) != 0 {
		t.Fatalf("failed write acted: starts=%d notices=%+v", f.agent.count(), f.svc.Notices())
	}

	// Repair and retry on the SAME Service instance: s.seen must not have been
	// polluted by the failed write.
	repair()
	f.svc.markMissed(down)
	if f.agent.count() != 1 || len(f.svc.Notices()) != 1 {
		t.Fatalf("same-service retry after write failure failed: starts=%d notices=%+v", f.agent.count(), f.svc.Notices())
	}
	if runs, _ := f.svc.Runs(ci.ID, 10); len(runs) != 2 {
		t.Fatalf("retry runs = %+v", runs)
	}
}
