package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
