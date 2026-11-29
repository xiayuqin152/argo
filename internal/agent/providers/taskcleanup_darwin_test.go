package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestDarwinTaskGroupMembershipAtKillPrivate(t *testing.T) {
	testTaskGroupMembershipAtSignalPrivate(t, syscall.SIGKILL)
}

func TestDarwinTaskGroupEmptySignalOffline(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				signalErr error
				empty     bool
				readErr   error
				residue   bool
				complete  bool
			}{
				{"anchor_only", syscall.EPERM, true, nil, false, true},
				{"join_after_empty", syscall.EPERM, true, nil, true, false},
				{"member_remains", syscall.EPERM, false, nil, false, false},
				{"observation_failed", syscall.EPERM, true, syscall.EIO, false, false},
				{"identity_lost", errTaskGroupUnverified, true, nil, false, false},
				{"anchor_group_missing", syscall.ESRCH, true, nil, false, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					calls := 0
					cleanup := mockTaskSignals(t, func(pid int, got syscall.Signal) error {
						if pid != 100 || got != sig {
							t.Fatalf("unexpected signal: pid=%d signal=%v", pid, got)
						}
						calls++
						return tc.signalErr
					})
					group := cleanup.group.(*cleanupGroupFixture)
					group.empty, group.emptyErr = tc.empty, tc.readErr
					oldAlive := taskCleanupGroupAlive
					t.Cleanup(func() { taskCleanupGroupAlive = oldAlive })
					released := errors.Is(tc.signalErr, syscall.EPERM) && tc.empty && tc.readErr == nil
					probes := 0
					taskCleanupGroupAlive = func(pid int) bool {
						if pid != 100 || !group.closed || !released {
							t.Fatalf("invalid absence probe: pid=%d closed=%v released=%v", pid, group.closed, released)
						}
						probes++
						return tc.residue
					}
					meta := TaskMeta{PID: 100, ProcessStart: "original", StopRequested: true}
					if sig == syscall.SIGKILL {
						at := time.Now().Add(-taskStopGrace)
						meta.StopSignaled = &at
					}
					beforeTerm := meta.StopSignaled
					done, err := cleanup.advance(&meta, time.Now, taskStopGrace)
					if done != tc.complete || (err == nil) != tc.complete || calls != 1 || meta.StopSignaled != beforeTerm || meta.StopKilled != nil {
						t.Fatalf("done=%v err=%v calls=%d TERM=%v KILL=%v", done, err, calls, meta.StopSignaled, meta.StopKilled)
					}
					if group.closed != released || (probes == 1) != released || (cleanup.group == nil) != released {
						t.Fatalf("release=%v closed=%v probes=%d pin=%v", released, group.closed, probes, cleanup.group)
					}
					if !tc.complete && !errors.Is(err, errTaskGroupUnverified) {
						t.Fatalf("failed cleanup lost its error: %v", err)
					}
				})
			}
		})
	}
}

// Exercise the production ten-second grace, with only a private direct child.
func TestDarwinTaskStopGrace(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	script := taskTestScript(t, filepath.Join(dir, "ignore-term"), "trap '' TERM\nprintf ready > ready\nexec sleep 30")
	cmd := exec.Command(script)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "grace", Status: TaskRunning, RunnerPID: os.Getpid(), PID: cmd.Process.Pid, ProcessStart: ProcessStart(cmd.Process.Pid)}
	writeTaskFixture(t, meta, "private Darwin cancellation control")
	done := make(chan error, 1)
	go func() { done <- waitTaskProcess(meta, cmd, taskStopGrace, nil) }()
	waited := false
	t.Cleanup(func() {
		if waited {
			return
		}
		_ = cmd.Process.Kill()
		select {
		case <-done:
		case <-time.After(4 * time.Second):
			t.Error("private Wait did not finish")
		}
	})
	awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(dir, "ready")); return err == nil })
	if err := StopTask(meta.ID); err != nil {
		t.Fatal(err)
	}
	got, err := waitTask(meta.ID, 14*time.Second)
	if err != nil || got.Status != TaskCancelled || got.StopSignaled == nil || got.StopKilled == nil {
		t.Fatalf("Darwin TERM/KILL receipt: %+v %v", got, err)
	}
	if elapsed := got.StopKilled.Sub(*got.StopSignaled); elapsed < taskStopGrace || elapsed > taskStopGrace+2*time.Second {
		t.Fatalf("grace changed: %v", elapsed)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	waited = true
	if status := cmd.ProcessState.Sys().(syscall.WaitStatus); !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("private worker did not receive KILL: %v", status)
	}
	t.Logf("TERM-to-KILL=%v; private direct child Wait/reaped", got.StopKilled.Sub(*got.StopSignaled))
}
