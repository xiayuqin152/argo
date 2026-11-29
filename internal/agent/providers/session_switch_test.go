package providers

import (
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

func rawHook(t *testing.T, payload string) error {
	t.Helper()
	return ReceiveHook(strings.NewReader(payload))
}

// Audit #1: /clear and /resume give the running Claude another session id; the
// run follows it instead of rejecting every later hook.
func TestClaudeClearMovesTheRunToTheNewSession(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "clear-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root", "transcript_path": "/h/.claude/projects/p/root.jsonl"})
	// the old session ends first, then the new one starts
	hook(t, map[string]any{"hook_event_name": "SessionEnd", "session_id": "root", "reason": "clear"})
	time.Sleep(2 * time.Millisecond)
	if err := rawHook(t, `{"hook_event_name":"SessionStart","source":"clear","session_id":"new","transcript_path":"/h/.claude/projects/p/new.jsonl"}`); err != nil {
		t.Fatalf("SessionStart(clear): %v", err)
	}
	if b := BindExplicit(m); b.SessionID != "new" || b.Transcript != "/h/.claude/projects/p/new.jsonl" {
		t.Fatalf("binding = %+v", b)
	}
	if got := store.CurrentSession(m); got != "new" {
		t.Fatalf("CurrentSession = %q", got)
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "new"})
	s := team(m)
	if s.Agents[0].Status != model.Active {
		t.Fatalf("a prompt of the new session → %s, want active", s.Agents[0].Status)
	}
	// a late SessionEnd of the old session must not end the new one
	if err := rawHook(t, `{"hook_event_name":"SessionEnd","session_id":"root","reason":"clear"}`); err != nil {
		t.Fatalf("late SessionEnd of the old session: %v", err)
	}
	s = team(m)
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Working {
		t.Fatalf("state after a late old SessionEnd = %s, want working", r.State)
	}
	// a foreign session is still rejected
	if err := rawHook(t, `{"hook_event_name":"Stop","session_id":"stranger"}`); err == nil {
		t.Fatal("a hook of an unrelated session was accepted")
	}
}

func TestSessionSwitchNeedsAMatchingTranscript(t *testing.T) {
	if isolate(t) {
		return
	}
	hookRun(t, "switch-bad")
	for _, bad := range []string{
		`{"hook_event_name":"SessionStart","source":"clear","session_id":"new"}`,
		`{"hook_event_name":"SessionStart","source":"clear","session_id":"new","transcript_path":"/h/.claude/projects/p/other.jsonl"}`,
		`{"hook_event_name":"SessionStart","source":"startup","session_id":"new","transcript_path":"/h/.claude/projects/p/new.jsonl"}`,
		`{"hook_event_name":"SessionStart","source":"clear","session_id":"new","transcript_path":"/h/elsewhere/new.jsonl"}`,
	} {
		if err := rawHook(t, bad); err == nil {
			t.Fatalf("switch accepted: %s", bad)
		}
	}
}

// FT118-04: the snapshot says when /clear started the run's current session,
// so the page can say the task brief is gone; a session reached otherwise
// (startup, /resume) has no such time.
func TestClearedIsTheCurrentSessionsClear(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "cleared-run")
	hook(t, map[string]any{"hook_event_name": "SessionStart", "source": "startup", "session_id": "root", "transcript_path": "/h/.claude/projects/p/root.jsonl"})
	if c := team(m).Cleared; !c.IsZero() {
		t.Fatalf("cleared at startup = %v", c)
	}
	switchTo := func(source, id string) {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		if err := rawHook(t, `{"hook_event_name":"SessionStart","source":"`+source+`","session_id":"`+id+`","transcript_path":"/h/.claude/projects/p/`+id+`.jsonl"}`); err != nil {
			t.Fatalf("SessionStart(%s): %v", source, err)
		}
	}
	switchTo("clear", "new")
	if c := team(m).Cleared; c.IsZero() || time.Since(c) > time.Minute {
		t.Fatalf("cleared after /clear = %v", c)
	}
	switchTo("resume", "root")
	if c := team(m).Cleared; !c.IsZero() {
		t.Fatalf("cleared after /resume to the old session = %v", c)
	}
}
