package ptyd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"

	"loom/internal/peercred"
	"loom/internal/procid"
)

const ViewerWaitTimeout = 90 * time.Second

// ViewerStartBoundary is written by the protected wrapper immediately before
// cmd.Start. Its byte position, unlike receipt time or the later started RPC,
// separates wrapper notices from native output, even across replay/frame splits.
// OSC 777's unknown subcommand is invisible to the terminal. Encoding the launch
// keeps the marker a single control sequence even for an unusual launch string.
func ViewerStartBoundary(launch string) string {
	return "\x1b]777;argo-cli-start;" + base64.RawURLEncoding.EncodeToString([]byte(launch)) + "\x1b\\"
}

var ErrViewerUnsupported = errors.New("终端服务不支持等待页面就绪，未启动 Codex；升级配套 Argo，并在现有终端安全结束后重启 ptyd 才能生效")

// ViewerReady belongs to exactly one snapshot on one live flow stream.
// It contains no terminal colors and is never persisted or reused.
type ViewerReady struct {
	Run        string `json:"run"`
	Launch     string `json:"launch"`
	Connection string `json:"connection"`
}

type viewerLaunch struct {
	run, launch, start string
	boundaryBytes      []byte
	released           bool
	cancelled          bool
	waiting            bool
	boundaryTail       []byte
	nativeOffset       *int64
}

// Remember the byte boundary independently of replay retention. A slow or late
// reader may first attach after the original marker has left the ring.
func (t *terminal) viewerOutputLocked(chunk []byte) {
	v := t.viewer
	if v == nil || !v.released || v.cancelled || v.nativeOffset != nil || len(chunk) == 0 {
		return
	}
	boundary := v.boundaryBytes
	if len(boundary) == 0 {
		boundary = []byte(ViewerStartBoundary(v.launch))
		v.boundaryBytes = boundary
	}
	if len(v.boundaryTail) > 0 {
		// Check only across the seam: up to len(boundary)-1 bytes from tail plus
		// up to len(boundary)-1 bytes of chunk.
		need := min(len(chunk), len(boundary)-1)
		var seamBuf [256]byte
		var seam []byte
		if len(v.boundaryTail)+need <= len(seamBuf) {
			seam = seamBuf[:0]
		} else {
			seam = make([]byte, 0, len(v.boundaryTail)+need)
		}
		seam = append(seam, v.boundaryTail...)
		seam = append(seam, chunk[:need]...)
		if i := bytes.Index(seam, boundary); i >= 0 {
			endInChunk := i + len(boundary) - len(v.boundaryTail)
			off := t.replay.End() - int64(len(chunk)-endInChunk)
			v.nativeOffset, v.boundaryTail = &off, nil
			return
		}
	}
	if i := bytes.Index(chunk, boundary); i >= 0 {
		off := t.replay.End() - int64(len(chunk)-i-len(boundary))
		v.nativeOffset, v.boundaryTail = &off, nil
		return
	}
	keep := len(boundary) - 1
	if keep <= 0 {
		return
	}
	if len(chunk) >= keep {
		v.boundaryTail = append(v.boundaryTail[:0], chunk[len(chunk)-keep:]...)
		return
	}
	total := len(v.boundaryTail) + len(chunk)
	if total > keep {
		drop := total - keep
		copy(v.boundaryTail, v.boundaryTail[drop:])
		v.boundaryTail = v.boundaryTail[:len(v.boundaryTail)-drop]
	}
	v.boundaryTail = append(v.boundaryTail, chunk...)
}

func (t *terminal) viewerReplayPrefixLocked(off int64, prefix []byte) []byte {
	if v := t.viewer; v != nil && v.nativeOffset != nil && off >= *v.nativeOffset {
		// Prefix modes precede the marker so they cannot count as native output.
		return append(prefix, ViewerStartBoundary(v.launch)...)
	}
	return prefix
}

func (t *terminal) cancelViewer() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.viewer != nil {
		t.viewer.cancelled = true
		t.cond.Broadcast()
	}
}

func viewerSpec(spec CreateSpec) (*viewerLaunch, error) {
	if !spec.AwaitViewer {
		return nil, nil
	}
	var a struct{ Run, Launch, Engine string }
	if json.Unmarshal(spec.Agent, &a) != nil || a.Run == "" || a.Launch == "" || a.Engine != "codex" || len(spec.Command) < 6 || spec.Command[1] != "_agent" || spec.Command[2] != a.Run || spec.Command[3] != "--await-viewer" || spec.Command[4] != "--" {
		return nil, errors.New("等待页面就绪仅适用于有完整身份的新 managed Codex 启动")
	}
	return &viewerLaunch{run: a.Run, launch: a.Launch, boundaryBytes: []byte(ViewerStartBoundary(a.Launch))}, nil
}

func (t *terminal) viewerSnapshotLocked(c *client, ev *Event) {
	c.viewer, c.viewerReady = "", false
	if t.viewer != nil && t.viewer.waiting && !t.viewer.released && !t.viewer.cancelled && c.flow && t.meta.Alive {
		c.viewer = newTerminalID()
		ev.Viewer = &ViewerReady{Run: t.viewer.run, Launch: t.viewer.launch, Connection: c.viewer}
	}
}

func (t *terminal) readyViewer(c *client, proof *ViewerReady) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if proof == nil || t.viewer == nil || !t.viewer.waiting || t.viewer.released || t.viewer.cancelled || t.closedClients || !t.meta.Alive || c.gone || !c.flow || c.viewer == "" || proof.Connection != c.viewer || proof.Run != t.viewer.run || proof.Launch != t.viewer.launch {
		return
	}
	if _, attached := t.clients[c]; !attached {
		return
	}
	c.viewerReady = true
	t.cond.Broadcast()
}

func (t *terminal) viewerWrapperLocked(req Request, peer peercred.Process) bool {
	var current struct{ Run, Launch string }
	return json.Unmarshal(t.meta.Agent, &current) == nil && t.viewer != nil && !t.viewer.cancelled && current.Run == req.Run && current.Launch == req.Launch && req.Run == t.viewer.run && req.Launch == t.viewer.launch && t.meta.Alive && !t.closedClients && t.meta.PID == peer.PID && peer.Start != "" && peer.Start == t.viewer.start && procid.Start(peer.PID) == peer.Start
}

// Only this terminal's own wrapper may wait or acknowledge cmd.Start.
// Closing the RPC, the terminal, or its deadline never releases a launch.
func (s *Server) awaitViewer(conn net.Conn, req Request, peer peercred.Process) Response {
	t, err := s.lookup(req.ID)
	if err != nil {
		return errResponse(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { var b [1]byte; conn.Read(b[:]); cancel() }()
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.viewerWrapperLocked(req, peer) || t.viewer.released || t.viewer.waiting {
		return errResponse(errTerminalIdentityChanged)
	}
	// A page may have attached while the wrapper was preparing its native
	// environment. Never cache readiness from before this actual wait.
	t.viewer.waiting = true
	defer func() { t.viewer.waiting = false }()
	for c := range t.clients {
		var ev Event
		t.viewerSnapshotLocked(c, &ev)
		if ev.Viewer != nil {
			ev.Type = "viewer-request"
			c.queueLocked(t.replay.End(), ev)
			c.signalLocked()
		}
	}
	t.cond.Broadcast()
	stop := context.AfterFunc(ctx, func() { t.mu.Lock(); t.cond.Broadcast(); t.mu.Unlock() })
	defer stop()
	timer := time.AfterFunc(time.Until(t.meta.ViewerDeadline), func() { t.mu.Lock(); t.cond.Broadcast(); t.mu.Unlock() })
	defer timer.Stop()
	for {
		if !t.viewerWrapperLocked(req, peer) || t.viewer.released {
			return errResponse(errTerminalIdentityChanged)
		}
		if ctx.Err() != nil {
			return errResponse(ctx.Err())
		}
		if !time.Now().Before(t.meta.ViewerDeadline) {
			return errResponse(errors.New("等待终端页面就绪超时，Codex 未启动；请重新新建会话"))
		}
		for c := range t.clients {
			if !c.gone && c.viewerReady && c.flow {
				t.viewer.released = true
				return Response{OK: true}
			}
		}
		t.cond.Wait()
	}
}

func (s *Server) viewerStarted(req Request, peer peercred.Process) Response {
	t, err := s.lookup(req.ID)
	if err != nil {
		return errResponse(err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.viewerWrapperLocked(req, peer) || !t.viewer.released {
		return errResponse(errTerminalIdentityChanged)
	}
	if req.At.IsZero() || req.At.Before(t.meta.Created) || req.At.After(time.Now()) {
		return errResponse(errors.New("invalid CLI start time"))
	}
	if t.meta.CLIStartedAt.IsZero() {
		t.meta.CLIStartedAt = req.At
		t.meta.AwaitingViewer = false
		t.queueLocked(Event{Type: "viewer-started", At: t.meta.CLIStartedAt})
	}
	return Response{OK: true}
}

// RequireViewer is a read-only preflight. It never replaces an old daemon
// or interrupts a terminal, including before a caller writes a new run.
func (c *Client) RequireViewer() error {
	conn, hello, err := c.dialDaemon()
	if err != nil {
		return err
	}
	conn.Close()
	if !hello.AwaitViewer {
		return ErrViewerUnsupported
	}
	return nil
}

func (c *Client) WaitViewer(ctx context.Context, id, run, launch string) error {
	conn, hello, err := c.dialDaemonContext(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if !hello.AwaitViewer {
		return ErrViewerUnsupported
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		conn.SetDeadline(deadline)
	}
	if err := WriteJSON(conn, Request{Op: "await-viewer", ID: id, Run: run, Launch: launch}); err != nil {
		return err
	}
	var resp Response
	if err := readJSON(conn, &resp); err != nil {
		return fmt.Errorf("等待终端页面就绪失败，Codex 未启动：%w", err)
	}
	if !resp.OK {
		return errors.New(resp.Error)
	}
	return ctx.Err()
}

func (c *Client) ViewerStarted(id, run, launch string, at time.Time) error {
	_, err := c.call(Request{Op: "viewer-started", ID: id, Run: run, Launch: launch, At: at})
	return err
}

func (s *Stream) ViewerReady(proof *ViewerReady) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	return WriteJSON(s.conn, Event{Type: "viewer-ready", Viewer: proof})
}
