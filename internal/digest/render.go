package digest

import (
	"loom/internal/nametags"

	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Markdown renders the review for this machine: the web overlay's copy and
// download and the CLI's --markdown. It is built from titles, states, counts
// and usage, plus the requirement ledger's one-line wording, evidence and
// reasons (FT24-01).
func (r Report) Markdown() string { return r.markdown(true) }

// OutboundMarkdown is the off-machine message (scheduled and manual send). It
// keeps the v1.46 boundary: the requirement section is counts only, no user
// wording, evidence or reasons.
func (r Report) OutboundMarkdown() string { return r.markdown(false) }

func (r Report) markdown(local bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n", r.Title())
	fmt.Fprintf(&b, "时间：%s – %s（%s）· 状态为此刻的状态\n", stamp(r.From), stamp(r.To), r.Timezone)
	if len(r.Notes) > 0 {
		b.WriteString("\n")
		for _, n := range r.Notes {
			fmt.Fprintf(&b, "> %s\n", mdInline(n))
		}
	}
	merged := false
	for _, m := range r.Merged {
		merged = merged || m.Total > 0
	}
	if len(r.Workspaces) == 0 && !merged {
		b.WriteString("\n这段时间没有需要回顾的内容。\n")
	}
	for i := range r.Workspaces {
		w := &r.Workspaces[i]
		fmt.Fprintf(&b, "\n## %s\n", mdInline(w.Name))
		if line := LocalLine(w.Local); line != "" {
			fmt.Fprintf(&b, "\n%s\n", mdInline(line))
		}
		if len(w.Agents)+len(w.Tasks)+len(w.Races)+len(w.Schedules)+len(w.Requirements) == 0 {
			b.WriteString("\n这段时间没有需要回顾的内容。\n")
			continue
		}
		var waiting, idle, problems, running, done []*Agent
		openCount := 0
		partition := func(list []Agent) {
			for j := range list {
				a := &list[j]
				switch a.State {
				case StateWaiting:
					waiting = append(waiting, a)
				case StateIdle:
					idle = append(idle, a)
				case StateError, StateStuck:
					problems = append(problems, a)
				case StateRunning:
					running = append(running, a)
				case StateDone:
					done = append(done, a)
				case StateOpen:
					openCount++
				}
			}
		}
		partition(w.Agents)
		partition(w.Tasks)
		writeAgents(&b, "等你处理", waiting, r.Usage.Currency)
		writeAgents(&b, "等你看结果", idle, r.Usage.Currency)
		writeAgents(&b, "出错/卡住", problems, r.Usage.Currency)
		writeAgents(&b, "运行中", running, r.Usage.Currency)
		writeAgents(&b, "已完成", done, r.Usage.Currency)
		if openCount > 0 {
			fmt.Fprintf(&b, "\n- 另有 %d 个空闲 Agent（结果已看过，CLI 仍开着）\n", openCount)
		}
		writeOutgoing(&b, w, r.To.Sub(r.From) > 24*time.Hour, local)
		writeRaces(&b, w.Races)
		writeSchedules(&b, w.Schedules)
		writeRequirements(&b, w.Requirements, local)
	}
	writeMerged(&b, r.Merged, local)
	writeUsage(&b, r.Usage, local)
	writeTodos(&b, r.Todos)
	if len(r.Warnings) > 0 {
		b.WriteString("\n## 数据提示\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "- %s\n", mdInline(w))
		}
	}
	return b.String()
}

func writeAgents(b *strings.Builder, heading string, list []*Agent, currency string) {
	if len(list) == 0 {
		return
	}
	fmt.Fprintf(b, "\n### %s（%d）\n", heading, len(list))
	for _, a := range list {
		kind := ""
		if a.Kind == KindTask {
			kind = " · 外派"
		}
		if a.Leader {
			kind += " · Lead"
		}
		line := fmt.Sprintf("- **%s** · %s%s", mdInline(nametags.Join(a.Title, a.NameTag)), mdInline(firstNonEmpty(a.CLI, "未知 CLI")), kind)
		if !a.Started.IsZero() {
			line += " · 用时 " + duration(a.DurationSec)
		}
		if a.HasPlan {
			line += fmt.Sprintf(" · 计划 %d/%d", a.PlanDone, a.PlanTotal)
		}
		line += " · 改动 " + count(a.Files) + " 文件 / " + count(a.Commits) + " 提交"
		if a.OutputTokens != nil {
			line += " · 输出 " + human(*a.OutputTokens) + " token"
			if a.Cost != nil {
				line += " · 成本 " + cost(a.Cost, a.CostPartial, currency)
			}
		}
		if a.Reason != "" {
			line += " · " + mdInline(a.Reason)
		}
		b.WriteString(line + "\n")
	}
}

func isOutgoing(a *Agent) bool {
	return len(a.Effects) > 0 || (a.Commits != nil && *a.Commits > 0)
}

// Outgoing (FT4-05 with WF-22) is the workspace's 「提交与对外操作」: every
// Agent or task with commits or with external/destructive commands in the
// window, in the report's order.
func (w WorkspaceReport) Outgoing() []Agent {
	out := []Agent{}
	for i := range w.Agents {
		if isOutgoing(&w.Agents[i]) {
			out = append(out, w.Agents[i])
		}
	}
	for i := range w.Tasks {
		if isOutgoing(&w.Tasks[i]) {
			out = append(out, w.Tasks[i])
		}
	}
	return out
}

// EffectCounts is 「推送到远端 ×2、强制推送 ×1」, in first-seen order.
func EffectCounts(list []Effect) string {
	n := map[string]int{}
	order := []string{}
	for _, e := range list {
		if n[e.What] == 0 {
			order = append(order, e.What)
		}
		n[e.What]++
	}
	parts := make([]string, len(order))
	for i, what := range order {
		parts[i] = fmt.Sprintf("%s ×%d", what, n[what])
	}
	return strings.Join(parts, "、")
}

// writeOutgoing renders Outgoing. This machine's copy lists each command
// under its Agent; the outbound one keeps the counts (local false).
func writeOutgoing(b *strings.Builder, w *WorkspaceReport, days, local bool) {
	var list []*Agent
	for i := range w.Agents {
		if isOutgoing(&w.Agents[i]) {
			list = append(list, &w.Agents[i])
		}
	}
	for i := range w.Tasks {
		if isOutgoing(&w.Tasks[i]) {
			list = append(list, &w.Tasks[i])
		}
	}
	if len(list) == 0 {
		return
	}
	fmt.Fprintf(b, "\n### 提交与对外操作（%d）\n", len(list))
	for _, a := range list {
		line := "- **" + mdInline(nametags.Join(a.Title, a.NameTag)) + "**"
		if a.Commits != nil && *a.Commits > 0 {
			line += fmt.Sprintf(" · %d 个提交", *a.Commits)
		}
		if len(a.Effects) > 0 {
			line += " · " + mdInline(EffectCounts(a.Effects))
		}
		if a.EffectsCapped {
			line += " · 只记了最近 50 条"
		}
		b.WriteString(line + "\n")
		if !local {
			continue
		}
		for _, e := range a.Effects {
			when := e.At.Format("15:04")
			if days {
				when = e.At.Format("01-02 15:04")
			}
			row := "  - " + when + " " + mdInline(e.What)
			if e.Failed {
				row += "（失败）"
			}
			if e.Member != "" {
				row += " · " + mdInline(e.Member)
			}
			b.WriteString(row + " · " + mdInline(e.Command) + "\n")
		}
	}
}

func writeRaces(b *strings.Builder, list []Race) {
	if len(list) == 0 {
		return
	}
	fmt.Fprintf(b, "\n### 同题比较（%d）\n", len(list))
	for _, race := range list {
		fmt.Fprintf(b, "- **%s** · %s", mdInline(race.ID), mdInline(race.Reason))
		if len(race.Members) > 0 {
			rows := make([]string, 0, len(race.Members))
			for _, m := range race.Members {
				row := fmt.Sprintf("%s（%s，%s", mdInline(m.Name), mdInline(firstNonEmpty(m.CLI, "未知 CLI")), stateLabel(m.State))
				if m.Check != "" && m.Check != "none" {
					row += "，" + checkLabel(m.Check)
				}
				row += fmt.Sprintf("，%d 文件/%d 提交）", m.Files, m.Commits)
				if m.Winner {
					row = "胜者 " + row
				}
				rows = append(rows, row)
			}
			fmt.Fprintf(b, "：%s", strings.Join(rows, "；"))
		}
		b.WriteString("\n")
	}
}

func writeSchedules(b *strings.Builder, list []ScheduleRun) {
	if len(list) == 0 {
		return
	}
	fmt.Fprintf(b, "\n### 定时任务（%d）\n", len(list))
	for _, run := range list {
		line := fmt.Sprintf("- **%s** · %s", mdInline(run.Name), scheduleStatus(run.Status))
		if !run.Plan.IsZero() {
			line += " · " + run.Plan.Format("15:04")
		}
		if run.Reason != "" {
			line += " · " + mdInline(run.Reason)
		}
		b.WriteString(line + "\n")
	}
}

// LocalLine is a workspace's 「本地还有」 sentence (FT148-03), "" when
// nothing is local. Names and counts only, so the outbound copy carries it.
func LocalLine(list []LocalRepo) string {
	parts := make([]string, 0, len(list))
	num := func(n *int) string {
		if n == nil {
			return "—"
		}
		return strconv.Itoa(*n)
	}
	for _, l := range list {
		bits := []string{}
		if l.Uncommitted == nil || *l.Uncommitted > 0 {
			bits = append(bits, num(l.Uncommitted)+" 个未提交文件")
		}
		if l.Unpushed != nil && *l.Unpushed > 0 {
			bits = append(bits, num(l.Unpushed)+" 个未推送提交")
		}
		parts = append(parts, l.Name+" 仓库 "+strings.Join(bits, "、"))
	}
	if len(parts) == 0 {
		return ""
	}
	return "本地还有：" + strings.Join(parts, "；")
}

// ReqLabel is the section's word for a ledger status.
func ReqLabel(status string) string {
	switch status {
	case ReqDone:
		return "完成"
	case ReqDoing:
		return "进行中"
	case ReqOpen:
		return "待办"
	case ReqDeclined:
		return "不做"
	case ReqSuperseded:
		return "被取代"
	}
	return status
}

func writeRequirements(b *strings.Builder, list []Requirement, local bool) {
	if len(list) == 0 {
		return
	}
	fmt.Fprintf(b, "\n### 需求（%d）\n", len(list))
	counts := map[string]int{}
	runs := map[string]bool{}
	for _, q := range list {
		counts[q.Status]++
		runs[q.Run] = true
	}
	parts := []string{}
	for _, status := range ReqStatuses {
		if counts[status] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", ReqLabel(status), counts[status]))
			delete(counts, status)
		}
	}
	unknown := make([]string, 0, len(counts)) // a hand-edited ledger's own status
	for status := range counts {
		unknown = append(unknown, status)
	}
	sort.Strings(unknown)
	for _, status := range unknown {
		parts = append(parts, fmt.Sprintf("%s %d", mdInline(status), counts[status]))
	}
	fmt.Fprintf(b, "- %s\n", strings.Join(parts, " · "))
	if !local {
		return
	}
	for _, q := range list {
		// Item numbers are per team run; name the Lead when several share
		// the workspace.
		id := "#" + q.ID
		if len(runs) > 1 {
			id = mdInline(firstNonEmpty(q.Lead, q.Run)) + " " + id
		}
		line := fmt.Sprintf("- %s · %s %s", ReqLabel(q.Status), id, mdInline(q.Summary))
		switch {
		case q.Status == ReqSuperseded && q.SupersededBy != "":
			line += " · 由 #" + mdInline(q.SupersededBy) + " 取代"
			if q.Reason != "" {
				line += "：" + mdInline(q.Reason)
			}
		case q.Reason != "":
			line += " · 原因：" + mdInline(q.Reason)
		}
		if q.Evidence != "" {
			line += " · 证据：" + mdInline(q.Evidence)
		}
		if q.Task != "" {
			line += " · 任务 " + mdInline(q.Task)
		}
		b.WriteString("  " + line + "\n")
	}
}

// writeMerged is the 合入 section. Off this machine it is counts only: commit
// subjects are Agent-written text (v1.46 boundary).
func writeMerged(b *strings.Builder, list []Merged, local bool) {
	if len(list) == 0 {
		return
	}
	b.WriteString("\n## 合入\n")
	for _, m := range list {
		head := mdInline(m.Name)
		if m.Branch != "" {
			head += " · " + mdInline(m.Branch)
		}
		if m.Error != "" {
			fmt.Fprintf(b, "\n### %s\n- 读取失败：%s\n", head, mdInline(m.Error))
			continue
		}
		total := fmt.Sprintf("%d 个提交", m.Total)
		if m.Truncated {
			total = fmt.Sprintf("只取最近 %d 个提交", m.Total)
		}
		fmt.Fprintf(b, "\n### %s（%s）\n", head, total)
		if m.Total == 0 {
			b.WriteString("- 这段时间没有合入。\n")
			continue
		}
		counts := make([]string, 0, len(m.Groups))
		for _, g := range m.Groups {
			counts = append(counts, fmt.Sprintf("%s %d", MergedLabel(g.Type), g.Count))
		}
		fmt.Fprintf(b, "- %s\n", strings.Join(counts, " · "))
		if !local {
			continue
		}
		for _, g := range m.Groups {
			if len(g.Items) == 0 {
				continue
			}
			heading := fmt.Sprintf("%s（%d）", MergedLabel(g.Type), g.Count)
			if len(g.Items) < g.Count {
				heading = fmt.Sprintf("%s（%d，最近 %d 条）", MergedLabel(g.Type), g.Count, len(g.Items))
			}
			fmt.Fprintf(b, "\n#### %s\n", heading)
			for _, it := range g.Items {
				b.WriteString(it.Line + "\n")
			}
		}
	}
}

func writeUsage(b *strings.Builder, u Usage, local bool) {
	if u.Scope == UsageWorkspace {
		b.WriteString("\n## 用量（本工作区）\n")
	} else {
		b.WriteString("\n## 用量（整机）\n")
	}
	if !u.HasData {
		b.WriteString("- Token：—\n- 估算成本：—\n- 缓存命中率：—\n- 按 CLI：—\n- 按模型：—\n")
		return
	}
	fmt.Fprintf(b, "- Token：%s（未缓存输入 %s · 输出 %s · 缓存读 %s · 缓存写 %s）· 请求 %s 次\n",
		human(u.Total), human(u.Input), human(u.Output), human(u.CacheRead), human(u.CacheWrite), human(u.Requests))
	fmt.Fprintf(b, "- 估算成本：%s\n", cost(u.Cost, u.CostPartial, u.Currency))
	fmt.Fprintf(b, "- 缓存命中率：%s\n", ratio(u.CacheHitRatio))
	writeUsageRows(b, "按 CLI", u.ByCLI, u.Currency)
	writeUsageRows(b, "按模型", u.ByModel, u.Currency)
	if len(u.ByAgent) > 0 {
		parts := make([]string, 0, len(u.ByAgent))
		for _, a := range u.ByAgent {
			bits := []string{}
			if word := finalState(a.State, a.Closed); word != "" {
				bits = append(bits, word)
			}
			if a.DurationSec > 0 {
				bits = append(bits, "用时 "+duration(a.DurationSec))
			}
			part := mdInline(nametags.Join(a.Name, a.NameTag)) + " " + human(a.Total)
			if a.Cost != nil {
				part += " · " + cost(a.Cost, a.CostPartial, u.Currency)
			}
			if len(bits) > 0 {
				part += "（" + strings.Join(bits, "，") + "）"
			}
			parts = append(parts, part)
		}
		fmt.Fprintf(b, "- 最多的 Agent：%s\n", strings.Join(parts, "；"))
	}
	if o := u.Other; o != nil {
		line := "- 其他（不是 Argo 启动的会话）：" + human(o.Total)
		if o.Cost != nil {
			line += " · " + cost(o.Cost, o.CostPartial, u.Currency)
		}
		// cwds are this machine's directory names: they stay here.
		if local && len(o.Dirs) > 0 {
			dirs := make([]string, 0, len(o.Dirs))
			for _, d := range o.Dirs {
				dirs = append(dirs, mdInline(d.Name)+" "+human(d.Total))
			}
			line += "（" + strings.Join(dirs, "；") + "）"
		}
		b.WriteString(line + "\n")
	}
}

// finalState is a top Agent's word: 完成 / 出错 / 卡住 / 被关, or what it
// still waits for; "" when the run has no row in the window.
func finalState(state string, closed bool) string {
	switch state {
	case StateDone:
		if closed {
			return "被关"
		}
		return "完成"
	case StateError:
		return "出错"
	case StateStuck:
		return "卡住"
	case StateWaiting:
		return "等你处理"
	case StateIdle:
		return "等你看结果"
	case StateOpen:
		return "空闲"
	case StateRunning:
		return "进行中"
	}
	return ""
}

func writeUsageRows(b *strings.Builder, heading string, rows []UsageRow, currency string) {
	if len(rows) == 0 {
		fmt.Fprintf(b, "- %s：—\n", heading)
		return
	}
	const max = 5
	parts := make([]string, 0, max)
	for i, row := range rows {
		if i >= max {
			break
		}
		part := fmt.Sprintf("%s %s", mdInline(row.Name), human(row.Total))
		if row.Cost != nil {
			part += " · " + cost(row.Cost, row.CostPartial, currency)
		}
		parts = append(parts, part)
	}
	fmt.Fprintf(b, "- %s：%s\n", heading, strings.Join(parts, "；"))
}

func writeTodos(b *strings.Builder, todos []Todo) {
	b.WriteString("\n## 明天待办\n")
	if len(todos) == 0 {
		b.WriteString("- 没有未完成的计划项。\n")
		return
	}
	for _, t := range todos {
		line := fmt.Sprintf("- %s · **%s** · %s · 计划 %d/%d", mdInline(t.Workspace), mdInline(nametags.Join(t.Title, t.NameTag)), mdInline(firstNonEmpty(t.CLI, "未知 CLI")), t.PlanDone, t.PlanTotal)
		if t.Reason != "" {
			line += " · " + mdInline(t.Reason)
		}
		b.WriteString(line + "\n")
	}
}

func stamp(t time.Time) string {
	return t.Format("2006-01-02 15:04")
}

func duration(sec int64) string {
	if sec < 60 {
		return "不到 1 分钟"
	}
	min := sec / 60
	if min < 60 {
		return fmt.Sprintf("%d 分钟", min)
	}
	h, m := min/60, min%60
	if m == 0 {
		return fmt.Sprintf("%d 小时", h)
	}
	return fmt.Sprintf("%d 小时 %d 分钟", h, m)
}

func stateLabel(state string) string {
	switch state {
	case "queued":
		return "排队中"
	case "starting":
		return "启动中"
	case "running":
		return "运行中"
	case "done", "complete":
		return "已完成"
	case "failed", "error", "crashed":
		return "出错"
	case "cancelled", "stopped":
		return "已取消"
	case "missing":
		return "记录缺失"
	}
	return state
}

func checkLabel(check string) string {
	switch check {
	case "passed":
		return "检查通过"
	case "failed":
		return "检查失败"
	case "timeout":
		return "检查超时"
	case "error":
		return "检查出错"
	case "waiting", "running", "checking":
		return "检查中"
	case "skipped":
		return "检查未运行"
	case "partial":
		return "部分成员未运行检查"
	}
	return check
}

func scheduleStatus(status string) string {
	switch status {
	case "done":
		return "成功"
	case "failed":
		return "失败"
	case "running":
		return "运行中"
	case "skipped":
		return "已跳过"
	case "missed":
		return "已错过"
	}
	return status
}

func count(n *int) string {
	if n == nil {
		return "—"
	}
	return strconv.Itoa(*n)
}

func cost(v *float64, partial bool, currency string) string {
	if v == nil {
		return "—"
	}
	out := fmt.Sprintf("%.4f", *v)
	if currency != "" {
		out = currency + " " + out
	}
	if partial {
		out += "（部分模型未定价）"
	}
	return out
}

func ratio(v *float64) string {
	if v == nil {
		return "—"
	}
	return fmt.Sprintf("%.0f%%", *v*100)
}

func human(n int64) string {
	var u uint64
	neg := n < 0
	if neg {
		u = uint64(-n)
	} else {
		u = uint64(n)
	}
	var buf [32]byte
	i := len(buf)
	digits := 0
	for {
		if digits > 0 && digits%3 == 0 {
			i--
			buf[i] = ','
		}
		i--
		buf[i] = byte('0' + u%10)
		u /= 10
		digits++
		if u == 0 {
			break
		}
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// mdInline keeps user-visible titles from changing the document structure.
// It escapes the characters that matter in inline Markdown.
func mdInline(s string) string {
	if !strings.ContainsAny(s, "\\*_`[]<>#|") && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for _, r := range s {
		switch r {
		case '\\', '*', '_', '`', '[', ']', '<', '>', '#', '|':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
