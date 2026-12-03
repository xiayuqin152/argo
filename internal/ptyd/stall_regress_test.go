package ptyd

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// OR-11 (docs/api.md v1.15): a daemon that accepts the connection but does
// not answer (busy, stopped, swapping) is alive. The client reports it as
// ErrNoAnswer (not ErrUnavailable) and never starts another ptyd for it; only
// a socket nobody listens on starts one.
//
// Mutation: treat a hello timeout like a refused connection in Client.dial
// (remove the busyError check) → red.
func TestRegressOR11StalledDaemonIsNotRespawned(t *testing.T) {
	t.Parallel()
	c, cmd := startDaemon(t)
	cwd := shortTemp(t)
	info, err := c.Create(CreateSpec{CWD: cwd, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	var spawned atomic.Int32
	c.Spawn = func() error { spawned.Add(1); return nil }
	if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	// SIGSTOP is queued: under load the daemon can still accept this test's
	// next connection before the kernel stops it, and then the call waits on
	// its read deadline instead of failing at hello. Wait for the stop event.
	var ws syscall.WaitStatus
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		pid, err := syscall.Wait4(cmd.Process.Pid, &ws, syscall.WUNTRACED|syscall.WNOHANG, nil)
		if err == nil && pid == cmd.Process.Pid && ws.Stopped() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not stop")
		}
	}
	resumed := false
	defer func() {
		if !resumed {
			cmd.Process.Signal(syscall.SIGCONT)
		}
	}()
	start := time.Now()
	_, err = c.List()
	if !errors.Is(err, ErrNoAnswer) || errors.Is(err, ErrUnavailable) {
		t.Fatalf("List on a stopped daemon: %v (want ErrNoAnswer, not ErrUnavailable)", err)
	}
	if n := spawned.Load(); n != 0 {
		t.Fatalf("a stopped daemon was taken for dead: Spawn called %d times", n)
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("List waited %v", d)
	}
	cmd.Process.Signal(syscall.SIGCONT)
	resumed = true
	list, err := c.List()
	if err != nil || len(list) != 1 || list[0].ID != info.ID || !list[0].Alive {
		t.Fatalf("after resume: %+v %v", list, err)
	}
	if spawned.Load() != 0 {
		t.Fatal("Spawn called after resume")
	}

	// Nobody listens: that one does start a daemon.
	gone := &Client{Socket: filepath.Join(shortTemp(t), SocketName)}
	gone.Spawn = func() error { spawned.Add(1); return os.ErrNotExist }
	if _, err := gone.List(); err == nil {
		t.Fatal("List without a daemon succeeded")
	}
	if spawned.Load() != 1 {
		t.Fatalf("a missing daemon was not started: Spawn called %d times", spawned.Load())
	}
}
