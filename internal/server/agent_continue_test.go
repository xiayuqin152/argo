package server

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// stubContinue replaces the three boundaries the engine uses: the run's
// terminal, its team view and the PTY write.
func stubContinue(t *testing.T, info ptyd.Info, infoErr error, team teamView, teamErr error) *[]string {
	t.Helper()
	oldTerm, oldTeam, oldInput := continueTerminal, continueTeamView, continueInput
	oldScreen := resumeScreen
	var writes []string
	t.Cleanup(func() {
		continueTerminal, continueTeamView, continueInput = oldTerm, oldTeam, oldInput
		resumeScreen = oldScreen
	})
	continueTerminal = func(*Server, string) (ptyd.Info, error) { return info, infoErr }
	continueTeamView = func(*Server, string, string) (teamView, error) { return team, teamErr }
	continueInput = func(_ *Server, _ string, text string) error {
		writes = append(writes, text)
		return nil
	}
	stubScreen(t, idleScreen, nil)
	return &writes
}

func testRun(t *testing.T, id string) {
	t.Helper()
	if err := store.Create(model.Manifest{ID: id, WorkspaceID: "ws1", Profile: model.Profile{Name: "Fake", Engine: "claude"}}); err != nil {
		t.Fatal(err)
	}
}

func doneView(at time.Time, p *model.Plan) teamView {
	v := teamView{Plan: p}
	v.State = state.Done
	v.evidenceAt = at
	v.StateStartedAt = at
	return v
}

func TestDecidePlanContinuation(t *testing.T) {
	t.Parallel()
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanDone}, {Text: "b", Status: model.PlanPending}}, Done: 1, Total: 2}
	if d := decidePlanContinuation(planContinueState{}, nil, 3); d.Send || d.Stop {
		t.Fatalf("no plan: %+v", d)
	}
	finished := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanDone}}, Done: 1, Total: 1}
	if d := decidePlanContinuation(planContinueState{}, finished, 3); d.Send || d.Stop {
		t.Fatalf("finished plan: %+v", d)
	}
	first := decidePlanContinuation(planContinueState{}, plan, 3)
	if !first.Send || first.Sent != 0 || first.NoProgress != 0 || first.Signature == "" {
		t.Fatalf("first send: %+v", first)
	}
	// The same plan one turn later: one attempt without progress.
	st := planContinueState{Sent: 1, LastSignature: first.Signature}
	second := decidePlanContinuation(st, plan, 3)
	if !second.Send || second.NoProgress != 1 || second.Sent != 1 {
		t.Fatalf("second send: %+v", second)
	}
	// A second consecutive turn without progress stops before writing.
	st = planContinueState{Sent: 2, NoProgress: 1, LastSignature: first.Signature}
	stop := decidePlanContinuation(st, plan, 3)
	if stop.Send || !stop.Stop || !strings.Contains(stop.Reason, "计划未推进") {
		t.Fatalf("no-progress stop: %+v", stop)
	}
	// Progress (a new completed step) resets the count and the streak.
	progress := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanDone}, {Text: "b", Status: model.PlanDone}, {Text: "c", Status: model.PlanPending}}, Done: 2, Total: 3}
	d := decidePlanContinuation(planContinueState{Sent: 2, NoProgress: 1, LastSignature: first.Signature}, progress, 3)
	if !d.Send || d.Sent != 0 || d.NoProgress != 0 {
		t.Fatalf("progress did not reset: %+v", d)
	}
	// The configured ceiling stops.
	limit := decidePlanContinuation(planContinueState{Sent: 3, LastSignature: first.Signature}, plan, 3)
	if limit.Send || !limit.Stop || !strings.Contains(limit.Reason, "上限") {
		t.Fatalf("limit stop: %+v", limit)
	}
}

func TestPlanContinueCountsProgressAndStops(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	testRun(t, "run1")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	writes := stubContinue(t, ptyd.Info{ID: "term1", Alive: true}, nil, doneView(t0, plan), nil)

	c.handleDone("ws1", "run1")
	if len(*writes) != 1 || (*writes)[0] != "上一轮在 "+e.s.userClock(t0, time.Now())+" 停下时计划还有 1 步没做完（不是我让你停的），请接着做计划里剩下的步骤" {
		t.Fatalf("first stopped turn wrote %q", *writes)
	}
	st, _ := c.stateFor("run1")
	if st.Plan.Sent != 1 || st.Plan.Status != "sent" {
		t.Fatalf("state after first send: %+v", st.Plan)
	}
	// The same done evidence is not claimed twice.
	c.handleDone("ws1", "run1")
	if len(*writes) != 1 {
		t.Fatalf("the same stopped turn wrote again: %d", len(*writes))
	}
	// The run cooldown is shared with the v1.22 error resume; a test moves the
	// clock rather than waiting 60 seconds.
	advanceAutoResume(t, e.s.agents, "run1", time.Now().Add(-2*time.Minute))
	// No plan change: the second turn sends, the third stops without writing.
	team := doneView(t0.Add(time.Minute), plan)
	continueTeamView = func(*Server, string, string) (teamView, error) { return team, nil }
	c.handleDone("ws1", "run1")
	if len(*writes) != 2 {
		t.Fatalf("second turn writes = %d", len(*writes))
	}
	advanceAutoResume(t, e.s.agents, "run1", time.Now().Add(-2*time.Minute))
	team = doneView(t0.Add(2*time.Minute), plan)
	continueTeamView = func(*Server, string, string) (teamView, error) { return team, nil }
	c.handleDone("ws1", "run1")
	if len(*writes) != 2 {
		t.Fatalf("no-progress third turn wrote: %d", len(*writes))
	}
	st, _ = c.stateFor("run1")
	if st.Plan.Status != "stopped" || !strings.Contains(st.Plan.Reason, "计划未推进") {
		t.Fatalf("stopped state = %+v", st.Plan)
	}
}

func TestPlanContinueNeedsYouDoesNotConsume(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	_, _ = c.updateSettings(boolPtr(true), nil, nil)
	testRun(t, "run2")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	writes := stubContinue(t, ptyd.Info{ID: "term2", Alive: true}, nil, doneView(t0, plan), nil)
	stubScreen(t, ptyd.Screen{Lines: []string{"❯ draft"}, CursorX: 8, CursorY: 0}, nil)

	c.handleDone("ws1", "run2")
	st, _ := c.stateFor("run2")
	if len(*writes) != 0 || st.Plan.Sent != 0 || st.Plan.Status != "needs-you" {
		t.Fatalf("needs-you consumed an attempt: writes=%d state=%+v", len(*writes), st.Plan)
	}
	// Once the composer is empty the next stopped turn still has the full
	// allowance; needs-you did not advance the no-progress streak either.
	stubScreen(t, idleScreen, nil)
	continueTeamView = func(*Server, string, string) (teamView, error) {
		return doneView(t0.Add(time.Minute), plan), nil
	}
	advanceAutoResume(t, e.s.agents, "run2", time.Now().Add(-2*time.Minute))
	c.handleDone("ws1", "run2")
	st, _ = c.stateFor("run2")
	if len(*writes) != 1 || st.Plan.Sent != 1 || st.Plan.NoProgress != 0 {
		t.Fatalf("after needs-you: writes=%d state=%+v", len(*writes), st.Plan)
	}
}

func TestPlanStatePersists(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	testRun(t, "run3")
	if _, err := c.setOverride("run3", boolPtr(true), true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.mutate("run3", func(st *continueState) {
		st.Plan.Sent = 2
		st.Plan.NoProgress = 1
		st.Plan.Status = "sent"
	}); err != nil {
		t.Fatal(err)
	}
	// A new engine over the same state directory restores both the switch and
	// the counters after a loomd restart.
	c2 := newContinueEngine(e.s)
	if err := c2.loadSettings(); err != nil {
		t.Fatal(err)
	}
	st, err := c2.stateFor("run3")
	if err != nil || st.PlanOverride == nil || !*st.PlanOverride || st.Plan.Sent != 2 || st.Plan.NoProgress != 1 || st.Plan.Status != "sent" {
		t.Fatalf("restored state = %+v %v", st, err)
	}
}

func TestPlanStopNotifiesOnce(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	_, _ = c.updateSettings(boolPtr(true), nil, nil)
	testRun(t, "run4")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	_ = stubContinue(t, ptyd.Info{ID: "term4", Alive: true}, nil, doneView(t0, plan), nil)
	if _, err := c.mutate("run4", func(st *continueState) {
		st.Plan.Sent = 2
		st.Plan.NoProgress = 1
		st.Plan.LastSignature = planSignature(plan)
		st.Plan.LastDoneAt = t0
	}); err != nil {
		t.Fatal(err)
	}
	var notices []string
	e.s.ContinueNotice = func(ws, run, status, body string) { notices = append(notices, status+":"+body) }
	team := doneView(t0.Add(time.Minute), plan)
	continueTeamView = func(*Server, string, string) (teamView, error) { return team, nil }
	c.handleDone("ws1", "run4")
	if len(notices) != 1 || !strings.Contains(notices[0], "计划未推进") {
		t.Fatalf("stop notices = %q", notices)
	}
	// The same stopped turn never notifies twice.
	c.handleDone("ws1", "run4")
	if len(notices) != 1 {
		t.Fatalf("duplicate notices = %q", notices)
	}
}

func TestContinueAPI(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var st continueSettings
	e.api(http.MethodGet, "/api/agents/continue/settings", nil, &st)
	if st.Plan || st.PlanLimit != continuePlanDefaultLimit {
		t.Fatalf("default settings = %+v", st)
	}
	e.api(http.MethodPut, "/api/agents/continue/settings", map[string]any{"plan": true, "planLimit": 4}, &st)
	if !st.Plan || st.PlanLimit != 4 {
		t.Fatalf("updated settings = %+v", st)
	}
	// FT154-03: the answer carries the defaults, not the values just set.
	var view continueSettingsView
	e.api(http.MethodGet, "/api/agents/continue/settings", nil, &view)
	if !view.Plan || view.Defaults.Plan || view.Defaults.PlanLimit != continuePlanDefaultLimit {
		t.Fatalf("settings view = %+v", view)
	}
	if w := e.do(http.MethodPut, "/api/agents/continue/settings", map[string]any{"planLimit": 99}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid limit: %d %s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, "/api/agents/continue/settings", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("settings without token: %d", w.Code)
	}

	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	var cv continueView
	e.api(http.MethodGet, "/api/agents/"+run+"/continue", nil, &cv)
	if !cv.Plan.Enabled || cv.Plan.Limit != 4 {
		t.Fatalf("continue view = %+v", cv)
	}
	e.api(http.MethodPut, "/api/agents/"+run+"/continue", map[string]any{"plan": false}, &cv)
	if cv.Plan.Enabled || cv.Plan.Override == nil || *cv.Plan.Override {
		t.Fatalf("per-run override = %+v", cv.Plan)
	}
	// null clears the override and inherits the global value again.
	cv = continueView{}
	e.api(http.MethodPut, "/api/agents/"+run+"/continue", map[string]any{"plan": nil}, &cv)
	if !cv.Plan.Enabled || cv.Plan.Override != nil {
		t.Fatalf("cleared override = %+v", cv.Plan)
	}
	e.api(http.MethodPost, "/api/agents/"+run+"/continue/cancel", nil, &cv)
	if cv.Plan.Status != "stopped" {
		t.Fatalf("cancel status = %+v", cv.Plan)
	}
	if w := e.do(http.MethodGet, "/api/agents/nope/continue", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d", w.Code)
	}
}

// Cancel and both automatic stops (no progress, limit reached) are persisted
// for the plan version they stopped. A later done carrying the same plan must
// stay silent even when it is newer than the stop; only a changed signature is
// a new version and is evaluated again.
func TestStopHoldsForTheSamePlanVersion(t *testing.T) {
	for name, tc := range map[string]struct {
		sent   int
		reason string
	}{
		"cancel after a send":      {sent: 1, reason: "已取消自动续跑"},
		"cancel before any send":   {sent: 0, reason: "已取消自动续跑"},
		"stopped at the limit":     {sent: 3, reason: "已达到 3 次上限，已停止自动续跑"},
		"stopped without progress": {sent: 2, reason: "计划未推进，已停止自动续跑"},
	} {
		t.Run(name, func(t *testing.T) {
			if isolate(t) {
				return
			}
			e := newEnv(t)
			c := e.s.continues
			_, _ = c.updateSettings(boolPtr(true), nil, nil)
			run := "run-hold"
			testRun(t, run)
			plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
			sig := planSignature(plan)
			t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
			writes := stubContinue(t, ptyd.Info{ID: "term-hold", Alive: true}, nil, doneView(t0.Add(time.Minute), plan), nil)
			if _, err := c.mutate(run, func(st *continueState) {
				st.Plan.Sent = tc.sent
				st.Plan.NoProgress = 1
				st.Plan.LastSignature = sig
				st.Plan.LastDoneAt = t0
				st.Plan.Status = "stopped"
				st.Plan.Reason = tc.reason
				st.Plan.UpdatedAt = t0.Add(time.Second)
			}); err != nil {
				t.Fatal(err)
			}
			var notices []string
			e.s.ContinueNotice = func(ws, run, status, body string) { notices = append(notices, status+":"+body) }

			c.handleDone("ws1", run)
			if len(notices) != 0 {
				t.Fatalf("the stop notified again: %q", notices)
			}
			if len(*writes) != 0 {
				t.Fatalf("a new done of the stopped plan wrote %q", *writes)
			}
			st, err := c.stateFor(run)
			if err != nil {
				t.Fatal(err)
			}
			if st.Plan.Status != "stopped" || st.Plan.Reason != tc.reason || st.Plan.LastSignature != sig {
				t.Fatalf("the stop mark changed: %+v", st.Plan)
			}
		})
	}
}

// A changed plan signature is a new version: the stop mark is dropped and the
// switch evaluates from fresh counters, even after the limit was reached.
func TestChangedPlanReevaluatesAfterStop(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	_, _ = c.updateSettings(boolPtr(true), nil, nil)
	testRun(t, "run-revive")
	oldPlan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	newPlan := &model.Plan{Items: []model.PlanItem{
		{Text: "a", Status: model.PlanDone},
		{Text: "b", Status: model.PlanPending},
	}, Done: 1, Total: 2}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	writes := stubContinue(t, ptyd.Info{ID: "term-revive", Alive: true}, nil, doneView(t0.Add(time.Minute), newPlan), nil)
	if _, err := c.mutate("run-revive", func(st *continueState) {
		st.Plan.Sent = 3
		st.Plan.NoProgress = 1
		st.Plan.LastSignature = planSignature(oldPlan)
		st.Plan.LastDoneAt = t0
		st.Plan.Status = "stopped"
		st.Plan.Reason = "已达到 3 次上限，已停止自动续跑"
		st.Plan.UpdatedAt = t0.Add(time.Second)
	}); err != nil {
		t.Fatal(err)
	}
	var notices []string
	e.s.ContinueNotice = func(ws, run, status, body string) { notices = append(notices, status+":"+body) }

	c.handleDone("ws1", "run-revive")
	if len(*writes) != 1 {
		t.Fatalf("the new plan version wrote %d times", len(*writes))
	}
	st, err := c.stateFor("run-revive")
	if err != nil {
		t.Fatal(err)
	}
	if st.Plan.Status != "sent" || st.Plan.Sent != 1 || st.Plan.NoProgress != 0 || st.Plan.LastSignature != planSignature(newPlan) {
		t.Fatalf("state after a new version: %+v", st.Plan)
	}
	if len(notices) != 0 {
		t.Fatalf("re-evaluation notified a stop: %q", notices)
	}
}

// A cancel can land after an evaluation read a finished (or absent) plan but
// before that evaluation clears the state. The evaluation must not erase the
// explicit cancel: the stopped mark is newer than the done evidence it saw.
func TestCancelSurvivesAnEvaluationOfTheSameFinishedTurn(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	_, _ = c.updateSettings(boolPtr(true), nil, nil)
	testRun(t, "run-cancel")
	stubContinue(t, ptyd.Info{ID: "term-cancel", Alive: true}, nil, doneView(time.Time{}, nil), nil)
	if _, err := c.mutate("run-cancel", func(st *continueState) {
		st.Plan.Status = "stopped"
		st.Plan.Reason = "已取消自动续跑"
		st.Plan.UpdatedAt = time.Now().UTC()
	}); err != nil {
		t.Fatal(err)
	}
	c.handleDone("ws1", "run-cancel")
	st, err := c.stateFor("run-cancel")
	if err != nil {
		t.Fatal(err)
	}
	if st.Plan.Status != "stopped" {
		t.Fatalf("the evaluation dropped the cancel: %+v", st.Plan)
	}
	// A later turn carrying newer done evidence still makes the mark stale.
	stubContinue(t, ptyd.Info{ID: "term-cancel", Alive: true}, nil, doneView(time.Now().Add(time.Minute), nil), nil)
	c.handleDone("ws1", "run-cancel")
	st, _ = c.stateFor("run-cancel")
	if st.Plan.Status != "" {
		t.Fatalf("newer done evidence kept the stale cancel: %+v", st.Plan)
	}
}

func TestContinueSettingsPersist(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	var st continueSettings
	e.api(http.MethodPut, "/api/agents/continue/settings", map[string]any{"plan": true, "planLimit": 2}, &st)
	c2 := newContinueEngine(e.s)
	if err := c2.loadSettings(); err != nil {
		t.Fatal(err)
	}
	if got, err := c2.settingsSnapshot(); err != nil || !got.Plan || got.PlanLimit != 2 {
		t.Fatalf("restored settings = %+v", got)
	}
}

func boolPtr(v bool) *bool { return &v }

func TestCooldownDoesNotClaimAndRetries(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	_, _ = c.updateSettings(boolPtr(true), nil, nil)
	testRun(t, "run6")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	now := t0
	c.now = func() time.Time { return now }
	var pending func()
	var wait time.Duration
	oldAfter := c.after
	t.Cleanup(func() { c.after = oldAfter })
	c.after = func(d time.Duration, f func()) *continueTimer {
		wait, pending = d, f
		return &continueTimer{stop: func() bool { return true }}
	}
	writes := stubContinue(t, ptyd.Info{ID: "term6", Alive: true}, nil, doneView(t0, plan), nil)

	c.handleDone("ws1", "run6")
	if len(*writes) != 1 {
		t.Fatalf("first send: %d", len(*writes))
	}
	// 20 seconds later the agent stops again, still inside the 60s cooldown:
	// nothing is sent and this stopped turn must NOT be claimed.
	now = t0.Add(20 * time.Second)
	continueTeamView = func(*Server, string, string) (teamView, error) { return doneView(now, plan), nil }
	c.handleDone("ws1", "run6")
	if len(*writes) != 1 {
		t.Fatalf("cooldown wrote: %d", len(*writes))
	}
	st, _ := c.stateFor("run6")
	if !st.Plan.LastDoneAt.Equal(t0) {
		t.Fatalf("cooldown claimed the stopped turn: %+v", st.Plan)
	}
	if pending == nil || wait != 40*time.Second {
		t.Fatalf("retry not scheduled: pending=%v wait=%s", pending != nil, wait)
	}
	// At the end of the cooldown the deferred re-evaluation delivers the
	// second 「继续」.
	now = t0.Add(61 * time.Second)
	pending()
	if len(*writes) != 2 {
		t.Fatalf("retry did not send: %d", len(*writes))
	}
	st, _ = c.stateFor("run6")
	if st.Plan.Sent != 2 || st.Plan.LastDoneAt.Equal(t0) {
		t.Fatalf("retry state = %+v", st.Plan)
	}
}

func TestForgetDropsContinueStateAndRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	for i := 0; i < 50; i++ {
		run := fmt.Sprintf("run-%02d", i)
		testRun(t, run)
		if _, err := e.s.agents.entry(run); err != nil {
			t.Fatal(err)
		}
		if _, err := c.stateFor(run); err != nil {
			t.Fatal(err)
		}
		c.scheduleRetry(run, time.Hour)
	}
	c.mu.Lock()
	if len(c.states) != 50 || len(c.retries) != 50 {
		c.mu.Unlock()
		t.Fatalf("before forget: states=%d retries=%d", len(c.states), len(c.retries))
	}
	c.mu.Unlock()
	e.s.agents.forget(map[string]bool{})
	c.mu.Lock()
	states, retries := len(c.states), len(c.retries)
	c.mu.Unlock()
	if states != 0 || retries != 0 {
		t.Fatalf("after forget: states=%d retries=%d", states, retries)
	}
}

func TestCorruptAutoContinueSettingsAreVisible(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "auto-continue.json")
	if err := os.WriteFile(path, []byte(`{"plan":`), 0600); err != nil {
		t.Fatal(err)
	}
	// D68: the broken file is set aside (bytes kept, reported in
	// /api/health) and the settings read as the safe defaults.
	w := e.do(http.MethodGet, "/api/agents/continue/settings", nil, bearer)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"plan":false`) {
		t.Fatalf("corrupt settings: %d %s", w.Code, w.Body)
	}
	if q, _ := filepath.Glob(path + ".invalid-*"); len(q) != 1 {
		t.Fatalf("corrupt settings not set aside: %v", q)
	}
	// The engine still exposes valid defaults to cards (limit 3), never 0.
	v, _ := e.s.continues.view("no-such-run")
	if v.Plan.Limit != continuePlanDefaultLimit || v.Plan.Enabled {
		t.Fatalf("fallback view = %+v", v.Plan)
	}
}

func TestCorruptPerRunContinueStateIsVisible(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	run := term.Agent.Run
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, continueStateFile), []byte(`{"plan":`), 0600); err != nil {
		t.Fatal(err)
	}
	e.s.continues.drop(run) // force the next read from the corrupt file
	w := e.do(http.MethodGet, "/api/agents/"+run+"/continue", nil, bearer)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), continueStateFile) || !strings.Contains(w.Body.String(), "argo state restore runs") {
		t.Fatalf("corrupt continue state: %d %s", w.Code, w.Body)
	}
	// The card fallback stays usable and never reports limit 0.
	v, _ := e.s.continues.view(run)
	if v.Plan.Limit != continuePlanDefaultLimit {
		t.Fatalf("fallback view = %+v", v.Plan)
	}
}

// FT50-01: an automatic 续跑 is recorded (with its sentence, FT100-04)
// before it is typed; a failed write leaves no record, and a record that
// cannot be written types nothing.
func TestAutoContinueRecordsBeforeTyping(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	c := e.s.continues
	testRun(t, "run1")
	stubContinue(t, ptyd.Info{ID: "term1", Alive: true}, nil, teamView{}, nil)
	const sentence = "上一轮在 12:00 停下时计划还有 1 步没做完（不是我让你停的），请接着做计划里剩下的步骤"
	var typed []string
	fail := true
	continueInput = func(_ *Server, run, text string) error {
		list, err := store.ReadAutoInputs("run1")
		if err != nil || len(list) != len(typed)+1 || list[len(list)-1].Reason != model.AutoPlanContinue || list[len(list)-1].Text != sentence {
			t.Errorf("record at write time = %+v %v", list, err)
		}
		if run != "run1" || text != sentence {
			t.Errorf("write %q to %q", text, run)
		}
		if fail {
			return fmt.Errorf("pty write failed")
		}
		typed = append(typed, text)
		return nil
	}
	if r := c.sendContinue("run1", teamView{}, sentence); r.Sent || r.Reason != "failed" {
		t.Fatalf("failed write: %+v", r)
	}
	if list, err := store.ReadAutoInputs("run1"); err != nil || len(list) != 0 {
		t.Fatalf("a failed write left a record: %+v %v", list, err)
	}
	fail = false
	if r := c.sendContinue("run1", teamView{}, sentence); !r.Sent {
		t.Fatalf("retry: %+v", r)
	}
	if list, _ := store.ReadAutoInputs("run1"); len(list) != 1 || len(typed) != 1 {
		t.Fatalf("records %+v, typed %q", list, typed)
	}

	dir, _ := store.Dir("run1")
	if err := os.WriteFile(filepath.Join(dir, store.AutoInputsFile), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	advanceAutoResume(t, e.s.agents, "run1", time.Now().Add(-2*time.Minute))
	if r := c.sendContinue("run1", teamView{}, sentence); r.Sent || r.Reason != "failed" || !strings.Contains(r.Message, "续跑记录未能写入") {
		t.Fatalf("unwritable record: %+v", r)
	}
	if len(typed) != 1 {
		t.Fatalf("typed without a record: %q", typed)
	}
}
