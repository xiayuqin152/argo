package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/semaphore"

	"loom/internal/control"
)

func newControlGateway(t *testing.T) (*Gateway, Device) {
	t.Helper()
	g, err := New(Options{Dir: t.TempDir(), API: "127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	dev, _, err := g.devices.Add("Mac", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return g, dev
}

type controlPipe struct {
	net.Conn
	device string
	frames *json.Decoder
	done   chan struct{}
}

// net.Pipe blocks the hello write until the test reads it, so a reconnect
// can fail or be overtaken after its ack without racing a timer.
func startControlPipe(t *testing.T, g *Gateway, dev Device) *controlPipe {
	t.Helper()
	server, mac := net.Pipe()
	p := &controlPipe{Conn: mac, device: dev.ID, frames: json.NewDecoder(mac), done: make(chan struct{})}
	go func() {
		defer close(p.done)
		g.handleControl(&stream{Conn: server, g: g, device: dev.ID}, dev)
	}()
	t.Cleanup(p.disconnect)
	mac.SetDeadline(time.Now().Add(5 * time.Second))
	readPipeAck(t, p.frames)
	return p
}

func readPipeAck(t *testing.T, frames *json.Decoder) {
	t.Helper()
	var ack struct{ OK bool }
	if err := frames.Decode(&ack); err != nil || !ack.OK {
		t.Fatalf("stream ack: %+v %v", ack, err)
	}
}

func (p *controlPipe) disconnect() {
	p.Close()
	<-p.done
}

func (p *controlPipe) read(t *testing.T, want string) controlMsg {
	t.Helper()
	var msg controlMsg
	if err := p.frames.Decode(&msg); err != nil || msg.Type != want {
		t.Fatalf("expected %s, got %+v %v", want, msg, err)
	}
	return msg
}

func TestOpenReverseCanceledBehindHello(t *testing.T) {
	g, dev := newControlGateway(t)
	ctl := startControlPipe(t, g, dev) // don't read hello yet
	open := func(ctx context.Context, channel string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := g.OpenReverse(ctx, channel)
			done <- err
		}()
		return done
	}
	ctx, finish := context.WithTimeout(t.Context(), 5*time.Second)
	defer finish()
	queued, cancel := context.WithCancel(ctx)
	defer cancel()
	dropped := open(queued, "drop")
	live := open(ctx, "live")
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		g.mu.Lock()
		n := len(g.pending)
		g.mu.Unlock()
		if n == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("opens did not queue behind hello")
		}
	}
	cancel()
	select {
	case err := <-dropped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled open: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled open still waiting for hello")
	}

	ctl.read(t, "hello")
	var msg openMsg
	if err := ctl.frames.Decode(&msg); err != nil || msg.Type != "open" || msg.Channel != "live" || msg.Stream == "" {
		t.Fatalf("expected only the live open, got %+v %v", msg, err)
	}
	enc := json.NewEncoder(ctl)
	if err := enc.Encode(controlMsg{Type: "open-failed", Stream: msg.Stream, Error: "declined"}); err != nil {
		t.Fatal(err)
	}
	if err := <-live; err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("live open: %v", err)
	}
	if err := enc.Encode(controlMsg{Type: "ping", T: 42}); err != nil {
		t.Fatal(err)
	}
	if ctl.read(t, "pong").T != 42 {
		t.Fatal("wrong pong")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.pending) != 0 {
		t.Fatalf("pending opens: %d", len(g.pending))
	}
}

func TestControlReconnectDoesNotRestoreSilentStream(t *testing.T) {
	g, dev := newControlGateway(t)
	old := startControlPipe(t, g, dev)
	old.read(t, "hello")
	go io.Copy(io.Discard, old) // writes still succeed, but the Mac never answers
	next := startControlPipe(t, g, dev)
	next.read(t, "hello")
	next.disconnect()

	if _, connected := g.Connected(); connected {
		t.Error("Connected restored the silent control")
	}
	views, err := g.DeviceViews()
	if err != nil || len(views) != 1 || views[0].Connected {
		t.Errorf("DeviceViews: want one offline device, got %+v %v", views, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := g.OpenReverse(ctx, "adb"); control.ExitCode(err) != control.CodeDisconnected {
		t.Errorf("OpenReverse: want disconnected, got %v", err)
	}
}

func TestControlReconnectHandshakeOrder(t *testing.T) {
	g, dev := newControlGateway(t)
	first := startControlPipe(t, g, dev)
	first.read(t, "hello")
	startControlPipe(t, g, dev).disconnect() // ack succeeded but hello failed
	if _, ok := g.Connected(); !ok {
		t.Fatal("failed handshake displaced a working control")
	}

	slow := startControlPipe(t, g, dev)
	last := startControlPipe(t, g, dev)
	last.read(t, "hello")
	if err := json.NewEncoder(last).Encode(controlMsg{Type: "ping", T: 1}); err != nil {
		t.Fatal(err)
	}
	last.read(t, "pong") // the newer handshake has finished on the gateway
	slow.read(t, "hello")
	slow.disconnect()
	first.disconnect()
	if _, ok := g.Connected(); !ok {
		t.Fatal("late handshake or cleanup displaced the newer control")
	}
}

func TestControlReconnectKeepsParallelChannelsAndOtherDevice(t *testing.T) {
	g, dev := newControlGateway(t)
	other, _, err := g.devices.Add("Other Mac", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	backup := startControlPipe(t, g, other)
	backup.read(t, "hello")
	old := startControlPipe(t, g, dev)
	old.read(t, "hello")

	type request struct {
		device, id string
		read       <-chan error
	}
	open := func(ctl *controlPipe) request {
		t.Helper()
		read := make(chan error, 1)
		go func() {
			c, err := g.OpenReverse(t.Context(), "adb")
			if err == nil {
				defer c.Close()
				_, err = io.CopyN(io.Discard, c, 1)
			}
			read <- err
		}()
		return request{ctl.device, ctl.read(t, "open").Stream, read}
	}
	attach := func(r request) func() {
		t.Helper()
		server, mac := net.Pipe()
		t.Cleanup(func() { mac.Close() })
		mac.SetDeadline(time.Now().Add(5 * time.Second))
		go g.handleAttach(&stream{Conn: server, device: r.device, g: g}, r.id)
		readPipeAck(t, json.NewDecoder(mac))
		return func() {
			t.Helper()
			if _, err := mac.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := <-r.read; err != nil {
				t.Fatal(err)
			}
		}
	}

	// Two windows share the same channel. One is already attached, and the
	// other opens before the reconnect but attaches afterwards.
	checkOld := attach(open(old))
	pending := open(old)
	next := startControlPipe(t, g, dev)
	next.read(t, "hello")
	checkNew := attach(open(next))
	checkPending := attach(pending)
	checkNew()

	// A slow disconnect log must not leave the closed control routable.
	openDuringDisconnect := func() request {
		t.Helper()
		g.mu.Lock()
		ss := g.controls[len(g.controls)-1]
		g.mu.Unlock()
		g.drops.mu.Lock()
		defer g.drops.mu.Unlock()
		go ss.closeControl("heartbeat_timeout", nil)
		if _, err := next.Read(make([]byte, 1)); err != io.EOF {
			t.Fatalf("waiting for control close: %v", err)
		}
		if info, ok := g.Connected(); !ok || info.Device != other.ID {
			t.Fatalf("expected the other Mac after disconnect, got %+v %v", info, ok)
		}
		if views, err := g.DeviceViews(); err != nil || len(views) != 2 || views[0].Connected || !views[1].Connected {
			t.Fatalf("expected only the second device online, got %+v %v", views, err)
		}
		return open(backup)
	}
	otherOpen := openDuringDisconnect()
	next.disconnect()
	checkOther := attach(otherOpen)
	checkOld()
	checkPending()
	checkOther()
}

func awaitControlClosed(t *testing.T, e *env, device, reason string) string {
	t.Helper()
	prefix := "gateway: device " + device + " control closed reason="
	end := time.Now().Add(3 * time.Second)
	for time.Now().Before(end) {
		for _, line := range strings.Split(e.log.String(), "\n") {
			if strings.HasPrefix(line, prefix) {
				if !strings.HasPrefix(line, prefix+reason) {
					t.Fatalf("close reason: %s; want %s", line, reason)
				}
				return line
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("missing %s%s in logs:\n%s", prefix, reason, e.log.String())
	return ""
}

func TestControlCloseReasons(t *testing.T) {
	for _, reason := range []string{"client_close", "heartbeat_timeout", "read_error", "server_close", "revoke"} {
		t.Run(reason, func(t *testing.T) {
			e := newEnv(t, func(o *Options) { o.Heartbeat = 100 * time.Millisecond })
			c := e.pair()
			o := c.mustOpen(map[string]any{"op": "control"})
			if hello := readMsg(t, o); hello["type"] != "hello" {
				t.Fatalf("hello: %v", hello)
			}
			want := reason
			switch reason {
			case "client_close":
				o.conn.Close()
			case "heartbeat_timeout":
				// Read the server's pings without replying. The read deadline,
				// rather than a blocked writer, must end this control stream.
				o.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				io.Copy(io.Discard, o)
			case "read_error":
				tcp := o.conn.NetConn().(*net.TCPConn)
				if err := tcp.SetLinger(0); err != nil {
					t.Fatal(err)
				}
				tcp.Close() // reset without a TLS close_notify
			case "server_close":
				e.g.Close()
			case "revoke":
				if err := e.g.Revoke(c.device); err != nil {
					t.Fatal(err)
				}
				want = "server_close"
			}
			line := awaitControlClosed(t, e, c.device, want)
			if want == "read_error" || want == "heartbeat_timeout" {
				if !strings.Contains(line, " error=") {
					t.Fatalf("transport error missing: %s", line)
				}
			}
			for _, secret := range []string{c.token, e.apiToken} {
				if strings.Contains(e.log.String(), secret) {
					t.Fatal("control log contains credentials")
				}
			}
		})
	}
}

// Include reverse-open writes: they use the same control writer as heartbeats.
// A failing writer and its woken reader must log the first cause exactly once.
func TestControlWriteFailureRecordsFirstCauseOnce(t *testing.T) {
	log := &logBuf{}
	conn, peer := net.Pipe()
	defer conn.Close()
	peer.Close()
	g := &Gateway{ctx: context.Background(), o: Options{Heartbeat: time.Second, Logf: log.Logf, Now: time.Now},
		drops: loadDisconnects(t.TempDir(), log.Logf)}
	s := &stream{Conn: conn, r: bufio.NewReader(conn), g: g}
	ss := &session{g: g, s: s, dev: Device{ID: "test-device"}, wmu: semaphore.NewWeighted(1)}
	if err := ss.send(t.Context(), openMsg{Type: "open", Stream: "stream", Channel: "adb"}); err == nil {
		t.Fatal("expected closed-pipe write failure")
	}
	ss.closeControl("read_error", errors.New("later error must not replace the write error"))
	logs := log.String()
	if strings.Count(logs, "control closed") != 1 || !strings.Contains(logs, "reason=write_error error=io: read/write on closed pipe") {
		t.Fatalf("first write cause missing or duplicated: %s", logs)
	}
}

func TestControlAcceptsDelayedHeartbeatResponses(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Heartbeat = 500 * time.Millisecond })
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "control"})
	readMsg(t, o)
	for i := 0; i < 3; i++ {
		ping := readMsg(t, o)
		if ping["type"] != "ping" {
			t.Fatalf("heartbeat: %v", ping)
		}
		time.Sleep(300 * time.Millisecond)
		sendMsg(o, map[string]any{"type": "pong", "t": ping["t"]})
	}
	// A subsequent request proves that the same stream is still bidirectional.
	sendMsg(o, map[string]any{"type": "ping", "t": 123})
	for {
		m := readMsg(t, o)
		if m["type"] == "pong" && m["t"] == float64(123) {
			break
		}
	}
	if _, connected := e.g.Connected(); !connected {
		t.Fatal("300 ms RTT must not disconnect the client")
	}
	if strings.Contains(e.log.String(), "control closed") {
		t.Fatal(e.log.String())
	}
}
