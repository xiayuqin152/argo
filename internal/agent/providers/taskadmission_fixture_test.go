package providers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/peercred"
	"loom/internal/procid"
)

// A queue drain launches both _run and _drain. Neither fake does task work:
// it registers over a private socket before holding, so cleanup does not
// depend on TaskMeta (which has no RunnerPID for the queue waker).
type admissionTestActor struct {
	identity procid.Info
	args     string
	conn     *net.UnixConn
}

type admissionTestRunner struct {
	listener *net.UnixListener
	script   string
	want     int
	actors   []admissionTestActor
	report   func(error)
}

func newAdmissionTestRunner(t *testing.T, dir string, want int) *admissionTestRunner {
	t.Helper()
	// Keep the Unix socket below the platform's path limit even for long
	// subtest names. This directory belongs only to this fixture.
	socketDir, err := os.MkdirTemp("", "loom-admission-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(socketDir); err != nil {
			t.Error(err)
		}
	})
	socket := filepath.Join(socketDir, "runner.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	f := &admissionTestRunner{listener: listener, want: want, report: func(err error) { t.Error(err) }}
	t.Cleanup(func() {
		if err := f.close(); err != nil {
			f.report(err)
		}
	})
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Reuse providers' existing private helper-process TestMain mode.
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	f.script = taskTestScript(t, filepath.Join(dir, "admission-runner"),
		"exec "+shellQuote(binary)+" -test.run='^TestAdmissionRunnerProcess$' -- "+shellQuote(socket)+` "$@"`)
	return f
}

func (f *admissionTestRunner) ready() error {
	if err := f.listener.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		return err
	}
	for len(f.actors) < f.want {
		conn, err := f.listener.AcceptUnix()
		if err != nil {
			return fmt.Errorf("queue fixture registered %d/%d actors: %w", len(f.actors), f.want, err)
		}
		if err := peercred.Check(conn, os.Getuid()); err != nil {
			conn.Close()
			return err
		}
		peer := peercred.PeerProcess(conn)
		identity, ok := procid.Stat(peer.PID)
		if !ok || peer.Start == "" || identity.Start != peer.Start || identity.UID != uint32(os.Getuid()) {
			conn.Close()
			return fmt.Errorf("cannot register queue fixture peer pid=%d start=%s", peer.PID, peer.Start)
		}
		// Own the connection and kernel identity before decoding any fixture
		// data. A malformed handshake still gets closed, signalled and reaped.
		f.actors = append(f.actors, admissionTestActor{identity: identity, conn: conn})
		if err := conn.SetReadDeadline(time.Now().Add(4 * time.Second)); err != nil {
			return err
		}
		if err := json.NewDecoder(conn).Decode(&f.actors[len(f.actors)-1].args); err != nil {
			return err
		}
	}
	return nil
}

// The production spawn sites already call Cmd.Wait. Wait until that owner
// has reaped the exact child: a zombie or merely successful signal is not
// cleanup completion. No second waiter races with Cmd.Wait.
func waitAdmissionTestActor(pid int) error {
	deadline := time.Now().Add(4 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		if err != nil || time.Now().After(deadline) {
			return fmt.Errorf("queue fixture pid=%d was not reaped: %v", pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (f *admissionTestRunner) close() error {
	var errs []error
	// Also collect partially started drains when an assertion or admission
	// fails before the test calls ready. A helper whose dial is rejected
	// exits immediately; it never starts an unregistered sleep/subprocess.
	if len(f.actors) < f.want {
		errs = append(errs, f.ready())
	}
	if err := f.listener.Close(); err != nil {
		errs = append(errs, err)
	}
	for _, actor := range f.actors {
		process, err := os.FindProcess(actor.identity.PID)
		if err == nil {
			err = signalTaskTestProcess(process, actor.identity)
			process.Release()
		}
		errs = append(errs, err)
		// Cancellation through this owned connection is also safe if a signal
		// was refused. Continue closing and waiting for every other actor.
		errs = append(errs, actor.conn.Close(), waitAdmissionTestActor(actor.identity.PID))
	}
	return errors.Join(errs...)
}

func TestAdmissionRunnerProcess(t *testing.T) {
	if os.Getenv("LOOM_TASK_TEST_RUNNER") != "1" {
		return
	}
	separator := -1
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i
			break
		}
	}
	if separator < 0 || len(os.Args) < separator+4 {
		t.Fatal("missing private queue fixture socket/arguments")
	}
	conn, err := net.DialTimeout("unix", os.Args[separator+1], 4*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := json.NewEncoder(conn).Encode(strings.Join(os.Args[separator+2:], " ")); err != nil {
		t.Fatal(err)
	}
	// The socket registers this process with the parent before it holds.
	// Parent cancellation/exit closes it; no independent sleep can escape.
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Fatal(err)
	}
}

func TestQueueRunnerFixtureCleanupContinuesAfterIdentityError(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	other := startTaskTestProcess(t, exec.Command("sleep", "60"))
	otherIdentity, ok := procid.Stat(other.cmd.Process.Pid)
	if !ok {
		t.Fatal("unrelated fixture has no identity")
	}
	var actors []admissionTestActor
	var cleanupErr error
	t.Run("cleanup", func(t *testing.T) {
		f := newAdmissionTestRunner(t, dir, 3)
		f.report = func(err error) { cleanupErr = err }
		meta := TaskMeta{ID: "cleanup", Executable: f.script}
		writeTaskFixture(t, meta, "fixture")
		for range 3 {
			if err := ensureQueueWaker(meta); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.ready(); err != nil {
			t.Fatal(err)
		}
		actors = append(actors, f.actors...)
		for _, actor := range actors {
			t.Logf("fixture spawn %s pid=%d start=%s uid=%d", actor.args, actor.identity.PID, actor.identity.Start, actor.identity.UID)
		}
		// Refuse both stale identities, report both failures, and still reap
		// the third child. Connection cancellation releases the refused ones.
		f.actors[0].identity.UID++
		f.actors[1].identity.Start += "-stale"
	})
	if cleanupErr == nil || !strings.Contains(cleanupErr.Error(), "UID mismatch") || !strings.Contains(cleanupErr.Error(), "start mismatch") {
		t.Errorf("cleanup lost identity failures: %v", cleanupErr)
	}
	t.Logf("cleanup aggregated identity errors: %v", cleanupErr)
	for _, actor := range actors {
		if err := syscall.Kill(actor.identity.PID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("queue fixture cleanup left %s pid=%d start=%s: %v", actor.args, actor.identity.PID, actor.identity.Start, err)
		} else {
			t.Logf("fixture reaped after identity error %s pid=%d start=%s", actor.args, actor.identity.PID, actor.identity.Start)
		}
	}
	if got, ok := procid.Stat(otherIdentity.PID); !ok || got.Start != otherIdentity.Start {
		t.Fatal("cleanup touched the unrelated fixture")
	}
	t.Logf("unrelated fixture survived pid=%d start=%s", otherIdentity.PID, otherIdentity.Start)
}
