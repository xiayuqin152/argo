package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/supervise"
	"loom/internal/testisolate"
)

// IN-09: a supervisor from before supervisor.start/exec existed holds the
// lock. stop must still refuse to signal it, and the refusal must name the
// PID and the next step instead of ending at 「身份记录不完整」.
func TestStopNamesTheNextStepForAnUnrecordedSupervisor(t *testing.T) {
	testisolate.RequirePrivate(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	yes, err := exec.LookPath("yes")
	if err != nil {
		t.Skip("yes is not available")
	}
	// The kernel executable must be named loomd and argv[1] must be
	// _supervise, like the old supervisor on a real dev machine.
	bin := filepath.Join(t.TempDir(), "argo")
	data, err := os.ReadFile(yes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, data, 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "_supervise")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for deadline := time.Now().Add(5 * time.Second); !isLoomdSubcommand(pid, "_supervise"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("fixture did not become an argo _supervise process")
		}
	}

	sdir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sdir, 0700); err != nil {
		t.Fatal(err)
	}
	// Hold the lock the way the old supervisor does, with only its pid.
	lock, err := os.OpenFile(supervise.PIDFile(sdir), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.WriteString(strconv.Itoa(pid) + "\n"); err != nil {
		t.Fatal(err)
	}

	err = stopCommand()
	if err == nil {
		t.Fatal("stop accepted a supervisor without identity records")
	}
	msg := err.Error()
	for _, want := range []string{"拒绝停止", "旧版看护进程（pid " + strconv.Itoa(pid) + "）", "kill " + strconv.Itoa(pid), "argo serve --daemon", "README「旧版看护进程」"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("refusal lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "\n") {
		t.Fatalf("main prints one line; the hint must not rely on line breaks: %q", msg)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("stop signalled the unverified supervisor: %v", err)
	}

	// A lock holder that is not loomd _supervise gets no "old supervisor"
	// story: the user must not be told to kill an unrelated process.
	if hint := supervisorNextStep(os.Getpid(), errSupervisorUnrecorded); hint != "" {
		t.Fatalf("hint for a foreign process: %q", hint)
	}
}
