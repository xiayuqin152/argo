package gateway

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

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
	ss := &session{g: g, s: s, dev: Device{ID: "test-device"}}
	if err := ss.send(openMsg{Type: "open", Stream: "stream", Channel: "adb"}); err == nil {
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
