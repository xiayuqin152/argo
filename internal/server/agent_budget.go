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
	// CostUsed is absent when any consumed tokens lack a price; CostKnown says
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
	if t := u.Telemetry; t != nil {
		v.TokensKnown = true
		v.TokensUsed = t.InputTokens + t.OutputTokens + t.CacheCreationTokens
		v.TokensTotal = v.TokensUsed + t.CacheReadTokens
	}
	v.Model = u.Model
	v.CostUsed, v.Currency, v.CostUnknown = s.budgetAmount(u)
	v.CostKnown = v.CostUsed != nil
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

// Price the live counters even without a cost threshold. A partial bill
// must never be compared with the limit or shown as the run's total.
func (s *Server) budgetAmount(u usageView) (*float64, string, string) {
	t := u.Telemetry
	if t == nil {
		var currency string
		if s.BudgetCost != nil && u.Model != "" {
			_, currency, _ = s.BudgetCost(nil)
		}
		return nil, currency, "noTokens"
	}
	if s.BudgetCost == nil {
		return nil, "", "noPriceTable"
	}
	parts := u.byModel
	if len(parts) == 0 {
		parts = model.UsageByModel{{Model: u.Model, Input: t.InputTokens, Output: t.OutputTokens,
			CacheRead: t.CacheReadTokens, CacheWrite: t.CacheCreationTokens}}
	}
	for _, part := range parts {
		if part.Model == "" {
			return nil, "", "noModel"
		}
	}
	amount, currency, ok := s.BudgetCost(parts)
	if !ok {
		if currency == "" {
			return nil, "", "noPriceTable"
		}
		return nil, currency, "noPrice"
	}
	return &amount, currency, ""
}

func valueOf(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func addUsageToRollup(dst *usageRollupView, u model.Usage) {
	t := u.Telemetry
	if t == nil {
		if dst.fallbackModel == "" && u.Model != "" {
			dst.fallbackModel = u.Model
		}
		return
	}
	dst.TokensKnown = true
	if t.Requests > 0 {
		dst.Requests += t.Requests
	}
	dst.InputTokens += t.InputTokens
	dst.OutputTokens += t.OutputTokens
	dst.CacheReadTokens += t.CacheReadTokens
	dst.CacheCreationTokens += t.CacheCreationTokens
	used := t.InputTokens + t.OutputTokens + t.CacheCreationTokens
	dst.TokensUsed += used
	dst.TokensTotal += used + t.CacheReadTokens
	if len(u.ByModel) > 0 {
		for _, part := range u.ByModel {
			dst.byModel.Add(part)
		}
	} else {
		dst.byModel.Add(model.ModelTokens{
			Model:      u.Model,
			Input:      t.InputTokens,
			Output:     t.OutputTokens,
			CacheRead:  t.CacheReadTokens,
			CacheWrite: t.CacheCreationTokens,
		})
	}
}

func mergeUsageRollup(dst, child *usageRollupView) {
	if child == nil {
		return
	}
	dst.Nodes += child.Nodes
	dst.Descendants += child.Nodes
	dst.Requests += child.Requests
	dst.InputTokens += child.InputTokens
	dst.OutputTokens += child.OutputTokens
	dst.CacheReadTokens += child.CacheReadTokens
	dst.CacheCreationTokens += child.CacheCreationTokens
	dst.TokensUsed += child.TokensUsed
	dst.TokensTotal += child.TokensTotal
	dst.TokensKnown = dst.TokensKnown || child.TokensKnown
	dst.Partial = dst.Partial || child.Partial
	for _, part := range child.byModel {
		dst.byModel.Add(part)
	}
	if dst.fallbackModel == "" {
		dst.fallbackModel = child.fallbackModel
	}
}

func buildUsageTreeRollups(m model.Manifest, snap model.Snapshot, idxByID map[string]int) ([]*usageRollupView, *usageRollupView) {
	n := len(snap.Agents)
	if n == 0 {
		return nil, nil
	}
	leadID := snap.Agents[0].ID
	leadHasClaudeOTel := m.Profile.Engine == "claude" && snap.Agents[0].Usage.Telemetry != nil
	children := make([][]int, n)
	for i := 1; i < n; i++ {
		pid, _ := memberHierarchyByIndex(leadID, snap.Agents, idxByID, snap.Agents[i])
		if pid == nil {
			continue
		}
		if pIdx, ok := idxByID[*pid]; ok && pIdx != i {
			children[pIdx] = append(children[pIdx], i)
		}
	}
	rollups := make([]*usageRollupView, n)
	state := make([]uint8, n) // 0=unvisited, 1=visiting, 2=done
	var dfs func(int) *usageRollupView
	dfs = func(i int) *usageRollupView {
		if state[i] == 2 {
			return rollups[i]
		}
		if state[i] == 1 {
			return nil
		}
		state[i] = 1
		r := &usageRollupView{Nodes: 1}
		a := snap.Agents[i]
		if i > 0 && a.OwnsRunner() && a.Source == "" && a.Usage.Telemetry == nil {
			r.Partial = true
		}
		if !(i > 0 && leadHasClaudeOTel && !a.OwnsRunner()) {
			addUsageToRollup(r, a.Usage)
		}
		for _, c := range children[i] {
			mergeUsageRollup(r, dfs(c))
		}
		state[i] = 2
		rollups[i] = r
		return r
	}
	for i := 0; i < n; i++ {
		dfs(i)
	}
	if n <= 1 && snap.PrunedUsage == nil {
		return rollups, nil
	}
	tree := &usageRollupView{}
	for i := 0; i < n; i++ {
		a := snap.Agents[i]
		tree.Nodes++
		if i > 0 {
			tree.Descendants++
		}
		if i > 0 && leadHasClaudeOTel && !a.OwnsRunner() {
			continue
		}
		addUsageToRollup(tree, a.Usage)
	}
	if snap.PrunedUsage != nil {
		addUsageToRollup(tree, *snap.PrunedUsage)
	} else if snap.MemberRetention != nil && (snap.MemberRetention.Total > snap.MemberRetention.Retained || snap.MemberRetention.OmittedHistory > 0) {
		tree.Partial = true
	}
	return rollups, tree
}

func populateTeamUsageRollups(m model.Manifest, snap model.Snapshot, idxByID map[string]int, v *teamView) {
	rollups, tree := buildUsageTreeRollups(m, snap, idxByID)
	v.TreeUsage = tree
	if len(rollups) == 0 {
		return
	}
	for i := range v.Members {
		if idx, ok := idxByID[v.Members[i].ID]; ok && idx < len(rollups) {
			r := rollups[idx]
			if r != nil && (r.Descendants > 0 || r.TokensKnown) {
				v.Members[i].SubtreeUsage = r
			}
		}
	}
}

func computeMemberSubtreeUsage(m model.Manifest, snap model.Snapshot, idxByID map[string]int, idx int) *usageRollupView {
	if idx <= 0 || idx >= len(snap.Agents) {
		return nil
	}
	rollups, _ := buildUsageTreeRollups(m, snap, idxByID)
	if idx >= len(rollups) || rollups[idx] == nil {
		return nil
	}
	r := rollups[idx]
	if r.Descendants == 0 && !r.TokensKnown {
		return nil
	}
	return r
}

func (s *Server) priceRollup(r *usageRollupView) *usageRollupView {
	if r == nil {
		return nil
	}
	cp := *r
	cp.byModel = slices.Clone(r.byModel)
	u := usageView{Model: cp.fallbackModel, byModel: cp.byModel}
	if cp.TokensKnown {
		u.Telemetry = &model.TelemetryUsage{
			Requests:            cp.Requests,
			InputTokens:         cp.InputTokens,
			OutputTokens:        cp.OutputTokens,
			CacheReadTokens:     cp.CacheReadTokens,
			CacheCreationTokens: cp.CacheCreationTokens,
		}
	}
	cp.Cost, cp.Currency, cp.CostUnknown = s.budgetAmount(u)
	cp.CostKnown = cp.Cost != nil
	return &cp
}

func (s *Server) priceTeamRollups(v *teamView) {
	if v == nil {
		return
	}
	if v.TreeUsage != nil {
		v.TreeUsage = s.priceRollup(v.TreeUsage)
	}
	hasSubtree := false
	for i := range v.Members {
		if v.Members[i].SubtreeUsage != nil {
			hasSubtree = true
			break
		}
	}
	if !hasSubtree {
		return
	}
	cloned := slices.Clone(v.Members)
	for i := range cloned {
		if cloned[i].SubtreeUsage != nil {
			cloned[i].SubtreeUsage = s.priceRollup(cloned[i].SubtreeUsage)
		}
	}
	v.Members = cloned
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
