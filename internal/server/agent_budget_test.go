package server

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// budgetTestRun writes a run manifest with the given budget.
func budgetTestRun(t *testing.T, ws string, b *model.Budget) model.Manifest {
	t.Helper()
	m := model.Manifest{Version: 1, ID: "budget-" + store.NewID(), WorkspaceID: ws,
		Profile: model.Profile{Name: "Fake", Engine: "claude"}, Budget: b}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestBudgetProgressMeasuresFreshTokensAndPricedCost(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	s := &Server{BudgetCost: func(model string, in, out, cacheRead, cacheWrite int64) (float64, string, bool) {
		if model != "priced" {
			return 0, "USD", false
		}
		return float64(in+out+cacheRead+cacheWrite) / 1e6 * 3, "USD", true
	}}
	usage := usageView{Model: "priced", Telemetry: &model.TelemetryUsage{
		Requests: 2, InputTokens: 100, OutputTokens: 50, CacheReadTokens: 1000, CacheCreationTokens: 25,
	}}
	b := &model.Budget{Minutes: 30, Tokens: 1000, Cost: 1, Since: now.Add(-31 * time.Minute)}
	v := s.budgetProgress(b, usage, now)
	if v == nil {
		t.Fatal("no budget view")
	}
	if v.ElapsedSeconds != 31*60 || !v.TokensKnown || v.TokensUsed != 175 || v.TokensTotal != 1175 {
		t.Fatalf("view = %+v", v)
	}
	if !v.CostKnown || v.CostUsed == nil || *v.CostUsed <= 0 {
		t.Fatalf("cost = %+v known=%v", v.CostUsed, v.CostKnown)
	}
	if strings.Join(v.Exceeded, ",") != model.BudgetMinutes {
		t.Fatalf("exceeded = %v (175 tokens and a priced cost are below their limits)", v.Exceeded)
	}

	// An unpriced model (or a CLI without live telemetry) has no amount at
	// all; the cost threshold is never compared with a fabricated zero, and
	// the view names why so the panel can say what will not fire.
	unpriced := s.budgetProgress(&model.Budget{Cost: 1}, usageView{Model: "other",
		Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 10}}, now)
	if unpriced.CostKnown || unpriced.CostUsed != nil || unpriced.CostUnknown != "noPrice" {
		t.Fatalf("unpriced cost = %+v known=%v", unpriced.CostUsed, unpriced.CostKnown)
	}
	if len(unpriced.Exceeded) != 0 {
		t.Fatalf("unpriced cost crossed: %v", unpriced.Exceeded)
	}
	noTelemetry := s.budgetProgress(&model.Budget{Cost: 1, Tokens: 1}, usageView{Model: "priced"}, now)
	if noTelemetry.TokensKnown || noTelemetry.CostKnown || len(noTelemetry.Exceeded) != 0 {
		t.Fatalf("unknown usage = %+v", noTelemetry)
	}
	if noTelemetry.CostUnknown != "noTokens" {
		t.Fatalf("cost unknown without live tokens = %q", noTelemetry.CostUnknown)
	}
	noModel := s.budgetProgress(&model.Budget{Cost: 1}, usageView{Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 10}}, now)
	if noModel.CostUnknown != "noModel" {
		t.Fatalf("cost unknown without a model = %q", noModel.CostUnknown)
	}
	noTable := (&Server{}).budgetProgress(&model.Budget{Cost: 1}, usageView{Model: "priced",
		Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 10}}, now)
	if noTable.CostUnknown != "noPriceTable" {
		t.Fatalf("cost unknown without a price table = %q", noTable.CostUnknown)
	}
}

// evaluateBudget is the poll's announcement step. It writes the crossing
// before publishing, so repeated ticks (and a loomd restart) cannot repeat a
// threshold; raising it allows the new one.
func TestEvaluateBudgetAnnouncesOncePerThresholdAndAfterRaising(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	now := time.Now()
	m := budgetTestRun(t, "ws1", &model.Budget{Minutes: 30, Since: now.Add(-31 * time.Minute)})
	var calls atomic.Int64
	var lastText atomic.Value
	e.s.OnAgentBudget = func(ws, run, text string) { calls.Add(1); lastText.Store(text) }
	v := teamView{Run: m.ID, WS: "ws1"}
	v.State = state.Working
	v.Budget = &budgetView{Minutes: 30, TokensUsed: 0, ElapsedSeconds: 31 * 60, Since: m.Budget.Since,
		Exceeded: []string{model.BudgetMinutes}}
	e.s.agents.evaluateBudget(m.ID, v, now)
	got, err := store.Manifest(m.ID)
	if err != nil || got.Budget == nil || got.Budget.Notice == nil {
		t.Fatalf("manifest after crossing = %+v %v", got.Budget, err)
	}
	firstAt := got.Budget.Notice.At
	if got.Budget.Notified[model.BudgetMinutes] != 30*60 {
		t.Fatalf("notified = %+v", got.Budget.Notified)
	}
	if calls.Load() != 1 {
		t.Fatalf("announcements = %d, want 1", calls.Load())
	}
	if text, _ := lastText.Load().(string); !strings.Contains(text, "30 分钟") {
		t.Fatalf("notice text = %q", text)
	}
	// A second tick with the same threshold announces nothing more.
	e.s.agents.evaluateBudget(m.ID, v, now.Add(time.Second))
	if calls.Load() != 1 {
		t.Fatalf("same threshold announced %d times", calls.Load())
	}
	if again, _ := store.Manifest(m.ID); again.Budget.Notice.At != firstAt {
		t.Fatalf("notice identity moved: %v → %v", firstAt, again.Budget.Notice.At)
	}

	// Raise the threshold above the measured time: no crossing, and the old
	// notice is dropped (it named the old limit).
	if _, err := e.s.agents.setAgentBudget(m.ID, model.Budget{Minutes: 60}); err != nil {
		t.Fatal(err)
	}
	if raised, _ := store.Manifest(m.ID); raised.Budget.Notice != nil {
		t.Fatalf("old notice survived a threshold change: %+v", raised.Budget.Notice)
	}
	v.Budget.Minutes, v.Budget.ElapsedSeconds = 60, 61*60
	e.s.agents.evaluateBudget(m.ID, v, now.Add(2*time.Minute))
	if calls.Load() != 1 {
		t.Fatalf("raised threshold announced at the old time: %d", calls.Load())
	}
	e.s.agents.evaluateBudget(m.ID, v, now.Add(31*time.Minute))
	if calls.Load() != 2 {
		t.Fatalf("new threshold announcements = %d, want 2", calls.Load())
	}
}

// A cost threshold with no price for the model never fires and never shows
// an amount; the token threshold still works.
func TestEvaluateBudgetIgnoresUnpricedCost(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	now := time.Now()
	m := budgetTestRun(t, "ws1", &model.Budget{Cost: 1, Tokens: 1000, Since: now})
	var calls atomic.Int64
	e.s.OnAgentBudget = func(string, string, string) { calls.Add(1) }
	v := teamView{Run: m.ID, WS: "ws1"}
	v.State = state.Working
	v.Budget = &budgetView{Cost: 1, CostKnown: false, TokensUsed: 2000, TokensKnown: true,
		Exceeded: []string{model.BudgetTokens}}
	e.s.agents.evaluateBudget(m.ID, v, now)
	got, _ := store.Manifest(m.ID)
	if got.Budget.Notice == nil || got.Budget.Notice.Kind != model.BudgetTokens {
		t.Fatalf("notice = %+v, want the token crossing only", got.Budget.Notice)
	}
	if _, ok := got.Budget.Notified[model.BudgetCost]; ok {
		t.Fatalf("unpriced cost was announced: %+v", got.Budget.Notified)
	}
}

// A crossing is recorded even after the run stopped. The poll is the only
// writer; dropping it for a non-working run loses it for good, because the
// page and the Mac only read what the manifest kept.
func TestEvaluateBudgetRecordsACrossingAfterTheRunStopped(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	now := time.Now()
	m := budgetTestRun(t, "ws1", &model.Budget{Minutes: 30, Since: now.Add(-31 * time.Minute)})
	var calls atomic.Int64
	e.s.OnAgentBudget = func(string, string, string) { calls.Add(1) }
	v := teamView{Run: m.ID, WS: "ws1"}
	v.State = state.Done
	v.Budget = &budgetView{Minutes: 30, ElapsedSeconds: 31 * 60, Since: m.Budget.Since,
		Exceeded: []string{model.BudgetMinutes}}
	e.s.agents.evaluateBudget(m.ID, v, now)
	got, err := store.Manifest(m.ID)
	if err != nil || got.Budget == nil || got.Budget.Notice == nil || got.Budget.Notified[model.BudgetMinutes] != 30*60 {
		t.Fatalf("crossing after the run stopped = %+v %v", got.Budget, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("announcements = %d, want 1", calls.Load())
	}
	firstAt := got.Budget.Notice.At
	// A later tick with the same threshold announces nothing more.
	e.s.agents.evaluateBudget(m.ID, v, now.Add(time.Second))
	if calls.Load() != 1 {
		t.Fatalf("the same threshold announced %d times", calls.Load())
	}
	if again, _ := store.Manifest(m.ID); again.Budget.Notice.At != firstAt {
		t.Fatalf("notice identity moved: %v → %v", firstAt, again.Budget.Notice.At)
	}
}

// The first poll after a subscription is the catch-up for a crossing that
// happened while nobody listened. A run that ended in the meantime still gets
// its one notice recorded, so the card and the page show it.
func TestBudgetCrossingIsRecordedByTheNextSubscription(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a) // the fake CLI stays idle: done
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 1}, nil)
	if err := e.s.WithManifest(m.ID, func() error {
		cur, err := store.Manifest(m.ID)
		if err != nil {
			return err
		}
		cur.Budget.Since = time.Now().Add(-2 * time.Minute)
		return store.Write(m.ID, "manifest.json", cur)
	}); err != nil {
		t.Fatal(err)
	}
	// No subscriber, no poll: the crossing is not invented either.
	time.Sleep(100 * time.Millisecond)
	if got, _ := store.Manifest(m.ID); got.Budget.Notice != nil {
		t.Fatalf("a notice was written with no poll running: %+v", got.Budget.Notice)
	}
	_, unsubscribe := e.s.agents.subscribe()
	defer unsubscribe()
	var notice model.BudgetNotice
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := store.Manifest(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Budget != nil && got.Budget.Notice != nil {
			notice = *got.Budget.Notice
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the next subscription never recorded the crossing")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if notice.Kind != model.BudgetMinutes || notice.Limit != 60 {
		t.Fatalf("notice = %+v", notice)
	}
	// The page reads the recorded notice from the card.
	if card := cardOf(t, e, ws, m.ID); card.Budget == nil || card.Budget.Notice == nil {
		t.Fatalf("card budget = %+v", card.Budget)
	}
	// Another subscription keeps the one notice per threshold.
	_, unsubscribe2 := e.s.agents.subscribe()
	unsubscribe2()
	if again, _ := store.Manifest(m.ID); again.Budget.Notice.At != notice.At {
		t.Fatalf("the notice was repeated: %v → %v", notice.At, again.Budget.Notice.At)
	}
}

// Budgets live in the run manifest, so loomd losing its hub (the in-memory
// state a restart loses) still lists the thresholds and keeps what was
// already announced.
func TestBudgetSurvivesHubRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 30, "tokens": 5000000, "cost": 2.5}, nil)
	// Announce once, so the durable notified state is under test too.
	if err := e.s.WithManifest(m.ID, func() error {
		cur, err := store.Manifest(m.ID)
		if err != nil {
			return err
		}
		cur.Budget.Notice = &model.BudgetNotice{Kind: model.BudgetMinutes, At: time.Now().UTC(), Value: 31 * 60, Limit: 30 * 60}
		cur.Budget.Notified = map[string]float64{model.BudgetMinutes: 30 * 60}
		return store.Write(m.ID, "manifest.json", cur)
	}); err != nil {
		t.Fatal(err)
	}
	e.s.agents.forget(map[string]bool{}) // the hub forgot every run
	card := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Budget != nil })
	if card.Budget.Minutes != 30 || card.Budget.Tokens != 5000000 || card.Budget.Cost != 2.5 {
		t.Fatalf("card budget after hub restart = %+v", card.Budget)
	}
	if card.Budget.Notice == nil || card.Budget.Notice.Kind != model.BudgetMinutes {
		t.Fatalf("notice after hub restart = %+v", card.Budget.Notice)
	}
	got, err := store.Manifest(m.ID)
	if err != nil || got.Budget == nil || got.Budget.Notified[model.BudgetMinutes] != 30*60 || got.Budget.Since.IsZero() {
		t.Fatalf("manifest after restart = %+v %v", got.Budget, err)
	}
}

func TestSetAgentBudgetValidatesAndClears(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	type budgetResp struct {
		Run    string        `json:"run"`
		Budget *model.Budget `json:"budget"`
	}
	// A fresh value per read: the response omits zero thresholds, and
	// unmarshalling into a reused pointer would keep the previous numbers.
	read := func(body map[string]any) budgetResp {
		var v budgetResp
		e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", body, &v)
		return v
	}
	saved := read(map[string]any{"minutes": 30, "tokens": 5000000, "cost": 2.5})
	if saved.Budget == nil || saved.Budget.Minutes != 30 || saved.Budget.Tokens != 5000000 || saved.Budget.Cost != 2.5 || saved.Budget.Since.IsZero() {
		t.Fatalf("saved = %+v", saved.Budget)
	}
	// Saving again keeps the clock and clears the budget with all zeros.
	since := saved.Budget.Since
	saved = read(map[string]any{"minutes": 30, "tokens": 0, "cost": 0})
	if saved.Budget == nil || !saved.Budget.Since.Equal(since) || saved.Budget.Tokens != 0 || saved.Budget.Cost != 0 {
		t.Fatalf("edited = %+v", saved.Budget)
	}
	saved = read(map[string]any{"minutes": 0})
	if saved.Budget != nil {
		t.Fatalf("cleared budget = %+v", saved.Budget)
	}
	if got, _ := store.Manifest(m.ID); got.Budget != nil {
		t.Fatalf("manifest still has a budget: %+v", got.Budget)
	}
	for _, body := range []map[string]any{{"minutes": -1}, {"tokens": -5}, {"minutes": 525601}} {
		if w := e.do(http.MethodPut, "/api/agents/"+m.ID+"/budget", body, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d %s", body, w.Code, w.Body)
		}
	}
	if w := e.do(http.MethodPut, "/api/agents/nope/budget", map[string]any{"minutes": 1}, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
}

// The launch request carries a budget; it lands on the new run's manifest
// with its clock already started.
func TestLaunchBudgetStartsOnTheRun(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC",
		"budget": map[string]any{"minutes": 15}}, &term)
	m, err := store.Manifest(term.Agent.Run)
	if err != nil || m.Budget == nil || m.Budget.Minutes != 15 || m.Budget.Since.IsZero() {
		t.Fatalf("launch budget = %+v %v", m.Budget, err)
	}
	if w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC",
		"budget": map[string]any{"minutes": -3}}, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("negative launch budget: %d %s", w.Code, w.Body)
	}
}

// A real crossing reaches /api/attention with an identity the Mac can post
// once; it is present only while the run works.
func TestAttentionCarriesBudgetNoticeWhileWorking(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	// The Agent poll (where budget crossings are announced) runs while
	// someone listens, like the page's feed socket.
	_, unsub := e.s.agents.subscribe()
	defer unsub()
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	notificationHook(t, m, "UserPromptSubmit", nil)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.State == state.Working })
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 1}, nil)
	if err := e.s.WithManifest(m.ID, func() error {
		cur, err := store.Manifest(m.ID)
		if err != nil {
			return err
		}
		cur.Budget.Since = time.Now().Add(-2 * time.Minute)
		return store.Write(m.ID, "manifest.json", cur)
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var snap struct {
			Agents []attentionAgent `json:"agents"`
		}
		e.api(http.MethodGet, "/api/attention", nil, &snap)
		for _, ag := range snap.Agents {
			if ag.Run != m.ID {
				continue
			}
			if ag.BudgetAt != "" {
				if ag.BudgetKind != model.BudgetMinutes || !strings.Contains(ag.BudgetText, "预算") {
					t.Fatalf("attention budget = %+v", ag)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("/api/attention never carried the budget notice")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The web's budget card comes from /api/agents; the run's budget view is
// omitted entirely without one.
func TestAgentCardCarriesBudget(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	card := cardOf(t, e, ws, m.ID)
	if card.Budget != nil {
		t.Fatalf("budget without setting = %+v", card.Budget)
	}
	e.api(http.MethodPut, "/api/agents/"+m.ID+"/budget", map[string]any{"minutes": 30}, nil)
	card = waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Budget != nil })
	if card.Budget.Minutes != 30 || card.Budget.Since.IsZero() || card.Budget.ElapsedSeconds < 0 {
		t.Fatalf("card budget = %+v", card.Budget)
	}
}
