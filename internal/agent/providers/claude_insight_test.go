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

// FT68-01: an in-place restart keeps m.ID and m.Created from launch #1 while
// writing a new LaunchID and runtime.Started for launch #2. HookFailure and
// UserHookFailures must reset to runtime.Started (via Refresh -> Load and
// direct Load) without losing resumed conversation entries or subagents, and
// failures after launch #2's runtime.Started must still be reported.
func TestClaudeHookFailureResetsOnInPlaceRestart(t *testing.T) {
	if isolate(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))

	created := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	launch1Started := created.Add(2 * time.Second)
	launch2Started := created.Add(10 * time.Minute)

	dir := t.TempDir()
	path := filepath.Join(dir, "s.jsonl")
	subPath := filepath.Join(dir, "s", "subagents", "agent-sub1.jsonl")
	m1 := model.Manifest{
		Version:       1,
		ID:            "hookfail-restart",
		LaunchID:      "L1",
		Created:       created,
		RootSessionID: "s",
		Transcript:    path,
		CWD:           home,
		Profile:       model.Profile{Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m1); err != nil {
		t.Fatal(err)
	}
	if _, err := LaunchArgs(m1, "/example/bin/argo"); err != nil {
		t.Fatal(err)
	}
	argo := "'/example/bin/argo' hook"

	writeLines(t, path,
		claudePrompt(launch1Started.Add(5*time.Second).Format(time.RFC3339Nano), "first prompt"),
		claudeAssistant(launch1Started.Add(6*time.Second).Format(time.RFC3339Nano), "end_turn", object{"type": "text", "text": "first answer"}),
	)
	appendFile(t, path,
		hookErrorRecord(launch1Started.Add(10*time.Second), "UserPromptSubmit", argo, "launch1 argo fail")+
			hookErrorRecord(launch1Started.Add(11*time.Second), "Stop", "~/.orca/hook.sh", "launch1 user fail"),
	)
	writeLines(t, subPath,
		object{
			"type":        "assistant",
			"isSidechain": true,
			"agentId":     "sub1",
			"timestamp":   launch1Started.Add(12 * time.Second).Format(time.RFC3339Nano),
			"uuid":        "sub1-m1",
			"message": object{
				"id":          "sub1-msg",
				"role":        "assistant",
				"stop_reason": "end_turn",
				"content":     []any{object{"type": "text", "text": "subagent work"}},
			},
		},
	)
	appendFile(t, subPath,
		hookErrorRecord(launch1Started.Add(13*time.Second), "Stop", "~/.orca/hook.sh", "launch1 sub user fail")+
			hookErrorRecord(launch1Started.Add(14*time.Second), "SubagentStop", argo, "launch1 sub argo fail"),
	)

	// Launch #1 before runtime.json exists uses m.Created as hookSince; once
	// runtime.json appears with Started > m.Created, Refresh signals rebuild once
	// and Load picks up runtime.Started.
	var loader Loader
	s0 := loader.Load(m1)
	if s0.HookFailure == nil || s0.UserHookFailures != 2 {
		t.Fatalf("pre-runtime load = %+v, user=%d", s0.HookFailure, s0.UserHookFailures)
	}
	if err := store.Write(m1.ID, "runtime.json", model.Runtime{
		LaunchID: "L1",
		PID:      101,
		Started:  launch1Started,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := loader.Refresh(m1); ok {
		t.Fatal("Refresh must request rebuild when runtime.Started advances hookSince beyond m.Created")
	}
	s1 := loader.Load(m1)
	if s1.HookFailure == nil || s1.HookFailure.Event != "SubagentStop" || !s1.HookFailure.At.Equal(launch1Started.Add(14*time.Second)) || s1.UserHookFailures != 2 {
		t.Fatalf("launch #1 hook failure = %+v, user = %d", s1.HookFailure, s1.UserHookFailures)
	}
	if _, ok := loader.Refresh(m1); !ok {
		t.Fatal("steady-state Refresh on launch #1 unexpectedly requested rebuild")
	}

	// Simulate in-place restart: same m.ID and m.Created, new LaunchID and
	// runtime.Started (without an intermediate exited poll).
	m2 := m1
	m2.LaunchID = "L2"
	if err := store.Promote(m2); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(m2.ID, "runtime.json", model.Runtime{
		LaunchID: "L2",
		PID:      202,
		Started:  launch2Started,
	}); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 2; i++ {
		if _, ok := loader.Refresh(m2); ok {
			t.Fatalf("Refresh #%d after in-place restart must signal rebuild instead of reusing launch #1 hook state", i+1)
		}
	}

	checkCleanRestart := func(label string, s model.Snapshot) {
		t.Helper()
		if s.HookFailure != nil || s.UserHookFailures != 0 {
			t.Fatalf("%s: stale launch #1 hook failures leaked: hook=%+v user=%d", label, s.HookFailure, s.UserHookFailures)
		}
		if len(s.Agents) == 0 || len(s.Agents[0].UserTurns) != 1 || s.Agents[0].UserTurns[0].Text != "first prompt" {
			t.Fatalf("%s: lead user turns lost across restart: %+v", label, s.Agents)
		}
		foundAnswer := false
		for _, e := range s.Agents[0].Entries {
			if e.Role == "assistant" && strings.Contains(e.Text, "first answer") {
				foundAnswer = true
				break
			}
		}
		if !foundAnswer {
			t.Fatalf("%s: lead assistant entry lost across restart: %+v", label, s.Agents[0].Entries)
		}
		sub := agentOf(s, "sub1")
		if sub == nil || sub.Reply != "subagent work" {
			t.Fatalf("%s: subagent lost across restart: %+v", label, sub)
		}
	}

	s2 := loader.Load(m2)
	checkCleanRestart("rebuilt Load", s2)
	checkCleanRestart("direct Load", Load(m2))

	if s2Ref, ok := loader.Refresh(m2); !ok {
		t.Fatal("steady-state Refresh after launch #2 rebuild unexpectedly requested rebuild")
	} else {
		checkCleanRestart("steady Refresh", s2Ref)
	}

	// Subsequent failures after launch #2's runtime.Started must be reported.
	appendFile(t, path,
		hookErrorRecord(launch2Started.Add(5*time.Second), "Stop", "~/.orca/hook.sh", "launch2 user fail")+
			hookErrorRecord(launch2Started.Add(6*time.Second), "UserPromptSubmit", argo, "launch2 argo fail"),
	)
	checkLaunch2Failures := func(label string, s model.Snapshot) {
		t.Helper()
		h := s.HookFailure
		if h == nil || h.Event != "UserPromptSubmit" || !h.At.Equal(launch2Started.Add(6*time.Second)) || h.Stderr != "launch2 argo fail" || s.UserHookFailures != 1 {
			t.Fatalf("%s: launch #2 failures = %+v, user=%d", label, h, s.UserHookFailures)
		}
	}
	s3, ok := loader.Refresh(m2)
	if !ok {
		t.Fatal("incremental Refresh after launch #2 hook failures unexpectedly requested rebuild")
	}
	checkLaunch2Failures("incremental Refresh", s3)
	checkLaunch2Failures("direct Load after launch #2 failures", Load(m2))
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
