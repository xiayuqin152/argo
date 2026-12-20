package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"loom/internal/paths"
	"loom/internal/peercred"
	"loom/internal/procid"
)

func startServer(t *testing.T) *Server {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	s := NewServer()
	s.Handle("echo", func(ctx context.Context, req Request) (any, error) {
		var p map[string]any
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		return map[string]any{"params": p, "run": req.Run, "terminal": req.Terminal}, nil
	})
	s.Handle("offline", func(ctx context.Context, req Request) (any, error) {
		return nil, Disconnected("浏览器")
	})
	s.Handle("detailed", func(ctx context.Context, req Request) (any, error) {
		return nil, &Error{Msg: "稍后再试", Code: CodeFailed, Details: json.RawMessage(`{"idleSec":42}`)}
	})
	path, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Listen(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestCallRoundTripCarriesCaller(t *testing.T) {
	startServer(t)
	t.Setenv("LOOM_RUN_ID", "run1")
	t.Setenv("LOOM_TERMINAL_ID", "term1")
	var out struct {
		Params   map[string]any `json:"params"`
		Run      string         `json:"run"`
		Terminal string         `json:"terminal"`
	}
	if err := Call(context.Background(), "echo", map[string]any{"a": 1}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Params["a"] != float64(1) || out.Run != "run1" || out.Terminal != "term1" {
		t.Fatalf("got %+v", out)
	}
}

func TestErrorsKeepTheirExitCode(t *testing.T) {
	startServer(t)
	err := Call(context.Background(), "offline", nil, nil)
	if ExitCode(err) != CodeDisconnected {
		t.Fatalf("offline: %v code %d", err, ExitCode(err))
	}
	err = Call(context.Background(), "nope", nil, nil)
	if ExitCode(err) != CodeUsage {
		t.Fatalf("unknown: %v code %d", err, ExitCode(err))
	}
}

func TestErrorDetailsRoundTrip(t *testing.T) {
	startServer(t)
	err := Call(context.Background(), "detailed", nil, nil)
	var ce *Error
	if !errors.As(err, &ce) || ce.Msg != "稍后再试" || string(ce.Details) != `{"idleSec":42}` {
		t.Fatalf("detailed error: %+v", err)
	}
}

func TestSocketIsPrivate(t *testing.T) {
	startServer(t)
	path, _ := SocketPath()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("socket mode %v", info.Mode().Perm())
	}
	dir, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if dir.Mode().Perm() != 0700 {
		t.Fatalf("dir mode %v", dir.Mode().Perm())
	}
}

func TestPeerAllowedOnlySameUID(t *testing.T) {
	uid := os.Getuid()
	if !peercred.SameUID(uint32(uid), uid) {
		t.Fatal("same uid refused")
	}
	if peercred.SameUID(uint32(uid+1), uid) {
		t.Fatal("other uid allowed")
	}
	if peercred.Check(nil, uid) == nil {
		t.Fatal("missing credentials allowed")
	}
}

func TestCallWithoutServe(t *testing.T) {
	for _, c := range []struct {
		name  string
		stale bool
		cause error
	}{
		{"missing socket", false, syscall.ENOENT},
		{"stale socket", true, syscall.ECONNREFUSED},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			if c.stale {
				path, err := SocketPath()
				if err != nil {
					t.Fatal(err)
				}
				ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
				if err != nil {
					t.Fatal(err)
				}
				ln.SetUnlinkOnClose(false)
				if err := ln.Close(); err != nil {
					t.Fatal(err)
				}
			}
			err := Call(context.Background(), "echo", nil, nil)
			var ce *Error
			if !errors.As(err, &ce) || ce.Code != CodeFailed || !errors.Is(err, c.cause) {
				t.Fatalf("got %v, want CodeFailed wrapping %v", err, c.cause)
			}
			if !strings.Contains(err.Error(), "argo-cli doctor") || !strings.Contains(err.Error(), "HOME/XDG_STATE_HOME") || strings.Contains(err.Error(), "没有在运行") || strings.Contains(err.Error(), "argo serve --daemon") {
				t.Fatalf("missing read-only connection diagnosis: %v", err)
			}
		})
	}
}

func TestDialErrorKeepsCauseAndClassifiesFailure(t *testing.T) {
	for _, c := range []struct {
		name        string
		cause       error
		hint        string
		unavailable bool
	}{
		{"missing socket", syscall.ENOENT, "socket 不存在", true},
		{"refused connection", syscall.ECONNREFUSED, "socket 拒绝连接", true},
		{"operation not permitted", syscall.EPERM, "权限或沙箱限制", false},
		{"permission denied", syscall.EACCES, "权限或沙箱限制", false},
		{"not a directory", syscall.ENOTDIR, "连接 Argo 控制服务失败", false},
		{"symlink loop", syscall.ELOOP, "连接 Argo 控制服务失败", false},
		{"timeout", syscall.ETIMEDOUT, "连接 Argo 控制服务失败", false},
		{"network unreachable", syscall.ENETUNREACH, "连接 Argo 控制服务失败", false},
		{"file descriptor limit", syscall.EMFILE, "连接 Argo 控制服务失败", false},
		{"cancelled", context.Canceled, "连接 Argo 控制服务失败", false},
		{"deadline", context.DeadlineExceeded, "连接 Argo 控制服务失败", false},
		{"permission text without errno", errors.New("connect: operation not permitted"), "连接 Argo 控制服务失败", false},
		{"refused text without errno", errors.New("connect: connection refused"), "连接 Argo 控制服务失败", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			opErr := &net.OpError{
				Op: "dial", Net: "unix", Addr: &net.UnixAddr{Name: "/tmp/argo-test/control.sock", Net: "unix"},
				Err: os.NewSyscallError("connect", c.cause),
			}
			cause := fmt.Errorf("control socket: %w", opErr)
			err := dialError(cause)
			if !strings.Contains(err.Error(), c.hint) || strings.Contains(err.Error(), "argo-cli doctor") != c.unavailable || strings.Contains(err.Error(), "argo serve --daemon") || strings.Contains(err.Error(), "没有在运行") {
				t.Errorf("unexpected diagnosis: %v; want %q, unavailable=%v", err, c.hint, c.unavailable)
			}
			if !strings.Contains(err.Error(), cause.Error()) {
				t.Errorf("original diagnostic lost: %v", err)
			}
			var got *net.OpError
			if !errors.Is(err, c.cause) || !errors.Is(err, cause) || !errors.As(err, &got) || got != opErr {
				t.Errorf("original error chain lost: %v", err)
			}
			var ce *Error
			if !errors.As(err, &ce) || ce.Code != CodeFailed {
				t.Errorf("got %v, want control.Error with CodeFailed", err)
			}
		})
	}
}

func TestCallPermissionDenied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires file-system access checks for a non-root caller")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	denied := t.TempDir()
	if err := os.Chmod(denied, 0000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(denied, 0700); err != nil {
			t.Error(err)
		}
	})
	if err := os.Symlink(filepath.Join(denied, "control.sock"), path); err != nil {
		t.Fatal(err)
	}
	err = Call(context.Background(), "echo", nil, nil)
	var opErr *net.OpError
	if !errors.Is(err, syscall.EACCES) || !errors.As(err, &opErr) {
		t.Fatalf("got %v, want net.OpError wrapping EACCES", err)
	}
	if !strings.Contains(err.Error(), "权限或沙箱限制") || strings.Contains(err.Error(), "argo serve --daemon") {
		t.Fatalf("unexpected permission diagnosis: %v", err)
	}
}

func TestCallDialCancellation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	for _, c := range []struct {
		name  string
		ctx   context.Context
		cause error
	}{
		{"cancelled", cancelled, context.Canceled},
		{"deadline", expired, context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := Call(c.ctx, "echo", nil, nil)
			if !errors.Is(err, c.cause) || ExitCode(err) != CodeFailed {
				t.Fatalf("got %v, want CodeFailed wrapping %v", err, c.cause)
			}
			if strings.Contains(err.Error(), "没有在运行") || strings.Contains(err.Error(), "argo serve --daemon") {
				t.Fatalf("cancellation should not suggest starting Argo: %v", err)
			}
		})
	}
}

// emfileListener fails its first n Accepts the way a process out of file
// descriptors does.
type emfileListener struct {
	net.Listener
	left atomic.Int32
}

func (l *emfileListener) Accept() (net.Conn, error) {
	if l.left.Add(-1) >= 0 {
		return nil, syscall.EMFILE
	}
	return l.Listener.Accept()
}

// 审计 #2：accept 遇到 EMFILE 不能让控制面永久失效。
func TestAcceptSurvivesEMFILE(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := NewServer()
	s.Handle("echo", func(ctx context.Context, req Request) (any, error) { return "ok", nil })
	path, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := paths.PrivateSocketDir(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	wrapped := &emfileListener{Listener: ln}
	wrapped.left.Store(5)
	s.serveListener(wrapped)
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out string
	if err := Call(ctx, "echo", nil, &out); err != nil || out != "ok" {
		t.Fatalf("call after EMFILE: %v %q", err, out)
	}
}

type pauseAcceptListener struct {
	net.Listener
	accepted   chan struct{}
	release    chan struct{}
	closed     chan struct{}
	acceptOnce sync.Once
	closeOnce  sync.Once
}

func (l *pauseAcceptListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.acceptOnce.Do(func() {
		close(l.accepted)
		<-l.release
	})
	return c, nil
}

func (l *pauseAcceptListener) Close() error {
	err := l.Listener.Close()
	l.closeOnce.Do(func() { close(l.closed) })
	return err
}

func TestCloseSynchronizesWithAcceptAndServe(t *testing.T) {
	t.Run("accept returning after Close starts does not race or invoke gate", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		s := NewServer()
		var gated, handled atomic.Int32
		s.SetGate(func(int, *Request) error {
			gated.Add(1)
			return nil
		})
		s.Handle("echo", func(context.Context, Request) (any, error) {
			handled.Add(1)
			return "ok", nil
		})
		path, err := SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := paths.PrivateSocketDir(filepath.Dir(path)); err != nil {
			t.Fatal(err)
		}
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		wrapped := &pauseAcceptListener{
			Listener: ln,
			accepted: make(chan struct{}),
			release:  make(chan struct{}),
			closed:   make(chan struct{}),
		}
		s.serveListener(wrapped)

		conn, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.Write([]byte(`{"id":1,"method":"echo"}` + "\n")); err != nil {
			t.Fatal(err)
		}

		select {
		case <-wrapped.accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("listener did not accept connection")
		}

		closeDone := make(chan error, 1)
		go func() { closeDone <- s.Close() }()

		select {
		case <-wrapped.closed:
		case <-time.After(2 * time.Second):
			t.Fatal("Server.Close did not close listener")
		}
		select {
		case err := <-closeDone:
			t.Fatalf("Server.Close returned before accept exited: %v", err)
		case <-time.After(30 * time.Millisecond):
		}

		close(wrapped.release)
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Server.Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Server.Close hung after releasing accept")
		}
		if gated.Load() != 0 || handled.Load() != 0 {
			t.Fatalf("shutdown connection reached gate=%d handler=%d", gated.Load(), handled.Load())
		}
	})

	t.Run("Close waits for in-flight serve handler", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		s := NewServer()
		entered := make(chan struct{})
		canceled := make(chan struct{})
		release := make(chan struct{})
		s.Handle("hold", func(ctx context.Context, _ Request) (any, error) {
			close(entered)
			<-ctx.Done()
			close(canceled)
			<-release
			return nil, ctx.Err()
		})
		path, err := SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Listen(path); err != nil {
			t.Fatal(err)
		}
		callDone := make(chan error, 1)
		go func() { callDone <- Call(context.Background(), "hold", nil, nil) }()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("handler did not start")
		}
		closeDone := make(chan error, 1)
		go func() { closeDone <- s.Close() }()
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("handler context was not canceled by Close")
		}
		select {
		case err := <-closeDone:
			t.Fatalf("Close returned while serve handler was still running: %v", err)
		case <-time.After(30 * time.Millisecond):
		}
		close(release)
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Close hung after releasing handler")
		}
		<-callDone
	})

	t.Run("concurrent dials racing with Close", func(t *testing.T) {
		for range 20 {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			s := NewServer()
			s.Handle("ping", func(context.Context, Request) (any, error) { return "ok", nil })
			path, err := SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Listen(path); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			for range 4 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_ = Call(context.Background(), "ping", nil, nil)
				}()
			}
			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			wg.Wait()
		}
	})
}

func TestCanceledCallAfterDial(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := callStream(ctx, client, "cli.request", nil, nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("client cancellation before dispatch: %v", err)
	}
}

func TestCancellationDuringGateSkipsHandler(t *testing.T) {
	s := NewServer()
	defer s.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.SetGate(func(int, *Request) error {
		cancel()
		return nil
	})
	s.Handle("cli.request", func(context.Context, Request) (any, error) {
		t.Fatal("dispatched after cancellation in gate")
		return nil, nil
	})
	peer := peercred.Process{PID: os.Getpid(), Start: procid.Start(os.Getpid())}
	r := s.call(ctx, peer, Request{Method: "cli.request"})
	if r.Code != CodeFailed || r.Error != context.Canceled.Error() {
		t.Fatalf("canceled request: %+v", r)
	}
}

func TestClientCancellationReachesHandler(t *testing.T) {
	s := startServer(t)
	entered, stopped := make(chan struct{}), make(chan struct{})
	s.Handle("wait", func(ctx context.Context, req Request) (any, error) {
		close(entered)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Call(ctx, "wait", nil, nil) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("not entered")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancel succeeded")
		}
	case <-time.After(time.Second):
		t.Fatal("CLI hung")
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("handler ignored disconnect")
	}
}

func TestCallWithoutClaims(t *testing.T) {
	s := startServer(t)
	var got []Request
	s.Handle("claims.check", func(_ context.Context, req Request) (any, error) {
		got = append(got, req)
		return map[string]bool{"ok": true}, nil
	})
	t.Setenv("LOOM_RUN_ID", "outer-run")
	t.Setenv("LOOM_TERMINAL_ID", "outer-term")
	t.Setenv("LOOM_TASK_ID", "outer-task")

	if err := CallWithoutClaims(context.Background(), "claims.check", map[string]int{"n": 1}, nil); err != nil {
		t.Fatalf("CallWithoutClaims: %v", err)
	}
	if err := Call(context.Background(), "claims.check", map[string]int{"n": 2}, nil); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d requests, want 2", len(got))
	}
	if got[0].Run != "" || got[0].Terminal != "" || got[0].Task != "" {
		t.Fatalf("CallWithoutClaims attached caller env claims: %+v", got[0])
	}
	if got[1].Run != "outer-run" || got[1].Terminal != "outer-term" || got[1].Task != "outer-task" {
		t.Fatalf("Call did not preserve caller env claims: %+v", got[1])
	}
}

// BG9-01: the Gate sees the connecting process as the kernel reports it and
// runs before the handler; it can refuse a request or change its caller.
func TestGateSeesThePeerBeforeTheHandler(t *testing.T) {
	s := startServer(t)
	var peer int
	var task string
	s.SetGate(func(p int, req *Request) error {
		peer, task = p, req.Task
		if req.Run == "forged" {
			return &Error{Msg: "不是你", Code: CodeUsage}
		}
		req.Terminal = "checked"
		return nil
	})
	t.Setenv("LOOM_RUN_ID", "forged")
	if err := Call(context.Background(), "echo", map[string]any{}, nil); ExitCode(err) != CodeUsage || err.Error() != "不是你" {
		t.Fatalf("refused: %v", err)
	}
	if peer != os.Getpid() {
		t.Fatalf("peer = %d, want this process %d", peer, os.Getpid())
	}
	t.Setenv("LOOM_RUN_ID", "run1")
	t.Setenv("LOOM_TASK_ID", "t1")
	var out struct{ Terminal string }
	if err := Call(context.Background(), "echo", map[string]any{}, &out); err != nil || out.Terminal != "checked" || task != "t1" {
		t.Fatalf("the handler saw the gate's caller: %+v %v, task %q", out, err, task)
	}
	s.Handle("peer", func(_ context.Context, req Request) (any, error) { return req.Peer, nil })
	var authenticated int
	if err := Call(context.Background(), "peer", nil, &authenticated); err != nil || authenticated != os.Getpid() {
		t.Fatalf("handler must receive kernel peer: pid=%d err=%v", authenticated, err)
	}
	var forged Request
	if err := json.Unmarshal([]byte(`{"peer":1}`), &forged); err != nil || forged.Peer != 0 {
		t.Fatalf("client must not supply peer: %+v %v", forged, err)
	}
}

// forkedCaller is the BG492-01 attack, as a worker's shell can run it:
// connect, fork, let the connecting parent exit (and be reaped), then send
// the request from the child over the inherited connection. It prints the
// response line.
const forkedCaller = `
import json, os, socket, sys, time
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.connect(sys.argv[1])
if os.fork() > 0:
    os._exit(0)
time.sleep(float(sys.argv[3]))
s.sendall((json.dumps({"id": 1, "method": sys.argv[2], "params": {}}) + "\n").encode())
print(s.makefile().readline().strip(), flush=True)
`

// BG492-01: the peer is bound to the process that connected (PID and start
// identity at accept). Once that process exited, a request on the
// connection is refused before the gate and the handler, whatever the
// method; the gate cannot read an exited process's tree or cgroup and would
// have let it through as the user.
func TestRequestsFromAnExitedPeerAreRefused(t *testing.T) {
	s := startServer(t)
	var handled atomic.Int32
	for _, m := range []string{"mac.open", "agent.fork", "browser"} {
		s.Handle(m, func(ctx context.Context, req Request) (any, error) { handled.Add(1); return "done", nil })
	}
	gated := atomic.Int32{}
	s.SetGate(func(int, *Request) error { gated.Add(1); return nil })
	path, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	// The last case leaves the exited parent unreaped: a zombie keeps its
	// PID and start identity until its parent waits for it.
	for i, m := range []string{"mac.open", "agent.fork", "browser", "mac.open"} {
		zombie := i == 3
		out := filepath.Join(t.TempDir(), "out")
		f, err := os.Create(out)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("python3", "-c", forkedCaller, path, m, "0.3")
		cmd.Stdout = f
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		if !zombie {
			if err := cmd.Wait(); err != nil { // the parent exits at once and is reaped here
				t.Fatal(err)
			}
		}
		var resp Response
		deadline := time.Now().Add(5 * time.Second)
		for {
			b, _ := os.ReadFile(out)
			if json.Unmarshal(b, &resp) == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: no response: %q", m, b)
			}
			time.Sleep(20 * time.Millisecond)
		}
		f.Close()
		if zombie {
			cmd.Wait()
		}
		if resp.Code != CodeFailed || !strings.Contains(resp.Error, "发起连接的进程已退出") {
			t.Errorf("%s from the child of an exited peer: %+v", m, resp)
		}
	}
	if handled.Load() != 0 || gated.Load() != 0 {
		t.Fatalf("handled %d, gated %d", handled.Load(), gated.Load())
	}
	// The connecting process itself still goes through.
	if err := Call(context.Background(), "mac.open", nil, nil); err != nil || handled.Load() != 1 {
		t.Fatalf("a live peer: %v", err)
	}
}

// Unknown/reused identities and a peer exiting during the gate must never
// reach a handler, even if the task lookup itself would allow the call.
func TestGateRequiresTheSameLiveProcess(t *testing.T) {
	s := startServer(t)
	handled := false
	s.Handle("mac.open", func(context.Context, Request) (any, error) { handled = true; return nil, nil })
	s.SetGate(func(int, *Request) error { return nil })
	for _, p := range []peercred.Process{{}, {PID: os.Getpid(), Start: "another-process"}} {
		if r := s.call(context.Background(), p, Request{Method: "mac.open"}); r.Code != CodeFailed || handled {
			t.Fatalf("peer %+v: %+v, handled %v", p, r, handled)
		}
	}
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	p := peercred.Process{PID: child.Process.Pid, Start: procid.Start(child.Process.Pid)}
	s.SetGate(func(int, *Request) error { child.Process.Kill(); child.Wait(); return nil })
	if r := s.call(context.Background(), p, Request{Method: "mac.open"}); r.Code != CodeFailed || handled {
		t.Fatalf("peer exited during gate: %+v, handled %v", r, handled)
	}
}

func TestWireParityFalsyAndEmptyResultsAndParams(t *testing.T) {
	s := startServer(t)
	resultCases := []struct {
		name string
		val  any
		want string
	}{
		{"nil", nil, `{"id":1,"result":null}`},
		{"empty-string", "", `{"id":1,"result":""}`},
		{"zero", 0, `{"id":1,"result":0}`},
		{"false", false, `{"id":1,"result":false}`},
		{"empty-slice", []string{}, `{"id":1,"result":[]}`},
		{"empty-map", map[string]any{}, `{"id":1,"result":{}}`},
	}
	for _, tc := range resultCases {
		tc := tc
		s.Handle("res."+tc.name, func(context.Context, Request) (any, error) {
			return tc.val, nil
		})
	}
	path, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sc := bufio.NewScanner(conn)
	for _, tc := range resultCases {
		if _, err := fmt.Fprintf(conn, `{"id":1,"method":"res.%s"}`+"\n", tc.name); err != nil {
			t.Fatal(err)
		}
		if !sc.Scan() {
			t.Fatalf("%s: scan failed: %v", tc.name, sc.Err())
		}
		if got := sc.Text(); got != tc.want {
			t.Errorf("result %s wire = %s, want %s", tc.name, got, tc.want)
		}
	}

	// Verify CallStream client params wire parity (including falsy/empty values).
	var gotParams string
	s.Handle("rawparams", func(_ context.Context, req Request) (any, error) {
		gotParams = string(req.Params)
		return "ok", nil
	})
	paramCases := []struct {
		name   string
		params any
		want   string
	}{
		{"nil", nil, ""},
		{"empty-map", map[string]any{}, "{}"},
		{"empty-slice", []int{}, "[]"},
		{"empty-string", "", `""`},
		{"zero", 0, "0"},
		{"false", false, "false"},
	}
	for _, tc := range paramCases {
		gotParams = "<unset>"
		if err := Call(context.Background(), "rawparams", tc.params, nil); err != nil {
			t.Fatalf("params %s: %v", tc.name, err)
		}
		if gotParams != tc.want {
			t.Errorf("params %s received %q, want %q", tc.name, gotParams, tc.want)
		}
	}
}

func TestUnmarshalableResultRecoversOnSameConn(t *testing.T) {
	s := startServer(t)
	s.Handle("badres", func(context.Context, Request) (any, error) {
		return func() {}, nil
	})
	path, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sc := bufio.NewScanner(conn)

	// Request 1: unmarshalable result produces CodeFailed fallback without closing conn.
	if _, err := conn.Write([]byte(`{"id":1,"method":"badres"}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if !sc.Scan() {
		t.Fatalf("scan 1: %v", sc.Err())
	}
	var resp1 Response
	if err := json.Unmarshal(sc.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	if resp1.ID != 1 || resp1.Code != CodeFailed || !strings.Contains(resp1.Error, "结果无法编码：") {
		t.Fatalf("badres response = %+v", resp1)
	}

	// Request 2 on the SAME connection still succeeds.
	if _, err := conn.Write([]byte(`{"id":2,"method":"echo","params":{"ok":true}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	if !sc.Scan() {
		t.Fatalf("scan 2 (connection closed prematurely?): %v", sc.Err())
	}
	var resp2 Response
	if err := json.Unmarshal(sc.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if resp2.ID != 2 || resp2.Error != "" || len(resp2.Result) == 0 {
		t.Fatalf("second call on same conn = %+v", resp2)
	}
}

func TestUnmarshalableClientParams(t *testing.T) {
	startServer(t)
	err := Call(context.Background(), "echo", make(chan int), nil)
	if err == nil {
		t.Fatal("expected marshal error for chan params")
	}
	// Server remains healthy for subsequent calls.
	var out map[string]any
	if err := Call(context.Background(), "echo", map[string]any{"x": 1}, &out); err != nil {
		t.Fatalf("subsequent call failed: %v", err)
	}
}

func TestLargePayloadRoundTrip(t *testing.T) {
	s := startServer(t)
	s.Handle("big", func(_ context.Context, req Request) (any, error) {
		var in struct {
			Blob string `json:"blob"`
		}
		if err := json.Unmarshal(req.Params, &in); err != nil {
			return nil, err
		}
		return map[string]string{"blob": in.Blob}, nil
	})
	blob := strings.Repeat("abcdefgh", 16<<10) // 128 KiB > 64 KiB
	var out struct {
		Blob string `json:"blob"`
	}
	if err := Call(context.Background(), "big", map[string]string{"blob": blob}, &out); err != nil {
		t.Fatalf("large payload call: %v", err)
	}
	if out.Blob != blob {
		t.Fatalf("large payload mismatch: len=%d want=%d", len(out.Blob), len(blob))
	}
}

func TestCallStream100ChunksWithDerivedTimeoutRace(t *testing.T) {
	s := startServer(t)
	s.Handle("stream100", func(ctx context.Context, req Request) (any, error) {
		for i := range 100 {
			stream := "stdout"
			if i%2 == 1 {
				stream = "stderr"
			}
			// Derived timeout context exercises the context.AfterFunc branch under -race.
			emitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := Emit(emitCtx, stream, []byte(fmt.Sprintf("chunk-%03d", i)))
			cancel()
			if err != nil {
				return nil, err
			}
		}
		return map[string]int{"count": 100}, nil
	})

	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			var received []Chunk
			var out struct {
				Count int `json:"count"`
			}
			err := CallStream(context.Background(), "stream100", nil, &out, func(c Chunk) error {
				received = append(received, c)
				return nil
			})
			if err != nil {
				t.Errorf("worker %d: CallStream error: %v", worker, err)
				return
			}
			if out.Count != 100 || len(received) != 100 {
				t.Errorf("worker %d: count=%d received=%d, want 100", worker, out.Count, len(received))
				return
			}
			for i, c := range received {
				wantStream := "stdout"
				if i%2 == 1 {
					wantStream = "stderr"
				}
				if c.Seq != int64(i+1) || c.Stream != wantStream || string(c.Data) != fmt.Sprintf("chunk-%03d", i) {
					t.Errorf("worker %d chunk %d: got %+v", worker, i, c)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestForgedIgnoredFieldsRejectedOnWire(t *testing.T) {
	s := startServer(t)
	type seen struct {
		Peer        int    `json:"peer"`
		Session     string `json:"session"`
		Agent       bool   `json:"agent"`
		TaskRun     string `json:"taskRun"`
		TaskUnowned bool   `json:"taskUnowned"`
	}
	s.Handle("inspect", func(_ context.Context, req Request) (any, error) {
		return seen{
			Peer:        req.Peer,
			Session:     req.Session,
			Agent:       req.Agent,
			TaskRun:     req.TaskRun,
			TaskUnowned: req.TaskUnowned,
		}, nil
	})
	path, err := SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(`{"id":1,"method":"inspect","peer":999,"Peer":999,"session":"evil","Session":"evil","agent":true,"Agent":true,"taskRun":"evil","TaskRun":"evil","taskUnowned":true,"TaskUnowned":true}` + "\n")); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(conn)
	if !sc.Scan() {
		t.Fatalf("scan: %v", sc.Err())
	}
	var resp Response
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	var got seen
	if err := json.Unmarshal(resp.Result, &got); err != nil {
		t.Fatal(err)
	}
	if got.Peer != os.Getpid() || got.Session != "" || got.Agent || got.TaskRun != "" || got.TaskUnowned {
		t.Fatalf("forged json:\"-\" fields leaked through: %+v", got)
	}
}

func BenchmarkCallRoundTrip(b *testing.B) {
	state := b.TempDir()
	b.Setenv("XDG_STATE_HOME", state)
	s := NewServer()
	s.Handle("ping", func(_ context.Context, req Request) (any, error) {
		return map[string]any{"ok": true, "n": 1}, nil
	})
	path, err := SocketPath()
	if err != nil {
		b.Fatal(err)
	}
	if err := s.Listen(path); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	ctx := context.Background()
	params := map[string]any{"a": 1}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var out map[string]any
		if err := Call(ctx, "ping", params, &out); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCallStream100Chunks(b *testing.B) {
	state := b.TempDir()
	b.Setenv("XDG_STATE_HOME", state)
	s := NewServer()
	payload := []byte(strings.Repeat("x", 256))
	s.Handle("stream", func(ctx context.Context, req Request) (any, error) {
		for range 100 {
			if err := Emit(ctx, "stdout", payload); err != nil {
				return nil, err
			}
		}
		return "done", nil
	})
	path, err := SocketPath()
	if err != nil {
		b.Fatal(err)
	}
	if err := s.Listen(path); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		var out string
		if err := CallStream(ctx, "stream", nil, &out, func(Chunk) error { return nil }); err != nil {
			b.Fatal(err)
		}
	}
}
