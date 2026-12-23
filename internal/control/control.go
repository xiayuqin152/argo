// Package control is the local channel between `loomd serve` and the CLIs
// that agents run on the dev machine (`loomd browser`, `loomd ui`,
// `loomd review`). It is a unix socket in loomd's private state directory
// that only the same uid may use, carrying one JSON request and one JSON
// response per line. It needs no token: the socket's permissions and the
// peer check are the boundary, like ptyd's.
package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/acceptloop"
	"loom/internal/paths"
	"loom/internal/peercred"
)

// Request is one call. Run, Terminal and Task are what the client claims to
// be, from LOOM_RUN_ID, LOOM_TERMINAL_ID and LOOM_TASK_ID, which loomd sets in
// every terminal, agent and background task it starts. They are only claims:
// a server with a Gate checks them against the connecting process before any
// handler sees them (BG9-01).
type Request struct {
	ID       int64           `json:"id"`
	Method   string          `json:"method"`
	Params   json.RawMessage `json:"params,omitempty"`
	Run      string          `json:"run,omitempty"`
	Terminal string          `json:"terminal,omitempty"`
	Task     string          `json:"task,omitempty"`
	// TaskRun scopes workspace access using the peer's verified task owner,
	// without impersonating the lead's interactive run.
	TaskRun string `json:"-"`
	// TaskUnowned lets handlers skip a second scan only after the gate
	// checked both identity and permissions and found no task or claim.
	TaskUnowned bool `json:"-"`
	// Session and Agent are derived by the gate from the socket peer, never JSON.
	Session string `json:"-"`
	Agent   bool   `json:"-"`
	// Peer is the kernel-authenticated caller PID, never client JSON.
	Peer int `json:"-"`
}

// Gate decides who a request comes from before its handler runs. peer is the
// pid of the connecting process as the kernel recorded it; with a Gate set,
// the server refuses every request whose connecting process is unknown, has
// exited or is no longer the same process (BG492-01), so peer is that live
// process.
// It may clear the caller fields it cannot confirm and refuses a request by
// returning an error.
type Gate func(peer int, req *Request) error

// Response carries either Result or Error; Code is the exit status the CLI
// should use for an error.
type Response struct {
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   string          `json:"error,omitempty"`
	Code    int             `json:"code,omitempty"`
	Details json.RawMessage `json:"details,omitempty"`
	Chunk   *Chunk          `json:"chunk,omitempty"`
}

// Error is an error with the CLI exit status to report it with.
type Error struct {
	Msg  string
	Code int
	// Details is an optional machine-readable companion to Msg. It crosses the
	// control socket unchanged; consumers that do not know it still show Msg.
	Details json.RawMessage
	// Blocked means retrying cannot help until the user acts (authorization,
	// device missing/unauthorized, capability off). Long-lived consumers such
	// as the phone pane use it instead of matching message text.
	Blocked bool
	// Err is the wrapped cause, when the producer has one. It keeps
	// errors.Is/As (a handshake i/o timeout, a DeviceOutputError) reachable
	// through the localized message.
	Err error
}

func (e *Error) Error() string { return e.Msg }

func (e *Error) Unwrap() error { return e.Err }

// Exit codes shared by the agent CLIs.
const (
	CodeFailed       = 1 // the operation failed
	CodeUsage        = 2 // bad arguments
	CodeDisconnected = 3 // the Mac app (or the page it needs) is not connected
	// CodeWaitTimeout is `task wait` / `task events --wait` giving up while the
	// worker continues (the GNU timeout convention). It is only a process exit
	// status of those two commands: it never crosses the control socket, and no
	// Mac/HTTP consumer maps numeric codes (they use the string codes of
	// internal/mac/PROTOCOL.md; internal/browser only tests for CodeUsage).
	// Usage errors stay CodeUsage so a mistyped id is never read as a timeout.
	CodeWaitTimeout = 124
)

// Disconnected is the error for operations that need the Mac app.
func Disconnected(what string) error {
	return &Error{Msg: "Argo 客户端未连接，" + what + "不可用", Code: CodeDisconnected}
}

// Handler serves one method. The returned value is encoded as the result.
type Handler func(ctx context.Context, req Request) (any, error)

// SocketPath is the private, length-bounded control socket. The short alias
// keeps long Application Support state roots usable on Darwin.
func SocketPath() (string, error) {
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return paths.EnsureSocketPath(filepath.Join(dir, "control.sock"))
}

// MaxLine bounds one request or response line.
const MaxLine = 16 << 20

var scannerBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 4<<10)
		return &b
	},
}

type incomingMessage struct {
	Request
	StreamAck int64 `json:"streamAck"`
}

type parsedRequest struct {
	req Request
	err error
}

type okWireResponse struct {
	ID     int64 `json:"id"`
	Result any   `json:"result"`
}

type chunkWireResponse struct {
	ID    int64  `json:"id"`
	Chunk *Chunk `json:"chunk"`
}

type wireRequestWithParams struct {
	ID       int64  `json:"id"`
	Method   string `json:"method"`
	Params   any    `json:"params"`
	Run      string `json:"run,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Task     string `json:"task,omitempty"`
}

type wireRequestNoParams struct {
	ID       int64  `json:"id"`
	Method   string `json:"method"`
	Run      string `json:"run,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	Task     string `json:"task,omitempty"`
}

type writeTracker struct {
	w       io.Writer
	written bool
	err     error
}

func (t *writeTracker) reset() {
	t.written = false
	t.err = nil
}

func (t *writeTracker) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if n > 0 {
		t.written = true
	}
	if err != nil {
		t.err = err
	}
	return n, err
}

type Server struct {
	mu       sync.RWMutex
	handlers map[string]Handler
	prefixes []prefixHandler
	gate     Gate
	ln       net.Listener
	conns    sync.WaitGroup
	ctx      context.Context
	cancel   context.CancelFunc
}

type prefixHandler struct {
	prefix string
	h      Handler
}

func NewServer() *Server {
	ctx, cancel := context.WithCancel(context.Background())
	return &Server{handlers: map[string]Handler{}, ctx: ctx, cancel: cancel}
}

// Handle registers a method; registering the same method twice panics.
func (s *Server) Handle(method string, h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.handlers[method]; dup {
		panic("control: duplicate method " + method)
	}
	s.handlers[method] = h
}

// HandlePrefix registers a fallback handler for methods starting with prefix
// (used by extmgr for extension-contributed control namespaces).
func (s *Server) HandlePrefix(prefix string, h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prefixes = append(s.prefixes, prefixHandler{prefix: prefix, h: h})
}

// SetGate installs the check every request passes before its handler.
func (s *Server) SetGate(g Gate) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gate = g
}

// Listen binds the socket at path (its directory is created 0700, the socket
// is 0600) and serves in the background until Close.
func (s *Server) Listen(path string) error {
	if err := paths.PrivateSocketDir(filepath.Dir(path)); err != nil {
		return err
	}
	// A stale socket from a previous serve is replaced; a live one means
	// another serve is running, which the caller's pid lock already rules out.
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		return err
	}
	s.serveListener(ln)
	return nil
}

func (s *Server) serveListener(ln net.Listener) {
	s.ln = ln
	s.conns.Add(1)
	go func() {
		defer s.conns.Done()
		s.accept()
	}()
}

func (s *Server) accept() {
	uid := os.Getuid()
	for {
		c, err := acceptloop.Next(s.ln, "control")
		if err != nil {
			return
		}
		if s.ctx.Err() != nil {
			c.Close()
			return
		}
		conn, ok := c.(*net.UnixConn)
		if !ok {
			c.Close()
			continue
		}
		if err := checkPeer(conn, uid); err != nil {
			conn.Close()
			continue
		}
		p := peercred.PeerProcess(conn)
		if s.ctx.Err() != nil {
			conn.Close()
			return
		}
		s.conns.Add(1)
		go func() {
			defer s.conns.Done()
			s.serve(conn, p)
		}()
	}
}

// checkPeerProcess refuses calls on an inherited connection after its
// connecting process exited (BG492-01).
func checkPeerProcess(p peercred.Process) error {
	if p.Alive() {
		return nil
	}
	return &Error{Msg: fmt.Sprintf("发起连接的进程已退出或无法核实（pid %d），请求被拒绝：请在发起连接的进程里发请求", p.PID), Code: CodeFailed}
}

func (s *Server) serve(conn net.Conn, peer peercred.Process) {
	defer conn.Close()
	ctx, cancel := context.WithCancel(s.ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	// Read independently of the handler so closing the CLI cancels in-flight
	// work immediately. A bounded queue preserves ordered calls on one socket.
	requests := make(chan parsedRequest)
	acknowledgements := make(chan int64, 1)
	var emitMu sync.Mutex
	var sequence int64
	go func() {
		defer cancel()
		defer close(requests)
		bufPtr := scannerBufPool.Get().(*[]byte)
		defer scannerBufPool.Put(bufPtr)
		sc := bufio.NewScanner(conn)
		sc.Buffer(*bufPtr, MaxLine)
		for sc.Scan() {
			var msg incomingMessage
			err := json.Unmarshal(sc.Bytes(), &msg)
			if err == nil && msg.StreamAck != 0 {
				select {
				case acknowledgements <- msg.StreamAck:
				default:
					cancel()
					return
				}
				continue
			}
			select {
			case requests <- parsedRequest{req: msg.Request, err: err}:
			case <-ctx.Done():
				return
			}
		}
	}()
	wt := writeTracker{w: conn}
	enc := json.NewEncoder(&wt)
	var ackTimer *time.Timer
	var chunkResp chunkWireResponse
	defer func() {
		emitMu.Lock()
		if ackTimer != nil {
			ackTimer.Stop()
		}
		emitMu.Unlock()
	}()
	for pr := range requests {
		if pr.err != nil {
			emitMu.Lock()
			conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
			wt.reset()
			err := enc.Encode(Response{Error: "请求不是合法的 JSON", Code: CodeUsage})
			conn.SetWriteDeadline(time.Time{})
			emitMu.Unlock()
			if err != nil {
				return
			}
			continue
		}
		req := pr.req
		reqID := req.ID
		emit := emitFunc(func(writeCtx context.Context, chunk Chunk) error {
			emitMu.Lock()
			defer emitMu.Unlock()
			if err := writeCtx.Err(); err != nil {
				return err
			}
			sequence++
			chunk.Seq = sequence
			deadline := time.Now().Add(30 * time.Second)
			if d, ok := writeCtx.Deadline(); ok && d.Before(deadline) {
				deadline = d
			}
			conn.SetWriteDeadline(deadline)
			var stopWrite func() bool
			var interrupted chan struct{}
			if writeCtx.Done() != nil && writeCtx.Done() != ctx.Done() {
				interrupted = make(chan struct{})
				stopWrite = context.AfterFunc(writeCtx, func() {
					conn.SetWriteDeadline(time.Now())
					close(interrupted)
				})
			}
			chunkResp.ID = reqID
			chunkResp.Chunk = &chunk
			wt.reset()
			err := enc.Encode(&chunkResp)
			if stopWrite != nil && !stopWrite() {
				// A late deadline from this chunk must not break the final reply.
				<-interrupted
			}
			conn.SetWriteDeadline(time.Time{})
			if err != nil {
				// json.Encoder keeps the first write error. Only a clean
				// frame boundary permits the host's final error to follow.
				if !wt.written {
					enc = json.NewEncoder(&wt)
				}
				return err
			}
			if ackTimer == nil {
				ackTimer = time.NewTimer(30 * time.Second)
			} else {
				ackTimer.Reset(30 * time.Second)
			}
			defer ackTimer.Stop()
			select {
			case seq := <-acknowledgements:
				if seq != chunk.Seq {
					return fmt.Errorf("流式输出确认序号无效")
				}
				return nil
			case <-writeCtx.Done():
				return writeCtx.Err()
			case <-ackTimer.C:
				return fmt.Errorf("流式输出接收端 30 秒未确认，已取消")
			}
		})
		result, errResp, ok := s.dispatch(context.WithValue(ctx, emitKey{}, emit), peer, req)
		emitMu.Lock()
		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		wt.reset()
		var encodeErr error
		if ok {
			encodeErr = enc.Encode(okWireResponse{ID: reqID, Result: result})
			if encodeErr != nil && !wt.written && wt.err == nil {
				wt.reset()
				encodeErr = enc.Encode(Response{ID: reqID, Error: "结果无法编码：" + encodeErr.Error(), Code: CodeFailed})
			}
		} else {
			encodeErr = enc.Encode(errResp)
		}
		conn.SetWriteDeadline(time.Time{})
		emitMu.Unlock()
		if encodeErr != nil {
			return
		}
	}
}

func (s *Server) dispatch(ctx context.Context, peer peercred.Process, req Request) (any, Response, bool) {
	resp := Response{ID: req.ID}
	s.mu.RLock()
	h, gate := s.handlers[req.Method], s.gate
	if h == nil {
		for _, p := range s.prefixes {
			if strings.HasPrefix(req.Method, p.prefix) {
				h = p.h
				break
			}
		}
	}
	s.mu.RUnlock()
	if h == nil {
		resp.Error, resp.Code = fmt.Sprintf("未知方法 %q（Argo 版本可能不匹配）", req.Method), CodeUsage
		return nil, resp, false
	}
	var err error
	if gate != nil {
		// The identity the gate judges must still be the caller's, before
		// and after it reads that process's tree and cgroup.
		if err = checkPeerProcess(peer); err == nil {
			err = gate(peer.PID, &req)
		}
		if err == nil {
			err = checkPeerProcess(peer)
		}
	}
	if err == nil {
		err = ctx.Err() // the caller may have disconnected during the gate
	}
	var v any
	if err == nil {
		req.Peer = peer.PID
		v, err = h(withCaller(ctx, req), req)
	}
	if err != nil {
		var ce *Error
		if errors.As(err, &ce) {
			resp.Error, resp.Code, resp.Details = ce.Msg, ce.Code, ce.Details
		} else {
			resp.Error, resp.Code = err.Error(), CodeFailed
		}
		return nil, resp, false
	}
	return v, Response{}, true
}

func (s *Server) call(ctx context.Context, peer peercred.Process, req Request) Response {
	v, errResp, ok := s.dispatch(ctx, peer, req)
	if !ok {
		return errResp
	}
	resp := Response{ID: req.ID}
	b, err := json.Marshal(v)
	if err != nil {
		resp.Error, resp.Code = "结果无法编码："+err.Error(), CodeFailed
		return resp
	}
	resp.Result = b
	return resp
}

// Close stops accepting, cancels running handlers and waits for them.
func (s *Server) Close() error {
	s.cancel()
	var err error
	if s.ln != nil {
		err = s.ln.Close()
	}
	s.conns.Wait()
	return err
}

// checkPeer requires the other end to be a process of the same user. The
// platform implementation is shared by every local control surface.
func checkPeer(conn *net.UnixConn, uid int) error {
	if err := peercred.Check(conn, uid); err != nil {
		return fmt.Errorf("control: %w", err)
	}
	return nil
}

func dialError(err error) error {
	msg := "连接 Argo 控制服务失败"
	switch {
	case errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		msg = "无法连接 Argo 控制服务（权限或沙箱限制）"
	case errors.Is(err, syscall.ENOENT):
		msg = "当前 Argo 控制 socket 不存在；运行 argo-cli doctor 查看连接诊断，并核对调用方与 Argo 是否使用相同的 HOME/XDG_STATE_HOME"
	case errors.Is(err, syscall.ECONNREFUSED):
		msg = "当前 Argo 控制 socket 拒绝连接；运行 argo-cli doctor 查看连接诊断，并核对调用方与 Argo 是否使用相同的 HOME/XDG_STATE_HOME"
	}
	return &Error{Msg: msg + "：" + err.Error(), Code: CodeFailed, Err: err}
}

// Call sends one request to the running serve and decodes its result into
// out (which may be nil). Connection failures are reported as an *Error with
// CodeFailed and retain their original cause.
func Call(ctx context.Context, method string, params, out any) error {
	return CallStream(ctx, method, params, out, nil)
}

// CallAt sends one request to the control socket at socketPath without
// resolving paths.StateDir or creating directories/socket aliases.
func CallAt(ctx context.Context, socketPath, method string, params, out any) error {
	return callStreamAt(ctx, socketPath, method, params, out, nil, true)
}

// CallWithoutClaims sends one request without attaching ambient LOOM_RUN_ID,
// LOOM_TERMINAL_ID, or LOOM_TASK_ID environment variables. Daemon-internal
// callers authorized solely by kernel peer identity (such as supervise.Report)
// use this so inherited outer Argo environment variables do not attach
// unrelated caller claims.
func CallWithoutClaims(ctx context.Context, method string, params, out any) error {
	return callStreamContext(ctx, method, params, out, nil, false)
}

// CallStream acknowledges each chunk only after the consumer returns successfully.
// Consumers that wait on I/O should use CallStreamContext to observe cancellation.
func CallStream(ctx context.Context, method string, params, out any, chunk func(Chunk) error) error {
	if chunk == nil {
		return CallStreamContext(ctx, method, params, out, nil)
	}
	return CallStreamContext(ctx, method, params, out, func(_ context.Context, c Chunk) error { return chunk(c) })
}

// CallStreamContext passes the consumer a context canceled when the call ends,
// including when the server stops waiting for an ACK. A blocking consumer must
// honor that context. The call waits for it to finish before returning.
func CallStreamContext(ctx context.Context, method string, params, out any, chunk func(context.Context, Chunk) error) error {
	return callStreamContext(ctx, method, params, out, chunk, true)
}

func callStreamAt(ctx context.Context, socketPath, method string, params, out any, chunk func(context.Context, Chunk) error, includeClaims bool) error {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return dialError(err)
	}
	return callStreamWithClaims(ctx, conn, method, params, out, chunk, includeClaims)
}

func callStreamContext(ctx context.Context, method string, params, out any, chunk func(context.Context, Chunk) error, includeClaims bool) error {
	path, err := SocketPath()
	if err != nil {
		return err
	}
	return callStreamAt(ctx, path, method, params, out, chunk, includeClaims)
}

func callStream(ctx context.Context, conn net.Conn, method string, params, out any, chunk func(context.Context, Chunk) error) error {
	return callStreamWithClaims(ctx, conn, method, params, out, chunk, true)
}

func callStreamWithClaims(ctx context.Context, conn net.Conn, method string, params, out any, chunk func(context.Context, Chunk) error, includeClaims bool) error {
	// The server waits for each ACK, but can still send a final error while
	// output is blocked. Keep reading and let one consumer own all ACKs.
	var chunks chan Chunk
	if chunk != nil {
		var cancel context.CancelCauseFunc
		ctx, cancel = context.WithCancelCause(ctx)
		chunks = make(chan Chunk)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := consumeChunks(ctx, conn, chunks, chunk); err != nil {
				cancel(err)
			}
		}()
		defer func() {
			cancel(nil)
			close(chunks)
			<-done
		}()
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	defer conn.Close() // interrupt a pending ACK before joining the consumer
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	} else {
		conn.SetDeadline(time.Now().Add(10 * time.Minute))
	}
	var run, terminal, task string
	if includeClaims {
		run = os.Getenv("LOOM_RUN_ID")
		terminal = os.Getenv("LOOM_TERMINAL_ID")
		task = os.Getenv("LOOM_TASK_ID")
	}
	var err error
	if params != nil {
		err = json.NewEncoder(conn).Encode(wireRequestWithParams{
			ID:       1,
			Method:   method,
			Params:   params,
			Run:      run,
			Terminal: terminal,
			Task:     task,
		})
	} else {
		err = json.NewEncoder(conn).Encode(wireRequestNoParams{
			ID:       1,
			Method:   method,
			Run:      run,
			Terminal: terminal,
			Task:     task,
		})
	}
	if err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	}
	bufPtr := scannerBufPool.Get().(*[]byte)
	defer scannerBufPool.Put(bufPtr)
	sc := bufio.NewScanner(conn)
	sc.Buffer(*bufPtr, MaxLine)
	var resp Response
	for {
		if !sc.Scan() {
			if err := context.Cause(ctx); err != nil {
				return err
			}
			if err := sc.Err(); err != nil {
				return err
			}
			return &Error{Msg: "Argo 关闭了连接", Code: CodeDisconnected}
		}
		resp = Response{}
		if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
			return err
		}
		if resp.Chunk == nil {
			break
		}
		if chunks == nil {
			return fmt.Errorf("该命令需要流式输出接收端")
		}
		if len(resp.Chunk.Data) > 16<<10 || (resp.Chunk.Stream != "stdout" && resp.Chunk.Stream != "stderr") {
			return fmt.Errorf("Argo 返回的工具输出块无效")
		}
		select {
		case chunks <- *resp.Chunk:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	if resp.Error != "" {
		code := resp.Code
		if code == 0 {
			code = CodeFailed
		}
		return &Error{Msg: resp.Error, Code: code, Details: resp.Details}
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

func consumeChunks(ctx context.Context, conn net.Conn, chunks <-chan Chunk, consume func(context.Context, Chunk) error) error {
	ackBuf := make([]byte, 0, 40)
	for c := range chunks {
		if err := consume(ctx, c); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		ackBuf = append(ackBuf[:0], `{"streamAck":`...)
		ackBuf = strconv.AppendInt(ackBuf, c.Seq, 10)
		ackBuf = append(ackBuf, '}', '\n')
		if _, err := conn.Write(ackBuf); err != nil {
			return err
		}
	}
	return nil
}

// ExitCode is the process exit status for an error returned by Call.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var ce *Error
	if errors.As(err, &ce) && ce.Code != 0 {
		return ce.Code
	}
	return CodeFailed
}
