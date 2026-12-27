package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"loom/internal/statefile/statefiletest"
	"loom/internal/supervise"
	"loom/internal/testisolate"
)

// IN-09: a supervisor from before supervisor.start/exec existed holds the
// lock. stop must still refuse to signal it, and the refusal must name the
// PID and the next step instead of ending at 「身份记录不完整」.
func TestStopNamesTheNextStepForAnUnrecordedSupervisor(t *testing.T) {
	testisolate.RequirePrivate(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	pid := startFakeLoomd(t, fakeLoomdBinary(t), "_supervise").Process.Pid
	sdir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}
	statefiletest.Write(t, supervise.PIDFile(sdir), []byte(strconv.Itoa(pid)+"\n"))

	err = stopCommand()
	if !errors.Is(err, errSupervisorUnrecorded) {
		t.Fatalf("stop without identity records: %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"拒绝停止", "旧版看护进程（pid " + strconv.Itoa(pid) + "）", "kill " + strconv.Itoa(pid), "原环境和启动参数", "argo serve --daemon", "README「旧版看护进程」"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "\n") {
		t.Fatalf("main prints one line; the hint must not rely on line breaks: %q", msg)
	}
	if out, err := capture(t, func() error { return statusCommand(nil) }); err != nil || !strings.Contains(out, "看护进程:    状态未验证") {
		t.Fatalf("unverified supervisor in status: %q, %v", out, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("stop signalled the unverified supervisor: %v", err)
	}

	// A lock holder that is not loomd _supervise gets no "old supervisor"
	// story: the user must not be told to kill an unrelated process.
	if hint := supervisorNextStep(os.Getpid(), errSupervisorUnrecorded); hint != "" {
		t.Fatalf("hint for a foreign process: %q", hint)
	}

	// A copied PID naming a real _supervise in a different state root
	// must not prompt the user to kill it.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if hint := supervisorNextStep(pid, errSupervisorUnrecorded); hint != "" {
		t.Fatalf("hint for a supervisor without this lock: %q", hint)
	}
}

func TestSupervisorIdentityFaultsAreNotLegacy(t *testing.T) {
	files := []string{"supervisor.start", "supervisor.exec"}
	for _, name := range files {
		t.Run(name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			sdir, err := superviseDir()
			if err != nil {
				t.Fatal(err)
			}
			lock, err := supervise.Lock(sdir)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			path := filepath.Join(sdir, name)
			check := func(cause error) {
				t.Helper()
				_, err := verifySupervisorPID(os.Getpid(), sdir)
				if err == nil || errors.Is(err, errSupervisorUnrecorded) || !strings.Contains(err.Error(), path) {
					t.Fatalf("lost identity error for %s: %v", name, err)
				}
				if cause != nil && !errors.Is(err, cause) {
					t.Fatalf("wrong cause for %s: %v, want %v", name, err, cause)
				}
				if cause != os.ErrNotExist && errors.Is(err, os.ErrNotExist) {
					t.Fatalf("read fault reported as missing: %v", err)
				}
			}
			if err := os.Link(path, path+".link"); err != nil {
				t.Fatal(err)
			}
			check(nil)
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			check(os.ErrNotExist)
			statefiletest.Write(t, path, []byte("  \n"))
			check(nil)

			// If the other file is missing, report the read fault first.
			for _, file := range files {
				if err := os.Remove(filepath.Join(sdir, file)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(path, path); err != nil {
				t.Fatal(err)
			}
			check(syscall.ELOOP)
		})
	}
}
