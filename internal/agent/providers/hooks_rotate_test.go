package providers

import (
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/logrotate"
)

// events.jsonl rotates by size (api.md v1.22 #15); the run's state still
// sees every event, also with a reader that kept its offset across the
// rotation.
func TestHookEventsRotateWithoutLosingState(t *testing.T) {
	if isolate(t) {
		return
	}
	old := HookEventsLog
	HookEventsLog = logrotate.Options{MaxSize: 600, Files: 3}
	t.Cleanup(func() { HookEventsLog = old })
	m := hookRun(t, "rotate-run")
	dir, _ := store.Dir(m.ID)
	path := filepath.Join(dir, "events.jsonl")
	// A permission request first, then enough events to rotate it out of
	// the current file.
	hook(t, map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": "root"})
	hook(t, map[string]any{"hook_event_name": "PermissionRequest", "session_id": "root", "tool_name": "Bash", "tool_input": map[string]any{"command": "make deploy"}})
	live := &hookLog{}
	if err := live.read(path); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		hook(t, map[string]any{"hook_event_name": "PreToolUse", "session_id": "root", "agent_id": "helper", "tool_name": "Read", "tool_input": map[string]any{"file_path": "/tmp/some/long/path/to/read.go"}})
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("events.jsonl never rotated: %v", err)
	}
	total := len(events(t, m))
	if total != 5 {
		t.Fatalf("fresh reader sees %d of 5 events", total)
	}
	if err := live.read(path); err != nil || len(live.events) != 5 {
		t.Fatalf("reader across the rotation: %d events, %v", len(live.events), err)
	}
	s := model.Snapshot{Agents: []model.Agent{{ID: "root", Status: model.Active}}}
	readHooks(m, &s, live)
	if a := s.Agents[0].Ask; a == nil || a.Kind != "permission" {
		t.Fatalf("permission lost with the rotation: %+v", s.Agents[0].Ask)
	}
	// A long-running Agent keeps writing, but the incremental reader must
	// drop events that have rotated out of the three retained log files.
	for i := 0; i < 200; i++ {
		hook(t, map[string]any{"hook_event_name": "Stop", "session_id": "root"})
		if err := live.read(path); err != nil {
			t.Fatal(err)
		}
		fresh := events(t, m)
		if len(live.events) != len(fresh) {
			t.Fatalf("after append %d: cached %d events, retained files contain %d", i, len(live.events), len(fresh))
		}
	}
}
