package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/statefile"
)

func TestTerminalDiagnosticsCallerGate(t *testing.T) {
	if isolate(t) {
		return
	}
	// No terminal, HTTP server or paid CLI is needed to verify process claims.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	const method = "ui.terminal.diagnostics"
	if err := s.ControlGate(os.Getpid(), &control.Request{Method: method, Run: "missing"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("forged run: %v", err)
	}
	if err := s.ControlGate(os.Getpid(), &control.Request{Method: method, Terminal: "missing"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("forged terminal: %v", err)
	}
	const run = "diagnostic-caller"
	if err := store.Create(model.Manifest{Version: 1, ID: run, WorkspaceID: "w1"}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(run, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.ControlGate(os.Getpid(), &control.Request{Method: method, Run: run}); err != nil {
		t.Fatalf("proved caller: %v", err)
	}
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "diagnostic-worker", "meta.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, autonomy := range []string{providers.AutonomyShell, providers.AutonomyFull} {
		data, _ := json.Marshal(struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{99, providers.TaskMeta{ID: "diagnostic-worker", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude", Autonomy: autonomy, Status: providers.TaskRunning, PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()), Created: time.Now()}})
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		warnings := statefile.Warnings()
		for _, claimed := range []string{"", "diagnostic-worker"} {
			err := s.ControlGate(os.Getpid(), &control.Request{Method: method, Run: run, Task: claimed})
			if (err == nil) != (autonomy == providers.AutonomyFull) {
				t.Fatalf("autonomy %s, claim %q: %v", autonomy, claimed, err)
			}
		}
		after, err := os.Stat(path)
		got, readErr := os.ReadFile(path)
		entries, dirErr := os.ReadDir(filepath.Dir(path))
		if err != nil || readErr != nil || dirErr != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || string(got) != string(data) || len(entries) != 1 || !reflect.DeepEqual(warnings, statefile.Warnings()) {
			t.Fatal("diagnostic caller gate changed task state or warnings")
		}
	}
	if err := os.WriteFile(path, []byte("{truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.ControlGate(os.Getpid(), &control.Request{Method: method, Run: run, Task: "diagnostic-worker"}); err == nil {
		t.Fatal("damaged caller task must fail closed")
	}
}
