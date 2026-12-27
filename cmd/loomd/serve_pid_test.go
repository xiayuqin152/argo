package main

import (
	"os"
	"testing"

	"loom/internal/procid"
)

func TestReadPID(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	checkIdle := func() {
		t.Helper()
		if pid, port, start, err := readServeRecord(); err != nil || pid != 0 || port != 0 || start != "" {
			t.Fatalf("idle: pid=%d port=%d start=%q err=%v", pid, port, start, err)
		}
	}
	checkIdle() // No record yet.
	t.Run("exclusively held", func(t *testing.T) {
		lock, err := lockPID(3432)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if pid, port, start, err := readServeRecord(); err != nil || pid != os.Getpid() || port != 3432 || start != procid.Start(pid) {
			t.Fatalf("active: pid=%d port=%d start=%q err=%v", pid, port, start, err)
		}
		for _, data := range []string{"", "123 3432\n"} {
			if err := os.WriteFile(lock.Name(), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if running, err := serveRunning(); err != nil || !running {
				t.Fatalf("held lock %q: running=%t err=%v", data, running, err)
			}
			if _, _, _, err := readServeRecord(); err == nil {
				t.Fatalf("accepted incomplete locked PID record %q", data)
			}
		}
	})
	checkIdle() // Unlocked malformed records are stale.
}
