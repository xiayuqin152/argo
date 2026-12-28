package server

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

func s65StrPtr(s string) *string { return &s }
func s65IntPtr(v int) *int       { return &v }

func TestStage65TreeUsageRollupLivePricingAndDeepNoiseSuppression(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	now := time.Now().UTC()

	// Configure pricing v1: $1 / 1k input, $2 / 1k output.
	pricePerKIn := 1.0
	e.s.BudgetCost = func(parts model.UsageByModel) (float64, string, bool) {
		var total float64
		for _, p := range parts {
			if p.Model == "" {
				return 0, "USD", false
			}
			total += float64(p.Input)*pricePerKIn/1000.0 + float64(p.Output)*2.0/1000.0
		}
		return total, "USD", true
	}

	m := model.Manifest{
		ID:      "run-tree",
		Leader:  true,
		Profile: model.Profile{Name: "Claude Code", Engine: "claude"},
		Budget:  &model.Budget{Cost: 5.0, Since: now.Add(-10 * time.Minute)},
		Created: now.Add(-10 * time.Minute),
	}
	// Lead (L0): 1000 in ($1), 500 out ($1) => $2.00 (below $5 budget!)
	// Native Claude subagent (does NOT own runner while Lead has OTel): must NOT be double-counted!
	// task:l1 (L1): 2000 in, 500 out => $3.00 self
	// task:l2 (L2 under l1, asking a question!): 1000 in, 1000 out => $3.00 self
	snap := model.Snapshot{
		Agents: []model.Agent{
			{
				ID:     "lead-0",
				Name:   "Lead",
				Status: model.Active,
				Usage: model.Usage{
					Source:    "statusline",
					Model:     "claude-opus-5-5",
					Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 1000, OutputTokens: 500},
					ByModel:   model.UsageByModel{{Model: "claude-opus-5-5", Input: 1000, Output: 500}},
				},
			},
			{
				ID:       "native-sub",
				ParentID: "lead-0",
				Name:     "Native Sub",
				Kind:     "Explore",
				Status:   model.Done,
				Usage: model.Usage{
					Model:     "claude-haiku-5-5",
					Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 9000, OutputTokens: 9000},
					ByModel:   model.UsageByModel{{Model: "claude-haiku-5-5", Input: 9000, Output: 9000}},
				},
			},
			{
				ID:       "task:l1",
				ParentID: "lead-0",
				Name:     "Sub-Leader",
				Kind:     "task:claude",
				Status:   model.Active,
				Usage: model.Usage{
					Model:     "claude-sonnet-5-5",
					Telemetry: &model.TelemetryUsage{Requests: 2, InputTokens: 2000, OutputTokens: 500},
					ByModel:   model.UsageByModel{{Model: "claude-sonnet-5-5", Input: 2000, Output: 500}},
				},
			},
			{
				ID:       "task:l2",
				ParentID: "task:l1",
				Name:     "Deep Worker",
				Kind:     "task:codex",
				Status:   model.Waiting,
				Ask:      &model.Ask{Kind: "question", Text: "deep L2 question for L1, not L0"},
				Usage: model.Usage{
					Model:     "gpt-5-codex",
					Telemetry: &model.TelemetryUsage{Requests: 1, InputTokens: 1000, OutputTokens: 1000},
					ByModel:   model.UsageByModel{{Model: "gpt-5-codex", Input: 1000, Output: 1000}},
				},
			},
		},
	}

	view := buildTeamView(m, "term-1", snap, now, "proj", nil, false)
	// 1. Deep L2 question MUST NOT bubble into L0's top-level view.Asks!
	if len(view.Asks) != 0 {
		t.Fatalf("expected L2 question suppressed from L0 view.Asks, got %+v", view.Asks)
	}
	// 2. Price rollups & Lead budget:
	v1 := view
	v1.Budget = e.s.budgetProgress(m.Budget, v1.Usage, now)
	e.s.priceTeamRollups(&v1)
	if v1.Budget == nil || v1.Budget.CostUsed == nil || math.Abs(*v1.Budget.CostUsed-2.0) > 1e-6 || len(v1.Budget.Exceeded) != 0 {
		t.Fatalf("Lead budget must stay Lead-only ($2.00 < $5.00), got %+v", v1.Budget)
	}
	// Whole tree = Lead (1500 tok, $2) + task:l1 (2500 tok, $3) + task:l2 (2000 tok, $3) = 6000 tok, $8.00 (native-sub excluded!).
	if v1.TreeUsage == nil || v1.TreeUsage.TokensTotal != 6000 || !v1.TreeUsage.CostKnown || math.Abs(*v1.TreeUsage.Cost-8.0) > 1e-6 {
		t.Fatalf("TreeUsage = %+v, want 6000 tokens and $8.00", v1.TreeUsage)
	}
	var l1Member *memberView
	for i := range v1.Members {
		if v1.Members[i].ID == "task:l1" {
			l1Member = &v1.Members[i]
		}
	}
	if l1Member == nil || l1Member.SubtreeUsage == nil || l1Member.SubtreeUsage.Descendants != 1 || l1Member.SubtreeUsage.TokensTotal != 4500 || math.Abs(*l1Member.SubtreeUsage.Cost-6.0) > 1e-6 {
		t.Fatalf("L1 SubtreeUsage = %+v, want descendants=1 tokens=4500 cost=$6.00", l1Member)
	}

	// 3. Live config pricing update WITHOUT rebuilding `view` (simulating cached snap.Revision):
	pricePerKIn = 2.0 // doubles input price: total input=4000 -> +$4.00 => $12.00!
	v2 := view
	e.s.priceTeamRollups(&v2)
	if v2.TreeUsage == nil || math.Abs(*v2.TreeUsage.Cost-12.0) > 1e-6 {
		t.Fatalf("re-priced TreeUsage = %+v, want $12.00 without cached view mutation", v2.TreeUsage)
	}
	// Cached `view.TreeUsage.Cost` must remain nil (unmutated)!
	if view.TreeUsage.Cost != nil {
		t.Fatalf("priceTeamRollups mutated cached view.TreeUsage: %+v", view.TreeUsage)
	}

	// 4. memberDetail includes ParentID, Depth, and SubtreeUsage:
	detail, ok := buildMemberWithMetadata(m, snap, "task:l2", nil)
	if !ok || detail.ParentID == nil || *detail.ParentID != "task:l1" || detail.Depth == nil || *detail.Depth != 2 {
		t.Fatalf("memberDetail hierarchy = %+v", detail)
	}
}

func TestStage65StopPreviewAndStopTreeEndpoints(t *testing.T) {
	if isolate(t) {
		return
	}
	e := taskMetadataEnv(t)
	now := time.Now().UTC()

	for _, tm := range []providers.TaskMeta{
		{ID: "p-root", TaskID: "p-root", Name: "L1 Root", Run: "lead", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull, ProtocolVersion: 1, ParentTaskID: s65StrPtr(""), Level: s65IntPtr(1), Status: providers.TaskRunning, Created: now, Workdir: "/w"},
		{ID: "c-mid", TaskID: "c-mid", Name: "L2 Child", Run: "lead", CLI: "claude", Engine: "claude", Autonomy: providers.AutonomyFull, ProtocolVersion: 1, ParentTaskID: s65StrPtr("p-root"), Level: s65IntPtr(2), Status: providers.TaskRunning, Created: now.Add(time.Second), Workdir: "/w"},
		{ID: "g-leaf", TaskID: "g-leaf", Name: "L3 Leaf", Run: "lead", CLI: "codex", Engine: "codex", Autonomy: providers.AutonomyFull, ProtocolVersion: 1, ParentTaskID: s65StrPtr("c-mid"), Level: s65IntPtr(3), Status: providers.TaskRunning, Created: now.Add(2 * time.Second), Workdir: "/w"},
	} {
		protocolTaskFixture(t, tm, "")
	}

	// 1. GET /api/tasks/p-root/stop-preview
	res := e.do(http.MethodGet, "/api/tasks/p-root/stop-preview", nil, bearer)
	if res.Code != http.StatusOK {
		t.Fatalf("stop-preview status = %d: %s", res.Code, res.Body.String())
	}
	var preview providers.StopPreview
	if err := json.Unmarshal(res.Body.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.TotalDescendants != 2 || len(preview.ActiveDescendants) != 2 {
		t.Fatalf("unexpected stop preview: %+v", preview)
	}

	// 2. POST /api/tasks/c-mid/stop-tree with cascade=false requests stop ONLY on c-mid, leaving g-leaf untouched!
	res2 := e.do(http.MethodPost, "/api/tasks/c-mid/stop-tree", map[string]any{"cascade": false}, bearer)
	if res2.Code != http.StatusOK {
		t.Fatalf("stop-tree(cascade=false) = %d: %s", res2.Code, res2.Body.String())
	}
	if gotMid, _ := providers.ReadTaskReadOnly("c-mid"); !gotMid.StopRequested {
		t.Fatalf("c-mid StopRequested = %v, want true", gotMid.StopRequested)
	}
	if gotLeaf, _ := providers.ReadTaskReadOnly("g-leaf"); gotLeaf.StopRequested {
		t.Fatalf("g-leaf StopRequested = %v, want false", gotLeaf.StopRequested)
	}

	// 3. POST /api/tasks/p-root/stop-tree with cascade=true requests stop on both p-root AND remaining g-leaf!
	res3 := e.do(http.MethodPost, "/api/tasks/p-root/stop-tree", map[string]any{"cascade": true}, bearer)
	if res3.Code != http.StatusOK {
		t.Fatalf("stop-tree(cascade=true) = %d: %s", res3.Code, res3.Body.String())
	}
	for _, id := range []string{"p-root", "g-leaf"} {
		if got, _ := providers.ReadTaskReadOnly(id); !got.StopRequested {
			t.Fatalf("%s StopRequested = %v after cascade stop, want true", id, got.StopRequested)
		}
	}
}
