package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/statefile"
)

func TestTaskListCountsBackupDiagnosticsReadOnly(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, raw := range []string{`{"id":`, `{"version":2,"id":[]}`} {
		t.Run(raw, func(t *testing.T) {
			root := inboxEnvironment(t)
			writeTeamTask(t, providers.TaskMeta{ID: "readable", Status: providers.TaskQueued, Profile: "saved"})
			writeTeamTask(t, providers.TaskMeta{ID: "broken", Status: providers.TaskDone})
			dir, _ := providers.TasksDir()
			if err := os.Mkdir(filepath.Join(dir, ".queue.lock"), 0700); err != nil {
				t.Fatal(err)
			}
			dirs, err := statefile.DefaultDirs()
			if err != nil {
				t.Fatal(err)
			}
			snap, err := statefile.TakeSnapshot(dirs, statefile.ReasonHourly, "", false)
			if err != nil {
				t.Fatal(err)
			}
			path, _ := providers.TaskFile("broken", "meta.json")
			if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			before := inboxState(t, root)
			warnings := statefile.Warnings()
			_, readErr := providers.ReadTaskReadOnly("broken")
			if readErr == nil {
				t.Fatal("invalid task became readable")
			}
			for range 3 {
				text := fmt.Errorf("task wrapper: %w", readErr).Error()
				if !strings.Contains(text, "--at "+snap.ID+" --only tasks/broken/meta.json") {
					t.Fatalf("restore command missing: %q", text)
				}
			}
			out, err := capture(t, func() error { return taskList([]string{"--counts"}) })
			if control.ExitCode(err) != 1 {
				t.Fatalf("damaged task must still fail explicitly: %v", err)
			}
			assertTaskCountsJSON(t, out, `{"unit":"executions","total":1,"by_status":{"running":0,"starting":0,"queued":1},"by_profile_model":[{"profile":"saved","model":null,"total":1,"by_status":{"running":0,"starting":0,"queued":1}}]}`)
			if !reflect.DeepEqual(before, inboxState(t, root)) || !reflect.DeepEqual(warnings, statefile.Warnings()) {
				t.Fatal("read-only task diagnostics changed fixture state or warnings")
			}
		})
	}
}
