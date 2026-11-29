package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestNewAgentEventIgnoresUnpublishedRawState(t *testing.T) {
	v := teamView{Revision: "same", View: state.View{State: state.Working}, observed: state.Result{State: state.Working}}
	working := newAgentEvent("run", "ws", v)
	// The tracker still shows working while the raw Done state is debounced.
	v.observed.State = state.Done
	settling := newAgentEvent("run", "ws", v)
	a, _ := json.Marshal(working)
	b, _ := json.Marshal(settling)
	if string(a) != string(b) {
		t.Fatalf("fixture changed the published event: %s -> %s", a, b)
	}
	if working != settling {
		t.Fatalf("identical published events compare unequal: %+v -> %+v", working, settling)
	}
	v.State = state.Done
	if working == newAgentEvent("run", "ws", v) {
		t.Fatal("a published state change compared equal")
	}
	// A rename can change the card without any transcript or state change.
	before := newAgentEvent("run", "ws", v)
	v.Title = "argo"
	renamed := newAgentEvent("run", "ws", v)
	if renamed.sameAs(before) || renamed.Title != "argo" {
		t.Fatalf("title-only change missing from event identity: %+v -> %+v", before, renamed)
	}
	sent := agentEventSent{}
	sent.record(before)
	if sent.duplicate(renamed) {
		t.Fatal("title-only change was dropped by event deduplication")
	}
}

func planRecord(second int, statuses ...string) string {
	todos := []any{}
	for i, s := range statuses {
		todos = append(todos, map[string]any{"content": "step " + string(rune('a'+i)), "status": s, "activeForm": "doing"})
	}
	line, _ := json.Marshal(map[string]any{"type": "assistant", "timestamp": time.Date(2026, 1, 1, 0, 0, second, 0, time.UTC).Format(time.RFC3339), "uuid": "u" + string(rune('a'+second)),
		"message": map[string]any{"role": "assistant", "stop_reason": "tool_use", "content": []any{map[string]any{"type": "tool_use", "id": "t" + string(rune('a'+second)), "name": "TodoWrite", "input": map[string]any{"todos": todos}}}}})
	return string(line) + "\n"
}

func TestBuildTeamCarriesLeadAndMemberPlans(t *testing.T) {
	t.Parallel()
	lead := model.Agent{ID: "root", Name: "Lead", Status: model.Active, Plan: model.NewPlan([]model.PlanItem{{Text: "a", Status: model.PlanDone}, {Text: "b", Status: model.PlanActive}}, time.Now())}
	member := model.Agent{ID: "m1", ParentID: "root", Name: "m1", Kind: "subagent", Status: model.Active, Plan: model.NewPlan([]model.PlanItem{{Text: "x", Status: model.PlanPending}}, time.Now())}
	snap := model.Snapshot{Agents: []model.Agent{lead, member}}
	v := buildTeam(model.Manifest{ID: "run", Profile: model.Profile{Engine: "claude"}}, "", snap, time.Now(), "")
	if v.Plan == nil || v.Plan.Total != 2 || v.Plan.Done != 1 {
		t.Fatalf("lead plan = %+v", v.Plan)
	}
	if len(v.Members) != 1 || v.Members[0].Plan == nil || v.Members[0].Plan.Total != 1 {
		t.Fatalf("member plan = %+v", v.Members)
	}
	if card := summarize(v); card.Plan != v.Plan {
		t.Fatalf("card plan = %+v", card.Plan)
	}
	raw, _ := json.Marshal(summarize(v))
	var out struct {
		Plan struct {
			Items []struct{ Text, Status string }
			Done  int
			Total int
		}
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Plan.Items[1].Status != "in_progress" || out.Plan.Total != 2 {
		t.Fatalf("card json = %s", raw)
	}
	// a run without a plan has no plan key
	bare := summarize(buildTeam(model.Manifest{ID: "run", Profile: model.Profile{Engine: "claude"}}, "", model.Snapshot{Agents: []model.Agent{{ID: "root"}}}, time.Now(), ""))
	if raw, _ := json.Marshal(bare); containsKey(raw, "plan") {
		t.Fatalf("a run without a plan carries one: %s", raw)
	}
}

func containsKey(raw []byte, key string) bool {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(raw, &m)
	_, ok := m[key]
	return ok
}

// A plan change is one event; an unchanged plan adds none.
func TestAgentEventsCarryPlanOnlyWhenItChanges(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{PollEvery: 20 * time.Millisecond})
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	bin := t.TempDir()
	fake := filepath.Join(bin, "fake-plan-agent")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nread ignored\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	m := model.Manifest{Version: 1, ID: "plan-run", Created: time.Now(), CWD: e.home, WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Name: "Fake", Command: "fake-plan-agent", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(e.home, "plan.jsonl")
	write := func(records ...string) {
		t.Helper()
		f, err := os.OpenFile(transcript, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, r := range records {
			if _, err := f.WriteString(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(planRecord(1, "in_progress", "pending", "pending"))
	if err := store.Write(m.ID, "binding.json", providers.Binding{SessionID: "root", Transcript: transcript}); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Fake", Engine: "claude"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "ws", CWD: e.home, Command: []string{fake}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })

	sub, cancel := e.s.agents.subscribe()
	defer cancel()
	next := func(wait time.Duration) *agentEvent {
		select {
		case ev := <-sub.C:
			return &ev
		case <-time.After(wait):
			return nil
		}
	}
	var seen *agentEvent
	for deadline := time.Now().Add(3 * time.Second); seen == nil || seen.PlanTotal == 0; {
		if time.Now().After(deadline) {
			t.Fatalf("no event with the plan, last = %+v", seen)
		}
		if ev := next(200 * time.Millisecond); ev != nil {
			seen = ev
		}
	}
	if seen.Run != m.ID || seen.PlanDone != 0 || seen.PlanTotal != 3 {
		t.Fatalf("first plan event = %+v", seen)
	}
	// Let the state settle, then about thirty polls see the same plan.
	for i := 0; next(300*time.Millisecond) != nil; i++ {
		if i > 20 {
			t.Fatal("events keep coming while nothing changes")
		}
	}
	if ev := next(600 * time.Millisecond); ev != nil {
		t.Fatalf("an unchanged plan pushed an event: %+v", ev)
	}
	write(planRecord(2, "completed", "in_progress", "pending"))
	for deadline := time.Now().Add(3 * time.Second); ; {
		if time.Now().After(deadline) {
			t.Fatal("the plan change pushed no event")
		}
		if ev := next(200 * time.Millisecond); ev != nil && ev.PlanDone == 1 && ev.PlanTotal == 3 {
			return
		}
	}
}

func TestAgentEventEmitsZeroPlanDoneWhenAPlanExists(t *testing.T) {
	t.Parallel()
	raw, err := json.Marshal(agentEvent{Run: "r", PlanDone: 0, PlanTotal: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !containsKey(raw, "planDone") || !containsKey(raw, "planTotal") {
		t.Fatalf("plan fields missing: %s", raw)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m["planDone"] != float64(0) || m["planTotal"] != float64(3) {
		t.Fatalf("event json = %s", raw)
	}
	raw, _ = json.Marshal(agentEvent{Run: "r", PlanDone: 2, PlanTotal: 3})
	var m2 map[string]any
	if err := json.Unmarshal(raw, &m2); err != nil || m2["planDone"] != float64(2) || m2["planTotal"] != float64(3) {
		t.Fatalf("nonzero plan json = %s", raw)
	}
	// No plan: both fields stay absent, as documented.
	raw, _ = json.Marshal(agentEvent{Run: "r"})
	if containsKey(raw, "planDone") || containsKey(raw, "planTotal") {
		t.Fatalf("a planless event carries plan fields: %s", raw)
	}
}

// FT29-03: the lead's last check reaches the team view and the card, with
// the files edited after it (one Changes entry per file, by its latest
// edit). Mutation: count every changed file, or drop it from the card → red.
func TestBuildTeamCarriesLastCheck(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 6, 1, 0, 0, 0, time.UTC)
	lead := model.Agent{ID: "root", Name: "Lead", Status: model.Active,
		LastCheck: &model.CheckRun{Command: "go test ./...", Label: "go test", OK: true, At: at},
		Changes:   []model.Change{{Path: "b.go", At: at.Add(2 * time.Minute)}, {Path: "a.go", At: at.Add(time.Minute)}, {Path: "old.go", At: at.Add(-time.Minute)}}}
	v := buildTeam(model.Manifest{ID: "run", Profile: model.Profile{Engine: "claude"}}, "", model.Snapshot{Agents: []model.Agent{lead}}, time.Now(), "")
	c := summarize(v).LastCheck
	if c == nil || c.Label != "go test" || !c.OK || c.EditsAfter != 2 || len(c.Edited) != 2 || c.Edited[0] != "b.go" {
		t.Fatalf("card lastCheck = %+v", c)
	}
	if v := buildTeam(model.Manifest{ID: "run", Profile: model.Profile{Engine: "claude"}}, "", model.Snapshot{Agents: []model.Agent{{ID: "root"}}}, time.Now(), ""); v.LastCheck != nil {
		t.Fatalf("no check, yet %+v", v.LastCheck)
	}
}
