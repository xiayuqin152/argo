package server

import (
	"log"
	"net/http"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// budgetView is the Agent card's (and the Mac snapshot's) budget state: the
// user's thresholds, the measured value of each, and the latest announced
// crossing. It is read-only; the page edits thresholds through
// PUT /api/agents/{run}/budget.
type budgetView struct {
	Minutes int     `json:"minutes,omitempty"`
	Tokens  int64   `json:"tokens,omitempty"`
	Cost    float64 `json:"cost,omitempty"`
	// Currency is the price table's, so a cost threshold is rendered in the
	// unit the user configured.
	Currency string    `json:"currency,omitempty"`
	Since    time.Time `json:"since,omitzero"`

	ElapsedSeconds int   `json:"elapsedSeconds"`
	TokensUsed     int64 `json:"tokensUsed"`
	// TokensTotal includes cache reads; the threshold counts TokensUsed
	// (input + output + cache write), the usage panel's default caliber.
	TokensTotal int64 `json:"tokensTotal"`
	TokensKnown bool  `json:"tokensKnown"`
	// CostUsed is absent when this model has no price; CostKnown says
	// whether an amount exists at all. CostUnknown names why it does not
	// (noTokens, noModel, noPrice, noPriceTable), so the panel never
	// promises a cost budget that could fire when no amount can be measured.
	CostUsed    *float64 `json:"costUsed,omitempty"`
	CostKnown   bool     `json:"costKnown"`
	CostUnknown string   `json:"costUnknown,omitempty"`
	Model       string   `json:"model,omitempty"`

	// Exceeded lists the thresholds the measured values are over, even when
	// already announced. Notified lists the kinds already announced at the
	// current limit.
	Exceeded []string          `json:"exceeded,omitempty"`
	Notified []string          `json:"notified,omitempty"`
	Notice   *budgetNoticeView `json:"notice,omitempty"`
}

type budgetNoticeView struct {
	Kind     string    `json:"kind"`
	At       time.Time `json:"at"`
	Value    float64   `json:"value"`
	Limit    float64   `json:"limit"`
	Currency string    `json:"currency,omitempty"`
	Text     string    `json:"text"`
}

// budgetProgress measures one run's budget. now is the caller's clock, so a
// view cache never freezes the elapsed time.
func (s *Server) budgetProgress(b *model.Budget, u usageView, now time.Time) *budgetView {
	if b.Empty() {
		return nil
	}
	v := &budgetView{Minutes: b.Minutes, Tokens: b.Tokens, Cost: b.Cost, Since: b.Since,
		ElapsedSeconds: b.ElapsedSeconds(now)}
	var in, out, cacheRead, cacheWrite int64
	if t := u.Telemetry; t != nil {
		in, out, cacheRead, cacheWrite = t.InputTokens, t.OutputTokens, t.CacheReadTokens, t.CacheCreationTokens
		v.TokensKnown = true
		v.TokensUsed = in + out + cacheWrite
		v.TokensTotal = in + out + cacheRead + cacheWrite
	}
	v.Model = u.Model
	// Price the live counters even without a cost threshold: the panel shows
	// the estimate while the user decides what to set. No price means no
	// amount, never a zero that looks like a real cost.
	priced := false
	if s.BudgetCost != nil && u.Model != "" {
		amount, currency, ok := s.BudgetCost(u.Model, in, out, cacheRead, cacheWrite)
		priced = ok
		v.Currency = currency
		if v.TokensKnown && priced {
			v.CostKnown = true
			v.CostUsed = &amount
		}
	}
	// Without live tokens there is nothing to price at all, before any price
	// table question; only the time budget can measure anything then.
	switch {
	case v.CostKnown:
	case !v.TokensKnown:
		v.CostUnknown = "noTokens"
	case s.BudgetCost == nil:
		v.CostUnknown = "noPriceTable"
	case u.Model == "":
		v.CostUnknown = "noModel"
	case !priced:
		v.CostUnknown = "noPrice"
	}
	measure := model.BudgetMeasurement{ElapsedSeconds: v.ElapsedSeconds, Tokens: v.TokensUsed,
		TokensKnown: v.TokensKnown, Cost: valueOf(v.CostUsed), CostKnown: v.CostKnown}
	for _, c := range b.Crossed(measure) {
		v.Exceeded = append(v.Exceeded, c.Kind)
		if limit, ok := b.Notified[c.Kind]; ok && limit == c.Limit {
			v.Notified = append(v.Notified, c.Kind)
		}
	}
	if n := b.Notice; n != nil && noticeCurrent(b, *n) {
		v.Notice = &budgetNoticeView{Kind: n.Kind, At: n.At, Value: n.Value, Limit: n.Limit,
			Currency: firstNonEmpty(n.Currency, v.Currency), Text: n.BudgetText()}
	}
	return v
}

func valueOf(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// noticeCurrent says a stored notice still describes the budget: its
// threshold is unchanged. A raised threshold hides the old notice instead of
// claiming a crossing that no longer holds.
func noticeCurrent(b *model.Budget, n model.BudgetNotice) bool {
	switch n.Kind {
	case model.BudgetMinutes:
		return b.Minutes > 0 && float64(b.Minutes*60) == n.Limit
	case model.BudgetTokens:
		return b.Tokens > 0 && float64(b.Tokens) == n.Limit
	case model.BudgetCost:
		return b.Cost > 0 && b.Cost == n.Limit
	}
	return false
}

// evaluateBudget announces thresholds the run has crossed. It runs from the
// existing Agent poll (one tick per second while anyone listens), uses the
// view's already-read live usage and never reads a transcript itself. The
// announcement is written to the run manifest before anything is published,
// so a crash between the two cannot repeat it. A crossing is recorded in
// whatever state the run is in: one that happened while nobody was listening
// (or that only became measurable on the final usage write) must not be lost
// when the run stops, and the next poll — the next subscription's first one
// included — is the catch-up. Manifest Notified keeps it to one notice per
// threshold, so a finished run is cheap on later ticks.
func (h *agentHub) evaluateBudget(run string, v teamView, now time.Time) {
	bv := v.Budget
	if bv == nil || len(bv.Exceeded) == 0 {
		return
	}
	// Nothing new to write, and a finished run's terminal can live for a long
	// time: do not read the manifest on every poll tick. The manifest lock
	// re-checks below, so an outdated view cannot repeat a notice.
	unannounced := false
	for _, kind := range bv.Exceeded {
		if !slices.Contains(bv.Notified, kind) {
			unannounced = true
			break
		}
	}
	if !unannounced {
		return
	}
	var announced *model.BudgetNotice
	var ws string
	err := h.withManifest(run, func() error {
		m, err := store.Manifest(run)
		if err != nil {
			return err
		}
		b := m.Budget
		if b.Empty() {
			return nil
		}
		measure := model.BudgetMeasurement{ElapsedSeconds: b.ElapsedSeconds(now), Tokens: bv.TokensUsed,
			TokensKnown: bv.TokensKnown, Cost: valueOf(bv.CostUsed), CostKnown: bv.CostKnown}
		crossed := b.Unannounced(b.Crossed(measure))
		if len(crossed) == 0 {
			return nil
		}
		b.Announce(crossed, now, bv.Currency)
		m.Budget = b
		if err := store.Write(run, "manifest.json", m); err != nil {
			return err
		}
		n := *b.Notice
		announced, ws = &n, m.WorkspaceID
		return nil
	})
	if err != nil {
		log.Printf("budget %s: %v", run, err)
		return
	}
	if announced == nil {
		return
	}
	// The budget does not change the transcript revision, so the poll's own
	// comparison sees nothing; announce the new card to every subscriber and
	// the Mac snapshot explicitly.
	h.publish(agentEvent{Run: run, WS: ws})
	if h.s.OnAgentBudget != nil {
		h.s.OnAgentBudget(ws, run, announced.BudgetText())
	}
}

// budgetRequest is PUT /api/agents/{run}/budget. An absent or zero threshold
// turns that dimension off; all zero clears the budget.
type budgetRequest struct {
	Minutes *int     `json:"minutes"`
	Tokens  *int64   `json:"tokens"`
	Cost    *float64 `json:"cost"`
}

func (b budgetRequest) budget() model.Budget {
	out := model.Budget{}
	if b.Minutes != nil {
		out.Minutes = *b.Minutes
	}
	if b.Tokens != nil {
		out.Tokens = *b.Tokens
	}
	if b.Cost != nil {
		out.Cost = *b.Cost
	}
	return out
}

// setAgentBudget stores a run's thresholds (BG budget): the same manifest
// lock every other manifest rewrite uses, so a rename cannot be clobbered.
func (h *agentHub) setAgentBudget(run string, next model.Budget) (model.Manifest, error) {
	if _, err := h.entry(run); err != nil {
		return model.Manifest{}, err
	}
	var out model.Manifest
	err := h.withManifest(run, func() error {
		cur, err := store.Manifest(run)
		if err != nil {
			return err
		}
		if cur.Budget == nil {
			cur.Budget = &model.Budget{}
		}
		cur.Budget.Edit(next, time.Now())
		if cur.Budget.Empty() {
			cur.Budget = nil
		}
		out = cur
		return store.Write(run, "manifest.json", cur)
	})
	if err != nil {
		return model.Manifest{}, err
	}
	h.publish(agentEvent{Run: out.ID, WS: out.WorkspaceID})
	return out, nil
}

// setAgentBudget is PUT /api/agents/{run}/budget {minutes, tokens, cost}.
func (s *Server) setAgentBudget(w http.ResponseWriter, r *http.Request) {
	var body budgetRequest
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	next := body.budget()
	if err := model.ValidBudget(next); err != nil {
		fail(w, invalid("%s", err.Error()))
		return
	}
	m, err := s.agents.setAgentBudget(r.PathValue("run"), next)
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run": m.ID, "budget": m.Budget})
}
