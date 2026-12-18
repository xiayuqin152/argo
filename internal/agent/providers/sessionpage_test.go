package providers

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"loom/internal/agent/model"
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
	if len(steps) != 1 || len(results) != 1 || results[0].Text != steps[0].Text || !results[0].Failed || cmds[0] != "go test ./..." {
		t.Fatalf("claude: steps %+v results %+v commands %v", steps, results, cmds)
	}
	long := "./deploy.sh " + strings.Repeat("x ", 70) + "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	_, steps, _, cmds = NewSessionReader("claude").Record(decode(strings.Replace(call, "go test ./...", long, 1)))
	if len(steps) != 1 || strings.Contains(steps[0].Text, "ghp_") || cmds[0] != long { // BG450-01: one key for the masked step
		t.Fatalf("claude long: steps %+v commands %v", steps, cmds)
	}
	if _, _, again, _ := NewSessionReader("claude").Record(decode(result)); len(again) != 0 {
		t.Fatalf("a fresh reader ended an unknown call: %+v", again)
	}
	c := NewSessionReader("codex")
	_, steps, _, cmds = c.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:00Z","payload":{"type":"function_call","name":"exec_command","call_id":"k","arguments":"{\"cmd\":\"rg 429 logs\"}"}}`))
	_, _, results, _ = c.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:01Z","payload":{"type":"function_call_output","call_id":"k","output":"x"}}`))
	if len(steps) != 1 || len(results) != 0 || cmds[0] != "rg 429 logs" {
		t.Fatalf("codex: steps %+v results %+v commands %v", steps, results, cmds)
	}
	// CommandExecution finishes shell function_call steps, and custom_tool_call_output finishes commandless scripts.
	c2 := NewSessionReader("codex")
	c2.Record(decode(`{"type":"event_msg","timestamp":"2026-11-06T10:00:00Z","payload":{"type":"task_started","turn_id":"turn-1"}}`))
	_, steps, _, cmds = c2.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:01Z","payload":{"type":"function_call","name":"exec_command","call_id":"k1","arguments":"{\"cmd\":\"go test ./x\"}"}}`))
	_, _, results, _ = c2.Record(decode(`{"type":"event_msg","timestamp":"2026-11-06T10:00:02Z","payload":{"type":"item_completed","turn_id":"turn-1","item":{"type":"CommandExecution","id":"k1","command":["/bin/bash","-lc","go test ./x"],"status":"failed","exit_code":1}}}`))
	if len(steps) != 1 || len(results) != 1 || results[0].Call != steps[0].Call || !results[0].Failed || cmds[0] != "go test ./x" {
		t.Fatalf("codex CommandExecution: steps=%+v results=%+v cmds=%v", steps, results, cmds)
	}
	_, steps, _, _ = c2.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:03Z","payload":{"type":"custom_tool_call","name":"exec","call_id":"k2","input":"text('hello')"}}`))
	_, _, results, _ = c2.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:04Z","payload":{"type":"custom_tool_call_output","call_id":"k2","output":"Script completed\nOutput:\nhello"}}`))
	if len(steps) != 1 || len(results) != 1 || results[0].Call != steps[0].Call || results[0].Failed {
		t.Fatalf("codex custom_tool_call_output: steps=%+v results=%+v", steps, results)
	}
}

func TestExportRecordWanted(t *testing.T) {
	for _, tc := range []struct {
		name, engine, prefix string
		sessionWant          bool
		exportWant           bool
	}{
		// Codex records newly accepted for export while still skipped by ReadPage.
		{"codex turn_context", "codex", `{"type":"turn_context","payload":{"turn_id":"t1","model":"gpt-5"}}`, false, true},
		{"codex response_item custom_tool_call_output", "codex", `{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"k","output":"Script completed"}}`, false, true},
		{"codex event_msg task_started", "codex", `{"type":"event_msg","payload":{"type":"task_started","turn_id":"t1"}}`, false, true},
		{"codex event_msg turn_aborted", "codex", `{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"t1"}}`, false, true},
		{"codex event_msg CommandExecution", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"c","exit_code":1}}}`, false, true},
		// Records accepted by both SessionRecordWanted and ExportRecordWanted.
		{"codex response_item function_call", "codex", `{"type":"response_item","payload":{"type":"function_call","name":"exec_command"}}`, true, true},
		{"codex response_item custom_tool_call", "codex", `{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec"}}`, true, true},
		{"codex event_msg task_complete", "codex", `{"type":"event_msg","payload":{"type":"task_complete"}}`, true, true},
		{"codex event_msg AgentMessage", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a"}}}`, true, true},
		{"claude user", "claude", `{"parentUuid":null,"type":"user","message":{"role":"user","content":"hi"}}`, true, true},
		{"claude system api_error", "claude", `{"type":"system","subtype":"api_error"}`, true, true},
		// Records still rejected by both.
		{"codex session_meta", "codex", `{"type":"session_meta","payload":{"id":"s"}}`, false, false},
		{"codex response_item reasoning", "codex", `{"type":"response_item","payload":{"type":"reasoning","summary":[]}}`, false, false},
		{"codex event_msg token_count", "codex", `{"type":"event_msg","payload":{"type":"token_count","info":{}}}`, false, false},
		{"codex event_msg FileChange", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"f"}}}`, false, false},
		{"codex event_msg SubAgentActivity", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"SubAgentActivity"}}}`, false, false},
		{"claude progress", "claude", `{"type":"progress","data":{"type":"hook_progress"}}`, false, false},
		{"unknown engine", "other", `{"type":"user"}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SessionRecordWanted(tc.engine, []byte(tc.prefix)); got != tc.sessionWant {
				t.Fatalf("SessionRecordWanted(%q, %s) = %v, want %v", tc.engine, tc.prefix, got, tc.sessionWant)
			}
			if got := ExportRecordWanted(tc.engine, []byte(tc.prefix)); got != tc.exportWant {
				t.Fatalf("ExportRecordWanted(%q, %s) = %v, want %v", tc.engine, tc.prefix, got, tc.exportWant)
			}
		})
	}
}

func TestSessionRecordWanted(t *testing.T) {
	for _, tc := range []struct {
		name, engine, prefix string
		want                 bool
	}{
		// Claude accepted
		{"claude user", "claude", `{"parentUuid":null,"type":"user","message":{"role":"user","content":"hi"}}`, true},
		{"claude assistant", "claude", `{"type":"assistant","message":{"content":[]}}`, true},
		{"claude message before type", "claude", `{"parentUuid":"a","message":{"role":"assistant","content":[]},"type":"assistant"}`, true},
		{"claude origin before type", "claude", `{"parentUuid":null,"origin":{"kind":"peer"},"type":"user"}`, true},
		{"claude array before type", "claude", `{"items":[1],"type":"progress"}`, true},
		{"claude escaped type", "claude", `{"type":"foo\"bar"}`, true},
		{"claude truncated", "claude", `{"type":"system","uuid":"x`, true},
		{"claude system api_error type first", "claude", `{"parentUuid":null,"type":"system","subtype":"api_error","retryAttempt":3,"maxRetries":3}`, true},
		{"claude system api_error subtype first", "claude", `{"parentUuid":null,"subtype":"api_error","type":"system","retryAttempt":3,"maxRetries":3}`, true},
		{"claude system error obj before subtype", "claude", `{"type":"system","error":{"message":"rate limit"},"subtype":"api_error"}`, true},
		{"claude system escaped subtype", "claude", `{"type":"system","subtype":"api\"error"}`, true},
		{"claude queued attachment type first", "claude", `{"type":"attachment","attachment":{"type":"queued_command","prompt":"hi"}}`, true},
		{"claude queued attachment native order", "claude", `{"parentUuid":"p1","isSidechain":false,"attachment":{"type":"queued_command","prompt":"hi"},"type":"attachment"}`, true},
		{"claude attachment ambiguous nested", "claude", `{"parentUuid":"p1","attachment":{"origin":{"kind":"peer"},"type":"queued_command"},"type":"attachment"}`, true},
		// Claude rejected
		{"claude system turn_duration", "claude", `{"parentUuid":null,"type":"system","subtype":"turn_duration","durationMs":12}`, false},
		{"claude system turn_duration reversed", "claude", `{"parentUuid":null,"subtype":"turn_duration","type":"system","durationMs":12}`, false},
		{"claude system compact_boundary", "claude", `{"type":"system","subtype":"compact_boundary","compactMetadata":{"trigger":"auto"}}`, false},
		{"claude system without subtype complete", "claude", `{"type":"system","uuid":"s1"}`, false},
		{"claude api_error subtype on progress", "claude", `{"subtype":"api_error","type":"progress"}`, false},
		{"claude queue-operation", "claude", `{"type":"queue-operation","operation":"enqueue","content":"x"}`, false},
		{"claude custom-title", "claude", `{"type":"custom-title","customTitle":"t"}`, false},
		{"claude ai-title", "claude", `{"type":"ai-title","aiTitle":"t"}`, false},
		{"claude summary", "claude", `{"type":"summary","summary":"s"}`, false},
		{"claude progress", "claude", `{"type":"progress","data":{"type":"hook_progress"}}`, false},
		{"claude attachment instructions", "claude", `{"type":"attachment","attachment":{"type":"instructions","files":[]}}`, false},
		{"claude attachment hook error native order", "claude", `{"parentUuid":"p1","isSidechain":false,"attachment":{"type":"hook_non_blocking_error","hook":"x"},"type":"attachment"}`, false},
		{"claude attachment nested_memory native order", "claude", `{"parentUuid":"p1","attachment":{"type":"nested_memory","content":{}},"type":"attachment"}`, false},
		{"claude empty object", "claude", `{}`, false},

		// Codex accepted (must keep export.go requirements)
		{"codex empty top type", "codex", `{"payload":{"type":"message"},"type":"response_item"}`, true},
		{"codex truncated", "codex", `{"timestamp":"t","type":"eve`, true},
		{"codex response_item truncated payload", "codex", `{"type":"response_item","payload":{"id":"1"`, true},
		{"codex response_item function_call", "codex", `{"type":"response_item","payload":{"type":"function_call","name":"exec_command"}}`, true},
		{"codex response_item function_call_output", "codex", `{"type":"response_item","payload":{"type":"function_call_output","call_id":"k","output":"x"}}`, true},
		{"codex response_item message", "codex", `{"type":"response_item","payload":{"type":"message","role":"user","content":[]}}`, true},
		{"codex response_item agent_message", "codex", `{"type":"response_item","payload":{"type":"agent_message","role":"assistant","content":[]}}`, true},
		{"codex response_item custom_tool_call", "codex", `{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec"}}`, true},
		{"codex event_msg truncated payload", "codex", `{"type":"event_msg","payload":{"id":"1"`, true},
		{"codex event_msg task_complete", "codex", `{"type":"event_msg","payload":{"type":"task_complete"}}`, true},
		{"codex event_msg item_completed truncated", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"1"`, true},
		{"codex event_msg AgentMessage", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"a"}}}`, true},
		// Codex rejected
		{"codex session_meta", "codex", `{"type":"session_meta","payload":{"id":"s"}}`, false},
		{"codex turn_context", "codex", `{"type":"turn_context","payload":{"model":"gpt-5"}}`, false},
		{"codex response_item reasoning", "codex", `{"type":"response_item","payload":{"type":"reasoning","summary":[]}}`, false},
		{"codex response_item custom_tool_call_output", "codex", `{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"k","output":"x"}}`, false},
		{"codex event_msg token_count", "codex", `{"type":"event_msg","payload":{"type":"token_count","info":{}}}`, false},
		{"codex event_msg task_started", "codex", `{"type":"event_msg","payload":{"type":"task_started"}}`, false},
		{"codex event_msg turn_aborted", "codex", `{"type":"event_msg","payload":{"type":"turn_aborted"}}`, false},
		{"codex event_msg CommandExecution", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"c"}}}`, false},
		{"codex event_msg FileChange", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"FileChange","id":"f"}}}`, false},
		{"codex event_msg SubAgentActivity", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"type":"SubAgentActivity"}}}`, false},

		// Unknown engine
		{"unknown engine", "other", `{"type":"user"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SessionRecordWanted(tc.engine, []byte(tc.prefix)); got != tc.want {
				t.Fatalf("SessionRecordWanted(%q, %s) = %v, want %v", tc.engine, tc.prefix, got, tc.want)
			}
		})
	}

	// Verify claudeRecordPrefix is zero-alloc across common paths.
	for _, sample := range [][]byte{
		[]byte(`{"parentUuid":null,"type":"user","message":{"role":"user","content":"hi"}}`),
		[]byte(`{"parentUuid":null,"type":"system","subtype":"api_error","retryAttempt":3}`),
		[]byte(`{"parentUuid":null,"type":"system","subtype":"turn_duration","durationMs":12}`),
		[]byte(`{"parentUuid":"p1","attachment":{"type":"queued_command","prompt":"hi"},"type":"attachment"}`),
		[]byte(`{"parentUuid":"p1","attachment":{"type":"hook_non_blocking_error","hook":"x"},"type":"attachment"}`),
		[]byte(`{"type":"progress","data":{"type":"hook_progress"}}`),
	} {
		allocs := testing.AllocsPerRun(100, func() {
			_ = claudeRecordPrefix(sample, true)
			_ = claudeRecordPrefix(sample, false)
		})
		if allocs != 0 {
			t.Fatalf("claudeRecordPrefix(%s) allocated %v times, want 0", sample, allocs)
		}
	}
}

func TestSessionRecordPoolIsolation(t *testing.T) {
	decode := func(s string) map[string]any {
		var o map[string]any
		if err := json.Unmarshal([]byte(s), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}

	claudeUser := `{"type":"user","uuid":"same-user-id","timestamp":"2026-11-06T10:00:00Z","message":{"role":"user","content":"hello pooled claude"}}`
	claudeCall := `{"type":"assistant","uuid":"a1","timestamp":"2026-11-06T10:00:01Z","message":{"content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"go test ./..."}}]}}`
	claudeResult := `{"type":"user","uuid":"r1","timestamp":"2026-11-06T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-1","is_error":true,"content":"FAIL"}]}}`
	codexMsg := `{"type":"response_item","timestamp":"2026-11-06T10:00:00Z","payload":{"type":"message","id":"same-codex-id","role":"assistant","content":[{"type":"output_text","text":"hello pooled codex"}]}}`
	codexSpawn := `{"type":"response_item","timestamp":"2026-11-06T10:00:01Z","payload":{"type":"function_call","name":"spawn_agent","call_id":"sp-1","arguments":"{\"task_name\":\"worker\",\"message\":\"check logs\"}"}}`
	codexExec := `{"type":"response_item","timestamp":"2026-11-06T10:00:02Z","payload":{"type":"function_call","name":"exec_command","call_id":"ex-1","arguments":"{\"cmd\":\"rg error\"}"}}`
	codexOut := `{"type":"response_item","timestamp":"2026-11-06T10:00:03Z","payload":{"type":"function_call_output","call_id":"sp-1","output":"{\"error\":\"boom\"}"}}`

	// Sequential reuse with identical native IDs must never suppress entries via leaked seenCommands / cfile.seen.
	for i := 0; i < 8; i++ {
		e, s := SessionRecord("claude", decode(claudeUser))
		if len(e) != 1 || e[0].Text != "hello pooled claude" || len(s) != 0 {
			t.Fatalf("iter %d claude user: entries=%+v steps=%+v", i, e, s)
		}
		_, steps := SessionRecord("claude", decode(claudeCall))
		if len(steps) != 1 {
			t.Fatalf("iter %d claude call: steps=%+v", i, steps)
		}
		e, s = SessionRecord("claude", decode(claudeResult))
		if len(e) != 0 || len(s) != 0 {
			t.Fatalf("iter %d claude result leaked: entries=%+v steps=%+v", i, e, s)
		}
		e, s = SessionRecord("codex", decode(codexMsg))
		if len(e) != 1 || e[0].Text != "hello pooled codex" || len(s) != 0 {
			t.Fatalf("iter %d codex msg: entries=%+v steps=%+v", i, e, s)
		}
		e, s = SessionRecord("codex", decode(codexSpawn))
		if len(e) != 1 || len(s) != 1 {
			t.Fatalf("iter %d codex spawn: entries=%+v steps=%+v", i, e, s)
		}
		_, s = SessionRecord("codex", decode(codexExec))
		if len(s) != 1 {
			t.Fatalf("iter %d codex exec: steps=%+v", i, s)
		}
		e, s = SessionRecord("codex", decode(codexOut))
		if len(e) != 0 || len(s) != 0 {
			t.Fatalf("iter %d codex output: entries=%+v steps=%+v", i, e, s)
		}
	}

	// Concurrent -race stress across both pools.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				if e, _ := SessionRecord("claude", decode(claudeUser)); len(e) != 1 || e[0].Text != "hello pooled claude" {
					t.Errorf("concurrent claude user lost: %+v", e)
					return
				}
				if _, s := SessionRecord("claude", decode(claudeCall)); len(s) != 1 {
					t.Errorf("concurrent claude call lost: %+v", s)
					return
				}
				if e, _ := SessionRecord("codex", decode(codexMsg)); len(e) != 1 || e[0].Text != "hello pooled codex" {
					t.Errorf("concurrent codex msg lost: %+v", e)
					return
				}
				if _, s := SessionRecord("codex", decode(codexExec)); len(s) != 1 {
					t.Errorf("concurrent codex exec lost: %+v", s)
					return
				}
			}
		}()
	}
	wg.Wait()

	// Explicit reset() audit: populate every map, slice, and scalar on both engines and assert clean reset.
	cr := NewSessionReader("claude")
	cf := cr.claude
	cf.inRelay = true
	cf.owners.current = relayBranch
	cf.queuedAliases.put("delivery", relayBranch)
	cf.calls = append(cf.calls, &claudeInvocation{})
	cf.returned.put("k", claudeCallRef{})
	cf.parents.put("k", claudeRecordRef{})
	cf.resultOwner = detached
	cf.delegations = 1
	cf.launches = append(cf.launches, externalLaunch{})
	cf.backgroundChanges["k"] = time.Now()
	cf.claudeTitles = claudeTitles{customTitle: "c", aiTitle: "a", summaryTitle: "s"}
	cf.created = time.Now()
	cf.plan.steps = append(cf.plan.steps, planStep{})
	cf.replied = true
	cf.rules = append(cf.rules, model.RuleFile{Path: "CLAUDE.md"})
	cf.hookSince = time.Now()
	cf.hookFailures = map[string]*claudeHookFailures{"k": {count: 1}}
	cf.replyID = "rep"
	cf.workflowRuns = map[string]claudeWorkflowCall{"k": {}}
	cf.workflowTasks["k"] = "r"
	cf.workflowStates["k"] = claudeWorkflowState{}
	cf.asyncAgents["k"] = true
	cf.launchedBackground["k"] = true
	cf.seenCommands = map[string]bool{"u1": true}
	cr.links["child"] = "title"

	cr.reset()
	if cf.inRelay || cf.owners.current != nil || len(cf.queuedAliases.m) != 0 {
		t.Fatal("claude reset retained a prompt owner")
	}
	if len(cf.launches)+len(cf.calls)+len(cf.returned.m)+len(cf.returned.order)+len(cf.parents.m)+len(cf.parents.order)+
		len(cf.backgroundChanges)+len(cf.plan.steps)+len(cf.rules)+
		len(cf.hookFailures)+len(cf.workflowRuns)+len(cf.workflowTasks)+len(cf.workflowStates)+
		len(cf.asyncAgents)+len(cf.launchedBackground)+len(cf.seenCommands)+len(cr.links) != 0 {
		t.Fatal("claude reset left non-empty map or slice")
	}
	if cf.delegations != 0 || cf.resultOwner != nil || cf.claudeTitles != (claudeTitles{}) || !cf.created.IsZero() || cf.replied || !cf.hookSince.IsZero() || cf.replyID != "" {
		t.Fatalf("claude reset left scalar state: %+v", cf)
	}

	xr := NewSessionReader("codex")
	xc := xr.codex
	xc.agents["child"] = &model.Agent{ID: "child", Task: "t"}
	xc.order = append(xc.order, "child")
	xc.tasks["t1"] = &model.Task{ID: "t1"}
	xc.taskOrder = append(xc.taskOrder, "t1")
	xc.delegations["c1"] = []string{"t1"}
	xc.aliases["a"] = "child"
	xc.assignments["child"] = []string{"t1"}
	xc.turns["child"] = []codexTurn{{ID: "turn1"}}
	xc.links["t1"] = &codexAssignment{Name: "w"}
	xc.completions = append(xc.completions, codexCompletion{Child: "child"})
	xc.rootAfter = time.Now()
	xc.files["f"] = &codexFile{}
	xc.answered["child"] = true
	xc.launches = append(xc.launches, externalLaunch{})
	xc.cells.put("cell1", "run")
	xr.cfile.seen["m1"] = true
	xr.cfile.startOrdinal = 4
	xr.cfile.metadataSeen = true
	xr.cfile.turn = "t1"
	xr.cfile.turnEvents = true
	xr.cfile.created = time.Now()
	xr.cfile.rules = &model.CodexRules{}
	xr.cfile.spend = codexSpend{requests: 3, misses: 1}
	xr.cfile.pending = append(xr.cfile.pending, &codexCall{})

	xr.reset()
	if len(xc.agents) != 1 || xc.agents[sessionReaderID] == nil || len(xc.order) != 1 || xc.order[0] != sessionReaderID {
		t.Fatalf("codex reset agents/order: agents=%v order=%v", xc.agents, xc.order)
	}
	if len(xc.tasks)+len(xc.taskOrder)+len(xc.delegations)+len(xc.aliases)+len(xc.assignments)+len(xc.turns)+
		len(xc.links)+len(xc.completions)+len(xc.files)+len(xc.answered)+
		len(xc.launches)+len(xc.cells.m)+len(xc.cells.order)+len(xr.cfile.seen) != 0 {
		t.Fatal("codex reset left non-empty map or slice")
	}
	if !xc.rootAfter.IsZero() || xc.rootID != sessionReaderID || xr.cfile.startOrdinal != 0 || xr.cfile.metadataSeen ||
		xr.cfile.turn != "" || xr.cfile.turnEvents || !xr.cfile.created.IsZero() || xr.cfile.rules != nil ||
		xr.cfile.spend != (codexSpend{}) || len(xr.cfile.pending) != 0 {
		t.Fatalf("codex reset left scalar state: collector=%+v file=%+v", xc, xr.cfile)
	}
}

func TestSessionReaderCommandsLazyAndReuse(t *testing.T) {
	decode := func(s string) map[string]any {
		var o map[string]any
		if err := json.Unmarshal([]byte(s), &o); err != nil {
			t.Fatal(err)
		}
		return o
	}

	// Non-shell records return nil commands map.
	cr := NewSessionReader("claude")
	_, steps, _, cmds := cr.Record(decode(`{"type":"assistant","uuid":"a1","timestamp":"2026-11-06T10:00:00Z","message":{"content":[{"type":"tool_use","id":"r1","name":"Read","input":{"file_path":"/repo/x.go"}}]}}`))
	if len(steps) != 1 || cmds != nil {
		t.Fatalf("claude Read: steps=%+v cmds=%#v, want nil cmds", steps, cmds)
	}
	_, _, _, cmds = cr.Record(decode(`{"type":"user","uuid":"u1","timestamp":"2026-11-06T10:00:01Z","message":{"role":"user","content":"plain text"}}`))
	if cmds != nil {
		t.Fatalf("claude user message: cmds=%#v, want nil", cmds)
	}
	// Multiple Bash tool_use blocks in one record (including empty id) both resolve accurately.
	_, steps, _, cmds = cr.Record(decode(`{"type":"assistant","uuid":"a2","timestamp":"2026-11-06T10:00:02Z","message":{"content":[{"type":"tool_use","id":"b1","name":"Bash","input":{"command":"go test ./x -run A"}},{"type":"tool_use","name":"Bash","input":{"command":"go test ./x -run B"}}]}}`))
	if len(steps) != 2 || steps[0].Text != steps[1].Text || cmds[0] != "go test ./x -run A" || cmds[1] != "go test ./x -run B" {
		t.Fatalf("claude multi-bash: steps=%+v cmds=%v", steps, cmds)
	}

	xr := NewSessionReader("codex")
	_, steps, _, cmds = xr.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:00Z","payload":{"type":"function_call","name":"apply_patch","call_id":"p1","arguments":"{\"patch\":\"diff\"}"}}`))
	if len(steps) != 1 || cmds != nil {
		t.Fatalf("codex apply_patch: steps=%+v cmds=%#v, want nil cmds", steps, cmds)
	}
	_, steps, _, cmds = xr.Record(decode(`{"type":"response_item","timestamp":"2026-11-06T10:00:01Z","payload":{"type":"function_call","name":"tools.shell","call_id":"s1","arguments":"{\"command\":[\"go\",\"test\",\"./...\"]}"}}`))
	if len(steps) != 1 || cmds[0] != "go test ./..." {
		t.Fatalf("codex namespaced shell: steps=%+v cmds=%v", steps, cmds)
	}
}

func TestSearchRecordRoleFlagsAndAllocs(t *testing.T) {
	for _, tc := range []struct {
		name, engine, record, want string
	}{
		{"claude isSidechain user", "claude", `{"isSidechain":true,"type":"user","message":{"content":"hi"}}`, ""},
		{"claude isSidechain assistant", "claude", `{"type":"assistant","isSidechain":true,"message":{"content":"hi"}}`, ""},
		{"claude isSidechain attachment", "claude", `{"isSidechain":true,"type":"attachment","attachment":{"type":"queued_command"}}`, ""},
		{"claude isCompactSummary user before type", "claude", `{"isCompactSummary":true,"type":"user","message":{"content":"hi"}}`, ""},
		{"claude isCompactSummary user after type", "claude", `{"type":"user","isCompactSummary":true,"message":{"content":"hi"}}`, ""},
		{"claude isCompactSummary attachment", "claude", `{"isCompactSummary":true,"type":"attachment","attachment":{"type":"queued_command"}}`, ""},
		{"claude isCompactSummary assistant allowed", "claude", `{"isCompactSummary":true,"type":"assistant","message":{"content":"hi"}}`, "assistant"},
		{"claude isApiErrorMessage assistant before type", "claude", `{"isApiErrorMessage":true,"type":"assistant","message":{"content":"hi"}}`, ""},
		{"claude isApiErrorMessage assistant after type", "claude", `{"type":"assistant","isApiErrorMessage":true,"message":{"content":"hi"}}`, ""},
		{"claude isApiErrorMessage user allowed", "claude", `{"isApiErrorMessage":true,"type":"user","message":{"content":"hi"}}`, "user"},
		{"claude isMeta never rejected", "claude", `{"isMeta":true,"type":"user","origin":{"kind":"peer"},"message":{"content":"hi"}}`, "user"},
		{"claude attachment queued_command", "claude", `{"type":"attachment","attachment":{"type":"queued_command","prompt":"hi"}}`, "user"},
		{"claude attachment instructions", "claude", `{"type":"attachment","attachment":{"type":"instructions"}}`, ""},
		{"claude attachment before type stays unknown", "claude", `{"attachment":{"type":"instructions"},"type":"attachment"}`, "?"},
		{"claude attachment nested before type", "claude", `{"type":"attachment","attachment":{"origin":{"kind":"peer"},"type":"queued_command"}}`, "?"},
		{"codex response_item agent_message assistant", "codex", `{"type":"response_item","payload":{"type":"agent_message","role":"assistant","content":[]}}`, "assistant"},
		{"codex truncated event_msg item", "codex", `{"type":"event_msg","payload":{"type":"item_completed","item":{"id":"1"`, "?"},
		{"unknown engine", "other", `{"type":"user"}`, "?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SearchRecordRole(tc.engine, []byte(tc.record)); got != tc.want {
				t.Fatalf("SearchRecordRole(%q, %s) = %q, want %q", tc.engine, tc.record, got, tc.want)
			}
		})
	}

	samples := []struct {
		engine string
		prefix []byte
	}{
		{"claude", []byte(`{"parentUuid":null,"isSidechain":false,"promptId":"p","type":"user","message":{"role":"user","content":"hi"}}`)},
		{"claude", []byte(`{"type":"assistant","uuid":"a1","message":{"content":[{"type":"text","text":"ok"}]}}`)},
		{"claude", []byte(`{"type":"attachment","attachment":{"type":"queued_command","prompt":"hi"}}`)},
		{"claude", []byte(`{"type":"attachment","attachment":{"type":"instructions"}}`)},
		{"claude", []byte(`{"isSidechain":true,"type":"user","message":{"content":"hi"}}`)},
		{"claude", []byte(`{"type":"system","subtype":"turn_duration"}`)},
		{"codex", []byte(`{"timestamp":"t","type":"response_item","payload":{"type":"message","id":"m","role":"assistant","content":[]}}`)},
		{"codex", []byte(`{"timestamp":"t","type":"response_item","payload":{"type":"function_call_output","call_id":"c"}}`)},
		{"codex", []byte(`{"timestamp":"t","type":"event_msg","payload":{"type":"item_completed","thread_id":"x","item":{"type":"AgentMessage","id":"a"}}}`)},
		{"codex", []byte(`{"timestamp":"t","type":"event_msg","payload":{"type":"item_completed","thread_id":"x","item":{"type":"FileChange"}}}`)},
	}
	for _, s := range samples {
		allocs := testing.AllocsPerRun(100, func() {
			_ = SearchRecordRole(s.engine, s.prefix)
		})
		if allocs != 0 {
			t.Fatalf("SearchRecordRole(%q, %s) allocated %v times, want 0", s.engine, s.prefix, allocs)
		}
	}
}

func TestSearchMessageFromJSONParity(t *testing.T) {
	stamp := "2026-11-29T10:00:00Z"
	peerIdle := personaIdleUserJSON(t, "peer-idle-1", stamp, "/work/repo", "root", "来自 Argo 的任务：", "请检查超时")
	peerQueued := personaMidTurnNativeJSON(t, "peer-q-1", "src-peer-q-1", stamp, "/work/repo", "root", "prompt", "来自 Argo 的任务：", "请检查排队任务")

	cases := []struct {
		name, engine, raw string
	}{
		{"claude user string", "claude", `{"type":"user","uuid":"u1","timestamp":"2026-11-29T10:00:00Z","message":{"role":"user","content":"hello world"}}`},
		{"claude user blocks multi", "claude", `{"type":"user","uuid":"u2","timestamp":"2026-11-29T10:00:01Z","message":{"role":"user","content":[{"type":"tool_result","content":"ignored"},{"type":"text","text":"<system-reminder>skip</system-reminder>"},{"type":"text","text":"first line"},{"type":"image","source":{}},{"type":"text","text":"second line"}]}}`},
		{"claude user injected string", "claude", `{"type":"user","uuid":"u3","timestamp":"2026-11-29T10:00:02Z","message":{"role":"user","content":"<system-reminder>injected</system-reminder>"}}`},
		{"claude user isMeta normal rejected", "claude", `{"type":"user","uuid":"u4","isMeta":true,"message":{"role":"user","content":"meta text"}}`},
		{"claude user isCompactSummary rejected", "claude", `{"type":"user","uuid":"u5","isCompactSummary":true,"message":{"role":"user","content":"summary"}}`},
		{"claude user isSidechain rejected", "claude", `{"type":"user","uuid":"u6","isSidechain":true,"message":{"role":"user","content":"side"}}`},
		{"claude user task-notification rejected", "claude", `{"type":"user","uuid":"u7","promptSource":"system","turnOrigin":"task_notification","origin":{"kind":"task-notification"},"message":{"role":"user","content":"task done"}}`},
		{"claude user peer with isMeta accepted", "claude", peerIdle},
		{"claude attachment peer queued accepted", "claude", peerQueued},
		{"claude attachment human queued", "claude", `{"type":"attachment","uuid":"att1","timestamp":"2026-11-29T10:00:03Z","attachment":{"type":"queued_command","commandMode":"prompt","source_uuid":"src1","origin":{"kind":"human"},"prompt":"queued hello"}}`},
		{"claude attachment non-queued rejected", "claude", `{"type":"attachment","uuid":"att2","attachment":{"type":"instructions","prompt":"ignored"}}`},
		{"claude assistant blocks", "claude", `{"type":"assistant","uuid":"a1","timestamp":"2026-11-29T10:00:04Z","message":{"content":[{"type":"thinking","thinking":"secret"},{"type":"text","text":"part 1"},{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}},{"type":"text","text":"part 2"}]}}`},
		{"claude assistant string", "claude", `{"type":"assistant","uuid":"a2","timestamp":"2026-11-29T10:00:05Z","message":{"content":"plain answer"}}`},
		{"claude assistant apiError rejected", "claude", `{"type":"assistant","uuid":"a3","isApiErrorMessage":true,"message":{"content":"500 error"}}`},
		{"claude content hint miss string before array", "claude", `{"type":"user","uuid":"u8","message":{"note":"\"content\":\"decoy\"","content":[{"type":"text","text":"real array"}]}}`},
		{"claude content hint miss array before string", "claude", `{"type":"assistant","uuid":"a4","message":{"note":"\"content\":[1]","content":"real string"}}`},
		{"claude non-content type mismatch fallback", "claude", `{"type":"assistant","uuid":"a5","timestamp":12345,"message":{"content":"fallback answer"}}`},
		{"claude block text non-string fallback", "claude", `{"type":"assistant","uuid":"a6","message":{"content":[{"type":"text","text":123},{"type":"text","text":"ok"}]}}`},
		{"claude content invalid type number", "claude", `{"type":"assistant","uuid":"a7","message":{"content":123}}`},
		{"codex response_item user blocks", "codex", `{"type":"response_item","timestamp":"2026-11-29T10:00:00Z","payload":{"type":"message","id":"cu1","role":"user","content":[{"type":"input_text","text":"codex question"}]}}`},
		{"codex response_item user injected", "codex", `{"type":"response_item","timestamp":"2026-11-29T10:00:01Z","payload":{"type":"message","id":"cu2","role":"user","content":[{"type":"input_text","text":"<environment_context>skip</environment_context>"}]}}`},
		{"codex response_item assistant string", "codex", `{"type":"response_item","timestamp":"2026-11-29T10:00:02Z","payload":{"type":"agent_message","id":"ca1","role":"assistant","content":"codex answer"}}`},
		{"codex response_item developer rejected", "codex", `{"type":"response_item","timestamp":"2026-11-29T10:00:03Z","payload":{"type":"message","id":"cd1","role":"developer","content":"dev prompt"}}`},
		{"codex event_msg AgentMessage blocks", "codex", `{"type":"event_msg","timestamp":"2026-11-29T10:00:04Z","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"ea1","content":[{"type":"output_text","text":"event answer"}]}}}`},
		{"codex event_msg AgentMessage string", "codex", `{"type":"event_msg","timestamp":"2026-11-29T10:00:05Z","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"ea2","content":"event string"}}}`},
		{"codex event_msg FileChange rejected", "codex", `{"type":"event_msg","timestamp":"2026-11-29T10:00:06Z","payload":{"type":"item_completed","item":{"type":"FileChange","id":"fc1","content":"diff"}}}`},
		{"codex content hint miss", "codex", `{"type":"response_item","timestamp":"2026-11-29T10:00:07Z","payload":{"note":"\"content\":\"x\"","type":"message","id":"cm1","role":"assistant","content":[{"type":"Text","text":"from blocks"}]}}`},
		{"codex non-content type mismatch fallback", "codex", `{"type":"response_item","timestamp":999,"payload":{"type":"message","id":"cm2","role":"assistant","content":"ok"}}`},
		{"unknown engine", "other", `{"type":"user","message":{"content":"hi"}}`},
		{"json null", "claude", `null`},
		{"json array", "claude", `[1,2,3]`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var obj map[string]any
			_ = json.Unmarshal([]byte(tc.raw), &obj)
			want, wantOK := SearchMessageOf(tc.engine, obj)
			got, gotOK := SearchMessageFromJSON(tc.engine, []byte(tc.raw))
			if gotOK != wantOK || got.Role != want.Role || got.Text != want.Text || got.ID != want.ID || !got.At.Equal(want.At) {
				t.Fatalf("SearchMessageFromJSON = (%+v, %v), want (%+v, %v)", got, gotOK, want, wantOK)
			}
		})
	}

	// Syntax error must return false without panicking.
	for _, engine := range []string{"claude", "codex"} {
		if msg, ok := SearchMessageFromJSON(engine, []byte(`{"type":"user","message":`)); ok {
			t.Fatalf("%s syntax error returned (%+v, true)", engine, msg)
		}
	}
}
