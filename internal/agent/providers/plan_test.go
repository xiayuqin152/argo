package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// Fixtures are written by hand from the structure of the native records; no
// real conversation text is used.

func at(second int) string {
	return time.Date(2026, 1, 1, 0, 0, second, 0, time.UTC).Format(time.RFC3339)
}

func todoWrite(second int, todos ...[2]string) object {
	list := []any{}
	for _, t := range todos {
		list = append(list, object{"content": t[0], "status": t[1], "activeForm": "doing " + t[0]})
	}
	return claudeAssistant(at(second), "tool_use", object{"type": "tool_use", "id": fmt.Sprintf("todo-%d", second), "name": "TodoWrite", "input": object{"todos": list}})
}

func taskCreate(second int, id, subject string) []any {
	call := fmt.Sprintf("create-%d", second)
	return []any{
		claudeAssistant(at(second), "tool_use", object{"type": "tool_use", "id": call, "name": "TaskCreate", "input": object{"subject": subject, "description": "d", "activeForm": "a"}}),
		claudeRec("user", at(second), object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": call, "content": "ok"}}}, object{"toolUseResult": object{"task": object{"id": id, "subject": subject}}}),
	}
}

func taskUpdate(second int, in object, success bool) []any {
	call := fmt.Sprintf("update-%d", second)
	return []any{
		claudeAssistant(at(second), "tool_use", object{"type": "tool_use", "id": call, "name": "TaskUpdate", "input": in}),
		claudeRec("user", at(second), object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": call, "content": "ok"}}}, object{"toolUseResult": object{"success": success, "taskId": in["taskId"]}}),
	}
}

func claudePlanOf(t *testing.T, records ...any) *model.Plan {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(encoded(t, records...)), 0600); err != nil {
		t.Fatal(err)
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(p, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	return s.Agents[0].Plan
}

func wantPlan(t *testing.T, got *model.Plan, done int, items ...string) {
	t.Helper()
	if got == nil {
		t.Fatalf("plan = nil, want %v", items)
	}
	var have []string
	for _, it := range got.Items {
		have = append(have, it.Status+":"+it.Text)
	}
	if got.Done != done || got.Total != len(items) || strings.Join(have, "|") != strings.Join(items, "|") {
		t.Fatalf("plan = done %d total %d %v, want done %d %v", got.Done, got.Total, have, done, items)
	}
}

func TestClaudeTodoWriteLatestCallIsTheWholePlan(t *testing.T) {
	t.Parallel()
	plan := claudePlanOf(t,
		claudePrompt(at(0), "go"),
		todoWrite(1, [2]string{"a", "in_progress"}, [2]string{"b", "pending"}, [2]string{"c", "pending"}),
		todoWrite(2, [2]string{"a", "completed"}, [2]string{"b", "in_progress"}, [2]string{"c", "pending"}),
		todoWrite(3, [2]string{"a", "completed"}, [2]string{"b", "completed"}, [2]string{"c", "pending"}, [2]string{"d", "pending"}),
	)
	wantPlan(t, plan, 2, "done:a", "done:b", "pending:c", "pending:d")
	if !plan.Updated.Equal(time.Date(2026, 1, 1, 0, 0, 3, 0, time.UTC)) {
		t.Fatalf("updated = %v", plan.Updated)
	}
}

func TestClaudeTodoWriteWithoutValidTodosKeepsThePlan(t *testing.T) {
	t.Parallel()
	bad := claudeAssistant(at(2), "tool_use", object{"type": "tool_use", "id": "x", "name": "TodoWrite", "input": object{"todos": []any{object{"content": "a", "status": "someday"}}}})
	missing := claudeAssistant(at(3), "tool_use", object{"type": "tool_use", "id": "y", "name": "TodoWrite", "input": object{}})
	wantPlan(t, claudePlanOf(t, todoWrite(1, [2]string{"a", "pending"}), bad, missing), 0, "pending:a")
	// an empty list is a valid whole plan: nothing is left to do
	if plan := claudePlanOf(t, todoWrite(1, [2]string{"a", "pending"}), todoWrite(2)); plan != nil {
		t.Fatalf("empty TodoWrite left %+v", plan)
	}
}

func TestClaudeTaskCreateAndUpdateApplyByID(t *testing.T) {
	t.Parallel()
	var records []any
	records = append(records, claudePrompt(at(0), "go"))
	records = append(records, taskCreate(1, "1", "first")...)
	records = append(records, taskCreate(2, "2", "second")...)
	records = append(records, taskCreate(3, "3", "third")...)
	records = append(records, taskUpdate(4, object{"taskId": "1", "status": "in_progress"}, true)...)
	wantPlan(t, claudePlanOf(t, records...), 0, "in_progress:first", "pending:second", "pending:third")

	records = append(records, taskUpdate(5, object{"taskId": "1", "status": "completed"}, true)...)
	records = append(records, taskUpdate(6, object{"taskId": "2", "status": "in_progress", "subject": "second, renamed"}, true)...)
	wantPlan(t, claudePlanOf(t, records...), 1, "done:first", "in_progress:second, renamed", "pending:third")

	// deleting removes the step from both the list and the total
	records = append(records, taskUpdate(7, object{"taskId": "3", "status": "deleted"}, true)...)
	wantPlan(t, claudePlanOf(t, records...), 1, "done:first", "in_progress:second, renamed")

	// a failed update, and one for a task this transcript never created, change nothing
	records = append(records, taskUpdate(8, object{"taskId": "2", "status": "completed"}, false)...)
	records = append(records, taskUpdate(9, object{"taskId": "99", "status": "completed"}, true)...)
	wantPlan(t, claudePlanOf(t, records...), 1, "done:first", "in_progress:second, renamed")
}

func TestClaudeTodoWriteReplacesTasksAndTheOtherWayAround(t *testing.T) {
	t.Parallel()
	var records []any
	records = append(records, taskCreate(1, "1", "task")...)
	records = append(records, todoWrite(2, [2]string{"todo", "pending"}))
	wantPlan(t, claudePlanOf(t, records...), 0, "pending:todo")
	records = append(records, taskCreate(3, "2", "task again")...)
	wantPlan(t, claudePlanOf(t, records...), 0, "pending:todo", "pending:task again")
}

// The plan survives a compaction and later polls: state is kept between reads
// and only appended records are read.
func TestClaudePlanStaysAcrossCompactionAndIncrementalReads(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(records ...any) {
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(encoded(t, records...)); err != nil {
			t.Fatal(err)
		}
	}
	agent := model.Agent{ID: "root"}
	s := model.Snapshot{Agents: []model.Agent{agent}}
	f := newClaudeFile(p)
	read := func() *model.Plan {
		t.Helper()
		if err := f.parse(&agent, &s, map[string]string{}, time.Time{}); err != nil {
			t.Fatal(err)
		}
		return agent.Plan
	}
	// the TaskCreate call and its result arrive in different polls
	create := taskCreate(1, "1", "first")
	write(create[0])
	if read() != nil {
		t.Fatal("a plan before the TaskCreate result")
	}
	before := f.jsonl.offset
	write(create[1])
	wantPlan(t, read(), 0, "pending:first")
	write(claudeRec("system", at(5), nil, object{"subtype": "compact_boundary"}), claudePrompt(at(6), "continue"))
	wantPlan(t, read(), 0, "pending:first")
	if agent.Usage.Compactions != 1 {
		t.Fatal("the compaction was not read")
	}
	if f.jsonl.offset <= before {
		t.Fatal("the transcript was not read incrementally")
	}
	write(todoWrite(7, [2]string{"after compaction", "in_progress"}))
	wantPlan(t, read(), 0, "in_progress:after compaction")
}

func TestPlanTextIsCleanedAndBounded(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("长", 300)
	var todos [][2]string
	for i := 0; i < 60; i++ {
		todos = append(todos, [2]string{fmt.Sprintf("step %d", i), "completed"})
	}
	todos[0] = [2]string{"clean\x1b[31m me\x00\n up​", "pending"}
	todos[1] = [2]string{long, "pending"}
	todos[2] = [2]string{" \x07 ", "pending"} // nothing is left of it
	plan := claudePlanOf(t, todoWrite(1, todos...))
	if plan.Items[0].Text != "clean me up" {
		t.Fatalf("text = %q", plan.Items[0].Text)
	}
	if n := len([]rune(plan.Items[1].Text)); n != model.MaxPlanText || !strings.HasSuffix(plan.Items[1].Text, "…") {
		t.Fatalf("long text has %d characters: %q", n, plan.Items[1].Text)
	}
	if len(plan.Items) != model.MaxPlanItems || plan.Total != 59 || plan.Done != 57 {
		t.Fatalf("items %d total %d done %d, want %d items of 59, 57 done", len(plan.Items), plan.Total, plan.Done, model.MaxPlanItems)
	}
}

// A record of a subagent that reached the main transcript is not the lead's.
func TestClaudeSubagentRecordsInTheMainTranscriptAreNotTheLeadsPlan(t *testing.T) {
	t.Parallel()
	side := todoWrite(2, [2]string{"subagent step", "in_progress"})
	side["isSidechain"] = true
	stream := todoWrite(3, [2]string{"streamed subagent step", "in_progress"})
	stream["parent_tool_use_id"] = "toolu_agent"
	wantPlan(t, claudePlanOf(t, todoWrite(1, [2]string{"lead step", "pending"}), side, stream), 0, "pending:lead step")
	if plan := claudePlanOf(t, side, stream); plan != nil {
		t.Fatalf("subagent plan became the lead's: %+v", plan)
	}
}

// A subagent's own transcript is its own plan, never merged into the lead's.
func TestClaudeSubagentTranscriptKeepsItsPlanOffTheLead(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := claudeRun(t, "plan-sub")
	main := filepath.Join(home, "projects", "p", "lead.jsonl")
	writeLines(t, main, claudePrompt(at(0), "go"), todoWrite(1, [2]string{"lead step", "in_progress"}))
	sub := todoWrite(2, [2]string{"sub one", "completed"}, [2]string{"sub two", "pending"})
	sub["isSidechain"] = true
	writeLines(t, filepath.Join(home, "projects", "p", "lead", "subagents", "agent-a1.jsonl"), sub)
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "lead", Transcript: main}); err != nil {
		t.Fatal(err)
	}
	s := Load(m)
	if len(s.Agents) != 2 {
		t.Fatalf("agents = %d", len(s.Agents))
	}
	wantPlan(t, s.Agents[0].Plan, 0, "in_progress:lead step")
	wantPlan(t, s.Agents[1].Plan, 1, "done:sub one", "pending:sub two")
}

func claudeRun(t *testing.T, id string) (model.Manifest, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	m := model.Manifest{ID: id, NativeHome: home, CWD: t.TempDir(), Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	return m, home
}

// /clear and a new session are another transcript: the run starts without the
// old plan, and a transcript replaced under the same path starts over.
func TestClaudePlanClearsWhenTheSessionSwitches(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := claudeRun(t, "plan-clear")
	old := filepath.Join(home, "projects", "p", "old.jsonl")
	fresh := filepath.Join(home, "projects", "p", "new.jsonl")
	writeLines(t, old, claudePrompt(at(0), "go"), todoWrite(1, [2]string{"old step", "in_progress"}))
	writeLines(t, fresh, claudePrompt(at(5), "next"))
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: old}); err != nil {
		t.Fatal(err)
	}
	wantPlan(t, Load(m).Agents[0].Plan, 0, "in_progress:old step")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "new", Transcript: fresh}); err != nil {
		t.Fatal(err)
	}
	if plan := Load(m).Agents[0].Plan; plan != nil {
		t.Fatalf("plan after /clear = %+v", plan)
	}
	// the new session writes its own plan; the old one does not come back
	writeLines(t, fresh, claudePrompt(at(5), "next"), todoWrite(6, [2]string{"new step", "pending"}))
	wantPlan(t, Load(m).Agents[0].Plan, 0, "pending:new step")
}

func updatePlan(id string, second int, explanation string, steps ...[2]string) object {
	plan := []any{}
	for _, s := range steps {
		plan = append(plan, object{"step": s[0], "status": s[1]})
	}
	in := object{"plan": plan}
	if explanation != "" {
		in["explanation"] = explanation
	}
	return call(id, "update_plan", in, second)
}

func codexPlanOf(t *testing.T, records ...any) (*codexCollector, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, append([]any{codexMeta("root", "", "")}, records...)...)
	c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	return c, path
}

func TestCodexUpdatePlanLatestCallIsTheWholePlan(t *testing.T) {
	t.Parallel()
	c, _ := codexPlanOf(t,
		updatePlan("p1", 1, "", [2]string{"a", "in_progress"}, [2]string{"b", "pending"}),
		updatePlan("p2", 2, "why", [2]string{"a", "completed"}, [2]string{"b", "in_progress"}, [2]string{"c", "pending"}),
	)
	wantPlan(t, c.agents["root"].Plan, 1, "done:a", "in_progress:b", "pending:c")
	if got := c.agents["root"].Plan.Updated; !got.Equal(time.Date(2026, 1, 1, 0, 0, 2, 0, time.UTC)) {
		t.Fatalf("updated = %v", got)
	}
	c, _ = codexPlanOf(t,
		updatePlan("p1", 1, "", [2]string{"a", "in_progress"}),
		call("p2", "update_plan", object{"plan": []any{object{"step": "x", "status": "later"}}}, 2), // unknown status
		call("p3", "update_plan", object{"explanation": "no plan"}, 3),
	)
	wantPlan(t, c.agents["root"].Plan, 0, "in_progress:a")
	c, _ = codexPlanOf(t, updatePlan("p1", 1, "", [2]string{"a", "in_progress"}), updatePlan("p2", 2, ""))
	if c.agents["root"].Plan != nil {
		t.Fatalf("an empty update_plan left %+v", c.agents["root"].Plan)
	}
}

func TestCodexSubagentPlanStaysOnTheSubagent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rootPath, childPath := filepath.Join(dir, "root.jsonl"), filepath.Join(dir, "child.jsonl")
	writeLines(t, rootPath, codexMeta("root", "", ""), updatePlan("p1", 1, "", [2]string{"lead step", "in_progress"}))
	writeLines(t, childPath, codexMeta("child", "root", "/root/worker"), updatePlan("p2", 2, "", [2]string{"sub one", "completed"}, [2]string{"sub two", "pending"}))
	c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	if err := c.parse(rootPath, "root"); err != nil {
		t.Fatal(err)
	}
	c.ensure("child", "root", "worker")
	if err := c.parse(childPath, "child"); err != nil {
		t.Fatal(err)
	}
	wantPlan(t, c.agents["root"].Plan, 0, "in_progress:lead step")
	wantPlan(t, c.agents["child"].Plan, 1, "done:sub one", "pending:sub two")
}

func TestCodexPlanClearsWhenTheSessionSwitches(t *testing.T) {
	if isolate(t) {
		return
	}
	m, home := codexRebindRun(t, "plan-codex-switch")
	oldPath, _ := codexRollout(t, home, "old")
	newPath, _ := codexRollout(t, home, "new")
	writeLines(t, oldPath, codexMeta("old", "", ""), updatePlan("p1", 1, "", [2]string{"old step", "in_progress"}))
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "old", Transcript: oldPath}); err != nil {
		t.Fatal(err)
	}
	wantPlan(t, Load(m).Agents[0].Plan, 0, "in_progress:old step")
	if err := store.Write(m.ID, "binding.json", Binding{SessionID: "new", Transcript: newPath}); err != nil {
		t.Fatal(err)
	}
	if plan := Load(m).Agents[0].Plan; plan != nil {
		t.Fatalf("plan after the session switch = %+v", plan)
	}
}
