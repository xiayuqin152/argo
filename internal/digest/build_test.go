package digest

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"
)

func loc(t *testing.T) *time.Location {
	t.Helper()
	l, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatalf("load Asia/Shanghai: %v", err)
	}
	return l
}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.ParseInLocation(time.RFC3339, s, loc(t))
	if err != nil {
		t.Fatalf("parse %s: %v", s, err)
	}
	return v
}

func ptr(n int) *int { return &n }

func sampleInput(t *testing.T) Input {
	return Input{
		Window: Window{
			From: at(t, "2026-11-02T00:00:00+08:00"),
			To:   at(t, "2026-11-02T20:00:00+08:00"),
			Loc:  loc(t),
		},
		Workspaces: []Workspace{{ID: "w1", Name: "项目 / 默认"}},
		Agents: []Agent{
			{ID: "done", Title: "修复登录", CLI: "claude", WorkspaceID: "w1", State: StateDone,
				Started: at(t, "2026-11-02T10:00:00+08:00"), Ended: at(t, "2026-11-02T10:30:00+08:00"),
				HasPlan: true, PlanDone: 3, PlanTotal: 3, Files: ptr(4)},
			{ID: "wait", Title: "改接口", CLI: "codex", WorkspaceID: "w1", State: StateWaiting,
				Started: at(t, "2026-11-02T19:00:00+08:00")},
			{ID: "bad", Title: "查日志", CLI: "claude", WorkspaceID: "w1", State: StateError,
				Started: at(t, "2026-11-02T16:00:00+08:00"), Ended: at(t, "2026-11-02T17:00:00+08:00")},
			{ID: "plan", Title: "写文档", CLI: "claude", WorkspaceID: "w1", State: StateRunning, Engine: "claude", Session: "native-plan-session",
				Started: at(t, "2026-11-02T19:30:00+08:00"), HasPlan: true, PlanDone: 1, PlanTotal: 4},
		},
		Tasks: []Agent{
			{ID: "task1", Title: "导出报表", CLI: "dscc", Kind: KindTask, WorkspaceID: "w1", State: StateDone,
				Started: at(t, "2026-11-02T09:00:00+08:00"), Ended: at(t, "2026-11-02T09:20:00+08:00"),
				Files: ptr(2), Commits: ptr(1)},
		},
		Races: []Race{{
			ID: "race-1", WorkspaceID: "w1", Created: at(t, "2026-11-02T11:00:00+08:00"),
			Winner: "cc", Check: "make test", CheckState: "passed", Settled: true,
			Members: []RaceMember{
				{Name: "cc", CLI: "fakecc", State: "done", Check: "passed", Files: 3, Commits: 1, Winner: true},
				{Name: "cx", CLI: "fakecx", State: "done", Check: "passed", Files: 1, Commits: 1},
			},
		}},
		Schedules: []ScheduleRun{
			{ID: "run1", ItemID: "item1", WorkspaceID: "w1", Name: "日报", Status: "done", Plan: at(t, "2026-11-02T08:00:00+08:00")},
			{ID: "run2", ItemID: "item1", WorkspaceID: "w1", Name: "日报", Status: "failed", Plan: at(t, "2026-11-02T09:00:00+08:00")},
		},
		Usage: Usage{
			HasData: true, Input: 1000, Output: 500, CacheRead: 3000, CacheWrite: 200,
			Total: 4700, Requests: 2, ByCLI: []UsageRow{{Name: "Claude Code", Total: 4700, Requests: 2}},
			ByModel: []UsageRow{{Name: "claude-sonnet-4-5", Total: 4700, Requests: 2}},
		},
		Notes: []string{"上次计划 11-01 19:00 因 Argo 未运行已跳过"},
	}
}

func TestBuildGroupsOrdersAndRenders(t *testing.T) {
	now := at(t, "2026-11-02T20:00:00+08:00")
	report := Build(sampleInput(t), now)
	if len(report.Workspaces) != 1 {
		t.Fatalf("workspaces = %d, want 1", len(report.Workspaces))
	}
	w := report.Workspaces[0]
	if w.Name != "项目 / 默认" {
		t.Fatalf("workspace name = %q", w.Name)
	}
	order := []string{}
	for _, a := range w.Agents {
		order = append(order, a.State+":"+a.Title)
	}
	want := "waiting:改接口,error:查日志,running:写文档,done:修复登录"
	if strings.Join(order, ",") != want {
		t.Fatalf("agent order = %q, want %q", strings.Join(order, ","), want)
	}
	md := report.Markdown()
	for _, text := range []string{
		"# Argo 每日回顾 · 2026-11-02",
		"## 项目 / 默认",
		"### 等你处理（1）",
		"### 出错/卡住（1）",
		"### 运行中（1）",
		"### 已完成（2）",
		"**修复登录** · claude · 用时 30 分钟 · 计划 3/3 · 改动 4 文件 / — 提交",
		"**导出报表** · dscc · 外派",
		"### 同题比较（1）",
		"胜者 cc，检查通过",
		"### 定时任务（2）",
		"**日报** · 失败",
		"- 估算成本：—",
		"- 缓存命中率：71%", // 3000 / (1000 + 3000 + 200)
		"因 Argo 未运行已跳过",
		"## 明天待办",
		"**写文档** · claude · 计划 1/4",
	} {
		if !strings.Contains(md, text) {
			t.Fatalf("markdown missing %q:\n%s", text, md)
		}
	}
	if len(report.Todos) != 1 || report.Todos[0].Title != "写文档" || report.Todos[0].Reason != "仍在运行" {
		t.Fatalf("todos = %#v", report.Todos)
	}
	// WF-19: a carry-over row can resume its native session; the id is for
	// the page only, never part of the sent Markdown.
	if td := report.Todos[0]; td.Engine != "claude" || td.Session != "native-plan-session" {
		t.Fatalf("todo lost its session: %#v", td)
	}
	if strings.Contains(md, "native-plan-session") {
		t.Fatal("the session id leaked into the Markdown")
	}
}

func TestBuildWindowBoundaries(t *testing.T) {
	l := loc(t)
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-03T00:00:00+08:00"), Loc: l}
	in := Input{Window: w, Workspaces: []Workspace{{ID: "w"}}, Agents: []Agent{
		// ended just before the window: out
		{ID: "before", Title: "before", State: StateDone, Started: at(t, "2026-11-01T22:00:00+08:00"), Ended: at(t, "2026-11-01T23:59:00+08:00")},
		// ended just after the window start: in
		{ID: "after", Title: "after", State: StateDone, Started: at(t, "2026-11-01T22:00:00+08:00"), Ended: at(t, "2026-11-02T00:00:30+08:00")},
		// running across midnight: in
		{ID: "running", Title: "running", State: StateRunning, Started: at(t, "2026-11-01T23:00:00+08:00")},
		// waiting but ended before the window: out
		{ID: "waited", Title: "waited", State: StateWaiting, Started: at(t, "2026-11-01T20:00:00+08:00"), Ended: at(t, "2026-11-01T21:00:00+08:00")},
		// exactly at To: out for done
		{ID: "edge", Title: "edge", State: StateDone, Started: at(t, "2026-11-02T10:00:00+08:00"), Ended: at(t, "2026-11-03T00:00:00+08:00")},
	}}
	report := Build(in, at(t, "2026-11-02T12:00:00+08:00"))
	got := map[string]bool{}
	for _, a := range report.Workspaces[0].Agents {
		got[a.ID] = true
	}
	if got["before"] || got["waited"] || got["edge"] {
		t.Fatalf("unexpected entries: %#v", got)
	}
	if !got["after"] || !got["running"] {
		t.Fatalf("missing entries: %#v", got)
	}
}

func TestBuildUsesLocalTimezoneForUTCInstants(t *testing.T) {
	l := loc(t)
	// 16:30Z is 00:30 on 11-02 in Asia/Shanghai; 15:30Z is 23:30 on 11-01.
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-03T00:00:00+08:00"), Loc: l}
	in := Input{Window: w, Workspaces: []Workspace{{ID: "w"}}, Agents: []Agent{
		{ID: "inside", Title: "inside", State: StateDone,
			Started: time.Date(2026, 11, 1, 16, 0, 0, 0, time.UTC),
			Ended:   time.Date(2026, 11, 1, 16, 30, 0, 0, time.UTC)},
		{ID: "outside", Title: "outside", State: StateDone,
			Started: time.Date(2026, 11, 1, 15, 0, 0, 0, time.UTC),
			Ended:   time.Date(2026, 11, 1, 15, 30, 0, 0, time.UTC)},
	}}
	report := Build(in, at(t, "2026-11-02T12:00:00+08:00"))
	if len(report.Workspaces) != 1 || len(report.Workspaces[0].Agents) != 1 || report.Workspaces[0].Agents[0].ID != "inside" {
		t.Fatalf("agents = %#v", report.Workspaces)
	}
}

func TestBuildEmptyAndMissingUsage(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)}
	report := Build(Input{Window: w}, at(t, "2026-11-02T20:00:00+08:00"))
	if !report.Empty() {
		t.Fatal("empty input must produce an empty report")
	}
	md := report.Markdown()
	for _, text := range []string{"没有需要回顾的内容", "- Token：—", "- 估算成本：—", "- 缓存命中率：—", "- 按 CLI：—", "- 没有未完成的计划项。"} {
		if !strings.Contains(md, text) {
			t.Fatalf("markdown missing %q:\n%s", text, md)
		}
	}
	if report.Usage.HasData {
		t.Fatal("usage must not claim data")
	}
}

func TestBuildFilterKeepsAnEmptyWorkspace(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)}
	in := Input{Window: w, FilterWorkspace: "w2", Workspaces: []Workspace{{ID: "w1", Name: "A"}, {ID: "w2", Name: "B"}}}
	report := Build(in, at(t, "2026-11-02T20:00:00+08:00"))
	if len(report.Workspaces) != 1 || report.Workspaces[0].ID != "w2" {
		t.Fatalf("workspaces = %#v", report.Workspaces)
	}
	if !strings.Contains(report.Markdown(), "这段时间没有需要回顾的内容") {
		t.Fatal("filtered empty workspace must still render its empty review")
	}
}

func TestBuildEscapesMarkdownInTitles(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)}
	in := Input{Window: w, Workspaces: []Workspace{{ID: "w"}}, Agents: []Agent{
		{ID: "a", Title: "# not a heading *bold* [link]", CLI: "c", State: StateDone,
			Started: at(t, "2026-11-02T10:00:00+08:00"), Ended: at(t, "2026-11-02T11:00:00+08:00")},
	}}
	md := Build(in, at(t, "2026-11-02T20:00:00+08:00")).Markdown()
	if strings.Contains(md, "\n# not a heading") {
		t.Fatalf("title created a heading:\n%s", md)
	}
	if !strings.Contains(md, `\# not a heading \*bold\* \[link\]`) {
		t.Fatalf("title was not escaped:\n%s", md)
	}
}

// TestReportTypesCarryNoPromptOrOutputText locks the privacy contract: the
// digest can only render identity, status and counts because no report type
// has a field for prompts, questions, answers, errors or command output.
// Requirement (FT24-01, the user's own ledger wording) and Effect (FT4-05,
// the masked command, not its output) are the deliberate exceptions, shown
// on this machine only; outbound sends are locked by
// TestOutboundSendsCarryCountsOnly.
func TestReportTypesCarryNoPromptOrOutputText(t *testing.T) {
	banned := map[string]bool{
		"Prompt": true, "Question": true, "Output": true, "Answer": true,
		"Text": true, "Summary": true, "Error": true, "Body": true, "Detail": true, "Message": true,
	}
	types := []reflect.Type{
		reflect.TypeOf(Agent{}), reflect.TypeOf(Race{}), reflect.TypeOf(RaceMember{}),
		reflect.TypeOf(ScheduleRun{}), reflect.TypeOf(Todo{}), reflect.TypeOf(WorkspaceReport{}),
	}
	for _, typ := range types {
		for i := 0; i < typ.NumField(); i++ {
			name := typ.Field(i).Name
			if banned[name] {
				t.Fatalf("%s has a renderable free-text field %s", typ.Name(), name)
			}
		}
	}
}

// FT24-01: the window keeps ledger items created or changed inside it, in
// 完成 → 进行中 → 待办 → 不做 → 被取代 order; only this machine's rendering
// carries their wording. A dismissed message is not a requirement at all.
func TestBuildRequirementsWindowOrderAndRender(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-03T00:00:00+08:00"), Loc: loc(t)}
	old := at(t, "2026-11-01T09:00:00+08:00")
	in := Input{Window: w, Workspaces: []Workspace{{ID: "w1", Name: "A"}}, Requirements: []Requirement{
		{Run: "r1", ID: "1", WorkspaceID: "w1", Status: ReqOpen, Summary: "加导出", Created: w.From, Updated: w.From},
		{Run: "r1", ID: "2", WorkspaceID: "w1", Status: ReqDone, Summary: "修登录", Evidence: "提交 abc", Task: "t1", Created: old, Updated: at(t, "2026-11-02T10:00:00+08:00")},
		{Run: "r1", ID: "3", WorkspaceID: "w1", Status: ReqDeclined, Summary: "换框架", Reason: "成本高", Created: old, Updated: at(t, "2026-11-02T11:00:00+08:00")},
		{Run: "r1", ID: "4", WorkspaceID: "w1", Status: ReqSuperseded, Summary: "旧做法", Reason: "改了方案", SupersededBy: "1", Created: old, Updated: at(t, "2026-11-02T12:00:00+08:00")},
		{Run: "r1", ID: "5", WorkspaceID: "w1", Status: ReqDoing, Summary: strings.Repeat("长", 100), Created: at(t, "2026-11-02T13:00:00+08:00"), Updated: at(t, "2026-11-02T13:00:00+08:00")},
		{Run: "r1", ID: "6", WorkspaceID: "w1", Status: ReqOpen, Summary: "窗口前", Created: old, Updated: old},
		{Run: "r1", ID: "7", WorkspaceID: "w1", Status: ReqOpen, Summary: "窗口末", Created: w.To, Updated: w.To},
		{Run: "r1", ID: "8", WorkspaceID: "w1", Status: ReqDismissed, Summary: "你好", Reason: "问候", Created: w.From, Updated: w.From}, // UD-12: not a requirement
	}}
	report := Build(in, w.To)
	if report.Empty() {
		t.Fatal("requirement changes alone are content")
	}
	got := []string{}
	for _, q := range report.Workspaces[0].Requirements {
		got = append(got, q.ID)
	}
	if want := []string{"2", "5", "1", "3", "4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("requirements = %v, want %v", got, want)
	}
	if s := report.Workspaces[0].Requirements[1].Summary; len([]rune(s)) != 80 || !strings.HasSuffix(s, "…") {
		t.Fatalf("summary not clipped to 80: %q", s)
	}
	counts := "- 完成 1 · 进行中 1 · 待办 1 · 不做 1 · 被取代 1"
	local := report.Markdown()
	for _, text := range []string{"### 需求（5）", counts, "完成 · #2 修登录 · 证据：提交 abc · 任务 t1", "不做 · #3 换框架 · 原因：成本高", "被取代 · #4 旧做法 · 由 #1 取代：改了方案"} {
		if !strings.Contains(local, text) {
			t.Fatalf("local markdown missing %q:\n%s", text, local)
		}
	}
	out := report.OutboundMarkdown()
	if !strings.Contains(out, counts) {
		t.Fatalf("outbound markdown lacks the counts:\n%s", out)
	}
	for _, text := range []string{"修登录", "提交 abc", "成本高", "加导出"} {
		if strings.Contains(out, text) {
			t.Fatalf("outbound markdown leaks %q:\n%s", text, out)
		}
	}
}

func TestRequirementsNameTheLeadOnlyWhenRunsShareAWorkspace(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-03T00:00:00+08:00"), Loc: loc(t)}
	t0 := at(t, "2026-11-02T09:00:00+08:00")
	one := []Requirement{{Run: "r1", Lead: "主线", ID: "1", Status: ReqOpen, Summary: "甲", Created: t0, Updated: t0}}
	two := append(one, Requirement{Run: "r2", ID: "1", Status: ReqOpen, Summary: "乙", Created: t0, Updated: t0})
	if md := Build(Input{Window: w, Requirements: one}, w.To).Markdown(); !strings.Contains(md, "待办 · #1 甲") {
		t.Fatalf("one run:\n%s", md)
	}
	md := Build(Input{Window: w, Requirements: two}, w.To).Markdown()
	if !strings.Contains(md, "待办 · 主线 #1 甲") || !strings.Contains(md, "待办 · r2 #1 乙") {
		t.Fatalf("two runs must name their Lead (or run id):\n%s", md)
	}
}

// TestBuildShowsIdleAgentsAfterWaiting covers US-05: an Agent whose turn is
// done while its CLI still runs waits for the user to read the result. It is
// listed as 「等你看结果」 right after 「等你处理」, counts toward 「等你处理 N」, and
// follows the same window rule as a finished turn.
func TestBuildShowsIdleAgentsAfterWaiting(t *testing.T) {
	in := sampleInput(t)
	in.Agents = append(in.Agents,
		Agent{ID: "idle", Title: "看结果", CLI: "claude", WorkspaceID: "w1", State: StateIdle,
			Started: at(t, "2026-11-02T18:00:00+08:00"), Ended: at(t, "2026-11-02T18:40:00+08:00")},
		// Its turn ended before the window: not part of this review.
		Agent{ID: "old-idle", Title: "昨天的", CLI: "claude", WorkspaceID: "w1", State: StateIdle,
			Started: at(t, "2026-11-01T18:00:00+08:00"), Ended: at(t, "2026-11-01T18:40:00+08:00")},
	)
	report := Build(in, at(t, "2026-11-02T20:00:00+08:00"))
	order := []string{}
	for _, a := range report.Workspaces[0].Agents {
		order = append(order, a.State+":"+a.Title)
	}
	want := "waiting:改接口,idle:看结果,error:查日志,running:写文档,done:修复登录"
	if strings.Join(order, ",") != want {
		t.Fatalf("agent order = %q, want %q", strings.Join(order, ","), want)
	}
	md := report.Markdown()
	waiting, idle, problems := strings.Index(md, "### 等你处理（1）"), strings.Index(md, "### 等你看结果（1）"), strings.Index(md, "### 出错/卡住")
	if waiting < 0 || idle < waiting || problems < idle {
		t.Fatalf("sections out of order (%d %d %d):\n%s", waiting, idle, problems, md)
	}
	if !strings.Contains(md, "**看结果** · claude · 用时 40 分钟 · 改动 — 文件 / — 提交 · 这一轮已完成，等你看结果或给下一步") {
		t.Fatalf("idle row:\n%s", md)
	}
	if got := report.PlainSummary(); !strings.HasPrefix(got, "等你处理 2 · ") {
		t.Fatalf("plain summary = %q", got)
	}
}

// A catch-up round says so; the missed row next to it no longer claims the
// slot was skipped (FT55-01).
func TestScheduleReasonMarksCatchUp(t *testing.T) {
	for _, tc := range []struct{ status, trigger, want string }{
		{"missed", "schedule", "Argo 未运行"},
		{"done", "catchup", "补跑"},
		{"failed", "catchup", "补跑 · 运行失败"},
		{"skipped", "catchup", "补跑 · 上一轮仍在运行，已跳过"},
		{"done", "schedule", ""},
	} {
		if got := scheduleReason(ScheduleRun{Status: tc.status, Trigger: tc.trigger}); got != tc.want {
			t.Errorf("%s/%s = %q, want %q", tc.status, tc.trigger, got, tc.want)
		}
	}
}

// FT143-03: same-titled Agents of one workspace read with the sidebar's
// suffix (internal/nametags) in the report and in the outbound Markdown;
// the stored title is unchanged and the counting is not split.
func TestBuildTagsSameTitledAgents(t *testing.T) {
	in := Input{
		Window:     Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)},
		Workspaces: []Workspace{{ID: "w1", Name: "项目"}, {ID: "w2", Name: "另一个"}},
		Agents: []Agent{
			{ID: "a", Title: "fix-card", CLI: "dscc", Place: "feat-a", WorkspaceID: "w1", State: StateDone, Started: at(t, "2026-11-02T07:41:00+08:00"), Ended: at(t, "2026-11-02T09:00:00+08:00")},
			{ID: "b", Title: "fix-card", CLI: "dscc", Place: "feat-a", WorkspaceID: "w1", State: StateDone, Started: at(t, "2026-11-02T07:52:00+08:00"), Ended: at(t, "2026-11-02T09:00:00+08:00")},
			{ID: "c", Title: "fix-card", CLI: "codex", Place: "feat-a", WorkspaceID: "w1", State: StateDone, Started: at(t, "2026-11-02T07:41:00+08:00"), Ended: at(t, "2026-11-02T09:00:00+08:00"), HasPlan: true, PlanDone: 1, PlanTotal: 3},
			{ID: "d", Title: "fix-card", CLI: "dscc", Place: "feat-a", WorkspaceID: "w2", State: StateDone, Started: at(t, "2026-11-02T07:41:00+08:00"), Ended: at(t, "2026-11-02T09:00:00+08:00")},
			{ID: "e", Title: "gw_ban", CLI: "dscc", Place: "feat-a", WorkspaceID: "w1", State: StateDone, Started: at(t, "2026-11-02T07:41:00+08:00"), Ended: at(t, "2026-11-02T09:00:00+08:00")},
		},
	}
	report := Build(in, at(t, "2026-11-02T20:00:00+08:00"))
	tags := map[string]string{}
	for _, w := range report.Workspaces {
		for _, a := range w.Agents {
			tags[a.ID] = a.NameTag
			if a.Title != in.Agents[0].Title && a.ID != "e" {
				t.Fatalf("title changed: %+v", a)
			}
		}
	}
	want := map[string]string{"a": "dscc · 07:41", "b": "dscc · 07:52", "c": "codex · 07:41", "d": "", "e": ""}
	if !reflect.DeepEqual(tags, want) {
		t.Fatalf("tags = %v, want %v", tags, want)
	}
	if len(report.Todos) != 1 || report.Todos[0].NameTag != "codex · 07:41" {
		t.Fatalf("todo = %+v", report.Todos)
	}
	md := report.Markdown()
	for _, s := range []string{"**fix-card · dscc · 07:41**", "**fix-card · dscc · 07:52**", "**fix-card · codex · 07:41**", "**gw\\_ban** · dscc"} {
		if !strings.Contains(md, s) {
			t.Fatalf("markdown lacks %q:\n%s", s, md)
		}
	}
}

// FT148-01: an Agent whose result was read while its CLI stays open is 空闲
// (open). It folds into one 「另有 N 个空闲 Agent」 line, is no todo, no 「等你」
// count and no content; the report says states are as of now.
func TestOpenAgentsFoldAndAreNotContent(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)}
	open := func(id string) Agent {
		return Agent{ID: id, Title: "开着的 " + id, CLI: "claude", WorkspaceID: "w1", State: StateOpen,
			Started: at(t, "2026-10-28T09:00:00+08:00"), HasPlan: true, PlanDone: 1, PlanTotal: 3}
	}
	in := Input{Window: w, Workspaces: []Workspace{{ID: "w1", Name: "A"}}, Agents: []Agent{open("o1"), open("o2")}}
	r := Build(in, w.To)
	if !r.Empty() {
		t.Fatal("open Agents alone are not content")
	}
	if len(r.Todos) != 0 {
		t.Fatalf("todos = %+v, want none for read results", r.Todos)
	}
	if wa, idle, _, _, _ := r.Workspaces[0].Counts(); wa+idle != 0 {
		t.Fatalf("waiting+idle = %d", wa+idle)
	}
	md := r.Markdown()
	for _, text := range []string{"状态为此刻的状态", "- 另有 2 个空闲 Agent"} {
		if !strings.Contains(md, text) {
			t.Fatalf("markdown missing %q:\n%s", text, md)
		}
	}
	if strings.Contains(md, "开着的") || strings.Contains(md, "等你看结果") {
		t.Fatalf("open Agents are listed:\n%s", md)
	}
}

// FT148-04: 「有内容」 is a change inside the window. Usage alone, read open
// Agents and a run that started before the window and is still going are
// not; an end, an error, a question, an unread result, a run started in the
// window, a schedule round or a merged commit is.
func TestEmptyMeansNoChangeInTheWindow(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)}
	before, inside := at(t, "2026-11-01T09:00:00+08:00"), at(t, "2026-11-02T09:00:00+08:00")
	agent := func(state string, started time.Time) Input {
		return Input{Window: w, Agents: []Agent{{ID: "a", Title: "t", State: state, Started: started, Ended: map[bool]time.Time{true: inside}[state == StateDone || state == StateError]}}}
	}
	cases := []struct {
		name  string
		in    Input
		empty bool
	}{
		{"usage only", Input{Window: w, Usage: Usage{HasData: true, Total: 5}}, true},
		{"open Agent", agent(StateOpen, before), true},
		{"running since before the window", agent(StateRunning, before), true},
		{"running, started inside", agent(StateRunning, inside), false},
		{"done inside", agent(StateDone, before), false},
		{"error inside", agent(StateError, before), false},
		{"waiting", agent(StateWaiting, before), false},
		{"unread result", agent(StateIdle, before), false},
		{"schedule round", Input{Window: w, Schedules: []ScheduleRun{{ID: "r", Name: "日报", Status: "done", Plan: inside}}}, false},
		{"merged commit", Input{Window: w, Merged: []Merged{{Repo: "/r", Total: 1}}}, false},
		{"push by a run going on since before the window", Input{Window: w, Agents: []Agent{{ID: "a", Title: "t", State: StateRunning, Started: before,
			Effects: []Effect{{At: inside, Kind: "external", What: "推送到远端"}}}}}, false},
		{"push before the window", Input{Window: w, Agents: []Agent{{ID: "a", Title: "t", State: StateRunning, Started: before,
			Effects: []Effect{{At: before, Kind: "external", What: "推送到远端"}}}}}, true},
	}
	for _, tc := range cases {
		if got := Build(tc.in, w.To).Empty(); got != tc.empty {
			t.Errorf("%s: Empty() = %v, want %v", tc.name, got, tc.empty)
		}
	}
}

// FT148-03: 「本地还有」 sits under its workspace heading in both the local
// and the outbound Markdown, unknown counts read 「—」, and it is state, not
// a change: a report with only this line stays empty for 「只在有内容时」.
func TestLocalLineRendersAndIsNotContent(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)}
	three, two, zero := 3, 2, 0
	in := Input{Window: w, Workspaces: []Workspace{{ID: "w1", Name: "A"}}, Local: []LocalRepo{
		{WorkspaceID: "w1", Name: "app", Uncommitted: &three, Unpushed: &two},
		{WorkspaceID: "w1", Name: "lib", Uncommitted: &zero, Unpushed: &two},
		{WorkspaceID: "w1", Name: "slow"},
	}}
	r := Build(in, w.To)
	want := "本地还有：app 仓库 3 个未提交文件、2 个未推送提交；lib 仓库 2 个未推送提交；slow 仓库 — 个未提交文件"
	for _, md := range []string{r.Markdown(), r.OutboundMarkdown()} {
		if !strings.Contains(md, "## A\n\n"+want+"\n") {
			t.Fatalf("markdown:\n%s", md)
		}
	}
	if !r.Empty() {
		t.Fatal("local changes alone are not content")
	}
}

// FT4-05 with WF-22: 「提交与对外操作」 lists every Agent or task with
// commits or with external/destructive commands inside the window, grouped
// by Agent in the report's order. This machine's copy lists each command
// (escaped, oldest first, failed and member marked); the outbound copy keeps
// only the counts. A window over one day dates each command.
func TestOutgoingGroupsEffectsUnderTheirAgent(t *testing.T) {
	w := Window{From: at(t, "2026-11-02T00:00:00+08:00"), To: at(t, "2026-11-02T20:00:00+08:00"), Loc: loc(t)}
	in := Input{Window: w, Workspaces: []Workspace{{ID: "w1", Name: "A"}}, Agents: []Agent{
		{ID: "push", Title: "发版", State: StateDone, Commits: ptr(2), Started: at(t, "2026-11-01T22:00:00+08:00"), Ended: at(t, "2026-11-02T11:00:00+08:00"),
			Effects: []Effect{
				{At: at(t, "2026-11-02T10:30:00+08:00"), Kind: "destructive", What: "强制推送", Command: "git push -f origin *x*", Failed: true, Member: "reviewer"},
				{At: at(t, "2026-11-01T23:00:00+08:00"), Kind: "external", What: "推送到远端", Command: "git push yesterday"},
				{At: at(t, "2026-11-02T10:00:00+08:00"), Kind: "external", What: "推送到远端", Command: "git push origin x"},
				{At: at(t, "2026-11-02T10:10:00+08:00"), Kind: "external", What: "推送到远端", Command: "git push origin y"},
			}},
		{ID: "quiet", Title: "只读", State: StateDone, Commits: ptr(0), Started: at(t, "2026-11-02T09:00:00+08:00"), Ended: at(t, "2026-11-02T09:10:00+08:00")},
	}, Tasks: []Agent{
		{ID: "t1", Title: "导出", State: StateDone, Commits: ptr(1), Started: at(t, "2026-11-02T08:00:00+08:00"), Ended: at(t, "2026-11-02T08:10:00+08:00")},
	}}
	r := Build(in, w.To)
	var got []string
	for _, a := range r.Workspaces[0].Outgoing() {
		got = append(got, a.ID+":"+EffectCounts(a.Effects))
	}
	if strings.Join(got, ",") != "push:推送到远端 ×2、强制推送 ×1,t1:" {
		t.Fatalf("outgoing = %v", got)
	}
	local, outbound := r.Markdown(), r.OutboundMarkdown()
	head := "### 提交与对外操作（2）\n- **发版** · 2 个提交 · 推送到远端 ×2、强制推送 ×1\n"
	rows := "  - 10:00 推送到远端 · git push origin x\n  - 10:10 推送到远端 · git push origin y\n  - 10:30 强制推送（失败） · reviewer · git push -f origin \\*x\\*\n- **导出** · 1 个提交\n"
	if !strings.Contains(local, head+rows) || strings.Contains(local, "yesterday") {
		t.Fatalf("local markdown:\n%s", local)
	}
	if !strings.Contains(outbound, head+"- **导出** · 1 个提交\n") || strings.Contains(outbound, "git push") {
		t.Fatalf("outbound markdown:\n%s", outbound)
	}
	in.Window.From = at(t, "2026-11-01T00:00:00+08:00")
	if md := Build(in, w.To).Markdown(); !strings.Contains(md, "  - 11-01 23:00 推送到远端 · git push yesterday\n") {
		t.Fatalf("multi-day markdown:\n%s", md)
	}
	if emptyOut := (WorkspaceReport{}).Outgoing(); emptyOut == nil || len(emptyOut) != 0 {
		t.Fatalf("empty Outgoing() = %#v, want non-nil empty slice", emptyOut)
	}
}

func TestHumanEdgeValues(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0"},
		{7, "7"},
		{999, "999"},
		{1000, "1,000"},
		{-1, "-1"},
		{-999, "-999"},
		{-1000, "-1,000"},
		{1234567890, "1,234,567,890"},
		{math.MaxInt64, "9,223,372,036,854,775,807"},
		{math.MinInt64, "-9,223,372,036,854,775,808"},
	}
	for _, tc := range cases {
		if got := human(tc.in); got != tc.want {
			t.Errorf("human(%d) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestMdInlineFastPathAndInvalidUTF8(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"", ""},
		{"普通标题 123 / abc", "普通标题 123 / abc"},
		{`a\b*c_d` + "`e[f]g<h>i#j|k", `a\\b\*c\_d` + "\\`e\\[f\\]g\\<h\\>i\\#j\\|k"},
		// Invalid UTF-8 without markdown metacharacters must still normalize to U+FFFD.
		{"commit \xff\xfe subject", "commit �� subject"},
		{"*bad\xff*", `\*bad` + "�" + `\*`},
	}
	for _, tc := range cases {
		if got := mdInline(tc.in); got != tc.want {
			t.Errorf("mdInline(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
