package browser

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"loom/internal/testisolate"
)

type hostDispatchCall struct {
	done chan struct{}
	id   int64
	err  error
}

// Only records broker frames and acknowledges synthetic commands. No native
// browser, daemon, external CLI, or browser action participates in this fixture.
type hostDispatchPeer struct {
	t      *testing.T
	ctx    context.Context
	h      *Hub
	hs     *host
	wire   *heldBrowserWrite
	frames chan []byte
	reply  atomic.Bool
	calls  []*hostDispatchCall
}

func newHostDispatchPeer(t *testing.T) *hostDispatchPeer {
	t.Helper()
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(stop)
	f := &hostDispatchPeer{t: t, ctx: ctx, frames: make(chan []byte, 128)}
	f.hs = &host{epoch: "fixture-epoch", ready: true, sentRevision: 1,
		grant:   &grant{token: "fixture-grant", workspace: "w1", expiresAt: time.Now().Add(time.Minute)},
		pending: map[int64]*pendingCall{}, done: make(chan struct{})}
	f.h = &Hub{host: f.hs, now: time.Now}
	f.h.state.Revision = 1
	listener, _ := testisolate.Listener(t, nil)
	peerDone := make(chan struct{})
	srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(peerDone)
		peer, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer peer.CloseNow()
		for {
			_, raw, err := peer.Read(ctx)
			if err != nil {
				return
			}
			t.Logf("WIRE %s", raw)
			select {
			case f.frames <- raw:
			case <-ctx.Done():
				return
			}
			var m hostMessage
			if json.Unmarshal(raw, &m) == nil && m.Type == "command" && f.reply.Load() {
				f.h.handleReply(f.hs, hostMessage{Type: "reply", Epoch: "fixture-epoch", ID: m.ID, OK: true, Result: json.RawMessage(`{}`)})
			}
		}
	})}}
	srv.Start()
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		f.wire = &heldBrowserWrite{Conn: conn, entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
		return f.wire, nil
	}}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		transport.CloseIdleConnections()
		srv.Close()
		t.Fatal(err)
	}
	f.hs.conn = conn
	t.Cleanup(func() {
		stop()
		conn.CloseNow()
		transport.CloseIdleConnections()
		srv.Close()
		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		for _, done := range append([]<-chan struct{}{peerDone}, dispatchDone(f.calls)...) {
			select {
			case <-done:
			case <-deadline.C:
				t.Error("inert peer or call did not exit")
				return
			}
		}
		t.Logf("REAP inert_peer=joined calls=%d pending=%d", len(f.calls), len(f.hs.pending))
	})
	return f
}

func dispatchDone(calls []*hostDispatchCall) []<-chan struct{} {
	var done []<-chan struct{}
	for _, call := range calls {
		done = append(done, call.done)
	}
	return done
}

func (f *hostDispatchPeer) start(ctx context.Context, run string) *hostDispatchCall {
	call := &hostDispatchCall{done: make(chan struct{})}
	f.calls = append(f.calls, call)
	go func() {
		defer close(call.done)
		_, call.id, call.err = f.h.callHost(ctx, Caller{WS: "w1", Run: run}, f.hs, "fixture-grant", "t1", "w1", "click", map[string]any{"selector": "#synthetic"}, time.Second, 1, nil)
	}()
	return call
}

func (f *hostDispatchPeer) wait(call *hostDispatchCall, code string) {
	f.t.Helper()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	select {
	case <-call.done:
	case <-deadline.C:
		f.t.Fatal("call did not settle within one second")
	}
	if code == "" && call.err != nil || code != "" && (call.err == nil || faultCode(call.err) != code) {
		f.t.Fatalf("call id=%d error=%v, want code=%q", call.id, call.err, code)
	}
}

func (f *hostDispatchPeer) read(kind string) hostMessage {
	f.t.Helper()
	select {
	case raw := <-f.frames:
		var m hostMessage
		if err := json.Unmarshal(raw, &m); err != nil || m.Type != kind {
			f.t.Fatalf("frame=%s, want %s: %v", raw, kind, err)
		}
		return m
	case <-f.ctx.Done():
		f.t.Fatal("peer frame deadline")
		return hostMessage{}
	}
}

func (f *hostDispatchPeer) clean() {
	f.t.Helper()
	f.h.mu.Lock()
	defer f.h.mu.Unlock()
	if n := len(f.hs.pending); n != 0 {
		f.t.Fatalf("pending=%d, want zero", n)
	}
}

// A successful neighbour is also a wire barrier: a skipped command/cancel
// would precede it on the same connection and fail the exact frame assertion.
func (f *hostDispatchPeer) neighbour() {
	f.t.Helper()
	f.reply.Store(true)
	call := f.start(f.ctx, "neighbour")
	f.wait(call, "")
	m := f.read("command")
	if string(m.ID) != strconv.FormatInt(call.id, 10) || m.Caller["run"] != "neighbour" {
		f.t.Fatalf("unexpected command before neighbour: %+v", m)
	}
	f.clean()
}

// Observes the nth cancellable queue without polling. A pause lets the test
// make cancellation and lock availability ready before the select executes.
type hostQueueContext struct {
	context.Context
	n       atomic.Int32
	at      int32
	entered chan struct{}
	resume  <-chan struct{}
}

func (c *hostQueueContext) Done() <-chan struct{} {
	if c.n.Add(1) == c.at {
		close(c.entered)
		if c.resume != nil {
			<-c.resume
		}
	}
	return c.Context.Done()
}

func TestHostDispatchPreCancelled(t *testing.T) {
	f := newHostDispatchPeer(t)
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	f.wait(f.start(ctx, "cancelled"), "cancelled")
	expired, stop := context.WithDeadline(f.ctx, time.Now().Add(-time.Second))
	defer stop()
	f.wait(f.start(expired, "expired"), "cancelled")
	f.clean()
	f.neighbour()
}

func TestHostDispatchQueuedCancellation(t *testing.T) {
	for _, writer := range []bool{false, true} {
		name, at := "outbound", int32(1)
		if writer {
			name, at = "writer", 2
		}
		t.Run(name, func(t *testing.T) {
			f := newHostDispatchPeer(t)
			lock := &f.hs.outMu
			if writer {
				lock = &f.hs.wmu
			}
			lock.Lock()
			unlock := true
			defer func() {
				if unlock {
					lock.Unlock()
				}
			}()
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			queued := &hostQueueContext{Context: ctx, at: at, entered: make(chan struct{})}
			call := f.start(queued, "cancelled")
			select {
			case <-queued.entered:
			case <-f.ctx.Done():
				t.Fatal("caller did not enter queue")
			}
			liveContext := &hostQueueContext{Context: f.ctx, at: 1, entered: make(chan struct{})}
			live := f.start(liveContext, "neighbour")
			select {
			case <-liveContext.entered:
			case <-f.ctx.Done():
				t.Fatal("neighbour did not enter queue")
			}
			cancel()
			f.wait(call, "cancelled") // Must return while the lock is still held.
			f.h.mu.Lock()
			pending := len(f.hs.pending)
			f.h.mu.Unlock()
			if pending != 1 {
				t.Fatalf("pending=%d, want only the live neighbour", pending)
			}
			f.reply.Store(true)
			lock.Unlock()
			unlock = false
			f.wait(live, "")
			if m := f.read("command"); string(m.ID) != strconv.FormatInt(live.id, 10) || m.Caller["run"] != "neighbour" {
				t.Fatalf("unexpected command before live neighbour: %+v", m)
			}
			f.clean()
		})
	}
}

func TestHostDispatchCancelReleaseInterleaving(t *testing.T) {
	f := newHostDispatchPeer(t)
	for _, writer := range []bool{false, true} {
		lock, at := &f.hs.outMu, int32(1)
		if writer {
			lock, at = &f.hs.wmu, 2
		}
		for range 16 {
			lock.Lock()
			ctx, cancel := context.WithCancel(f.ctx)
			resume := make(chan struct{})
			queued := &hostQueueContext{Context: ctx, at: at, entered: make(chan struct{}), resume: resume}
			call := f.start(queued, "cancelled")
			select {
			case <-queued.entered:
			case <-f.ctx.Done():
				cancel()
				lock.Unlock()
				close(resume)
				t.Fatal("caller did not enter queue")
			}
			cancel()
			lock.Unlock()
			close(resume) // Both select cases are now ready.
			f.wait(call, "cancelled")
			f.clean()
		}
	}
	f.neighbour()
}

func TestHostDispatchCancellationDuringWrite(t *testing.T) {
	for _, catalog := range []bool{false, true} {
		name := "command"
		if catalog {
			name = "catalog"
		}
		t.Run(name, func(t *testing.T) {
			f := newHostDispatchPeer(t)
			if catalog {
				f.hs.sentRevision = 0
			}
			f.wire.armed.Store(true)
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			call := f.start(ctx, "cancelled")
			select {
			case <-f.wire.entered:
			case <-f.ctx.Done():
				t.Fatal("socket write did not start")
			}
			cancel()
			close(f.wire.release)
			f.wait(call, "cancelled")
			m := f.read(name)
			if !catalog {
				cancelFrame := f.read("cancel")
				if string(m.ID) != strconv.FormatInt(call.id, 10) || string(cancelFrame.ID) != string(m.ID) {
					t.Fatalf("command/cancel ID mismatch: %+v %+v", m, cancelFrame)
				}
			} else if m.Revision != 1 {
				t.Fatalf("catalog revision=%d", m.Revision)
			}
			f.clean()
			f.neighbour()
		})
	}
}

func TestHostDispatchCatalogAndGrant(t *testing.T) {
	f := newHostDispatchPeer(t)
	f.hs.sentRevision = 0
	f.reply.Store(true)
	call := f.start(f.ctx, "catalog-control")
	f.wait(call, "")
	if m := f.read("catalog"); m.Revision != 1 {
		t.Fatalf("catalog revision=%d", m.Revision)
	}
	if m := f.read("command"); string(m.ID) != strconv.FormatInt(call.id, 10) || m.CatalogRevision != 1 {
		t.Fatalf("command/catalog mismatch: %+v", m)
	}
	f.hs.outMu.Lock()
	queued := &hostQueueContext{Context: f.ctx, at: 1, entered: make(chan struct{})}
	call = f.start(queued, "revoked")
	select {
	case <-queued.entered:
	case <-f.ctx.Done():
		f.hs.outMu.Unlock()
		t.Fatal("caller did not enter queue")
	}
	f.h.mu.Lock()
	f.hs.grant.token = "replacement-grant"
	f.h.mu.Unlock()
	f.hs.outMu.Unlock()
	f.wait(call, "control_revoked")
	f.clean()
	f.h.mu.Lock()
	f.hs.grant.token = "fixture-grant"
	f.h.mu.Unlock()
	f.neighbour()
}

func TestHostDispatchReplyEpoch(t *testing.T) {
	f := newHostDispatchPeer(t)
	call := f.start(f.ctx, "old-epoch")
	m := f.read("command")
	f.h.mu.Lock()
	f.hs.epoch = "replacement-epoch"
	f.h.mu.Unlock()
	f.h.handleReply(f.hs, hostMessage{Type: "reply", ID: m.ID, OK: true, Result: json.RawMessage(`{}`)})
	f.wait(call, "control_revoked")
	f.clean()
	f.neighbour()
}
