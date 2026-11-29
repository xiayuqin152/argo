package providers

import (
	"encoding/json"
	"strings"
	"testing"
)

// The field orders are the CLIs' own (Claude Code 2.x writes "message" before
// "type" in assistant records; Codex writes type and payload.type first).
func TestSearchRecordRole(t *testing.T) {
	for _, tc := range []struct {
		engine, record, want string
	}{
		{"claude", `{"parentUuid":null,"isSidechain":false,"promptId":"p","type":"user","message":{"role":"user","content":[{"type":"tool_result","content":"x"}]}}`, "user"},
		{"claude", `{"parentUuid":"a","isSidechain":false,"message":{"role":"assistant","content":[]},"type":"assistant"}`, "?"},
		{"claude", `{"type":"assistant","message":{"content":[]}}`, "assistant"},
		{"claude", `{"parentUuid":"a","isSidechain":false,"attachment":{"type":"x"},"type":"attachment"}`, "?"},
		{"claude", `{"type":"queue-operation","operation":"enqueue"}`, ""},
		{"claude", `{"parentUuid":null,"type":"system","subtype":"x"}`, ""},
		{"codex", `{"timestamp":"t","ordinal":1,"type":"response_item","payload":{"type":"message","id":"m","role":"assistant","content":[]}}`, "assistant"},
		{"codex", `{"timestamp":"t","type":"response_item","payload":{"type":"message","id":"m","role":"user","content":[]}}`, "user"},
		{"codex", `{"timestamp":"t","type":"response_item","payload":{"type":"message","id":"m","role":"developer","content":[]}}`, "?"},
		{"codex", `{"timestamp":"t","type":"response_item","payload":{"type":"function_call_output","call_id":"c","output":"x"}}`, ""},
		{"codex", `{"timestamp":"t","type":"response_item","payload":{"type":"reasoning","summary":[]}}`, ""},
		{"codex", `{"timestamp":"t","type":"event_msg","payload":{"type":"item_completed","thread_id":"x","item":{"type":"AgentMessage","id":"a"}}}`, "assistant"},
		{"codex", `{"timestamp":"t","type":"event_msg","payload":{"type":"item_completed","thread_id":"x","item":{"type":"FileChange"}}}`, ""},
		{"codex", `{"timestamp":"t","type":"event_msg","payload":{"type":"token_count","info":{}}}`, ""},
		{"codex", `{"payload":{"type":"message"},"type":"response_item"}`, "?"},
		{"codex", `{"timestamp":"t","type":"turn_context","payload":{}}`, ""},
	} {
		if got := SearchRecordRole(tc.engine, []byte(tc.record)); got != tc.want {
			t.Errorf("%s %s: role %q, want %q", tc.engine, tc.record, got, tc.want)
		}
		// Whatever the prefix says must agree with the full decode: a record
		// classified "" is never a SearchMessage, and a role is its role.
		var o map[string]any
		if err := json.Unmarshal([]byte(tc.record), &o); err != nil {
			t.Fatal(err)
		}
		withText := strings.Replace(tc.record, `"content":[]`, `"content":[{"type":"text","text":"x"}]`, 1)
		_ = json.Unmarshal([]byte(withText), &o)
		if m, ok := SearchMessageOf(tc.engine, o); ok && (tc.want == "" || tc.want != "?" && m.Role != tc.want) {
			t.Errorf("%s %s: prefix says %q, decode says %q", tc.engine, tc.record, tc.want, m.Role)
		}
	}
}

func TestSessionRecordDropsHarnessText(t *testing.T) {
	decode := func(s string) map[string]any {
		var o map[string]any
		if err := json.Unmarshal([]byte(s), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	for _, rec := range []string{
		`{"type":"user","message":{"role":"user","content":"<system-reminder>x</system-reminder>"}}`,
		`{"type":"user","isMeta":true,"message":{"role":"user","content":"meta"}}`,
		`{"type":"user","isSidechain":true,"message":{"role":"user","content":"side"}}`,
		`{"type":"user","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`,
	} {
		if e, s := SessionRecord("claude", decode(rec)); len(e)+len(s) != 0 {
			t.Errorf("%s: %+v %+v", rec, e, s)
		}
	}
	if e, _ := SessionRecord("codex", decode(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /x"}]}}`)); len(e) != 0 {
		t.Errorf("injected AGENTS.md: %+v", e)
	}
	e, s := SessionRecord("claude", decode(`{"type":"assistant","timestamp":"2026-11-01T10:00:00Z","uuid":"a","message":{"content":[{"type":"text","text":"答"},{"type":"tool_use","id":"t","name":"Bash","input":{"command":"ls"}}]}}`))
	if len(e) != 1 || e[0].Text != "答" || e[0].Role != "assistant" || len(s) != 1 {
		t.Errorf("answer and tool step: %+v %+v", e, s)
	}
}

// A Codex command item can hold megabytes of output and adds no message or
// step, so the session page must not read it in full.
func TestSessionPageSkipsCodexCommands(t *testing.T) {
	for rec, want := range map[string]bool{
		`{"timestamp":"t","type":"event_msg","payload":{"type":"item_completed","thread_id":"x","item":{"type":"CommandExecution","aggregated_output":"x"}}}`: false,
		`{"timestamp":"t","type":"event_msg","payload":{"type":"item_completed","thread_id":"x","item":{"type":"AgentMessage","id":"a"}}}`:                    true,
	} {
		if got := SessionRecordWanted("codex", []byte(rec)); got != want {
			t.Errorf("%s: wanted %v, want %v", rec, got, want)
		}
	}
}

// FT17-02: a reader keeps the call state between records, so a Claude
// tool_result names the call it ends (failed or not); Codex records no
// results. A single SessionRecord call has no earlier call to end.
func TestSessionReaderEndsCallsAcrossRecords(t *testing.T) {
	decode := func(s string) map[string]any {
		var o map[string]any
		if err := json.Unmarshal([]byte(s), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}
	call := `{"message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"go test ./..."}}]},"type":"assistant","timestamp":"2026-11-06T10:00:00Z","uuid":"a1"}`
	result := `{"type":"user","timestamp":"2026-11-06T10:00:01Z","uuid":"r1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","is_error":true,"content":"FAIL"}]}}`
	r := NewSessionReader("claude")
	_, steps, _, cmds := r.Record(decode(call))
	_, _, results, _ := r.Record(decode(result))
	if len(steps) != 1 || len(results) != 1 || results[0].Text != steps[0].Text || !results[0].Failed || cmds[steps[0].Text] != "go test ./..." {
		t.Fatalf("claude: steps %+v results %+v commands %v", steps, results, cmds)
	}
	long := "./deploy.sh " + strings.Repeat("x ", 70) + "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	_, steps, _, cmds = NewSessionReader("claude").Record(decode(strings.Replace(call, "go test ./...", long, 1)))
	if len(steps) != 1 || strings.Contains(steps[0].Text, "ghp_") || cmds[steps[0].Text] != long { // BG450-01: one key for the masked step
		t.Fatalf("claude long: steps %+v commands %v", steps, cmds)
	}
	if _, _, again, _ := NewSessionReader("claude").Record(decode(result)); len(again) != 0 {
		t.Fatalf("a fresh reader ended an unknown call: %+v", again)
	}
	c := NewSessionReader("codex")
	_, steps, _, cmds = c.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:00Z","payload":{"type":"function_call","name":"exec_command","call_id":"k","arguments":"{\"cmd\":\"rg 429 logs\"}"}}`))
	_, _, results, _ = c.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:01Z","payload":{"type":"function_call_output","call_id":"k","output":"x"}}`))
	if len(steps) != 1 || len(results) != 0 || cmds[steps[0].Text] != "rg 429 logs" {
		t.Fatalf("codex: steps %+v results %+v commands %v", steps, results, cmds)
	}
}
