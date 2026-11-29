package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
)

// testdata/codex-async-ask.jsonl is a real Codex 0.163.0-alpha.5 TUI rollout
// (FT104-03 ②, trimmed to the records the collector reads): the agent asks
// with request_user_input_async, gets {"accepted":true}, keeps running a
// command, and the user answers through the TUI's ⇧← panel mid-turn, which
// records a <send_user_message_question_reply> user message.
func TestCodexAsyncQuestionFromTheRealRollout(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("testdata/codex-async-ask.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(data), "\n")
	reply := -1
	for i, l := range lines {
		if strings.Contains(l, "<send_user_message_question_reply>") {
			reply = i
			break
		}
	}
	if reply < 0 {
		t.Fatal("the fixture lost its question reply")
	}
	const id = "01a1af7e-9e18-7a53-bd89-f6ffd00fd453"
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines[:reply], "")), 0600); err != nil {
		t.Fatal(err)
	}
	c := newCodexCollector(model.Agent{ID: id, Status: model.Unknown})
	if err := c.parse(path, id); err != nil {
		t.Fatal(err)
	}
	a := c.agents[id]
	if a.Ask == nil || !a.Ask.Async || a.Ask.ID != "call_Pl2vX34GaspJDgvgXnPvOGfu" || a.Ask.Text != "Pick a color" || strings.Join(a.Ask.Options, "/") != "red/blue" {
		t.Fatalf("async question: %#v", a.Ask)
	}
	// The tool's own AgentMessage item (id = call id, delivery async) is the
	// question echoed, not something the agent said after asking.
	for _, e := range a.Entries {
		if e.Role == "assistant" && strings.HasPrefix(e.Text, "Pick a color") {
			t.Fatalf("the question's echo became an assistant message: %#v", a.Entries)
		}
	}
	appendRaw(t, path, strings.Join(lines[reply:], ""))
	if c.parse(path, id); a.Ask != nil {
		t.Fatalf("the ⇧← panel answer did not clear the question: %#v", a.Ask)
	}
}

// FT104-03 ③: what retires an async question. Measured on 105 real async
// asks (2026-10/11 rollouts): 20 of the 73 ⇧← answers arrived after the
// agent had said more in the same turn, so a later message does not retire
// it; a newer question does (the TUI then answers that one).
func TestCodexAsyncQuestionIsRetiredOnlyByAnAnswerOrANewerQuestion(t *testing.T) {
	t.Parallel()
	ask := func(id, name, title string, second int) object {
		return call(id, name, object{"questions": []any{object{"title": title}}}, second)
	}
	said := native("response_item", object{"type": "message", "id": "m1", "role": "assistant", "phase": "commentary", "content": []any{object{"type": "output_text", "text": "我先继续查平台接口"}}}, 3)
	for _, c := range []struct {
		name  string
		lines []any
		id    string
		async bool
	}{
		{"async ask", []any{ask("q1", "request_user_input_async", "模板 ID？", 2)}, "q1", true},
		{"sync ask", []any{ask("q1", "request_user_input", "模板 ID？", 2)}, "q1", false},
		{"a later message keeps it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), said}, "q1", true},
		{"a newer sync ask replaces it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), said, ask("q2", "request_user_input", "可以发布吗？", 4)}, "q2", false},
		{"a newer async ask replaces it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), ask("q2", "request_user_input_async", "还要别的吗？", 4)}, "q2", true},
		{"its accepted output keeps it", []any{ask("q1", "request_user_input_async", "模板 ID？", 2), native("response_item", object{"type": "function_call_output", "call_id": "q1", "output": `{"accepted":true}`}, 3)}, "q1", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "root.jsonl")
			writeLines(t, path, append([]any{codexMeta("root", "", ""), native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1)}, c.lines...)...)
			col := newCodexCollector(model.Agent{ID: "root", Status: model.Unknown})
			if err := col.parse(path, "root"); err != nil {
				t.Fatal(err)
			}
			a := col.agents["root"].Ask
			if a == nil || a.ID != c.id || a.Async != c.async {
				t.Fatalf("pending question: %#v", a)
			}
		})
	}
}
