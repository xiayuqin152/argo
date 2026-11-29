package providers

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestHasChildStartedAfter(t *testing.T) {
	t.Parallel()
	// sh stands for the CLI; the sleep it starts is a command it is running.
	before := time.Now().Add(-time.Minute)
	cmd := exec.Command("sh", "-c", "sleep 30 & wait")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for !HasChildStartedAfter(cmd.Process.Pid, before) {
		if time.Now().After(deadline) {
			t.Fatal("a running child started after the last record was not seen")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if HasChildStartedAfter(cmd.Process.Pid, time.Now().Add(time.Minute)) {
		t.Fatal("a child that predates the last record counted as new work")
	}
	if HasChildStartedAfter(os.Getpid()+1<<20, before) {
		t.Fatal("a missing process has children")
	}
}
