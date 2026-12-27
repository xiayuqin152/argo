package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestTaskListSummaryReflectsQueueDrain(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	writeTeamTask(t, providers.TaskMeta{ID: "prerequisite", Status: providers.TaskFailed, Created: at})
	writeTeamTask(t, providers.TaskMeta{
		ID: "dependent", ProtocolVersion: providers.TaskProtocolVersion, Status: providers.TaskQueued,
		After: []string{"prerequisite"}, Created: at.Add(time.Second),
	})
	out, err := capture(t, func() error { return taskList([]string{"--summary"}) })
	if err != nil {
		t.Fatal(err)
	}
	var rows []taskListSummary
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != "dependent" || rows[0].Status != providers.TaskQueued || rows[0].Outcome != providers.OutcomeBlocked || rows[1].ID != "prerequisite" {
		t.Fatalf("expected newest-first summary with the drained outcome, got %+v", rows)
	}
}

// BenchmarkTaskList4000 measures repeated CLI list calls against synthetic
// task metadata with warm filesystem and decoded metadata caches.
func BenchmarkTaskList4000(b *testing.B) {
	const size = 4000
	b.Setenv("XDG_STATE_HOME", b.TempDir())
	dir, err := providers.TasksDir()
	if err != nil {
		b.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range size {
		id := fmt.Sprintf("task-%04d", i)
		meta := struct {
			Version int `json:"version"`
			providers.TaskMeta
		}{2, providers.TaskMeta{
			ID: id, TaskID: fmt.Sprintf("task-%04d", i-i%4), Name: "synthetic task",
			Status: providers.TaskDone, CLI: "codex", Profile: "Codex", Model: "synthetic-model",
			Created: at.Add(time.Duration(i*7919%size) * time.Second),
			Report:  &providers.TaskReport{Status: "done", Summary: "Synthetic task completed"},
		}}
		data, err := json.Marshal(meta)
		if err != nil {
			b.Fatal(err)
		}
		taskDir := filepath.Join(dir, id)
		if err := os.MkdirAll(taskDir, 0700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(taskDir, "meta.json"), data, 0600); err != nil {
			b.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"summary", []string{"--summary"}},
		{"counts", []string{"--counts"}},
		{"counts-latest", []string{"--counts", "--latest"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			discard, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
			if err != nil {
				b.Fatal(err)
			}
			defer discard.Close()
			stdout := os.Stdout
			os.Stdout = discard
			defer func() { os.Stdout = stdout }()
			if err := taskList(tc.args); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				if err := taskList(tc.args); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
