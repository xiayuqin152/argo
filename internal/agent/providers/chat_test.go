package providers

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestChatNativeBlocks(t *testing.T) {
	for _, tt := range []struct {
		engine, raw string
		types       []string
		contains    string
	}{
		{"claude", `{"type":"assistant","uuid":"a","message":{"content":[{"type":"text","text":"## Full answer\n**safe** <script>"},{"type":"thinking","thinking":"consider"},{"type":"tool_use","id":"call","name":"Edit","input":{"file_path":"x.go","old_string":"--old","new_string":"++new"}}]}}`, []string{"message", "thinking", "tool"}, "---old"},
		{"claude", `{"type":"assistant","uuid":"bad-edit","message":{"content":[{"type":"tool_use","id":"bad","name":"MultiEdit","input":{"file_path":"x.go","edits":[null]}}]}}`, []string{"tool"}, "edits"},
		{"claude", `{"type":"user","uuid":"r","message":{"content":[{"type":"tool_result","tool_use_id":"call","content":"result body"}]}}`, []string{"result"}, "result body"},
		{"codex", `{"type":"response_item","payload":{"type":"reasoning","id":"r","summary":[{"type":"summary_text","text":"consider"}]}}`, []string{"thinking"}, "consider"},
		{"codex", `{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c","output":"done"}}`, []string{"result"}, "done"},
		{"codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"f","changes":{"x":{"unified_diff":"@@ -1 +1 @@\n-old\n+new"}}}}}`, []string{"tool"}, "+new"},
	} {
		t.Run(tt.engine+tt.types[0]+tt.contains, func(t *testing.T) {
			if !ChatRecordWanted(tt.engine, []byte(tt.raw)) {
				t.Fatal("native record skipped")
			}
			var o map[string]any
			if err := json.Unmarshal([]byte(tt.raw), &o); err != nil {
				t.Fatal(err)
			}
			items := ChatRecord(tt.engine, o)
			if len(items) != len(tt.types) {
				t.Fatalf("items: %+v", items)
			}
			var all strings.Builder
			for i, it := range items {
				if it.Type != tt.types[i] {
					t.Fatalf("type: %+v", it)
				}
				all.WriteString(it.Text + it.Diff)
			}
			if !strings.Contains(all.String(), tt.contains) {
				t.Fatalf("missing %q: %+v", tt.contains, items)
			}
		})
	}
	for _, text := range []string{"# AGENTS.md instructions", "<environment_context>private</environment_context>"} {
		if got := ChatRecord("codex", map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": text}}}}); len(got) != 0 {
			t.Fatalf("injected user text exposed: %+v", got)
		}
	}
}

func TestChatToolOutcomeShapes(t *testing.T) {
	for _, raw := range []string{
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":""}]}}`,
		`{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"a","type":"CommandExecution","command":["go","test","./x"],"aggregated_output":"FAIL tests","exit_code":1}}}`,
		`{"type":"response_item","payload":{"type":"function_call_output","call_id":"a","output":{"output":"FAIL tests","metadata":{"exit_code":1}}}}`,
	} {
		var record map[string]any
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			t.Fatal(err)
		}
		engine := "codex"
		if record["type"] == "user" {
			engine = "claude"
		}
		items := ChatRecord(engine, record)
		if len(items) != 1 || items[0].Call != "a" {
			t.Fatalf("lost call/result correlation: %+v", items)
		}
		it := items[0]
		if engine == "claude" && !it.Failed {
			t.Fatal("empty failed Claude result was lost")
		}
		if record["type"] == "event_msg" && (!it.Failed || it.Exit == nil || *it.Exit != 1 || it.Output != "FAIL tests" || strings.Contains(it.Text, "FAIL")) {
			t.Fatalf("command and output mixed or failure lost: %+v", it)
		}
		if strings.Contains(raw, "metadata") && (it.Output != "FAIL tests" || it.Text != "" || !it.Failed || it.Exit == nil || *it.Exit != 1) {
			t.Fatalf("structured Codex outcome lost: %+v", it)
		}
	}
}

func TestChatToolNativeObjectOutcomes(t *testing.T) {
	for _, tt := range []struct {
		raw, output, text string
		failed            bool
		exit              int
		hasExit           bool
	}{
		{raw: `{"isError":true,"content":[{"type":"text","text":"permission denied"}]}`, output: "permission denied", failed: true},
		{raw: `{"isError":false,"content":[{"type":"text","text":"opened"},{"type":"image","data":"private-image-bytes"},{"type":"text","text":"Exit code: 2"}]}`, output: "opened\nExit code: 2"},
		{raw: `{"isError":false,"content":[]}`},
		{raw: `{"isError":true,"content":[]}`, failed: true},
		{raw: `{"error":"cell not found"}`, output: "cell not found", failed: true},
		{raw: `{"error":{"code":-32602,"message":"cell not found"}}`, output: "cell not found", failed: true},
		{raw: `{"output":"FAIL","metadata":{"exit_code":2}}`, output: "FAIL", failed: true, exit: 2, hasExit: true},
		{raw: `{"output":"Exit code: 2","exit_code":0}`, output: "Exit code: 2", hasExit: true},
		{raw: `{"output":"","exit_code":0}`, hasExit: true},
		{raw: `{"isError":true,"output":"denied","exit_code":0}`, output: "denied", failed: true, hasExit: true},
		{raw: `{"unrecognized":"object"}`, text: `{"unrecognized":"object"}`},
		{raw: `{"data":{"hits":["needle"]},"exit_code":0}`, text: `{"data":{"hits":["needle"]},"exit_code":0}`, hasExit: true},
		{raw: `{"data":{"hits":["needle"]},"isError":true}`, text: `{"data":{"hits":["needle"]},"isError":true}`, failed: true},
		{raw: `{"data":{"hits":["needle"]},"metadata":{"exit_code":2}}`, text: `{"data":{"hits":["needle"]},"metadata":{"exit_code":2}}`, failed: true, exit: 2, hasExit: true},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			var native map[string]any
			if err := json.Unmarshal([]byte(tt.raw), &native); err != nil {
				t.Fatal(err)
			}
			for _, output := range []any{tt.raw, native} {
				items := ChatRecord("codex", map[string]any{"type": "response_item", "payload": map[string]any{
					"type": "function_call_output", "call_id": "same-call", "output": output,
				}})
				if len(items) != 1 || items[0].Call != "same-call" {
					t.Fatalf("lost result correlation: %+v", items)
				}
				it := items[0]
				if _, plainText := output.(string); plainText {
					if it.Text != tt.raw || it.Output != "" || it.Failed || it.Exit != nil {
						t.Fatalf("plain text treated as a native object: %+v", it)
					}
					continue
				}
				if it.Text != tt.text || it.Output != tt.output || it.Failed != tt.failed || (it.Exit != nil) != tt.hasExit || it.Exit != nil && *it.Exit != tt.exit {
					t.Fatalf("object outcome lost: %+v", it)
				}
			}
		})
	}
}

func TestChatLargeNativeObjectOutcomeSurvivesClipping(t *testing.T) {
	text := strings.Repeat("failure details\n", 5000)
	for _, output := range []map[string]any{
		{"isError": true, "content": []any{map[string]any{"type": "text", "text": text}}},
		{"output": text, "metadata": map[string]any{"exit_code": float64(2)}},
		{"error": map[string]any{"message": text}},
	} {
		items := ChatRecord("codex", map[string]any{"type": "response_item", "payload": map[string]any{
			"type": "function_call_output", "call_id": "large", "output": output,
		}})
		if len(items) != 1 {
			t.Fatalf("lost result: %+v", items)
		}
		it := items[0]
		if !it.Failed || it.Text != "" || len([]rune(it.Output)) != 65536 || !strings.HasSuffix(it.Output, "…") || !strings.HasPrefix(it.Output, "failure details\n") {
			t.Fatalf("large outcome lost: failed=%v exit=%v textLen=%d outputLen=%d", it.Failed, it.Exit, len(it.Text), len([]rune(it.Output)))
		}
		if output["metadata"] != nil && (it.Exit == nil || *it.Exit != 2) {
			t.Fatalf("exit code lost: %+v", it.Exit)
		}
	}
}

func TestChatCommandExecutionPreservesFailedStatusWithZeroExit(t *testing.T) {
	var record map[string]any
	if err := json.Unmarshal([]byte(`{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"command","type":"CommandExecution","command":["true"],"aggregated_output":"","exit_code":0,"status":"failed"}}}`), &record); err != nil {
		t.Fatal(err)
	}
	items := ChatRecord("codex", record)
	if len(items) != 1 || !items[0].Failed || items[0].Exit == nil || *items[0].Exit != 0 {
		t.Fatalf("native failed status overwritten: %+v", items)
	}
}

func TestChatCodexToolNamespace(t *testing.T) {
	var record map[string]any
	if err := json.Unmarshal([]byte(`{"type":"response_item","payload":{"type":"function_call","name":"run","namespace":"web","call_id":"search","arguments":"{\"search_query\":[{\"search\":\"documentation\"}]}"}}`), &record); err != nil {
		t.Fatal(err)
	}
	items := ChatRecord("codex", record)
	if len(items) != 1 || items[0].Name != "web.run" || items[0].Call != "search" {
		t.Fatalf("native namespace lost: %+v", items)
	}
}

func TestChatToolCwd(t *testing.T) {
	var claude map[string]any
	if err := json.Unmarshal([]byte(`{"type":"assistant","uuid":"a","cwd":"/repo/a","message":{"content":[{"type":"tool_use","id":"c","name":"Edit","input":{"file_path":"x.go","old_string":"a","new_string":"b"}}]}}`), &claude); err != nil {
		t.Fatal(err)
	}
	if got := ChatRecord("claude", claude); len(got) != 1 || got[0].Cwd != "/repo/a" {
		t.Fatalf("Claude tool cwd: %+v", got)
	}
	var codex map[string]any
	if err := json.Unmarshal([]byte(`{"type":"response_item","payload":{"type":"function_call","id":"c","call_id":"c","name":"Read","arguments":"{\"file_path\":\"x.go\"}","cwd":"/repo/b"}}`), &codex); err != nil {
		t.Fatal(err)
	}
	if got := ChatRecord("codex", codex); len(got) != 1 || got[0].Cwd != "/repo/b" {
		t.Fatalf("Codex tool cwd: %+v", got)
	}
	delete(codex["payload"].(map[string]any), "cwd")
	if got := ChatRecord("codex", codex); len(got) != 1 || got[0].Cwd != "" {
		t.Fatalf("missing native cwd must stay unknown: %+v", got)
	}
}

func TestChatMessageCwdIsRecordedNotInferred(t *testing.T) {
	for _, tt := range []struct{ engine, raw, cwd string }{
		{"claude", `{"type":"assistant","cwd":"/repo/recorded","message":{"content":[{"type":"text","text":"source.go:42"}]}}`, "/repo/recorded"},
		{"claude", `{"type":"assistant","cwd":"relative","message":{"content":[{"type":"text","text":"source.go:42"}]}}`, ""},
		{"claude", `{"type":"assistant","message":{"content":[{"type":"text","text":"source.go:42"}]}}`, ""},
		{"codex", `{"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"source.go:42"}]}}`, ""},
		{"codex", `{"type":"response_item","payload":{"type":"message","role":"assistant","cwd":"/repo/recorded","content":[{"type":"output_text","text":"source.go:42"}]}}`, "/repo/recorded"},
	} {
		var record map[string]any
		if err := json.Unmarshal([]byte(tt.raw), &record); err != nil {
			t.Fatal(err)
		}
		items := ChatRecord(tt.engine, record)
		if len(items) != 1 || items[0].Type != "message" || items[0].Cwd != tt.cwd {
			t.Fatalf("message source: %+v, want cwd=%q", items, tt.cwd)
		}
	}
}
