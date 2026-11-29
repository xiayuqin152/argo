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
