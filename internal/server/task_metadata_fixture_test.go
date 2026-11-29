package server

import (
	"encoding/json"
	"fmt"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func initialOpenWriteJSON(path string, value any) {
	b, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0600); err != nil {
		panic(err)
	}
}

func initialOpenFixture(t *testing.T, workers, events int) (string, int64, int64, int64) {
	t.Helper()
	base := t.TempDir()
	state := filepath.Join(base, "state")
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("HOME", base)
	nativeHome := filepath.Join(base, "native-home")
	t.Setenv("CODEX_HOME", nativeHome)
	work := filepath.Join(base, "work")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	run := "20261114-000000-initialopen"
	transcript := filepath.Join(nativeHome, "sessions", "2026", "11", "14", "rollout-root.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
		t.Fatal(err)
	}
	root := map[string]any{
		"timestamp": "2026-11-14T00:00:00Z",
		"type":      "session_meta",
		"payload":   map[string]any{"id": "root", "cwd": work},
	}
	initialOpenWriteJSON(transcript, root)
	created := time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC)
	m := model.Manifest{
		Version: 1,
		ID:      run, Created: created, CWD: work, WorkspaceID: "ws-fixture",
		Profile:       model.Profile{Name: "fixture", Engine: "codex", NativeHome: nativeHome},
		RootSessionID: "root", Transcript: transcript, NativeHome: nativeHome,
		LaunchID: "fixture-launch",
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	var metaBytes, eventBytes, promptBytes int64
	for i := 0; i < workers; i++ {
		id := fmt.Sprintf("t%04d", i)
		dir := filepath.Join(tasksDir, id)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		parent, level := "", 1
		started, finished := created.Add(time.Minute), created.Add(2*time.Minute)
		meta := providers.TaskMeta{
			ID: id, TaskID: "family-" + id, ProtocolVersion: providers.TaskProtocolVersion,
			Coordination: &providers.TaskCoordination{NativeComplete: true},
			Profile:      "fixture", NativeHome: nativeHome, HomeSource: "declared",
			WriteRoot: work, Name: "synthetic worker " + id, CLI: "codex", Engine: "codex",
			Role: "scout", Autonomy: providers.AutonomyReadonly, Run: run,
			ParentTaskID: &parent, Level: &level, Workdir: work,
			Status: providers.TaskDone, Created: created, Started: &started, Finished: &finished,
			Report: &providers.TaskReport{
				Status: "done", Summary: "synthetic result", Changed: []string{}, Commits: []string{},
				Verified:    []providers.VerifiedStep{{Cmd: "synthetic-fixture", OK: true}},
				Assumptions: []string{}, Blockers: []string{},
			},
		}
		doc := struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{Version: 2, TaskMeta: meta}
		metaPath := filepath.Join(dir, "meta.json")
		initialOpenWriteJSON(metaPath, doc)
		prompt := []byte("synthetic assignment; no real task or message content\n")
		if err := os.WriteFile(filepath.Join(dir, "prompt.md"), prompt, 0600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(filepath.Join(dir, "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		enc := json.NewEncoder(f)
		for j := 0; j < events; j++ {
			var record any
			switch {
			case j == 0:
				record = map[string]any{"type": "thread.started", "thread_id": "native-" + id}
			case j == events-1:
				record = map[string]any{"type": "turn.completed"}
			default:
				record = map[string]any{"type": "item.completed", "item": map[string]any{
					"type": "agent_message", "id": fmt.Sprintf("message-%d", j),
					"text": fmt.Sprintf("synthetic worker %s event %d", id, j),
				}}
			}
			if err := enc.Encode(record); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		for path, total := range map[string]*int64{metaPath: &metaBytes, filepath.Join(dir, "events.jsonl"): &eventBytes, filepath.Join(dir, "prompt.md"): &promptBytes} {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			*total += info.Size()
		}
	}
	return run, metaBytes, eventBytes, promptBytes
}
