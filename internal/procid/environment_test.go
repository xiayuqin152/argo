package procid

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestEnvRequiresTheObservedProcessIdentity(t *testing.T) {
	if !Supported() {
		t.Skip("process observation unavailable")
	}
	cmd := exec.Command("sleep", "30")
	cmd.Env = append(os.Environ(), "LOOM_ENV_SELECTED=child=value", "LOOM_ENV_UNREQUESTED=private")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	pid := cmd.Process.Pid
	start := Start(pid)
	// Start can precede exec publishing the new environ on Linux.
	var got map[string]string
	var ok bool
	for end := time.Now().Add(time.Second); ; {
		got, ok = Env(pid, start, "LOOM_ENV_SELECTED", "LOOM_ENV_ABSENT")
		if len(got) != 0 || time.Now().After(end) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !ok || len(got) != 1 || got["LOOM_ENV_SELECTED"] != "child=value" {
		t.Fatalf("selected child environment = %v, %v", got, ok)
	}
	for _, wrong := range []string{"", "different-incarnation"} {
		if got, ok := Env(pid, wrong, "LOOM_ENV_SELECTED"); ok || got != nil {
			t.Fatalf("environment read for wrong start %q = %v, %v", wrong, got, ok)
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if _, ok := Env(pid, start, "LOOM_ENV_SELECTED"); ok {
		t.Fatal("exited process retained readable identity")
	}
}
