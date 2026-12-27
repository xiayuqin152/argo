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
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/apierr"
	"loom/internal/herdrcore"
	"loom/internal/hostenv"
	"loom/internal/procid"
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
	// gate: Create holds it shared, RestartIfIdle/RestartDetach exclusively, so no
	// terminal is created while a daemon is being replaced.
	gate          sync.RWMutex
	observationMu sync.Mutex
	observation   *observation
	warmMu        sync.Mutex
	warm          *warmConn

	capsMu                sync.Mutex
	capsPID               int
	capsDocEvents         bool
	capsDetachShutdown    bool
	onCapabilitiesChanged func(Response)

	handoffMu     sync.Mutex
	handoffActive atomic.Bool
	handoffDone   chan struct{}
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
	reply, err := c.ProbeHelloWithin(ctx, dial, hello)
	if err != nil {
		return 0, err
	}
	return reply.PID, nil
}

// ProbeHelloWithin performs a non-spawning hello handshake and returns the
// daemon's full greeting (including PID and capability flags).
func (c *Client) ProbeHelloWithin(ctx context.Context, dial, hello time.Duration) (Response, error) {
	conn, reply, err := c.dialWithinContext(ctx, dial, hello)
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		return Response{}, err
	}
	conn.Close()
	c.recordHello(reply)
	return reply, nil
}

// HelloSupportsLosslessDetach reports whether a ptyd hello greeting supports
// zero-drop detach-shutdown + herdr-core readoption. Explicit DetachShutdown is
// advertised by v1.0.170+; earlier herdr-core daemons (v1.0.74–v1.0.169)
// advertise DocEvents: true and already implement detach-shutdown.
func HelloSupportsLosslessDetach(hello Response) bool {
	return hello.DetachShutdown || hello.DocEvents
}

// SetCapabilitiesObserver registers (or clears when nil) a callback invoked
// when a daemon handshake reports protocol capabilities. Safe for concurrent
// use with Observe, Ping, and Subscribe.
func (c *Client) SetCapabilitiesObserver(fn func(Response)) {
	if c == nil {
		return
	}
	c.capsMu.Lock()
	c.onCapabilitiesChanged = fn
	c.capsMu.Unlock()
}

func (c *Client) recordHello(hello Response) {
	if c == nil || hello.PID <= 0 {
		return
	}
	detach := HelloSupportsLosslessDetach(hello)
	c.capsMu.Lock()
	changed := c.capsPID != 0 && (c.capsDocEvents != hello.DocEvents || c.capsDetachShutdown != detach)
	firstDocEvents := c.capsPID == 0 && hello.DocEvents
	c.capsPID = hello.PID
	c.capsDocEvents = hello.DocEvents
	c.capsDetachShutdown = detach
	cb := c.onCapabilitiesChanged
	c.capsMu.Unlock()
	if cb != nil && (changed || firstDocEvents) {
		cb(hello)
	}
}

func (c *Client) beginHandoff() {
	c.handoffMu.Lock()
	if c.handoffDone == nil {
		c.handoffDone = make(chan struct{})
	}
	c.handoffActive.Store(true)
	c.handoffMu.Unlock()
}

func (c *Client) endHandoff() {
	c.handoffMu.Lock()
	c.handoffActive.Store(false)
	if c.handoffDone != nil {
		close(c.handoffDone)
		c.handoffDone = nil
	}
	c.handoffMu.Unlock()
}

// WaitHandoff blocks up to maxWait if a lossless ptyd restart is actively in
// progress so reconnecting terminal streams wait cleanly instead of failing 503.
// Returns true when an active handoff completed while waiting.
func (c *Client) WaitHandoff(ctx context.Context, maxWait time.Duration) bool {
	if c == nil || !c.handoffActive.Load() {
		return false
	}
	c.handoffMu.Lock()
	ch := c.handoffDone
	c.handoffMu.Unlock()
	if ch == nil {
		return false
	}
	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return false
	}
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
	ioGate         chan struct{}
	mu             sync.Mutex
	ctx            context.Context
	cancel         context.CancelFunc
	closed         bool
	epoch          uint64
	conn           net.Conn
	pid            int
	socket         string
	docEvents      bool
	detachShutdown bool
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
	o.conn, o.pid, o.docEvents, o.detachShutdown = nil, 0, false, false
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
	if o.closed || o.epoch != epoch || c.Socket != socket {
		o.mu.Unlock()
		conn.Close()
		return nil, 0, noAnswer(errors.New("ptyd observation was closed or invalidated"))
	}
	o.conn, o.pid, o.socket = conn, hello.PID, socket
	o.docEvents = hello.DocEvents
	o.detachShutdown = HelloSupportsLosslessDetach(hello)
	o.mu.Unlock()
	c.recordHello(hello)
	return conn, hello.PID, nil
}

// SupportsDocEvents reports whether the observed ptyd advertised daemon-wide
// event streaming (e.g. herdr-app title sync) in its hello handshake.
func (c *Client) SupportsDocEvents() bool {
	if c == nil {
		return false
	}
	if o := c.observationSession(); o != nil {
		o.mu.Lock()
		connected, ok := o.conn != nil && o.pid > 0, o.docEvents
		o.mu.Unlock()
		if connected {
			return ok
		}
	}
	c.capsMu.Lock()
	ok := c.capsPID > 0 && c.capsDocEvents
	c.capsMu.Unlock()
	return ok
}

// SupportsDetachShutdown reports whether the currently running ptyd supports
// lossless detach-shutdown + herdr-core readoption. It never auto-spawns ptyd.
func (c *Client) SupportsDetachShutdown() bool {
	if c == nil {
		return false
	}
	if c.handoffActive.Load() {
		c.capsMu.Lock()
		cached := c.capsPID > 0 && c.capsDetachShutdown
		c.capsMu.Unlock()
		return cached
	}
	if o := c.observationSession(); o != nil {
		o.mu.Lock()
		connected, oPID, ok := o.conn != nil && o.pid > 0, o.pid, o.detachShutdown
		o.mu.Unlock()
		if connected {
			c.capsMu.Lock()
			samePID := c.capsPID == 0 || c.capsPID == oPID
			c.capsMu.Unlock()
			if samePID {
				return ok
			}
		}
	}
	reply, err := c.ProbeHelloWithin(context.Background(), time.Second, time.Second)
	if err != nil {
		if !daemonLockFree(c.Socket) {
			c.capsMu.Lock()
			cached := c.capsPID > 0 && c.capsDetachShutdown
			c.capsMu.Unlock()
			return cached
		}
		return false
	}
	return HelloSupportsLosslessDetach(reply)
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
	terms, pid, _, err := c.ListWithPIDAndUnclaimedContext(ctx)
	return terms, pid, err
}

// ListWithPIDAndUnclaimedContext also returns how many entries from a prior
// manifest are still awaiting readoption in the answering ptyd.
func (c *Client) ListWithPIDAndUnclaimedContext(ctx context.Context) ([]Info, int, int, error) {
	resp, err := c.observeContext(ctx, Request{Op: "list"})
	if err != nil {
		return nil, 0, 0, err
	}
	if resp.Terminals == nil {
		resp.Terminals = []Info{}
	}
	return resp.Terminals, resp.PID, resp.Unclaimed, nil
}

// ListNoSpawnWithHelloContext lists terminals on a currently running ptyd
// without ever auto-spawning a new daemon, returning the hello greeting and
// unclaimed count from the same connection.
func (c *Client) ListNoSpawnWithHelloContext(ctx context.Context) ([]Info, Response, int, error) {
	conn, hello, err := c.dialWithinContext(ctx, 2*time.Second, 3*time.Second)
	if err != nil {
		if ctx.Err() != nil {
			return nil, Response{}, 0, ctx.Err()
		}
		return nil, Response{}, 0, classifyDialError(err)
	}
	defer conn.Close()
	c.recordHello(hello)
	resp, err := exchange(ctx, conn, hello.PID, Request{Op: "list"})
	if err != nil {
		return nil, hello, 0, err
	}
	if resp.Terminals == nil {
		resp.Terminals = []Info{}
	}
	return resp.Terminals, hello, resp.Unclaimed, nil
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

// DaemonLockFree reports whether the ptyd daemon lock file is not currently
// held by a running or shutting-down daemon. It never creates the lock file.
func DaemonLockFree(socket string) bool {
	return daemonLockFree(socket)
}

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
	list, pid, unclaimed, err := c.ListWithPIDAndUnclaimedContext(context.Background())
	if err != nil {
		return err
	}
	if unclaimed > 0 {
		return fmt.Errorf("%w（还有 %d 个待接管终端）", ErrHasTerminals, unclaimed)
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
	return c.DetachShutdownPID(context.Background(), 0)
}

// DetachShutdownPID sends detach-shutdown to the running ptyd after verifying
// (when expectedPID > 0) that the answering daemon still has expectedPID.
func (c *Client) DetachShutdownPID(ctx context.Context, expectedPID int) error {
	conn, hello, err := c.dialWithinContext(ctx, 2*time.Second, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if expectedPID > 0 && hello.PID != expectedPID {
		return fmt.Errorf("ptyd 实例已改变（期望 pid %d，实际 pid %d），已中止无损重启", expectedPID, hello.PID)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	token := recordLosslessHandoff(c.Socket, hello.PID)
	if err := ctx.Err(); err != nil {
		clearLosslessHandoff(c.Socket, hello.PID, token)
		return err
	}
	c.invalidateObservation()
	_, err = exchange(ctx, conn, hello.PID, Request{Op: "detach-shutdown"})
	var remote *RemoteError
	if errors.As(err, &remote) {
		clearLosslessHandoff(c.Socket, hello.PID, token)
	}
	return err
}

// VerifyHerdrCoreParity checks BEFORE detaching oldPID that the current
// process resolves a reachable herdr-core socket and sees 100% of live
// non-external terminals reported by oldPID under the exact same instanceID.
func (c *Client) VerifyHerdrCoreParity(ctx context.Context, oldPID int, oldStart string, list []Info) error {
	wantAlive := map[string]bool{}
	for _, t := range list {
		if !t.External && t.Alive {
			wantAlive[t.ID] = true
		}
	}
	if len(wantAlive) == 0 {
		return nil
	}
	sock, owned, err := herdrcore.ResolveSocketReadOnly()
	if err != nil {
		return fmt.Errorf("无法解析 herdr-core 套接字，已拒绝重启以保护现有终端：%w", err)
	}
	if oldPID > 0 && oldPID != os.Getpid() && oldStart != "" {
		if oldEnv, ok := procid.Env(oldPID, oldStart, "ARGO_HC_SOCKET", "HC_SOCKET", "HC_SESSION", "ARGO_HC_DISABLED"); ok {
			if v := strings.TrimSpace(oldEnv["ARGO_HC_DISABLED"]); v != "" && v != "0" && !strings.EqualFold(v, "false") {
				return errors.New("运行中的 ptyd 禁用了 herdr-core，不支持无损热重启")
			}
			for _, k := range []string{"ARGO_HC_SOCKET", "HC_SOCKET", "HC_SESSION"} {
				if strings.TrimSpace(oldEnv[k]) != strings.TrimSpace(os.Getenv(k)) {
					return fmt.Errorf("ptyd 与当前服务的 %s 环境变量不一致，已拒绝重启以保护现有终端", k)
				}
			}
		}
	}
	probe, err := herdrcore.NewClient(herdrcore.ClientOptions{
		Socket:       sock,
		Owned:        &owned,
		AutoStart:    false,
		DialTimeout:  1500 * time.Millisecond,
		HelloTimeout: 2 * time.Second,
	})
	if err != nil {
		return fmt.Errorf("初始化 herdr-core 探针失败：%w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	instanceID := instanceIDForSocket(c.Socket)
	res, err := probe.TerminalList(pctx, herdrcore.ListParams{
		All: true,
		Labels: map[string]string{
			"argo.owned":    "1",
			"argo.instance": instanceID,
		},
	})
	if err != nil || res == nil {
		return fmt.Errorf("无法在 herdr-core（%s）核验存活终端，已拒绝重启以保护现有终端：%v", sock, err)
	}
	liveHC := make(map[string]bool, len(res.Terminals))
	for _, ht := range res.Terminals {
		if ht.State != "finished" {
			if id := ownedHCID(&ht, instanceID); id != "" {
				liveHC[id] = true
			}
		}
	}
	for id := range wantAlive {
		if !liveHC[id] {
			return fmt.Errorf("终端 %s 未在当前 herdr-core 实例（%s）中找到，已拒绝重启以保护现有终端", id, instanceID)
		}
	}
	return nil
}

// CheckTransientLaunchGuards reports a human-readable busy reason if any
// terminal is mid-startup (waiting for viewer readiness or an active startup
// trust observer) or prior manifest entries are still awaiting readoption.
// Note: t.StartupTrust stays "pending" permanently whenever ptyd never sent
// Enter itself (confirmedByArgo); v1.0.170+ exposes exact StartupTrustActive,
// while on v1.0.74–v1.0.169 the trust observer is only active before user input
// within the 38s startup+focus+accept window.
func CheckTransientLaunchGuards(hello Response, list []Info, unclaimed int) (bool, string) {
	if unclaimed > 0 {
		return false, fmt.Sprintf("还有 %d 个终端正在恢复接管", unclaimed)
	}
	awaitingViewer := 0
	pendingTrust := 0
	now := time.Now()
	for _, t := range list {
		if !t.Alive {
			continue
		}
		if t.AwaitingViewer {
			awaitingViewer++
		}
		if hello.DetachShutdown {
			if t.StartupTrustActive {
				pendingTrust++
			}
		} else if t.StartupTrust == TrustPending && t.InputAt.IsZero() && !t.Created.IsZero() && now.Sub(t.Created) < 38*time.Second {
			pendingTrust++
		}
	}
	if awaitingViewer > 0 {
		return false, fmt.Sprintf("有 %d 个终端正在等待界面就绪", awaitingViewer)
	}
	if pendingTrust > 0 {
		return false, fmt.Sprintf("有 %d 个终端正在等待目录信任确认", pendingTrust)
	}
	return true, ""
}

// RestartDetach performs a strictly lossless hot-restart of ptyd:
//  1. Holds gate.Lock() to pause new Create calls through this client;
//  2. Verifies lossless capability, transient startup guards, and 100% herdr-core
//     terminal parity BEFORE touching the running ptyd;
//  3. Holds spawnMu.Lock() so no concurrent call spawns a competing ptyd;
//  4. Sends detach-shutdown (NEVER falling back to SIGTERM/SIGKILL on any error);
//  5. Waits for the old ptyd process to exit, release flock, and unlink socket;
//  6. Spawns the replacement ptyd and waits until the new PID answers hello.
func (c *Client) RestartDetach(ctx context.Context, preflight func(oldPID int, list []Info) error) error {
	c.gate.Lock()
	defer c.gate.Unlock()

	list, hello, unclaimed, err := c.ListNoSpawnWithHelloContext(ctx)
	if err != nil {
		return err
	}
	if !HelloSupportsLosslessDetach(hello) {
		return errors.New("当前运行中的 ptyd 版本不支持无损热重启")
	}
	if ok, reason := CheckTransientLaunchGuards(hello, list, unclaimed); !ok {
		return errors.New(reason)
	}
	oldPID := hello.PID
	oldStart := ""
	if oldPID > 0 && oldPID != os.Getpid() {
		oldStart = procid.Start(oldPID)
	}
	if err := c.VerifyHerdrCoreParity(ctx, oldPID, oldStart, list); err != nil {
		return err
	}
	if preflight != nil {
		if err := preflight(oldPID, list); err != nil {
			return err
		}
	}

	c.beginHandoff()
	defer c.endHandoff()
	c.invalidateObservation()
	defer c.invalidateObservation()

	c.spawnMu.Lock()
	defer c.spawnMu.Unlock()

	if err := c.DetachShutdownPID(ctx, oldPID); err != nil {
		return fmt.Errorf("发送无损交接指令失败（现有终端未受影响）：%w", err)
	}

	// Wait for old ptyd to finish CloseDetach, unlink its socket, release flock,
	// and (for out-of-process daemons) fully exit. Never send SIGTERM.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if err := ctx.Err(); err != nil {
			return err
		}
		procExited := oldPID == os.Getpid() || oldStart == "" || procid.Start(oldPID) != oldStart || procid.Zombie(oldPID)
		lockFree := daemonLockFree(c.Socket)
		_, statErr := os.Lstat(c.Socket)
		sockGone := errors.Is(statErr, os.ErrNotExist)
		if procExited && lockFree && sockGone {
			break
		}
		if procExited && !sockGone {
			if reply, perr := c.ProbeHelloWithin(ctx, 200*time.Millisecond, 500*time.Millisecond); perr == nil && reply.PID > 0 && reply.PID != oldPID {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("旧 ptyd（pid %d）30 秒内未完成无损交接退出", oldPID)
		}
	}

	if c.Spawn == nil {
		return nil
	}
	if err := c.Spawn(); err != nil {
		return fmt.Errorf("启动新版本 ptyd 失败：%w", err)
	}
	var lastErr error
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(25 * time.Millisecond) {
		if err := ctx.Err(); err != nil {
			return err
		}
		reply, perr := c.ProbeHelloWithin(ctx, 2*time.Second, 5*time.Second)
		if perr == nil && reply.PID > 0 && (reply.PID != oldPID || oldPID == os.Getpid()) {
			return nil
		}
		if perr != nil {
			lastErr = perr
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("新 ptyd 启动后 20 秒内未就绪：%v", lastErr)
		}
	}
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
	SinceEpoch string // streamEpoch of Since; mismatch forces fresh snapshot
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
	if err := WriteJSON(conn, Request{Op: "attach", ID: id, Flow: opts.Flow, Since: opts.Since, SinceEpoch: opts.SinceEpoch, FocusGroup: opts.FocusGroup}); err != nil {
		return fail(noAnswer(err))
	}
	var resp Response
	if err := readJSON(conn, &resp); err != nil {
		return fail(noAnswer(err))
	}
	conn.SetDeadline(time.Time{})
	if !resp.OK {
		if resp.Error == ErrUnavailable.Error() {
			return fail(ErrUnavailable)
		}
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
	return c.subscribeConn(ctx, conn, hello)
}

// SubscribeNoSpawn connects to an already-running ptyd and streams daemon-wide
// events without ever invoking c.Spawn.
func (c *Client) SubscribeNoSpawn(ctx context.Context) (<-chan Event, error) {
	conn, hello, err := c.dialWithinContext(ctx, 2*time.Second, 5*time.Second)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, classifyDialError(err)
	}
	return c.subscribeConn(ctx, conn, hello)
}

func (c *Client) subscribeConn(ctx context.Context, conn net.Conn, hello Response) (<-chan Event, error) {
	c.recordHello(hello)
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
