package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
)

func claudeRec(typ, ts string, msg object, extra object) object {
	o := object{"type": typ, "timestamp": ts, "uuid": ts}
	if msg != nil {
		o["message"] = msg
	}
	for k, v := range extra {
		o[k] = v
	}
	return o
}

func claudePrompt(ts, text string) object {
	return claudeRec("user", ts, object{"role": "user", "content": text}, nil)
}

func claudeAssistant(ts, stop string, blocks ...any) object {
	return claudeRec("assistant", ts, object{"role": "assistant", "stop_reason": stop, "content": blocks}, nil)
}

func claudeToolUse(ts, id string) object {
	return claudeAssistant(ts, "tool_use", object{"type": "tool_use", "id": id, "name": "Bash", "input": object{"command": "sleep 100"}})
}

func claudeText(ts string) object {
	return claudeRec("user", ts, object{"role": "user", "content": []any{object{"type": "text", "text": "[Request interrupted by user]"}}}, nil)
}

// claudeStateOf parses a transcript and returns the lead and its derived state
// 30 seconds after the last record.
func claudeStateOf(t *testing.T, records ...any) (model.Agent, state.Result) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(encoded(t, records...)), 0600); err != nil {
		t.Fatal(err)
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(p, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 1, 10, 0, 30, 0, time.UTC).Add(time.Hour)
	return s.Agents[0], state.Of(s, time.Time{}, now)
}

// Audit #3: a local slash command and its output are not a turn.
func TestClaudeLocalSlashCommandDoesNotStartATurn(t *testing.T) {
	t.Parallel()
	_, r := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "do it"),
		claudeAssistant("2026-11-01T10:00:02Z", "end_turn", object{"type": "text", "text": "ok"}),
		claudeRec("system", "2026-11-01T10:00:03Z", nil, object{"subtype": "turn_duration"}),
		claudeRec("user", "2026-11-01T10:05:00Z", object{"role": "user", "content": "<local-command-caveat>Caveat: …</local-command-caveat>"}, object{"isMeta": true}),
		claudePrompt("2026-11-01T10:05:00Z", "<command-name>/cost</command-name>"),
		claudePrompt("2026-11-01T10:05:00Z", "<local-command-stdout>Total cost: $1</local-command-stdout>"),
		claudeRec("user", "2026-11-01T10:05:01Z", object{"role": "user", "content": "This session is being continued from a previous conversation …"}, object{"isCompactSummary": true}),
		claudePrompt("2026-11-01T10:05:02Z", "<bash-input>ls</bash-input>"),
	)
	if r.State != state.Done {
		t.Fatalf("idle agent after local commands = %s, want done", r.State)
	}
}

func TestClaudeRealPromptStillStartsATurn(t *testing.T) {
	t.Parallel()
	_, r := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "first"),
		claudeAssistant("2026-11-01T10:00:02Z", "end_turn", object{"type": "text", "text": "ok"}),
		claudePrompt("2026-11-01T10:05:00Z", "second, with <angle> brackets"),
	)
	if r.State != state.Working {
		t.Fatalf("state = %s, want working", r.State)
	}
}

// Audit #4: Esc ends the turn; the call, the question and the turn are over.
func TestClaudeEscEndsTheTurn(t *testing.T) {
	t.Parallel()
	a, r := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "do it"),
		claudeToolUse("2026-11-01T10:00:01Z", "t1"),
		claudeText("2026-11-01T10:00:05Z"),
	)
	if r.State != state.Done || !r.Interrupted || a.Status != model.Done {
		t.Fatalf("after Esc: state=%+v status=%s", r, a.Status)
	}
	// a string-valued record is the same mark
	_, r = claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "do it"),
		claudeToolUse("2026-11-01T10:00:01Z", "t1"),
		claudePrompt("2026-11-01T10:00:05Z", "[Request interrupted by user for tool use]"),
	)
	if r.State != state.Done || !r.Interrupted {
		t.Fatalf("string mark: %+v", r)
	}
	// a prompt after the interruption starts the next turn
	a, r = claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "do it"),
		claudeText("2026-11-01T10:00:05Z"),
		claudePrompt("2026-11-01T10:01:00Z", "again"),
	)
	if r.State != state.Working || a.Interrupted {
		t.Fatalf("next turn: %+v interrupted=%v", r, a.Interrupted)
	}
}

func TestClaudeEscClearsAnOpenQuestionAndHookCalls(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "esc-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "t1", "tool_input": map[string]any{"command": "sleep 100"}})
	// the transcript says Esc came later than the hooks
	p := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(p, []byte(encoded(t, claudeText(time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)))), 0600); err != nil {
		t.Fatal(err)
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(p, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	readHooks(m, &s)
	if len(s.Agents[0].Open) != 0 || s.Agents[0].Status != model.Done {
		t.Fatalf("open=%v status=%s", s.Agents[0].Open, s.Agents[0].Status)
	}
}

// BG450-01: the hook record cuts the activity itself, so it masks first too.
func TestPreToolUseHookMasksBeforeCutting(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "clip-run")
	command := "./deploy.sh " + strings.Repeat("x ", 70) + "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "t1", "tool_input": map[string]any{"command": command}})
	ev := events(t, m)
	if len(ev) != 1 || ev[0].Activity == "" || strings.Contains(ev[0].Activity, "ghp_") {
		t.Fatalf("hook events: %+v", ev)
	}
}

// A task's error entry is found again after AddEntry masked and cut it, so
// each refresh does not add it once more.
func TestHasEntryMatchesMaskedCut(t *testing.T) {
	t.Parallel()
	text := "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 " + strings.Repeat("x ", 6000)
	a := model.Agent{Entries: model.AddEntry(nil, model.Entry{Role: "error", Text: text})}
	if !hasEntry(a, "error", text) {
		t.Fatalf("stored %q… not found", a.Entries[0].Text[:20])
	}
}

// Audit #16: stop reasons other than end_turn also end the turn.
func TestClaudeOtherStopReasonsEndTheTurn(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"stop_sequence", "end_turn"} {
		_, r := claudeStateOf(t,
			claudePrompt("2026-11-01T10:00:00Z", "go"),
			claudeAssistant("2026-11-01T10:00:02Z", reason, object{"type": "text", "text": "done"}),
		)
		if r.State != state.Done {
			t.Fatalf("%s → %s, want done", reason, r.State)
		}
	}
	for _, reason := range []string{"max_tokens", "pause_turn", "tool_use", ""} {
		_, r := claudeStateOf(t,
			claudePrompt("2026-11-01T10:00:00Z", "go"),
			claudeAssistant("2026-11-01T10:00:02Z", reason, object{"type": "text", "text": "partial"}),
		)
		if r.State != state.Working {
			t.Fatalf("%q → %s, want working", reason, r.State)
		}
	}
}

// A native refusal (stop_reason "refusal") is the model's safety policy,
// shown the way the gateway's 「safeguards flagged」 text is (BG143-02).
func TestClaudeRefusalIsAnError(t *testing.T) {
	t.Parallel()
	a, r := claudeStateOf(t,
		claudePrompt("2026-11-01T10:00:00Z", "go"),
		claudeAssistant("2026-11-01T10:00:02Z", "refusal"),
	)
	_, gateway := claudeStateOf(t, claudePrompt("2026-11-01T10:00:00Z", "go"),
		claudeRec("assistant", "2026-11-01T10:00:02Z", object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: Sonnet 5.5's safeguards flagged this message (https://www.anthropic.com/legal/aup)."}}}, object{"isApiErrorMessage": true, "error": "invalid_request"}))
	if r.State != state.Error || r.Upstream || r.Quota || len(a.Entries) == 0 || state.Text(r) != "被安全策略拦下" ||
		r.FailKind != gateway.FailKind || r.FailNote != gateway.FailNote {
		t.Fatalf("refusal: %+v (%s) entries=%d; gateway %+v", r, state.Text(r), len(a.Entries), gateway)
	}
}

func TestClaudeApiErrorRetryIsOnlyFatalWhenRetriesRunOut(t *testing.T) {
	t.Parallel()
	retry := func(ts string, attempt float64) object {
		return claudeRec("system", ts, nil, object{"subtype": "api_error", "retryAttempt": attempt, "maxRetries": 10.0, "error": object{"message": "overloaded"}})
	}
	_, r := claudeStateOf(t, claudePrompt("2026-11-01T10:00:00Z", "go"), retry("2026-11-01T10:00:02Z", 3))
	if r.State != state.Working {
		t.Fatalf("a retry in progress = %s, want working", r.State)
	}
	_, r = claudeStateOf(t, claudePrompt("2026-11-01T10:00:00Z", "go"), retry("2026-11-01T10:00:02Z", 10))
	if r.State != state.Error || !r.Upstream {
		t.Fatalf("retries exhausted = %+v, want upstream error", r)
	}
}

func TestClaudeEscClearsAQuestionTheUserNeverAnswered(t *testing.T) {
	t.Parallel()
	ask := claudeAssistant("2026-11-01T10:00:01Z", "tool_use", object{"type": "tool_use", "id": "q1", "name": "AskUserQuestion", "input": object{"questions": []any{object{"question": "which?", "options": []any{object{"label": "a"}, object{"label": "b"}}}}}})
	a, _ := claudeStateOf(t, claudePrompt("2026-11-01T10:00:00Z", "go"), ask)
	if a.Ask == nil {
		t.Fatal("fixture: the question did not register")
	}
	a, r := claudeStateOf(t, claudePrompt("2026-11-01T10:00:00Z", "go"), ask, claudeText("2026-11-01T10:00:05Z"))
	if a.Ask != nil || r.State != state.Done {
		t.Fatalf("after Esc: ask=%v state=%s", a.Ask, r.State)
	}
}

func TestClaudeUnmatchedAskClearedByTurnDurationRewindErrorAndTurnEnd(t *testing.T) {
	t.Parallel()
	ask := claudeAssistant("2026-11-01T10:00:01Z", "tool_use", object{"type": "tool_use", "id": "q1", "name": "AskUserQuestion", "input": object{"questions": []any{object{"question": "which?", "options": []any{object{"label": "a"}, object{"label": "b"}}}}}})

	cases := []struct {
		name  string
		extra []any
		want  state.State
	}{
		{"turn_duration", []any{claudeRec("system", "2026-11-01T10:00:05Z", nil, object{"subtype": "turn_duration"})}, state.Done},
		{"rewind_new_prompt", []any{claudePrompt("2026-11-01T10:00:05Z", "new prompt after rewind")}, state.Working},
		{"api_error_message", []any{claudeRec("assistant", "2026-11-01T10:00:05Z", object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 503"}}}, object{"isApiErrorMessage": true, "error": "overloaded"})}, state.Error},
		{"refusal", []any{claudeAssistant("2026-11-01T10:00:05Z", "refusal")}, state.Error},
		{"retries_exhausted", []any{claudeRec("system", "2026-11-01T10:00:05Z", nil, object{"subtype": "api_error", "retryAttempt": 3.0, "maxRetries": 3.0, "error": object{"message": "overloaded"}})}, state.Error},
		{"subsequent_end_turn", []any{claudeAssistant("2026-11-01T10:00:05Z", "end_turn", object{"type": "text", "text": "moving on"})}, state.Done},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recs := append([]any{claudePrompt("2026-11-01T10:00:00Z", "go"), ask}, tc.extra...)
			a, r := claudeStateOf(t, recs...)
			if a.Ask != nil || r.State != tc.want {
				t.Fatalf("%s: ask=%+v state=%s, want nil / %s", tc.name, a.Ask, r.State, tc.want)
			}
		})
	}
	// Same-record AskUserQuestion with end_turn must NOT immediately clear itself.
	sameRec := claudeAssistant("2026-11-01T10:00:01Z", "end_turn", object{"type": "tool_use", "id": "q-same", "name": "AskUserQuestion", "input": object{"questions": []any{object{"question": "pick one?"}}}})
	if a, r := claudeStateOf(t, claudePrompt("2026-11-01T10:00:00Z", "go"), sameRec); a.Ask == nil || r.State != state.Waiting {
		t.Fatalf("same-record ask was cleared: ask=%+v state=%s", a.Ask, r.State)
	}
}

func TestClaudeParallelQuestionResultOnlyClosesItsOwnAsk(t *testing.T) {
	t.Parallel()
	ask := func(id, text string) object {
		return object{"type": "tool_use", "id": id, "name": "AskUserQuestion", "input": object{"questions": []any{object{"question": text, "options": []any{object{"label": "a"}, object{"label": "b"}}}}}}
	}
	result := func(ts, id string) object {
		return claudeRec("user", ts, object{"role": "user", "content": []any{object{"type": "tool_result", "tool_use_id": id, "content": "answered"}}}, nil)
	}
	records := []any{
		claudePrompt("2026-11-01T10:00:00Z", "go"),
		claudeAssistant("2026-11-01T10:00:01Z", "tool_use", ask("q1", "first?"), ask("q2", "second?")),
		result("2026-11-01T10:00:02Z", "q1"),
	}
	for _, mode := range []string{"wire", "record"} {
		t.Run(mode, func(t *testing.T) {
			apply := func(extra ...any) model.Agent {
				all := append(append([]any(nil), records...), extra...)
				if mode == "wire" {
					a, _ := claudeStateOf(t, all...)
					return a
				}
				a := model.Agent{ID: "root"}
				f := newClaudeFile("")
				for _, record := range all {
					f.applyRecord(record.(object), &a, nil, nil, time.Time{})
				}
				return a
			}
			a := apply()
			if a.Ask == nil || a.Ask.ID != "q2" || a.Ask.Text != "second?" {
				t.Fatalf("q1 result cleared or replaced the still-open q2: %+v", a.Ask)
			}
			if a = apply(result("2026-11-01T10:00:03Z", "q2")); a.Ask != nil {
				t.Fatalf("q2 result did not close its own question: %+v", a.Ask)
			}
		})
	}
}

func TestClaudeEscClearsPendingPermissionAndElicitation(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "esc-perm-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "b1", "tool_input": map[string]any{"command": "rm -rf build"}})
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	p := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, p,
		claudePrompt(time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano), "go"),
		claudeToolUse(time.Now().Add(-30*time.Second).UTC().Format(time.RFC3339Nano), "b1"),
		claudeText(time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)),
	)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	f := newClaudeFile(p)
	if err := f.parse(&s.Agents[0], &s, map[string]string{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	readHooksWith(m, &s, nil, map[string]map[string]bool{"": {"b1": true}})
	if s.Agents[0].Ask != nil || s.Agents[0].Status != model.Done || !s.Agents[0].Interrupted {
		t.Fatalf("Esc during PermissionRequest stranded wait: status=%s interrupted=%v ask=%+v", s.Agents[0].Status, s.Agents[0].Interrupted, s.Agents[0].Ask)
	}
}

func TestClaudeSubagentFailureAbortSidechainAndMergeSettle(t *testing.T) {
	t.Parallel()
	ts := func(sec int) string { return time.Date(2026, 11, 1, 10, 0, sec, 0, time.UTC).Format(time.RFC3339) }
	p := filepath.Join(t.TempDir(), "s.jsonl")
	writeLines(t, p,
		claudePrompt(ts(0), "delegate work"),
		claudeAssistant(ts(1), "tool_use",
			object{"type": "tool_use", "id": "ag-fail", "name": "Agent", "input": object{"description": "failing sub"}},
			object{"type": "tool_use", "id": "ag-abort", "name": "Agent", "input": object{"description": "aborted sub"}},
			object{"type": "tool_use", "id": "ag-self", "name": "Agent", "input": object{"description": "malformed self id"}},
		),
		// Main-transcript sidechain / parent_tool_use_id records must NOT end or fail the lead!
		claudeRec("assistant", ts(2), object{"role": "assistant", "stop_reason": "end_turn", "content": []any{object{"type": "text", "text": "sidechain end"}}}, object{"isSidechain": true}),
		claudeRec("assistant", ts(3), object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 500"}}}, object{"parent_tool_use_id": "ag-fail", "isApiErrorMessage": true}),
		// Failed subagent tool_result: marks child and task Failed; never marks asyncAgents.
		claudeRec("user", ts(4), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "ag-fail", "is_error": true, "content": "boom"},
		}}, object{"toolUseResult": object{"agentId": "sub-fail", "status": "async_launched"}}),
		// Aborted subagent with is_error=true: explicit aborted takes precedence -> Stopped.
		claudeRec("user", ts(5), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "ag-abort", "is_error": true, "content": "aborted"},
		}}, object{"toolUseResult": object{"agentId": "sub-abort", "status": "aborted"}}),
		// Malformed tool_result naming lead ID must NOT mutate lead status.
		claudeRec("user", ts(6), object{"role": "user", "content": []any{
			object{"type": "tool_result", "tool_use_id": "ag-self", "is_error": true, "content": "bad"},
		}}, object{"toolUseResult": object{"agentId": "root", "status": "failed"}}),
	)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	f := newClaudeFile(p)
	if err := f.parse(&s.Agents[0], &s, map[string]string{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if s.Agents[0].Status != model.Active {
		t.Fatalf("lead status corrupted by sidechain or self-id tool_result: %s", s.Agents[0].Status)
	}
	if f.asyncAgents["sub-fail"] {
		t.Fatal("failed async_launched subagent was recorded in asyncAgents")
	}
	if a := agentOf(s, "sub-fail"); a == nil || a.Status != model.Failed {
		t.Fatalf("sub-fail = %+v, want Failed", a)
	}
	if a := agentOf(s, "sub-abort"); a == nil || a.Status != model.Stopped {
		t.Fatalf("sub-abort = %+v, want Stopped", a)
	}
	for _, task := range s.Tasks {
		switch task.ID {
		case "delegate:ag-fail":
			if task.Status != model.Failed {
				t.Fatalf("task ag-fail status = %s, want Failed", task.Status)
			}
		case "delegate:ag-abort":
			if task.Status != model.Stopped {
				t.Fatalf("task ag-abort status = %s, want Stopped", task.Status)
			}
		}
	}

	// mergeSubIndexed settles open tools and stale Ask when parent override applies.
	c := newClaudeSession(p, model.Agent{ID: "root"}, time.Time{})
	sub := &claudeSub{
		file: newClaudeFile("sub.jsonl"),
		agent: model.Agent{
			ID:       "sub-abort",
			ParentID: "root",
			Status:   model.Active,
			StatusAt: time.Date(2026, 11, 1, 10, 0, 4, 0, time.UTC),
			Open:     []model.ToolCall{{ID: "t1", Name: "Bash", At: time.Date(2026, 11, 1, 10, 0, 4, 0, time.UTC)}},
			Ask:      &model.Ask{ID: "q1", Kind: "question", Text: "pending?", At: time.Date(2026, 11, 1, 10, 0, 4, 0, time.UTC)},
		},
	}
	c.mergeSub(&s, "sub-abort", sub)
	merged := agentOf(s, "sub-abort")
	if merged == nil || merged.Status != model.Stopped || len(merged.Open) != 0 || merged.Ask != nil {
		t.Fatalf("mergeSub did not settle open tools / stale Ask: %+v", merged)
	}

	// readSubIndexed hardens ParentID when s.Agents[0].ID is empty so sidechain
	// subagent transcripts still parse normally.
	subPath := filepath.Join(t.TempDir(), "agent-child1.jsonl")
	writeLines(t, subPath,
		claudeRec("user", ts(1), object{"role": "user", "content": "do sub work"}, object{"isSidechain": true}),
		claudeRec("assistant", ts(2), object{"role": "assistant", "stop_reason": "end_turn", "content": []any{object{"type": "text", "text": "done"}}}, object{"isSidechain": true}),
	)
	sEmpty := model.Snapshot{Agents: []model.Agent{{ID: ""}}}
	c.readSub(&sEmpty, "child1", subPath, time.Time{})
	child := agentOf(sEmpty, "child1")
	if child == nil || child.ParentID != "main" || child.Status != model.Done {
		t.Fatalf("readSub with empty lead ID = %+v", child)
	}
}
