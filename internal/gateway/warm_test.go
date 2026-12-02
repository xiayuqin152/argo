package gateway

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// countingAPI is a stand-in for loomd that counts the connections made to it
// and answers every request with "OK".
func countingAPI(t *testing.T) (addr string, accepted *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	accepted = new(atomic.Int64)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK")
			}()
		}
	}()
	return ln.Addr().String(), accepted
}

const getHealth = "GET /api/health HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"

// A warm stream is answered and authenticated, but nothing is dialed until the
// request starts: an idle one must not hold a connection to loomd, whose own
// header timeout would end it.
func TestWarmStreamRepliesAtOnceAndDialsLoomdOnlyWithTheFirstByte(t *testing.T) {
	api, accepted := countingAPI(t)
	e := newEnv(t, func(o *Options) { o.API = api })
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "http", "warm": true})
	time.Sleep(300 * time.Millisecond)
	if n := accepted.Load(); n != 0 {
		t.Fatalf("argo was dialed %d times before any request", n)
	}
	o.conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(o, getHealth); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(o)
	if err != nil || !strings.HasSuffix(string(body), "OK") {
		t.Fatalf("response %q, %v", body, err)
	}
	if n := accepted.Load(); n != 1 {
		t.Fatalf("argo was dialed %d times for one request", n)
	}
}

// What an old gateway does with the field: it ignores it and dials at once.
// This is the contrast that makes the lazy dial worth having.
func TestPlainHTTPStreamStillDialsLoomdAtOnce(t *testing.T) {
	api, accepted := countingAPI(t)
	e := newEnv(t, func(o *Options) { o.API = api })
	c := e.pair()
	c.mustOpen(map[string]any{"op": "http"})
	deadline := time.Now().Add(2 * time.Second)
	for accepted.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("a plain http stream did not dial Argo")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// holdingAPI is loomd answering a request that takes `hold`, and, like
// net/http, giving up on it when the client's side of the connection closes
// first (that cancels the request context).
func holdingAPI(t *testing.T, hold time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r := bufio.NewReader(c)
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				gone := make(chan struct{})
				go func() { r.ReadByte(); close(gone) }()
				select {
				case <-gone:
					return // the client side closed: request cancelled
				case <-time.After(hold):
				}
				fmt.Fprint(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nOK")
			}()
		}
	}()
	return ln.Addr().String()
}

// The idle limit is for a stream nobody used. Once the request has started,
// a request (or a WebSocket) that stays quiet on the client side for longer
// than the limit must not be cut by it.
func TestTheIdleLimitDoesNotCutARequestThatAlreadyStarted(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.API = holdingAPI(t, 700*time.Millisecond); o.WarmIdle = 250 * time.Millisecond })
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "http", "warm": true})
	o.conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(o, getHealth); err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(o)
	if err != nil || !strings.HasSuffix(string(body), "OK") {
		t.Fatalf("a request in progress was cut by the idle limit: %q, %v", body, err)
	}
}

func TestUnusedWarmStreamIsClosedAfterTheIdleLimit(t *testing.T) {
	api, accepted := countingAPI(t)
	e := newEnv(t, func(o *Options) { o.API = api; o.WarmIdle = 200 * time.Millisecond })
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "http", "warm": true})
	o.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := o.Read(make([]byte, 1)); err == nil || !isClosed(err) {
		t.Fatalf("an idle warm stream was not closed: %v", err)
	}
	if accepted.Load() != 0 {
		t.Fatal("argo was dialed for a stream nobody used")
	}
}

func TestWarmStreamsAreBoundedPerDeviceAndTheSlotIsReleased(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	var held []*opened
	for i := 0; i < MaxWarmPerDevice; i++ {
		held = append(held, c.mustOpen(map[string]any{"op": "http", "warm": true}))
	}
	over, err := c.open(map[string]any{"op": "http", "warm": true})
	if err != nil {
		t.Fatal(err)
	}
	over.conn.Close()
	if over.reply["ok"] == true || over.reply["code"] != CodeBusy {
		t.Fatalf("the warm stream over the limit was not refused: %v", over.reply)
	}
	// Plain http is not counted: a busy pool never blocks a real request.
	c.mustOpen(map[string]any{"op": "http"})
	held[0].conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		o, err := c.open(map[string]any{"op": "http", "warm": true})
		if err == nil && o.reply["ok"] == true {
			o.conn.Close()
			return
		}
		if o != nil {
			o.conn.Close()
		}
		if time.Now().After(deadline) {
			t.Fatalf("the slot of a closed warm stream was not released: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRevokingADeviceClosesItsWarmStreams(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "http", "warm": true})
	if err := e.g.Revoke(c.device); err != nil {
		t.Fatal(err)
	}
	o.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := o.Read(make([]byte, 1)); err == nil || !isClosed(err) {
		t.Fatalf("a revoked device kept its warm stream: %v", err)
	}
}

// loomd is gone when the request finally comes: the stream ends instead of
// hanging, and does not leak its slot.
func TestWarmStreamClosesWhenLoomdIsDownAtFirstByte(t *testing.T) {
	// Port 0 never names a listening socket, so the first byte's dial always
	// fails. A port taken from net.Listen and released goes back to the pool:
	// a parallel test's listener can bind it, turning "loomd is down" into a
	// live pipe that holds the warm slot (the 2 s poll used to time out).
	e := newEnv(t, func(o *Options) { o.API = "127.0.0.1:0" })
	c := e.pair()
	o := c.mustOpen(map[string]any{"op": "http", "warm": true})
	o.conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(o, getHealth)
	if _, err := io.ReadAll(o); err != nil && !isClosed(err) {
		t.Fatalf("expected the stream to end: %v", err)
	}
	// pipeWarm releases the slot before it closes the stream (deferred in that
	// order), so the EOF just read is the deterministic signal that it is gone.
	if n := e.g.warm.count(c.device); n != 0 {
		t.Fatalf("warm slots held by %s = %d, want 0", c.device, n)
	}
}

func TestHelloAnnouncesWarmHTTP(t *testing.T) {
	e := newEnv(t, nil)
	c := e.pair()
	ctl := c.mustOpen(map[string]any{"op": "control"})
	hello := readMsg(t, ctl)
	if caps := fmt.Sprint(hello["capabilities"]); !strings.Contains(caps, "http-warm") {
		t.Fatalf("hello does not announce http-warm: %v", caps)
	}
}

// BUG-07: once a warm stream receives its first byte and dials loomd, it is an
// active HTTP/WebSocket pipe, not an idle warm stream. Holding its warmGate
// slot for the pipe's lifetime saturated MaxWarmPerDevice with 32 active pipes.
func TestPromotedWarmStreamsReleaseWarmSlot(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.API = holdingAPI(t, 800*time.Millisecond) })
	c := e.pair()
	promoted := make([]*opened, MaxWarmPerDevice)
	for i := 0; i < MaxWarmPerDevice; i++ {
		o := c.mustOpen(map[string]any{"op": "http", "warm": true})
		o.conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(o, getHealth); err != nil {
			t.Fatalf("write promoted stream %d: %v", i, err)
		}
		promoted[i] = o
	}
	deadline := time.Now().Add(3 * time.Second)
	for e.g.warm.count(c.device) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("promoted warm streams still hold %d warm slots, want 0", e.g.warm.count(c.device))
		}
		time.Sleep(10 * time.Millisecond)
	}
	// While all 32 promoted pipes remain open, opening another warm stream succeeds.
	extra, err := c.open(map[string]any{"op": "http", "warm": true})
	if err != nil {
		t.Fatalf("extra warm stream open: %v", err)
	}
	defer extra.conn.Close()
	if extra.reply["ok"] != true {
		t.Fatalf("extra warm stream refused while 32 promoted streams are active: %v", extra.reply)
	}
	for i, o := range promoted {
		body, err := io.ReadAll(o)
		o.conn.Close()
		if err != nil || !strings.HasSuffix(string(body), "OK") {
			t.Fatalf("promoted stream %d: body=%q err=%v", i, body, err)
		}
	}
}

func BenchmarkDevicesVerifyCacheHit(b *testing.B) {
	d := newDevices(b.TempDir())
	dev, tok, err := d.Add("bench-mac", time.Now())
	if err != nil {
		b.Fatal(err)
	}
	if _, ok, err := d.Verify(dev.ID, tok); err != nil || !ok {
		b.Fatalf("prime verify: ok=%v err=%v", ok, err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok, err := d.Verify(dev.ID, tok); err != nil || !ok {
			b.Fatalf("verify: ok=%v err=%v", ok, err)
		}
	}
}

func BenchmarkGatewayStreamAuthPipe(b *testing.B) {
	e := newEnv(b, nil)
	c := e.pair()
	// Prime known address so benchmark measures steady-state auth + pipe setup.
	o := c.mustOpen(map[string]any{"op": "token"})
	o.conn.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s, err := c.open(map[string]any{"op": "token"})
		if err != nil || s.reply["ok"] != true {
			b.Fatalf("open token: %v %v", s, err)
		}
		s.conn.Close()
	}
}

