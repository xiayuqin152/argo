package main

import (
	"encoding/json"
	"os"
	"os/exec"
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

func TestTaskResultRequiresTaskRecord(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	const id = "worker"
	check := func(label string, code int, want string) {
		t.Helper()
		out, err := capture(t, func() error { return taskCommand([]string{"result", id}) })
		if control.ExitCode(err) != code || out != want {
			t.Errorf("%s: exit=%d output=%q err=%v", label, control.ExitCode(err), out, err)
		}
	}
	check("missing task", control.CodeUsage, "")
	writeTeamTask(t, providers.TaskMeta{ID: id, Status: providers.TaskStarting})
	check("no output yet", 0, "")
	path, _ := providers.TaskFile(id, "output.md")
	if err := os.WriteFile(path, []byte("answer"), 0600); err != nil {
		t.Fatal(err)
	}
	check("output so far", 0, "answer\n")
	meta, _ := providers.TaskFile(id, "meta.json")
	if err := os.WriteFile(meta, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	check("unreadable task", control.CodeFailed, "")
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	check("orphaned output", control.CodeUsage, "")
}

func TestTaskWaitActiveSelectedTaskRemoved(t *testing.T) {
	if isolate(t) {
		return
	}
	summaryTestEnv(t)
	writeTeamTask(t, activeWaitFixture("gone", "team"))
	path, err := providers.TaskFile("gone", "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	out, err := capture(t, func() error {
		done := make(chan error, 1)
		go func() {
			done <- taskWait([]string{"--active", "--run", "team", "--summary", "--timeout", "1s"})
		}()
		// Remove the selected execution only after the CLI enters the wait.
		for observationDeadlineWaiters(t) == 0 {
			select {
			case err := <-done:
				t.Fatal("wait ended before removal", err)
			case <-time.After(time.Millisecond):
			}
		}
		if err := os.Rename(path, path+".aside"); err != nil {
			t.Error(err)
		}
		return <-done
	})
	if control.ExitCode(err) != control.CodeUsage || err.Error() != "任务不存在：gone" || out != "" {
		t.Fatalf("selected record removed: exit=%d err=%v stdout=%q", control.ExitCode(err), err, out)
	}
}

// Each short wait runs in a fresh process. Even an old task gets its full
// missing-owner grace, but switching observers must not restart that grace.
func TestTaskWaitShortInvocationsConvergeLostRunner(t *testing.T) {
	if isolate(t) {
		return
	}
	inboxEnvironment(t)
	bin := sharedLoomd(t)
	exited := exec.Command("true")
	if err := exited.Run(); err != nil {
		t.Fatal(err)
	}
	meta := inboxRecord("lost", "team")
	meta.Status, meta.RunnerPID, meta.PID = providers.TaskRunning, exited.Process.Pid, exited.Process.Pid
	meta.Created = time.Now().Add(-time.Hour)
	meta.Started = &meta.Created
	writeTeamTask(t, meta)
	start := time.Now()
	for attempt := 1; attempt <= 3; attempt++ {
		cmd := exec.Command(bin, "task", "wait", meta.ID, "--timeout", "1", "--json")
		out, err := cmd.Output()
		var rows []providers.TaskMeta
		if json.Unmarshal(out, &rows) != nil || len(rows) != 1 || rows[0].ID != meta.ID {
			t.Fatalf("wait %d: %q %v", attempt, out, err)
		}
		row, code := rows[0], cmd.ProcessState.ExitCode()
		t.Logf("wait %d after %s: exit %d, %s", attempt, time.Since(start), code, row.Status)
		if code == control.CodeWaitTimeout && row.Status == providers.TaskRunning && row.Outcome == providers.OutcomeRunning {
			continue
		}
		if time.Since(start) < 2*time.Second || code != control.CodeFailed || row.Status != providers.TaskCrashed ||
			row.Outcome != providers.OutcomeFailed || row.ErrorCode != "runner_lost" || row.Finished == nil {
			t.Fatalf("unexpected wait %d: exit=%d task=%+v", attempt, code, row)
		}
		stored, err := providers.ReadTaskReadOnly(meta.ID)
		if err != nil || stored.Status != row.Status || stored.ErrorCode != row.ErrorCode {
			t.Fatalf("lost runner was not settled on disk: %+v %v", stored, err)
		}
		return
	}
	t.Fatal("three independent short waits left the lost runner running")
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
	for _, value := range []string{"soon", "9223372037", "18446744074", "9223372037s"} {
		if d, err := parseTimeout(value); control.ExitCode(err) != control.CodeUsage {
			t.Errorf("--timeout %s: got %s, %v", value, d, err)
		}
	}
	if d, err := parseTimeout("9223372036"); err != nil || d != 9223372036*time.Second {
		t.Errorf("largest whole seconds: %s %v", d, err)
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
