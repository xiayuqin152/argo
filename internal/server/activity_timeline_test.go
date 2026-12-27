package server

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

func sampleTeamView() teamView {
	t0 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	return teamView{
		Run: "run-a", WS: "ws-1", Terminal: "term-1", Title: "修复登录",
		UserTurns: []userTurnView{
			{NativeID: "u1", At: t0, Text: "帮我修好登录"},
			{NativeID: "", At: t0.Add(4 * time.Minute), Text: "再补一个测试"},
		},
		Process: []processItem{
			{Type: "message", At: t0, Role: "user", Text: "帮我修好登录"},
			{Type: "steps", At: t0.Add(time.Minute), Steps: []model.Entry{
				{Time: t0.Add(time.Minute), Text: "Read login.go", Ended: true},
				{Time: t0.Add(2 * time.Minute), Text: "Bash go test ./...", Failed: true},
			}},
		},
		Changes: []fileView{
			{Path: "/repo/login.go", Kind: "update", At: t0.Add(3 * time.Minute)},
			{Path: "/repo/login_test.go", Kind: "add", At: t0.Add(5 * time.Minute)},
		},
		Checkout: []checkoutNotice{
			{ID: "g1", Kind: "commit", At: t0.Add(6 * time.Minute), Repo: "/repo", Commit: "abc1234"},
		},
		Asks: []askView{
			{QuestionID: "q1", At: t0.Add(7 * time.Minute), Text: "要继续吗？"},
		},
		Effects: []effectView{
			{At: t0.Add(8 * time.Minute), Kind: "destructive", Text: "git push --force", Failed: false},
		},
	}
}

func TestCollectRunEventsCoversEverySource(t *testing.T) {
	events := collectRunEvents(sampleTeamView())
	counts := map[string]int{}
	for _, ev := range events {
		counts[ev.Type]++
		if ev.WS != "ws-1" || ev.Run != "run-a" || ev.Terminal != "term-1" || ev.Agent != "修复登录" {
			t.Fatalf("事件身份字段缺失：%+v", ev)
		}
	}
	want := map[string]int{
		activityMessage: 2, activityTool: 2, activityChange: 2,
		activityGit: 1, activityAsk: 1, activityEffect: 1,
	}
	for typ, n := range want {
		if counts[typ] != n {
			t.Errorf("类型 %s 有 %d 条，期望 %d 条（全部计数：%v）", typ, counts[typ], n, counts)
		}
	}
	// 文件改动点回 file 目标并带路径；其余点回会话。
	var sawFile, sawSession bool
	for _, ev := range events {
		switch ev.Target.Kind {
		case "file":
			sawFile = true
			if ev.Target.Path == "" || ev.Path == "" {
				t.Fatalf("file 目标缺少路径：%+v", ev)
			}
		case "session":
			sawSession = true
			if ev.Target.Run != "run-a" || ev.Target.Terminal != "term-1" {
				t.Fatalf("session 目标不完整：%+v", ev.Target)
			}
		default:
			t.Fatalf("未知点回目标：%q", ev.Target.Kind)
		}
	}
	if !sawFile || !sawSession {
		t.Fatalf("应同时存在 file 与 session 目标，got file=%v session=%v", sawFile, sawSession)
	}
	// 失败标记从工具步骤透传。
	var failedTool bool
	for _, ev := range events {
		if ev.Type == activityTool && ev.Failed {
			failedTool = true
		}
	}
	if !failedTool {
		t.Fatal("失败的工具调用应保留 failed 标记")
	}
	// 消息块不重复产生工具事件之外的消息（消息由 UserTurns 承载）。
	if counts[activityMessage] != 2 {
		t.Fatalf("Process 的 message 块不应重复计数，实际消息事件 %d 条", counts[activityMessage])
	}
}

func TestCollectRunEventsSkipsZeroTimes(t *testing.T) {
	v := sampleTeamView()
	v.UserTurns = append(v.UserTurns, userTurnView{NativeID: "u-zero", Text: "无时间"})
	v.Changes = append(v.Changes, fileView{Path: "/repo/x.go", At: time.Time{}})
	events := collectRunEvents(v)
	for _, ev := range events {
		if ev.At.IsZero() {
			t.Fatalf("零时间事件不应进入时间线：%+v", ev)
		}
	}
}

// bughunt7 #8: 事件 id 必须由记录自身决定，不能是滑动窗口里的下标。
// 窗口前移一条后，留存事件的 id 必须保持不变。
func TestActivityEventIDsStableWhenWindowSlides(t *testing.T) {
	base := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	step := func(i int) model.Entry {
		return model.Entry{Time: base.Add(time.Duration(i) * time.Second), Role: "step", Text: "Bash step-" + strconv.Itoa(i)}
	}
	view := func(steps []model.Entry) teamView {
		return teamView{Run: "run1", WS: "ws1", Terminal: "t1", Title: "agent",
			Process: []processItem{{Type: "steps", Steps: steps}}}
	}
	mkSteps := func(from, to int) []model.Entry {
		out := make([]model.Entry, 0, to-from)
		for i := from; i < to; i++ {
			out = append(out, step(i))
		}
		return out
	}
	// read 1: 0..59（达到 MaxSteps 上限）；read 2: 新增一次调用，窗口滑到 1..60。
	first := collectRunEvents(view(mkSteps(0, model.MaxSteps)))
	second := collectRunEvents(view(mkSteps(1, model.MaxSteps+1)))
	idByKey := func(evs []activityEvent) map[string]string {
		m := map[string]string{}
		for _, e := range evs {
			m[e.At.UTC().Format(time.RFC3339Nano)+"|"+e.Text] = e.ID
		}
		return m
	}
	a, b := idByKey(first), idByKey(second)
	var changed, same int
	for k, id := range a {
		if other, ok := b[k]; ok {
			if other != id {
				changed++
			} else {
				same++
			}
		}
	}
	if changed != 0 {
		t.Fatalf("窗口滑动后 %d 条留存事件改号（%d 条保持），id 必须稳定", changed, same)
	}
	if same == 0 {
		t.Fatal("两次读取没有任何可匹配的留存事件")
	}
	// 新滑入的第 60 步拿到自己的稳定 id，且不与既有 id 冲突。
	ids := map[string]bool{}
	for _, e := range second {
		if ids[e.ID] {
			t.Fatalf("第二次读取出现重复 id：%q", e.ID)
		}
		ids[e.ID] = true
	}
}

// 同一毫秒、同一内容的重复步骤（例如轮询命令）用内容指纹 + 同指纹出现
// 序号区分；序号按指纹分组计数，与数组位置无关，所以前面插入别的事件
// 不会改变它们的 id。
func TestActivityEventIDsDeduplicateIdenticalRecords(t *testing.T) {
	at := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	identical := func() model.Entry { return model.Entry{Time: at, Role: "step", Text: "Bash git status"} }
	view := teamView{Run: "r", WS: "w", Terminal: "t", Title: "agent",
		Process: []processItem{{Type: "steps", Steps: []model.Entry{identical(), identical(), identical()}}}}
	events := collectRunEvents(view)
	if len(events) != 3 {
		t.Fatalf("三条同内容步骤应产生三条事件，got %d", len(events))
	}
	ids := map[string]int{}
	for _, e := range events {
		ids[e.ID]++
		if ids[e.ID] > 1 {
			t.Fatalf("同内容事件 id 冲突：%q", e.ID)
		}
	}
	// 第一条无序号后缀，后两条带 -1 / -2。
	joined := events[0].ID + " " + events[1].ID + " " + events[2].ID
	if !strings.Contains(joined, "-1") || !strings.Contains(joined, "-2") {
		t.Fatalf("同指纹重复应带出现序号，got %s", joined)
	}
	// 在前面插入一条不同的步骤后，原三条同内容事件的 id 不变。
	view2 := teamView{Run: "r", WS: "w", Terminal: "t", Title: "agent",
		Process: []processItem{{Type: "steps", Steps: []model.Entry{
			{Time: at.Add(-time.Second), Role: "step", Text: "Read README.md"},
			identical(), identical(), identical(),
		}}}}
	events2 := collectRunEvents(view2)
	var tail []string
	for _, e := range events2 {
		if e.Text == "Bash git status" {
			tail = append(tail, e.ID)
		}
	}
	var head []string
	for _, e := range events {
		head = append(head, e.ID)
	}
	if len(tail) != 3 || strings.Join(tail, ",") != strings.Join(head, ",") {
		t.Fatalf("前置插入不应改变同内容事件 id：before=%v after=%v", head, tail)
	}
}

// 文件改动用「时间+路径+类型」指纹，同一文件不同时间的多次编辑各自稳定。
func TestChangeEventIDsUseContentFingerprint(t *testing.T) {
	t0 := time.Date(2026, 11, 11, 10, 0, 0, 0, time.UTC)
	v := teamView{Run: "r", WS: "w", Terminal: "t", Title: "agent", Changes: []fileView{
		{Path: "/repo/a.go", Kind: "update", At: t0},
		{Path: "/repo/a.go", Kind: "update", At: t0.Add(time.Minute)},
		{Path: "/repo/b.go", Kind: "add", At: t0.Add(2 * time.Minute)},
	}}
	events := collectRunEvents(v)
	if len(events) != 3 {
		t.Fatalf("三条改动应产生三条事件，got %d", len(events))
	}
	seen := map[string]bool{}
	for _, e := range events {
		if seen[e.ID] {
			t.Fatalf("改动事件 id 冲突：%q", e.ID)
		}
		seen[e.ID] = true
		if !strings.HasPrefix(e.ID, "r/c/") {
			t.Fatalf("改动事件 id 命名空间错误：%q", e.ID)
		}
	}
	// id 不含数组下标特征（纯十六进制指纹，首条无 -n 后缀）。
	for _, e := range events {
		body := strings.TrimPrefix(e.ID, "r/c/")
		if strings.ContainsAny(body, "/") {
			t.Fatalf("id 主体不应再嵌套序号路径：%q", e.ID)
		}
	}
}

func TestCollectApprovalEvents(t *testing.T) {
	t0 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	approvals := []agentApprovalView{
		{ID: "ap1", Run: "r1", Terminal: "t1", Workspace: "ws-1", Method: "DELETE", Path: "/api/sessions/x",
			Capability: "destructive", Summary: "删除本地会话 x", Status: "approved", CreatedAt: t0},
		{ID: "ap-zero", Run: "r2", Workspace: "ws-2", Status: "pending", CreatedAt: time.Time{}},
		{ID: "ap2", Run: "r1", Terminal: "t1", Workspace: "ws-1", Method: "POST", Path: "/api/workspaces",
			Capability: "write-global", Summary: "", Status: "rejected", CreatedAt: t0.Add(time.Minute)},
	}
	events := collectApprovalEvents(approvals)
	if len(events) != 2 {
		t.Fatalf("零时间审批应跳过，期望 2 条，got %d", len(events))
	}
	for _, ev := range events {
		if ev.Type != activityApproval {
			t.Fatalf("类型应为 approval，got %q", ev.Type)
		}
		if ev.ID != "approval/"+ev.ID[len("approval/"):] || !strings.HasPrefix(ev.ID, "approval/") {
			t.Fatalf("审批事件 id 应带 approval/ 前缀：%q", ev.ID)
		}
		if ev.Target.Kind != "session" || ev.Target.Run != ev.Run {
			t.Fatalf("审批点回应为发起 run 的会话：%+v", ev.Target)
		}
	}
	// 空摘要回退到 Method+Path；状态进入 Kind。
	first, second := events[0], events[1]
	if first.Text != "删除本地会话 x" || first.Kind != "approved" {
		t.Fatalf("第一条摘要/状态错误：%+v", first)
	}
	if second.Text != "POST /api/workspaces" || second.Kind != "rejected" {
		t.Fatalf("空摘要应回退 Method Path，状态透传：%+v", second)
	}
	// 时间升序。
	if !second.At.After(first.At) {
		t.Fatal("审批事件应按输入顺序保留并可被全局排序")
	}
}

func TestSortActivityEventsDeterministic(t *testing.T) {
	t0 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	mk := func(id string, at time.Time) activityEvent {
		return activityEvent{ID: id, At: at}
	}
	events := []activityEvent{
		mk("run-b/t/1", t0.Add(2*time.Minute)),
		mk("run-a/m/1", t0),
		mk("run-a/t/9", t0.Add(2*time.Minute)), // 与第一条同时间，按 ID 定序
		mk("run-a/t/1", t0.Add(time.Minute)),
	}
	sortActivityEvents(events)
	got := []string{}
	for _, ev := range events {
		got = append(got, ev.ID)
	}
	want := []string{"run-a/m/1", "run-a/t/1", "run-a/t/9", "run-b/t/1"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("排序结果 %v，期望 %v", got, want)
		}
	}
}

func TestFilterActivityEvents(t *testing.T) {
	t0 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	events := []activityEvent{
		{ID: "1", At: t0, Type: activityMessage, WS: "ws-1", Run: "r1", Agent: "修复登录", Text: "修登录", Target: activityTarget{Kind: "session"}},
		{ID: "2", At: t0.Add(time.Minute), Type: activityChange, WS: "ws-1", Run: "r1", Agent: "修复登录", Text: "/repo/login.go", Path: "/repo/login.go"},
		{ID: "3", At: t0.Add(2 * time.Minute), Type: activityTool, WS: "ws-2", Run: "r2", Agent: "浏览器巡检", Text: "open platform"},
		{ID: "4", At: t0.Add(3 * time.Minute), Type: activityGit, WS: "ws-2", Run: "r2", Agent: "浏览器巡检", Text: "abc commit"},
	}
	sortActivityEvents(events)

	// 工作区 + 类型组合。
	got := filterActivityEvents(events, activityFilter{Types: map[string]bool{activityTool: true}, WS: "ws-2"})
	if len(got) != 1 || got[0].ID != "3" {
		t.Fatalf("ws+type 过滤结果错误：%+v", got)
	}
	// run 过滤。
	got = filterActivityEvents(events, activityFilter{Run: "r1"})
	if len(got) != 2 {
		t.Fatalf("run 过滤应剩 2 条，got %d", len(got))
	}
	// 关键字匹配路径与 Agent 名，大小写不敏感。
	got = filterActivityEvents(events, activityFilter{Query: "LOGIN"})
	if len(got) != 1 || got[0].ID != "2" {
		t.Fatalf("关键字 LOGIN 只应命中文件路径一条，got %+v", got)
	}
	got = filterActivityEvents(events, activityFilter{Query: "登录"})
	if len(got) != 2 {
		t.Fatalf("关键字「登录」应命中消息与文件所在 Agent 的消息两条，got %d", len(got))
	}
	// 时间窗。
	got = filterActivityEvents(events, activityFilter{From: t0.Add(90 * time.Second), To: t0.Add(3 * time.Minute)})
	if len(got) != 2 || got[0].ID != "3" || got[1].ID != "4" {
		t.Fatalf("时间窗过滤失败：%+v", got)
	}
}

func TestActivityCursorRoundTripAndPaging(t *testing.T) {
	t0 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	events := make([]activityEvent, 5)
	for i := range events {
		events[i] = activityEvent{ID: "r/e/" + string(rune('a'+i)), At: t0.Add(time.Duration(i) * time.Minute)}
	}
	sortActivityEvents(events)
	page1, cursor := pageActivityEvents(events, 3)
	if len(page1) != 3 || page1[0].ID != events[2].ID {
		t.Fatalf("第一页应取最新 3 条且保持升序，got %+v", page1)
	}
	if cursor == "" {
		t.Fatal("超出一页时必须返回游标")
	}
	decoded, ok := decodeActivityCursor(cursor)
	if !ok || decoded.ID != page1[0].ID || decoded.At != page1[0].At.UnixNano() {
		t.Fatalf("游标解码不匹配：%+v vs %+v", decoded, page1[0])
	}
	// 第二页取严格早于游标的事件。
	rest := filterActivityEvents(events, activityFilter{Cursor: decoded, HasCursor: true})
	page2, cursor2 := pageActivityEvents(rest, 3)
	if len(page2) != 2 || page2[0].ID != events[0].ID || page2[1].ID != events[1].ID {
		t.Fatalf("第二页应为最早 2 条，got %+v", page2)
	}
	if cursor2 != "" {
		t.Fatal("最后一页不应再有游标")
	}
	// 坏游标被拒绝。
	if _, ok := decodeActivityCursor("***"); ok {
		t.Fatal("非法 base64 游标应解码失败")
	}
}

// bughunt7 #8 回归：第一次读取拿到游标后，数据里新增了事件（窗口滑动），
// 用旧游标翻第二页时，已交付的事件不能重复、更早的事件不能漏。游标绑定
// 的是稳定 id + 时间，而不是数组下标。
func TestPagingStableAcrossReadsWithNewEvents(t *testing.T) {
	t0 := time.Date(2026, 11, 11, 9, 0, 0, 0, time.UTC)
	mk := func(i int) activityEvent {
		return activityEvent{ID: "r/t/" + strconv.Itoa(1000+i), At: t0.Add(time.Duration(i) * time.Minute)}
	}
	// 第一次读取：4 条，每页 2 条 → 第一页是最新 2 条（index 2、3）。
	read1 := []activityEvent{mk(0), mk(1), mk(2), mk(3)}
	sortActivityEvents(read1)
	page1, cursor := pageActivityEvents(read1, 2)
	if len(page1) != 2 {
		t.Fatalf("第一页应有 2 条，got %d", len(page1))
	}
	decoded, ok := decodeActivityCursor(cursor)
	if !ok {
		t.Fatal("游标解码失败")
	}
	// 第二次读取：在末尾新增 2 条事件（模拟新工具调用），整体变成 6 条；
	// 旧事件 id 完全不变（稳定标识的核心保证）。
	read2 := []activityEvent{mk(0), mk(1), mk(2), mk(3), mk(4), mk(5)}
	sortActivityEvents(read2)
	rest := filterActivityEvents(read2, activityFilter{Cursor: decoded, HasCursor: true})
	page2, _ := pageActivityEvents(rest, 2)
	// 第二页只含严格早于游标的 index 0、1，不含已交付的 2、3，也不含新增的 4、5。
	gotIDs := map[string]bool{}
	for _, e := range page2 {
		gotIDs[e.ID] = true
	}
	want := map[string]bool{mk(0).ID: true, mk(1).ID: true}
	if len(page2) != 2 || len(gotIDs) != 2 {
		t.Fatalf("第二页应恰好 2 条，got %+v", page2)
	}
	for id := range want {
		if !gotIDs[id] {
			t.Fatalf("第二页漏掉更早事件 %q", id)
		}
	}
	for _, e := range page1 {
		if gotIDs[e.ID] {
			t.Fatalf("第一页已交付的 %q 在第二页重复", e.ID)
		}
	}
	// 合并两页（前端 mergeEvents 的等价动作）在读取区间内不重不漏。
	merged := map[string]bool{}
	for _, e := range append(append([]activityEvent{}, page1...), page2...) {
		if merged[e.ID] {
			t.Fatalf("合并后重复 id %q", e.ID)
		}
		merged[e.ID] = true
	}
	if len(merged) != 4 {
		t.Fatalf("两次读取的旧区间应合并出 4 个唯一事件，got %d", len(merged))
	}
}

func TestClipActivityText(t *testing.T) {
	if got := clipActivityText("  多行\n\t折叠  "); got != "多行 折叠" {
		t.Fatalf("空白折叠错误：%q", got)
	}
	long := make([]rune, activityClipText+10)
	for i := range long {
		long[i] = '字'
	}
	got := clipActivityText(string(long))
	if r := []rune(got); len(r) != activityClipText+1 || r[activityClipText] != '…' {
		t.Fatalf("超长文本应截到 %d 字加省略号，实际 %d 字", activityClipText, len(r))
	}
}

// handler 层：参数校验、空结果形状与 sources 口径。
func TestActivityTimelineHandlerValidationAndShape(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, fastTiming())
	// 未认证拒绝。
	if w := e.do(http.MethodGet, "/api/activity", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("无 token 应 401，got %d", w.Code)
	}
	// 坏参数。
	for _, target := range []string{
		"/api/activity?limit=0",
		"/api/activity?limit=9999",
		"/api/activity?type=bogus",
		"/api/activity?from=not-a-time",
		"/api/activity?cursor=***",
	} {
		if w := e.do(http.MethodGet, target, nil, bearer); w.Code != http.StatusBadRequest {
			t.Fatalf("%s 应 400，got %d: %s", target, w.Code, w.Body.String())
		}
	}
	// 反转时间窗。
	if w := e.do(http.MethodGet, "/api/activity?from=2026-11-10T10:00:00Z&to=2026-11-10T09:00:00Z", nil, bearer); w.Code != http.StatusBadRequest {
		t.Fatalf("反转时间窗应 400，got %d", w.Code)
	}
	// 空结果仍是完整合约。
	var ok struct {
		Items   []activityEvent   `json:"items"`
		HasMore bool              `json:"hasMore"`
		Sources map[string]any    `json:"sources"`
		Window  map[string]string `json:"window"`
	}
	e.api(http.MethodGet, "/api/activity", nil, &ok)
	if len(ok.Items) != 0 || ok.HasMore {
		t.Fatalf("无 Agent 时应为空列表且无下一页，got %+v", ok)
	}
	if ok.Sources == nil || len(ok.Sources["missing"].([]any)) == 0 {
		t.Fatalf("sources 必须写明来源与缺口，got %+v", ok.Sources)
	}
	if ok.Window["from"] == "" || ok.Window["to"] == "" {
		t.Fatalf("window 字段缺失：%+v", ok.Window)
	}
}

// 端到端：启动一个假 Agent 并写入真实形态的 Claude transcript，时间线
// 接口必须解析出其中的用户消息与工具调用；ws 过滤按工作区生效。
func TestActivityTimelineHandlerWithAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond})
	fakeAgent(t, e)
	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	if term.Agent == nil {
		t.Fatalf("启动假 Agent 失败：%+v", term)
	}
	m, err := store.Manifest(term.Agent.Run)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	records := []map[string]any{
		{"type": "user", "uuid": "u-timeline-1", "timestamp": now.Add(-time.Minute),
			"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "帮我修好登录流程"}}}},
		{"type": "assistant", "uuid": "a-timeline-1", "timestamp": now.Add(-30 * time.Second),
			"message": map[string]any{"role": "assistant", "content": []any{
				map[string]any{"type": "tool_use", "id": "tool-1", "name": "Bash", "input": map[string]any{"command": "go test ./..."}}}}},
	}
	var lines []string
	for _, r := range records {
		b, _ := json.Marshal(r)
		lines = append(lines, string(b))
	}
	write(t, filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl"), strings.Join(lines, "\n")+"\n")

	// hub 的下一次加载解析 transcript；轮询直到时间线出现该会话的事件。
	deadline := time.Now().Add(10 * time.Second)
	var resp struct {
		Items []activityEvent `json:"items"`
	}
	for {
		e.api(http.MethodGet, "/api/activity?ws="+ws, nil, &resp)
		if len(resp.Items) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("transcript 写入后时间线始终为空")
		}
		time.Sleep(30 * time.Millisecond)
	}
	var sawMessage, sawTool bool
	for _, ev := range resp.Items {
		if ev.WS != ws {
			t.Fatalf("ws 过滤泄漏了其他工作区事件：%+v", ev)
		}
		if ev.Target.Kind == "" || ev.ID == "" || ev.At.IsZero() {
			t.Fatalf("事件合约字段不完整：%+v", ev)
		}
		switch ev.Type {
		case activityMessage:
			sawMessage = true
			if !strings.Contains(ev.Text, "登录流程") {
				t.Fatalf("用户消息摘要错误：%q", ev.Text)
			}
		case activityTool:
			sawTool = true
		}
	}
	if !sawMessage || !sawTool {
		t.Fatalf("应同时解析出用户消息与工具调用，got message=%v tool=%v", sawMessage, sawTool)
	}
	// 不匹配的工作区返回空。
	var empty struct {
		Items []activityEvent `json:"items"`
	}
	e.api(http.MethodGet, "/api/activity?ws=ws-does-not-exist", nil, &empty)
	if len(empty.Items) != 0 {
		t.Fatalf("不存在的工作区应返回空，got %d 条", len(empty.Items))
	}
}

func TestActivityCollectRunEventsNamespacesMessageGitAskIDsAcrossRuns(t *testing.T) {
	t0 := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	mkView := func(run, term string) teamView {
		return teamView{
			Run: run, WS: "ws-1", Terminal: term, Title: "agent-" + run,
			UserTurns: []userTurnView{
				{NativeID: "u-shared", At: t0, Text: "same user prompt"},
				{NativeID: "", At: t0.Add(time.Second), Text: "same fallback prompt"},
			},
			Checkout: []checkoutNotice{
				{ID: "g-shared", Kind: "commit", At: t0.Add(2 * time.Second), Repo: "/repo", Commit: "abc1234"},
			},
			Asks: []askView{
				{QuestionID: "q-shared", At: t0.Add(3 * time.Second), Text: "approve?"},
			},
		}
	}

	evA := collectRunEvents(mkView("run-a", "term-a"))
	evB := collectRunEvents(mkView("run-b", "term-b"))
	if len(evA) != 4 || len(evB) != 4 {
		t.Fatalf("expected 4 events per run, got run-a=%d run-b=%d", len(evA), len(evB))
	}
	for _, ev := range evA {
		if !strings.HasPrefix(ev.ID, "run-a/") {
			t.Fatalf("run-a event ID not namespaced with run: %+v", ev)
		}
	}
	for _, ev := range evB {
		if !strings.HasPrefix(ev.ID, "run-b/") {
			t.Fatalf("run-b event ID not namespaced with run: %+v", ev)
		}
	}

	// Combine in both orders and confirm deterministic sorting and zero ID collisions.
	allAB := append(append([]activityEvent{}, evA...), evB...)
	allBA := append(append([]activityEvent{}, evB...), evA...)
	sortActivityEvents(allAB)
	sortActivityEvents(allBA)
	if len(allAB) != 8 {
		t.Fatalf("expected 8 combined events, got %d", len(allAB))
	}
	seenIDs := map[string]bool{}
	for i := range allAB {
		if allAB[i].ID != allBA[i].ID {
			t.Fatalf("non-deterministic sort at %d: %q vs %q", i, allAB[i].ID, allBA[i].ID)
		}
		if seenIDs[allAB[i].ID] {
			t.Fatalf("duplicate event ID across runs: %q", allAB[i].ID)
		}
		seenIDs[allAB[i].ID] = true
	}

	// Paginate backwards with limit=1 using nextCursor; every event from both
	// runs must be returned exactly once without dropping the sibling run's event.
	var collected []activityEvent
	var filter activityFilter
	for step := 0; step < 20; step++ {
		filtered := filterActivityEvents(allAB, filter)
		sortActivityEvents(filtered)
		page, next := pageActivityEvents(filtered, 1)
		if len(page) != 1 {
			t.Fatalf("step %d: expected 1 item per page, got %d", step, len(page))
		}
		collected = append(collected, page[0])
		if next == "" {
			break
		}
		cur, ok := decodeActivityCursor(next)
		if !ok {
			t.Fatalf("step %d: invalid cursor %q", step, next)
		}
		filter = activityFilter{Cursor: cur, HasCursor: true}
	}
	if len(collected) != len(allAB) {
		t.Fatalf("limit=1 pagination dropped events: collected %d, want %d", len(collected), len(allAB))
	}
	for i := range allAB {
		want := allAB[len(allAB)-1-i]
		got := collected[i]
		if got.ID != want.ID || got.Run != want.Run {
			t.Fatalf("page %d: got (%s, %s), want (%s, %s)", i, got.Run, got.ID, want.Run, want.ID)
		}
	}
}
