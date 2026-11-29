package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

func TestClaudeBackgroundLifecycle(t *testing.T) {
	data, err := os.ReadFile("testdata/claude-background.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	f := newClaudeFile("")
	a := model.Agent{ID: "root"}
	s := model.Snapshot{Agents: []model.Agent{a}}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for i, line := range lines {
		var o object
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			t.Fatal(err)
		}
		f.applyRecord(o, &a, &s, map[string]string{}, time.Time{})
		if i == 2 {
			s.Agents[0] = a
			r := state.Of(s, time.Time{}, time.Now())
			if r.State != state.Done || r.Background != 1 || state.Text(r) != "回合结束 · 后台 1 个命令运行中" {
				t.Fatalf("after end turn: %+v", r)
			}
		}
	}
	if len(a.Background) != 0 {
		t.Fatalf("notification left tasks: %+v", a.Background)
	}
}

func TestClaudeBackgroundClearedOnProcessExit(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	data, err := os.ReadFile("testdata/claude-background.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	path := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines[:3], "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := model.Manifest{Version: 1, ID: "background-exit", Profile: model.Profile{Engine: "claude"}, RootSessionID: "s", Transcript: path}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	if s := Load(m); len(s.Agents[0].Background) != 1 {
		t.Fatalf("before exit: %+v", s.Agents[0].Background)
	}
	exited := time.Date(2026, 11, 1, 10, 1, 0, 0, time.UTC)
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Exited: &exited}); err != nil {
		t.Fatal(err)
	}
	if s := Load(m); len(s.Agents[0].Background) != 0 {
		t.Fatalf("after exit: %+v", s.Agents[0].Background)
	}
}

func TestClaudeBackgroundStopAndHook(t *testing.T) {
	for _, tool := range []string{"KillShell", "TaskStop"} {
		t.Run(tool, func(t *testing.T) {
			f := newClaudeFile("")
			now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			a := model.Agent{Background: map[string]model.BackgroundTask{"bg": {Started: now}}}
			input := object{"shell_id": "bg", "task_id": "bg"}
			f.applyRecord(claudeAssistant("2026-01-01T00:00:01Z", "tool_use", object{"type": "tool_use", "id": "stop", "name": tool, "input": input}), &a, nil, nil, time.Time{})
			f.applyRecord(claudeRec("user", "2026-01-01T00:00:02Z", object{"content": []any{object{"type": "tool_result", "tool_use_id": "stop"}}}, nil), &a, nil, nil, time.Time{})
			if len(a.Background) != 0 {
				t.Fatalf("still running: %+v", a.Background)
			}
		})
	}
	f := newClaudeFile("")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	a := model.Agent{Background: map[string]model.BackgroundTask{"old": {Started: now}}}
	tasks := []HookBackgroundTask{{ID: "hook", Type: "shell", Description: "test"}, {ID: "sub", Type: "subagent"}}
	f.reconcileBackground(&a, []HookEvent{{Event: "Stop", Received: now.Add(time.Second), Background: &tasks}})
	if len(a.Background) != 1 || a.Background["hook"].Description != "test" {
		t.Fatalf("hook: %+v", a.Background)
	}
	f.endBackground(&a, "<task-notification><task-id>hook</task-id><status>stopped</status></task-notification>", now.Add(2*time.Second))
	f.reconcileBackground(&a, []HookEvent{{Event: "Stop", Received: now.Add(time.Second), Background: &tasks}})
	if len(a.Background) != 0 {
		t.Fatalf("later notification: %+v", a.Background)
	}

	a.Background = map[string]model.BackgroundTask{"old": {Started: now}}
	s := model.Snapshot{Agents: []model.Agent{a}}
	settleBeforeLaunch(&s, now.Add(time.Minute))
	if len(s.Agents[0].Background) != 0 {
		t.Fatal("old task survived relaunch")
	}
}

func TestOldHookBooleanKeepsEvent(t *testing.T) {
	var event HookEvent
	if err := json.Unmarshal([]byte(`{"hook_event_name":"Stop","agent_id":"worker","background_tasks":true}`), &event); err != nil {
		t.Fatal(err)
	}
	if event.Event != "Stop" || event.AgentID != "worker" || event.Background != nil {
		t.Fatalf("old hook: %+v", event)
	}
}

func TestHookBackgroundShellsRoundTrip(t *testing.T) {
	tasks := []HookBackgroundTask{{ID: "bg-1", Type: "shell", Description: "test"}}
	encoded, err := json.Marshal(HookEvent{Event: "Stop", Background: &tasks})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"background_shells"`) {
		t.Fatalf("encoded: %s", encoded)
	}
	var event HookEvent
	if err := json.Unmarshal(encoded, &event); err != nil {
		t.Fatal(err)
	}
	if event.Background == nil || len(*event.Background) != 1 || (*event.Background)[0].ID != "bg-1" {
		t.Fatalf("decoded: %+v", event)
	}
}
