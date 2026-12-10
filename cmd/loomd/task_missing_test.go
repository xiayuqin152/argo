package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
)

// Audit #11: waiting on or reading events of a task that does not exist is a
// usage error, and it does not print the task directory.
func TestTaskWaitAndEventsRejectAMissingTask(t *testing.T) {
	if isolate(t) {
		return
	}
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	for name, run := range map[string]func([]string) error{"wait": taskWait, "events": taskEvents} {
		err := run([]string{"20261102-000000-deadbeef"})
		if err == nil || control.ExitCode(err) != control.CodeUsage || control.ExitCode(err) == control.CodeWaitTimeout {
			t.Fatalf("%s: exit %d, err %v", name, control.ExitCode(err), err)
		}
		if err.Error() != "任务不存在：20261102-000000-deadbeef" || strings.Contains(err.Error(), state) || strings.Contains(err.Error(), "/") {
			t.Fatalf("%s: message %q", name, err)
		}
	}
	// one missing id among several fails the whole wait before it blocks
	if err := taskWait([]string{"20261102-000000-deadbeef", "other", "--timeout", "1"}); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("multi-wait: %v", err)
	}
}

// Exit 2 is only ever a usage error; an observation timeout is 124.
func TestTaskUsageErrorsAreNotTheWaitTimeout(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for name, run := range map[string]func([]string) error{"wait": taskWait, "events": taskEvents} {
		for _, args := range [][]string{{"--no-such-flag", "x"}, {}, {"x", "--timeout", "soon"}} {
			if err := run(args); control.ExitCode(err) != control.CodeUsage {
				t.Fatalf("%s %v: exit %d, err %v", name, args, control.ExitCode(err), err)
			}
		}
	}
	if _, err := parseTimeout("soon"); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("--timeout soon: %v", err)
	}
	if control.CodeWaitTimeout != 124 || control.CodeWaitTimeout == control.CodeUsage {
		t.Fatalf("timeout code = %d", control.CodeWaitTimeout)
	}
	running := []providers.TaskMeta{{ID: "r", Status: providers.TaskRunning}}
	if code := taskWaitCode(running, false, false); code != control.CodeWaitTimeout {
		t.Fatalf("a running task = exit %d, want 124", code)
	}
	if code := taskWaitCode(nil, false, true); code != control.CodeWaitTimeout {
		t.Fatalf("timed out = exit %d, want 124", code)
	}
	if code := taskWaitCode([]providers.TaskMeta{{ID: "b", Status: providers.TaskDone, Outcome: providers.OutcomeBlocked}, running[0]}, false, false); code != 3 {
		t.Fatalf("blocked beats running: %d", code)
	}
}

// K13: `argo task _drain --once` calls providers.DrainQueue() directly instead
// of RunQueueWaker(), so it drains queued tasks even when .drain.lock is held.
func TestTaskDrainOnceCommand(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	state := filepath.Join(base, "state")
	cfgDir := filepath.Join(base, "config", "loom")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"tasks":{"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))

	for _, bad := range [][]string{{"_drain", "--bad"}, {"_drain", "--once", "extra"}} {
		err := taskCommand(bad)
		if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "usage: argo task _drain [--once]") {
			t.Fatalf("taskCommand(%v) = %v (exit %d), want usage error", bad, err, control.ExitCode(err))
		}
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(tasksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockFile, err := os.OpenFile(filepath.Join(tasksDir, ".drain.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("flock .drain.lock: %v", err)
	}

	marker := filepath.Join(base, "drained.marker")
	fakeExe := filepath.Join(base, "fake-argo")
	if err := os.WriteFile(fakeExe, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+marker+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeQueued := func(id string) {
		t.Helper()
		dir := filepath.Join(tasksDir, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		wd := t.TempDir()
		meta := providers.TaskMeta{
			ID: id, ProtocolVersion: providers.TaskProtocolVersion,
			CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: providers.AutonomyFull, Status: providers.TaskQueued,
			QueueReason: providers.QueueLimitTotal,
			Created:     time.Now().UTC(), Workdir: wd, WriteRoot: wd,
			Executable: fakeExe,
		}
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte("p"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Plain `_drain` returns early when .drain.lock is held, leaving q1 queued.
	writeQueued("q1")
	if err := taskCommand([]string{"_drain"}); err != nil {
		t.Fatalf("taskCommand(_drain): %v", err)
	}
	if got, err := providers.ReadTask("q1"); err != nil || got.Status != providers.TaskQueued {
		t.Fatalf("plain _drain should not drain while lock held: %+v %v", got, err)
	}

	// `_drain --once` invokes DrainQueue directly and claims q1 despite the lock.
	if err := taskCommand([]string{"_drain", "--once"}); err != nil {
		t.Fatalf("taskCommand(_drain --once): %v", err)
	}
	if got, err := providers.ReadTask("q1"); err != nil || got.Status == providers.TaskQueued {
		t.Fatalf("_drain --once did not drain queued task while .drain.lock held: %+v %v", got, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(marker); err == nil && strings.Contains(string(b), "task _run q1") {
			break
		}
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(marker)
			t.Fatalf("fake runner did not record `task _run q1`; marker=%q", string(b))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
