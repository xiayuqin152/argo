package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// FT70-03 (D77): only an ended member's last reply is shown, without
// terminal controls, marked 未完成 with its reason unless it completed.
func TestMemberResult(t *testing.T) {
	t.Parallel()
	reply := "\x1b[1m结论\x1b[0m：无问题"
	for _, c := range []struct {
		name    string
		a       model.Agent
		partial bool
		reason  string
		shown   bool
	}{
		{"running", model.Agent{Status: model.Active}, false, "", false},
		{"turn ended, may get another prompt", model.Agent{Status: model.Done}, false, "", false},
		{"complete", model.Agent{Status: model.Complete}, false, "", true},
		{"failed", model.Agent{Status: model.Failed}, true, "出错结束", true},
		{"interrupted", model.Agent{Status: model.Done, Interrupted: true}, true, "被中断", true},
		{"stopped", model.Agent{Status: model.Stopped}, true, "已停止", true},
	} {
		a := c.a
		a.ID, a.ParentID, a.Reply = "w", "root", reply
		snap := model.Snapshot{Agents: []model.Agent{{ID: "root"}, a}}
		d, ok := buildMember(model.Manifest{ID: "run"}, snap, "w")
		if !ok || (d.Result != nil) != c.shown {
			t.Fatalf("%s: result = %+v", c.name, d.Result)
		}
		if c.shown && (d.Result.Text != "结论：无问题" || d.Result.Partial != c.partial || d.Result.Reason != c.reason) {
			t.Fatalf("%s: result = %+v", c.name, d.Result)
		}
	}
	lead := model.Agent{ID: "root", Status: model.Complete, Reply: reply}
	if d, _ := buildMember(model.Manifest{ID: "run"}, model.Snapshot{Agents: []model.Agent{lead}}, "root"); d.Result != nil {
		t.Fatalf("the lead's own reply stays in its terminal: %+v", d.Result)
	}
}

// FT68-01: the team view and the sidebar card carry the run's hook failure;
// the member list never carries a reply.
func TestTeamViewCarriesHookFailure(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 11, 6, 3, 0, 0, 0, time.UTC)
	snap := model.Snapshot{
		Agents:           []model.Agent{{ID: "root", Status: model.Active}, {ID: "w", ParentID: "root", Status: model.Complete, Reply: "secret reply"}},
		HookFailure:      &model.HookFailure{Event: "Stop", At: at, Stderr: "not found"},
		UserHookFailures: 3,
	}
	v := buildTeam(model.Manifest{ID: "run"}, "term", snap, time.Now(), "")
	want := hookFailureView{Event: "Stop", At: at, Stderr: "not found"}
	if v.HookFailure == nil || *v.HookFailure != want || v.UserHookFailures != 3 {
		t.Fatalf("team = %+v %d", v.HookFailure, v.UserHookFailures)
	}
	card := summarize(v)
	if card.HookFailure == nil || *card.HookFailure != want {
		t.Fatalf("card = %+v", card.HookFailure)
	}
	b, _ := json.Marshal(card)
	if strings.Contains(string(b), "secret reply") || !strings.Contains(string(b), `"hookFailure":{"event":"Stop"`) {
		t.Fatalf("card JSON: %s", b)
	}
}

// BG99-01: a run whose wrapper still writes the session (its terminal just
// closed, the CLI is exiting) is named in the 409, so a restart waits for
// exactly that run and fails at once on any other owner.
func TestResumeNamesTheRunStillWritingTheSession(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	// CLI discovery stays confined to the fixture rather than the real PATH.
	bin := filepath.Join(filepath.Dir(e.home), "bin")
	t.Setenv("LOOM_CLI_PATH", bin)
	root := sessionRoot(t, e, "api")
	ws := e.workspace(root)
	id := "5f0c6a7e-9999-4000-8000-000000000009"
	writeClaudeSession(t, e.home, root, id, "重启中", "重启中")
	m := model.Manifest{Version: 1, ID: "exiting-run", Created: time.Now().UTC(), CWD: root, RootSessionID: id,
		NativeHome: filepath.Join(e.home, ".claude"), Profile: model.Profile{Name: "Fake CC", Engine: "claude", Command: "fakecc"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	// This test process stands in for the exiting wrapper.
	if err := store.Write(m.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid())}); err != nil {
		t.Fatal(err)
	}
	w := e.do(http.MethodPost, "/api/sessions/"+id+"/resume", map[string]any{"ws": ws}, bearer)
	var body struct{ Error, Terminal, Run string }
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if w.Code != http.StatusConflict || body.Run != m.ID || body.Terminal != "" {
		t.Fatalf("resume while the run's wrapper lives: %d %s", w.Code, w.Body)
	}
}

// FT97-01 (D78): a working agent's latest note of this turn, first line, no
// terminal controls or Markdown, at most 80 characters; nothing once it stops
// or before it says anything this turn.
func TestSaidLine(t *testing.T) {
	t.Parallel()
	turn := time.Date(2026, 11, 6, 3, 0, 0, 0, time.UTC)
	at := turn.Add(time.Minute)
	long := strings.Repeat("长", 100)
	for _, c := range []struct {
		name   string
		status model.Status
		notes  []string
		want   string
	}{
		{"first line of the latest", model.Active, []string{"更早", "\x1b[1m**根因已确认**\x1b[0m，接下来补测试\n第二行"}, "根因已确认，接下来补测试"},
		{"leading fence skipped", model.Active, []string{"```\n\n测试已红"}, "测试已红"},
		{"80 characters", model.Active, []string{long}, strings.Repeat("长", 79) + "…"},
		{"not working", model.Done, []string{"做完了"}, ""},
		{"nothing said this turn", model.Active, nil, ""},
	} {
		a := model.Agent{ID: "root", Status: c.status, UserTurns: []model.Entry{{Time: turn, Role: "user", Text: "修", NativeID: "u"}},
			Entries: []model.Entry{{Time: turn.Add(-time.Hour), Role: "assistant", Text: "上一轮的结论"}}}
		for _, n := range c.notes {
			a.Entries = append(a.Entries, model.Entry{Time: at, Role: "assistant", Text: n})
		}
		got := saidLine(a)
		if c.want == "" {
			if got != nil {
				t.Fatalf("%s: said = %+v", c.name, got)
			}
			continue
		}
		if got == nil || got.Text != c.want || !got.At.Equal(at) {
			t.Fatalf("%s: said = %+v", c.name, got)
		}
		v := buildTeam(model.Manifest{ID: "run"}, "term", model.Snapshot{Agents: []model.Agent{a, {ID: "w", ParentID: "root", Status: c.status, Entries: a.Entries, UserTurns: a.UserTurns}}}, time.Now(), "")
		if v.Said == nil || v.Said.Text != c.want || summarize(v).Said == nil || len(v.Members) != 1 || v.Members[0].Said == nil {
			t.Fatalf("%s: team/card/member said = %+v %+v %+v", c.name, v.Said, summarize(v).Said, v.Members)
		}
	}
}

// FT99-01: the team view lists the session's Workflow runs and each member's
// run and phase; the card carries the runs too (its chip and tooltip).
func TestTeamViewCarriesWorkflows(t *testing.T) {
	t.Parallel()
	snap := model.Snapshot{
		Agents:    []model.Agent{{ID: "root", Status: model.Done}, {ID: "a1", ParentID: "root", Name: "facts:dynamic", Workflow: "wf_1", Phase: "Facts", Status: model.Active}},
		Workflows: []model.Workflow{{ID: "wf_1", Name: "empty-trace", Status: model.WorkflowRunning, Phases: []string{"Facts", "Simulate"}, Phase: 1, Agents: 3, Done: 1}},
	}
	v := buildTeam(model.Manifest{ID: "run"}, "term", snap, time.Now(), "")
	if len(v.Workflows) != 1 || v.Workflows[0].Name != "empty-trace" || v.Workflows[0].Phase != 1 || len(v.Workflows[0].Phases) != 2 || v.Workflows[0].Done != 1 {
		t.Fatalf("workflows = %+v", v.Workflows)
	}
	if m := v.Members[0]; m.Workflow != "wf_1" || m.Phase != "Facts" {
		t.Fatalf("member = %+v", m)
	}
	if card := summarize(v); len(card.Workflows) != 1 || card.Workflows[0].Status != model.WorkflowRunning {
		t.Fatalf("card workflows = %+v", card.Workflows)
	}
	if d, _ := buildMember(model.Manifest{ID: "run"}, snap, "a1"); d.Workflow != "wf_1" || d.Phase != "Facts" {
		t.Fatalf("detail = %+v", d)
	}
}

// FT70-02: a task is linked to the member its delegation started (the
// owner is that member's id) and the member's detail carries what it was
// told; a task owned by no member, or a member matched only by name, gets
// no link.
func TestTaskMemberLink(t *testing.T) {
	t.Parallel()
	snap := model.Snapshot{
		Agents: []model.Agent{{ID: "root"}, {ID: "w", ParentID: "root", Name: "调研", Status: model.Active}, {ID: "n", ParentID: "root", Name: "按名字", Status: model.Active}},
		Tasks: []model.Task{
			{ID: "delegate:c1", DisplayID: "D1", Title: "调研缓存", Owner: "w", Description: "查一下缓存命中率\x1b[1m\x1b[0m\n只读，不改文件", Status: model.Active},
			{ID: "t2", Title: "无人认领", Owner: "nobody", Description: "x"},
			{ID: "t3", Title: "按名字", Owner: "按名字", Description: "按名字的任务"},
		},
	}
	v := buildTeam(model.Manifest{ID: "run"}, "term", snap, time.Now(), "")
	if v.Tasks[0].Member != "w" || v.Tasks[1].Member != "" || v.Tasks[2].Member != "" {
		t.Fatalf("task members = %q %q %q", v.Tasks[0].Member, v.Tasks[1].Member, v.Tasks[2].Member)
	}
	if d, _ := buildMember(model.Manifest{ID: "run"}, snap, "w"); d.Assigned != "查一下缓存命中率\n只读，不改文件" || d.AssignedTask != "D1" {
		t.Fatalf("assigned = %q %q", d.Assigned, d.AssignedTask)
	}
	if d, _ := buildMember(model.Manifest{ID: "run"}, snap, "n"); d.Assigned != "" {
		t.Fatalf("a name match is no delegation: %q", d.Assigned)
	}
}
