package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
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

// These tests stub the terminal and writer. No ptyd or HTTP listener is needed.
func newContinueServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{ctx: t.Context(), PTY: &ptyd.Client{Socket: filepath.Join(t.TempDir(), "absent.sock")}}
	s.agents, s.queue, s.continues = newAgentHub(s), newQueueHub(s), newContinueEngine(s)
	s.wakes = &terminalWakes{s: s, path: filepath.Join(t.TempDir(), "terminal-wakes.json")}
	t.Cleanup(s.agents.close)
	t.Cleanup(s.queue.close)
	t.Cleanup(s.continues.Close)
	return s
}

const (
	personaStopRecord = `{"type":"user","timestamp":"2026-11-01T10:00:01Z","uuid":"s","isMeta":true,"origin":{"kind":"peer","name":"Persona"},"message":{"role":"user","content":"<cross-session-message from-name=\"Persona\">The user pressed Stop on the phone. Stop what you were doing: do not go on with it, and do not start anything else. In one sentence, in the language of this conversation, say where you stopped, then wait for the user's next message.</cross-session-message>"}}`
	personaFailure    = `{"type":"assistant","timestamp":"2026-11-01T10:00:04Z","isApiErrorMessage":true,"message":{"role":"assistant","content":[{"type":"text","text":"API Error: 503 overloaded"}]}}`
)

func TestPersonaStopAutoContinue(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newContinueServer(t)
	c := s.continues
	if _, err := c.updateSettings(boolPtr(true), nil, boolPtr(true)); err != nil {
		t.Fatal(err)
	}
	info := ptyd.Info{ID: "term", WS: "ws", Alive: true}
	writes := stubContinue(t, info, nil, teamView{}, nil)
	oldTerm, old := resumeTerminal, resumeDeliver
	resumeTerminal = func(*Server, string) (ptyd.Info, error) { return info, nil }
	resumeDeliver = func(_ *Server, _, text string, _ bool) (DeliverResult, error) {
		*writes = append(*writes, text)
		return DeliverResult{Delivered: true}, nil
	}
	t.Cleanup(func() { resumeTerminal, resumeDeliver = oldTerm, old })

	const start = `{"type":"assistant","timestamp":"2026-11-01T10:00:00Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"todo","name":"TodoWrite","input":{"todos":[{"content":"verify","status":"pending"}]}}]}}` + "\n" + personaStopRecord + "\n"
	const next = `{"type":"assistant","timestamp":"2026-11-01T10:00:02Z","message":{"role":"assistant","stop_reason":"end_turn","content":"Stopped."}}
{"type":"user","timestamp":"2026-11-01T10:00:03Z","uuid":"next","message":{"role":"user","content":"go ahead"}}
`
	const done = `{"type":"assistant","timestamp":"2026-11-01T10:00:04Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Stopped."}]}}`
	for _, tc := range []struct {
		name     string
		end      string
		want     state.State
		send     bool
		lateStop bool
		queued   bool
	}{
		{name: "done", end: done, want: state.Done},
		{name: "error", end: personaFailure, want: state.Error},
		{name: "next-done", end: next + done, want: state.Done, send: true},
		{name: "next-error", end: next + personaFailure, want: state.Error, send: true},
		{name: "late-done", end: next + done, want: state.Done, lateStop: true},
		{name: "late-error", end: next + personaFailure, want: state.Error, lateStop: true},
		{name: "late-queued", end: next + personaFailure, want: state.Error, lateStop: true, queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := model.Manifest{ID: "phone-" + tc.name, Resume: true, Created: time.Now(), Profile: model.Profile{Engine: "claude"}, RootSessionID: "root", NativeHome: t.TempDir()}
			m.CWD = t.TempDir()
			m.Transcript = providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID)
			if err := os.MkdirAll(filepath.Dir(m.Transcript), 0700); err != nil {
				t.Fatal(err)
			}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			// Taking over an existing session replays the pre-launch transcript.
			if err := store.Write(m.ID, "runtime.json", model.Runtime{Started: m.Created}); err != nil {
				t.Fatal(err)
			}
			writeNativeTranscript(t, m.Transcript, start+tc.end)
			snap := providers.Load(m)
			now := time.Now()
			lead := snap.Agents[0]
			if len(snap.Warnings) != 0 || len(lead.Entries) == 0 || lead.Entries[0].NativeID != "s" {
				t.Fatalf("missing Persona Stop: entries=%+v warnings=%v", lead.Entries, snap.Warnings)
			}
			raw := state.Of(snap, time.Time{}, now)
			if raw.State != tc.want || raw.Interrupted || raw.State == state.Error && !raw.Upstream || !planUnfinished(lead.Plan) {
				t.Fatalf("fixture: state=%+v plan=%+v warnings=%v", raw, lead.Plan, snap.Warnings)
			}
			if raw.State == state.Error {
				ms := providers.ManualSession{Engine: m.Profile.Engine, ID: m.RootSessionID, Transcript: m.Transcript,
					PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())}
				u := &terminalUnmanaged{identity: ms.Identity(), Engine: ms.Engine, State: string(raw.State),
					Session: &unmanagedSession{Engine: ms.Engine, ID: ms.ID, Source: manualSessionSource(ms)}}
				native := &unmanagedNative{Session: ms, Snap: &snap}
				need, err := s.wakes.needsContinueObserve(info, u, native, localRetryDestination(u, native))
				current := terminalContinueCurrent(u, native, raw.At)
				want := tc.send || tc.lateStop
				if err != nil || need != want || current != want {
					t.Errorf("unmanaged retry: schedule=%v current=%v want=%v err=%v", need, current, want, err)
				}
			}
			var stopped bool
			if tc.lateStop {
				// The phone can stop Claude while the idle screen is being read.
				oldScreen := resumeScreen
				t.Cleanup(func() { resumeScreen = oldScreen })
				resumeScreen = func(*Server, string) (ptyd.Screen, error) {
					stop := strings.NewReplacer("10:00:01", "10:00:05", `"uuid":"s"`, `"uuid":"late"`).Replace(personaStopRecord)
					writeNativeTranscript(t, m.Transcript, start+tc.end, stop)
					stopped = true
					return idleScreen, nil
				}
			}
			if tc.queued {
				// An automatic error claim can also try the user's queued
				// messages. A paste awaiting permission must stay untouched.
				q, err := s.queue.get(m.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer s.queue.release(m.ID, q)
				q.mu.Lock()
				q.doc.Items = []queueItem{{ID: "draft", Text: "old message", Submit: true, Pasted: &pastedMark{At: now}}}
				q.mu.Unlock()
			}
			v := buildTeam(m, info.ID, snap, now, "")
			v.View = new(state.Tracker).Update(raw, now)
			v.evidenceAt = raw.At
			*writes = nil
			c.scheduleRetry(m.ID, time.Hour)
			c.evaluateView(info, m.ID, v)
			if tc.lateStop && !stopped {
				t.Fatal("automatic continuation did not inspect the screen")
			}
			wantWrites := 0
			if tc.send {
				wantWrites = 1
			}
			inputs, err := store.ReadAutoInputs(m.ID)
			if err != nil || len(*writes) != wantWrites || len(inputs) != wantWrites || c.retries[m.ID] != nil {
				t.Fatalf("send=%v: writes=%q auto=%+v retry=%v err=%v", tc.send, *writes, inputs, c.retries[m.ID] != nil, err)
			}
			if tc.want == state.Done {
				st, err := c.stateFor(m.ID)
				if err != nil || st.Plan.Sent != wantWrites || !tc.send && !tc.lateStop && !st.Plan.LastDoneAt.IsZero() {
					t.Fatalf("plan accounting after Stop: %+v err=%v", st.Plan, err)
				}
			}
			if !tc.send && !tc.lateStop && tc.want == state.Error {
				if res, err := s.claimResume(m.ID, resumeClaim{}); err != nil || !res.Sent || len(*writes) != 1 {
					t.Fatalf("manual resume after Stop: %+v err=%v", res, err)
				}
			}
		})
	}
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
	s := newContinueServer(t)
	c := s.continues
	if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
		t.Fatal(err)
	}
	testRun(t, "run1")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	writes := stubContinue(t, ptyd.Info{ID: "term1", Alive: true}, nil, doneView(t0, plan), nil)

	c.handleDone("ws1", "run1")
	if len(*writes) != 1 || (*writes)[0] != "上一轮在 "+s.userClock(t0, time.Now())+" 停下时计划还有 1 步没做完（不是我让你停的），请接着做计划里剩下的步骤" {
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
	advanceAutoResume(t, s.agents, "run1", time.Now().Add(-2*time.Minute))
	// No plan change: the second turn sends, the third stops without writing.
	team := doneView(t0.Add(time.Minute), plan)
	continueTeamView = func(*Server, string, string) (teamView, error) { return team, nil }
	c.handleDone("ws1", "run1")
	if len(*writes) != 2 {
		t.Fatalf("second turn writes = %d", len(*writes))
	}
	advanceAutoResume(t, s.agents, "run1", time.Now().Add(-2*time.Minute))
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
	c := newContinueServer(t).continues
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
	advanceAutoResume(t, c.s.agents, "run2", time.Now().Add(-2*time.Minute))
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
	c := newContinueServer(t).continues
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
	advanceAutoResume(t, c.s.agents, "run1", time.Now().Add(-2*time.Minute))
	if r := c.sendContinue("run1", teamView{}, sentence); r.Sent || r.Reason != "failed" || !strings.Contains(r.Message, "续跑记录未能写入") {
		t.Fatalf("unwritable record: %+v", r)
	}
	if len(typed) != 1 {
		t.Fatalf("typed without a record: %q", typed)
	}
}

func TestAgentContinueFastPathSkipsIPCAndPreservesErrorRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newContinueServer(t)
	c := s.continues
	testRun(t, "run-fast")
	plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
	t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)

	oldTerm, oldTeam, oldInput := continueTerminal, continueTeamView, continueInput
	oldScreen := resumeScreen
	t.Cleanup(func() {
		continueTerminal, continueTeamView, continueInput = oldTerm, oldTeam, oldInput
		resumeScreen = oldScreen
	})
	stubScreen(t, idleScreen, nil)

	var termCalls, teamCalls, writes int
	continueTerminal = func(*Server, string) (ptyd.Info, error) {
		termCalls++
		return ptyd.Info{ID: "term-fast", WS: "ws1", Alive: true}, nil
	}
	continueTeamView = func(*Server, string, string) (teamView, error) {
		teamCalls++
		return doneView(t0, plan), nil
	}
	continueInput = func(*Server, string, string) error {
		writes++
		return nil
	}

	// 1. Both switches off: handleDone makes zero IPC and cancels pending retry.
	c.scheduleRetry("run-fast", time.Hour)
	c.handleDone("ws1", "run-fast")
	if termCalls != 0 || teamCalls != 0 {
		t.Fatalf("disabled handleDone made IPC: term=%d team=%d", termCalls, teamCalls)
	}
	c.mu.Lock()
	_, hasRetry := c.retries["run-fast"]
	c.mu.Unlock()
	if hasRetry {
		t.Fatal("disabled handleDone with Errors=false did not cancel retry")
	}

	// 2. Plan=false, Errors=true: lagging handleDone makes zero IPC and MUST NOT
	// cancel an armed error retry.
	if _, err := c.updateSettings(boolPtr(false), nil, boolPtr(true)); err != nil {
		t.Fatal(err)
	}
	c.scheduleRetry("run-fast", time.Hour)
	c.handleDone("ws1", "run-fast")
	if termCalls != 0 || teamCalls != 0 {
		t.Fatalf("handleDone with Plan=false,Errors=true made IPC: term=%d team=%d", termCalls, teamCalls)
	}
	c.mu.Lock()
	_, hasRetry = c.retries["run-fast"]
	c.mu.Unlock()
	if !hasRetry {
		t.Fatal("lagging handleDone canceled error retry while Errors=true")
	}
	c.cancelRetry("run-fast")

	// 3. evaluateRun with both switches off skips IPC completely.
	if _, err := c.updateSettings(boolPtr(false), nil, boolPtr(false)); err != nil {
		t.Fatal(err)
	}
	c.evaluateRun("run-fast")
	if termCalls != 0 || teamCalls != 0 {
		t.Fatalf("evaluateRun with both switches off made IPC: term=%d team=%d", termCalls, teamCalls)
	}

	// 4. evaluateRun with Plan=true fetches terminal + teamView ONCE (not twice via handleDone).
	if _, err := c.updateSettings(boolPtr(true), nil, boolPtr(false)); err != nil {
		t.Fatal(err)
	}
	c.evaluateRun("run-fast")
	if termCalls != 2 || teamCalls != 1 || writes != 1 {
		// termCalls: 1 in evaluateRun + 1 inside sendContinue; teamCalls: 1 total (not 2!).
		t.Fatalf("evaluateRun IPC counts: term=%d team=%d writes=%d (want term=2, team=1, writes=1)", termCalls, teamCalls, writes)
	}

	// 5. Corrupt per-run state with Errors=true still proceeds to continueTeamView in evaluateRun.
	testRun(t, "run-corrupt")
	dir, err := store.Dir("run-corrupt")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, continueStateFile), []byte(`{"plan":`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.updateSettings(boolPtr(false), nil, boolPtr(true)); err != nil {
		t.Fatal(err)
	}
	termCalls, teamCalls = 0, 0
	continueTeamView = func(*Server, string, string) (teamView, error) {
		teamCalls++
		v := teamView{}
		v.State = state.Error
		return v, nil
	}
	c.evaluateRun("run-corrupt")
	if termCalls != 1 || teamCalls != 1 {
		t.Fatalf("evaluateRun with Errors=true and corrupt state skipped teamView: term=%d team=%d", termCalls, teamCalls)
	}
}

func TestAgentPollCoalescesPTYPingAndKeepsInterruptedAlive(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	now := time.Now().UTC()
	socket := filepath.Join(filepath.Dir(e.home), "coalesce-ping.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	pid := 200
	var terms []ptyd.Info
	var pingCount atomic.Int64
	lists := make(chan chan struct{})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				if _, _, err := ptyd.ReadFrame(conn); err != nil {
					return
				}
				mu.Lock()
				gen := pid
				mu.Unlock()
				if ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: gen}) != nil {
					return
				}
				_, b, err := ptyd.ReadFrame(conn)
				if err != nil {
					// Ping closes right after handshake.
					pingCount.Add(1)
					return
				}
				var req ptyd.Request
				if err := json.Unmarshal(b, &req); err != nil {
					return
				}
				mu.Lock()
				snap := append([]ptyd.Info(nil), terms...)
				mu.Unlock()
				if req.Op == "get" {
					resp := ptyd.Response{Error: "terminal not found"}
					for _, info := range snap {
						if info.ID == req.ID {
							resp = ptyd.Response{OK: true, Terminal: &info}
							break
						}
					}
					_ = ptyd.WriteJSON(conn, resp)
					return
				}
				ready := make(chan struct{})
				select {
				case lists <- ready:
				case <-stop:
					return
				}
				select {
				case <-ready:
					_ = ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminals: snap})
				case <-stop:
				}
			}()
		}
	}()
	closePTY := func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
		ln.Close()
		wg.Wait()
	}

	s := &Server{PTY: &ptyd.Client{Socket: socket}, WS: e.s.WS, ctx: e.s.ctx, timing: Timing{PollEvery: time.Hour}}
	s.loadEvery.Store(int64(time.Hour))
	s.agents, s.queue, s.continues, s.ends = newAgentHub(s), newQueueHub(s), newContinueEngine(s), newEndRecorder(s)
	s.trust = newTrustNotices()
	t.Cleanup(func() { s.agents.close(); closePTY(); s.bg.Wait() })

	// Create 3 exited runs + 1 interrupted-but-live run (4 runs needing confirmation).
	mkRun := func(id string, alive, interrupted bool) ptyd.Info {
		m := model.Manifest{Version: 1, ID: id, LaunchID: "L-" + id, WorkspaceID: "ws1", Profile: model.Profile{Name: "Fake", Engine: "claude"}, Demo: true}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(agentMeta{Run: id, Engine: "claude"})
		info := ptyd.Info{ID: "term-" + id, WS: "ws1", Alive: alive, Agent: meta}
		lead := model.Agent{ID: "lead-" + id, Status: model.Done, Interrupted: interrupted, Seen: now}
		snap := model.Snapshot{Revision: "rev-" + id, Agents: []model.Agent{lead}, ProcessExited: !alive}
		ready := make(chan struct{})
		close(ready)
		s.agents.mu.Lock()
		s.agents.runs[id] = &agentRun{
			manifest: m, loader: s.agents.teams.Loader(), snap: snap, loadedAt: time.Now(), ready: ready,
			marks: agentMarks{ExitMarked: !alive},
		}
		s.agents.mu.Unlock()
		return info
	}
	mu.Lock()
	terms = []ptyd.Info{
		mkRun("exited-1", false, false),
		mkRun("exited-2", false, false),
		mkRun("exited-3", false, false),
		mkRun("interrupted-live", true, true),
	}
	mu.Unlock()

	sub, cancel := s.agents.subscribe()
	defer cancel()

	// Release one poll tick.
	select {
	case ready := <-lists:
		close(ready)
	case <-time.After(5 * time.Second):
		t.Fatal("poll never listed")
	}

	// Wait until all 4 runs publish their initial event.
	published := map[string]bool{}
	deadline := time.After(5 * time.Second)
	for len(published) < 4 {
		select {
		case ev := <-sub.C:
			if ev.Run != "" {
				published[ev.Run] = true
			}
		case <-deadline:
			t.Fatalf("only published %v, want 4 runs", published)
		}
	}

	// Wait briefly for observePTYD right after the commit loop completes.
	for d := time.Now().Add(5 * time.Second); ; {
		s.ends.mu.Lock()
		aliveLaunch := s.ends.alive["interrupted-live"]
		s.ends.mu.Unlock()
		if aliveLaunch == "L-interrupted-live" {
			break
		}
		if time.Now().After(d) {
			t.Fatalf("interrupted-but-live run missing from ends.alive: got %q", aliveLaunch)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// All 4 confirmation-needing runs must have coalesced into exactly 1 PTY.Ping().
	if got := pingCount.Load(); got != 1 {
		t.Fatalf("PTY.Ping() count for 4 exited/interrupted runs = %d, want 1", got)
	}

	// Subsequent steady-state poll ticks with unchanged exited/interrupted runs
	// must emit 0 additional PTY.Ping() calls (UX-09).
	for i := 0; i < 2; i++ {
		s.agents.wakeSoon()
		select {
		case ready := <-lists:
			close(ready)
		case <-time.After(5 * time.Second):
			t.Fatalf("steady-state poll tick %d never listed", i+1)
		}
	}
	// Wait until the next list call blocks, proving both steady-state ticks completed.
	s.agents.wakeSoon()
	select {
	case ready := <-lists:
		close(ready)
	case <-time.After(5 * time.Second):
		t.Fatal("follow-up poll tick never arrived")
	}
	if got := pingCount.Load(); got != 1 {
		t.Fatalf("steady-state ticks emitted extra PTY.Ping() calls: got %d, want 1", got)
	}
}

func TestConcurrentHandleDoneViewReturnsDuplicateWithoutClobberingState(t *testing.T) {
	for _, tc := range []struct {
		name           string
		firstErr       error
		wantStatus     string
		wantSent       int
		wantLastDoneAt bool
	}{
		{
			name:           "first-succeeds",
			firstErr:       nil,
			wantStatus:     "sent",
			wantSent:       1,
			wantLastDoneAt: true,
		},
		{
			name:           "first-queued",
			firstErr:       errUserFirst{msg: "还有用户的排队消息"},
			wantStatus:     "queued",
			wantSent:       0,
			wantLastDoneAt: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if isolate(t) {
				return
			}
			s := newContinueServer(t)
			c := s.continues
			if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
				t.Fatal(err)
			}
			run := "run-dup-" + tc.name
			testRun(t, run)
			info := ptyd.Info{ID: "term-" + run, WS: "ws1", Alive: true}
			plan := &model.Plan{Items: []model.PlanItem{{Text: "a", Status: model.PlanPending}}, Done: 0, Total: 1}
			t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
			v := doneView(t0, plan)
			stubContinue(t, info, nil, v, nil)

			started := make(chan struct{})
			release := make(chan struct{})
			var writes atomic.Int32
			continueInput = func(_ *Server, _ string, _ string) error {
				if writes.Add(1) == 1 {
					close(started)
					<-release
					return tc.firstErr
				}
				return nil
			}

			// Arm a pending retry before the concurrent call so we can assert
			// the duplicate handleDoneView does not cancel it.
			c.scheduleRetry(run, time.Hour)

			firstDone := make(chan struct{})
			go func() {
				defer close(firstDone)
				c.handleDoneView(run, info, v)
			}()

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("first handleDoneView did not enter continueInput")
			}

			// Run the second concurrent handleDoneView while the first holds e.resuming.
			c.handleDoneView(run, info, v)

			// Duplicate must neither persist auto_continue.json nor cancel the pending retry.
			dir, err := store.Dir(run)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, continueStateFile)); !os.IsNotExist(err) {
				t.Fatalf("duplicate handleDoneView created %s: err=%v", continueStateFile, err)
			}
			stMid, err := c.stateFor(run)
			if err != nil {
				t.Fatal(err)
			}
			if stMid.Plan.Status != "" || !stMid.Plan.LastDoneAt.IsZero() {
				t.Fatalf("duplicate handleDoneView mutated state: %+v", stMid.Plan)
			}
			c.mu.Lock()
			_, hasRetry := c.retries[run]
			c.mu.Unlock()
			if !hasRetry {
				t.Fatal("duplicate handleDoneView canceled pending retry")
			}

			close(release)
			select {
			case <-firstDone:
			case <-time.After(3 * time.Second):
				t.Fatal("first handleDoneView did not finish")
			}

			if writes.Load() != 1 {
				t.Fatalf("continueInput calls = %d, want 1", writes.Load())
			}
			st, err := c.stateFor(run)
			if err != nil {
				t.Fatal(err)
			}
			if st.Plan.Status != tc.wantStatus || st.Plan.Sent != tc.wantSent {
				t.Fatalf("final state = %+v, want status=%q sent=%d", st.Plan, tc.wantStatus, tc.wantSent)
			}
			if tc.wantLastDoneAt {
				if !st.Plan.LastDoneAt.Equal(t0) {
					t.Fatalf("LastDoneAt = %v, want %v", st.Plan.LastDoneAt, t0)
				}
			} else if !st.Plan.LastDoneAt.IsZero() {
				t.Fatalf("LastDoneAt = %v, want zero", st.Plan.LastDoneAt)
			}
		})
	}
}

func TestContinueEngineDiskIOOutsideGlobalMu(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newContinueServer(t)
	c := s.continues
	if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
		t.Fatal(err)
	}

	runA, runB, runC, runD := "run-io-a", "run-io-b", "run-io-c", "run-io-d"
	for _, r := range []string{runA, runB, runC, runD} {
		testRun(t, r)
	}
	// Warm runA, runB, runD in c.states.
	if _, err := c.mutate(runA, func(st *continueState) { st.Plan.Sent = 1 }); err != nil {
		t.Fatal(err)
	}
	if _, err := c.mutate(runB, func(st *continueState) { st.Plan.Sent = 2 }); err != nil {
		t.Fatal(err)
	}
	if _, err := c.view(runD); err != nil {
		t.Fatal(err)
	}

	// 1. Pause mutate(runA) mid-write: cached view(runB), view(runA), mutate(runC),
	// and drop(runD) must all complete without blocking on c.mu.
	writeStarted := make(chan struct{})
	writeRelease := make(chan struct{})
	c.mu.Lock()
	c.writeStateFn = func(run, name string, value any) error {
		if run == runA {
			close(writeStarted)
			<-writeRelease
		}
		return store.Write(run, name, value)
	}
	c.mu.Unlock()

	mutADone := make(chan error, 1)
	go func() {
		_, err := c.mutate(runA, func(st *continueState) { st.Plan.Sent = 3 })
		mutADone <- err
	}()
	<-writeStarted

	otherDone := make(chan error, 1)
	go func() {
		vB, err := c.view(runB)
		if err != nil || vB.Plan.Sent != 2 {
			otherDone <- fmt.Errorf("view(runB) = %+v, %v", vB, err)
			return
		}
		vA, err := c.view(runA)
		if err != nil || vA.Plan.Sent != 1 {
			otherDone <- fmt.Errorf("cached view(runA) during write = %+v, %v (want pre-write Sent=1)", vA, err)
			return
		}
		if _, err := c.mutate(runC, func(st *continueState) { st.Plan.Sent = 4 }); err != nil {
			otherDone <- fmt.Errorf("mutate(runC) = %v", err)
			return
		}
		c.drop(runD)
		otherDone <- nil
	}()
	select {
	case err := <-otherDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("unrelated continueEngine calls blocked on global c.mu while mutate(runA) wrote to disk")
	}

	close(writeRelease)
	if err := <-mutADone; err != nil {
		t.Fatalf("mutate(runA) err: %v", err)
	}
	if vA, err := c.view(runA); err != nil || vA.Plan.Sent != 3 {
		t.Fatalf("view(runA) after mutate = %+v, %v", vA, err)
	}

	// 2. A failed write in mutate must not corrupt cached c.states[runA].
	c.mu.Lock()
	c.writeStateFn = func(run, name string, value any) error {
		return errors.New("simulated disk full")
	}
	c.mu.Unlock()
	if _, err := c.mutate(runA, func(st *continueState) { st.Plan.Sent = 99 }); err == nil {
		t.Fatal("expected mutate error on write failure")
	}
	if vA, err := c.view(runA); err != nil || vA.Plan.Sent != 3 {
		t.Fatalf("failed mutate corrupted cached state: %+v, %v", vA, err)
	}

	// 3. Pause updateSettings mid-write: cached view(runB) must not block on c.mu.
	setStarted := make(chan struct{})
	setRelease := make(chan struct{})
	c.mu.Lock()
	c.writeStateFn = nil
	c.writeSettingsFn = func(path string, value any) error {
		close(setStarted)
		<-setRelease
		return continueSettingsKind.Write(path, value)
	}
	c.mu.Unlock()

	updDone := make(chan error, 1)
	go func() {
		limit := 5
		_, err := c.updateSettings(nil, &limit, nil)
		updDone <- err
	}()
	<-setStarted

	viewBDone := make(chan error, 1)
	go func() {
		vB, err := c.view(runB)
		if err != nil || vB.Plan.Sent != 2 {
			viewBDone <- fmt.Errorf("view(runB) during updateSettings = %+v, %v", vB, err)
			return
		}
		viewBDone <- nil
	}()
	select {
	case err := <-viewBDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("view(runB) blocked while updateSettings wrote auto-continue.json")
	}
	close(setRelease)
	if err := <-updDone; err != nil {
		t.Fatalf("updateSettings err: %v", err)
	}
	c.mu.Lock()
	c.writeSettingsFn = nil
	c.mu.Unlock()

	// 4. drop(run) during in-flight loadState or mutate returns immediately and
	// prevents resurrecting the dropped entry into c.states.
	c.drop(runA)
	readStarted := make(chan struct{})
	readRelease := make(chan struct{})
	c.mu.Lock()
	c.readStateFn = func(run, name string, value any) error {
		if run == runA {
			close(readStarted)
			<-readRelease
		}
		return store.Read(run, name, value)
	}
	c.mu.Unlock()

	loadDone := make(chan error, 1)
	go func() {
		_, err := c.stateFor(runA)
		loadDone <- err
	}()
	<-readStarted
	c.drop(runA)
	close(readRelease)
	if err := <-loadDone; err != nil {
		t.Fatalf("stateFor(runA) err: %v", err)
	}
	c.mu.Lock()
	_, resurrectedRead := c.states[runA]
	c.readStateFn = nil
	c.mu.Unlock()
	if resurrectedRead {
		t.Fatal("dropped runA was resurrected into c.states by in-flight loadState")
	}

	dropWriteStarted := make(chan struct{})
	dropWriteRelease := make(chan struct{})
	c.mu.Lock()
	c.writeStateFn = func(run, name string, value any) error {
		if run == runA {
			close(dropWriteStarted)
			<-dropWriteRelease
		}
		return store.Write(run, name, value)
	}
	c.mu.Unlock()
	mutDropDone := make(chan error, 1)
	go func() {
		_, err := c.mutate(runA, func(st *continueState) { st.Plan.Sent = 4 })
		mutDropDone <- err
	}()
	<-dropWriteStarted
	c.drop(runA)
	close(dropWriteRelease)
	if err := <-mutDropDone; err != nil {
		t.Fatalf("mutate(runA) with concurrent drop err: %v", err)
	}
	c.mu.Lock()
	_, resurrectedWrite := c.states[runA]
	c.writeStateFn = nil
	c.mu.Unlock()
	if resurrectedWrite {
		t.Fatal("dropped runA was resurrected into c.states by in-flight mutate")
	}
}

func TestContinueEngineStatesBoundedWithoutPrune(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newContinueServer(t)
	c := s.continues
	c.mu.Lock()
	c.loaded = true
	c.settings = continueSettings{}.withDefaults()
	c.mu.Unlock()

	// Seed a retrying run and a hot run, then query well beyond maxContinueCachedStates
	// without running agentHub.poll or prune.
	const retryRun = "run-retrying"
	const hotRun = "run-hot"
	if _, err := c.view(retryRun); err != nil {
		t.Fatal(err)
	}
	c.scheduleRetry(retryRun, time.Hour)
	if _, err := c.view(hotRun); err != nil {
		t.Fatal(err)
	}

	total := maxContinueCachedStates + 200
	for i := range total {
		run := fmt.Sprintf("closed-run-%04d", i)
		if _, err := c.view(run); err != nil {
			t.Fatalf("view(%s): %v", run, err)
		}
		if i%100 == 0 {
			// Keep hotRun recently accessed.
			if _, err := c.view(hotRun); err != nil {
				t.Fatal(err)
			}
		}
		c.mu.Lock()
		n := len(c.states)
		c.mu.Unlock()
		if n > maxContinueCachedStates {
			t.Fatalf("c.states exceeded cap at %d: %d > %d", i, n, maxContinueCachedStates)
		}
	}

	c.mu.Lock()
	_, hasRetryRun := c.states[retryRun]
	_, hasHotRun := c.states[hotRun]
	_, hasCold0 := c.states["closed-run-0000"]
	finalLen := len(c.states)
	c.mu.Unlock()
	if finalLen != maxContinueCachedStates {
		t.Fatalf("len(c.states) = %d, want %d", finalLen, maxContinueCachedStates)
	}
	if !hasRetryRun {
		t.Fatal("run with active retry was evicted from c.states")
	}
	if !hasHotRun {
		t.Fatal("recently accessed hotRun was evicted from c.states")
	}
	if hasCold0 {
		t.Fatal("oldest idle run was not evicted from c.states")
	}
}

func TestAgentTeamViewReadsContinueAndTrustOutsideRunLock(t *testing.T) {
	if isolate(t) {
		return
	}
	s := newContinueServer(t)
	s.trust = newTrustNotices()
	s.loadEvery.Store(int64(time.Hour))
	s.continues.mu.Lock()
	s.continues.loaded = true
	s.continues.settings = continueSettings{}.withDefaults()
	s.continues.mu.Unlock()

	run := "run-team-outside-lock"
	m := model.Manifest{Version: 1, ID: run, LaunchID: "L1", WorkspaceID: "ws1", Profile: model.Profile{Name: "Fake", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	close(ready)
	entry := &agentRun{
		manifest: m,
		loader:   s.agents.teams.Loader(),
		snap:     model.Snapshot{Revision: "r1", Agents: []model.Agent{{ID: "lead", Status: model.Done, Seen: time.Now()}}},
		loadedAt: time.Now(),
		ready:    ready,
	}
	s.agents.mu.Lock()
	s.agents.runs[run] = entry
	s.agents.mu.Unlock()

	if err := store.Write(run, continueStateFile, &continueState{Plan: planContinueState{Sent: 2}}); err != nil {
		t.Fatal(err)
	}
	readStarted := make(chan struct{})
	readRelease := make(chan struct{})
	s.continues.mu.Lock()
	s.continues.readStateFn = func(id, name string, value any) error {
		if id == run {
			close(readStarted)
			<-readRelease
		}
		return store.Read(id, name, value)
	}
	s.continues.mu.Unlock()

	type teamRes struct {
		v   teamView
		err error
	}
	teamDone := make(chan teamRes, 1)
	go func() {
		v, err := s.agents.team(run, "")
		teamDone <- teamRes{v: v, err: err}
	}()

	select {
	case <-readStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("team() did not reach continues.view()")
	}

	// While continues.view(run) is blocked on disk I/O, entry.mu MUST already be unlocked.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := entry.mu.LockContext(ctx); err != nil {
		close(readRelease)
		t.Fatalf("entry.mu was still held while teamWithEvent called continues.view(): %v", err)
	}
	entry.mu.Unlock()

	close(readRelease)
	got := <-teamDone
	if got.err != nil || got.v.Continue.Plan.Sent != 2 {
		t.Fatalf("team() = %+v, %v (want Continue.Plan.Sent=2)", got.v.Continue, got.err)
	}

	// Verify trust.card(run) also executes after entry.mu is unlocked.
	s.continues.mu.Lock()
	s.continues.readStateFn = nil
	s.continues.mu.Unlock()
	s.trust.drop(run)
	dir, err := store.Dir(run)
	if err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(dir, trustNoticeFile)
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	trustTeamDone := make(chan teamRes, 1)
	go func() {
		v, err := s.agents.team(run, "")
		trustTeamDone <- teamRes{v: v, err: err}
		close(trustTeamDone)
	}()

	var writer *os.File
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		f, openErr := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if openErr == nil {
			writer = f
			break
		}
		time.Sleep(time.Millisecond)
	}
	if writer == nil {
		t.Fatal("team() never opened trust-notice.json FIFO inside trust.card()")
	}
	wroteTrust := false
	finishTrust := func() {
		if !wroteTrust {
			wroteTrust = true
			_, _ = writer.WriteString(`{"path":"/r","items":[{"kind":"hook","file":"/r/.claude/settings.json"}]}`)
			_ = writer.Close()
		}
	}
	t.Cleanup(func() {
		finishTrust()
		select {
		case <-trustTeamDone:
		case <-time.After(3 * time.Second):
		}
	})

	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	if err := entry.mu.LockContext(ctx2); err != nil {
		finishTrust()
		t.Fatalf("entry.mu was still held while teamWithEvent called trust.card(): %v", err)
	}
	entry.mu.Unlock()

	finishTrust()
	got2 := <-trustTeamDone
	if got2.err != nil || got2.v.TrustNotice == nil || got2.v.TrustNotice.Hooks != 1 {
		t.Fatalf("team() trust notice = %+v, %v", got2.v.TrustNotice, got2.err)
	}
}

func TestPlanContinueRespectsScheduleWakeup(t *testing.T) {
	t.Run("defers-while-wakeup-active-and-resumes-after", func(t *testing.T) {
		if isolate(t) {
			return
		}
		s := newContinueServer(t)
		c := s.continues
		if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
			t.Fatal(err)
		}
		const run = "run-schedule-wakeup"
		testRun(t, run)
		info := ptyd.Info{ID: "term-wakeup", WS: "ws1", Alive: true}
		plan := &model.Plan{
			Items: []model.PlanItem{
				{Text: "step 1", Status: model.PlanDone},
				{Text: "step 2", Status: model.PlanPending},
				{Text: "step 3", Status: model.PlanPending},
			},
			Done:  1,
			Total: 3,
		}
		t0 := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
		v := doneView(t0, plan)
		v.Wakeup = &wakeupView{At: t0.Add(5 * time.Minute), Prompt: "check build"}
		writes := stubContinue(t, info, nil, v, nil)

		c.scheduleRetry(run, time.Hour)
		c.handleDoneView(run, info, v)
		if len(*writes) != 0 {
			t.Fatalf("plan continuation preempted active wakeup: writes=%q", *writes)
		}
		c.mu.Lock()
		_, hasRetry := c.retries[run]
		c.mu.Unlock()
		if hasRetry {
			t.Fatal("active wakeup did not cancel armed retry timer")
		}
		st, err := c.stateFor(run)
		if err != nil {
			t.Fatal(err)
		}
		if st.Plan != (planContinueState{}) {
			t.Fatalf("active wakeup mutated continueState.Plan: %+v", st.Plan)
		}

		// Overdue wakeups also stay held (the stuck rule handles them).
		vOverdue := doneView(t0, plan)
		vOverdue.Wakeup = &wakeupView{At: t0.Add(-10 * time.Minute), Prompt: "check build", Overdue: true}
		c.scheduleRetry(run, time.Hour)
		c.handleDoneView(run, info, vOverdue)
		if len(*writes) != 0 {
			t.Fatalf("plan continuation preempted overdue wakeup: writes=%q", *writes)
		}
		c.mu.Lock()
		_, hasRetry = c.retries[run]
		c.mu.Unlock()
		if hasRetry {
			t.Fatal("overdue wakeup did not cancel armed retry timer")
		}
		st, err = c.stateFor(run)
		if err != nil {
			t.Fatal(err)
		}
		if st.Plan != (planContinueState{}) {
			t.Fatalf("overdue wakeup mutated continueState.Plan: %+v", st.Plan)
		}

		// A subsequent done turn without a scheduled wakeup resumes plan continuation normally.
		t1 := t0.Add(6 * time.Minute)
		vNext := doneView(t1, plan)
		continueTeamView = func(*Server, string, string) (teamView, error) { return vNext, nil }
		c.handleDoneView(run, info, vNext)
		if len(*writes) != 1 {
			t.Fatalf("subsequent done turn without wakeup writes = %d, want 1", len(*writes))
		}
		st, err = c.stateFor(run)
		if err != nil {
			t.Fatal(err)
		}
		if st.Plan.Sent != 1 || st.Plan.Status != "sent" || !st.Plan.LastDoneAt.Equal(t1) {
			t.Fatalf("plan state after resuming without wakeup = %+v", st.Plan)
		}
	})

	t.Run("real-claude-transcript-schedule-wakeup", func(t *testing.T) {
		if isolate(t) {
			return
		}
		s := newContinueServer(t)
		c := s.continues
		if _, err := c.updateSettings(boolPtr(true), nil, nil); err != nil {
			t.Fatal(err)
		}
		info := ptyd.Info{ID: "term-wake-claude", WS: "ws1", Alive: true}
		writes := stubContinue(t, info, nil, teamView{}, nil)

		m := model.Manifest{
			ID:            "run-wake-transcript",
			WorkspaceID:   "ws1",
			Resume:        true,
			Created:       time.Now().UTC().Add(-time.Minute),
			Profile:       model.Profile{Engine: "claude"},
			RootSessionID: "root-wake",
			NativeHome:    t.TempDir(),
			CWD:           t.TempDir(),
		}
		m.Transcript = providers.ClaudeTranscriptPath(m.NativeHome, m.CWD, m.RootSessionID)
		if err := os.MkdirAll(filepath.Dir(m.Transcript), 0700); err != nil {
			t.Fatal(err)
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		at := time.Now().UTC().Add(-5 * time.Second)
		stamp := func(d time.Duration) string { return at.Add(d).Format(time.RFC3339Nano) }
		writeNativeTranscript(t, m.Transcript,
			`{"type":"user","timestamp":"`+stamp(0)+`","uuid":"u1","message":{"role":"user","content":"run checks"}}`,
			`{"type":"assistant","timestamp":"`+stamp(time.Millisecond)+`","uuid":"a1","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"todo1","name":"TodoWrite","input":{"todos":[{"content":"build","status":"completed"},{"content":"deploy","status":"pending"}]}},{"type":"tool_use","id":"toolu_w","name":"ScheduleWakeup","input":{"delaySeconds":300,"prompt":"check build result","reason":"wait for build","noop":false}}]}}`,
			`{"type":"user","timestamp":"`+stamp(2*time.Millisecond)+`","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"todo1","content":"ok"},{"type":"tool_result","tool_use_id":"toolu_w","content":"Next wakeup scheduled for 12:05:00 (in 300s)."}]}}`,
			`{"type":"assistant","timestamp":"`+stamp(3*time.Millisecond)+`","uuid":"a2","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"Waiting 5 minutes for the build."}]}}`,
		)
		now := time.Now().UTC()
		snap := providers.Load(m)
		raw := state.Of(snap, time.Time{}, now)
		if raw.State != state.Done || raw.Interrupted || !planUnfinished(snap.Agents[0].Plan) {
			t.Fatalf("unexpected fixture state: state=%+v plan=%+v warnings=%v", raw, snap.Agents[0].Plan, snap.Warnings)
		}
		v := buildTeam(m, info.ID, snap, now, "")
		v.View = new(state.Tracker).Update(raw, now)
		v.evidenceAt = raw.At
		applyWakeup(&v, now)
		if v.Wakeup == nil {
			t.Fatalf("expected applyWakeup to set Wakeup on done turn: lastWake=%+v", v.lastWake)
		}

		c.scheduleRetry(m.ID, time.Hour)
		c.evaluateView(info, m.ID, v)
		if len(*writes) != 0 {
			t.Fatalf("evaluateView preempted real ScheduleWakeup: writes=%q", *writes)
		}
		c.mu.Lock()
		_, hasRetry := c.retries[m.ID]
		c.mu.Unlock()
		if hasRetry {
			t.Fatal("evaluateView with ScheduleWakeup did not cancel retry")
		}
		st, err := c.stateFor(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if st.Plan != (planContinueState{}) {
			t.Fatalf("evaluateView with ScheduleWakeup mutated state: %+v", st.Plan)
		}
	})
}
