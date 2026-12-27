package ptyd

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/apierr"
	"loom/internal/hostenv"
)

// Client talks to the daemon. Calls dial independently unless an API Server
// owns an observation session for list/get/screen. Mutations and streams
// always make their own connection and hello.
type Client struct {
	Socket string
	Spawn  func() error
	// OnRemoved runs after Kill has removed a terminal. The API server uses
	// this single lifecycle hook to reap per-terminal state for every caller.
	OnRemoved func(id string)

	spawnMu writeLock
	// gate: Create holds it shared, RestartIfIdle exclusively, so no
	// terminal is created while an idle daemon is being replaced.
	gate          sync.RWMutex
	observationMu sync.Mutex
	observation   *observation
	warmMu        sync.Mutex
	warm          *warmConn
}

type warmConn struct {
	done   chan struct{}
	cancel context.CancelFunc
	socket string
	conn   net.Conn
	hello  Response
	err    error
}

func (w *warmConn) discard() {
	w.cancel()
	<-w.done
	if w.conn != nil {
		w.conn.Close()
		w.conn = nil
	}
}

// ErrUnavailable means no daemon answers on the socket.
var ErrUnavailable = errors.New("终端守护进程 ptyd 未运行")

// ErrNoAnswer means a connected daemon stopped answering mid-request (EOF, a
// read or write timeout, a closed connection). It is kept apart from
// ErrUnavailable: the daemon may still own terminals, so callers that treat
// "not running" as "no terminals" must not take this for it.
var ErrNoAnswer = errors.New("终端服务没响应")

func noAnswer(err error) error { return fmt.Errorf("%w：%w", ErrNoAnswer, err) }

// busyError: a daemon accepted the connection but did not answer in time.
// It is alive (busy, stopped, swapping), not gone: never start another one
// for it (Orca killed every agent by taking "no answer" for "dead").
type busyError struct{ err error }

func (e *busyError) Error() string { return "ptyd 没有响应：" + e.err.Error() }
func (e *busyError) Unwrap() error { return e.err }

// dialWithin bounds both the connect and the daemon's hello.
func (c *Client) dialWithin(dial, hello time.Duration) (net.Conn, Response, error) {
	return c.dialWithinContext(context.Background(), dial, hello)
}

func (c *Client) dialWithinContext(ctx context.Context, dial, hello time.Duration) (net.Conn, Response, error) {
	conn, err := (&net.Dialer{Timeout: dial}).DialContext(ctx, "unix", c.Socket)
	if err != nil {
		return nil, Response{}, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	conn.SetDeadline(time.Now().Add(hello))
	if err := WriteJSON(conn, Request{Op: "hello", Version: Version}); err != nil {
		conn.Close()
		return nil, Response{}, &busyError{err}
	}
	var reply Response
	if err := readJSON(conn, &reply); err != nil {
		conn.Close()
		return nil, Response{}, &busyError{err}
	}
	if !reply.OK {
		conn.Close()
		return nil, reply, &RemoteError{Msg: reply.Error}
	}
	if err := ctx.Err(); err != nil {
		conn.Close()
		return nil, Response{}, err
	}
	conn.SetDeadline(time.Time{})
	return conn, reply, nil
}

func classifyDialError(err error) error {
	var busy *busyError
	if errors.As(err, &busy) {
		return noAnswer(err)
	}
	var remote *RemoteError
	if errors.As(err, &remote) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrUnavailable, err)
}

func (c *Client) dial() (net.Conn, error) {
	conn, _, err := c.dialDaemon()
	return conn, err
}

// dialDaemon retains the identity from the same connection's handshake.
func (c *Client) dialDaemon() (net.Conn, Response, error) {
	return c.dialDaemonContext(context.Background())
}

func (c *Client) dialDaemonContext(ctx context.Context) (net.Conn, Response, error) {
	dial := func() (net.Conn, Response, error) { return c.dialWithinContext(ctx, 2*time.Second, 5*time.Second) }
	conn, hello, err := dial()
	if err != nil && ctx.Err() != nil {
		return nil, Response{}, ctx.Err()
	}
	if err == nil {
		return conn, hello, nil
	}
	var busy *busyError
	var remote *RemoteError
	if errors.As(err, &busy) {
		return nil, Response{}, noAnswer(err)
	}
	if errors.As(err, &remote) {
		return nil, Response{}, err
	}
	if c.Spawn == nil {
		return nil, Response{}, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if err := c.spawnMu.LockContext(ctx, nil); err != nil {
		return nil, Response{}, err
	}
	defer c.spawnMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, Response{}, err
	}
	if conn, hello, err := dial(); err == nil {
		return conn, hello, nil // another call started it meanwhile
	} else if ctx.Err() != nil {
		return nil, Response{}, ctx.Err()
	} else if errors.As(err, &busy) {
		return nil, Response{}, noAnswer(err)
	} else if errors.As(err, &remote) {
		return nil, Response{}, err
	}
	if err := c.Spawn(); err != nil {
		return nil, Response{}, fmt.Errorf("启动 ptyd 失败：%w", err)
	}
	var last error
	started := time.Now()
	deadline := started.Add(5 * time.Second)
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, Response{}, ctx.Err()
		case <-timer.C:
		}
		if err := ctx.Err(); err != nil {
			return nil, Response{}, err
		}
		conn, hello, err := dial()
		if err == nil {
			return conn, hello, nil
		}
		if ctx.Err() != nil {
			return nil, Response{}, ctx.Err()
		}
		if errors.As(err, &remote) {
			return nil, Response{}, err
		}
		last = err
		rem := time.Until(deadline)
		if rem <= 0 {
			break
		}
		wait := 50 * time.Millisecond
		if time.Since(started) < 500*time.Millisecond {
			wait = 10 * time.Millisecond
		}
		if wait > rem {
			wait = rem
		}
		timer.Reset(wait)
	}
	return nil, Response{}, classifyDialError(last)
}

// Ping connects without spawning and returns the daemon's pid.
func (c *Client) Ping() (int, error) {
	return c.PingContext(context.Background())
}

// PingContext lets a subscriber cancel the confirmation of a daemon generation.
func (c *Client) PingContext(ctx context.Context) (int, error) {
	return c.PingWithinContext(ctx, 2*time.Second, 5*time.Second)
}

// PingWithin is Ping with its own limits for the connect and for the hello. A
// daemon that accepted the connection and does not answer (stopped, swapping,
// swamped) is reported after `hello`, not after the default five seconds:
// callers that sit in a request path (GET /api/health) cannot wait that long.
func (c *Client) PingWithin(dial, hello time.Duration) (int, error) {
	return c.PingWithinContext(context.Background(), dial, hello)
}

// PingWithinContext also stops the handshake when the request ends.
func (c *Client) PingWithinContext(ctx context.Context, dial, hello time.Duration) (int, error) {
	conn, reply, err := c.dialWithinContext(ctx, dial, hello)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return 0, err
	}
	conn.Close()
	return reply.PID, nil
}

// Ensure makes sure a daemon runs, starting one when needed.
func (c *Client) Ensure() error {
	conn, err := c.dial()
	if err != nil {
		return err
	}
	return conn.Close()
}

func (c *Client) call(req Request) (Response, error) {
	return c.callContext(context.Background(), req)
}

// callContext is call bound to ctx. Creation keeps the reply once sent.
func (c *Client) callContext(ctx context.Context, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	conn, hello, err := c.dialDaemonContext(ctx)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	return exchange(ctx, conn, hello.PID, req)
}

// exchange is one complete request/response, never a replay of a mutation.
func exchange(ctx context.Context, conn net.Conn, pid int, req Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if req.Op == "create" || req.Op == "create-await-viewer" {
		// Sending create is the point of no return. Keep the bounded reply
		// wait so the caller gets the terminal ID, including for cleanup.
		ctx = context.WithoutCancel(ctx)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline := time.Now().Add(15 * time.Second)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	conn.SetDeadline(deadline)
	defer conn.SetDeadline(time.Time{})
	if err := WriteJSON(conn, req); err != nil {
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		return Response{}, noAnswer(err)
	}
	var resp Response
	if err := readJSON(conn, &resp); err != nil {
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		return Response{}, noAnswer(err)
	}
	if !resp.OK {
		if resp.Error == ErrUnavailable.Error() {
			return resp, ErrUnavailable
		}
		return resp, &RemoteError{Msg: resp.Error}
	}
	resp.PID = pid
	return resp, nil
}

// observation owns one actual hello-authorized socket, not an authority for
// future connections. ioGate serializes whole frames; mu lets Close interrupt
// an in-flight read/dial without waiting for that IO lock.
type observation struct {
	ioGate    chan struct{}
	mu        sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	closed    bool
	epoch     uint64
	conn      net.Conn
	pid       int
	socket    string
	docEvents bool
}

// PrepareObserve begins spawning/dialing ptyd in the background so Observe can
// adopt the already-handshaked connection directly. The caller must invoke the
// returned cancel function (e.g. via defer) to clean up if Observe is never
// called.
func (c *Client) PrepareObserve() func() {
	ctx, cancel := context.WithCancel(context.Background())
	w := &warmConn{
		done:   make(chan struct{}),
		cancel: cancel,
		socket: c.Socket,
	}
	c.warmMu.Lock()
	prev := c.warm
	c.warm = w
	c.warmMu.Unlock()
	if prev != nil {
		prev.discard()
	}
	go func() {
		defer close(w.done)
		w.conn, w.hello, w.err = c.dialDaemonContext(ctx)
	}()
	return func() {
		c.warmMu.Lock()
		owned := c.warm == w
		if owned {
			c.warm = nil
		}
		c.warmMu.Unlock()
		if owned {
			w.discard()
		}
	}
}

func (c *Client) takeWarm(ctx context.Context, socket string) (net.Conn, Response, error, bool) {
	c.warmMu.Lock()
	w := c.warm
	c.warm = nil
	c.warmMu.Unlock()
	if w == nil {
		return nil, Response{}, nil, false
	}
	if w.socket != socket {
		w.discard()
		return nil, Response{}, nil, false
	}
	select {
	case <-w.done:
		w.cancel()
		return w.conn, w.hello, w.err, true
	case <-ctx.Done():
		w.discard()
		return nil, Response{}, ctx.Err(), true
	}
}

// Observe eagerly opens the API Server's sole read-only session. The owner
// must call the returned close function. Closing it leaves this shared
// Client's independent calls usable (notably the test daemon's cleanup).
func (c *Client) Observe() (func(), error) {
	ctx, cancel := context.WithCancel(context.Background())
	o := &observation{ctx: ctx, cancel: cancel, ioGate: make(chan struct{}, 1)}
	c.observationMu.Lock()
	if c.observation != nil {
		c.observationMu.Unlock()
		cancel()
		return nil, errors.New("ptyd observation already has an owner")
	}
	c.observation = o
	c.observationMu.Unlock()
	close := func() {
		o.mu.Lock()
		o.closed = true
		o.dropLocked()
		o.mu.Unlock()
		cancel()
		c.observationMu.Lock()
		if c.observation == o {
			c.observation = nil
		}
		c.observationMu.Unlock()
	}
	o.ioGate <- struct{}{}
	_, _, err := o.connect(ctx, c)
	<-o.ioGate
	if err != nil {
		close()
		return nil, err
	}
	return close, nil
}

// dropLocked ends this connection generation. A dial already in flight may
// not install a connection from before a restart/close invalidation.
func (o *observation) dropLocked() {
	o.epoch++
	if o.conn != nil {
		o.conn.Close()
	}
	o.conn, o.pid = nil, 0
}

// connect is called with ioGate held; every replacement performs a real hello.
func (o *observation) connect(ctx context.Context, c *Client) (net.Conn, int, error) {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil, 0, context.Canceled
	}
	if o.conn != nil && o.socket != c.Socket {
		o.dropLocked()
	}
	if o.conn != nil {
		conn, pid := o.conn, o.pid
		o.mu.Unlock()
		return conn, pid, nil
	}
	epoch, socket := o.epoch, c.Socket
	o.mu.Unlock()
	dialCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(o.ctx, cancel)
	defer stop()
	defer cancel()
	conn, hello, err, usedWarm := c.takeWarm(dialCtx, socket)
	if !usedWarm {
		conn, hello, err = c.dialDaemonContext(dialCtx)
	}
	if err != nil {
		return nil, 0, err
	}
	if hello.Version != Version || hello.PID <= 0 {
		conn.Close()
		return nil, 0, noAnswer(errors.New("ptyd returned an invalid hello"))
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.epoch != epoch || c.Socket != socket {
		conn.Close()
		return nil, 0, noAnswer(errors.New("ptyd observation was closed or invalidated"))
	}
	o.conn, o.pid, o.socket, o.docEvents = conn, hello.PID, socket, hello.DocEvents
	return conn, hello.PID, nil
}

// SupportsDocEvents reports whether the observed ptyd advertised daemon-wide
// event streaming (e.g. herdr-app title sync) in its hello handshake.
func (c *Client) SupportsDocEvents() bool {
	if c == nil {
		return false
	}
	o := c.observationSession()
	if o == nil {
		return false
	}
	o.mu.Lock()
	ok := o.docEvents
	o.mu.Unlock()
	return ok
}

func (c *Client) observationSession() *observation {
	c.observationMu.Lock()
	defer c.observationMu.Unlock()
	return c.observation
}

func (c *Client) invalidateObservation() {
	if o := c.observationSession(); o != nil {
		o.mu.Lock()
		o.dropLocked()
		o.mu.Unlock()
	}
}

func (c *Client) observe(req Request) (Response, error) {
	return c.observeContext(context.Background(), req)
}

func (c *Client) observeContext(ctx context.Context, req Request) (Response, error) {
	if o := c.observationSession(); o != nil {
		return o.call(ctx, c, req)
	}
	return c.callContext(ctx, req)
}

func (o *observation) call(ctx context.Context, c *Client, req Request) (Response, error) {
	select {
	case o.ioGate <- struct{}{}:
	case <-ctx.Done():
		return Response{}, ctx.Err()
	case <-o.ctx.Done():
		return Response{}, o.ctx.Err()
	}
	defer func() { <-o.ioGate }()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	conn, pid, err := o.connect(ctx, c)
	if err != nil {
		return Response{}, err
	}
	resp, err := exchange(ctx, conn, pid, req)
	o.mu.Lock()
	if ctx.Err() != nil {
		err = ctx.Err()
	} else if o.closed || o.conn != conn {
		err = noAnswer(errors.New("ptyd observation was closed or invalidated"))
	}
	o.mu.Unlock()
	if err == nil && (req.Op == "get" && (resp.Terminal == nil || resp.Terminal.ID != req.ID) || req.Op == "screen" && resp.Screen == nil) {
		err = noAnswer(errors.New("ptyd returned an invalid observation"))
	}
	var remote *RemoteError
	if err != nil && (!errors.As(err, &remote) || remote.Msg == "") {
		o.mu.Lock()
		o.dropLocked()
		o.mu.Unlock()
	}
	// Never return old data or replay after uncertain IO. The next read will
	// establish a new connection, with the original admission checks.
	if err != nil {
		return Response{}, err
	}
	return resp, nil
}

// RemoteError is an error the daemon reported. The wire carries only the
// text (the protocol stays as it is: a running ptyd is never restarted for
// a loomd upgrade), so the summary and code are derived here, in loomd, from
// the daemon's fixed messages.
type RemoteError struct{ Msg string }

func (e *RemoteError) Error() string { return e.Msg }

// The daemon's create failures (server.go create, os/exec and pty.Start).
var (
	remoteCWD        = regexp.MustCompile(`^cwd (.+) is not a directory$`)
	remoteNotFound   = regexp.MustCompile(`^exec: "(.+)": executable file not found in \$PATH$`)
	remoteForkExec   = regexp.MustCompile(`^fork/exec (.+): (permission denied|no such file or directory)$`)
	remoteChdir      = regexp.MustCompile(`^chdir (.+): (?:no such file or directory|not a directory)$`)
	remoteBadRequest = regexp.MustCompile(`^(?:cwd must be absolute|invalid environment entry .*|context contains NUL)$`)
)

// Code is the stable machine code of the daemon's reply.
func (e *RemoteError) Code() string {
	if code := apierr.DiskCodeInText(e.Msg); code != "" {
		return code // apierr writes the summary (FT47-02)
	}
	switch {
	case e.Msg == "terminal not found":
		return "terminal_not_found"
	case e.Msg == "terminal has exited":
		return "terminal_exited"
	case remoteCWD.MatchString(e.Msg), remoteChdir.MatchString(e.Msg):
		return "cwd_missing"
	case remoteNotFound.MatchString(e.Msg):
		return "exec_not_found"
	case remoteForkExec.MatchString(e.Msg):
		if remoteForkExec.FindStringSubmatch(e.Msg)[2] == "permission denied" {
			return "exec_permission"
		}
		return "exec_not_found"
	case remoteBadRequest.MatchString(e.Msg):
		return "ptyd_rejected"
	}
	return "ptyd_error"
}

// Summary is the Chinese description of the reply; the text itself stays in
// the error response's detail.
func (e *RemoteError) Summary() string {
	switch e.Code() {
	case "terminal_not_found":
		return "终端不存在"
	case "terminal_exited":
		return "终端已退出，请重新打开"
	case "cwd_missing":
		m := remoteCWD.FindStringSubmatch(e.Msg)
		if m == nil {
			m = remoteChdir.FindStringSubmatch(e.Msg)
		}
		return "工作目录 " + m[1] + " 已不存在"
	case "exec_not_found":
		if m := remoteNotFound.FindStringSubmatch(e.Msg); m != nil {
			return "找不到命令 " + m[1] + "，确认已经安装并在 PATH 里"
		}
		return "找不到程序 " + remoteForkExec.FindStringSubmatch(e.Msg)[1]
	case "exec_permission":
		return "没有执行权限：" + remoteForkExec.FindStringSubmatch(e.Msg)[1]
	case "ptyd_rejected":
		return "终端服务拒绝了这个请求"
	}
	return "终端服务报错"
}

// NotFound reports whether err says the terminal does not exist.
func NotFound(err error) bool {
	var r *RemoteError
	return errors.As(err, &r) && r.Msg == "terminal not found"
}

// List returns every terminal, oldest first.
func (c *Client) List() ([]Info, error) {
	return c.ListContext(context.Background())
}

// ListContext bounds the whole listing, including the daemon handshake.
func (c *Client) ListContext(ctx context.Context) ([]Info, error) {
	terms, _, err := c.ListWithPIDContext(ctx)
	return terms, err
}

// ListWithPID binds a terminal listing to the ptyd that answered it. A
// separate Ping could race a restart and misattribute the old terminals.
func (c *Client) ListWithPID() ([]Info, int, error) {
	return c.ListWithPIDContext(context.Background())
}

// ListWithPIDContext bounds both queued and in-flight observation IO by ctx.
func (c *Client) ListWithPIDContext(ctx context.Context) ([]Info, int, error) {
	resp, err := c.observeContext(ctx, Request{Op: "list"})
	if err != nil {
		return nil, 0, err
	}
	if resp.Terminals == nil {
		resp.Terminals = []Info{}
	}
	return resp.Terminals, resp.PID, nil
}

// Get returns one terminal.
func (c *Client) Get(id string) (Info, error) {
	info, _, err := c.GetWithPID(id)
	return info, err
}

// GetContext reads metadata within the caller's lifetime, including queued IO.
func (c *Client) GetContext(ctx context.Context, id string) (Info, error) {
	info, _, err := c.GetWithPIDContext(ctx, id)
	return info, err
}

// GetWithPID binds a terminal observation to its daemon's handshake.
func (c *Client) GetWithPID(id string) (Info, int, error) {
	return c.GetWithPIDContext(context.Background(), id)
}

// GetWithPIDContext binds the same observation to the caller's lifetime.
func (c *Client) GetWithPIDContext(ctx context.Context, id string) (Info, int, error) {
	resp, err := c.observeContext(ctx, Request{Op: "get", ID: id})
	if err != nil {
		return Info{}, 0, err
	}
	if resp.Terminal == nil {
		return Info{}, 0, errors.New("ptyd 没有返回终端信息")
	}
	return *resp.Terminal, resp.PID, nil
}

// Screen is the terminal's current screen. A ptyd started before this existed
// answers with an unknown-op error.
func (c *Client) Screen(id string) (Screen, error) {
	return c.ScreenContext(context.Background(), id)
}

// ScreenContext is Screen bound to the caller's lifetime.
func (c *Client) ScreenContext(ctx context.Context, id string) (Screen, error) {
	resp, err := c.observeContext(ctx, Request{Op: "screen", ID: id})
	if err != nil {
		return Screen{}, err
	}
	if resp.Screen == nil {
		return Screen{}, errors.New("ptyd 没有返回屏幕")
	}
	return *resp.Screen, nil
}

// ErrHasTerminals: RestartIfIdle found live terminals.
var ErrHasTerminals = errors.New("ptyd 里还有运行中的终端")

// daemonLockFree reports whether the ptyd daemon lock file is not currently
// held by a running or shutting-down daemon. It never creates the lock file.
func daemonLockFree(socket string) bool {
	if socket == "" {
		return true
	}
	f, err := os.OpenFile(socket+".lock", os.O_RDWR, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	return !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN)
}

// RestartIfIdle replaces a daemon that has no terminals (UD-03): it is
// stopped and, when the client can spawn one, started again from the
// caller's binary. With terminals it does nothing and returns
// ErrHasTerminals. Terminal creation through this client waits for it, so
// a terminal cannot appear between the check and the stop.
func (c *Client) RestartIfIdle(stop func(pid int) error) error {
	c.gate.Lock()
	defer c.gate.Unlock()
	list, pid, err := c.ListWithPID()
	if err != nil {
		return err
	}
	ownedCount := 0
	for _, t := range list {
		if !t.External {
			ownedCount++
		}
	}
	if ownedCount > 0 {
		return fmt.Errorf("%w（%d 个）", ErrHasTerminals, ownedCount)
	}
	c.invalidateObservation()
	defer c.invalidateObservation()
	if err := func() error {
		c.spawnMu.Lock()
		defer c.spawnMu.Unlock()
		if err := stop(pid); err != nil {
			return err
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			now, err := c.PingWithin(time.Second, time.Second)
			if err == nil {
				if now != pid {
					return nil
				}
			} else if daemonLockFree(c.Socket) {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("ptyd（pid %d）10 秒内没有退出", pid)
			}
		}
	}(); err != nil {
		return err
	}
	if c.Spawn == nil {
		return nil
	}
	return c.Ensure()
}

// Create starts a terminal.
func (c *Client) Create(spec CreateSpec) (Info, error) {
	return c.CreateContext(context.Background(), spec)
}

// CreateContext honors cancellation up to dispatch of the create request.
func (c *Client) CreateContext(ctx context.Context, spec CreateSpec) (Info, error) {
	c.gate.RLock()
	defer c.gate.RUnlock()
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	// The daemon may predate hostenv and still hold the terminal it was
	// started from (D56); the caller's own entries come later and win.
	spec.Env = append(hostenv.Overrides(LoginShell(), hostenv.OwnBrowser()), spec.Env...)
	if spec.ShellEnv != nil {
		spec.ShellEnv = append(hostenv.Overrides(LoginShell(), hostenv.OwnBrowser()), spec.ShellEnv...)
	}
	op := "create"
	if spec.AwaitViewer {
		if err := c.RequireViewer(); err != nil {
			return Info{}, err
		}
		op = "create-await-viewer"
	}
	resp, err := c.callContext(ctx, Request{Op: op, Spec: &spec})
	if err != nil {
		if spec.AwaitViewer && strings.Contains(err.Error(), `unknown op "create-await-viewer"`) {
			return Info{}, ErrViewerUnsupported
		}
		return Info{}, err
	}
	if resp.Terminal == nil {
		return Info{}, errors.New("ptyd 没有返回终端信息")
	}
	return *resp.Terminal, nil
}

// Input writes ordinary user/model input to a terminal.
func (c *Client) Input(id string, data []byte) error {
	return c.InputOrigin(id, data, true)
}

// InputOrigin writes input and records whether it is ordinary user/model
// input. false is for terminal-generated replies (DA/DSR/color) that must not
// cancel a startup trust confirmation.
func (c *Client) InputOrigin(id string, data []byte, user bool) error {
	_, err := c.InputOriginContext(context.Background(), id, data, user, nil)
	return err
}

// InputOriginContext reports whether the input exchange started. A failed
// hello can return the same transport error as a lost input acknowledgement.
func (c *Client) InputOriginContext(ctx context.Context, id string, data []byte, user bool, check func() error) (bool, error) {
	return c.inputContext(ctx, Request{Op: "input", ID: id, Data: data, User: &user}, check)
}

// InputSubmitContext keeps a user-initiated command distinct from raw
// keystrokes while still counting it as user activity.
func (c *Client) InputSubmitContext(ctx context.Context, id string, data []byte, check func() error) (bool, error) {
	return c.inputContext(ctx, Request{Op: "input", ID: id, Data: data, Delivery: true}, check)
}

// InputDeliveryContext sends an automatic Argo delivery to an unmanaged CLI.
// It may activate a shared viewer without marking the input as human.
func (c *Client) InputDeliveryContext(ctx context.Context, id string, data []byte, check func() error) (bool, error) {
	return c.inputContext(ctx, deliveryRequest(id, data), check)
}

func deliveryRequest(id string, data []byte) Request {
	user := false
	return Request{Op: "input", ID: id, Data: data, User: &user, Delivery: true}
}

// ErrAgentInputUnsupported is an older daemon's explicit refusal of guarded input.
var ErrAgentInputUnsupported = errors.New("终端服务版本旧，自动投递暂停；可手动在终端输入，终端服务下次重启后生效")

// ErrKeyboardChanged is a definite refusal before any Enter byte was written.
var ErrKeyboardChanged = errors.New("terminal keyboard input changed")

type keyboardKey struct{}

type enterGuard struct {
	keys  KeyboardState
	since time.Time
}

// WithKeyboard binds a submit's final Enter to a particular PTY snapshot.
// Older daemons expose only the time of the last user input, which includes
// the paste itself. For them, compare against its acknowledgement.
func WithKeyboard(ctx context.Context, keys KeyboardState, since time.Time) context.Context {
	return context.WithValue(ctx, keyboardKey{}, enterGuard{keys, since})
}

// InputAgent never falls back to ordinary input: an older daemon can keep
// terminals alive across upgrades without understanding launch guards.
func (c *Client) InputAgent(id, run, launch string, data []byte, user bool) error {
	_, err := c.InputAgentContext(context.Background(), id, run, launch, data, user, nil)
	return err
}

// InputAgentContext is the launch-bound counterpart of InputOriginContext.
func (c *Client) InputAgentContext(ctx context.Context, id, run, launch string, data []byte, user bool, check func() error) (bool, error) {
	started, err := c.inputContext(ctx, Request{Op: "input-agent", ID: id, Run: run, Launch: launch, Data: data, User: &user}, check)
	if started && err != nil && strings.Contains(err.Error(), `unknown op "input-agent"`) {
		return true, ErrAgentInputUnsupported
	}
	return started, err
}

// check runs after the handshake, when the caller can still refuse to send
// if the foreground session or the prompt changed while connecting.
func (c *Client) inputContext(ctx context.Context, req Request, check func() error) (started bool, err error) {
	conn, hello, err := c.dialDaemonContext(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	return c.inputAfterHello(ctx, conn, hello, req, check)
}

func (c *Client) inputAfterHello(ctx context.Context, conn net.Conn, hello Response, req Request, check func() error) (bool, error) {
	if check != nil {
		if err := check(); err != nil {
			return false, err
		}
	}
	if guard, bound := ctx.Value(keyboardKey{}).(enterGuard); bound {
		// A replacement daemon can understand input-agent yet silently
		// ignore its new fields. Never drop a previously acquired guard.
		if guard.keys.ID != "" {
			if !hello.KeyboardGuard {
				return false, ErrKeyboardChanged
			}
			req.Keyboard = guard.keys
		} else {
			// The original terminal listing predates this handshake.
			info, pid, err := c.GetWithPIDContext(ctx, req.ID)
			if err != nil {
				return false, err
			}
			if pid != hello.PID || info.InputAt.After(guard.since) || hello.KeyboardGuard != (info.Keyboard.ID != "") {
				return false, ErrKeyboardChanged
			}
			req.Keyboard = info.Keyboard
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// After the first possible input byte, collect the actual receipt under
	// the normal exchange deadline even if the HTTP client has gone away.
	_, err := exchange(context.Background(), conn, hello.PID, req)
	var remote *RemoteError
	if req.Keyboard.ID != "" && errors.As(err, &remote) && remote.Msg == ErrKeyboardChanged.Error() {
		return true, ErrKeyboardChanged
	}
	return true, err
}

// Resize changes a terminal's size.
func (c *Client) Resize(id string, cols, rows int) error {
	_, err := c.call(Request{Op: "resize", ID: id, Cols: cols, Rows: rows})
	return err
}

// Repaint asks ptyd to send a non-destructive same-size SIGWINCH to the
// terminal's foreground process group so full-screen TUIs repaint.
func (c *Client) Repaint(id string) error {
	return c.RepaintContext(context.Background(), id)
}

// RepaintContext stops waiting for the reply if the screen reader leaves.
func (c *Client) RepaintContext(ctx context.Context, id string) error {
	_, err := c.callContext(ctx, Request{Op: "repaint", ID: id})
	return err
}

// Rename sets a terminal's title; an empty title returns to automatic titles.
func (c *Client) Rename(id, title string) error {
	_, err := c.call(Request{Op: "rename", ID: id, Title: title})
	return err
}

// SyncTitle propagates an externally managed title (such as an Agent manual
// title) to the underlying herdr-core layout/where label without pinning PTY title.
func (c *Client) SyncTitle(id, title string) error {
	_, err := c.call(Request{Op: "sync-title", ID: id, Title: title})
	return err
}

// SyncWorkspaceName updates cached workspace names on live terminals and syncs
// the matching herdr-app space name and terminal "where" labels.
func (c *Client) SyncWorkspaceName(ws, wsName string, folders []string) error {
	_, err := c.call(Request{Op: "sync-ws-name", WS: ws, Title: wsName, Folders: folders})
	return err
}

// DetachShutdown asks a running ptyd to flush its manifest and shut down
// without hanging up or killing any live herdr-core terminals so a replacement
// ptyd can immediately readopt them with zero terminal loss. Never auto-spawns.
func (c *Client) DetachShutdown() error {
	conn, hello, err := c.dialWithin(2*time.Second, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	c.invalidateObservation()
	_, err = exchange(context.Background(), conn, hello.PID, Request{Op: "detach-shutdown"})
	return err
}

// AttachAgentSpec describes an in-place Agent promotion on a live plain terminal.
type AttachAgentSpec struct {
	Agent     json.RawMessage
	Run       string
	Launch    string
	PID       int
	Start     string
	AutoTitle string
}

// ErrAttachAgentUnsupported is an older daemon's refusal of attach-agent.
var ErrAttachAgentUnsupported = errors.New("终端服务版本旧，暂不支持原位托管")

// ErrDetachAgentUnsupported is an older daemon's refusal of detach-agent.
var ErrDetachAgentUnsupported = errors.New("终端服务版本旧，暂不支持原位解除托管")

// AttachAgent promotes a live non-external plain terminal into an in-place
// managed Agent bound to spec.PID/spec.Start. Older daemons return
// ErrAttachAgentUnsupported so callers can fall back seamlessly.
func (c *Client) AttachAgent(id string, spec AttachAgentSpec) (Info, error) {
	return c.AttachAgentContext(context.Background(), id, spec)
}

// AttachAgentContext is AttachAgent bound to the caller's context lifetime.
func (c *Client) AttachAgentContext(ctx context.Context, id string, spec AttachAgentSpec) (Info, error) {
	resp, err := c.callContext(ctx, Request{
		Op:        "attach-agent",
		ID:        id,
		Run:       spec.Run,
		Launch:    spec.Launch,
		PID:       spec.PID,
		Start:     spec.Start,
		Agent:     spec.Agent,
		AutoTitle: spec.AutoTitle,
	})
	if err != nil {
		if strings.Contains(err.Error(), `unknown op "attach-agent"`) {
			return Info{}, ErrAttachAgentUnsupported
		}
		return Info{}, err
	}
	if resp.Terminal == nil {
		return Info{}, errors.New("ptyd 没有返回终端信息")
	}
	return *resp.Terminal, nil
}

// DetachAgent atomically flushes unread input and demotes an in-place Agent
// terminal back to its waiting shell. Accepted only from the attached owner
// process (same PID and kernel start identity).
func (c *Client) DetachAgent(id, run, launch string) error {
	_, err := c.call(Request{
		Op:     "detach-agent",
		ID:     id,
		Run:    run,
		Launch: launch,
	})
	if err != nil && strings.Contains(err.Error(), `unknown op "detach-agent"`) {
		return ErrDetachAgentUnsupported
	}
	return err
}

// ReleaseAgent turns id's own Agent terminal into a login shell. The daemon
// accepts this only from the terminal's current _agent process, and returns
// the exact integrated argv/environment for that process to exec.
func (c *Client) ReleaseAgent(id string) (argv, env []string, err error) {
	resp, err := c.call(Request{Op: "release-agent-safe", ID: id})
	if err != nil {
		if strings.Contains(err.Error(), `unknown op "release-agent-safe"`) {
			// A ptyd started by an older Argo keeps running across upgrades.
			return nil, nil, errors.New("终端服务来自旧版 Argo，暂不能安全返回 shell；可打开同目录终端，终端服务下次重启后生效")
		}
		return nil, nil, err
	}
	if len(resp.Command) == 0 {
		return nil, nil, errors.New("ptyd 没有返回登录 shell")
	}
	return resp.Command, resp.Env, nil
}

// Kill ends a terminal and forgets it.
func (c *Client) Kill(id string) error {
	_, err := c.call(Request{Op: "kill", ID: id})
	if err == nil && c.OnRemoved != nil {
		c.OnRemoved(id)
	}
	return err
}

// KillVerified ends id only while its shell is still the observed
// pid/start incarnation. noClients also refuses a terminal that has gained a
// window since an orphan listing. The distinct op fails closed on older ptyd.
func (c *Client) KillVerified(id string, pid int, start string, noClients bool) error {
	_, err := c.call(Request{Op: "kill-verified", ID: id, PID: pid, Start: start, NoClients: noClients})
	if err == nil && c.OnRemoved != nil {
		c.OnRemoved(id)
	}
	return err
}

// IdentityChanged reports kill-verified's refusal to end a changed terminal.
func IdentityChanged(err error) bool {
	var r *RemoteError
	return errors.As(err, &r) && r.Msg == "terminal identity changed"
}

// Stream is an attached terminal.
type Stream struct {
	conn   net.Conn
	br     *bufio.Reader
	wmu    sync.Mutex
	ackBuf [frameHeaderSize + 48]byte
	stop   func() bool

	pid              int
	displaySupported bool
}

// PID returns the ptyd daemon PID that owns this stream's byte offsets.
func (s *Stream) PID() int { return s.pid }

// AttachOptions are the optional parts of an attach.
type AttachOptions struct {
	Flow       bool   // acknowledge output with Stream.Ack
	Since      *int64 // resume after this stream offset when still buffered
	FocusGroup string // windows sharing a focus counter
}

// Attach connects to a terminal's output: the replay first, then live.
func (c *Client) Attach(id string) (*Stream, Info, error) {
	return c.AttachWith(id, AttachOptions{})
}

// AttachWith attaches with flow control or resumption.
func (c *Client) AttachWith(id string, opts AttachOptions) (*Stream, Info, error) {
	return c.AttachWithContext(context.Background(), id, opts)
}

// AttachWithContext binds both the handshake and returned stream to ctx.
func (c *Client) AttachWithContext(ctx context.Context, id string, opts AttachOptions) (*Stream, Info, error) {
	conn, hello, err := c.dialDaemonContext(ctx)
	if err != nil {
		return nil, Info{}, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	fail := func(err error) (*Stream, Info, error) {
		stop()
		conn.Close()
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, Info{}, err
	}
	conn.SetDeadline(time.Now().Add(15 * time.Second))
	if err := WriteJSON(conn, Request{Op: "attach", ID: id, Flow: opts.Flow, Since: opts.Since, FocusGroup: opts.FocusGroup}); err != nil {
		return fail(noAnswer(err))
	}
	var resp Response
	if err := readJSON(conn, &resp); err != nil {
		return fail(noAnswer(err))
	}
	conn.SetDeadline(time.Time{})
	if !resp.OK {
		return fail(&RemoteError{Msg: resp.Error})
	}
	if resp.Terminal == nil {
		return fail(errors.New("ptyd 没有返回终端信息"))
	}
	if ctx.Err() != nil {
		return fail(ctx.Err())
	}
	return &Stream{conn: conn, br: bufio.NewReaderSize(conn, 64<<10), stop: stop, pid: hello.PID, displaySupported: resp.DisplaySupported}, *resp.Terminal, nil
}

// Next returns the next message: raw output (data) or an event.
func (s *Stream) Next() (data []byte, ev *Event, err error) {
	return s.NextInto(nil)
}

// NextInto returns the next message, reusing buf's backing array for the frame
// payload when its capacity suffices. For raw output, data may alias buf until
// the next NextInto call.
func (s *Stream) NextInto(buf []byte) (data []byte, ev *Event, err error) {
	var r io.Reader = s.conn
	if s.br != nil {
		r = s.br
	}
	kind, payload, err := ReadFrameInto(r, buf)
	if err != nil {
		return nil, nil, err
	}
	if kind == FrameData {
		return payload, nil, nil
	}
	var e Event
	if err := json.Unmarshal(payload, &e); err != nil {
		return nil, nil, err
	}
	if e.Type == "snapshot" {
		e.DisplaySupported = s.displaySupported
	}
	return nil, &e, nil
}

// Write sends input.
func (s *Stream) Write(p []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteFrame(s.conn, FrameData, p)
}

// SetInputOrigin marks the origin of the next data frame on this attach
// stream. The daemon defaults to user input; the web viewer explicitly marks
// terminal-generated DA/DSR/color replies as false.
func (s *Stream) SetInputOrigin(user bool) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteJSON(s.conn, Event{Type: "input-origin", User: &user})
}

// Resize asks for a new size.
func (s *Stream) Resize(cols, rows int, focusSeq uint64) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteJSON(s.conn, Event{Type: "resize", Cols: cols, Rows: rows, FocusSeq: focusSeq})
}

// SetDisplay only sends the control event on a stream that advertised it.
func (s *Stream) SetDisplay(display *Display, focusSeq uint64) error {
	if !s.displaySupported || display == nil {
		return nil
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteJSON(s.conn, Event{Type: "display", Display: display, FocusSeq: focusSeq})
}

// Ack acknowledges n bytes of output processed (flow control).
func (s *Stream) Ack(n int) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	payload := s.ackBuf[frameHeaderSize:frameHeaderSize]
	payload = append(payload, `{"type":"ack","n":`...)
	payload = strconv.AppendInt(payload, int64(n), 10)
	payload = append(payload, '}')
	return writePrependFrame(s.conn, FrameJSON, s.ackBuf[:], len(payload))
}

// Close detaches; the terminal keeps running.
func (s *Stream) Close() error {
	if s.stop != nil {
		s.stop()
	}
	return s.conn.Close()
}

// Subscribe streams daemon-wide events until ctx ends or the daemon goes
// away; the channel is closed then.
func (c *Client) Subscribe(ctx context.Context) (<-chan Event, error) {
	conn, hello, err := c.dialDaemonContext(ctx)
	if err != nil {
		return nil, err
	}
	// exchange 为建流握手设置时限，并在 ctx 结束时关闭 conn；
	// 收到 OK 后，其延迟清理会移除 deadline，交还给流式读取。
	if _, err := exchange(ctx, conn, hello.PID, Request{Op: "subscribe"}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("subscribe: %w", err)
	}
	ch := make(chan Event, 64)
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	if err := ctx.Err(); err != nil {
		stop()
		conn.Close()
		return nil, err
	}
	go func() {
		defer stop()
		defer conn.Close()
		defer close(ch)
		for {
			var ev Event
			if err := readJSON(conn, &ev); err != nil {
				return
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}
