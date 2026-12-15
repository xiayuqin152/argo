package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"loom/internal/control"
)

// Recreate an inherited, blocking stdout. os.Pipe alone would give the writer
// Go's deadline support, which is absent on a shell's ordinary stdout pipe.
func fullMacOutputPipe(t *testing.T) (*os.File, *os.File, int) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	fd, err := unix.FcntlInt(w.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	out := os.NewFile(uintptr(fd), "stdout")
	t.Cleanup(func() { out.Close() })
	if err := r.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return r, out, fillMacOutput(t, out)
}

func fillMacOutput(t *testing.T, out *os.File) int {
	t.Helper()
	fd := int(out.Fd())
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	fill := make([]byte, 4096)
	size := 0
	for {
		n, err := unix.Write(fd, fill)
		if err == unix.EAGAIN {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		size += n
	}
	if err := unix.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	return size
}

func writeMacOutput(ctx context.Context, target *os.File, data []byte) error {
	out := macOutput{target: target}
	defer out.close()
	return out.write(ctx, data)
}

func TestMacOutputFullPipeCancellation(t *testing.T) {
	r, out, size := fullMacOutputPipe(t)
	if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		writer := macOutput{target: out}
		// Cancel a later chunk after a successful one filled the pipe.
		err := writer.write(ctx, make([]byte, size))
		if err == nil {
			err = writer.write(ctx, []byte("late output"))
		}
		writer.close()
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("write to full pipe returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("write error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("write stayed blocked on cancellation")
	}
	if flags, err := unix.FcntlInt(out.Fd(), unix.F_GETFL, 0); err != nil || flags&unix.O_NONBLOCK != 0 {
		t.Fatalf("stdout changed after cancellation: flags=%x, err=%v", flags, err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	// A detached writer would finish its blocked syscall once we free space.
	got, err := io.ReadAll(r)
	if err != nil || len(got) != size {
		t.Fatalf("writer survived cancellation: got %d bytes, want %d, err=%v", len(got), size, err)
	}
}

func TestMacOutputFullPipeDrains(t *testing.T) {
	r, out, size := fullMacOutputPipe(t)
	fd := out.Fd()
	if err := unix.SetNonblock(int(fd), true); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{0, 0xff, 1, 2}, 4096)
	done := make(chan error, 1)
	go func() { done <- writeMacOutput(t.Context(), out, data) }()
	if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(data))
	if _, err := io.ReadFull(r, got); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("incomplete output after drain: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("writer did not finish after drain")
	}
	if flags, err := unix.FcntlInt(fd, unix.F_GETFL, 0); err != nil || flags&unix.O_NONBLOCK == 0 {
		t.Fatalf("nonblocking stdout changed after drain: flags=%x, err=%v", flags, err)
	}
}

func TestMacOutputSharedPipe(t *testing.T) {
	r, out, size := fullMacOutputPipe(t)
	fd, err := unix.FcntlInt(out.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A sibling inherited the same blocking pipe. Its ordinary writes must
	// never see EAGAIN, including while our writes are in progress.
	peer := os.NewFile(uintptr(fd), "peer")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	done := make(chan error, 2)
	const count = 1024
	go func() {
		page := make([]byte, 4096)
		var err error
		for range count {
			if _, err = peer.Write(page); err != nil {
				break
			}
		}
		peer.Close()
		done <- err
	}()
	go func() {
		writer := macOutput{target: out}
		data := make([]byte, 256)
		var err error
		for range count {
			if err = writer.write(ctx, data); err != nil {
				break
			}
		}
		writer.close()
		out.Close()
		done <- err
	}()
	n, err := io.Copy(io.Discard, r)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatalf("shared blocking writer: %v", err)
		}
	}
	if want := int64(size + count*(4096+256)); n != want {
		t.Fatalf("read %d bytes, want %d", n, want)
	}
}

func TestMacOutputBrokenPipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	err = writeMacOutput(ctx, r, []byte("output"))
	r.Close()
	if !errors.Is(err, unix.EBADF) {
		t.Fatalf("read-only pipe write = %v, want EBADF", err)
	}
	if err := writeMacOutput(t.Context(), w, []byte("output")); !errors.Is(err, unix.EPIPE) {
		t.Fatalf("write error = %v, want EPIPE", err)
	}
}

func TestMacOutputStdoutSIGPIPE(t *testing.T) {
	if os.Getenv("TEST_MAC_STDOUT_PIPE") == "1" {
		data := make([]byte, 16<<10)
		out := macOutput{target: os.Stdout}
		for out.write(t.Context(), data) == nil {
		}
		os.Exit(1) // returning EPIPE instead of receiving SIGPIPE
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMacOutputStdoutSIGPIPE$")
	cmd.Env = append(os.Environ(), "TEST_MAC_STDOUT_PIPE=1")
	r, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_, readErr := io.CopyN(io.Discard, r, 1)
	r.Close() // like piping to head, after the writer has started
	err = cmd.Wait()
	var exit *exec.ExitError
	if readErr != nil || !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGPIPE {
		t.Fatalf("want SIGPIPE on stdout, read=%v wait=%v", readErr, err)
	}
}

func TestMacRunTailDiagnostics(t *testing.T) {
	check := func(want string, emit func()) {
		t.Helper()
		r, out, size := fullMacOutputPipe(t)
		old := os.Stderr
		os.Stderr = out
		defer func() { os.Stderr = old }()
		drained := make(chan error, 1)
		go func() {
			time.Sleep(20 * time.Millisecond)
			_, err := io.CopyN(io.Discard, r, int64(size))
			drained <- err
		}()
		emit()
		out.Close()
		if err := <-drained; err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(r); err != nil || string(got) != want {
			t.Fatalf("tail after drain = %q, want %q, err=%v", got, want, err)
		}
	}
	check("argo: output truncated\n", func() { printMacRunDiagnostic("argo: output truncated") })
	check(`{"code":3,"data":{"n":2},"error":"stopped"}`+"\n", func() {
		printCLIError("argo", []string{"mac", "run", "tool", "--json"}, &control.Error{
			Code: 3, Msg: "stopped", Details: json.RawMessage(`{"n":2}`),
		})
	})
}

func TestMacRunLargePipeJSON(t *testing.T) {
	for _, ch := range []string{"X", "<"} {
		t.Run(ch, func(t *testing.T) {
			r, out, size := fullMacOutputPipe(t)
			// Leave one page free, with no further reads until the CLI returns.
			room := min(size, os.Getpagesize())
			if _, err := io.CopyN(io.Discard, r, int64(room)); err != nil {
				t.Fatal(err)
			}
			old := os.Stderr
			os.Stderr = out
			printCLIError("argo", []string{"mac", "run", "tool", "--json"}, &control.Error{
				Code: 3, Msg: "stopped " + strings.Repeat(ch, 4096),
			})
			os.Stderr = old
			out.Close()
			if _, err := io.CopyN(io.Discard, r, int64(size-room)); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(r)
			var result struct {
				Code      int
				Error     string
				Truncated bool
			}
			if err != nil || len(got) > macPipeBuf() || !bytes.HasSuffix(got, []byte("\n")) || json.Unmarshal(got, &result) != nil ||
				result.Code != 3 || !strings.HasPrefix(result.Error, "stopped ") || !result.Truncated {
				t.Fatalf("incomplete JSON error receipt (%d bytes, err=%v)", len(got), err)
			}
		})
	}
}

func TestMacRunErrorWithFullStderr(t *testing.T) {
	r, out, size := fullMacOutputPipe(t)
	old := os.Stderr
	os.Stderr = out
	defer func() { os.Stderr = old }()
	args := []string{"mac", "run", "tool"}
	failure := &control.Error{Msg: "stopped", Code: control.CodeDisconnected}
	done := make(chan struct{})
	go func() {
		defer close(done)
		printCLIError("argo", args, failure)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		r.Close()
		<-done
		t.Fatal("final diagnostic blocked on the same full stderr after cancellation")
	}
	if _, err := io.CopyN(io.Discard, r, int64(size)); err != nil {
		t.Fatal(err)
	}
	printCLIError("argo", args, failure)
	printCLIError("argo", append(args, "--json"), failure)
	out.Close()
	got, err := io.ReadAll(r)
	if err != nil || string(got) != "argo: stopped\n"+`{"code":3,"error":"stopped"}`+"\n" {
		t.Fatalf("unexpected diagnostics after drain: %q, %v", got, err)
	}
}

func TestMacOutputBlockedTerminalAndSocket(t *testing.T) {
	for _, kind := range []string{"terminal", "socket"} {
		t.Run(kind, func(t *testing.T) {
			var r, out *os.File
			if kind == "terminal" {
				var err error
				r, out, err = pty.Open()
				if err != nil {
					t.Skip("no pty:", err)
				}
			} else {
				fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
				if err != nil {
					t.Fatal(err)
				}
				r, out = os.NewFile(uintptr(fds[0]), "reader"), os.NewFile(uintptr(fds[1]), "writer")
			}
			defer out.Close()
			defer r.Close()
			if err := writeMacOutput(t.Context(), out, []byte("ok")); err != nil {
				t.Fatal(err)
			}
			var buf [2]byte
			if _, err := io.ReadFull(r, buf[:]); err != nil || string(buf[:]) != "ok" {
				t.Fatalf("output = %q, err = %v", buf, err)
			}
			fillMacOutput(t, out)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- writeMacOutput(ctx, out, make([]byte, 16<<10)) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("write error = %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("output remained blocked past deadline")
			}
		})
	}
}

func TestMacOutputFile(t *testing.T) {
	out, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	data := []byte{0, 0xff, 1}
	if err := writeMacOutput(t.Context(), out, data); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := writeMacOutput(ctx, out, data); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled write = %v", err)
	}
	if got, err := os.ReadFile(out.Name()); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("file contents = %x, err = %v", got, err)
	}
}
