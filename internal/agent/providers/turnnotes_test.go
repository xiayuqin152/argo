package providers

import (
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
)

func noteTexts(a model.Agent) []string {
	var out []string
	for _, e := range model.TurnNotes(a) {
		out = append(out, e.Text)
	}
	return out
}

// FT97-01/FT98-01: what a working Claude agent said since the user's latest
// prompt — the text blocks between its tool calls; an injected meta record is
// no new turn, the previous turn's conclusion is not included.
func TestTurnNotesClaude(t *testing.T) {
	t.Parallel()
	text := func(s string) object { return object{"type": "text", "text": s} }
	tool := object{"type": "tool_use", "id": "c1", "name": "Bash", "input": object{"command": "go test"}}
	a, _ := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "上一轮"),
		claudeAssistant("2026-11-01T10:00:01Z", "end_turn", text("上一轮的结论")),
		claudePrompt("2026-11-01T10:01:00Z", "修一下"),
		claudeAssistant("2026-11-01T10:01:05Z", "tool_use", text("根因已确认，接下来补测试"), tool),
		claudeRec("user", "2026-11-01T10:01:06Z", object{"role": "user", "content": "<system-reminder>x</system-reminder>"}, object{"isMeta": true}),
		claudeAssistant("2026-11-01T10:01:09Z", "tool_use", text("测试已红，开始修"), tool),
	)
	got := noteTexts(a)
	if len(got) != 2 || got[0] != "根因已确认，接下来补测试" || got[1] != "测试已红，开始修" || a.Status != model.Active {
		t.Fatalf("notes = %q (%s)", got, a.Status)
	}
}

// Codex writes each commentary twice (item_completed AgentMessage and the
// response_item message, same id, measured on 0.163 rollouts); it counts once.
func TestTurnNotesCodex(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	user := func(id, text string, s int) object {
		return native("response_item", object{"type": "message", "id": id, "role": "user", "content": []any{object{"type": "input_text", "text": text}}}, s)
	}
	commentary := func(id, text string, s int) []any {
		return []any{
			native("event_msg", object{"type": "item_completed", "item": object{"type": "AgentMessage", "id": id, "phase": "commentary", "content": []any{object{"type": "Text", "text": text}}}}, s),
			native("response_item", object{"type": "message", "id": id, "role": "assistant", "phase": "commentary", "content": []any{object{"type": "output_text", "text": text}}}, s),
		}
	}
	lines := []any{codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1), user("u1", "上一轮", 1)}
	lines = append(lines, commentary("m0", "上一轮的进度", 2)...)
	lines = append(lines, native("event_msg", object{"type": "task_complete", "turn_id": "t1"}, 3),
		native("event_msg", object{"type": "task_started", "turn_id": "t2"}, 10), user("u2", "修一下", 10))
	lines = append(lines, commentary("m1", "我先查群里的讨论", 11)...)
	lines = append(lines, native("response_item", object{"type": "custom_tool_call", "call_id": "c1", "name": "exec", "input": "go test"}, 12))
	lines = append(lines, commentary("m2", "第一轮定向验证已通过", 13)...)
	writeLines(t, path, lines...)
	a, _ := codexRootState(t, path, newCodexCollector(model.Agent{ID: "root"}), codexAt(14))
	got := noteTexts(a)
	if len(got) != 2 || got[0] != "我先查群里的讨论" || got[1] != "第一轮定向验证已通过" || a.Status != model.Active {
		t.Fatalf("notes = %q (%s)", got, a.Status)
	}
}
