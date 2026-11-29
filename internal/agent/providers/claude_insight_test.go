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
	"loom/internal/agent/store"
)

// hookErrorRecord is Claude Code 2.1.289's record of a failed hook, in the
// shape found in real transcripts (exitCode and durationMs are strings).
// typeFirst puts the record's "type" before "attachment" (real records have
// it after); the prefix filter must keep both.
func hookErrorRecord(at time.Time, event, command, stderr string, typeFirst ...bool) string {
	att, _ := json.Marshal(object{"type": "hook_non_blocking_error", "hookName": event, "toolUseID": "t", "hookEvent": event,
		"stderr": stderr, "stdout": "", "exitCode": "127", "command": command, "durationMs": "37"})
	head := `{"parentUuid":"p","isSidechain":false,"attachment":` + string(att) + `,"type":"attachment"`
	if len(typeFirst) > 0 && typeFirst[0] {
		head = `{"parentUuid":"p","isSidechain":false,"type":"attachment","attachment":` + string(att)
	}
	return head + `,"uuid":"u","timestamp":"` + at.UTC().Format(time.RFC3339Nano) + `","sessionId":"s"}` + "\n"
}

// FT68-01: only this launch's own Argo hook (the command its observer plugin
// registered) becomes hookFailure; the user's hooks are counted; a hook event
// after the failure clears it, a loomd-written event does not.
func TestClaudeHookFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	launched := time.Now().Add(-time.Hour).UTC()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	m := model.Manifest{Version: 1, ID: "hookfail", Created: launched, RootSessionID: "s", Transcript: path, CWD: home, Profile: model.Profile{Engine: "claude", Command: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if _, err := LaunchArgs(m, "/example/bin/argo"); err != nil { // writes the observer plugin
		t.Fatal(err)
	}
	argo := "'/example/bin/argo' hook"
	long := "Failed with non-blocking status code: /bin/sh: 1: argo: not found " + strings.Repeat("找不到", 100)
	write := func(lines ...string) {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, l := range lines {
			if _, err := f.WriteString(l); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(
		hookErrorRecord(launched.Add(-time.Minute), "Stop", argo, "an earlier launch"),
		hookErrorRecord(launched.Add(-time.Minute), "Stop", "~/.orca/hook.sh", "an earlier launch"),
		hookErrorRecord(launched.Add(time.Second), "UserPromptSubmit", "~/.orca/hook.sh", "user hook"),
		hookErrorRecord(launched.Add(2*time.Second), "Stop", "~/.orca/hook.sh", "user hook", true),
		hookErrorRecord(launched.Add(3*time.Second), "UserPromptSubmit", argo, long),
	)
	s := Load(m)
	h := s.HookFailure
	if h == nil || h.Event != "UserPromptSubmit" || !h.At.Equal(launched.Add(3*time.Second)) || s.UserHookFailures != 2 {
		t.Fatalf("hook failure = %+v, user = %d", h, s.UserHookFailures)
	}
	if n := utf8.RuneCountInString(h.Stderr); n != 200 || !utf8.ValidString(h.Stderr) || !strings.HasPrefix(h.Stderr, "Failed with") {
		t.Fatalf("stderr is cut to 200 characters: %d %q", n, h.Stderr)
	}

	if err := markInterrupted(m.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s := Load(m); s.HookFailure == nil {
		t.Fatal("an event argo wrote itself must not count as the hook working")
	}
	t.Setenv("LOOM_RUN_ID", m.ID)
	if err := ReceiveHook(strings.NewReader(`{"hook_event_name":"Stop","session_id":"s"}`)); err != nil {
		t.Fatal(err)
	}
	if s := Load(m); s.HookFailure != nil || s.UserHookFailures != 2 {
		t.Fatalf("a hook event after the failure proves the hook works: %+v %d", s.HookFailure, s.UserHookFailures)
	}
	write(hookErrorRecord(time.Now().Add(time.Second), "Stop", argo, "again", true))
	if s := Load(m); s.HookFailure == nil || s.HookFailure.Event != "Stop" {
		t.Fatalf("a later failure shows again: %+v", s.HookFailure)
	}
}

// FT70-03: a subagent keeps its latest assistant message with text, every
// text record of that one native message joined; tool-only messages and the
// lead do not set it.
func TestClaudeSubagentReply(t *testing.T) {
	at := time.Date(2026, 11, 6, 3, 0, 0, 0, time.UTC)
	rec := func(sec int, id string, blocks ...object) object {
		content := []any{}
		for _, b := range blocks {
			content = append(content, b)
		}
		return object{"type": "assistant", "timestamp": at.Add(time.Duration(sec) * time.Second).Format(time.RFC3339), "uuid": id + "-" + string(rune('a'+sec)),
			"message": object{"id": id, "role": "assistant", "content": content}}
	}
	text := func(s string) object { return object{"type": "text", "text": s} }
	tool := object{"type": "tool_use", "id": "call", "name": "Read", "input": object{"file_path": "/x"}}
	records := []object{
		rec(1, "m1", text("let me look")), rec(2, "m1", tool),
		rec(3, "m2", text("结论 A")), rec(4, "m2", text("\x1b[1m结论 B\x1b[0m")),
		rec(5, "m3", tool),
	}
	for _, parent := range []string{"lead", ""} {
		f := newClaudeFile("")
		a := model.Agent{ID: "sub", ParentID: parent}
		for _, o := range records {
			f.applyRecord(o, &a, nil, map[string]string{}, time.Time{})
		}
		want, wantAt := "结论 A\n\n\x1b[1m结论 B\x1b[0m", at.Add(4*time.Second)
		if parent == "" {
			want, wantAt = "", time.Time{}
		}
		if a.Reply != want || !a.ReplyAt.Equal(wantAt) {
			t.Fatalf("parent %q: reply = %q at %v", parent, a.Reply, a.ReplyAt)
		}
	}
}
