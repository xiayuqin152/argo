package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// Fixtures for the offline replay audit of 2026-11-05 (M1–M6): each is the
// audit's minimal record sequence of one misjudged state.

func codexRootState(t *testing.T, path string, c *codexCollector, now time.Time) (model.Agent, state.Result) {
	t.Helper()
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	a := *c.agents["root"]
	return a, state.Of(model.Snapshot{Agents: []model.Agent{a}}, time.Time{}, now)
}

func codexAt(second int) time.Time { return time.Date(2026, 1, 1, 0, 0, second, 0, time.UTC) }

// M1: an auto-compaction summary is an assistant message with
// phase=final_answer in the middle of a turn; the turn goes on until
// task_complete.
func TestCodexFinalAnswerMidTurnKeepsTheTurnRunning(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		native("response_item", object{"type": "custom_tool_call", "call_id": "c1", "name": "apply_patch", "input": "*** Begin Patch"}, 2),
		native("response_item", object{"type": "message", "id": "summary", "role": "assistant", "phase": "final_answer", "content": []any{object{"type": "output_text", "text": "## Active goal"}}}, 3),
		native("compacted", object{"message": ""}, 4),
		native("response_item", object{"type": "custom_tool_call", "call_id": "c2", "name": "exec", "input": "make test"}, 5),
	)
	c := newCodexCollector(model.Agent{ID: "root"})
	a, r := codexRootState(t, path, c, codexAt(5).Add(10*time.Minute))
	if a.Status != model.Active || r.State != state.Working {
		t.Fatalf("mid-turn final_answer → %s / %s, want working", a.Status, r.State)
	}
	appendRaw(t, path, encoded(t, native("event_msg", object{"type": "task_complete", "turn_id": "t1"}, 50)))
	if a, r = codexRootState(t, path, c, codexAt(50).Add(time.Minute)); a.Status != model.Done || r.State != state.Done {
		t.Fatalf("task_complete → %s / %s, want done", a.Status, r.State)
	}
}

// M1, second form: an async question's AgentMessage item carries
// phase=final_answer while the turn keeps running.
func TestCodexAsyncQuestionFinalAnswerKeepsTheTurnRunning(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		call("ask", "request_user_input_async", object{"questions": []any{object{"question": "继续吗？", "options": []any{object{"label": "是"}}}}}, 2),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "AgentMessage", "id": "m1", "phase": "final_answer", "content": []any{object{"type": "Text", "text": "已提问，继续工作"}}}}, 3),
		native("response_item", object{"type": "custom_tool_call", "call_id": "c2", "name": "exec", "input": "go test"}, 4),
	)
	c := newCodexCollector(model.Agent{ID: "root"})
	if a, _ := codexRootState(t, path, c, codexAt(4).Add(time.Minute)); a.Status != model.Active {
		t.Fatalf("async question's final_answer → %s, want active", a.Status)
	}
	appendRaw(t, path, encoded(t, native("event_msg", object{"type": "task_complete", "turn_id": "t1"}, 60)))
	if a, _ := codexRootState(t, path, c, codexAt(60).Add(time.Minute)); a.Status != model.Done {
		t.Fatalf("task_complete → %s, want done", a.Status)
	}
}

// A thread without turn events (older Codex) still ends on final_answer.
func TestCodexFinalAnswerEndsATurnWithoutTurnEvents(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("response_item", object{"type": "message", "id": "u", "role": "user", "content": []any{object{"type": "input_text", "text": "do it"}}}, 1),
		native("response_item", object{"type": "message", "id": "f", "role": "assistant", "phase": "final_answer", "content": []any{object{"type": "output_text", "text": "done"}}}, 2),
	)
	if a, _ := codexRootState(t, path, newCodexCollector(model.Agent{ID: "root"}), codexAt(2).Add(time.Minute)); a.Status != model.Done {
		t.Fatalf("final_answer without turn events → %s, want done", a.Status)
	}
}

// M2: an interactive session writes turn_duration right after the API error
// record; the turn stays failed and upstream, so 「续跑」 applies.
func TestClaudeTurnDurationKeepsAnApiError(t *testing.T) {
	t.Parallel()
	a, r := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "do it"),
		claudeRec("assistant", "2026-11-01T10:00:05Z", object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 503 no eligible upstream account"}}}, object{"isApiErrorMessage": true}),
		claudeRec("system", "2026-11-01T10:00:05.010Z", nil, object{"subtype": "turn_duration"}),
	)
	if a.Status != model.Failed || r.State != state.Error || !r.Upstream {
		t.Fatalf("api error + turn_duration → %s / %+v, want upstream error", a.Status, r)
	}
}

// turn_duration still completes a running turn.
func TestClaudeTurnDurationCompletesARunningTurn(t *testing.T) {
	t.Parallel()
	a, _ := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "do it"),
		claudeToolUse("2026-11-01T10:00:02Z", "t1"),
		claudeRec("system", "2026-11-01T10:00:09Z", nil, object{"subtype": "turn_duration"}),
	)
	if a.Status != model.Done {
		t.Fatalf("turn_duration → %s, want done", a.Status)
	}
}

// writeHookEvents writes the run's hook log with exact receive times.
func writeHookEvents(t *testing.T, m model.Manifest, events ...HookEvent) {
	t.Helper()
	dir, err := store.Dir(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, e := range events {
		if err := json.NewEncoder(f).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
}

// managedClaude applies a transcript, then the run's hooks, the order
// loadClaude uses.
func managedClaude(t *testing.T, m model.Manifest, now time.Time, records ...any) (model.Agent, state.Result) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(encoded(t, records...)), 0600); err != nil {
		t.Fatal(err)
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(p, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	readHooks(m, &s)
	return s.Agents[0], state.Of(s, time.Time{}, now)
}

// M2 in a managed session: StopFailure arrives 0.18–0.26 s before
// turn_duration is written, and a Stop of the same turn in either order
// must not turn the failure into 「已完成」.
func TestClaudeManagedFailureSurvivesStopAndTurnDuration(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "fail-order-run")
	base := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339Nano) }
	records := []any{
		claudePrompt(ts(0), "do it"),
		claudeRec("assistant", ts(5*time.Second), object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 529 overloaded"}}}, object{"isApiErrorMessage": true}),
		claudeRec("system", ts(5*time.Second+250*time.Millisecond), nil, object{"subtype": "turn_duration"}),
	}
	prompt := HookEvent{Received: base.Add(10 * time.Millisecond), Event: "UserPromptSubmit", SessionID: "root"}
	failure := HookEvent{Received: base.Add(5*time.Second + 30*time.Millisecond), Event: "StopFailure", SessionID: "root", Error: "overloaded"}
	stop := HookEvent{Received: base.Add(5*time.Second + 40*time.Millisecond), Event: "Stop", SessionID: "root"}
	stopFirst := stop
	stopFirst.Received = base.Add(5*time.Second + 20*time.Millisecond)
	for name, events := range map[string][]HookEvent{
		"StopFailure only":      {prompt, failure},
		"StopFailure then Stop": {prompt, failure, stop},
		"Stop then StopFailure": {prompt, stopFirst, failure},
	} {
		writeHookEvents(t, m, events...)
		a, r := managedClaude(t, m, base.Add(time.Minute), records...)
		if a.Status != model.Failed || r.State != state.Error || !r.Upstream {
			t.Fatalf("%s: %s / %+v, want upstream error", name, a.Status, r)
		}
	}
	// A new turn's Stop completes it as usual.
	writeHookEvents(t, m, prompt, failure,
		HookEvent{Received: base.Add(20 * time.Second), Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: base.Add(30 * time.Second), Event: "Stop", SessionID: "root"})
	if a, _ := managedClaude(t, m, base.Add(time.Minute), records...); a.Status != model.Done {
		t.Fatalf("next turn's Stop → %s, want done", a.Status)
	}
}

// M3: a manual /compact is a turn with no assistant output and no turn-end
// record; its compact_boundary returns the session to the prompt.
func TestClaudeManualCompactReturnsToIdle(t *testing.T) {
	t.Parallel()
	a, r := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "first"),
		claudeAssistant("2026-11-01T10:00:02Z", "end_turn", object{"type": "text", "text": "ok"}),
		claudePrompt("2026-11-01T10:01:00Z", "/compact"),
		claudeRec("system", "2026-11-01T10:02:40Z", nil, object{"subtype": "compact_boundary", "compactMetadata": object{"trigger": "manual"}}),
		claudeRec("user", "2026-11-01T10:02:39.999Z", object{"role": "user", "content": "This session is being continued from a previous conversation …"}, object{"isCompactSummary": true}),
		claudeRec("user", "2026-11-01T10:01:00Z", object{"role": "user", "content": "<local-command-caveat>Caveat</local-command-caveat>"}, object{"isMeta": true}),
		claudePrompt("2026-11-01T10:01:00Z", "<command-name>/compact</command-name>"),
		claudePrompt("2026-11-01T10:02:41Z", "<local-command-stdout>Compacted</local-command-stdout>"),
	)
	if a.Status != model.Done || r.State != state.Done {
		t.Fatalf("after manual /compact → %s / %s, want done", a.Status, r.State)
	}
}

// An automatic compaction inside a turn keeps it running.
func TestClaudeAutoCompactKeepsTheTurnRunning(t *testing.T) {
	t.Parallel()
	a, _ := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "do it"),
		claudeToolUse("2026-11-01T10:00:02Z", "t1"),
		claudeRec("system", "2026-11-01T10:05:00Z", nil, object{"subtype": "compact_boundary", "compactMetadata": object{"trigger": "auto"}}),
		claudeRec("user", "2026-11-01T10:05:00Z", object{"role": "user", "content": "This session is being continued …"}, object{"isCompactSummary": true}),
	)
	if a.Status != model.Active {
		t.Fatalf("auto compaction → %s, want active", a.Status)
	}
}

// M4: a background completion delivered as a user record starts a new turn.
func TestClaudeTaskNotificationStartsATurn(t *testing.T) {
	t.Parallel()
	notification := claudeRec("user", "2026-11-01T10:02:00Z", object{"role": "user", "content": "<task-notification><task-id>bg1</task-id><status>completed</status></task-notification>"}, object{"origin": object{"kind": "task-notification"}, "promptSource": "system", "turnOrigin": "task_notification"})
	start := []any{
		claudePrompt("2026-11-01T10:00:00Z", "run it in the background"),
		claudeAssistant("2026-11-01T10:00:05Z", "end_turn", object{"type": "text", "text": "started"}),
		notification,
	}
	if a, _ := claudeStateOf(t, start...); a.Status != model.Active {
		t.Fatalf("task-notification turn → %s, want active", a.Status)
	}
	if a, _ := claudeStateOf(t, append(start, claudeAssistant("2026-11-01T10:03:00Z", "end_turn", object{"type": "text", "text": "it finished"}))...); a.Status != model.Done {
		t.Fatalf("after the notification turn → %s, want done", a.Status)
	}
}

// M5: a prompt with an image has array content.
func TestClaudeImagePromptStartsATurn(t *testing.T) {
	t.Parallel()
	for name, content := range map[string][]any{
		"image and text": {object{"type": "image", "source": object{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}}, object{"type": "text", "text": "这张图里是什么"}},
		"text blocks":    {object{"type": "text", "text": "第一段"}, object{"type": "text", "text": "第二段"}},
	} {
		a, _ := claudeStateOf(t,
			claudePrompt("2026-11-01T10:00:00Z", "first"),
			claudeAssistant("2026-11-01T10:00:02Z", "end_turn", object{"type": "text", "text": "ok"}),
			claudeRec("user", "2026-11-01T10:01:00Z", object{"role": "user", "content": content}, nil),
		)
		if a.Status != model.Active {
			t.Fatalf("%s prompt → %s, want active", name, a.Status)
		}
	}
	// Tool results and harness text in an array are not a prompt.
	a, _ := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "first"),
		claudeAssistant("2026-11-01T10:00:02Z", "end_turn", object{"type": "text", "text": "ok"}),
		claudeRec("user", "2026-11-01T10:01:00Z", object{"role": "user", "content": []any{object{"type": "text", "text": "<system-reminder>x</system-reminder>"}}}, nil),
	)
	if a.Status != model.Done {
		t.Fatalf("harness-only array → %s, want done", a.Status)
	}
}

// M6: a prompt cancelled before any reply leaves no transcript record; the
// idle_prompt notification Claude Code sends afterwards ends the turn.
func TestClaudeIdlePromptEndsATurnWithNoReply(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "idle-run")
	base := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339Nano) }
	prompt := HookEvent{Received: base, Event: "UserPromptSubmit", SessionID: "root"}
	idle := HookEvent{Received: base.Add(65 * time.Second), Event: "Notification", SessionID: "root", NotificationType: "idle_prompt", Message: "Claude is waiting for your input"}
	records := []any{claudePrompt(ts(10*time.Millisecond), "do it")}

	writeHookEvents(t, m, prompt, idle)
	if a, r := managedClaude(t, m, base.Add(2*time.Minute), records...); a.Status != model.Done || r.State != state.Done {
		t.Fatalf("idle_prompt after a cancelled prompt → %s / %s, want done", a.Status, r.State)
	}
	// An open tool call: the turn is running.
	tool := HookEvent{Received: base.Add(time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"}
	writeHookEvents(t, m, prompt, tool, idle)
	if a, _ := managedClaude(t, m, base.Add(2*time.Minute), records...); a.Status != model.Active {
		t.Fatalf("idle_prompt with an open tool → %s, want active", a.Status)
	}
	// A transcript record after the notification is newer evidence, even
	// one that does not change the state (a streamed reply block).
	writeHookEvents(t, m, prompt, idle)
	if a, _ := managedClaude(t, m, base.Add(2*time.Minute), append(records, claudeAssistant(ts(70*time.Second), "", object{"type": "text", "text": "partial"}))...); a.Status != model.Active {
		t.Fatalf("idle_prompt before newer activity → %s, want active", a.Status)
	}
	// A finished turn stays as it was.
	writeHookEvents(t, m, prompt, idle)
	if a, _ := managedClaude(t, m, base.Add(2*time.Minute), append(records, claudeRec("assistant", ts(5*time.Second), object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 503"}}}, object{"isApiErrorMessage": true}))...); a.Status != model.Failed {
		t.Fatalf("idle_prompt after an error → %s, want error", a.Status)
	}
	// A pending PermissionRequest (even without PreToolUse) or Elicitation must
	// stay Waiting when idle_prompt fires 60s later.
	perm := HookEvent{Received: base.Add(2 * time.Second), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", Message: "要执行：rm -rf tmp"}
	writeHookEvents(t, m, prompt, perm, idle)
	if a, r := managedClaude(t, m, base.Add(2*time.Minute), records...); r.State != state.Waiting || a.Ask == nil || a.Ask.Kind != "permission" {
		t.Fatalf("idle_prompt dropped pending PermissionRequest: status=%s ask=%+v state=%+v", a.Status, a.Ask, r)
	}
	elicit := HookEvent{Received: base.Add(2 * time.Second), Event: "Elicitation", SessionID: "root", MCPServer: "db", Message: "Provide token"}
	writeHookEvents(t, m, prompt, elicit, idle)
	if a, r := managedClaude(t, m, base.Add(2*time.Minute), records...); r.State != state.Waiting || a.Ask == nil || a.Ask.Text != "Provide token" {
		t.Fatalf("idle_prompt dropped pending Elicitation: status=%s ask=%+v state=%+v", a.Status, a.Ask, r)
	}
	// A live side permission queued in perms[""] while AskUserQuestion was open
	// must survive idle_prompt after AskUserQuestion finishes.
	askPre := HookEvent{Received: base.Add(time.Second), Event: "PreToolUse", SessionID: "root", Tool: "AskUserQuestion", ToolUseID: "q1", Message: "Which option?"}
	askPost := HookEvent{Received: base.Add(3 * time.Second), Event: "PostToolUse", SessionID: "root", Tool: "AskUserQuestion", ToolUseID: "q1"}
	workerPerm := HookEvent{Received: base.Add(2 * time.Second), Event: "Notification", SessionID: "root", NotificationType: "worker_permission_prompt", Message: "Worker needs Bash"}
	writeHookEvents(t, m, prompt, askPre, workerPerm, askPost, idle)
	if a, r := managedClaude(t, m, base.Add(2*time.Minute), records...); r.State != state.Waiting || a.Ask == nil || a.Ask.Kind != "permission" || a.Ask.Text != "Worker needs Bash" {
		t.Fatalf("idle_prompt dropped live side worker_permission_prompt: status=%s ask=%+v state=%+v", a.Status, a.Ask, r)
	}
	sidePermReq := HookEvent{Received: base.Add(2 * time.Second), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", ToolUseID: "b2", Message: "要执行：make test"}
	writeHookEvents(t, m, prompt, askPre, sidePermReq, askPost, idle)
	if a, r := managedClaude(t, m, base.Add(2*time.Minute), records...); r.State != state.Waiting || a.Ask == nil || a.Ask.Kind != "permission" || a.Ask.Text != "要执行：make test" {
		t.Fatalf("idle_prompt dropped live side PermissionRequest: status=%s ask=%+v state=%+v", a.Status, a.Ask, r)
	}
}
