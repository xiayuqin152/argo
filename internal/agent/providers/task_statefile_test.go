package providers

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/statefile/statefiletest"
)

// A2 task records have no version: they read through step 0→1 in memory,
// unchanged on disk until the next write, which keeps the A2 bytes aside.
func TestA2TaskRecordUpgradesOnTheNextWrite(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "loom", "tasks", "t-a2done", "meta.json")
	raw := statefiletest.Install(t, "state/tasks/t-a2done/meta.json", path)
	got, err := ReadTask("t-a2done")
	if err != nil || got.Status != TaskDone || got.Autonomy != AutonomyWorkspace || got.Name != "补测试" || got.Workdir != "/work/repo-a" {
		t.Fatalf("read back %+v %v", got, err)
	}
	if list, err := ListTasks(); err != nil || len(list) != 1 {
		t.Fatalf("list %+v %v", list, err)
	}
	if !bytes.Equal(statefiletest.Read(t, path), raw) {
		t.Fatal("a read rewrote a record a runner may own")
	}
	if err := writeTask(got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(statefiletest.Read(t, path)), `"version": 2`) {
		t.Fatalf("not written at version 2: %s", statefiletest.Read(t, path))
	}
	if b := statefiletest.Siblings(t, path, ".pre-v2-"); len(b) != 1 || !bytes.Equal(statefiletest.Read(t, b[0]), raw) {
		t.Fatalf("backup %v", b)
	}
}

// Records from before v1.23 used other state names and had no autonomy;
// step 0→1 maps them (it replaced the read-time fallback).
func TestPreV123TaskStatesMapThroughTheStep(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	for old, want := range map[string]string{"pending": TaskStarting, "completed": TaskDone, "stopped": TaskCancelled} {
		id := "t-" + old
		b, _ := json.Marshal(map[string]any{"id": id, "cli": "claude", "status": old, "created": "2026-01-01T00:00:00Z"})
		statefiletest.Write(t, filepath.Join(state, "loom", "tasks", id, "meta.json"), b)
		got, err := ReadTask(id)
		if err != nil || got.Status != want || got.Autonomy != AutonomyFull {
			t.Fatalf("%s: %+v %v", old, got, err)
		}
	}
}

// A runner's late write after its task directory was removed fails as it
// did before D68; it does not recreate the directory.
func TestTaskWriteDoesNotRecreateARemovedTask(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	path := filepath.Join(state, "loom", "tasks", "t-a2done", "meta.json")
	statefiletest.Install(t, "state/tasks/t-a2done/meta.json", path)
	got, err := ReadTask("t-a2done")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(got); err == nil {
		t.Fatal("write into a removed task succeeded")
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("task directory came back: %v", err)
	}
}
