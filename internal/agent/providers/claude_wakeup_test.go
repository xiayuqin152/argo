package providers

import (
	"testing"
	"time"

	"loom/internal/agent/model"
)

// FT99-02: a turn whose last tool call is ScheduleWakeup has agreed to come
// back. The record shapes are the real Claude Code 2.x ones (a tool_use with
// delaySeconds/prompt/reason/noop, then a tool_result that names the time).
func TestClaudeScheduleWakeupIsRemembered(t *testing.T) {
	t.Parallel()
	wake := func(ts, id string, delay int) object {
		return claudeAssistant(ts, "tool_use", object{"type": "tool_use", "id": id, "name": "ScheduleWakeup",
			"input": object{"delaySeconds": delay, "prompt": "检查测试结果。然后继续写报告", "reason": "fallback heartbeat", "noop": false}})
	}
	result := func(ts, id, text string, failed bool) object {
		return claudeRec("user", ts, object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": id, "content": text, "is_error": failed}}}, nil)
	}
	reply := claudeAssistant("2026-11-01T10:00:04Z", "end_turn", object{"type": "text", "text": "测试在跑，约 25 分钟后回来看。"})
	at := func(s string) time.Time { t, _ := time.Parse(time.RFC3339, s); return t }
	for _, c := range []struct {
		name    string
		records []any
		want    *model.Wakeup
	}{
		{"the result's own time wins", []any{claudePrompt("2026-11-01T10:00:00Z", "跑全量测试"), wake("2026-11-01T10:00:02Z", "w1", 1500),
			result("2026-11-01T10:00:03Z", "w1", "Next wakeup scheduled for 18:26:00 (in 1517s). If you owe the user a status update…", false), reply},
			&model.Wakeup{At: at("2026-11-01T10:25:20Z"), Prompt: "检查测试结果。然后继续写报告"}},
		{"no result yet: the call's delay", []any{claudePrompt("2026-11-01T10:00:00Z", "跑"), wake("2026-11-01T10:00:02Z", "w1", 1200)},
			&model.Wakeup{At: at("2026-11-01T10:20:02Z"), Prompt: "检查测试结果。然后继续写报告"}},
		{"a later tool call is the last one", []any{claudePrompt("2026-11-01T10:00:00Z", "跑"), wake("2026-11-01T10:00:02Z", "w1", 1200),
			result("2026-11-01T10:00:03Z", "w1", "Next wakeup scheduled for 18:20:00 (in 1199s).", false), claudeToolUse("2026-11-01T10:00:05Z", "b1")}, nil},
		{"the user spoke after it", []any{claudePrompt("2026-11-01T10:00:00Z", "跑"), wake("2026-11-01T10:00:02Z", "w1", 1200), reply,
			claudePrompt("2026-11-01T10:02:00Z", "继续呗")}, nil},
		{"the schedule failed", []any{claudePrompt("2026-11-01T10:00:00Z", "跑"), wake("2026-11-01T10:00:02Z", "w1", 1200),
			result("2026-11-01T10:00:03Z", "w1", "/loop is not active", true), reply}, nil},
	} {
		lead, _ := claudeStateOf(t, c.records...)
		got := lead.Wakeup
		if (got == nil) != (c.want == nil) || got != nil && (!got.At.Equal(c.want.At) || got.Prompt != c.want.Prompt) {
			t.Errorf("%s: %+v, want %+v", c.name, got, c.want)
		}
	}
}
