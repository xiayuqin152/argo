package providers

import (
	"context"
	"strings"
	"testing"
)

// FT76-01: the plan approval names the plan by its first line.
func TestClaudePermissionNamesThePlan(t *testing.T) {
	for _, c := range []struct{ plan, want string }{
		{"# 修复登录超时\n\n1. 改 handler\n2. 加测试\n", "批准计划：修复登录超时"},
		{"\n  \n## Plan: split the handler  \nsteps", "批准计划：Plan: split the handler"},
		{"先改 handler，再补测试", "批准计划：先改 handler，再补测试"},
		{" \n", "批准退出计划模式"}, // Claude's own 「Exit plan mode?」 dialog
	} {
		if got, risk := claudePermission("ExitPlanMode", object{"plan": c.plan}, ""); got != c.want || risk != "" {
			t.Errorf("plan %q → %q, want %q", c.plan, got, c.want)
		}
	}
	if got := claudeToolActivity("ExitPlanMode", object{}); got != "提交计划" {
		t.Errorf("activity = %q", got)
	}
}

// FT76-01: Claude 2.1.289 sends PreToolUse(ExitPlanMode) with the tool_use_id
// and then PermissionRequest without one (measured, plan_mode-evidence
// probe-plan2.out), then a permission Notification that names nothing: it
// must not replace the request it echoes. The Ask keeps the call id so the plan can be read back;
// a revised plan is a new call, and a later ordinary permission has none.
func TestPlanApprovalAskKeepsTheCallID(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "plan-run")
	plan := func(id, text string) {
		in := map[string]any{"plan": text, "planFilePath": "/home/u/.claude/plans/fix-login.md"}
		hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "ExitPlanMode", "tool_input": in, "tool_use_id": id})
		hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "ExitPlanMode", "tool_input": in})
		// About 6 s later, with no tool name (measured).
		hook(t, map[string]any{"hook_event_name": "Notification", "session_id": "root", "message": "Claude Code needs your approval for the plan", "notification_type": "permission_prompt"})
	}
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	plan("toolu_p1", "# 修复登录超时\n\n1. 改 handler")
	if a := team(m).Agents[0].Ask; a == nil || a.Kind != "permission" || a.Text != "批准计划：修复登录超时" || a.Plan != "toolu_p1" {
		t.Fatalf("ask = %+v", a)
	}
	// 「Tell Claude what to change」 sends no hook; the revised plan is a new call.
	plan("toolu_p2", "# 修复登录超时（只改 handler）")
	if a := team(m).Agents[0].Ask; a == nil || a.Text != "批准计划：修复登录超时（只改 handler）" || a.Plan != "toolu_p2" {
		t.Fatalf("revised ask = %+v", a)
	}
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_input": map[string]any{"command": "go test"}, "tool_use_id": "toolu_b"})
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "Bash", "tool_input": map[string]any{"command": "go test"}})
	if a := team(m).Agents[0].Ask; a == nil || a.Text != "要执行：go test" || a.Plan != "" {
		t.Fatalf("permission after the plan = %+v", a)
	}
}

func TestPlanApprovalIsUntimedAndSurvivesIdlePrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	if !untimedTools["ExitPlanMode"] {
		t.Fatal("ExitPlanMode must be in untimedTools")
	}
	m := hookRun(t, "plan-idle-run")
	in := map[string]any{"plan": "# Long review\n1. Step one", "planFilePath": "/home/u/.claude/plans/long.md"}
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "ExitPlanMode", "tool_input": in, "tool_use_id": "toolu_plan"})
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "ExitPlanMode", "tool_input": in})
	// 60s later Claude emits idle_prompt notification while plan approval still waits.
	hook(t, map[string]any{"hook_event_name": "Notification", "session_id": "root", "notification_type": "idle_prompt", "message": "Claude is waiting for your input"})
	s := team(m)
	a := s.Agents[0]
	if a.Ask == nil || a.Ask.Kind != "permission" || a.Ask.Plan != "toolu_plan" {
		t.Fatalf("plan ask lost after idle_prompt: %+v", a.Ask)
	}
	if len(a.Open) != 1 || !a.Open[0].Untimed {
		t.Fatalf("ExitPlanMode open call not untimed: %+v", a.Open)
	}
}

// FT76-01: the plan is the input of its ExitPlanMode tool_use, read back from
// the transcript whatever chunk boundary cuts it; a tool_result or a later
// plan naming the id, another tool's call and a record still being written
// are not it.
func TestPlanText(t *testing.T) {
	plan := "# 计划\n\n" + strings.Repeat("1. 改 `handler.go`，补测试\n", 300)
	use := func(id, name string, in map[string]any) map[string]any {
		return map[string]any{"type": "assistant", "uuid": "a-" + id, "message": map[string]any{"content": []any{map[string]any{"type": "tool_use", "id": id, "name": name, "input": in}}}}
	}
	path := writeJSONL(t, []any{
		use("p1", "ExitPlanMode", map[string]any{"plan": plan, "planFilePath": "/p.md"}),
		map[string]any{"type": "user", "uuid": "r1", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "p1", "content": "rejected p1 b1"}}}},
		use("b1", "Bash", map[string]any{"command": "echo p1", "plan": "不是计划"}),
		use("p0", "ExitPlanMode", map[string]any{"plan": "旧计划，改见 p1"}),
	}, `{"type":"assistant","uuid":"a-p3","message":{"content":[{"type":"tool_use","id":"p3","name":"ExitPlanMode","input":{"plan":"写到一半`)
	defer func(c int) { answerChunk = c }(answerChunk)
	for _, chunk := range []int{7, 1000, 256 << 10} {
		answerChunk = chunk
		for id, want := range map[string]string{"p1": plan, "p0": "旧计划，改见 p1", "b1": "", "p3": "", "r1": ""} {
			got, ok, err := PlanText(context.Background(), path, id)
			if err != nil || ok != (want != "") || got != want {
				t.Fatalf("chunk %d %s: %.30q ok=%v err=%v", chunk, id, got, ok, err)
			}
		}
	}
}
