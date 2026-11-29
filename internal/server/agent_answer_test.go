package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// FT2-01: the answer is the turn's last assistant message (text blocks with
// no tool step between them); everything before it is the turn's process.
func TestLatestTurn(t *testing.T) {
	at := func(s int) time.Time { return time.Date(2026, 11, 5, 10, 0, s, 0, time.UTC) }
	msg := func(s int, role, id string) model.Entry {
		return model.Entry{Time: at(s), Role: role, NativeID: id, Text: id}
	}
	step := func(s int) model.Entry { return model.Entry{Time: at(s), Role: "Bash", Text: "go test"} }
	turns := []model.Entry{msg(0, "user", "u0"), msg(10, "user", "u1")}
	ids := func(es []model.Entry) (out []string) {
		for _, e := range es {
			out = append(out, e.NativeID)
		}
		return out
	}
	for _, c := range []struct {
		name          string
		entries       []model.Entry
		steps         []model.Entry
		answer, ahead []string
		aheadSteps    int
		final         bool
	}{
		{"done", []model.Entry{msg(0, "user", "u0"), msg(1, "assistant", "old"), msg(10, "user", "u1"), msg(11, "assistant", "a1"), msg(13, "assistant", "a2"), msg(14, "assistant", "a3")},
			[]model.Entry{step(2), step(12)}, []string{"a2", "a3"}, []string{"a1"}, 1, true},
		{"same instant", []model.Entry{msg(10, "user", "u1"), msg(11, "assistant", "a1"), msg(11, "assistant", "a2")}, []model.Entry{step(11)}, []string{"a2"}, []string{"a1"}, 1, true},
		{"working", []model.Entry{msg(10, "user", "u1"), msg(11, "assistant", "a1")}, []model.Entry{step(12)}, []string{"a1"}, nil, 0, false},
		{"no answer yet", []model.Entry{msg(10, "user", "u1")}, []model.Entry{step(12)}, nil, nil, 1, false},
		// The prompt left the bounded window; the turn starts at its time.
		{"prompt clipped", []model.Entry{msg(1, "assistant", "old"), msg(11, "assistant", "a1")}, nil, []string{"a1"}, nil, 0, true},
	} {
		prompt, before, answer, final := latestTurn(model.Agent{Entries: c.entries, Steps: c.steps, UserTurns: turns})
		if prompt == nil || prompt.NativeID != "u1" || !slicesEqual(ids(answer), c.answer) || !slicesEqual(ids(before.Entries), c.ahead) || len(before.Steps) != c.aheadSteps || final != c.final {
			t.Fatalf("%s: prompt %+v answer %v ahead %v steps %d final %v", c.name, prompt, ids(answer), ids(before.Entries), len(before.Steps), final)
		}
	}
}

func slicesEqual(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

// FT2-02: GET /api/agents/{run}/answer returns the native Markdown past the
// 12000-character entry cap. If the transcript no longer holds the record
// the snapshot names (the session was rewritten between showing and
// copying), it is a 409, never the clipped text.
func TestAgentAnswerEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	now := time.Now().UTC()
	long := "## 结论\n\n" + strings.Repeat("- 第一条：限流在 `rate.go:42`\n", 600) // > 12000 runes
	record := func(o map[string]any) string { b, _ := json.Marshal(o); return string(b) }
	lines := []string{
		record(map[string]any{"type": "user", "uuid": "u1", "timestamp": now, "message": map[string]any{"role": "user", "content": "查限流"}}),
		record(map[string]any{"type": "assistant", "uuid": "a1", "timestamp": now.Add(time.Second), "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": long}}}}),
	}
	transcript := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl")
	write(t, transcript, strings.Join(lines, "\n")+"\n")
	path := "/api/agents/" + m.ID + "/answer"
	deadline := time.Now().Add(10 * time.Second)
	var v answerView
	for v.Text == "" && time.Now().Before(deadline) {
		e.api(http.MethodGet, path, nil, &v)
		time.Sleep(20 * time.Millisecond)
	}
	if v.Text != long || v.Prompt == nil || v.Prompt.Text != "查限流" || !v.Final || len(v.Process) != 0 {
		t.Fatalf("answer: %d runes final=%v prompt=%+v process=%d", len([]rune(v.Text)), v.Final, v.Prompt, len(v.Process))
	}
	e.s.setLoadEvery(time.Hour) // the snapshot keeps naming a1
	write(t, transcript, lines[0]+"\n")
	if w := e.do(http.MethodGet, path, nil, bearer); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "不在当前会话记录里") {
		t.Fatalf("rewritten transcript: %d %.200s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, "/api/agents/missing-run/answer", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
}

// FT76-01: 「查看计划」 reads the pending ExitPlanMode call's input.plan from
// the transcript by its tool_use id. The id must be the plan still waiting:
// one Claude replaced by a revised plan (the user asked for changes between
// opening and reading) or a transcript that lost the record is a 409.
func TestAgentPlanEndpoint(t *testing.T) {
	if isolate(t) {
		return
	}
	e := notificationEnv(t)
	a, _ := e.repos()
	ws := e.workspace(a)
	_, m := notificationAgent(t, e, ws, a)
	now := time.Now().UTC().Add(-time.Minute) // the records come before their hooks
	record := func(o map[string]any) string { b, _ := json.Marshal(o); return string(b) }
	exit := func(s int, id, plan string) string {
		return record(map[string]any{"type": "assistant", "uuid": "a-" + id, "timestamp": now.Add(time.Duration(s) * time.Second),
			"message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": "ExitPlanMode", "input": map[string]any{"plan": plan, "planFilePath": "/p.md"}}}}})
	}
	first, second := "# 修复登录超时\n\n1. 改 handler\n2. 加测试", "# 只改 handler\n\n1. 改 handler"
	lines := []string{record(map[string]any{"type": "user", "uuid": "u1", "timestamp": now, "message": map[string]any{"role": "user", "content": "先出方案"}}), exit(1, "toolu_p1", first)}
	transcript := filepath.Join(e.home, ".claude", "projects", providers.ClaudeProjectPath(a), m.RootSessionID+".jsonl")
	write(t, transcript, strings.Join(lines, "\n")+"\n")
	ask := func(id, plan string) {
		in := map[string]any{"plan": plan, "planFilePath": "/p.md"}
		notificationHook(t, m, "PreToolUse", map[string]any{"tool_name": "ExitPlanMode", "tool_input": in, "tool_use_id": id})
		notificationHook(t, m, "PermissionRequest", map[string]any{"tool_name": "ExitPlanMode", "tool_input": in})
	}
	plan := func(id string) *httptest.ResponseRecorder {
		return e.do(http.MethodGet, "/api/agents/"+m.ID+"/plan?id="+id, nil, bearer)
	}
	ask("toolu_p1", first)
	c := waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Ask != nil && c.Ask.Plan == "toolu_p1" })
	if c.Ask.Kind != "permission" || c.Ask.Text != "批准计划：修复登录超时" {
		t.Fatalf("card ask = %+v", c.Ask)
	}
	var v planView
	if w := plan("toolu_p1"); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Text != first {
		t.Fatalf("plan: %d %.200s", w.Code, w.Body)
	}
	lines = append(lines, exit(3, "toolu_p2", second))
	write(t, transcript, strings.Join(lines, "\n")+"\n")
	ask("toolu_p2", second)
	waitCard(t, e, ws, m.ID, func(c agentCard) bool { return c.Ask != nil && c.Ask.Plan == "toolu_p2" })
	for _, id := range []string{"toolu_p1", "", "u1"} {
		if w := plan(id); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "不在等待批准") {
			t.Fatalf("plan %q no longer waiting: %d %.200s", id, w.Code, w.Body)
		}
	}
	if w := plan("toolu_p2"); w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.Text != second {
		t.Fatalf("revised plan: %d %.200s", w.Code, w.Body)
	}
	e.s.setLoadEvery(time.Hour) // the snapshot keeps naming toolu_p2
	write(t, transcript, lines[0]+"\n")
	if w := plan("toolu_p2"); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "不在当前会话记录里") {
		t.Fatalf("rewritten transcript: %d %.200s", w.Code, w.Body)
	}
	if w := e.do(http.MethodGet, "/api/agents/missing-run/plan?id=x", nil, bearer); w.Code != http.StatusNotFound {
		t.Fatalf("unknown run: %d %s", w.Code, w.Body)
	}
}
