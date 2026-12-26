package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
)

func TestChatReadingPhase(t *testing.T) {
	for _, tc := range []struct{ role, phase, want string }{
		{"assistant", "commentary", "commentary"},
		{"assistant", "final_answer", "final_answer"},
		{"assistant", "unknown", ""},
		{"user", "commentary", ""},
	} {
		block := map[string]any{"type": "message", "role": tc.role, "phase": tc.phase,
			"content": []any{map[string]any{"type": "output_text", "text": "test"}}}
		if tc.role == "user" {
			block["content"] = []any{map[string]any{"type": "input_text", "text": "test"}}
		}
		items := ChatRecord("codex", map[string]any{"type": "response_item", "payload": block})
		if len(items) != 1 || items[0].Phase != tc.want {
			t.Fatalf("%s/%s: got %+v, want phase %q", tc.role, tc.phase, items, tc.want)
		}
	}
}

func TestChatCodexReasoningSummaryJoinsParagraphs(t *testing.T) {
	raw := `{"type":"response_item","payload":{"type":"reasoning","id":"r","summary":[` +
		`{"type":"summary_text","text":"first paragraph"},` +
		`{"type":"summary_text","text":"second paragraph"},` +
		`{"type":"summary_text","text":"  \n\t "}]}}`
	var record map[string]any
	if err := json.Unmarshal([]byte(raw), &record); err != nil {
		t.Fatal(err)
	}
	items := ChatRecord("codex", record)
	if len(items) != 1 || items[0].Type != "thinking" ||
		items[0].Text != "first paragraph\n\nsecond paragraph" {
		t.Fatalf("reasoning summary = %+v, want paragraphs separated by a blank line", items)
	}
}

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

func TestChatClaudeEditRequestAndReceipt(t *testing.T) {
	// The call is a preview. Keep its original arguments, even when a result
	// later reports different changes or the old client supplies no patch.
	in := object{"file_path": "x.go", "edits": []any{
		object{"old_string": "one", "new_string": "requested", "replace_all": true},
		object{"old_string": "two", "new_string": "\n"},
	}}
	wantText, _ := json.MarshalIndent(in, "", "  ")
	call := claudeTool("edit", "MultiEdit", in, 1)
	for range 2 {
		items := ChatRecord("claude", call)
		if len(items) != 1 || items[0].Text != string(wantText) || items[0].Completed ||
			!strings.Contains(items[0].Diff, "-one\n+requested\n") || !strings.Contains(items[0].Diff, "-two\n+\n") {
			t.Fatalf("changed tool input or preview: %+v", items)
		}
	}
	result := object{"filePath": "/x.go", "originalFile": "private", "content": "private", "structuredPatch": []any{
		object{"oldStart": 2, "oldLines": 4, "newStart": 2, "newLines": 5, "lines": []any{" ctx", "", "-", "+actual", "+", " "}},
		object{"oldStart": 20, "oldLines": 1, "newStart": 21, "newLines": 1, "lines": []any{"-old", "+new", `\ No newline at end of file`}},
	}}
	receipt := claudeResult("edit", false, result, 2)
	const want = "--- a/x.go\n+++ b/x.go\n@@ -2,4 +2,5 @@\n ctx\n \n-\n+actual\n+\n \n@@ -20,1 +21,1 @@\n-old\n+new\n\\ No newline at end of file\n"
	got := ChatRecord("claude", receipt)
	if len(got) != 1 || got[0].Type != "result" || got[0].Call != "edit" || got[0].Text != "Tool result" ||
		got[0].Failed || got[0].Diff != want || strings.Contains(js(got), "private") {
		t.Fatalf("unexpected edit receipt: %+v", got)
	}
	for _, blockError := range []bool{true, false} {
		result["success"] = blockError // conflicting flags: either failure wins
		items := ChatRecord("claude", claudeResult("edit", blockError, result, 2))
		if len(items) != 1 || !items[0].Failed || items[0].Diff != "" || items[0].Text != "Tool result" {
			t.Fatalf("failed edit: %+v", items)
		}
	}
}

func TestChatClaudePatchOwnership(t *testing.T) {
	record := transcriptRecordFixture(t)
	if got := ChatRecord("claude", record); len(got) != 1 || got[0].Diff != "--- a/repo/docs/api.md\n+++ b/repo/docs/api.md\n@@ -1,1 +1,1 @@\n-old\n+new\n" {
		t.Fatalf("stream result: %+v", got)
	}
	hunk := object{"oldStart": 0, "oldLines": 0, "newStart": 1, "newLines": 1, "lines": []any{"+created"}}
	result := object{"filePath": "x.go", "type": "create", "structuredPatch": []any{hunk}}
	got := ChatRecord("claude", claudeResult("c", false, result, 1))
	if len(got) != 1 || got[0].Diff != "--- /dev/null\n+++ b/x.go\n@@ -0,0 +1,1 @@\n+created\n" {
		t.Fatalf("create: %+v", got)
	}
	ambiguous := claudeResult("c", false, result, 1)
	msg := obj(ambiguous["message"])
	msg["content"] = append(arr(msg["content"]), object{"type": "tool_result", "tool_use_id": "d"})
	child := claudeResult("c", false, result, 1)
	child["parent_tool_use_id"] = "other"
	for _, rec := range []object{
		ambiguous, child, claudeResult(" ", false, result, 1), claudeResult("c", false, nil, 1),
		claudeResult("c", false, object{"filePath": "x.go", "tool_use_id": "other", "structuredPatch": []any{hunk}}, 1),
		claudeResult("c", false, object{"filePath": "x.go", "structuredPatch": []any{hunk, nil}}, 1),
		claudeResult("c", false, object{"filePath": "x.go\n+++ bad", "structuredPatch": []any{hunk}}, 1),
		claudeResult("c", false, object{"filePath": "x.go", "structuredPatch": []any{
			object{"oldStart": 1, "oldLines": 1, "newStart": 1, "newLines": 1, "lines": []any{"-missing replacement"}},
		}}, 1),
	} {
		items := ChatRecord("claude", rec)
		if len(items) == 0 || strings.Contains(js(items), `"diff":`) {
			t.Fatalf("unexpected patch: %+v", items)
		}
	}
}

func TestChatClaudePatchLimit(t *testing.T) {
	rec := transcriptRecordFixture(t)
	hunk := obj(arr(obj(rec["tool_use_result"])["structuredPatch"])[0])
	const prefix = "--- a/repo/docs/api.md\n+++ b/repo/docs/api.md\n@@ -1,1 +1,1 @@\n-old\n+"
	line := "+\x1b[31m" + strings.Repeat("界", 65536-len(prefix)-10) + " sk-abcdefghijkLMNOPQRST0123456789 " + strings.Repeat("z", 100)
	hunk["lines"] = []any{"-old", line}
	items := ChatRecordWithSource("claude", rec, nil)
	if len(items) != 1 || !strings.HasPrefix(items[0].Diff, prefix+"界") || strings.Contains(items[0].Diff, "sk-") ||
		utf8.RuneCountInString(items[0].Diff) != 65536 || !strings.HasSuffix(items[0].Diff, "…") {
		t.Fatal("applied patch was not cleaned, masked and clipped at the legacy limit")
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
		{raw: `{"success":false,"output":"refused"}`, output: "refused", failed: true},
		{raw: `{"status":"unknown","output":"legacy"}`, output: "legacy"},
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

func TestChatCommandExecutionCompletedWire(t *testing.T) {
	wire := func(t *testing.T, item ChatItem) map[string]any {
		t.Helper()
		raw, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tt := range []struct {
		name   string
		status string
		failed bool
	}{
		{name: "successful empty output", status: "completed"},
		{name: "failed empty output", status: "failed", failed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var record map[string]any
			raw := `{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"same","type":"CommandExecution","command":["true"],"status":"` + tt.status + `","exit_code":null,"aggregated_output":null}}}`
			if err := json.Unmarshal([]byte(raw), &record); err != nil {
				t.Fatal(err)
			}
			items := ChatRecord("codex", record)
			if len(items) != 1 || !items[0].Completed || items[0].Failed != tt.failed {
				t.Fatalf("completed command = %+v", items)
			}
			out := wire(t, items[0])
			if out["completed"] != true {
				t.Fatalf("completed missing from wire: %v", out)
			}
			if _, ok := out["output"]; ok {
				t.Fatalf("empty output was fabricated: %v", out)
			}
			if _, ok := out["exit"]; ok {
				t.Fatalf("nil exit was fabricated: %v", out)
			}
			if failed, ok := out["failed"]; ok != tt.failed || ok && failed != true {
				t.Fatalf("failed wire value = %v, present=%v", failed, ok)
			}
		})
	}

	var record map[string]any
	if err := json.Unmarshal([]byte(`{"type":"response_item","payload":{"type":"function_call","id":"same","call_id":"same","name":"exec_command","arguments":"{\"cmd\":\"true\"}"}}`), &record); err != nil {
		t.Fatal(err)
	}
	items := ChatRecord("codex", record)
	if len(items) != 1 || items[0].Completed {
		t.Fatalf("ordinary function call marked complete: %+v", items)
	}
	if _, ok := wire(t, items[0])["completed"]; ok {
		t.Fatal("ordinary function call serialized completed")
	}
}

func TestChatFileChangeCompletedWire(t *testing.T) {
	for _, status := range []string{"", "completed", "declined", "failed", "rejected", "in_progress"} {
		name := status
		if name == "" {
			name = "missing status"
		}
		t.Run(name, func(t *testing.T) {
			item := map[string]any{
				"type": "FileChange", "id": "fc",
				"changes": map[string]any{"x.go": map[string]any{"type": "update", "unified_diff": "@@ -1 +1 @@\n-old\n+new"}},
			}
			if status != "" {
				item["status"] = status
			}
			items := ChatRecord("codex", map[string]any{"type": "event_msg", "payload": map[string]any{
				"type": "item_completed", "item": item,
			}})
			wantFailed := status == "failed" || status == "declined" || status == "rejected"
			wantCompleted := status != "in_progress"
			if len(items) != 1 || items[0].Completed != wantCompleted || items[0].Failed != wantFailed {
				t.Fatalf("completed FileChange = %+v", items)
			}
			if !strings.Contains(items[0].Text, "unified_diff") || !strings.Contains(items[0].Diff, "+new") {
				t.Fatalf("original FileChange record lost: %+v", items[0])
			}
			raw, err := json.Marshal(items[0])
			if err != nil {
				t.Fatal(err)
			}
			var out map[string]any
			if err := json.Unmarshal(raw, &out); err != nil {
				t.Fatal(err)
			}
			if done, ok := out["completed"]; ok != wantCompleted || ok && done != true {
				t.Fatalf("incorrect FileChange completion: %v", out)
			}
			if failed, ok := out["failed"]; ok != wantFailed || ok && failed != true {
				t.Fatalf("failed wire value = %v, present=%v", failed, ok)
			}
			if _, ok := out["output"]; ok {
				t.Fatalf("FileChange output was fabricated: %v", out)
			}
		})
	}
}

func TestChatCodexPatchRecords(t *testing.T) {
	const patch = "*** Begin Patch\n*** Add File: a\n+line\n*** End Patch"
	args := js(object{"patch": patch, "extra": "kept"})
	for _, tc := range []struct {
		name, status, want string
		failed             bool
	}{
		{"apply_patch", "completed", patch, false}, {"functions.apply_patch", "declined", patch, true},
		{"other.apply_patch", "", "", false}, {"not_apply_patch", "", "", false},
	} {
		items := ChatRecord("codex", native("response_item", object{
			"type": "function_call", "name": tc.name, "arguments": args, "status": tc.status, "call_id": "p",
		}, 1))
		if len(items) != 1 || items[0].Text != args || items[0].Diff != tc.want || items[0].Failed != tc.failed || items[0].Completed != tc.failed {
			t.Errorf("%s: %+v", tc.name, items)
		}
	}
	for _, tc := range []struct {
		output any
		failed bool
	}{
		{"Script completed\nOutput:\npatch rejected by user", false},
		{"Script failed\nOutput:\n", true},
		{"patch rejected by user", true}, {"apply_patch verification failed: no match", true},
		{object{"status": "declined", "output": ""}, true}, {object{"success": false, "output": ""}, true},
	} {
		var items []ChatItem
		for _, rec := range []object{
			native("response_item", object{"type": "custom_tool_call", "call_id": "p", "name": "apply_patch", "input": patch}, 1),
			native("event_msg", object{"type": "patch_apply_end", "call_id": "p", "success": !tc.failed}, 2),
			native("response_item", object{"type": "custom_tool_call_output", "call_id": "p", "output": tc.output}, 3),
		} {
			items = append(items, ChatRecord("codex", rec)...)
		}
		if len(items) != 2 || items[0].Diff != patch || items[0].Completed || items[0].Call != items[1].Call ||
			items[1].Type != "result" || items[1].Failed != tc.failed || items[1].Diff != "" {
			t.Errorf("%v: %+v", tc.output, items)
		}
	}
	if items := ChatRecord("codex", decodeObj(t, rawScriptOutput(1, "p", "Script running with cell ID 7"))); len(items) != 0 {
		t.Fatalf("running script closed the patch call: %+v", items)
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

func TestChatRecordWanted(t *testing.T) {
	for _, tc := range []struct {
		name, engine, prefix string
		want                 bool
	}{
		// Claude accepted
		{"claude user", "claude", `{"type":"user","message":{"role":"user","content":"hi"}}`, true},
		{"claude assistant", "claude", `{"type":"assistant","message":{"content":[]}}`, true},
		{"claude message before type", "claude", `{"parentUuid":"a","message":{"role":"assistant","content":[]},"type":"assistant"}`, true},
		{"claude origin before type", "claude", `{"parentUuid":null,"origin":{"kind":"peer"},"type":"user"}`, true},
		{"claude array before type", "claude", `{"items":[1,2],"type":"progress"}`, true},
		{"claude escaped type", "claude", `{"type":"u\u0073er"}`, true},
		{"claude truncated", "claude", `{"parentUuid":"a","type":"us`, true},
		{"claude queued attachment type first", "claude", `{"type":"attachment","attachment":{"type":"queued_command","prompt":"hi"}}`, true},
		{"claude queued attachment native order", "claude", `{"parentUuid":"p1","isSidechain":false,"attachment":{"type":"queued_command","prompt":"hi"},"type":"attachment"}`, true},
		{"claude attachment ambiguous nested", "claude", `{"parentUuid":"p1","attachment":{"origin":{"kind":"peer"},"type":"queued_command"},"type":"attachment"}`, true},
		{"claude system compact_boundary", "claude", `{"type":"system","subtype":"compact_boundary","compactMetadata":{"trigger":"auto"}}`, true},
		{"claude system compact_boundary reversed", "claude", `{"subtype":"compact_boundary","type":"system"}`, true},
		{"claude system local_command", "claude", `{"type":"system","subtype":"local_command","content":"<local-command-stdout>ok</local-command-stdout>"}`, true},
		{"claude system local_command reversed", "claude", `{"subtype":"local_command","type":"system"}`, true},
		// Claude rejected
		{"claude system api_error", "claude", `{"type":"system","subtype":"api_error","retryAttempt":3,"maxRetries":3}`, false},
		{"claude system api_error reversed", "claude", `{"subtype":"api_error","type":"system","retryAttempt":3}`, false},
		{"claude system turn_duration", "claude", `{"type":"system","subtype":"turn_duration"}`, false},
		{"claude system init", "claude", `{"type":"system","subtype":"init"}`, false},
		{"claude system no subtype complete", "claude", `{"type":"system","uuid":"s1"}`, false},
		{"claude compact_boundary on progress", "claude", `{"subtype":"compact_boundary","type":"progress"}`, false},
		{"claude queue-operation", "claude", `{"type":"queue-operation","operation":"enqueue","content":"x"}`, false},
		{"claude custom-title", "claude", `{"type":"custom-title","customTitle":"t"}`, false},
		{"claude ai-title", "claude", `{"type":"ai-title","aiTitle":"t"}`, false},
		{"claude summary", "claude", `{"type":"summary","summary":"s"}`, false},
		{"claude progress", "claude", `{"type":"progress","data":{"type":"hook_progress"}}`, false},
		{"claude progress after escaped scalar", "claude", `{"cwd":"C:\\work\\repo","type":"progress"}`, false},
		{"claude attachment instructions", "claude", `{"type":"attachment","attachment":{"type":"instructions","files":[]}}`, false},
		{"claude attachment hook error native order", "claude", `{"parentUuid":"p1","isSidechain":false,"attachment":{"type":"hook_non_blocking_error","hook":"x"},"type":"attachment"}`, false},
		{"claude attachment nested_memory native order", "claude", `{"parentUuid":"p1","attachment":{"type":"nested_memory","content":{}},"type":"attachment"}`, false},
		{"claude empty object", "claude", `{}`, false},

		// Codex accepted
		{"codex empty top type", "codex", `{"payload":{"type":"message"},"type":"response_item"}`, true},
		{"codex truncated", "codex", `{"timestamp":"t","type":"res`, true},
		{"codex response_item truncated payload", "codex", `{"type":"response_item","payload":{"id":"1"`, true},
		{"codex response_item message", "codex", `{"type":"response_item","payload":{"type":"message","role":"user","content":[]}}`, true},
		{"codex response_item reasoning", "codex", `{"type":"response_item","payload":{"type":"reasoning","summary":[]}}`, true},
		{"codex response_item function_call", "codex", `{"type":"response_item","payload":{"type":"function_call","name":"exec_command"}}`, true},
		{"codex response_item custom_tool_call", "codex", `{"type":"response_item","payload":{"type":"custom_tool_call","name":"apply_patch"}}`, true},
		{"codex response_item function_call_output", "codex", `{"type":"response_item","payload":{"type":"function_call_output","call_id":"c"}}`, true},
		{"codex response_item custom_tool_call_output", "codex", `{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"c"}}`, true},
		{"codex event_msg truncated payload", "codex", `{"type":"event_msg","payload":{"id":"1"`, true},
		{"codex event_msg item_completed truncated", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"1"`, true},
		{"codex event_msg CommandExecution", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"c"}}}`, true},
		{"codex event_msg FileChange", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"f"}}}`, true},
		{"codex event_msg ContextCompaction", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"ContextCompaction","id":"cmp"}}}`, true},
		{"codex event_msg context_compacted", "codex", `{"type":"event_msg","payload":{"type":"context_compacted","id":"cc"}}`, true},
		// Codex rejected
		{"codex compacted", "codex", `{"type":"compacted","payload":{"message":"","replacement_history":[]}}`, false},
		{"codex session_meta", "codex", `{"type":"session_meta","payload":{"id":"s"}}`, false},
		{"codex turn_context", "codex", `{"type":"turn_context","payload":{"model":"gpt-5"}}`, false},
		{"codex response_item agent_message", "codex", `{"type":"response_item","payload":{"type":"agent_message","role":"assistant"}}`, false},
		{"codex event_msg token_count", "codex", `{"type":"event_msg","payload":{"type":"token_count","info":{}}}`, false},
		{"codex patch mirror", "codex", `{"type":"event_msg","payload":{"type":"patch_apply_end","call_id":"p"}}`, false},
		{"codex event_msg task_started", "codex", `{"type":"event_msg","payload":{"type":"task_started"}}`, false},
		{"codex event_msg task_complete", "codex", `{"type":"event_msg","payload":{"type":"task_complete"}}`, false},
		{"codex event_msg turn_aborted", "codex", `{"type":"event_msg","payload":{"type":"turn_aborted"}}`, false},
		{"codex event_msg AgentMessage", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a"}}}`, false},
		{"codex event_msg SubAgentActivity", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"SubAgentActivity"}}}`, false},

		// Unknown engine
		{"unknown engine", "other", `{"type":"user"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ChatRecordWanted(tc.engine, []byte(tc.prefix)); got != tc.want {
				t.Fatalf("ChatRecordWanted(%q, %s) = %v, want %v", tc.engine, tc.prefix, got, tc.want)
			}
		})
	}
}

func TestClaudeChatRecordPrefixZeroAlloc(t *testing.T) {
	for _, sample := range [][]byte{
		[]byte(`{"parentUuid":null,"type":"user","message":{"role":"user","content":"hi"}}`),
		[]byte(`{"parentUuid":null,"type":"system","subtype":"compact_boundary","compactMetadata":{"trigger":"auto"}}`),
		[]byte(`{"parentUuid":null,"subtype":"local_command","type":"system","content":"<local-command-stdout>ok</local-command-stdout>"}`),
		[]byte(`{"parentUuid":null,"type":"system","subtype":"api_error","retryAttempt":3}`),
		[]byte(`{"parentUuid":null,"type":"system","subtype":"turn_duration","durationMs":12}`),
		[]byte(`{"parentUuid":"p1","attachment":{"type":"queued_command","prompt":"hi"},"type":"attachment"}`),
		[]byte(`{"type":"progress","data":{"type":"hook_progress"}}`),
	} {
		allocs := testing.AllocsPerRun(100, func() {
			_ = claudeChatRecordPrefix(sample)
		})
		if allocs != 0 {
			t.Fatalf("claudeChatRecordPrefix(%s) allocated %v times, want 0", sample, allocs)
		}
	}
}

func TestChatEventProjection(t *testing.T) {
	parse := func(raw string) map[string]any {
		t.Helper()
		var o map[string]any
		if err := json.Unmarshal([]byte(raw), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}

	// Claude compact_boundary variants
	for _, tc := range []struct {
		name, raw, wantID, wantText string
	}{
		{
			"manual with preTokens",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-1","cwd":"/work","timestamp":"2026-12-08T01:00:00Z","compactMetadata":{"trigger":"manual","preTokens":123456}}`,
			"cb-1", "已手动压缩上下文 · 压缩前 12.3 万",
		},
		{
			"auto with preTokens",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-2","timestamp":"2026-12-08T01:01:00Z","compactMetadata":{"trigger":"auto","preTokens":88000}}`,
			"cb-2", "已自动压缩上下文 · 压缩前 8.8 万",
		},
		{
			"unknown trigger without preTokens",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-3","timestamp":"2026-12-08T01:02:00Z","compactMetadata":{}}`,
			"cb-3", "已压缩上下文",
		},
		{
			"below 10k keeps tokens",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-4","timestamp":"2026-12-08T01:03:00Z","compactMetadata":{"trigger":"manual","preTokens":9999}}`,
			"cb-4", "已手动压缩上下文 · 压缩前 9999 tokens",
		},
		{
			"exact 10k trims .0",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-5","timestamp":"2026-12-08T01:04:00Z","compactMetadata":{"trigger":"manual","preTokens":10000}}`,
			"cb-5", "已手动压缩上下文 · 压缩前 1 万",
		},
		{
			"exact 100k trims .0",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-6","timestamp":"2026-12-08T01:05:00Z","compactMetadata":{"trigger":"auto","preTokens":100000}}`,
			"cb-6", "已自动压缩上下文 · 压缩前 10 万",
		},
		{
			"large 687359 rounds to 68.7 万",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-7","timestamp":"2026-12-08T01:06:00Z","compactMetadata":{"trigger":"manual","preTokens":687359}}`,
			"cb-7", "已手动压缩上下文 · 压缩前 68.7 万",
		},
		{
			"rounds across 1亿 boundary",
			`{"type":"system","subtype":"compact_boundary","uuid":"cb-8","timestamp":"2026-12-08T01:07:00Z","compactMetadata":{"trigger":"auto","preTokens":99999999}}`,
			"cb-8", "已自动压缩上下文 · 压缩前 1 亿",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := ChatRecord("claude", parse(tc.raw))
			if len(items) != 1 {
				t.Fatalf("got %+v, want 1 event", items)
			}
			it := items[0]
			if it.ID != tc.wantID || it.Type != "event" || it.Role != "system" || it.Name != "compact" || it.Text != tc.wantText || it.Failed || it.Cwd != "" {
				t.Fatalf("unexpected compact event: %+v", it)
			}
		})
	}

	// Claude system local_command stdout/stderr + ANSI + trailing tags
	sysOut := ChatRecord("claude", parse(`{"type":"system","subtype":"local_command","uuid":"lc-1","cwd":"/work","timestamp":"2026-12-08T01:03:00Z","content":"<local-command-stdout>\u001b[2mSet model to Opus\u001b[22m</local-command-stdout>\n<forked-skill-launch>ignored</forked-skill-launch>"}`))
	if len(sysOut) != 1 || sysOut[0].ID != "lc-1" || sysOut[0].Type != "event" || sysOut[0].Role != "system" || sysOut[0].Name != "command_output" || sysOut[0].Text != "Set model to Opus" || sysOut[0].Failed || sysOut[0].Cwd != "" {
		t.Fatalf("system local_command stdout: %+v", sysOut)
	}
	sysErr := ChatRecord("claude", parse(`{"type":"system","subtype":"local_command","uuid":"lc-2","timestamp":"2026-12-08T01:03:01Z","content":"<local-command-stderr>\u001b[31mUnknown model\u001b[0m</local-command-stderr>"}`))
	if len(sysErr) != 1 || sysErr[0].Name != "command_output" || sysErr[0].Text != "Unknown model" || !sysErr[0].Failed {
		t.Fatalf("system local_command stderr: %+v", sysErr)
	}
	if empty := ChatRecord("claude", parse(`{"type":"system","subtype":"local_command","uuid":"lc-3","content":"<local-command-stdout>  \u001b[2m \u001b[22m </local-command-stdout>"}`)); len(empty) != 0 {
		t.Fatalf("empty local_command output must drop: %+v", empty)
	}

	// Claude user local command string & array forms
	cmdOnly := ChatRecord("claude", parse(`{"type":"user","uuid":"u-cmd-1","cwd":"/work","timestamp":"2026-12-08T01:04:00Z","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`))
	if len(cmdOnly) != 1 || cmdOnly[0].Type != "event" || cmdOnly[0].Role != "system" || cmdOnly[0].Name != "command" || cmdOnly[0].Text != "/compact" || cmdOnly[0].Failed || cmdOnly[0].Cwd != "" {
		t.Fatalf("user command-name: %+v", cmdOnly)
	}
	cmdArgs := ChatRecord("claude", parse(`{"type":"user","uuid":"u-cmd-2","message":{"role":"user","content":"<command-message>compact</command-message>\n<command-name>/compact</command-name>\n<command-args>focus on auth</command-args>"}}`))
	if len(cmdArgs) != 1 || cmdArgs[0].Name != "command" || cmdArgs[0].Text != "/compact focus on auth" {
		t.Fatalf("user command-name + args: %+v", cmdArgs)
	}
	arrCmd := ChatRecord("claude", parse(`{"type":"user","uuid":"u-arr","message":{"role":"user","content":[{"type":"text","text":"<local-command-stdout>Done</local-command-stdout>"},{"type":"text","text":"<local-command-stderr>Bad arg</local-command-stderr>"},{"type":"text","text":"<local-command-caveat>drop me</local-command-caveat>"}]}}`))
	if len(arrCmd) != 2 || arrCmd[0].Name != "command_output" || arrCmd[0].Text != "Done" || arrCmd[0].Failed || arrCmd[1].Name != "command_output" || arrCmd[1].Text != "Bad arg" || !arrCmd[1].Failed {
		t.Fatalf("user array local command events: %+v", arrCmd)
	}

	// Harness tags and meta/sidechain/compactSummary records remain 100% dropped
	for _, raw := range []string{
		`{"type":"user","isMeta":true,"uuid":"m1","message":{"role":"user","content":"<local-command-caveat>caveat</local-command-caveat>"}}`,
		`{"type":"user","isMeta":true,"uuid":"m2","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`,
		`{"type":"system","isMeta":true,"subtype":"compact_boundary","uuid":"m3","compactMetadata":{"trigger":"manual"}}`,
		`{"type":"system","isSidechain":true,"subtype":"compact_boundary","uuid":"m4","compactMetadata":{"trigger":"auto"}}`,
		`{"type":"user","isCompactSummary":true,"uuid":"m5","message":{"role":"user","content":"<command-name>/compact</command-name>"}}`,
		`{"type":"user","uuid":"h1","message":{"role":"user","content":"<local-command-caveat>drop <command-name>/x</command-name></local-command-caveat>"}}`,
		`{"type":"user","uuid":"h2","message":{"role":"user","content":"<system-reminder>reminder <local-command-stdout>x</local-command-stdout></system-reminder>"}}`,
		`{"type":"user","uuid":"h3","message":{"role":"user","content":"<environment_context>cwd=/x</environment_context>"}}`,
		`{"type":"user","uuid":"h4","message":{"role":"user","content":"<fork-boilerplate>forked</fork-boilerplate>"}}`,
		`{"type":"user","uuid":"h5","message":{"role":"user","content":"# AGENTS.md\nrules"}}`,
		`{"type":"user","uuid":"h6","message":{"role":"user","content":"<local-command-stdout></local-command-stdout>"}}`,
	} {
		if got := ChatRecord("claude", parse(raw)); len(got) != 0 {
			t.Fatalf("must remain dropped for %s: got %+v", raw, got)
		}
	}

	// ChatClaudeLocalCommandWanted exact parity
	for text, want := range map[string]bool{
		"<command-name>/compact</command-name>":                  true,
		"<local-command-stdout>Compacted</local-command-stdout>": true,
		"<local-command-stderr>Failed</local-command-stderr>":    true,
		"<local-command-stdout>   </local-command-stdout>":       false,
		"<local-command-caveat>caveat</local-command-caveat>":    false,
		"<system-reminder>sys</system-reminder>":                 false,
		"ordinary prompt":                                        false,
		"# AGENTS.md\nrules":                                     false,
	} {
		if got := ChatClaudeLocalCommandWanted(text); got != want {
			t.Fatalf("ChatClaudeLocalCommandWanted(%q) = %v, want %v", text, got, want)
		}
	}

	// Codex compact records: ContextCompaction and context_compacted emit 1 event;
	// type=="compacted" emits 0 items and never leaks replacement_history.
	for _, tc := range []struct {
		name, raw, wantID string
	}{
		{
			"item_completed ContextCompaction",
			`{"type":"event_msg","timestamp":"2026-12-08T02:00:00Z","payload":{"type":"item_completed","item":{"type":"ContextCompaction","id":"cx-1"}}}`,
			"cx-1",
		},
		{
			"context_compacted",
			`{"type":"event_msg","timestamp":"2026-12-08T02:01:00Z","payload":{"type":"context_compacted","id":"cx-2"}}`,
			"cx-2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := ChatRecord("codex", parse(tc.raw))
			if len(items) != 1 {
				t.Fatalf("got %+v, want 1 event", items)
			}
			it := items[0]
			if it.ID != tc.wantID || it.Type != "event" || it.Role != "system" || it.Name != "compact" || it.Text != "已压缩上下文" || it.Failed || it.Cwd != "" {
				t.Fatalf("unexpected codex compact event: %+v", it)
			}
		})
	}
	t.Run("compacted with replacement_history emits zero items", func(t *testing.T) {
		raw := `{"type":"compacted","timestamp":"2026-12-08T02:02:00Z","payload":{"id":"cx-3","message":"summary","replacement_history":[{"text":"PRIVATE_HISTORY_MUST_NOT_DUMP"}]}}`
		if items := ChatRecord("codex", parse(raw)); len(items) != 0 {
			t.Fatalf("compacted must emit 0 items and never leak replacement_history: %+v", items)
		}
	})
}

func TestUserNoticeHelpersAndLongArgsPreserveValidJSON(t *testing.T) {
	// 1. IsUserNoticeToolName and UserNoticeMessage strict allowlist & validation.
	for name, want := range map[string]bool{
		"send_message_to_user_async":                      true,
		"functions.send_message_to_user_async":            true,
		"mcp__team__send_message_to_user_async":           false,
		"functions.mcp__team__send_message_to_user_async": false,
		"team.send_message_to_user_async":                 false,
		"send_message":                                    false,
		"":                                                false,
	} {
		if got := IsUserNoticeToolName(name); got != want {
			t.Fatalf("IsUserNoticeToolName(%q) = %v, want %v", name, got, want)
		}
	}
	if msg, ok := UserNoticeMessage("send_message_to_user_async", `{"message":"  hello\nworld  ","delivery":"async"}`); !ok || msg != "  hello\nworld  " {
		t.Fatalf("UserNoticeMessage valid = (%q, %v)", msg, ok)
	}
	for _, bad := range []string{
		"",
		"{",
		"[]",
		`["hello"]`,
		"null",
		`{"message":""}`,
		`{"message":" \n\t "}`,
		`{"message":7}`,
		`{"message":null}`,
		`{"message":true}`,
		`{"message":["hi"]}`,
		`{"Message":"wrong-case"}`,
		`{"message":"hi"} trailing`,
	} {
		if msg, ok := UserNoticeMessage("send_message_to_user_async", bad); ok || msg != "" {
			t.Fatalf("UserNoticeMessage(%q) = (%q, %v), want false", bad, msg, ok)
		}
	}

	// 2. >65,536-rune user-notice arguments preserve valid JSON <= 65,536 runes.
	for _, toolName := range []string{"send_message_to_user_async", "functions.send_message_to_user_async"} {
		t.Run(toolName, func(t *testing.T) {
			longMsg := strings.Repeat("通知内容<>&\"\n", 8000) // > 72,000 runes and heavy JSON escaping
			rawArgs, err := json.Marshal(map[string]any{"message": longMsg, "delivery": "async"})
			if err != nil {
				t.Fatal(err)
			}
			items := ChatRecord("codex", map[string]any{
				"type": "response_item", "timestamp": "2026-12-08T03:00:00Z",
				"payload": map[string]any{
					"type": "function_call", "id": "fc-long", "call_id": "call-long",
					"name": toolName, "arguments": string(rawArgs),
				},
			})
			if len(items) != 1 {
				t.Fatalf("items = %+v", items)
			}
			it := items[0]
			if !json.Valid([]byte(it.Text)) || utf8.RuneCountInString(it.Text) > 65536 {
				t.Fatalf("clipped notice JSON invalid or >65536 runes: valid=%v runes=%d", json.Valid([]byte(it.Text)), utf8.RuneCountInString(it.Text))
			}
			gotMsg, ok := UserNoticeMessage(it.Name, it.Text)
			if !ok || !strings.HasSuffix(gotMsg, "…") || !strings.HasPrefix(longMsg, strings.TrimSuffix(gotMsg, "…")) {
				t.Fatalf("clipped notice message mismatch: ok=%v len=%d", ok, len(gotMsg))
			}
		})
	}

	// 3. Credential straddling the 65,536-rune cut boundary is masked before slicing.
	secret := "sk-abcdefghijkLMNOPQRST0123456789"
	secretMsg := strings.Repeat("a", 65510) + " " + secret + " " + strings.Repeat("b", 500)
	secretArgs, _ := json.Marshal(map[string]any{"message": secretMsg})
	items := ChatRecord("codex", map[string]any{
		"type": "response_item",
		"payload": map[string]any{
			"type": "function_call", "id": "fc-sec", "call_id": "call-sec",
			"name": "send_message_to_user_async", "arguments": string(secretArgs),
		},
	})
	if len(items) != 1 || !json.Valid([]byte(items[0].Text)) || utf8.RuneCountInString(items[0].Text) > 65536 || strings.Contains(items[0].Text, "sk-") {
		t.Fatalf("credential straddling 65536-rune cut leaked or invalid JSON: valid=%v runes=%d containsSecret=%v", json.Valid([]byte(items[0].Text)), utf8.RuneCountInString(items[0].Text), strings.Contains(items[0].Text, "sk-"))
	}
}

func TestCodexCompactionOutputFilteredAcrossReadersAndNegativeControl(t *testing.T) {
	handoffHeader := "## Handoff Summary\n### Completed\n- Verified tests\n### Next Steps\n- Complete review\n"
	compactionBody := handoffHeader + "COMPACTION_SUMMARY_INTERNAL " + strings.Repeat("c", 7956-len(handoffHeader)-len("COMPACTION_SUMMARY_INTERNAL "))
	visibleHandoff := handoffHeader + "USER_REQUESTED_HANDOFF_VISIBLE"
	tinyPNG := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

	compactionReasoning := map[string]any{
		"type": "response_item", "timestamp": "2026-12-08T05:00:04.000Z",
		"metadata": map[string]any{"compaction_output": true},
		"payload": map[string]any{
			"type": "reasoning", "id": "cmp-r",
			"summary": []any{map[string]any{"type": "summary_text", "text": "COMPACTION_REASONING_INTERNAL"}},
		},
	}
	compactionSummary := map[string]any{
		"type": "response_item", "timestamp": "2026-12-08T05:00:04.005Z",
		"metadata": map[string]any{"compaction_output": true},
		"payload": map[string]any{
			"type": "message", "id": "cmp-m", "role": "assistant", "phase": "final_answer",
			"content": []any{
				map[string]any{"type": "output_text", "text": compactionBody},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + tinyPNG},
			},
		},
	}
	compactionStringContent := map[string]any{
		"type": "response_item", "timestamp": "2026-12-08T05:00:04.006Z",
		"metadata": map[string]any{"compaction_output": true},
		"payload": map[string]any{
			"type": "message", "id": "cmp-s", "role": "assistant", "content": compactionBody,
		},
	}
	negativeControl := map[string]any{
		"type": "response_item", "timestamp": "2026-12-08T05:00:11.000Z",
		"payload": map[string]any{
			"type": "message", "id": "neg-m", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": visibleHandoff}},
		},
	}
	negativeFalseFlag := map[string]any{
		"type": "response_item", "timestamp": "2026-12-08T05:00:12.000Z",
		"metadata": map[string]any{"compaction_output": false},
		"payload": map[string]any{
			"type": "message", "id": "neg-f", "role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": visibleHandoff}},
		},
	}

	// 1. ChatRecord & ExtractChatImage filter compaction_output, keep negative control.
	if got := ChatRecord("codex", compactionReasoning); len(got) != 0 {
		t.Fatalf("compaction_output reasoning leaked to ChatRecord: %+v", got)
	}
	if got := ChatRecord("codex", compactionSummary); len(got) != 0 {
		t.Fatalf("compaction_output summary leaked to ChatRecord: %+v", got)
	}
	if _, _, ok := ExtractChatImage("codex", compactionSummary, 0, "cmp-m", 0); ok {
		t.Fatal("ExtractChatImage exposed image inside compaction_output record")
	}
	if got := ChatRecord("codex", negativeControl); len(got) != 1 || !strings.Contains(got[0].Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
		t.Fatalf("negative control missing from ChatRecord: %+v", got)
	}
	if got := ChatRecord("codex", negativeFalseFlag); len(got) != 1 || !strings.Contains(got[0].Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
		t.Fatalf("compaction_output:false missing from ChatRecord: %+v", got)
	}

	// 2. SearchMessageOf & SearchMessageFromJSON filter compaction_output (both block and string forms), keep negative control.
	for _, rec := range []map[string]any{compactionReasoning, compactionSummary, compactionStringContent} {
		if msg, ok := SearchMessageOf("codex", rec); ok {
			t.Fatalf("SearchMessageOf leaked compaction_output: %+v", msg)
		}
		raw, _ := json.Marshal(rec)
		if msg, ok := SearchMessageFromJSON("codex", raw); ok {
			t.Fatalf("SearchMessageFromJSON leaked compaction_output: %+v", msg)
		}
	}
	for _, rec := range []map[string]any{negativeControl, negativeFalseFlag} {
		if msg, ok := SearchMessageOf("codex", rec); !ok || !strings.Contains(msg.Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
			t.Fatalf("SearchMessageOf dropped negative control: %+v %v", msg, ok)
		}
		raw, _ := json.Marshal(rec)
		if msg, ok := SearchMessageFromJSON("codex", raw); !ok || !strings.Contains(msg.Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
			t.Fatalf("SearchMessageFromJSON dropped negative control: %+v %v", msg, ok)
		}
	}

	// 3. SessionRecord filters compaction_output, keeps negative control.
	if entries, steps := SessionRecord("codex", compactionSummary); len(entries) != 0 || len(steps) != 0 {
		t.Fatalf("SessionRecord leaked compaction_output: entries=%+v steps=%+v", entries, steps)
	}
	if entries, _ := SessionRecord("codex", negativeControl); len(entries) != 1 || !strings.Contains(entries[0].Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
		t.Fatalf("SessionRecord dropped negative control: %+v", entries)
	}

	// 4. codexCollector.parse (typed wire fast path) and direct apply both keep a.Note(at) liveness
	// while skipping compaction_output entries and preserving active status.
	dir := t.TempDir()
	sid := "019a0000-0000-4000-8000-000000000808"
	path := filepath.Join(dir, "rollout-"+sid+".jsonl")
	records := []map[string]any{
		{"type": "session_meta", "timestamp": "2026-12-08T05:00:00.000Z", "payload": map[string]any{"id": sid, "cwd": "/work/demo"}},
		{"type": "response_item", "timestamp": "2026-12-08T05:00:01.000Z", "payload": map[string]any{"type": "message", "id": "u1", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Refactor module"}}}},
		{"type": "response_item", "timestamp": "2026-12-08T05:00:02.000Z", "payload": map[string]any{"type": "message", "id": "a1", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Running checks."}}}},
		compactionReasoning,
		compactionSummary,
		{"type": "compacted", "timestamp": "2026-12-08T05:00:04.016Z", "payload": map[string]any{"id": "cmp-c", "replacement_history": []any{map[string]any{"text": "COMPACTION_HISTORY"}}}},
		{"type": "event_msg", "timestamp": "2026-12-08T05:00:04.022Z", "payload": map[string]any{"type": "item_completed", "item": map[string]any{"type": "ContextCompaction", "id": "cmp-ev"}}},
	}
	var sb strings.Builder
	for _, r := range records {
		b, _ := json.Marshal(r)
		sb.Write(b)
		sb.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(sb.String()), 0600); err != nil {
		t.Fatal(err)
	}

	// 4a. Typed fast path via parse().
	cWire := newCodexCollector(model.Agent{ID: sid, Source: path})
	if err := cWire.parse(path, sid); err != nil {
		t.Fatal(err)
	}
	aWire := cWire.agents[sid]
	if aWire.Status != model.Active {
		t.Fatalf("wire collector status = %v, want Active (compaction_output final_answer must not mark Done)", aWire.Status)
	}
	if aWire.Usage.Compactions != 1 {
		t.Fatalf("wire collector compactions = %d, want 1", aWire.Usage.Compactions)
	}
	for _, e := range aWire.Entries {
		if strings.Contains(e.Text, "COMPACTION_SUMMARY_INTERNAL") {
			t.Fatalf("wire collector leaked compaction summary: %+v", e)
		}
	}
	// Verify liveness timestamp updated by compaction_output even without subsequent events.
	cLiveness := newCodexCollector(model.Agent{ID: sid})
	fLiveness := &codexFile{seen: map[string]bool{}}
	rawSummary, _ := json.Marshal(compactionSummary)
	if err := cLiveness.codexApplyWire(fLiveness, sid, rawSummary); err != nil {
		t.Fatal(err)
	}
	wantAt, _ := time.Parse(time.RFC3339Nano, "2026-12-08T05:00:04.005Z")
	if !cLiveness.agents[sid].Seen.Equal(wantAt) || len(cLiveness.agents[sid].Entries) != 0 {
		t.Fatalf("codexApplyWire liveness/entries = (%v, %+v), want (%v, empty)", cLiveness.agents[sid].Seen, cLiveness.agents[sid].Entries, wantAt)
	}

	// 4b. Direct map-based apply() fallback path.
	cMap := newCodexCollector(model.Agent{ID: sid})
	fMap := &codexFile{seen: map[string]bool{}}
	cMap.apply(fMap, sid, compactionSummary)
	if !cMap.agents[sid].Seen.Equal(wantAt) || len(cMap.agents[sid].Entries) != 0 {
		t.Fatalf("apply liveness/entries = (%v, %+v), want (%v, empty)", cMap.agents[sid].Seen, cMap.agents[sid].Entries, wantAt)
	}
	cMap.apply(fMap, sid, negativeControl)
	if len(cMap.agents[sid].Entries) != 1 || !strings.Contains(cMap.agents[sid].Entries[0].Text, "USER_REQUESTED_HANDOFF_VISIBLE") {
		t.Fatalf("apply dropped negative control: %+v", cMap.agents[sid].Entries)
	}
}

func TestLiveChatPatchTruncation(t *testing.T) {
	prefix := "*** Begin Patch\n*** Add File: a\n+"
	suffix := "\n*** End Patch"
	for _, over := range []int{0, 1} {
		patch := prefix + strings.Repeat("文", chatFieldRunes-len(prefix)-len(suffix)+over) + suffix
		record := map[string]any{
			"type":    "response_item",
			"payload": map[string]any{"type": "custom_tool_call", "name": "apply_patch", "call_id": "p", "input": patch},
		}
		got := ChatRecord("codex", record)
		if len(got) != 1 || got[0].Diff == "" || got[0].Diff != got[0].Text || utf8.RuneCountInString(got[0].Diff) != chatFieldRunes {
			t.Fatalf("wrong patch or projection at limit + %d", over)
		}
		if got[0].Truncated != (over > 0) || over > 0 && strings.Join(got[0].TruncatedFields, ",") != "text,diff" {
			t.Fatalf("clipping at limit + %d = %v %v", over, got[0].Truncated, got[0].TruncatedFields)
		}
	}
}
