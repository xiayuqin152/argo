package providers

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

// hookRun creates a claude run with a launch id, the environment its hooks
// get, and a snapshot whose lead is that run's root session.
func hookRun(t *testing.T, id string) model.Manifest {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: id, RootSessionID: "root", Profile: model.Profile{Engine: "claude"}, LaunchID: "launch-1"}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", id)
	t.Setenv("LOOM_LAUNCH_ID", "launch-1")
	return m
}

func hook(t *testing.T, payload map[string]any) {
	t.Helper()
	b, _ := json.Marshal(payload)
	if err := ReceiveHook(strings.NewReader(string(b))); err != nil {
		t.Fatal(err)
	}
}

func team(m model.Manifest, agents ...model.Agent) model.Snapshot {
	s := model.Snapshot{Agents: append([]model.Agent{{ID: "root", Status: model.Active}}, agents...)}
	readHooks(m, &s)
	return s
}

func events(t *testing.T, m model.Manifest) []HookEvent {
	t.Helper()
	dir, _ := store.Dir(m.ID)
	h := &hookLog{}
	if err := h.read(filepath.Join(dir, "events.jsonl")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return h.events
}

// Regression: hooks recorded Stop as waiting, so every finished agent was
// counted as 「等你回答」.
func TestStopIsDoneNotWaiting(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "stop-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "Stop", "session_id": "root"})
	s := team(m)
	if s.Agents[0].Status != model.Done {
		t.Fatalf("Stop → %s, want done", s.Agents[0].Status)
	}
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Done || r.Interrupted {
		t.Fatalf("state = %+v", r)
	}
}

func TestPermissionAndQuestionHooksWaitUntilAnswered(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "ask-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "Bash", "tool_input": map[string]any{"command": "rm -rf build"}})
	s := team(m)
	if a := s.Agents[0].Ask; a == nil || a.Kind != "permission" || a.Text != "⚠ 危险：递归删除 · 要执行：rm -rf build" || a.Risk != "destructive" {
		t.Fatalf("ask = %+v", s.Agents[0].Ask)
	}
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Waiting {
		t.Fatalf("PermissionRequest → %s", r.State)
	}
	time.Sleep(2 * time.Millisecond)
	// The next tool call means the user answered.
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Read", "tool_input": map[string]any{"file_path": "/x"}})
	s = team(m)
	if s.Agents[0].Ask != nil || state.Of(s, time.Time{}, time.Now()).State != state.Working {
		t.Fatalf("answered permission still waits: %+v", s.Agents[0].Ask)
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "AskUserQuestion", "tool_input": map[string]any{"questions": []any{map[string]any{"question": "用哪个方案？", "multiSelect": true, "options": []any{map[string]any{"label": "A"}, map[string]any{"label": "B"}}}, map[string]any{"question": "第二问"}}}})
	s = team(m)
	// WF-09: the reply keys depend on multiSelect and the question count.
	if a := s.Agents[0].Ask; a == nil || a.Kind != "question" || a.Text != "用哪个方案？（另有 1 个问题）" || !slices.Equal(a.Options, []string{"A", "B"}) || !a.Multi || a.Questions != 2 {
		t.Fatalf("question = %+v", s.Agents[0].Ask)
	}
	// Review WF-1: the hook path records the preview dialog too.
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "AskUserQuestion", "tool_input": map[string]any{"questions": []any{map[string]any{"question": "看哪个样式？", "options": []any{map[string]any{"label": "A", "preview": "a"}, map[string]any{"label": "B", "preview": "b"}}}}}})
	if a := team(m).Agents[0].Ask; a == nil || a.Text != "看哪个样式？" || !a.Preview || a.Multi {
		t.Fatalf("preview question = %+v", a)
	}
	if state.Of(s, time.Time{}, time.Now()).State != state.Waiting {
		t.Fatal("AskUserQuestion is not waiting")
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "Notification", "session_id": "root", "notification_type": "permission_prompt", "message": "Claude needs your permission to use Bash"})
	if s = team(m); state.Of(s, time.Time{}, time.Now()).State != state.Waiting {
		t.Fatal("Notification(permission) is not waiting")
	}
}

// FT4-01, the order Claude Code 2.1.289 sends (perm_detail probe):
// PreToolUse with the call id, PermissionRequest with tool_input and cwd but
// no id, and ~6 s later a Notification that only says "Claude needs your
// permission". The notification must not replace the request's text.
func TestPermissionTextSurvivesItsNotification(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "perm-detail")
	cwd := t.TempDir()
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "toolu_1", "tool_input": map[string]any{"command": "git push --force origin feat/x"}})
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "cwd": cwd, "permission_mode": "default", "tool_name": "Bash",
		"tool_input":             map[string]any{"command": "git push --force origin feat/x", "description": "Force push branch"},
		"permission_suggestions": []any{map[string]any{"type": "addRules", "behavior": "allow", "destination": "localSettings"}}})
	asked := team(m).Agents[0].Ask
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "Notification", "session_id": "root", "notification_type": "permission_prompt", "message": "Claude needs your permission"})
	want := "⚠ 危险：强制推送 · 要执行：git push --force origin feat/x"
	s := team(m)
	// The same request keeps its time, so its question identity (and the Mac
	// notification) does not change when the notification arrives.
	if a := s.Agents[0].Ask; a == nil || asked == nil || !a.At.Equal(asked.At) || a.Kind != "permission" || a.Text != want || a.Risk != "destructive" || state.Of(s, time.Time{}, time.Now()).State != state.Waiting {
		t.Fatalf("ask = %+v", a)
	}
	// Approved: the next request is another call; its text replaces the first.
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "PostToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "toolu_1"})
	if a := team(m).Agents[0].Ask; a != nil {
		t.Fatalf("answered request still waits: %+v", a)
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "cwd": cwd, "tool_name": "Write", "tool_input": map[string]any{"file_path": filepath.Join(cwd, "a.go"), "content": "x"}})
	if a := team(m).Agents[0].Ask; a == nil || a.Text != "要写入：a.go" || a.Risk != "" {
		t.Fatalf("second request = %+v", a)
	}
}

// Without a PermissionRequest hook (older Claude Code) the notification is
// the request; it says what the open call does, in Chinese.
func TestPermissionNotificationAloneNamesTheOpenCall(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "perm-notice")
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "Bash", "tool_use_id": "toolu_1", "tool_input": map[string]any{"command": "go test ./internal/x"}})
	hook(t, map[string]any{"hook_event_name": "Notification", "session_id": "root", "notification_type": "permission_prompt", "message": "Claude needs your permission to use Bash"})
	if a := team(m).Agents[0].Ask; a == nil || a.Kind != "permission" || a.Text != "等你批准：跑测试 ./internal/x" {
		t.Fatalf("ask = %+v", a)
	}
	for message, want := range map[string]string{
		"Claude needs your permission to use Bash": "等你批准使用 Bash",
		"Claude needs your permission":             "等你批准权限",
		"Worker x needs approval":                  "Worker x needs approval",
	} {
		if got := notificationText(&model.Agent{}, message); got != want {
			t.Errorf("notificationText(%q) = %q, want %q", message, got, want)
		}
	}
}

func TestStopFailureIsUpstreamError(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "fail-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": "root", "error": "rate_limit", "error_details": "429 Too Many Requests"})
	s := team(m)
	r := state.Of(s, time.Time{}, time.Now())
	if r.State != state.Error || !r.Upstream || state.Text(r) != "上游出错" {
		t.Fatalf("StopFailure → %+v %q", r, state.Text(r))
	}
	if !strings.Contains(s.Agents[0].Entries[len(s.Agents[0].Entries)-1].Text, "429") {
		t.Fatalf("error entry: %+v", s.Agents[0].Entries)
	}
	// A new prompt starts over.
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	if s = team(m); s.Agents[0].Upstream || state.Of(s, time.Time{}, time.Now()).State != state.Working {
		t.Fatalf("after a new prompt: %+v", s.Agents[0])
	}
}

func TestStopFailureClassifiesOnlyServiceErrorsAsUpstream(t *testing.T) {
	if isolate(t) {
		return
	}
	cases := []struct {
		kind     string
		upstream bool
	}{
		{"rate_limit", true}, {"overloaded", true}, {"server_error", true}, {"unknown", true},
		{"authentication_failed", false}, {"billing_error", false}, {"invalid_request", false},
		{"model_not_found", false}, {"max_output_tokens", false},
	}
	for i, tc := range cases {
		m := hookRun(t, fmt.Sprintf("fail-%d", i))
		hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
		hook(t, map[string]any{"hook_event_name": "StopFailure", "session_id": "root", "error": tc.kind, "error_details": "detail-" + tc.kind})
		s := team(m)
		r := state.Of(s, time.Time{}, time.Now())
		want := "出错"
		if tc.upstream {
			want = "上游出错"
		}
		if tc.kind == "model_not_found" {
			want = "模型不可用" // FT100-02: says why
		}
		if r.State != state.Error || r.Upstream != tc.upstream || state.Text(r) != want {
			t.Fatalf("%s → %+v %q", tc.kind, r, state.Text(r))
		}
		entries := s.Agents[0].Entries
		if len(entries) == 0 || !strings.Contains(entries[len(entries)-1].Text, tc.kind) {
			t.Fatalf("%s: the reason is missing from the error entry: %+v", tc.kind, entries)
		}
	}
}

func TestLaunchFenceDropsOtherLaunchesAndSessionStartSources(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "fence-run")
	t.Setenv("LOOM_LAUNCH_ID", "launch-0") // an earlier start of the CLI
	hook(t, map[string]any{"hook_event_name": "Stop", "session_id": "root"})
	t.Setenv("LOOM_LAUNCH_ID", "")
	hook(t, map[string]any{"hook_event_name": "Stop", "session_id": "root"})
	if got := events(t, m); len(got) != 0 {
		t.Fatalf("events of another launch were kept: %+v", got)
	}
	t.Setenv("LOOM_LAUNCH_ID", "launch-1")
	transcript := filepath.Join(t.TempDir(), "root.jsonl")
	hook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "transcript_path": transcript, "source": "compact"})
	dir, _ := store.Dir(m.ID)
	if _, err := os.Stat(filepath.Join(dir, "binding.json")); !os.IsNotExist(err) {
		t.Fatal("SessionStart(compact) bound the session")
	}
	for _, source := range []string{"startup", "resume", "clear"} {
		hook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "transcript_path": transcript, "source": source})
	}
	if got := events(t, m); len(got) != 3 {
		t.Fatalf("SessionStart events = %d, want 3", len(got))
	}
	var b Binding
	if store.Read(m.ID, "binding.json", &b) != nil || b.Transcript != transcript {
		t.Fatalf("binding = %+v", b)
	}
	// Runs from before launch ids accept every event.
	old := model.Manifest{ID: "old-run", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(old); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_RUN_ID", old.ID)
	hook(t, map[string]any{"hook_event_name": "Stop", "session_id": "root"})
	if len(events(t, old)) != 1 {
		t.Fatal("a run without launch id dropped its events")
	}
}

func TestObserverRegistersV126Hooks(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "v126-hooks")
	if _, err := LaunchArgs(m, "/example/bin/argo"); err != nil {
		t.Fatal(err)
	}
	dir, _ := store.Dir(m.ID)
	var cfg struct {
		Hooks map[string]any `json:"hooks"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "observer", "hooks", "hooks.json"))
	if err != nil || json.Unmarshal(b, &cfg) != nil {
		t.Fatal(err)
	}
	for _, e := range []string{"PreCompact", "PostCompact", "SessionEnd", "CwdChanged", "PermissionDenied", "Elicitation", "TaskCreated", "TeammateIdle"} {
		if cfg.Hooks[e] == nil {
			t.Fatalf("observer does not register %s: %s", e, b)
		}
	}
}

func TestCompactionHooksShowCompacting(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "compact-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	before := time.Now().Add(-time.Second)
	hook(t, map[string]any{"hook_event_name": "PreCompact", "session_id": "root", "trigger": "auto"})
	after := time.Now().Add(time.Second)
	s := team(m)
	if !s.Agents[0].Compacting {
		t.Fatal("PreCompact did not mark the agent compacting")
	}
	if s.Agents[0].CompactingAt.IsZero() || s.Agents[0].CompactingAt.Before(before) || s.Agents[0].CompactingAt.After(after) {
		t.Fatalf("PreCompact CompactingAt = %v, want within [%v, %v]", s.Agents[0].CompactingAt, before, after)
	}
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Working {
		t.Fatalf("compacting state = %+v", r)
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "PostCompact", "session_id": "root", "trigger": "auto"})
	s = team(m)
	if s.Agents[0].Compacting || !s.Agents[0].CompactingAt.IsZero() {
		t.Fatalf("PostCompact left compacting=%v compactingAt=%v", s.Agents[0].Compacting, s.Agents[0].CompactingAt)
	}
}

func TestCompactingAtFoldAndTailReplay(t *testing.T) {
	if isolate(t) {
		return
	}
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	runSeq := func(t *testing.T, name string, events []HookEvent) model.Snapshot {
		t.Helper()
		m := hookRun(t, "compact-"+name)
		dir, err := store.Dir(m.ID)
		if err != nil {
			t.Fatal(err)
		}
		var buf strings.Builder
		for _, ev := range events {
			raw, err := json.Marshal(ev)
			if err != nil {
				t.Fatal(err)
			}
			buf.Write(raw)
			buf.WriteByte('\n')
		}
		if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(buf.String()), 0o600); err != nil {
			t.Fatal(err)
		}
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base}}}
		}
		sCompact := makeSnap()
		hlCompact := &hookLog{compactOnly: true}
		readHooksWith(m, &sCompact, hlCompact, nil)

		sFull := makeSnap()
		hlFull := &hookLog{replayUnordered: true}
		readHooksWith(m, &sFull, hlFull, nil)

		if !reflect.DeepEqual(sCompact, sFull) {
			t.Fatalf("%s: compactOnly diverged from full replay:\ncompact=%+v\nfull=%+v", name, sCompact.Agents, sFull.Agents)
		}
		return sCompact
	}

	// 1. Tail-replayed PreCompact sets Compacting and CompactingAt == e.Received.
	s := runSeq(t, "tail-precompact", []HookEvent{
		{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
		{Received: at(10), Event: "PreCompact", SessionID: "root"},
	})
	if !s.Agents[0].Compacting || !s.Agents[0].CompactingAt.Equal(at(10)) {
		t.Fatalf("tail PreCompact = (%v, %v), want (true, %v)", s.Agents[0].Compacting, s.Agents[0].CompactingAt, at(10))
	}

	// 2. Folded PreCompact (folded by later UserPromptSubmit) preserves Compacting & CompactingAt.
	s = runSeq(t, "folded-precompact", []HookEvent{
		{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
		{Received: at(10), Event: "PreCompact", SessionID: "root"},
		{Received: at(12), Event: "UserPromptSubmit", SessionID: "root"},
	})
	if !s.Agents[0].Compacting || !s.Agents[0].CompactingAt.Equal(at(10)) {
		t.Fatalf("folded PreCompact = (%v, %v), want (true, %v)", s.Agents[0].Compacting, s.Agents[0].CompactingAt, at(10))
	}

	// 3. Clearing events (both tail-replayed and folded by a subsequent UserPromptSubmit).
	clearCases := []struct {
		name  string
		event HookEvent
	}{
		{"postcompact", HookEvent{Received: at(15), Event: "PostCompact", SessionID: "root"}},
		{"stop", HookEvent{Received: at(15), Event: "Stop", SessionID: "root"}},
		{"stopfailure", HookEvent{Received: at(15), Event: "StopFailure", SessionID: "root", Error: "rate_limit"}},
		{"sessionstart-compact", HookEvent{Received: at(15), Event: "SessionStart", SessionID: "root", Source: "compact"}},
		{"sessionstart-clear", HookEvent{Received: at(15), Event: "SessionStart", SessionID: "root", Source: "clear"}},
		{"sessionstart-startup", HookEvent{Received: at(15), Event: "SessionStart", SessionID: "root", Source: "startup"}},
		{"sessionstart-resume", HookEvent{Received: at(15), Event: "SessionStart", SessionID: "root", Source: "resume"}},
		{"sessionstart-fork", HookEvent{Received: at(15), Event: "SessionStart", SessionID: "root", Source: "fork"}},
		{"pretooluse", HookEvent{Received: at(15), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "u1"}},
		{"posttooluse", HookEvent{Received: at(15), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "u1"}},
		{"posttoolusefailure", HookEvent{Received: at(15), Event: "PostToolUseFailure", SessionID: "root", Tool: "Read", ToolUseID: "u1"}},
		{"permissiondenied", HookEvent{Received: at(15), Event: "PermissionDenied", SessionID: "root", Tool: "Bash", ToolUseID: "u1"}},
		{"sessionend", HookEvent{Received: at(15), Event: "SessionEnd", SessionID: "root"}},
		{"interrupted", HookEvent{Received: at(15), Event: interruptedEvent, SessionID: "root"}},
	}
	for _, tc := range clearCases {
		t.Run("tail-"+tc.name, func(t *testing.T) {
			got := runSeq(t, "tail-"+tc.name, []HookEvent{
				{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: at(10), Event: "PreCompact", SessionID: "root"},
				tc.event,
			})
			if got.Agents[0].Compacting || !got.Agents[0].CompactingAt.IsZero() {
				t.Fatalf("tail %s left (%v, %v)", tc.name, got.Agents[0].Compacting, got.Agents[0].CompactingAt)
			}
		})
		t.Run("folded-"+tc.name, func(t *testing.T) {
			got := runSeq(t, "folded-"+tc.name, []HookEvent{
				{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: at(10), Event: "PreCompact", SessionID: "root"},
				tc.event,
				{Received: at(20), Event: "UserPromptSubmit", SessionID: "root"},
			})
			if got.Agents[0].Compacting || !got.Agents[0].CompactingAt.IsZero() {
				t.Fatalf("folded %s left (%v, %v)", tc.name, got.Agents[0].Compacting, got.Agents[0].CompactingAt)
			}
		})
	}

	// 4. PreCompact + PreToolUse + PostToolUse fast-fold ordering equivalence.
	for _, tc := range []struct {
		name   string
		events []HookEvent
	}{
		{
			"precompact-then-tool-pair",
			[]HookEvent{
				{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: at(5), Event: "PreCompact", SessionID: "root"},
				{Received: at(6), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "t1"},
				{Received: at(7), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "t1"},
			},
		},
		{
			"pretool-then-precompact-then-posttool",
			[]HookEvent{
				{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: at(5), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "t1"},
				{Received: at(6), Event: "PreCompact", SessionID: "root"},
				{Received: at(7), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "t1"},
			},
		},
		{
			"folded-precompact-then-tool-pair",
			[]HookEvent{
				{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: at(5), Event: "PreCompact", SessionID: "root"},
				{Received: at(6), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: at(7), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "t1"},
				{Received: at(8), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "t1"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runSeq(t, tc.name, tc.events)
			if got.Agents[0].Compacting || !got.Agents[0].CompactingAt.IsZero() {
				t.Fatalf("%s left (%v, %v)", tc.name, got.Agents[0].Compacting, got.Agents[0].CompactingAt)
			}
		})
	}

	// 5. SubagentStop clears Compacting and CompactingAt in both tail replay and folded replay.
	for _, tc := range []struct {
		name       string
		events     []HookEvent
		wantStatus model.Status
	}{
		{
			"subagent-tail-stop",
			[]HookEvent{
				{Received: at(1), Event: "SubagentStart", SessionID: "root", AgentID: "sub1", AgentType: "worker"},
				{Received: at(10), Event: "PreCompact", SessionID: "root", AgentID: "sub1"},
				{Received: at(15), Event: "SubagentStop", SessionID: "root", AgentID: "sub1"},
			},
			model.Done,
		},
		{
			"subagent-folded-stop-prompt",
			[]HookEvent{
				{Received: at(1), Event: "SubagentStart", SessionID: "root", AgentID: "sub1", AgentType: "worker"},
				{Received: at(10), Event: "PreCompact", SessionID: "root", AgentID: "sub1"},
				{Received: at(15), Event: "SubagentStop", SessionID: "root", AgentID: "sub1"},
				{Received: at(20), Event: "UserPromptSubmit", SessionID: "root", AgentID: "sub1"},
			},
			model.Active,
		},
		{
			"subagent-folded-stop-restart",
			[]HookEvent{
				{Received: at(1), Event: "SubagentStart", SessionID: "root", AgentID: "sub1", AgentType: "worker"},
				{Received: at(10), Event: "PreCompact", SessionID: "root", AgentID: "sub1"},
				{Received: at(15), Event: "SubagentStop", SessionID: "root", AgentID: "sub1"},
				{Received: at(20), Event: "SubagentStart", SessionID: "root", AgentID: "sub1", AgentType: "worker"},
				{Received: at(25), Event: "SubagentStop", SessionID: "root", AgentID: "sub1"},
			},
			model.Done,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runSeq(t, tc.name, tc.events)
			sub := agentByID(&got, "sub1")
			if sub == nil {
				t.Fatalf("%s: sub1 missing from snapshot", tc.name)
			}
			if sub.Status != tc.wantStatus || sub.Compacting || !sub.CompactingAt.IsZero() {
				t.Fatalf("%s: sub1 = (status=%s compacting=%v compactingAt=%v), want (status=%s compacting=false zero)",
					tc.name, sub.Status, sub.Compacting, sub.CompactingAt, tc.wantStatus)
			}
		})
	}

	// 6. settleBeforeLaunch clears pre-launch and zero-timestamp Compacting/CompactingAt,
	// while keeping post-launch compaction intact.
	snap := model.Snapshot{
		Agents: []model.Agent{
			{ID: "root", Status: model.Active, StatusAt: at(5), Compacting: true, CompactingAt: at(6)},
			{ID: "wf-member", Status: model.Waiting, StatusAt: at(5), Workflow: "wf_1", Compacting: true, CompactingAt: at(6)},
			{ID: "done-zero-ts", Status: model.Done, StatusAt: at(5), Compacting: true},
			{ID: "done-prelaunch", Status: model.Done, StatusAt: at(5), Compacting: true, CompactingAt: at(6)},
			{ID: "active-postlaunch", Status: model.Active, StatusAt: at(11), Compacting: true, CompactingAt: at(12)},
		},
		Workflows: []model.Workflow{{ID: "wf_1", Status: model.WorkflowRunning, Started: at(1), Updated: at(5)}},
	}
	settleBeforeLaunch(&snap, at(10))
	for _, a := range snap.Agents {
		if a.ID == "active-postlaunch" {
			if !a.Compacting || !a.CompactingAt.Equal(at(12)) {
				t.Fatalf("settleBeforeLaunch cleared post-launch %s: compacting=%v compactingAt=%v", a.ID, a.Compacting, a.CompactingAt)
			}
			continue
		}
		if a.Compacting || !a.CompactingAt.IsZero() {
			t.Fatalf("settleBeforeLaunch left %s compacting=%v compactingAt=%v", a.ID, a.Compacting, a.CompactingAt)
		}
	}
}

func TestSessionStartCompactAndForkClearCompacting(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("compact-wire-clears-without-binding", func(t *testing.T) {
		m := hookRun(t, "compact-wire")
		transcript := filepath.Join(t.TempDir(), "projects", "proj", "root.jsonl")
		hook(t, map[string]any{"hook_event_name": "PreCompact", "session_id": "root", "trigger": "auto"})
		if s := team(m); !s.Agents[0].Compacting || s.Agents[0].CompactingAt.IsZero() {
			t.Fatalf("PreCompact = (%v, %v), want compacting", s.Agents[0].Compacting, s.Agents[0].CompactingAt)
		}
		time.Sleep(2 * time.Millisecond)
		hook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "transcript_path": transcript, "source": "compact"})
		s := team(m)
		if s.Agents[0].Compacting || !s.Agents[0].CompactingAt.IsZero() {
			t.Fatalf("SessionStart(compact) left (%v, %v)", s.Agents[0].Compacting, s.Agents[0].CompactingAt)
		}
		dir, _ := store.Dir(m.ID)
		if _, err := os.Stat(filepath.Join(dir, "binding.json")); !os.IsNotExist(err) {
			t.Fatalf("SessionStart(compact) created binding.json: err=%v", err)
		}
		evs := events(t, m)
		if len(evs) != 2 || evs[1].Event != "PostCompact" || evs[1].Transcript != "" || evs[1].Source != "" {
			t.Fatalf("normalized events = %+v, want [PreCompact, PostCompact(empty transcript/source)]", evs)
		}
	})

	t.Run("compact-fallback-recordHook-clears-without-binding", func(t *testing.T) {
		m := hookRun(t, "compact-fallback")
		transcript := filepath.Join(t.TempDir(), "projects", "proj", "root.jsonl")
		hook(t, map[string]any{"hook_event_name": "PreCompact", "session_id": "root", "trigger": "auto"})
		time.Sleep(2 * time.Millisecond)
		// Non-string message triggers json.UnmarshalTypeError -> recordHook fallback.
		hook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "transcript_path": transcript, "source": "compact", "message": 123})
		s := team(m)
		if s.Agents[0].Compacting || !s.Agents[0].CompactingAt.IsZero() {
			t.Fatalf("fallback SessionStart(compact) left (%v, %v)", s.Agents[0].Compacting, s.Agents[0].CompactingAt)
		}
		dir, _ := store.Dir(m.ID)
		if _, err := os.Stat(filepath.Join(dir, "binding.json")); !os.IsNotExist(err) {
			t.Fatalf("fallback SessionStart(compact) created binding.json: err=%v", err)
		}
		evs := events(t, m)
		if len(evs) != 2 || evs[1].Event != "PostCompact" || evs[1].Transcript != "" {
			t.Fatalf("fallback normalized events = %+v", evs)
		}
	})

	t.Run("compact-fallback-unopened-run-dropped", func(t *testing.T) {
		m := hookRun(t, "compact-unopened-fallback")
		transcript := filepath.Join(t.TempDir(), "projects", "proj", "root.jsonl")
		hook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "root", "transcript_path": transcript, "source": "compact", "message": 123})
		dir, _ := store.Dir(m.ID)
		if _, err := os.Stat(filepath.Join(dir, "events.jsonl")); !os.IsNotExist(err) {
			t.Fatalf("unopened fallback SessionStart(compact) created events.jsonl: err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "binding.json")); !os.IsNotExist(err) {
			t.Fatalf("unopened fallback SessionStart(compact) created binding.json: err=%v", err)
		}
	})

	t.Run("fork-switches-binding-and-clears-compacting", func(t *testing.T) {
		m := hookRun(t, "fork-clears-compact")
		t.Setenv("HOME", t.TempDir())
		projDir := filepath.Join(t.TempDir(), "projects", "proj")
		if err := os.MkdirAll(projDir, 0o700); err != nil {
			t.Fatal(err)
		}
		forkedTx := filepath.Join(projDir, "forked.jsonl")
		if err := os.WriteFile(forkedTx, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
		hook(t, map[string]any{"hook_event_name": "PreCompact", "session_id": "root", "trigger": "manual"})
		if s := team(m); !s.Agents[0].Compacting || s.Agents[0].CompactingAt.IsZero() {
			t.Fatalf("PreCompact = (%v, %v), want compacting", s.Agents[0].Compacting, s.Agents[0].CompactingAt)
		}
		time.Sleep(2 * time.Millisecond)
		hook(t, map[string]any{"hook_event_name": "SessionStart", "session_id": "forked", "transcript_path": forkedTx, "source": "fork"})
		var b Binding
		if err := store.Read(m.ID, "binding.json", &b); err != nil {
			t.Fatalf("reading binding.json after fork: %v", err)
		}
		if b.SessionID != "forked" || b.Transcript != forkedTx {
			t.Fatalf("binding after fork = %+v, want {SessionID:forked Transcript:%s}", b, forkedTx)
		}
		s := team(m)
		if s.Agents[0].Compacting || !s.Agents[0].CompactingAt.IsZero() {
			t.Fatalf("SessionStart(fork) left (%v, %v)", s.Agents[0].Compacting, s.Agents[0].CompactingAt)
		}
	})
}

func TestEndedProcessClearsCompacting(t *testing.T) {
	if isolate(t) {
		return
	}
	base := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	started := base
	exitAt := base.Add(30 * time.Second)
	code0 := 0
	code1 := 1

	cases := []struct {
		name           string
		leadEvents     []HookEvent
		exitCode       *int
		endReason      string
		wantLeadStatus model.Status
	}{
		{
			name: "nonzero-crash-during-compaction",
			leadEvents: []HookEvent{
				{Received: started.Add(1 * time.Second), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: started.Add(2 * time.Second), Event: "SubagentStart", SessionID: "root", AgentID: "w1", AgentType: "worker"},
				{Received: started.Add(3 * time.Second), Event: "PreCompact", SessionID: "root"},
				{Received: started.Add(4 * time.Second), Event: "PreCompact", SessionID: "root", AgentID: "w1"},
			},
			exitCode:       &code1,
			endReason:      model.EndExit,
			wantLeadStatus: model.Failed,
		},
		{
			name: "oom-during-compaction",
			leadEvents: []HookEvent{
				{Received: started.Add(1 * time.Second), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: started.Add(2 * time.Second), Event: "SubagentStart", SessionID: "root", AgentID: "w1", AgentType: "worker"},
				{Received: started.Add(3 * time.Second), Event: "PreCompact", SessionID: "root"},
				{Received: started.Add(4 * time.Second), Event: "PreCompact", SessionID: "root", AgentID: "w1"},
			},
			exitCode:       nil,
			endReason:      model.EndOOM,
			wantLeadStatus: model.Stopped,
		},
		{
			name: "clean-exit-after-idle-precompact",
			leadEvents: []HookEvent{
				{Received: started.Add(1 * time.Second), Event: "UserPromptSubmit", SessionID: "root"},
				{Received: started.Add(2 * time.Second), Event: "Stop", SessionID: "root"},
				{Received: started.Add(3 * time.Second), Event: "SubagentStart", SessionID: "root", AgentID: "w1", AgentType: "worker"},
				{Received: started.Add(4 * time.Second), Event: "PreCompact", SessionID: "root"},
				{Received: started.Add(5 * time.Second), Event: "PreCompact", SessionID: "root", AgentID: "w1"},
			},
			exitCode:       &code0,
			endReason:      model.EndExit,
			wantLeadStatus: model.Complete,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			m := hookRun(t, "ended-"+tc.name)
			writeHookEvents(t, m, tc.leadEvents...)
			rt := model.Runtime{
				LaunchID:  m.LaunchID,
				PID:       1,
				Started:   started,
				Exited:    &exitAt,
				ExitCode:  tc.exitCode,
				EndReason: tc.endReason,
			}
			if err := store.Write(m.ID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
			s := Load(m)
			if !s.ProcessExited {
				t.Fatal("expected ProcessExited=true")
			}
			if s.Agents[0].Status != tc.wantLeadStatus || !s.Agents[0].Status.Ended() {
				t.Fatalf("lead status = %s, want %s", s.Agents[0].Status, tc.wantLeadStatus)
			}
			if s.Agents[0].Compacting || !s.Agents[0].CompactingAt.IsZero() {
				t.Fatalf("ended lead kept compacting=%v compactingAt=%v", s.Agents[0].Compacting, s.Agents[0].CompactingAt)
			}
			sub := agentByID(&s, "w1")
			if sub == nil || sub.Status != model.Stopped || !sub.Status.Ended() {
				t.Fatalf("subagent w1 = %+v, want Stopped", sub)
			}
			if sub.Compacting || !sub.CompactingAt.IsZero() {
				t.Fatalf("ended subagent kept compacting=%v compactingAt=%v", sub.Compacting, sub.CompactingAt)
			}
		})
	}
}

func TestSessionEndEndsTheWholeRun(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "end-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "SubagentStart", "session_id": "root", "agent_id": "w1", "agent_type": "worker"})
	hook(t, map[string]any{"hook_event_name": "SessionEnd", "session_id": "root", "reason": "prompt_input_exit"})
	s := team(m)
	for _, a := range s.Agents {
		if a.Status != model.Done {
			t.Fatalf("%s = %s after SessionEnd", a.ID, a.Status)
		}
	}
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Done || r.Interrupted {
		t.Fatalf("SessionEnd → %+v", r)
	}
}

func TestCwdChangedUpdatesAgentCwd(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "cwd-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "CwdChanged", "session_id": "root", "old_cwd": "/repo", "new_cwd": "/repo/sub"})
	s := team(m)
	if s.Agents[0].Cwd != "/repo/sub" {
		t.Fatalf("cwd = %q", s.Agents[0].Cwd)
	}
}

func TestElicitationWaitsForUser(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "elicit-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "Elicitation", "session_id": "root", "mcp_server_name": "db", "message": "连接哪个数据库？"})
	s := team(m)
	if a := s.Agents[0].Ask; a == nil || a.Kind != "question" || a.Text != "连接哪个数据库？" {
		t.Fatalf("elicitation ask = %+v", s.Agents[0].Ask)
	}
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Waiting {
		t.Fatalf("Elicitation → %s", r.State)
	}
}

func TestObserverRegistersStateHooksAndNeverTouchesUserSettings(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "plugin-run")
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	settings := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settings, []byte(`{"hooks":{"Stop":[]},"model":"user-choice"}`), 0600); err != nil {
		t.Fatal(err)
	}
	sum := func() string {
		b, err := os.ReadFile(settings)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(b))
	}
	before := sum()
	args, err := LaunchArgs(m, "/example/bin/argo")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range []string{"SessionStart", "UserPromptSubmit", "PreToolUse", "PermissionRequest", "Stop", "StopFailure"} {
		hook(t, map[string]any{"hook_event_name": e, "session_id": "root", "source": "startup"})
	}
	if sum() != before {
		t.Fatal("~/.claude/settings.json changed")
	}
	if slices.Contains(args, "--settings") || !slices.Contains(args, "--plugin-dir") {
		t.Fatalf("args = %q", args)
	}
	dir, _ := store.Dir(m.ID)
	var cfg struct {
		Hooks map[string]any `json:"hooks"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "observer", "hooks", "hooks.json"))
	if err != nil || json.Unmarshal(b, &cfg) != nil {
		t.Fatal(err)
	}
	for _, e := range []string{"PermissionRequest", "PreToolUse", "StopFailure", "Stop", "Notification", "SessionStart"} {
		if cfg.Hooks[e] == nil {
			t.Fatalf("observer does not register %s: %s", e, b)
		}
	}
}

func TestInterruptedEvidenceSettlesTheWholeRun(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "int-run")
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "SubagentStart", "session_id": "root", "agent_id": "w1", "agent_type": "worker"})
	hook(t, map[string]any{"hook_event_name": "SubagentStart", "session_id": "root", "agent_id": "w2", "agent_type": "worker"})
	hook(t, map[string]any{"hook_event_name": "SubagentStop", "session_id": "root", "agent_id": "w2"})
	if s := team(m); state.Of(s, time.Time{}, time.Now()).State != state.Working {
		t.Fatal("not working before the interruption")
	}
	time.Sleep(2 * time.Millisecond)
	if err := MarkInterrupted(m.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	s := team(m)
	for _, a := range s.Agents {
		if a.Status != model.Done {
			t.Fatalf("%s = %s after interruption", a.ID, a.Status)
		}
	}
	if !s.Agents[0].Interrupted || !agentByID(&s, "w1").Interrupted || agentByID(&s, "w2").Interrupted {
		t.Fatalf("interrupted marks: %+v", s.Agents)
	}
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Done || !r.Interrupted || state.Text(r) != "已中断" {
		t.Fatalf("state = %+v", r)
	}
	if err := MarkInterrupted("20990101-000000-deadbeef", time.Now()); err == nil {
		t.Fatal("interrupting an unknown run succeeded")
	}
	// The reserved event cannot come from a hook.
	b, _ := json.Marshal(map[string]any{"hook_event_name": interruptedEvent})
	if ReceiveHook(strings.NewReader(string(b))) == nil {
		t.Fatal("a hook forged the interruption event")
	}
}

func TestQuietMemberLetsTheLeadFallBack(t *testing.T) {
	t.Parallel()
	now := time.Now()
	lead := model.Agent{ID: "root", Status: model.Done, StatusAt: now.Add(-10 * time.Minute)}
	busy := model.Agent{ID: "w", ParentID: "root", Status: model.Active, StatusAt: now.Add(-20 * time.Minute), Seen: now.Add(-time.Minute)}
	if r := state.Of(model.Snapshot{Agents: []model.Agent{lead, busy}}, time.Time{}, now); r.State != state.Working {
		t.Fatalf("live member: %s", r.State)
	}
	busy.Seen = now.Add(-state.ChildTTL - time.Second)
	if r := state.Of(model.Snapshot{Agents: []model.Agent{lead, busy}}, time.Time{}, now); r.State != state.Done {
		t.Fatalf("member quiet for 5 minutes: %s", r.State)
	}
}

func TestTombstonesAreCapped(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active}}}
	for i := range 200 {
		s.Agents = append(s.Agents, model.Agent{ID: fmt.Sprint("dead", i), ParentID: "root", Status: model.Done, StatusAt: base.Add(time.Duration(i) * time.Second)})
	}
	s.Agents = append(s.Agents, model.Agent{ID: "live", ParentID: "root", Status: model.Active})
	pruneTombstones(&s, nil, "")
	if len(s.Agents) != 1+maxTombstones+1 || s.Agents[0].ID != "root" || s.Agents[len(s.Agents)-1].ID != "live" {
		t.Fatalf("kept %d agents", len(s.Agents))
	}
	if agentByID(&s, "dead199") == nil || agentByID(&s, "dead71") != nil || agentByID(&s, "dead72") == nil {
		t.Fatal("pruned the newest tombstones instead of the oldest")
	}
}

func TestClaudeAPIErrorRecordIsUpstreamError(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "root.jsonl")
	writeLines(t, path,
		object{"type": "user", "timestamp": "2026-01-01T00:00:01Z", "message": object{"role": "user", "content": "do it"}},
		object{"type": "assistant", "timestamp": "2026-01-01T00:00:02Z", "isApiErrorMessage": true, "message": object{"role": "assistant", "content": []any{object{"type": "text", "text": "API Error: 503 upstream overloaded"}}}})
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	if err := parseClaude(path, &s.Agents[0], &s, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if r := state.Of(s, time.Time{}, time.Now()); r.State != state.Error || !r.Upstream {
		t.Fatalf("API error record → %+v (%s)", r, s.Agents[0].Status)
	}
}

func TestCodexAbortIsInterruptedAndRateLimitIsUpstream(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		native("event_msg", object{"type": "turn_aborted", "turn_id": "t1"}, 2))
	c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if a := c.agents["root"]; a.Status != model.Done || !a.Interrupted {
		t.Fatalf("turn_aborted → %+v", a)
	}
	// A failed turn ends with task_complete{error}; there is no event_msg:error.
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t2"}, 3),
		native("event_msg", object{"type": "task_complete", "last_agent_message": nil,
			"error": object{"message": "exceeded retry limit, last status: 429 Too Many Requests", "codex_error_info": "other"}}, 4))
	c = newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if a := c.agents["root"]; a.Status != model.Failed || !a.Upstream || a.Quota {
		t.Fatalf("task_complete 429 → %+v", a)
	}
}

func TestCodexFailedTurnEndsAsAErrorNotDone(t *testing.T) {
	t.Parallel()
	// Real Codex 0.163 task_complete error payloads (local rollout samples,
	// with the URL host replaced).
	cases := []struct {
		name     string
		message  string
		info     any
		upstream bool
		quota    bool
		text     string
	}{
		{
			name:     "usage_limit_exceeded",
			message:  "You’ve hit your usage limit. Upgrade to Pro, visit the usage settings to purchase more credits or try again at 10:10 PM.",
			info:     "usage_limit_exceeded",
			upstream: true, quota: true, text: "额度用尽",
		},
		{
			name:     "503 no eligible upstream account",
			message:  "unexpected status 503 Service Unavailable: no eligible upstream account is currently available, url: http://127.0.0.1:9001/v1/responses",
			info:     object{"http_connection_failed": object{"http_status_code": 503}},
			upstream: true, quota: false, text: "上游出错",
		},
		{
			name:     "stream disconnected",
			message:  "stream disconnected before completion: Our servers are currently overloaded. Please try again later.",
			info:     "other",
			upstream: true, quota: false, text: "上游出错",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "rollout.jsonl")
			writeLines(t, path, codexMeta("root", "", ""),
				native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
				native("event_msg", object{"type": "task_complete", "last_agent_message": nil,
					"error": object{"message": tc.message, "codex_error_info": tc.info}}, 2))
			c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
			if err := c.parse(path, "root"); err != nil {
				t.Fatal(err)
			}
			a := c.agents["root"]
			if a.Status != model.Failed || a.Upstream != tc.upstream || a.Quota != tc.quota {
				t.Fatalf("task_complete{error} → status=%s upstream=%v quota=%v", a.Status, a.Upstream, a.Quota)
			}
			if len(a.Entries) == 0 || a.Entries[len(a.Entries)-1].Role != "error" || !strings.Contains(a.Entries[len(a.Entries)-1].Text, tc.message) {
				t.Fatalf("no error entry with the native message: %+v", a.Entries)
			}
			// The card state is error, not a completion, so no 「完成了」.
			r := state.Of(model.Snapshot{Agents: []model.Agent{*a}}, time.Time{}, time.Now())
			if r.State != state.Error || r.Quota != tc.quota || state.Text(r) != tc.text {
				t.Fatalf("state = %+v %q", r, state.Text(r))
			}
		})
	}
}

func TestCodexSuccessfulTaskCompleteStaysDone(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		native("event_msg", object{"type": "task_complete", "last_agent_message": "done"}, 2))
	c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if a := c.agents["root"]; a.Status != model.Done || a.Upstream || a.Quota || len(a.Entries) != 0 {
		t.Fatalf("successful task_complete → %+v", a)
	}
}

func TestUnmanagedEngineByForegroundProcess(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for in, want := range map[string]string{"claude": "claude", "/usr/local/bin/codex": "codex", "opencode": "other", "bash": "", "": "", "vim": ""} {
		if got := UnmanagedEngine(in); got != want {
			t.Fatalf("UnmanagedEngine(%q) = %q, want %q", in, got, want)
		}
	}
}

// A failed Codex turn is not the end of the run: the next turn starts (the user
// types, or 「继续」 is sent), works and completes. The card goes error → working
// → done, with no trace of the earlier failure on the state.
func TestCodexFailedTurnThenNextTurnEndsDone(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path, codexMeta("root", "", ""),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 1),
		native("event_msg", object{"type": "task_complete", "last_agent_message": nil,
			"error": object{"message": "You’ve hit your usage limit.", "codex_error_info": "usage_limit_exceeded"}}, 2))
	c := newCodexCollector(model.Agent{ID: "root", Name: "Lead", Status: model.Unknown})
	var track state.Tracker
	shown := func(at time.Time) state.View {
		t.Helper()
		if err := c.parse(path, "root"); err != nil {
			t.Fatal(err)
		}
		snap := model.Snapshot{Agents: []model.Agent{*c.agents["root"]}}
		return track.Update(state.Of(snap, time.Time{}, at), at)
	}
	appendTo := func(lines ...object) {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		for _, l := range lines {
			if err := json.NewEncoder(f).Encode(l); err != nil {
				t.Fatal(err)
			}
		}
	}
	base := time.Date(2026, 1, 1, 0, 1, 0, 0, time.UTC)

	if v := shown(base); v.State != state.Error || !v.Quota || v.Text != "额度用尽" {
		t.Fatalf("failed turn: %+v", v)
	}
	// The next turn starts: error gives way at once (working shows without debounce).
	appendTo(native("event_msg", object{"type": "task_started", "turn_id": "t2"}, 10))
	if v := shown(base.Add(time.Second)); v.State != state.Working || v.Quota || v.Upstream || v.Text != "运行中" {
		t.Fatalf("next turn started: %+v", v)
	}
	appendTo(call("c1", "exec_command", object{"cmd": "go test ./..."}, 11),
		native("response_item", object{"type": "function_call_output", "call_id": "c1", "output": "ok"}, 12))
	if v := shown(base.Add(2 * time.Second)); v.State != state.Working {
		t.Fatalf("next turn working: %+v", v)
	}
	// It completes; done shows after the working → done debounce.
	appendTo(native("event_msg", object{"type": "task_complete", "last_agent_message": "all green"}, 13))
	if v := shown(base.Add(3 * time.Second)); v.State != state.Working || !v.Settling {
		t.Fatalf("done must wait out the debounce: %+v", v)
	}
	v := shown(base.Add(3*time.Second + state.Debounce))
	if v.State != state.Done || v.Quota || v.Upstream || v.Text != "已完成" || v.Attention == 4 {
		t.Fatalf("after the next turn completed the card is not done: %+v", v)
	}
	if a := c.agents["root"]; a.Status != model.Done || a.Quota || a.Upstream {
		t.Fatalf("the agent kept the failed turn's marks: status=%s upstream=%v quota=%v", a.Status, a.Upstream, a.Quota)
	}
}

// WF-09: both native question records keep what the reply keys need.
func TestAskRecordsMultiSelectAndQuestionCount(t *testing.T) {
	at := time.Now()
	one := object{"questions": []any{object{"question": "a?", "options": []any{object{"label": "x"}}}}}
	if a := claudeAsk(one, at); a == nil || a.Multi || a.Questions != 1 {
		t.Fatalf("claude single = %+v", a)
	}
	multi := object{"questions": []any{object{"question": "a?", "multiSelect": true, "options": []any{object{"label": "x"}}}, object{"question": "b?"}}}
	if a := claudeAsk(multi, at); a == nil || !a.Multi || a.Questions != 2 {
		t.Fatalf("claude multi = %+v", a)
	}
	// Review WF-1: Claude switches to its preview dialog when any option of a
	// single-select question has a preview key (even an empty one).
	preview := object{"questions": []any{object{"question": "a?", "options": []any{object{"label": "x"}, object{"label": "y", "preview": ""}}}}}
	if a := claudeAsk(preview, at); a == nil || !a.Preview || a.Multi {
		t.Fatalf("claude preview = %+v", a)
	}
	multiPreview := object{"questions": []any{object{"question": "a?", "multiSelect": true, "options": []any{object{"label": "x", "preview": "p"}}}}}
	if a := claudeAsk(multiPreview, at); a == nil || a.Preview || !a.Multi {
		t.Fatalf("a multiSelect question keeps the checkbox dialog: %+v", a)
	}
	if a := claudeAsk(one, at); a == nil || a.Preview {
		t.Fatalf("no preview key = %+v", a)
	}
	codex := object{"questions": []any{object{"title": "a?", "options": []any{"x", "y"}}, object{"title": "b?"}, object{"title": "c?"}}}
	if a := codexAsk(codex, at, false); a == nil || a.Multi || a.Questions != 3 || !slices.Equal(a.Options, []string{"x", "y"}) {
		t.Fatalf("codex = %+v", a)
	}
}

// BG1-02 (measured on Claude Code 2.1.289): an assistant message with Bash
// then AskUserQuestion is written to the transcript at once, so the lead's
// Ask is that question, while the terminal shows Bash's permission dialog
// first ("1" there approves). A worker's permission prompt lands in the
// lead's terminal the same way. Such a permission is recorded beside the
// question; the question's own PermissionRequest is not.
func TestPermissionBesideAQuestionIsRecorded(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "beside")
	before := time.Now().Add(-time.Second)
	lead := func() model.Snapshot {
		s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Waiting, Seen: before,
			Ask: &model.Ask{ID: "toolu_ask", Kind: "question", Text: "Which?", Options: []string{"A", "B"}, At: before}}}}
		readHooks(m, &s)
		return s
	}
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "AskUserQuestion"})
	if a := lead().Agents[0]; a.Ask == nil || a.Ask.Kind != "question" || a.Permission != nil {
		t.Fatalf("the question's own permission request is that question: %+v %+v", a.Ask, a.Permission)
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "Bash", "tool_input": map[string]any{"command": "touch x"}})
	if a := lead().Agents[0]; a.Ask == nil || a.Ask.Kind != "question" || a.Permission == nil || !strings.Contains(a.Permission.Text, "touch x") {
		t.Fatalf("Bash permission beside the question: %+v %+v", a.Ask, a.Permission)
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "PostToolUse", "session_id": "root", "tool_name": "Bash", "tool_response": map[string]any{}})
	if a := lead().Agents[0]; a.Permission != nil {
		t.Fatalf("an answered permission stays pending: %+v", a.Permission)
	}
	time.Sleep(2 * time.Millisecond)
	hook(t, map[string]any{"hook_event_name": "Notification", "session_id": "root", "notification_type": "worker_permission_prompt", "message": "worker needs permission"})
	if a := lead().Agents[0]; a.Permission == nil {
		t.Fatal("a worker's permission prompt in the lead terminal is not recorded")
	}
}

// FT76-02: each option keeps the note Claude/Codex wrote under it, in
// option order ("" where one has none), clipped to 200 characters.
func TestAskKeepsOptionNotes(t *testing.T) {
	if isolate(t) {
		return
	}
	at := time.Now()
	long := strings.Repeat("长", 250)
	claude := object{"questions": []any{object{"question": "超时怎么办？", "options": []any{
		object{"label": "重试", "description": "再请求一次"}, object{"label": "降级"}, object{"label": "报错", "description": long}}}}}
	a := claudeAsk(claude, at)
	if a == nil || !slices.Equal(a.OptionNotes[:2], []string{"再请求一次", ""}) || len([]rune(a.OptionNotes[2])) > 201 || len(a.OptionNotes) != 3 {
		t.Fatalf("claude notes = %q", a.OptionNotes)
	}
	codex := object{"questions": []any{object{"title": "选哪个？", "options": []any{"甲", object{"label": "乙", "description": "第二个"}}}}}
	if c := codexAsk(codex, at, false); c == nil || !slices.Equal(c.OptionNotes, []string{"", "第二个"}) {
		t.Fatalf("codex notes = %+v", c)
	}
	if b := claudeAsk(object{"questions": []any{object{"question": "q?", "options": []any{object{"label": "x"}}}}}, at); b == nil || b.OptionNotes != nil {
		t.Fatalf("no descriptions = %q", b.OptionNotes)
	}
	m := hookRun(t, "notes")
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "AskUserQuestion", "tool_input": claude})
	if h := team(m).Agents[0].Ask; h == nil || len(h.OptionNotes) != 3 || h.OptionNotes[0] != "再请求一次" {
		t.Fatalf("hook path notes = %+v", h)
	}
}

func TestAskKeepsOptionPreviews(t *testing.T) {
	if isolate(t) {
		return
	}
	at := time.Now()
	codePreview := "  +-------+\r\n  | Box A |\n  +-------+\nfunc A() {\n\treturn 1\n}"
	wantCode := "  +-------+\n  | Box A |\n  +-------+\nfunc A() {\n\treturn 1\n}"
	dirtyPreview := "\x1b[31mred\x1b[0m\x00\x07\n\tindented"
	wantDirty := "red\n\tindented"
	longPreview := strings.Repeat("码", maxOptionPreview+200)
	claude := object{"questions": []any{object{
		"question": "选哪个实现？",
		"options": []any{
			object{"label": "方案 A", "preview": codePreview},
			object{"label": "方案 B"},
			object{"label": "方案 C", "preview": dirtyPreview},
			object{"label": "方案 D", "preview": longPreview},
		},
	}}}
	a := claudeAsk(claude, at)
	if a == nil || !a.Preview || len(a.OptionPreviews) != 4 {
		t.Fatalf("claude previews = %+v", a)
	}
	if a.OptionPreviews[0] != wantCode {
		t.Fatalf("code preview = %q, want %q", a.OptionPreviews[0], wantCode)
	}
	if a.OptionPreviews[1] != "" {
		t.Fatalf("missing preview slot = %q, want empty", a.OptionPreviews[1])
	}
	if a.OptionPreviews[2] != wantDirty {
		t.Fatalf("sanitized preview = %q, want %q", a.OptionPreviews[2], wantDirty)
	}
	if n := len([]rune(a.OptionPreviews[3])); n > maxOptionPreview || !strings.HasSuffix(a.OptionPreviews[3], "…") {
		t.Fatalf("long preview runes = %d (max %d)", n, maxOptionPreview)
	}

	// Empty / absent previews omit OptionPreviews completely while preserving Preview bool.
	emptyPreview := object{"questions": []any{object{"question": "q?", "options": []any{
		object{"label": "x", "preview": ""},
		object{"label": "y", "preview": "   \n\t  "},
	}}}}
	if b := claudeAsk(emptyPreview, at); b == nil || !b.Preview || b.OptionPreviews != nil {
		t.Fatalf("empty previews should keep Preview=true and OptionPreviews=nil: %+v", b)
	}
	plain := object{"questions": []any{object{"question": "q?", "options": []any{object{"label": "x"}}}}}
	if b := claudeAsk(plain, at); b == nil || b.Preview || b.OptionPreviews != nil {
		t.Fatalf("plain question should omit OptionPreviews: %+v", b)
	}

	// JSON omitempty check for both HookEvent and model.Ask.
	noPrevEvent, err := json.Marshal(HookEvent{Event: "PreToolUse", Tool: "AskUserQuestion", Options: []string{"x"}})
	if err != nil || strings.Contains(string(noPrevEvent), "option_previews") {
		t.Fatalf("empty HookEvent should omit option_previews: %s err=%v", noPrevEvent, err)
	}
	withPrevEvent, err := json.Marshal(HookEvent{Event: "PreToolUse", Tool: "AskUserQuestion", Options: []string{"A"}, OptionPreviews: []string{wantCode}})
	if err != nil || !strings.Contains(string(withPrevEvent), `"option_previews"`) {
		t.Fatalf("HookEvent with previews missing option_previews: %s err=%v", withPrevEvent, err)
	}
	noPrevAsk, err := json.Marshal(model.Ask{Kind: "question", Text: "q?", Options: []string{"x"}})
	if err != nil || strings.Contains(string(noPrevAsk), "optionPreviews") {
		t.Fatalf("empty model.Ask should omit optionPreviews: %s err=%v", noPrevAsk, err)
	}

	// Clone deep-copies OptionPreviews on Ask and AskItem.
	orig := model.Agent{Ask: &model.Ask{
		Kind:           "question",
		Options:        []string{"A"},
		OptionPreviews: []string{"orig"},
		Items:          []model.AskItem{{Text: "q1", Options: []string{"A"}, OptionPreviews: []string{"item-orig"}}},
	}}
	cloned := orig.Clone()
	orig.Ask.OptionPreviews[0] = "mutated"
	orig.Ask.Items[0].OptionPreviews[0] = "item-mutated"
	if cloned.Ask.OptionPreviews[0] != "orig" || cloned.Ask.Items[0].OptionPreviews[0] != "item-orig" {
		t.Fatalf("Clone did not isolate OptionPreviews: %+v", cloned.Ask)
	}

	// Hook persistence round-trips multi-line previews through events.jsonl.
	m := hookRun(t, "previews")
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "AskUserQuestion", "tool_input": claude})
	if h := team(m).Agents[0].Ask; h == nil || !h.Preview || len(h.OptionPreviews) != 4 || h.OptionPreviews[0] != wantCode || h.OptionPreviews[1] != "" || h.OptionPreviews[2] != wantDirty {
		t.Fatalf("hook path previews = %+v", h)
	}
}

// FT76-04: a request with several questions keeps every one of them, in
// order, with its own options, notes, multiSelect and preview.
func TestAskKeepsEveryQuestion(t *testing.T) {
	if isolate(t) {
		return
	}
	at := time.Now()
	in := object{"questions": []any{
		object{"question": "改哪个模块？", "options": []any{object{"label": "api", "description": "接口层"}, object{"label": "web"}}},
		object{"question": "测试放哪？", "multiSelect": true, "options": []any{object{"label": "单测"}, object{"label": "e2e"}}},
		object{"question": "看哪个样式？", "options": []any{object{"label": "A", "preview": "a"}}},
	}}
	want := []model.AskItem{
		{Text: "改哪个模块？", Options: []string{"api", "web"}, OptionNotes: []string{"接口层", ""}},
		{Text: "测试放哪？", Options: []string{"单测", "e2e"}, Multi: true},
		{Text: "看哪个样式？", Options: []string{"A"}, OptionPreviews: []string{"a"}, Preview: true},
	}
	if a := claudeAsk(in, at); a == nil || !reflect.DeepEqual(a.Items, want) || a.Text != "改哪个模块？（另有 2 个问题）" {
		t.Fatalf("claude items = %+v", a)
	}
	if a := claudeAsk(object{"questions": []any{in["questions"].([]any)[0]}}, at); a == nil || a.Items != nil {
		t.Fatalf("one question keeps no item list: %+v", a)
	}
	codex := object{"questions": []any{object{"title": "一？", "options": []any{"甲"}}, object{"title": "二？", "options": []any{object{"label": "乙", "description": "说明"}}}}}
	if c := codexAsk(codex, at, false); c == nil || len(c.Items) != 2 || c.Items[1].Text != "二？" || c.Items[1].OptionNotes[0] != "说明" {
		t.Fatalf("codex items = %+v", c)
	}
	m := hookRun(t, "items")
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "AskUserQuestion", "tool_input": in})
	if h := team(m).Agents[0].Ask; h == nil || !reflect.DeepEqual(h.Items, want) {
		t.Fatalf("hook path items = %+v", h)
	}
}

func TestOptionPreviewsAggregateBoundsAndDeduplicatedHookPersistence(t *testing.T) {
	if isolate(t) {
		return
	}
	var manyOpts []any
	bigChunk := strings.Repeat("预览", 3000) // > maxOptionPreview runes per option
	for i := 0; i < 40; i++ {
		manyOpts = append(manyOpts, object{"label": fmt.Sprintf("opt-%d", i), "preview": bigChunk})
	}
	in := object{"questions": []any{
		object{"question": "第一问？", "options": manyOpts},
		object{"question": "第二问？", "options": []any{object{"label": "B", "preview": "second-preview"}}},
	}}
	ask := claudeAsk(in, time.Now())
	if ask == nil || len(ask.Options) != maxAskOptions {
		t.Fatalf("expected options capped at %d, got %+v", maxAskOptions, ask)
	}
	totalRunes := 0
	for _, it := range ask.Items {
		for _, p := range it.OptionPreviews {
			totalRunes += len([]rune(p))
		}
	}
	if totalRunes > maxAskPreviewRunes {
		t.Fatalf("aggregate OptionPreviews runes = %d, exceeds budget %d", totalRunes, maxAskPreviewRunes)
	}

	// Multi-question hook persistence stores Q0 previews only in items[0].optionPreviews (not duplicated at top-level),
	// and readHooksWith restores ask.OptionPreviews from items[0].OptionPreviews.
	m := hookRun(t, "bounded-previews")
	hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "tool_name": "AskUserQuestion", "tool_input": in})
	evs := events(t, m)
	if len(evs) != 1 || evs[0].OptionPreviews != nil || len(evs[0].Items) != 2 || len(evs[0].Items[0].OptionPreviews) == 0 {
		t.Fatalf("unexpected persisted HookEvent: %+v", evs)
	}
	loaded := team(m).Agents[0].Ask
	if loaded == nil || len(loaded.OptionPreviews) == 0 || loaded.OptionPreviews[0] != loaded.Items[0].OptionPreviews[0] {
		t.Fatalf("loaded ask did not restore Q0 OptionPreviews from Items[0]: %+v", loaded)
	}
}

func TestParallelToolHooksPermissionDeniedElicitationAndSubagentStop(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "parallel-hooks")
	base := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)

	// Parallel Read(r1) + Bash(b1): PermissionRequest(Bash) survives PostToolUse(r1),
	// non-progress hooks (TaskCreated, CwdChanged, PreCompact, PostCompact, idle_prompt),
	// and transcript tool_result(r1) advancing nativeSeen while b1 is still in openCalls.
	writeHookEvents(t, m,
		HookEvent{Received: base, Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: base.Add(1 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
		HookEvent{Received: base.Add(2 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
		HookEvent{Received: base.Add(3 * time.Second), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", Message: "要执行：rm -rf build"},
		HookEvent{Received: base.Add(4 * time.Second), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
		HookEvent{Received: base.Add(5 * time.Second), Event: "TaskCreated", SessionID: "root", TaskID: "t1"},
		HookEvent{Received: base.Add(6 * time.Second), Event: "CwdChanged", SessionID: "root", NewCwd: "/tmp"},
		HookEvent{Received: base.Add(7 * time.Second), Event: "PreCompact", SessionID: "root"},
		HookEvent{Received: base.Add(8 * time.Second), Event: "PostCompact", SessionID: "root"},
		HookEvent{Received: base.Add(65 * time.Second), Event: "Notification", SessionID: "root", NotificationType: "idle_prompt"},
	)
	s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: base, Seen: base.Add(10 * time.Second)}}}
	readHooksWith(m, &s, nil, map[string]map[string]bool{"": {"b1": true}})
	if s.Agents[0].Ask == nil || s.Agents[0].Ask.Kind != "permission" || s.Agents[0].Ask.Text != "要执行：rm -rf build" {
		t.Fatalf("parallel Bash permission dropped: %+v", s.Agents[0].Ask)
	}
	if r := state.Of(s, time.Time{}, base.Add(70*time.Second)); r.State != state.Waiting {
		t.Fatalf("state = %+v, want Waiting", r)
	}

	// PermissionDenied for b1 closes the open call and clears the permission ask.
	writeHookEvents(t, m,
		HookEvent{Received: base, Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: base.Add(1 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
		HookEvent{Received: base.Add(2 * time.Second), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", Message: "要执行：rm -rf build"},
		HookEvent{Received: base.Add(5 * time.Second), Event: "PermissionDenied", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
	)
	s2 := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: base}}}
	readHooksWith(m, &s2, nil, nil)
	if s2.Agents[0].Ask != nil || len(s2.Agents[0].Open) != 0 {
		t.Fatalf("PermissionDenied did not clear ask/open: ask=%+v open=%+v", s2.Agents[0].Ask, s2.Agents[0].Open)
	}

	// Elicitation bound to an MCP tool survives unrelated PostToolUse and clears on its own PostToolUse.
	writeHookEvents(t, m,
		HookEvent{Received: base, Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: base.Add(1 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
		HookEvent{Received: base.Add(2 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "mcp__db__query", ToolUseID: "m1"},
		HookEvent{Received: base.Add(3 * time.Second), Event: "Elicitation", SessionID: "root", MCPServer: "db", Message: "Enter DB password"},
		HookEvent{Received: base.Add(4 * time.Second), Event: "PostToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
	)
	s3 := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: base}}}
	readHooksWith(m, &s3, nil, map[string]map[string]bool{"": {"m1": true}})
	if s3.Agents[0].Ask == nil || s3.Agents[0].Ask.Text != "Enter DB password" {
		t.Fatalf("Elicitation dropped by unrelated PostToolUse: %+v", s3.Agents[0].Ask)
	}

	// SubagentStop clears subagent's pending Ask.
	writeHookEvents(t, m,
		HookEvent{Received: base, Event: "SubagentStart", SessionID: "root", AgentID: "sub1", AgentType: "worker"},
		HookEvent{Received: base.Add(1 * time.Second), Event: "PermissionRequest", SessionID: "root", AgentID: "sub1", Tool: "Bash", Message: "sub perm"},
		HookEvent{Received: base.Add(2 * time.Second), Event: "SubagentStop", SessionID: "root", AgentID: "sub1"},
	)
	s4 := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: base}}}
	readHooksWith(m, &s4, nil, nil)
	if sub := agentByID(&s4, "sub1"); sub == nil || sub.Ask != nil || sub.Status != model.Done {
		t.Fatalf("SubagentStop did not clear subagent ask: %+v", sub)
	}

	// PostToolUse clears matching transcript AskUserQuestion by exact ToolUseID
	// even when transcript timestamp has slight positive clock jitter, without
	// clearing a different AskUserQuestion.
	writeHookEvents(t, m,
		HookEvent{Received: base.Add(2 * time.Second), Event: "PostToolUse", SessionID: "root", Tool: "AskUserQuestion", ToolUseID: "ask1"},
	)
	s5 := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: base, Ask: &model.Ask{ID: "ask1", Kind: "question", Text: "q?", At: base.Add(3 * time.Second)}}}}
	readHooksWith(m, &s5, nil, nil)
	if s5.Agents[0].Ask != nil {
		t.Fatalf("exact ToolUseID PostToolUse did not clear transcript Ask with jitter: %+v", s5.Agents[0].Ask)
	}
}

func TestCodexHarnessUserMessagesAndSubagentTerminalStates(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	writeLines(t, path,
		codexMeta("root", "", ""),
		native("response_item", object{"type": "message", "id": "m0", "role": "user",
			"content": []any{object{"type": "input_text", "text": "# AGENTS.md instructions for /repo\n<INSTRUCTIONS>rules</INSTRUCTIONS>"}}}, 1),
		native("response_item", object{"type": "message", "id": "m1", "role": "user",
			"content": []any{object{"type": "input_text", "text": "<environment_context><cwd>/repo</cwd></environment_context>"}}}, 2),
		native("event_msg", object{"type": "task_started", "turn_id": "t1"}, 3),
		native("response_item", object{"type": "message", "id": "m2", "role": "user",
			"content": []any{object{"type": "input_text", "text": "real task"}}}, 4),
		native("response_item", object{"type": "function_call", "call_id": "q1", "name": "request_user_input_async",
			"arguments": `{"questions":[{"question":"pick a color","options":[{"label":"red"},{"label":"blue"}]}]}`}, 5),
		// Harness-injected messages must NOT flip status or mark async ask answered.
		native("response_item", object{"type": "message", "id": "m3", "role": "user",
			"content": []any{object{"type": "input_text", "text": "<subagent_notification>done</subagent_notification>"}}}, 6),
		native("response_item", object{"type": "message", "id": "m4", "role": "user",
			"content": []any{object{"type": "input_text", "text": "<turn_aborted>cancelled</turn_aborted>"}}}, 7),
		native("event_msg", object{"type": "task_complete"}, 8),
		// After turn ended, another harness message must NOT flip lead back to Active.
		native("response_item", object{"type": "message", "id": "m5", "role": "user",
			"content": []any{object{"type": "input_text", "text": "<subagent_notification>late</subagent_notification>"}}}, 9),
	)
	c := newCodexCollector(model.Agent{ID: "root"})
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	root := c.agents["root"]
	if root.Status != model.Done {
		t.Fatalf("harness message flipped idle codex agent to %s", root.Status)
	}
	if root.Ask == nil || root.Ask.Text != "pick a color" {
		t.Fatalf("harness message cleared pending async ask: %+v", root.Ask)
	}
	if root.Task != "real task" {
		t.Fatalf("AGENTS.md overwrote Task: %q", root.Task)
	}

	// <send_user_message_question_reply> clears Ask without flipping Done -> Active.
	appendRaw(t, path, encoded(t,
		native("response_item", object{"type": "message", "id": "m6", "role": "user",
			"content": []any{object{"type": "input_text", "text": "<send_user_message_question_reply>red</send_user_message_question_reply>"}}}, 10),
	))
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if root.Ask != nil || root.Status != model.Done {
		t.Fatalf("question reply: ask=%+v status=%s, want nil / done", root.Ask, root.Status)
	}

	// Image-only user message (empty text) still starts an Active turn.
	appendRaw(t, path, encoded(t,
		native("response_item", object{"type": "message", "id": "m7", "role": "user",
			"content": []any{object{"type": "input_image", "image_url": "data:image/png;base64,AA=="}}}, 11),
	))
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if root.Status != model.Active {
		t.Fatalf("image-only prompt status = %s, want active", root.Status)
	}

	// SubAgentActivity & CollabAgentToolCall terminal states settle subagents cleanly.
	appendRaw(t, path, encoded(t,
		native("event_msg", object{"type": "item_completed", "item": object{"type": "SubAgentActivity", "id": "c1", "kind": "started", "agent_thread_id": "s-fail", "agent_path": "/root/f"}}, 12),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "SubAgentActivity", "id": "c1", "kind": "failed", "agent_thread_id": "s-fail", "agent_path": "/root/f"}}, 13),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "SubAgentActivity", "id": "c2", "kind": "started", "agent_thread_id": "s-int", "agent_path": "/root/i"}}, 14),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "SubAgentActivity", "id": "c2", "kind": "interrupted", "agent_thread_id": "s-int", "agent_path": "/root/i"}}, 15),
		native("event_msg", object{"type": "item_completed", "item": object{"type": "CollabAgentToolCall", "agents_states": object{"s-shut": "shutdown", "s-notfound": object{"status": "not_found"}, "s-cint": "interrupted"}}}, 16),
	))
	if err := c.parse(path, "root"); err != nil {
		t.Fatal(err)
	}
	if a := c.agents["s-fail"]; a == nil || a.Status != model.Failed {
		t.Fatalf("s-fail = %+v, want Failed", a)
	}
	if a := c.agents["s-int"]; a == nil || a.Status != model.Stopped || !a.Interrupted {
		t.Fatalf("s-int = %+v, want Stopped(Interrupted)", a)
	}
	if a := c.agents["s-shut"]; a == nil || a.Status != model.Stopped || a.Interrupted {
		t.Fatalf("s-shut = %+v, want Stopped(!Interrupted)", a)
	}
	if a := c.agents["s-notfound"]; a == nil || a.Status != model.Stopped {
		t.Fatalf("s-notfound = %+v, want Stopped", a)
	}
	if a := c.agents["s-cint"]; a == nil || a.Status != model.Stopped || !a.Interrupted {
		t.Fatalf("s-cint = %+v, want Stopped(Interrupted)", a)
	}
}

func TestSiblingPreToolUsePreservesParallelPermissionsAndWorkerPrompts(t *testing.T) {
	if isolate(t) {
		return
	}
	m := hookRun(t, "bug03-parallel-pretool")
	base := time.Date(2026, 11, 2, 11, 0, 0, 0, time.UTC)

	// (1) Parallel [Bash(b1), Read(r1)]: PreToolUse(Bash, b1) -> PermissionRequest(Bash)
	// -> PreToolUse(Read, r1) while b1 is still open in openCalls[""] must preserve Waiting/Bash permission.
	writeHookEvents(t, m,
		HookEvent{Received: base, Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: base.Add(1 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
		HookEvent{Received: base.Add(2 * time.Second), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", Message: "要执行：make deploy"},
		HookEvent{Received: base.Add(3 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
	)
	s1 := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: base}}}
	readHooksWith(m, &s1, nil, map[string]map[string]bool{"": {"b1": true}})
	if s1.Agents[0].Ask == nil || s1.Agents[0].Ask.Kind != "permission" || s1.Agents[0].Ask.Text != "要执行：make deploy" {
		t.Fatalf("parallel Bash permission wiped by sibling PreToolUse(Read): %+v", s1.Agents[0].Ask)
	}
	if r := state.Of(s1, time.Time{}, base.Add(5*time.Second)); r.State != state.Waiting {
		t.Fatalf("state = %+v, want Waiting", r)
	}

	// (2) BG1-02 parallel [Bash(b1), AskUserQuestion(a1)]: transcript already set target.Ask
	// to the question; PermissionRequest(Bash) records Bash in perms[""]; subsequent
	// PreToolUse(AskUserQuestion, a1) and PreToolUse(Read, r1) must preserve a.Permission != nil.
	writeHookEvents(t, m,
		HookEvent{Received: base, Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: base.Add(1 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Bash", ToolUseID: "b1"},
		HookEvent{Received: base.Add(2 * time.Second), Event: "PermissionRequest", SessionID: "root", Tool: "Bash", Message: "要执行：rm -rf dist"},
		HookEvent{Received: base.Add(3 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "AskUserQuestion", ToolUseID: "a1", Message: "Choose env?"},
		HookEvent{Received: base.Add(4 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
	)
	s2 := model.Snapshot{Agents: []model.Agent{{
		ID:       "root",
		Status:   model.Active,
		StatusAt: base,
		Ask:      &model.Ask{ID: "a1", Kind: "question", Text: "Choose env?", Options: []string{"staging", "prod"}, At: base.Add(1 * time.Second)},
	}}}
	readHooksWith(m, &s2, nil, map[string]map[string]bool{"": {"b1": true, "a1": true}})
	if s2.Agents[0].Ask == nil || s2.Agents[0].Ask.Kind != "question" {
		t.Fatalf("question ask lost: %+v", s2.Agents[0].Ask)
	}
	if s2.Agents[0].Permission == nil || s2.Agents[0].Permission.Text != "要执行：rm -rf dist" {
		t.Fatalf("BG1-02 side Permission wiped by sibling PreToolUse: %+v", s2.Agents[0].Permission)
	}

	// (3) worker_permission_prompt survives subsequent lead PreToolUse (both beside a question and standalone).
	writeHookEvents(t, m,
		HookEvent{Received: base, Event: "UserPromptSubmit", SessionID: "root"},
		HookEvent{Received: base.Add(2 * time.Second), Event: "Notification", SessionID: "root", NotificationType: "worker_permission_prompt", Message: "Worker needs bash approval"},
		HookEvent{Received: base.Add(3 * time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r2"},
	)
	s3 := model.Snapshot{Agents: []model.Agent{{
		ID:       "root",
		Status:   model.Active,
		StatusAt: base,
		Ask:      &model.Ask{ID: "q1", Kind: "question", Text: "Lead question?", At: base.Add(1 * time.Second)},
	}}}
	readHooksWith(m, &s3, nil, nil)
	if s3.Agents[0].Permission == nil || s3.Agents[0].Permission.Text != "Worker needs bash approval" {
		t.Fatalf("worker_permission_prompt in perms wiped by lead PreToolUse: %+v", s3.Agents[0].Permission)
	}
	s4 := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active, StatusAt: base}}}
	readHooksWith(m, &s4, nil, nil)
	if s4.Agents[0].Ask == nil || s4.Agents[0].Ask.Text != "Worker needs bash approval" {
		t.Fatalf("standalone worker_permission_prompt wiped by lead PreToolUse: %+v", s4.Agents[0].Ask)
	}
}

func TestSettleBeforeLaunchClearsPreLaunchPermission(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	launched := base.Add(10 * time.Second)
	snap := model.Snapshot{
		Agents: []model.Agent{
			{
				ID:         "root",
				Status:     model.Waiting,
				StatusAt:   base.Add(5 * time.Second),
				Ask:        &model.Ask{Kind: "question", Text: "old q", At: base.Add(4 * time.Second)},
				Permission: &model.Ask{Kind: "permission", Text: "old perm", At: base.Add(5 * time.Second)},
			},
			{
				ID:         "post-launch",
				ParentID:   "root",
				Status:     model.Waiting,
				StatusAt:   launched.Add(time.Second),
				Ask:        &model.Ask{Kind: "question", Text: "new q", At: launched.Add(time.Second)},
				Permission: &model.Ask{Kind: "permission", Text: "new perm", At: launched.Add(2 * time.Second)},
			},
			{
				ID:         "runner",
				ParentID:   "root",
				Kind:       "task:claude",
				Status:     model.Waiting,
				StatusAt:   base.Add(5 * time.Second),
				Permission: &model.Ask{Kind: "permission", Text: "runner perm", At: base.Add(5 * time.Second)},
			},
		},
	}
	settleBeforeLaunch(&snap, launched)
	if snap.Agents[0].Ask != nil || snap.Agents[0].Permission != nil {
		t.Fatalf("pre-launch Ask/Permission not cleared: ask=%+v perm=%+v", snap.Agents[0].Ask, snap.Agents[0].Permission)
	}
	if snap.Agents[1].Ask == nil || snap.Agents[1].Permission == nil {
		t.Fatalf("post-launch Ask/Permission cleared prematurely: ask=%+v perm=%+v", snap.Agents[1].Ask, snap.Agents[1].Permission)
	}
	if snap.Agents[2].Permission == nil {
		t.Fatalf("OwnsRunner Permission cleared by lead relaunch: %+v", snap.Agents[2].Permission)
	}
}

func TestLeadLifecycleHooksClearSubagentAsksAndBoundWorkerPermissionPrompt(t *testing.T) {
	if isolate(t) {
		return
	}
	base := time.Date(2026, 12, 20, 11, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	runParity := func(t *testing.T, name string, evs []HookEvent, makeSnap func() model.Snapshot, openCalls map[string]map[string]bool) model.Snapshot {
		t.Helper()
		m := hookRun(t, "perm-clean-"+name)
		writeHookEvents(t, m, evs...)
		sCompact := makeSnap()
		readHooksWith(m, &sCompact, &hookLog{compactOnly: true}, openCalls)
		sFull := makeSnap()
		readHooksWith(m, &sFull, &hookLog{replayUnordered: true}, openCalls)
		if !reflect.DeepEqual(sCompact, sFull) {
			t.Fatalf("%s: compactOnly diverged from full replay:\ncompact=%+v\nfull=%+v", name, sCompact.Agents, sFull.Agents)
		}
		return sCompact
	}

	// 1. Lead SessionStart (startup/resume/clear/fork), UserPromptSubmit, Stop,
	//    and StopFailure clear pre-existing non-runner subagent asks & perms,
	//    while preserving detached OwnsRunner entries and post-barrier asks.
	leadEvents := []struct {
		name string
		ev   HookEvent
	}{
		{"sessionstart-startup", HookEvent{Received: at(10), Event: "SessionStart", SessionID: "root", Source: "startup"}},
		{"sessionstart-resume", HookEvent{Received: at(10), Event: "SessionStart", SessionID: "root", Source: "resume"}},
		{"sessionstart-clear", HookEvent{Received: at(10), Event: "SessionStart", SessionID: "root", Source: "clear"}},
		{"sessionstart-fork", HookEvent{Received: at(10), Event: "SessionStart", SessionID: "root", Source: "fork"}},
		{"userpromptsubmit", HookEvent{Received: at(10), Event: "UserPromptSubmit", SessionID: "root"}},
		{"stop", HookEvent{Received: at(10), Event: "Stop", SessionID: "root"}},
		{"stopfailure", HookEvent{Received: at(10), Event: "StopFailure", SessionID: "root", Error: "rate_limit"}},
	}
	for _, tc := range leadEvents {
		t.Run(tc.name, func(t *testing.T) {
			makeSnap := func() model.Snapshot {
				return model.Snapshot{Agents: []model.Agent{
					{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base},
					{ID: "sub-q", ParentID: "root", Kind: "worker", Status: model.Waiting, StatusAt: base,
						Ask: &model.Ask{ID: "sq1", Kind: "question", Text: "Sub q?", At: at(1)}},
					{ID: "task:detached", ParentID: "root", Kind: "task:claude", Status: model.Active, StatusAt: base},
				}}
			}
			evs := []HookEvent{
				{Received: at(1), Event: "SubagentStart", SessionID: "root", AgentID: "sub1", AgentType: "worker"},
				{Received: at(2), Event: "PermissionRequest", SessionID: "root", AgentID: "sub1", Tool: "Bash", Message: "sub1 bash"},
				// Side permission in perms["sub-q"] beside sub-q's transcript question.
				{Received: at(3), Event: "PermissionRequest", SessionID: "root", AgentID: "sub-q", Tool: "Bash", Message: "sub-q side bash"},
				// Detached runner permission must NOT be wiped by lead turn barrier.
				{Received: at(4), Event: "PermissionRequest", SessionID: "root", AgentID: "task:detached", Tool: "Bash", Message: "runner bash"},
				tc.ev,
			}
			got := runParity(t, tc.name, evs, makeSnap, nil)
			if sub1 := agentByID(&got, "sub1"); sub1 == nil || sub1.Ask != nil {
				t.Fatalf("%s did not clear sub1 ask: %+v", tc.name, sub1)
			}
			if subQ := agentByID(&got, "sub-q"); subQ == nil || subQ.Permission != nil {
				t.Fatalf("%s did not clear sub-q side perm: %+v", tc.name, subQ)
			}
			if runner := agentByID(&got, "task:detached"); runner == nil || runner.Ask == nil || runner.Ask.Text != "runner bash" {
				t.Fatalf("%s cleared detached OwnsRunner ask: %+v", tc.name, runner)
			}
		})
	}

	// 2. worker_permission_prompt is bounded across subsequent tool/subagent transitions.
	t.Run("worker-perm-cleared-after-max-pretools", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base}}}
		}
		// 2 quick PreToolUse calls preserve it; 3rd clears it.
		evs2 := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "Notification", SessionID: "root", NotificationType: "worker_permission_prompt", Message: "Worker needs Bash"},
			{Received: at(3), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r1"},
			{Received: at(4), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r2"},
		}
		got2 := runParity(t, "wp-2", evs2, makeSnap, nil)
		if got2.Agents[0].Ask == nil || got2.Agents[0].Ask.Text != "Worker needs Bash" {
			t.Fatalf("2 quick PreToolUse cleared worker_permission_prompt prematurely: %+v", got2.Agents[0].Ask)
		}
		evs3 := append(evs2, HookEvent{Received: at(5), Event: "PreToolUse", SessionID: "root", Tool: "Edit", ToolUseID: "e1"})
		got3 := runParity(t, "wp-3", evs3, makeSnap, nil)
		if got3.Agents[0].Ask != nil {
			t.Fatalf("3rd PreToolUse did not clear worker_permission_prompt: %+v", got3.Agents[0].Ask)
		}
	})

	t.Run("worker-perm-cleared-past-time-window", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base}}}
		}
		evs := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "Notification", SessionID: "root", NotificationType: "worker_permission_prompt", Message: "Worker needs Bash"},
			{Received: at(2).Add(workerPermPreToolWindow + time.Second), Event: "PreToolUse", SessionID: "root", Tool: "Read", ToolUseID: "r-late"},
		}
		got := runParity(t, "wp-late", evs, makeSnap, nil)
		if got.Agents[0].Ask != nil {
			t.Fatalf("late PreToolUse did not clear worker_permission_prompt: %+v", got.Agents[0].Ask)
		}
	})

	t.Run("worker-perm-cleared-on-last-subagent-stop-and-agent-posttool", func(t *testing.T) {
		makeSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base}}}
		}
		// While sub2 is still active, sub1 stopping keeps worker_permission_prompt;
		// once sub2 also stops, worker_permission_prompt clears.
		evsPartial := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "SubagentStart", SessionID: "root", AgentID: "sub1", AgentType: "worker"},
			{Received: at(3), Event: "SubagentStart", SessionID: "root", AgentID: "sub2", AgentType: "worker"},
			{Received: at(4), Event: "Notification", SessionID: "root", NotificationType: "worker_permission_prompt", Message: "Worker needs Bash"},
			{Received: at(5), Event: "SubagentStop", SessionID: "root", AgentID: "sub1"},
		}
		gotPartial := runParity(t, "wp-sub-partial", evsPartial, makeSnap, nil)
		if gotPartial.Agents[0].Ask == nil {
			t.Fatalf("worker_permission_prompt cleared while another subagent is still active")
		}
		evsAll := append(evsPartial, HookEvent{Received: at(6), Event: "SubagentStop", SessionID: "root", AgentID: "sub2"})
		gotAll := runParity(t, "wp-sub-all", evsAll, makeSnap, nil)
		if gotAll.Agents[0].Ask != nil {
			t.Fatalf("worker_permission_prompt survived last SubagentStop: %+v", gotAll.Agents[0].Ask)
		}

		// PostToolUse(Agent) with no remaining open Agent/Task tool clears worker_permission_prompt.
		evsAgent := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "PreToolUse", SessionID: "root", Tool: "Agent", ToolUseID: "ag1"},
			{Received: at(3), Event: "Notification", SessionID: "root", NotificationType: "worker_permission_prompt", Message: "Worker needs Bash"},
			{Received: at(4), Event: "PostToolUse", SessionID: "root", Tool: "Agent", ToolUseID: "ag1"},
		}
		gotAgent := runParity(t, "wp-agent-post", evsAgent, makeSnap, nil)
		if gotAgent.Agents[0].Ask != nil {
			t.Fatalf("worker_permission_prompt survived PostToolUse(Agent): %+v", gotAgent.Agents[0].Ask)
		}

		// Native transcript advancing past worker_permission_prompt supersedes it even
		// if the lead's long-lived Agent tool is still in openCalls.
		makeSeenSnap := func() model.Snapshot {
			return model.Snapshot{Agents: []model.Agent{{ID: "root", Kind: "claude", Status: model.Active, StatusAt: base, Seen: at(10)}}}
		}
		evsOpenAgent := []HookEvent{
			{Received: at(1), Event: "UserPromptSubmit", SessionID: "root"},
			{Received: at(2), Event: "PreToolUse", SessionID: "root", Tool: "Agent", ToolUseID: "ag1"},
			{Received: at(3), Event: "Notification", SessionID: "root", NotificationType: "worker_permission_prompt", Message: "Worker needs Bash"},
		}
		gotSeen := runParity(t, "wp-native-seen", evsOpenAgent, makeSeenSnap, map[string]map[string]bool{"": {"ag1": true}})
		if gotSeen.Agents[0].Ask != nil {
			t.Fatalf("worker_permission_prompt hijacked Agent callID and resisted newer native Seen: %+v", gotSeen.Agents[0].Ask)
		}
	})
}
