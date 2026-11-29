package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
	"loom/internal/ptyd"
)

// Re-exec the test binary through a shell that ignores HUP/INT/PIPE, just
// like nohup/background test runners. The outer process audits exact process
// identities after all newEnv cleanups and the inner test process have ended.
func TestNewEnvReapsTerminalsWithIgnoredSignals(t *testing.T) {
	// Serial: the same test name runs as the inner helper process, and its
	// subtests call newEnv (t.Setenv) which a parallel parent forbids.
	const ledgerEnv = "LOOM_TEST_TERMINAL_PIDS"
	if ledger := os.Getenv(ledgerEnv); ledger != "" {
		record := func(t *testing.T, pid int) procid.Info {
			t.Helper()
			p, ok := procid.Stat(pid)
			if !ok || p.Start == "" || p.Zombie {
				t.Fatalf("cannot identify test process %d", pid)
			}
			f, err := os.OpenFile(ledger, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
			if err != nil {
				t.Fatal(err)
			}
			err = json.NewEncoder(f).Encode(p)
			closeErr := f.Close()
			if err != nil || closeErr != nil {
				t.Fatalf("record process: %v %v", err, closeErr)
			}
			return p
		}
		t.Run("signals", func(t *testing.T) {
			e := newEnv(t)
			for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGINT, syscall.SIGPIPE} {
				t.Run(sig.String(), func(t *testing.T) {
					term, err := e.s.PTY.Create(ptyd.CreateSpec{CWD: e.home, Command: []string{"/bin/sleep", "600"}})
					if err != nil {
						t.Fatal(err)
					}
					record(t, term.PID)
					if err := syscall.Kill(term.PID, sig); err != nil {
						t.Fatal(err)
					}
					for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
						got, err := e.s.PTY.Get(term.ID)
						if err != nil {
							t.Fatal(err)
						}
						if !got.Alive {
							if got.ExitCode == nil || *got.ExitCode != 128+int(sig) {
								t.Fatalf("signal %v: exit=%v", sig, got.ExitCode)
							}
							break
						}
						if time.Now().After(deadline) {
							t.Fatalf("terminal pid=%d inherited ignored %v", term.PID, sig)
						}
					}
				})
			}
		})
		t.Run("foreground-job-cleanup", func(t *testing.T) {
			e := newEnv(t)
			pidFile := filepath.Join(e.home, "job.pid")
			cli := filepath.Join(e.home, "fake-cli")
			// Keep running on HUP and record it outside newEnv's directory:
			// test cleanup must kill the group before ptyd's graceful hangup.
			// This also detects a missing fixture cleanup if Close is fixed.
			hupFile := filepath.Join(filepath.Dir(ledger), "hangup")
			writeExec(t, cli, "#!/bin/sh\ntrap 'printf hup >> \"$2\"' HUP\nsleep 600 &\nprintf '%s %s\\n' \"$$\" \"$!\" > \"$1\"\nwait\nwhile :; do sleep 600; done\n")
			term, err := e.s.PTY.Create(ptyd.CreateSpec{CWD: e.home,
				Command: []string{"/bin/bash", "--noprofile", "--norc", "-i"}})
			if err != nil {
				t.Fatal(err)
			}
			record(t, term.PID)
			if err := e.s.PTY.Input(term.ID, []byte(fmt.Sprintf("%q %q %q\n", cli, pidFile, hupFile))); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				b, err := os.ReadFile(pidFile)
				if err == nil && strings.TrimSpace(string(b)) != "" {
					var pid, childPID int
					if _, err := fmt.Sscan(string(b), &pid, &childPID); err != nil {
						t.Fatal(err)
					}
					job := record(t, pid)
					child := record(t, childPID)
					if job.PGID == term.PID || job.PGID != job.PID {
						t.Fatalf("job is not in its own foreground group: %+v (shell=%d)", job, term.PID)
					}
					if child.PGID != job.PGID {
						t.Fatalf("job child escaped foreground group: %+v", child)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("foreground job never started")
				}
			}
		})
		return
	}

	ledger := filepath.Join(t.TempDir(), "processes.jsonl")
	readProcesses := func() []procid.Info {
		t.Helper()
		b, err := os.ReadFile(ledger)
		if err != nil {
			t.Errorf("read process ledger: %v", err)
			return nil
		}
		var processes []procid.Info
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var p procid.Info
			if err := json.Unmarshal([]byte(line), &p); err != nil {
				t.Errorf("decode process ledger: %v", err)
				continue
			}
			processes = append(processes, p)
		}
		return processes
	}
	// A failing/mutated fixture must not make the regression test itself leak.
	t.Cleanup(func() {
		for _, p := range readProcesses() {
			current, ok := procid.Stat(p.PID)
			if p.PGID > 0 && p.PGID != syscall.Getpgrp() && ok && current.Start == p.Start && current.PGID == p.PGID {
				if err := syscall.Kill(-p.PGID, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
					t.Errorf("emergency cleanup pid=%d: %v", p.PID, err)
				}
			}
		}
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `trap '' HUP INT PIPE; exec "$@"`, "ignored-signals", exe,
		"-test.run=^TestNewEnvReapsTerminalsWithIgnoredSignals$", "-test.count=1", "-test.timeout=40s")
	cmd.Env = append(os.Environ(), ledgerEnv+"="+ledger)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("ignored-signal test process: %v\n%s", err, out)
	}
	processes := readProcesses()
	if len(processes) != 6 {
		t.Errorf("recorded %d test processes, want 3 signal targets, shell, foreground job and its child", len(processes))
	}
	for _, p := range processes {
		if procid.Start(p.PID) == p.Start {
			t.Errorf("process survived newEnv cleanup and test exit: pid=%d start=%s pgid=%d argv=%v", p.PID, p.Start, p.PGID, p.Argv)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(ledger), "hangup")); err == nil {
		t.Error("newEnv left test process cleanup to ptyd's graceful hangup")
	} else if !os.IsNotExist(err) {
		t.Error(err)
	}
}
