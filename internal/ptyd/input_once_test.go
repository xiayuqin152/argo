package ptyd

import (
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

// newTestTerminal mirrors the fields production create always initializes and
// that input/resize touch: the output ring, the VT screen, the condition
// variable and the client set.
func newTestTerminal(ptmx *os.File, meta Info, replaySize int) *terminal {
	term := &terminal{
		ptmx:    ptmx,
		meta:    meta,
		replay:  newRing(replaySize),
		vt:      newVT(),
		clients: map[*client]struct{}{},
	}
	term.vt.Resize(meta.Cols, meta.Rows)
	term.cond = sync.NewCond(&term.mu)
	return term
}

func openTestTerminal(t *testing.T) (*terminal, *os.File) {
	t.Helper()
	ptmx, tty, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ptmx.Close(); tty.Close() })
	return newTestTerminal(ptmx, Info{Alive: true, CWD: "/tmp/selected", Cols: 80, Rows: 24, Command: []string{"/bin/argo", "_agent", "run-1", "--", "claude"}}, 1024), tty
}

func readTerminal(t *testing.T, tty *os.File, want int) string {
	t.Helper()
	buf := make([]byte, want)
	tty.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, err := io.ReadFull(tty, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read: %v (got %q)", err, buf[:n])
	}
	return string(buf[:n])
}

func TestStartupInputLosesToUserInput(t *testing.T) {
	t.Parallel()
	term, tty := openTestTerminal(t)
	if err := term.input([]byte("user\n")); err != nil {
		t.Fatal(err)
	}
	if err := term.startupInput(1, []byte("down\n"), "/tmp/selected", "run-1", term.replay.End(), 80, 24); !errors.Is(err, errInputAlreadyStart) {
		t.Fatalf("startup stage after user input = %v, want user-input error", err)
	}
	if got := readTerminal(t, tty, len("user\n")); got != "user\n" {
		t.Fatalf("terminal got %q, want only user input", got)
	}
}

func TestStartupInputIsStagedAndOnce(t *testing.T) {
	t.Parallel()
	term, tty := openTestTerminal(t)
	// The test terminal has no output; this is the snapshot boundary it was
	// given.
	if err := term.startupInput(1, []byte("down\n"), "/tmp/selected", "run-1", term.replay.End(), 80, 24); err != nil {
		t.Fatal(err)
	}
	if err := term.startupInput(1, []byte("again\n"), "/tmp/selected", "run-1", term.replay.End(), 80, 24); !errors.Is(err, errStartupStage) {
		t.Fatalf("second Down = %v, want stage error", err)
	}
	if err := term.startupInput(2, []byte("enter\n"), "/tmp/selected", "run-1", term.replay.End(), 80, 24); err != nil {
		t.Fatal(err)
	}
	if err := term.startupInput(2, []byte("again\n"), "/tmp/selected", "run-1", term.replay.End(), 80, 24); !errors.Is(err, errStartupStage) {
		t.Fatalf("second Enter = %v, want stage error", err)
	}
	if got := readTerminal(t, tty, len("down\nenter\n")); got != "down\nenter\n" {
		t.Fatalf("terminal got %q, want staged writes", got)
	}
}

func TestStartupInputRejectsStaleSnapshot(t *testing.T) {
	t.Parallel()
	term, _ := openTestTerminal(t)
	if err := term.startupInput(1, []byte("down\n"), "/tmp/selected", "run-1", term.replay.End()+1, 80, 24); !errors.Is(err, errSnapshotStale) {
		t.Fatalf("stale end = %v", err)
	}
	if err := term.startupInput(1, []byte("down\n"), "/tmp/other", "run-1", term.replay.End(), 80, 24); !errors.Is(err, errSnapshotStale) {
		t.Fatalf("wrong cwd = %v", err)
	}
	if err := term.startupInput(1, []byte("down\n"), "/tmp/selected", "run-1", term.replay.End(), 81, 24); !errors.Is(err, errSnapshotStale) {
		t.Fatalf("wrong geometry = %v", err)
	}
}

func TestInputAutoDoesNotCancelStartup(t *testing.T) {
	t.Parallel()
	term, tty := openTestTerminal(t)
	if err := term.inputAuto([]byte("reply\n")); err != nil {
		t.Fatal(err)
	}
	if err := term.startupInput(1, []byte("down\n"), "/tmp/selected", "run-1", term.replay.End(), 80, 24); err != nil {
		t.Fatalf("automatic reply cancelled trust: %v", err)
	}
	if got := readTerminal(t, tty, len("reply\ndown\n")); got != "reply\ndown\n" {
		t.Fatalf("terminal got %q", got)
	}
}
