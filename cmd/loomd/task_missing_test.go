package main

import (
	"strings"
	"testing"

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
