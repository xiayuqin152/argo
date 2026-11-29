package digest

import (
	"reflect"
	"strings"
	"testing"

	"loom/internal/usagestats"
)

func TestUsageFromSummaryKeepsMissingCostAndComputesHitRatio(t *testing.T) {
	cost := 0.5
	sum := usagestats.Summary{
		Totals:  usagestats.Bucket{Input: 1000, Output: 200, CacheRead: 3000, CacheWrite: 100, Requests: 3, Total: 4300, Cost: &cost, CostPartial: true},
		Pricing: usagestats.PricingStatus{Configured: true, Currency: "USD"},
		ByCLI:   []usagestats.Rank{{Name: "Claude Code", Bucket: usagestats.Bucket{Total: 4300, Requests: 3}}},
	}
	u := UsageFromSummary(sum, UsageMachine)
	if !u.HasData || u.Total != 4300 || u.Cost == nil || *u.Cost != 0.5 || !u.CostPartial || u.Currency != "USD" {
		t.Fatalf("usage = %#v", u)
	}
	// 3000 / (1000 + 3000 + 100): cache writes are part of the prompt.
	if u.CacheHitRatio == nil || *u.CacheHitRatio < 0.731 || *u.CacheHitRatio > 0.733 {
		t.Fatalf("hit ratio = %v", u.CacheHitRatio)
	}
	if len(u.ByCLI) != 1 || u.ByCLI[0].Name != "Claude Code" {
		t.Fatalf("byCli = %#v", u.ByCLI)
	}

	empty := UsageFromSummary(usagestats.Summary{}, UsageMachine)
	if empty.HasData || empty.CacheHitRatio != nil || empty.Cost != nil {
		t.Fatalf("empty usage = %#v", empty)
	}
	if md := (Report{Usage: empty}).Markdown(); !containsAll(md, "估算成本：—", "缓存命中率：—") {
		t.Fatalf("missing-data markdown:\n%s", md)
	}
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

// TestUsageHeadingNamesItsScope covers US-09: the usage section says whether
// it is the whole machine or the filtered workspace.
func TestUsageHeadingNamesItsScope(t *testing.T) {
	for _, tc := range []struct{ scope, want string }{
		{UsageMachine, "## 用量（整机）"},
		{UsageWorkspace, "## 用量（本工作区）"},
	} {
		md := Report{Usage: Usage{Scope: tc.scope}}.Markdown()
		if !strings.Contains(md, tc.want) {
			t.Fatalf("scope %q:\n%s", tc.scope, md)
		}
	}
}

// BG61-03: a review filtered to one workspace counts the usage of its
// window's Agents and tasks wherever they ran, including a task worktree
// already removed and outside the workspace roots; other workspaces' runs
// stay out.
func TestUsageRootsAddTheWorkspacesRuns(t *testing.T) {
	in := Input{
		Agents: []Agent{{ID: "a", WorkspaceID: "w1", Dirs: []string{"/x/agent"}}, {ID: "b", WorkspaceID: "w2", Dirs: []string{"/x/other"}}},
		Tasks:  []Agent{{ID: "t", WorkspaceID: "w1", Dirs: []string{"/x/wt/gone", "/x/wt/gone"}}},
		Races:  []Race{{ID: "r", WorkspaceID: "w1", Dirs: []string{"/x/race/m1"}}, {ID: "r2", WorkspaceID: "w2", Dirs: []string{"/x/race/m2"}}},
	}
	got := UsageRoots(in, "w1", []string{"/ws/root"})
	want := []string{"/ws/root", "/x/agent", "/x/wt/gone", "/x/race/m1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("roots = %v, want %v", got, want)
	}
}

func fptr(v float64) *float64 { return &v }

// FT24-03: the usage summary's byAgent rows split into Argo runs (largest
// first) and 「其他」, the sessions no run maps to, summed with their cwds
// kept; one unpriced cwd makes the 其他 amount partial, not missing.
func TestUsageFromSummarySplitsRunsAndOther(t *testing.T) {
	sum := usagestats.Summary{ByAgent: []usagestats.AgentRank{
		{Kind: "agent", Run: "r1", Name: "修登录", CLI: "dscc", Engine: "claude", Session: "s1", Bucket: usagestats.Bucket{Output: 40, Total: 900, Cost: fptr(0.25)}},
		{Kind: "external", Name: "~/a", Bucket: usagestats.Bucket{Output: 5, Total: 500, Cost: fptr(0.5)}},
		{Kind: "agent", Run: "r2", Name: "写文档", Bucket: usagestats.Bucket{Output: 2, Total: 300}},
		{Kind: "external", Name: "~/b", Bucket: usagestats.Bucket{Output: 1, Total: 100}},
	}}
	u := UsageFromSummary(sum, UsageMachine)
	if len(u.runs) != 2 || u.runs[0].ID != "r1" || u.runs[0].Name != "修登录" || u.runs[0].Session != "s1" || u.runs[1].ID != "r2" {
		t.Fatalf("runs = %+v", u.runs)
	}
	o := u.Other
	if o == nil || o.Name != "其他" || o.Total != 600 || o.Output != 6 || o.Cost == nil || *o.Cost != 0.5 || !o.CostPartial {
		t.Fatalf("other = %+v", o)
	}
	if len(o.Dirs) != 2 || o.Dirs[0].Name != "~/a" || o.Dirs[1].Name != "~/b" {
		t.Fatalf("other dirs = %+v", o.Dirs)
	}
	if none := UsageFromSummary(usagestats.Summary{}, UsageMachine); none.Other != nil || none.runs != nil {
		t.Fatalf("no byAgent rows: %+v", none)
	}
}

// FT24-03: Build gives each Agent row its own output tokens and cost, and
// lists the 5 runs with the most tokens with the final state (被关 for a
// closed terminal) and duration of their review rows. A run without a row
// keeps its usage name and no state; an Agent without usage has no numbers.
func TestBuildAnnotatesAgentsAndListsTopFive(t *testing.T) {
	in := sampleInput(t)
	in.Agents[0].Closed = true // "done": the user closed it
	runs := []AgentUsage{}
	for i, id := range []string{"done", "gone", "bad", "wait", "plan", "sixth"} {
		runs = append(runs, AgentUsage{ID: id, UsageRow: UsageRow{Name: "用量里的 " + id, Output: int64(100 - i), Total: int64(1000 - i*100), Cost: fptr(float64(i))}})
	}
	in.Usage.runs = runs
	r := Build(in, at(t, "2026-11-02T20:00:00+08:00"))

	rows := map[string]Agent{}
	for _, a := range r.Workspaces[0].Agents {
		rows[a.ID] = a
	}
	if a := rows["bad"]; a.OutputTokens == nil || *a.OutputTokens != 98 || a.Cost == nil || *a.Cost != 2 {
		t.Fatalf("bad row usage = %v / %v", a.OutputTokens, a.Cost)
	}
	if a := r.Workspaces[0].Tasks[0]; a.OutputTokens != nil || a.Cost != nil {
		t.Fatalf("task without usage got numbers: %+v", a)
	}
	top := r.Usage.ByAgent
	ids := []string{}
	for _, u := range top {
		ids = append(ids, u.ID)
	}
	if !reflect.DeepEqual(ids, []string{"done", "gone", "bad", "wait", "plan"}) {
		t.Fatalf("top five = %v", ids)
	}
	if d := top[0]; d.Name != "修复登录" || d.State != StateDone || !d.Closed || d.DurationSec != 1800 || d.WorkspaceID != "w1" {
		t.Fatalf("closed done row = %+v", d)
	}
	if g := top[1]; g.Name != "用量里的 gone" || g.State != "" {
		t.Fatalf("run without a review row = %+v", g)
	}
	if b := top[2]; b.State != StateError || b.Closed {
		t.Fatalf("error row = %+v", b)
	}
	if empty := Build(Input{Window: in.Window}, in.Window.To); empty.Usage.ByAgent == nil || len(empty.Usage.ByAgent) != 0 {
		t.Fatalf("no usage: byAgent = %#v, want []", empty.Usage.ByAgent)
	}
}

// FT24-03 Markdown: Agent lines carry output tokens and cost, the usage
// section names the top Agents with state and duration, and 「其他」 shows its
// cwds on this machine only (off-machine: the total).
func TestUsageMarkdownTopAgentsAndOther(t *testing.T) {
	in := sampleInput(t)
	in.Agents[0].Closed = true
	in.Usage.Currency = "USD"
	in.Usage.runs = []AgentUsage{{ID: "done", UsageRow: UsageRow{Output: 1200, Total: 5000, Cost: fptr(0.5)}}}
	in.Usage.Other = &OtherUsage{UsageRow: UsageRow{Name: "其他", Total: 700}, Dirs: []UsageRow{{Name: "~/secret-dir", Total: 700}}}
	r := Build(in, at(t, "2026-11-02T20:00:00+08:00"))
	local, out := r.Markdown(), r.OutboundMarkdown()
	for _, want := range []string{"**修复登录** · claude · 用时 30 分钟", "输出 1,200 token · 成本 USD 0.5000", "- 最多的 Agent：修复登录 5,000 · USD 0.5000（被关，用时 30 分钟）", "- 其他（不是 Argo 启动的会话）：700（~/secret-dir 700）"} {
		if !strings.Contains(local, want) {
			t.Fatalf("local markdown lacks %q:\n%s", want, local)
		}
	}
	if strings.Contains(out, "secret-dir") || !strings.Contains(out, "- 其他（不是 Argo 启动的会话）：700\n") {
		t.Fatalf("outbound markdown:\n%s", out)
	}
}
