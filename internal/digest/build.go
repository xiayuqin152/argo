package digest

import (
	"loom/internal/nametags"

	"sort"
	"strings"
	"time"

	"loom/internal/agent/model"
)

// Window is a half-open local interval [From, To).
type Window struct {
	From time.Time
	To   time.Time
	Loc  *time.Location
}

// Input is one window's raw material. The daemon collects it from the
// existing records (Agent snapshots, background tasks, race records, scheduled
// rounds and the usage cache); Build only groups, orders and renders it.
type Input struct {
	Window Window
	// FilterWorkspace keeps only this workspace (including when it is empty);
	// "" keeps every workspace that has content.
	FilterWorkspace string
	Workspaces      []Workspace
	Agents          []Agent
	Tasks           []Agent
	Races           []Race
	Schedules       []ScheduleRun
	Requirements    []Requirement
	Local           []LocalRepo
	Merged          []Merged
	// Repos are the git checkouts of the kept workspaces, the input of the
	// 合入 section (collected by the daemon, not by Build).
	Repos    []RepoRoot
	Usage    Usage
	Notes    []string
	Warnings []string
}

// Build projects the input into the report. now dates durations of work that
// is still running.
func Build(in Input, now time.Time) Report {
	loc := in.Window.Loc
	if loc == nil {
		loc = time.Local
	}
	from, to := in.Window.From.In(loc), in.Window.To.In(loc)
	now = now.In(loc)
	report := Report{
		From: from, To: to, Timezone: loc.String(), GeneratedAt: now.UTC(),
		Notes: cleanList(in.Notes), Warnings: cleanList(in.Warnings),
		Workspaces: []WorkspaceReport{},
		Merged:     append([]Merged{}, in.Merged...),
		Usage:      normalizeUsage(in.Usage),
		Todos:      []Todo{},
	}

	names := map[string]string{}
	order := map[string]int{}
	for i, w := range in.Workspaces {
		names[w.ID] = w.Name
		order[w.ID] = i
	}
	reports := map[string]*WorkspaceReport{}
	ensure := func(id string) *WorkspaceReport {
		if r := reports[id]; r != nil {
			return r
		}
		name := names[id]
		if name == "" {
			if id == "" {
				name = "其他"
			} else {
				name = id
			}
		}
		r := &WorkspaceReport{ID: id, Name: name, Agents: []Agent{}, Tasks: []Agent{}, Races: []Race{}, Schedules: []ScheduleRun{}, Requirements: []Requirement{}, Local: []LocalRepo{}}
		reports[id] = r
		return r
	}
	if in.FilterWorkspace != "" {
		ensure(in.FilterWorkspace)
	}

	for _, a := range in.Agents {
		if in.FilterWorkspace != "" && a.WorkspaceID != in.FilterWorkspace {
			continue
		}
		if !keepAgent(a, from, to) {
			continue
		}
		a = normalizeAgent(a, now)
		a.Effects = windowEffects(a.Effects, from, to)
		r := ensure(a.WorkspaceID)
		r.Agents = append(r.Agents, a)
	}
	for _, t := range in.Tasks {
		if in.FilterWorkspace != "" && t.WorkspaceID != in.FilterWorkspace {
			continue
		}
		if !keepAgent(t, from, to) {
			continue
		}
		t = normalizeAgent(t, now)
		t.Kind = KindTask
		r := ensure(t.WorkspaceID)
		r.Tasks = append(r.Tasks, t)
	}
	for _, race := range in.Races {
		if in.FilterWorkspace != "" && race.WorkspaceID != in.FilterWorkspace {
			continue
		}
		r := ensure(race.WorkspaceID)
		race.Members = append([]RaceMember{}, race.Members...)
		if race.Reason == "" {
			race.Reason = raceReason(race)
		}
		r.Races = append(r.Races, race)
	}
	for _, run := range in.Schedules {
		if in.FilterWorkspace != "" && run.WorkspaceID != in.FilterWorkspace {
			continue
		}
		r := ensure(run.WorkspaceID)
		run.Reason = scheduleReason(run)
		r.Schedules = append(r.Schedules, run)
	}

	for _, q := range in.Requirements {
		if in.FilterWorkspace != "" && q.WorkspaceID != in.FilterWorkspace {
			continue
		}
		if q.Status == ReqDismissed || !inWindow(q.Created, from, to) && !inWindow(q.Updated, from, to) {
			continue
		}
		q.Lead = model.Clip(model.OneLine(q.Lead), 60)
		q.Summary = model.Clip(model.OneLine(q.Summary), 80)
		q.Evidence = model.Clip(model.OneLine(q.Evidence), 60)
		q.Reason = model.Clip(model.OneLine(q.Reason), 60)
		r := ensure(q.WorkspaceID)
		r.Requirements = append(r.Requirements, q)
	}

	for _, l := range in.Local {
		if in.FilterWorkspace != "" && l.WorkspaceID != in.FilterWorkspace {
			continue
		}
		r := ensure(l.WorkspaceID)
		l.Name = model.Clip(model.OneLine(l.Name), 60)
		r.Local = append(r.Local, l)
	}

	for _, r := range reports {
		tagNames(r, loc)
		sortAgents(r.Agents)
		sort.SliceStable(r.Requirements, func(i, j int) bool {
			a, b := r.Requirements[i], r.Requirements[j]
			if pa, pb := reqPriority(a.Status), reqPriority(b.Status); pa != pb {
				return pa < pb
			}
			return a.Updated.After(b.Updated)
		})
		sortAgents(r.Tasks)
		sort.Slice(r.Races, func(i, j int) bool { return r.Races[i].Created.Before(r.Races[j].Created) })
		sort.Slice(r.Schedules, func(i, j int) bool { return r.Schedules[i].Plan.Before(r.Schedules[j].Plan) })
		if in.FilterWorkspace != "" && r.ID != in.FilterWorkspace {
			continue
		}
		if in.FilterWorkspace == "" && len(r.Agents)+len(r.Tasks)+len(r.Races)+len(r.Schedules)+len(r.Requirements)+len(r.Local) == 0 {
			continue
		}
		report.Workspaces = append(report.Workspaces, *r)
	}
	sort.SliceStable(report.Workspaces, func(i, j int) bool {
		a, b := report.Workspaces[i], report.Workspaces[j]
		ai, aok := order[a.ID]
		bi, bok := order[b.ID]
		switch {
		case aok && bok:
			return ai < bi
		case aok:
			return true
		case bok:
			return false
		}
		return a.Name < b.Name
	})

	report.Usage.ByAgent = usageAgents(report.Workspaces, in.Usage.runs)

	for _, r := range report.Workspaces {
		for _, list := range [][]Agent{r.Agents, r.Tasks} {
			for _, a := range list {
				// A read result (open) is no carry-over (FT148-01).
				if !a.HasPlan || a.PlanDone >= a.PlanTotal || a.State == StateOpen {
					continue
				}
				reason := "计划未完成"
				if a.State == StateRunning {
					reason = "仍在运行"
				}
				report.Todos = append(report.Todos, Todo{
					Kind: a.Kind, ID: a.ID, Title: a.Title, CLI: a.CLI,
					WorkspaceID: a.WorkspaceID, Workspace: r.Name,
					HasPlan: true, PlanDone: a.PlanDone, PlanTotal: a.PlanTotal, Reason: reason,
					Engine: a.Engine, Session: a.Session, NameTag: a.NameTag,
				})
			}
		}
	}
	sort.SliceStable(report.Todos, func(i, j int) bool {
		if report.Todos[i].Workspace != report.Todos[j].Workspace {
			return report.Todos[i].Workspace < report.Todos[j].Workspace
		}
		return report.Todos[i].Title < report.Todos[j].Title
	})
	return report
}

// usageAgents gives each Agent row its run's window usage and returns the
// 5 runs with the most tokens, named and stated by their rows (FT24-03).
func usageAgents(workspaces []WorkspaceReport, runs []AgentUsage) []AgentUsage {
	byRun := make(map[string]AgentUsage, len(runs))
	for _, u := range runs {
		byRun[u.ID] = u
	}
	rows := map[string]Agent{}
	for _, w := range workspaces {
		for i := range w.Agents {
			a := &w.Agents[i]
			if u, ok := byRun[a.ID]; ok {
				out := u.Output
				a.OutputTokens, a.Cost, a.CostPartial = &out, u.Cost, u.CostPartial
			}
			rows[a.ID] = *a
		}
	}
	top := []AgentUsage{}
	for _, u := range runs {
		if len(top) == 5 {
			break
		}
		if a, ok := rows[u.ID]; ok {
			u.Name, u.NameTag, u.WorkspaceID = a.Title, a.NameTag, a.WorkspaceID
			u.State, u.Closed, u.DurationSec = a.State, a.Closed, a.DurationSec
		}
		top = append(top, u)
	}
	return top
}

func normalizeAgent(a Agent, now time.Time) Agent {
	a.Title = model.Clip(model.OneLine(a.Title), 120)
	if a.Title == "" {
		a.Title = "未命名 Agent"
	}
	a.CLI = model.Clip(model.OneLine(a.CLI), 40)
	a.StatusText = model.Clip(model.OneLine(a.StatusText), 40)
	a.Reason = model.Clip(model.OneLine(a.Reason), 120)
	if a.Kind == "" {
		a.Kind = KindAgent
	}
	if a.StatusText == "" {
		a.StatusText = statusText(a.State)
	}
	if a.Reason == "" {
		a.Reason = reasonFor(a.State)
	}
	if a.DurationSec <= 0 && !a.Started.IsZero() {
		end := a.Ended
		if end.IsZero() {
			end = now
		}
		if end.After(a.Started) {
			a.DurationSec = int64(end.Sub(a.Started).Seconds())
		}
	}
	if a.PlanTotal < 0 {
		a.PlanTotal = 0
	}
	if a.PlanDone < 0 {
		a.PlanDone = 0
	}
	if !a.HasPlan {
		a.PlanDone, a.PlanTotal = 0, 0
	}
	return a
}

// keepAgent applies the review window. A finished entry is dated by its end;
// a still-running one is included when it started before the window ended and
// had not already ended before the window began.
func keepAgent(a Agent, from, to time.Time) bool {
	if a.State == StateCancelled {
		return false
	}
	if a.State == StateDone || a.State == StateError {
		if !a.Ended.IsZero() {
			return !a.Ended.Before(from) && a.Ended.Before(to)
		}
		// An Agent still showing an error may not have exited yet; date it by
		// its start so a live error is not silently dropped.
		if a.State == StateError {
			return a.Started.Before(to)
		}
		return false
	}
	if a.Started.IsZero() {
		return false
	}
	if !a.Started.Before(to) {
		return false
	}
	if !a.Ended.IsZero() && a.Ended.Before(from) {
		return false
	}
	return true
}

// windowEffects keeps a run's effects inside [from, to), oldest first, with
// their text on one clipped line.
func windowEffects(list []Effect, from, to time.Time) []Effect {
	var out []Effect
	for _, e := range list {
		if !inWindow(e.At, from, to) {
			continue
		}
		e.At = e.At.In(from.Location())
		e.What = model.Clip(model.OneLine(e.What), 40)
		e.Command = model.Clip(model.OneLine(e.Command), 120)
		e.Member = model.Clip(model.OneLine(e.Member), 40)
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

func inWindow(t, from, to time.Time) bool {
	return !t.IsZero() && !t.Before(from) && t.Before(to)
}

// ReqStatuses is the section order; reqPriority sorts by it.
var ReqStatuses = []string{ReqDone, ReqDoing, ReqOpen, ReqDeclined, ReqSuperseded}

func reqPriority(status string) int {
	for i, s := range ReqStatuses {
		if s == status {
			return i
		}
	}
	return len(ReqStatuses)
}

// statePriority puts what needs the user first.
func statePriority(state string) int {
	switch state {
	case StateWaiting:
		return 0
	case StateIdle:
		return 1
	case StateError:
		return 2
	case StateStuck:
		return 3
	case StateRunning:
		return 4
	case StateDone:
		return 5
	}
	return 6
}

func sortAgents(list []Agent) {
	sort.SliceStable(list, func(i, j int) bool {
		pi, pj := statePriority(list[i].State), statePriority(list[j].State)
		if pi != pj {
			return pi < pj
		}
		return list[i].Started.After(list[j].Started)
	})
}

func statusText(state string) string {
	switch state {
	case StateWaiting:
		return "等你处理"
	case StateIdle:
		return "等你看结果"
	case StateError:
		return "出错"
	case StateStuck:
		return "疑似卡住"
	case StateRunning:
		return "运行中"
	case StateDone:
		return "已完成"
	}
	return state
}

// reasonFor is deliberately status-derived. Agent questions, error text and
// task output are never copied into the digest.
func reasonFor(state string) string {
	switch state {
	case StateWaiting:
		return "等待你回答或批准"
	case StateIdle:
		return "这一轮已完成，等你看结果或给下一步"
	case StateError:
		return "运行失败"
	case StateStuck:
		return "长时间没有进展"
	}
	return ""
}

func raceReason(r Race) string {
	check := ""
	switch r.CheckState {
	case "passed":
		check = "检查通过"
	case "failed":
		check = "检查失败"
	case "timeout":
		check = "检查超时"
	case "error":
		check = "检查出错"
	case "waiting", "running", "checking":
		check = "检查中"
	case "skipped":
		check = "检查未运行"
	case "partial":
		check = "部分成员未运行检查"
	}
	if r.Winner != "" {
		if check != "" {
			return "胜者 " + r.Winner + "，" + check
		}
		return "胜者 " + r.Winner
	}
	if check != "" {
		return "尚未选定胜者，" + check
	}
	return "尚未选定胜者"
}

func scheduleReason(run ScheduleRun) string {
	reason := ""
	switch run.Status {
	case "failed":
		reason = "运行失败"
	case "skipped":
		reason = "上一轮仍在运行，已跳过"
	case "missed":
		// An item with catch-up has a separate catchup round for the latest
		// slot, so the missed row itself does not say skipped.
		reason = "Argo 未运行"
	case "running":
		reason = "仍在运行"
	}
	if run.Trigger == "catchup" {
		return strings.TrimSuffix("补跑 · "+reason, " · ")
	}
	return reason
}

func normalizeUsage(u Usage) Usage {
	if u.ByCLI == nil {
		u.ByCLI = []UsageRow{}
	}
	if u.ByModel == nil {
		u.ByModel = []UsageRow{}
	}
	// The whole prompt, as the gateway counts it: Claude's input excludes
	// both cache counters, so input + cacheRead alone would make a kiro day
	// (input 0) read 100%.
	if prompt := u.Input + u.CacheRead + u.CacheWrite; prompt > 0 {
		ratio := float64(u.CacheRead) / float64(prompt)
		u.CacheHitRatio = &ratio
	}
	return u
}

func cleanList(list []string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		if s = model.Clip(model.OneLine(s), 300); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Title is the short line used by the Markdown heading and off-machine
// message.
func (r Report) Title() string {
	from := r.From.Format("2006-01-02")
	to := r.To.Format("2006-01-02")
	if from == to {
		return "Argo 每日回顾 · " + from
	}
	return "Argo 每日回顾 · " + from + " – " + to
}

// PlainSummary is a one-line message used by generic webhook `body`.
func (r Report) PlainSummary() string {
	waiting, problems, done := 0, 0, 0
	for _, w := range r.Workspaces {
		wa, idle, pr, _, dn := w.Counts()
		// 「等你处理」 is everything that needs the user: answers and results.
		waiting += wa + idle
		problems += pr
		done += dn
	}
	parts := []string{}
	if waiting > 0 {
		parts = append(parts, "等你处理 "+itoa(waiting))
	}
	if problems > 0 {
		parts = append(parts, "出错/卡住 "+itoa(problems))
	}
	if done > 0 {
		parts = append(parts, "已完成 "+itoa(done))
	}
	if len(parts) == 0 {
		return "这段时间没有需要回顾的内容。"
	}
	return strings.Join(parts, " · ")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// tagNames gives same-titled Agents and tasks of one workspace the
// sidebar's suffix (worktree, CLI, start time; FT143-03).
func tagNames(r *WorkspaceReport, loc *time.Location) {
	items := []nametags.Item{}
	for _, list := range [][]Agent{r.Agents, r.Tasks} {
		for _, a := range list {
			items = append(items, nametags.Item{Key: a.Kind + "\x00" + a.ID, Group: r.ID, Title: a.Title, Place: a.Place, CLI: firstNonEmpty(a.Profile, a.CLI), Time: nametags.Clock(a.Started, loc)})
		}
	}
	tags := nametags.Tags(items)
	for _, list := range [][]Agent{r.Agents, r.Tasks} {
		for i := range list {
			list[i].NameTag = tags[list[i].Kind+"\x00"+list[i].ID]
		}
	}
}
