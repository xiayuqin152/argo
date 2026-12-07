package schedule

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

type fakeValidator struct{ err error }

func (v fakeValidator) Resolve(_, _, dir string) (string, error) {
	if v.err != nil {
		return "", v.err
	}
	return dir, nil
}

type fakeAgent struct {
	mu      sync.Mutex
	starts  []AgentSpec
	status  map[string]AgentState
	err     error
	statusN int
}

func newFakeAgent() *fakeAgent { return &fakeAgent{status: map[string]AgentState{}} }

func (a *fakeAgent) Start(spec AgentSpec) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return "", a.err
	}
	a.starts = append(a.starts, spec)
	id := fmt.Sprintf("task-%d", len(a.starts))
	a.status[id] = AgentState{}
	return id, nil
}

func (a *fakeAgent) Status(id string) (AgentState, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.statusN++
	return a.status[id], nil
}

func (a *fakeAgent) set(id string, st AgentState) {
	a.mu.Lock()
	a.status[id] = st
	a.mu.Unlock()
}

func (a *fakeAgent) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.starts)
}

type fakeShell struct {
	mu     sync.Mutex
	starts []ShellSpec
	status map[string]ShellState
	kills  []string
	err    error
}

func newFakeShell() *fakeShell { return &fakeShell{status: map[string]ShellState{}} }

func (s *fakeShell) Start(spec ShellSpec) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", s.err
	}
	s.starts = append(s.starts, spec)
	id := fmt.Sprintf("term-%d", len(s.starts))
	s.status[id] = ShellState{Alive: true}
	return id, nil
}

func (s *fakeShell) Status(id string) (ShellState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status[id], nil
}

func (s *fakeShell) set(id string, st ShellState) {
	s.mu.Lock()
	s.status[id] = st
	s.mu.Unlock()
}

func (s *fakeShell) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.starts)
}

func (s *fakeShell) Kill(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.status[id]; ok {
		delete(s.status, id)
		s.kills = append(s.kills, id)
	}
	return nil
}

func (s *fakeShell) terminals() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.status)
}

func (s *fakeShell) killed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string{}, s.kills...)
}

type fixture struct {
	t     *testing.T
	clk   *clock
	agent *fakeAgent
	shell *fakeShell
	svc   *Service
	path  string
}

func newFixture(t *testing.T, opts ...func(*Options)) *fixture {
	t.Helper()
	dir := t.TempDir()
	clk := &clock{t: time.Date(2026, 11, 2, 10, 30, 0, 0, time.UTC)}
	agent, shell := newFakeAgent(), newFakeShell()
	o := Options{
		StateFile:    filepath.Join(dir, "scheduled_tasks.json"),
		Now:          clk.Now,
		TickInterval: time.Hour,
		PollInterval: time.Hour,
		Validate:     fakeValidator{},
		Agent:        agent,
		Shell:        shell,
	}
	for _, fn := range opts {
		fn(&o)
	}
	svc, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, clk: clk, agent: agent, shell: shell, svc: svc, path: o.StateFile}
	t.Cleanup(func() { svc.Close() })
	return f
}

func agentItem(name string) Item {
	return Item{Name: name, Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/work",
		Mode: ModeAgent, CLI: "fake", Autonomy: AutonomyReadonly, Prompt: "检查一遍"}
}

func (f *fixture) create(item Item) Item {
	f.t.Helper()
	created, err := f.svc.Create(item)
	if err != nil {
		f.t.Fatal(err)
	}
	return created
}

func (f *fixture) enable(id string) {
	f.t.Helper()
	enabled := true
	if _, err := f.svc.Update(id, Patch{Enabled: &enabled}); err != nil {
		f.t.Fatal(err)
	}
}

// scans is the number of calendar walks (cache fills) Tick has done.
func (f *fixture) scans() int {
	f.svc.mu.Lock()
	defer f.svc.mu.Unlock()
	return f.svc.nextScans
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("等待超时：%s", what)
}

// An enabled expression that can never match is rejected instead of spinning
// the calendar on every tick.
func TestNeverFiringCronIsRejected(t *testing.T) {
	f := newFixture(t)
	item := agentItem("永不触发")
	item.Cron = "0 0 31 2 *"
	created := f.create(item)
	enabled := true
	if _, err := f.svc.Update(created.ID, Patch{Enabled: &enabled}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "5 年内不会触发") {
		t.Fatalf("enable never-firing cron err = %v", err)
	}
	got, err := f.svc.Item(created.ID)
	if err != nil || got.Enabled {
		t.Fatalf("rejected item was saved as enabled: %+v %v", got, err)
	}
	// The same check applies when an already-enabled item is edited.
	regular := f.create(agentItem("正常"))
	f.enable(regular.ID)
	bad := "0 9 31 4,6,9,11 *"
	if _, err := f.svc.Update(regular.ID, Patch{Cron: &bad}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "5 年内不会触发") {
		t.Fatalf("edit to never-firing cron err = %v", err)
	}
}

// A leap-day expression is valid and fires on the leap day.
func TestLeapDayCronRuns(t *testing.T) {
	f := newFixture(t)
	f.clk.Set(time.Date(2028, 2, 28, 23, 59, 0, 0, time.UTC))
	item := agentItem("闰日")
	item.Cron = "0 0 29 2 *"
	created := f.create(item)
	f.enable(created.ID)
	f.svc.Tick(time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC))
	if f.agent.count() != 1 {
		t.Fatalf("leap-day schedule did not run: %d", f.agent.count())
	}
}

// Tick compares the clock with the cached next slot; a warm cache does no
// calendar walk. The counter proves it without any wall-clock assertion.
func TestTickUsesCachedNextSlot(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("每分钟"))
	f.enable(item.ID)
	now := f.clk.Now()
	f.svc.Tick(now.Add(10 * time.Second)) // fills the cache with 10:31
	warm := f.scans()
	if warm == 0 {
		t.Fatal("the first tick did not compute a next slot")
	}
	for i := 0; i < 5; i++ {
		f.svc.Tick(now.Add(time.Duration(11+i) * time.Second))
	}
	if got := f.scans(); got != warm {
		t.Fatalf("cached ticks rescanned the calendar: %d -> %d", warm, got)
	}
	if f.agent.count() != 0 {
		t.Fatalf("a cached tick dispatched early: %d", f.agent.count())
	}
	f.svc.Tick(now.Add(time.Minute))
	if got := f.scans(); got <= warm {
		t.Fatalf("the due tick did not recompute the next slot: %d -> %d", warm, got)
	}
	if f.agent.count() != 1 {
		t.Fatalf("the due tick did not run: %d", f.agent.count())
	}
}

func TestRunsBetweenSelectsTheWindow(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	f.enable(item.ID)
	plan := time.Date(2026, 11, 2, 10, 31, 0, 0, time.UTC)
	f.clk.Set(plan)
	f.svc.Tick(plan)
	runs := f.svc.RunsBetween(plan.Add(-time.Minute), plan.Add(time.Minute))
	if len(runs) != 1 || runs[0].ItemID != item.ID || runs[0].Status != RunRunning {
		t.Fatalf("runs = %#v", runs)
	}
	if got := f.svc.RunsBetween(plan.Add(time.Hour), plan.Add(2*time.Hour)); len(got) != 0 {
		t.Fatalf("outside window runs = %#v", got)
	}
}

func TestCreateDefaultsDisabledAndValidatesTarget(t *testing.T) {
	f := newFixture(t)
	item := agentItem("巡检")
	item.Enabled = true
	created := f.create(item)
	if created.Enabled {
		t.Fatal("new item must be disabled")
	}
	bad := newFixture(t, func(o *Options) { o.Validate = fakeValidator{err: errors.New("目录不在工作区")} })
	if _, err := bad.svc.Create(agentItem("坏目录")); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
}

// FT43-03: a scheduled Agent takes every task launcher level (the one list
// in model) and hands it to the launcher unchanged.
func TestAgentItemTakesEveryLauncherLevel(t *testing.T) {
	f := newFixture(t)
	for _, level := range model.AutonomyLevels {
		item := agentItem("档位 " + level)
		item.Autonomy = level
		created := f.create(item)
		if _, err := f.svc.RunNow(created.ID); err != nil {
			t.Fatalf("%s: %v", level, err)
		}
		if got := f.agent.starts[len(f.agent.starts)-1].Autonomy; got != level {
			t.Fatalf("%s started as %q", level, got)
		}
	}
	item := agentItem("坏档位")
	item.Autonomy = "shell"
	if _, err := f.svc.Create(item); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown level err = %v", err)
	}
}

func TestTickRunsOncePerPlanAndSurvivesClockRollback(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	f.enable(item.ID)
	now := f.clk.Now()
	f.svc.Tick(now.Add(time.Minute))
	if f.agent.count() != 1 {
		t.Fatalf("starts = %d", f.agent.count())
	}
	f.svc.Tick(now.Add(time.Minute))
	if f.agent.count() != 1 {
		t.Fatalf("duplicate trigger started another round: %d", f.agent.count())
	}
	f.clk.Set(now)
	f.svc.Tick(now.Add(-time.Hour))
	if f.agent.count() != 1 {
		t.Fatalf("clock rollback started another round: %d", f.agent.count())
	}
	snap := f.svc.Snapshot()
	if len(snap.Items) != 1 || snap.Items[0].NextRun == nil || !snap.Items[0].NextRun.Equal(now.Add(2*time.Minute)) {
		t.Fatalf("next run = %+v", snap.Items)
	}
}

func TestRunningRoundSkipsNextSlot(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("长任务"))
	f.enable(item.ID)
	now := f.clk.Now()
	f.svc.Tick(now.Add(time.Minute))
	f.svc.Tick(now.Add(2 * time.Minute))
	if f.agent.count() != 1 {
		t.Fatalf("concurrent round started: %d", f.agent.count())
	}
	runs, err := f.svc.Runs(item.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	var skipped bool
	for _, r := range runs {
		if r.Status == RunSkipped && r.Plan.Equal(now.Add(2*time.Minute)) {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("skip not recorded: %+v", runs)
	}
}

func TestMissedRoundsAreRecordedNotReplayedOnRestart(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	f.enable(item.ID)
	// The daemon was down from 10:30 (enable time) to 10:35.
	now := f.clk.Now().Add(5 * time.Minute)
	f.svc.markMissed(now)
	if f.agent.count() != 0 {
		t.Fatal("restart replayed a missed round")
	}
	runs, _ := f.svc.Runs(item.ID, 10)
	if len(runs) != 1 || runs[0].Status != RunMissed || !runs[0].Plan.Equal(now) {
		t.Fatalf("missed runs = %+v", runs)
	}
	// The next real slot still runs.
	f.svc.Tick(now.Add(time.Minute))
	if f.agent.count() != 1 {
		t.Fatal("next scheduled slot did not run")
	}
}

func TestResultIsRecordedAndNotified(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
	it := agentItem("巡检")
	it.Notify = NotifyAlways
	item := f.create(it)
	f.enable(item.ID)
	ch, unsubscribe := f.svc.Subscribe(t.Context())
	defer unsubscribe()
	f.svc.Tick(f.clk.Now().Add(time.Minute))
	waitFor(t, "task started", func() bool { return f.agent.count() == 1 })
	f.agent.set("task-1", AgentState{Ended: true, Outcome: "reported_done", Summary: "CI 全绿"})
	waitFor(t, "run finished", func() bool {
		runs, _ := f.svc.Runs(item.ID, 10)
		return len(runs) > 0 && runs[0].Status == RunDone
	})
	runs, _ := f.svc.Runs(item.ID, 10)
	if runs[0].TaskID != "task-1" || runs[0].Summary != "CI 全绿" || runs[0].Finished == nil {
		t.Fatalf("run = %+v", runs[0])
	}
	select {
	case n := <-ch:
		if n.RunID != runs[0].ID || n.TaskID != "task-1" || n.WS != "w" {
			t.Fatalf("notice = %+v", n)
		}
	case <-time.After(time.Second):
		t.Fatal("no completion notice")
	}
}

func TestRulesAreImplemented(t *testing.T) {
	f := newFixture(t)
	if _, err := f.svc.Create(Item{Name: "坏", Cron: "bad", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/x", Mode: ModeAgent, CLI: "fake", Prompt: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad cron err = %v", err)
	}
	if _, err := f.svc.Create(Item{Name: "坏", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/x", Mode: ModeShell}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("empty shell command err = %v", err)
	}
	shell := f.create(Item{Name: "脚本", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/x", Mode: ModeShell, Command: "echo ok"})
	if shell.Autonomy != "" || shell.Enabled {
		t.Fatalf("shell = %+v", shell)
	}
	if _, err := f.svc.Create(Item{Name: "混用", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/x", Mode: ModeShell, Command: "echo ok", CLI: "fake"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("mixed shell/agent err = %v", err)
	}
}

func TestResumeFinishesRoundsLeftRunning(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	f.enable(item.ID)
	now := f.clk.Now()
	run := Run{ID: "run-1", ItemID: item.ID, Plan: now.Add(time.Minute), Trigger: "schedule", Status: RunRunning, Started: now, TaskID: "task-1"}
	state := f.svc.doc.clone()
	state.Runs = append(state.Runs, run)
	state.Cursors[item.ID] = run.Plan // the round was committed together with its cursor
	if err := f.svc.saveLocked(state); err != nil {
		t.Fatal(err)
	}
	f.agent.set("task-1", AgentState{Ended: true, Summary: "上次跑完了"})
	f.svc.resume()
	runs, _ := f.svc.Runs(item.ID, 10)
	if len(runs) != 1 || runs[0].Status != RunDone || runs[0].Summary != "上次跑完了" {
		t.Fatalf("runs = %+v", runs)
	}
	// The recovered run is not replayed.
	f.svc.Tick(now.Add(time.Minute))
	if f.agent.count() != 0 {
		t.Fatal("recovered round replayed")
	}
}

func TestShellRunsInTerminalAndRecordsExit(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
	item := f.create(Item{Name: "巡检脚本", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/x", Mode: ModeShell, Command: "echo ok"})
	f.enable(item.ID)
	f.svc.Tick(f.clk.Now().Add(time.Minute))
	waitFor(t, "shell started", func() bool { return f.shell.count() == 1 })
	f.shell.set("term-1", ShellState{Alive: false, ExitCode: intp(0)})
	waitFor(t, "shell finished", func() bool {
		runs, _ := f.svc.Runs(item.ID, 10)
		return len(runs) > 0 && runs[0].Status == RunDone
	})
	runs, _ := f.svc.Runs(item.ID, 10)
	if runs[0].TerminalID != "term-1" || runs[0].TaskID != "" || runs[0].Summary != "退出码 0" {
		t.Fatalf("run = %+v", runs[0])
	}
}

func TestShellKeepsOnlyLatestTerminal(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
	item := f.create(Item{Name: "每小时巡检", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/x", Mode: ModeShell, Command: "echo ok"})
	f.enable(item.ID)
	now := f.clk.Now()
	for i := 1; i <= 3; i++ {
		f.svc.Tick(now.Add(time.Duration(i) * time.Minute))
		waitFor(t, fmt.Sprintf("round %d started", i), func() bool { return f.shell.count() == i })
		f.shell.set(fmt.Sprintf("term-%d", i), ShellState{Alive: false, ExitCode: intp(0)})
		waitFor(t, fmt.Sprintf("round %d finished", i), func() bool {
			runs, _ := f.svc.Runs(item.ID, 10)
			return len(runs) > 0 && runs[0].Status == RunDone
		})
	}
	if got := f.shell.terminals(); got != 1 {
		t.Fatalf("terminals = %d, want only the latest one", got)
	}
	if got := f.shell.killed(); len(got) != 2 || got[0] != "term-1" || got[1] != "term-2" {
		t.Fatalf("killed = %v", got)
	}
	runs, _ := f.svc.Runs(item.ID, 10)
	if len(runs) != 3 || runs[0].TerminalID != "term-3" || runs[1].TerminalID != "term-2" || runs[2].TerminalID != "term-1" {
		t.Fatalf("runs = %+v", runs)
	}
}

func TestSeenBlocksDuplicatePlanAfterCursorReset(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
	item := f.create(agentItem("巡检"))
	f.enable(item.ID) // cursor = 10:30
	first := f.clk.Now().Add(time.Minute)
	f.svc.Tick(first)
	waitFor(t, "first round started", func() bool { return f.agent.count() == 1 })
	f.agent.set("task-1", AgentState{Ended: true, Outcome: "reported_done", Summary: "ok"})
	waitFor(t, "first round finished", func() bool {
		runs, _ := f.svc.Runs(item.ID, 10)
		return len(runs) > 0 && runs[0].Status == RunDone
	})

	// The wall clock goes backwards and the user disables then enables the
	// item. Update resets the cursor to the current (earlier) time, putting an
	// already-recorded plan back in the cursor's future.
	f.clk.Set(f.clk.Now().Add(-30 * time.Minute))
	disabled, enabled := false, true
	if _, err := f.svc.Update(item.ID, Patch{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.Update(item.ID, Patch{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	f.svc.Tick(first)
	if f.agent.count() != 1 {
		t.Fatalf("the recorded plan %s was dispatched again after the cursor reset: %d starts", first, f.agent.count())
	}
}

func TestCorruptStateIsAnExplicitError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scheduled_tasks.json")
	// A bad item is not corrupt state: it stays in the file and is reported
	// as invalid (see TestEnabledNeverFiringItemIsInvalidInsteadOfFatal).
	if err := os.WriteFile(path, []byte(`{"version":1,"items":[{"id":"x","name":"坏","cron":"bad","projectId":"p","workspaceId":"w","dir":"/tmp","mode":"agent","autonomy":"readonly"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Options{StateFile: path})
	if err != nil {
		t.Fatalf("one bad item must not be fatal: %v", err)
	}
	svc.Close()
	if got := svc.Snapshot().Items; len(got) != 1 || !got[0].Invalid || got[0].InvalidReason == "" {
		t.Fatalf("bad item = %+v", got)
	}
	if err := os.WriteFile(path, []byte(`{oops`), 0600); err != nil {
		t.Fatal(err)
	}
	// D68: invalid JSON is set aside and reported, never silently used.
	svc, err = New(Options{StateFile: path})
	if err != nil {
		t.Fatal(err)
	}
	svc.Close()
	if q, _ := filepath.Glob(path + ".invalid-*"); len(q) != 1 {
		t.Fatalf("invalid JSON not quarantined: %v", q)
	}
}

func TestRunNowWorksWhileDisabledAndRejectsConcurrent(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	run, err := f.svc.RunNow(item.ID)
	if err != nil || run.Status != RunRunning || run.Trigger != "manual" {
		t.Fatalf("run = %+v err = %v", run, err)
	}
	if _, err := f.svc.RunNow(item.ID); !errors.Is(err, ErrBusy) {
		t.Fatalf("concurrent run err = %v", err)
	}
}

func TestRestartDoesNotReplayRecordedPlan(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scheduled_tasks.json")
	at := time.Date(2026, 11, 2, 10, 30, 0, 0, time.UTC)
	clk := &clock{t: at}
	agent := newFakeAgent()
	o := Options{StateFile: path, Now: clk.Now, TickInterval: time.Hour, PollInterval: time.Hour,
		Validate: fakeValidator{}, Agent: agent, Shell: newFakeShell()}
	svc, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	item, err := svc.Create(agentItem("巡检"))
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	if _, err := svc.Update(item.ID, Patch{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	svc.Tick(at.Add(time.Minute))
	if agent.count() != 1 {
		t.Fatalf("first round = %d", agent.count())
	}
	svc.Close()

	agent2 := newFakeAgent()
	o2 := o
	o2.Agent = agent2
	svc2, err := New(o2)
	if err != nil {
		t.Fatal(err)
	}
	defer svc2.Close()
	svc2.Tick(at.Add(time.Minute)) // same plan after a restart
	if agent2.count() != 0 {
		t.Fatalf("restart replayed the recorded plan: %d", agent2.count())
	}
}

func intp(v int) *int { return &v }

// A state file written by A can contain an enabled item whose cron never
// fires (0 0 31 2 *). A2 must start, leave the file untouched, list the item
// as invalid with the reason, and say so once through the notice channel.
func TestEnabledNeverFiringItemIsInvalidInsteadOfFatal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "scheduled_tasks.json")
	body := `{"version":2,"items":[{"id":"never","name":"二月三十一","cron":"0 0 31 2 *","projectId":"p","workspaceId":"w","dir":"/tmp","mode":"shell","command":"true","notify":"always","enabled":true,"created":"2026-11-01T00:00:00Z","updated":"2026-11-01T00:00:00Z"}],"runs":[],"cursors":{},"notices":[]}`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	svc, err := New(Options{StateFile: path, Now: func() time.Time { return at }, TickInterval: time.Hour, PollInterval: time.Hour, Validate: fakeValidator{}})
	if err != nil {
		t.Fatalf("one invalid item kept the daemon from starting: %v", err)
	}
	defer svc.Close()
	svc.Start()
	snap := svc.Snapshot()
	if len(snap.Items) != 1 {
		t.Fatalf("items = %+v", snap.Items)
	}
	item := snap.Items[0]
	if !item.Invalid || !strings.Contains(item.InvalidReason, "5 年内不会触发") {
		t.Fatalf("invalid item = %+v", item)
	}
	if item.NextRun != nil {
		t.Fatalf("invalid item still has nextRun %v", item.NextRun)
	}
	notices := svc.Notices()
	if len(notices) != 1 || !strings.Contains(notices[0].Title, "无效") ||
		!strings.Contains(notices[0].Body, "二月三十一") || !strings.Contains(notices[0].Body, "5 年内不会触发") {
		t.Fatalf("startup notice = %+v", notices)
	}
	svc.Tick(at.Add(time.Minute))
	if after, err := os.ReadFile(path); err != nil || string(after) != body {
		t.Fatalf("state file changed on load/tick: %q %v", after, err)
	}
	// Editing the cron to a reachable schedule makes the item valid again.
	if _, err := svc.Update("never", Patch{Cron: strp("0 9 * * *")}); err != nil {
		t.Fatalf("fix invalid cron: %v", err)
	}
	if got := svc.Snapshot().Items[0]; got.Invalid || got.NextRun == nil {
		t.Fatalf("fixed item = %+v", got)
	}
}

func strp(v string) *string { return &v }

func TestMissingProjectRootFailsRoundAndNotifies(t *testing.T) {
	f := newFixture(t)
	item := f.create(agentItem("巡检"))
	f.enable(item.ID)
	f.svc.opts.Validate = fakeValidator{err: errors.New("目录不存在")}
	plan := time.Date(2026, 11, 2, 10, 31, 0, 0, time.UTC)
	f.clk.Set(plan)
	f.svc.Tick(plan)
	if f.agent.count() != 0 {
		t.Fatalf("a missing target was dispatched: %d", f.agent.count())
	}
	runs, err := f.svc.Runs(item.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].Status != RunFailed || !strings.Contains(runs[0].Error, "目标目录不可用") {
		t.Fatalf("runs = %+v", runs)
	}
	notices := f.svc.Notices()
	if len(notices) != 1 || notices[0].RunID != runs[0].ID || !strings.Contains(notices[0].Title, "失败") {
		t.Fatalf("notices = %+v", notices)
	}
}

func TestShellTerminalDisappearingFailsTheRound(t *testing.T) {
	f := newFixture(t, func(o *Options) { o.PollInterval = time.Millisecond })
	item := f.create(Item{Name: "巡检脚本", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w", Dir: "/tmp/x", Mode: ModeShell, Command: "echo ok"})
	f.enable(item.ID)
	f.svc.Tick(f.clk.Now().Add(time.Minute))
	waitFor(t, "shell started", func() bool { return f.shell.count() == 1 })
	// ptyd restarted: the terminal no longer exists (Alive false, no exit code).
	f.shell.set("term-1", ShellState{})
	waitFor(t, "shell disappeared", func() bool {
		runs, _ := f.svc.Runs(item.ID, 10)
		return len(runs) > 0 && runs[0].Status == RunFailed
	})
	runs, _ := f.svc.Runs(item.ID, 10)
	if !strings.Contains(runs[0].Error, "没有退出码") {
		t.Fatalf("run = %+v", runs[0])
	}
}

func TestStartAndRunNowRaceWithClose(t *testing.T) {
	for i := 0; i < 40; i++ {
		dir := t.TempDir()
		path := filepath.Join(dir, "scheduled_tasks.json")
		at := time.Date(2026, 11, 2, 10, 30, 0, 0, time.UTC)
		clk := &clock{t: at}
		svc, err := New(Options{
			StateFile:    path,
			Now:          clk.Now,
			TickInterval: time.Millisecond,
			PollInterval: time.Millisecond,
			Validate:     fakeValidator{},
			Agent:        newFakeAgent(),
			Shell:        newFakeShell(),
		})
		if err != nil {
			t.Fatal(err)
		}
		var item Item
		if i%2 == 0 {
			item, err = svc.Create(agentItem("并发代理"))
		} else {
			item, err = svc.Create(Item{
				Name: "并发终端", Cron: "* * * * *", ProjectID: "p", WorkspaceID: "w",
				Dir: "/tmp/x", Mode: ModeShell, Command: "echo ok",
			})
		}
		if err != nil {
			t.Fatal(err)
		}
		gate := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-gate
			svc.Start()
		}()
		go func() {
			defer wg.Done()
			<-gate
			_, _ = svc.RunNow(item.ID)
		}()
		go func() {
			defer wg.Done()
			<-gate
			svc.Close()
		}()
		close(gate)
		wg.Wait()
		svc.Close()
	}
}

func TestSnapshotReusesNextSlotCacheWithoutMutating(t *testing.T) {
	f := newFixture(t)
	it := agentItem("缓存复用")
	it.Cron = "0 9 * * *"
	created := f.create(it)
	f.enable(created.ID)

	// Warm s.nexts via Tick at 10:30 UTC (next slot is tomorrow 09:00 UTC).
	cursor := f.clk.Now()
	f.svc.Tick(cursor)
	scansBefore := f.scans()
	if scansBefore == 0 {
		t.Fatal("expected Tick to warm s.nexts")
	}

	// Replace cached.at with a sentinel inside (cursor, tomorrow 09:00) so we can
	// prove Snapshot reuses s.nexts when expr, cursor, and Location match.
	sentinel := cursor.Add(2 * time.Hour)
	f.svc.mu.Lock()
	f.svc.nexts[created.ID] = nextSlot{expr: it.Cron, cursor: cursor, at: sentinel, ok: true}
	f.svc.mu.Unlock()

	// Case 1: now == cursor (!base.After(cursor)) -> returns copy of cached.at.
	snap1 := f.svc.Snapshot()
	if len(snap1.Items) != 1 || snap1.Items[0].NextRun == nil || !snap1.Items[0].NextRun.Equal(sentinel) {
		t.Fatalf("now==cursor NextRun = %v, want sentinel %v", snap1.Items[0].NextRun, sentinel)
	}
	// Mutating the returned pointer must not mutate the cache.
	*snap1.Items[0].NextRun = sentinel.Add(time.Hour)

	// Case 2: cursor < now < cached.at (base.After(cursor) && cached.at.After(base)) -> reuses cache.
	f.clk.Set(cursor.Add(time.Hour))
	snap2 := f.svc.Snapshot()
	if snap2.Items[0].NextRun == nil || !snap2.Items[0].NextRun.Equal(sentinel) {
		t.Fatalf("cursor<now<cached.at NextRun = %v, want sentinel %v", snap2.Items[0].NextRun, sentinel)
	}

	// Case 3: base >= cached.at -> falls back to Cron.Next without mutating s.nexts or s.nextScans.
	f.clk.Set(sentinel)
	snap3 := f.svc.Snapshot()
	wantReal := time.Date(2026, 11, 3, 9, 0, 0, 0, time.UTC)
	if snap3.Items[0].NextRun == nil || !snap3.Items[0].NextRun.Equal(wantReal) {
		t.Fatalf("now>=cached.at NextRun = %v, want %v", snap3.Items[0].NextRun, wantReal)
	}

	// Case 4: mismatched Location -> falls back without reusing UTC cache.
	locPlus8 := time.FixedZone("UTC+8", 8*3600)
	f.clk.Set(cursor.In(locPlus8))
	snap4 := f.svc.Snapshot()
	if snap4.Items[0].NextRun == nil || snap4.Items[0].NextRun.Location() != locPlus8 {
		t.Fatalf("mismatched location NextRun = %v, want location %v", snap4.Items[0].NextRun, locPlus8)
	}

	// Case 5: !cached.ok with !base.After(cursor) -> returns nil without mutating cache.
	f.clk.Set(cursor)
	f.svc.mu.Lock()
	f.svc.nexts[created.ID] = nextSlot{expr: it.Cron, cursor: cursor, ok: false}
	f.svc.mu.Unlock()
	if got := f.svc.Snapshot().Items[0].NextRun; got != nil {
		t.Fatalf("!cached.ok NextRun = %v, want nil", got)
	}

	// Verify Snapshot never mutated s.nextScans or overwrote s.nexts.
	if f.scans() != scansBefore {
		t.Fatalf("Snapshot mutated nextScans: %d -> %d", scansBefore, f.scans())
	}
	f.svc.mu.Lock()
	cached := f.svc.nexts[created.ID]
	f.svc.mu.Unlock()
	if cached.ok || !cached.cursor.Equal(cursor) {
		t.Fatalf("Snapshot mutated s.nexts: %+v", cached)
	}
}
