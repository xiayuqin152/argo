package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"loom/internal/apiproto"
	"loom/internal/control"
)

// The control stream: after {"ok":true} both sides exchange JSON lines.
//
//	gateway → Mac  {"type":"hello","proto":1,"api":N,"version","commit","build","ptyd","arch","heartbeat":15,"capabilities":[…]}
//	               {"type":"ping","t":<unix ms>}           every heartbeat
//	               {"type":"pong","t":…}                    answer to a Mac ping
//	               {"type":"open","stream":"<id>","channel":"<name>"}
//	Mac → gateway  {"type":"hello","version","capabilities":[…],"lastDisconnect":{…}}
//	               {"type":"ping","t":…} / {"type":"pong","t":…}
//	               {"type":"open-failed","stream":"<id>","error":"…"}
//
// A side that hears nothing for three heartbeats treats the stream as dead.
// Unknown types are ignored so either side can add messages.

// ClientInfo is what the connected Mac announced on its control stream.
type ClientInfo struct {
	Device       string    `json:"device"`
	Name         string    `json:"name"`
	Version      string    `json:"version"`
	Capabilities []string  `json:"capabilities"`
	Since        time.Time `json:"since"`
}

const maxControlLine = 1 << 20

type session struct {
	g         *Gateway
	s         *stream
	dev       Device
	wmu       *semaphore.Weighted
	done      chan struct{}
	ctx       context.Context // cancelled when this control stream ends
	info      ClientInfo      // guarded by g.mu
	retired   time.Time       // when a newer control stream replaced this one; zero if not yet (g.mu)
	closeOnce sync.Once
}

// Record the first terminal cause, before closing the connection wakes other
// readers/writers. Log transport errors only, never a control frame or token.
func (ss *session) closeControl(reason string, err error) {
	ss.closeOnce.Do(func() {
		g := ss.g
		g.mu.Lock()
		serverClosed := ss.s.serverClosed
		since, retired := ss.info.Since, ss.retired
		// Stop routing new opens before logging or transport cleanup can block.
		if i := slices.Index(g.controls, ss); i >= 0 {
			g.controls = slices.Delete(g.controls, i, i+1)
		}
		g.mu.Unlock()
		if g.ctx.Err() != nil || serverClosed {
			reason, err = "server_close", nil
		}
		detail := ""
		if err != nil {
			detail = " error=" + strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\n", " "), "\r", " ")
		}
		g.o.Logf("gateway: device %s control closed reason=%s%s", ss.dev.ID, reason, detail)
		ss.s.Conn.Close()
		g.drops.closed(ss.dev.ID, reason, since, retired, g.o.Now())
	})
}

type controlMsg struct {
	Type         string   `json:"type"`
	T            int64    `json:"t,omitempty"`
	Stream       string   `json:"stream,omitempty"`
	Error        string   `json:"error,omitempty"`
	Version      string   `json:"version,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	// LastDisconnect (Mac hello, UD-08): the Mac's record of its last drop.
	// Decoded on its own: a malformed record must not cost the hello.
	LastDisconnect json.RawMessage `json:"lastDisconnect,omitempty"`
}

func (ss *session) send(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	// The caller can leave the queue. Once writing, only the shared
	// transport deadline may interrupt a control frame.
	if err := ss.wmu.Acquire(ctx, 1); err != nil {
		return err
	}
	defer ss.wmu.Release(1)
	ss.s.SetWriteDeadline(time.Now().Add(ss.g.o.Heartbeat * 3))
	_, err = ss.s.Conn.Write(append(b, '\n'))
	if err != nil {
		ss.closeControl("write_error", err)
	}
	return err
}

// BaseCapabilities are the ops every gateway of this protocol serves.
var BaseCapabilities = []string{"http", "http-warm", "token", "connect", "control", "attach"}

func (g *Gateway) handleControl(s *stream, dev Device) {
	ctx, cancel := context.WithCancel(g.ctx)
	defer cancel()
	ss := &session{g: g, s: s, dev: dev, wmu: semaphore.NewWeighted(1), done: make(chan struct{}), ctx: ctx,
		info: ClientInfo{Device: dev.ID, Name: dev.Name, Since: g.o.Now()}}
	defer s.Close()
	caps := append(append([]string{}, BaseCapabilities...), g.o.Capabilities...)
	helloLine, err := json.Marshal(map[string]any{"type": "hello", "proto": Protocol, "api": apiproto.Version, "version": g.o.Version, "commit": g.o.Commit,
		"build": g.o.Build, "ptyd": g.o.PTYD, "arch": runtime.GOARCH, "heartbeat": int(g.o.Heartbeat / time.Second), "capabilities": caps})
	if err != nil {
		ss.closeControl("write_error", err)
		return
	}
	helloLine = append(helloLine, '\n')
	// Hold ss.wmu across registration and the initial {"ok":true} + hello
	// frames (matching ss.send()'s lock order: ss.wmu -> g.mu). A client may
	// open a reverse channel as soon as it reads {"ok":true}, so OpenReverse
	// must see this control session immediately while its open frame is
	// strictly serialized after both handshake frames on the wire.
	_ = ss.wmu.Acquire(context.Background(), 1)
	g.mu.Lock()
	g.controls = append(g.controls, ss)
	g.mu.Unlock()
	g.o.Logf("gateway: device %s control connected", dev.ID)
	defer ss.closeControl("server_close", nil)
	defer close(ss.done)
	writeHandshake := func() error {
		defer ss.wmu.Release(1)
		if g.o.beforeControlAck != nil {
			g.o.beforeControlAck()
		}
		s.SetWriteDeadline(time.Now().Add(g.o.Heartbeat * 3))
		defer s.SetWriteDeadline(time.Time{})
		if _, err := s.Conn.Write(okReplyLine); err != nil {
			ss.closeControl("write_error", err)
			return err
		}
		if _, err := s.Conn.Write(helloLine); err != nil {
			ss.closeControl("write_error", err)
			return err
		}
		// Retire earlier registrations for this device before a queued open
		// can fail and remove this session. Handshakes may finish out of order.
		// Pending opens and attached streams keep their original lifetime.
		g.mu.Lock()
		for i := slices.Index(g.controls, ss) - 1; i >= 0; i-- {
			if g.controls[i].dev.ID == dev.ID {
				g.controls[i].retired = g.o.Now()
				g.controls = slices.Delete(g.controls, i, i+1)
			}
		}
		g.mu.Unlock()
		return nil
	}
	if err := writeHandshake(); err != nil {
		return
	}
	if err := g.devices.Touch(dev.ID, remoteIP(s.Conn), g.o.Now()); err != nil {
		g.o.Logf("gateway: recording last seen of %s: %v", dev.ID, err)
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		t := time.NewTicker(g.o.Heartbeat)
		defer t.Stop()
		for {
			select {
			case <-ss.done:
				return
			case <-t.C:
				if err := ss.send(ctx, controlMsg{Type: "ping", T: g.o.Now().UnixMilli()}); err != nil {
					return
				}
			}
		}
	}()
	sc := bufio.NewScanner(s)
	sc.Buffer(make([]byte, 4096), maxControlLine)
	for {
		s.SetReadDeadline(time.Now().Add(g.o.Heartbeat * 3))
		if !sc.Scan() {
			reason := "client_close"
			if err := sc.Err(); err != nil {
				reason = "read_error"
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() {
					reason = "heartbeat_timeout"
				}
				ss.closeControl(reason, err)
			} else {
				ss.closeControl(reason, nil)
			}
			return
		}
		var m controlMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch m.Type {
		case "hello":
			g.mu.Lock()
			ss.info.Version, ss.info.Capabilities = m.Version, m.Capabilities
			g.mu.Unlock()
			var drop macDisconnect
			if len(m.LastDisconnect) > 0 && json.Unmarshal(m.LastDisconnect, &drop) == nil {
				g.drops.add(ss.dev, &drop, g.o.Now(), 3*g.o.Heartbeat)
			}
		case "ping":
			if err := ss.send(ctx, controlMsg{Type: "pong", T: m.T}); err != nil {
				return
			}
		case "open-failed":
			g.mu.Lock()
			p := g.pending[m.Stream]
			if p != nil && p.session == ss {
				delete(g.pending, m.Stream)
			} else {
				p = nil
			}
			g.mu.Unlock()
			if p != nil {
				msg := m.Error
				if msg == "" {
					msg = "Mac 端无法打开通道"
				}
				p.fail <- errors.New(msg)
			}
		}
	}
}

// Connected reports the Mac on the most recent control stream.
func (g *Gateway) Connected() (ClientInfo, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.controls) == 0 {
		return ClientInfo{}, false
	}
	info := g.controls[len(g.controls)-1].info
	info.Capabilities = append([]string(nil), info.Capabilities...)
	return info, true
}

type pendingStream struct {
	session *session
	ch      chan *stream
	fail    chan error

	mu        sync.Mutex
	abandoned bool // the opener gave up; a late attach must close its stream
}

// abandon marks the opener gone and closes an attach that already arrived.
func (p *pendingStream) abandon() {
	p.mu.Lock()
	p.abandoned = true
	select {
	case s := <-p.ch:
		s.Close()
	default:
	}
	p.mu.Unlock()
}

// deliver hands an attached stream to the opener, or closes it when the
// opener has already given up (handleAttach claims the pending entry before
// the opener's cleanup can run, so the two can interleave).
func (p *pendingStream) deliver(s *stream) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.abandoned {
		s.Close()
		return
	}
	p.ch <- s
}

// OpenReverse asks the Mac on the most recent control stream to open an
// attach stream for channel and returns it once attached: bytes written go
// to the Mac's local target for that channel and back. With no Mac
// connected it fails with control.Disconnected (CLI exit status 3).
func (g *Gateway) OpenReverse(ctx context.Context, channel string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if len(g.controls) == 0 {
		g.mu.Unlock()
		return nil, control.Disconnected("反向通道")
	}
	ss := g.controls[len(g.controls)-1]
	id := randomID()
	p := &pendingStream{session: ss, ch: make(chan *stream, 1), fail: make(chan error, 1)}
	g.pending[id] = p
	g.mu.Unlock()
	cleanup := func() {
		g.mu.Lock()
		delete(g.pending, id)
		g.mu.Unlock()
		p.abandon()
	}
	if err := ss.send(ctx, openMsg{Type: "open", Stream: id, Channel: channel}); err != nil {
		cleanup()
		if err == ctx.Err() {
			return nil, err
		}
		return nil, control.Disconnected("反向通道")
	}
	select {
	case s := <-p.ch:
		// An attach belongs to this control session, including its lifetime.
		c := &sessionConn{Conn: s}
		c.stop = context.AfterFunc(ss.ctx, func() { s.Close() })
		return c, nil
	case err := <-p.fail:
		cleanup()
		return nil, &control.Error{Msg: "打开通道 " + channel + " 失败：" + err.Error(), Code: control.CodeFailed}
	case <-ss.done:
		cleanup()
		return nil, control.Disconnected("反向通道")
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-g.ctx.Done():
		cleanup()
		return nil, errors.New("网关已关闭")
	}
}

// openMsg asks the Mac to attach a stream for a channel.
type openMsg struct {
	Type    string `json:"type"`
	Stream  string `json:"stream"`
	Channel string `json:"channel"`
}

func (g *Gateway) handleAttach(s *stream, id string) {
	g.mu.Lock()
	p := g.pending[id]
	if p == nil || p.session.dev.ID != s.device {
		g.mu.Unlock()
		s.fail(CodeUnknown, "没有等待中的通道 "+id)
		s.Close()
		return
	}
	delete(g.pending, id)
	g.mu.Unlock()
	if g.o.afterClaim != nil {
		g.o.afterClaim()
	}
	if err := s.replyOK(); err != nil {
		s.Close()
		p.fail <- err
		return
	}
	p.deliver(s)
}

// Closing a stream releases its session callback without retaining old streams.
type sessionConn struct {
	net.Conn
	stop func() bool
}

func (c *sessionConn) Close() error { c.stop(); return c.Conn.Close() }
func (c *sessionConn) CloseWrite() error {
	if c, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return c.CloseWrite()
	}
	return c.Close()
}
