package providers_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/usagestats"
)

// The daemon's queue admission holds the providers queue lock while it calls
// the installed gate. Gate must refresh the passive index without calling
// Options.Runs/TaskRuns (which can take that same lock); otherwise a scheduled
// or waker-driven start can deadlock. This test uses the real DrainQueue path
// and a Runs callback that would take the queue lock if it were called.
func TestGateInsideQueueLockReadsFreshErrorsWithoutRuns(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	configDir := filepath.Join(base, "config", "loom")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"),
		[]byte(`{"tasks":{"upstream":true,"upstreamErrors":1,"upstreamSessions":1,"upstreamHold":"10m"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(base, "claude")
	if err := os.MkdirAll(claude, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	runsCalled := false
	svc, err := usagestats.New(usagestats.Options{
		StateFile: filepath.Join(base, "usage.json"),
		Location:  time.UTC,
		Now:       func() time.Time { return now },
		Homes:     []usagestats.Home{{Path: claude, Engine: "claude", Label: "Claude Code"}},
		Runs: func() ([]usagestats.Run, error) {
			runsCalled = true
			// Taking the queue lock here is exactly the inversion Gate must not
			// create: DrainQueue already holds it in the caller below.
			return nil, providers.DrainQueue()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}

	// No usage HTTP request, no Present: advance past presentTTL, then append
	// the error and enter through the daemon's queue admission path.
	now = now.Add(3 * time.Minute)
	sid := "aaaaaaaa-0000-0000-0000-000000000061"
	path := filepath.Join(claude, "projects", "-w", sid+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	rec := map[string]any{
		"type": "assistant", "timestamp": now.Format(time.RFC3339), "cwd": "/work/lock", "uuid": "u-" + sid, "isApiErrorMessage": true,
		"message": map[string]any{"id": "msg-" + sid, "model": "vendor/model-a", "role": "assistant", "content": []any{map[string]any{"type": "text", "text": "API Error: 503 no eligible upstream account"}}},
	}
	line, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(line, '\n'), 0600); err != nil {
		t.Fatal(err)
	}

	providers.SetUpstreamGate(func() (providers.UpstreamGate, error) {
		gate, err := svc.Gate()
		return gate.UpstreamGate, err
	})
	t.Cleanup(func() {
		providers.SetUpstreamGate(func() (providers.UpstreamGate, error) {
			return providers.UpstreamGate{Allowed: true, Mode: providers.UpstreamOpen, Limit: 1}, nil
		})
	})

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	id := "t-upstream-lock"
	dir := filepath.Join(tasksDir, id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	meta := providers.TaskMeta{
		ID: id, ProtocolVersion: providers.TaskProtocolVersion, CLI: "fake-cc", Engine: "claude",
		Status: providers.TaskQueued, QueueReason: providers.QueueLoad, Created: now, Workdir: base,
		Executable: "/bin/true", Name: "upstream lock",
	}
	doc, err := json.Marshal(struct {
		Version int `json:"version"`
		providers.TaskMeta
	}{Version: 1, TaskMeta: meta})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), doc, 0600); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- providers.DrainQueue() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DrainQueue deadlocked while Gate refreshed")
	}
	if runsCalled {
		t.Fatal("Gate called Options.Runs under the providers queue lock")
	}
	task, err := providers.ReadTask(id)
	if err != nil {
		t.Fatal(err)
	}
	if task.QueueReason != providers.QueueUpstream {
		t.Fatalf("queue reason %q, want %q", task.QueueReason, providers.QueueUpstream)
	}
}
