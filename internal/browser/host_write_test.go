package browser

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"loom/internal/testisolate"
)

// Blocks one actual socket write, after the handshake. Closing the socket
// releases it as a real net.Conn would, so cancellation cannot hide in a fake.
type heldBrowserWrite struct {
	net.Conn
	armed                    atomic.Bool
	entered, release, closed chan struct{}
	once                     sync.Once
}

func (c *heldBrowserWrite) Write(p []byte) (int, error) {
	if c.armed.CompareAndSwap(true, false) {
		close(c.entered)
		select {
		case <-c.release:
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
	return c.Conn.Write(p)
}
func (c *heldBrowserWrite) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// A controllable Context with the standard AfterFunc contract. Exposing
// whether cancellation has subscribers lets the test await transport closure
// before releasing the held write, without sleeps or a scheduler race.
type browserWriteContext struct {
	mu        sync.Mutex
	done      chan struct{}
	hooks     map[int]func()
	next      int
	cancelled bool
}

func (c *browserWriteContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *browserWriteContext) Done() <-chan struct{}       { return c.done }
func (c *browserWriteContext) Value(any) any               { return nil }
func (c *browserWriteContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelled {
		return context.Canceled
	}
	return nil
}
func (c *browserWriteContext) AfterFunc(f func()) func() bool {
	c.mu.Lock()
	c.next++
	id := c.next
	c.hooks[id] = f
	c.mu.Unlock()
	return func() bool { c.mu.Lock(); defer c.mu.Unlock(); _, ok := c.hooks[id]; delete(c.hooks, id); return ok }
}
func (c *browserWriteContext) cancel() bool {
	c.mu.Lock()
	c.cancelled = true
	close(c.done)
	hooks := c.hooks
	c.hooks = map[int]func(){}
	c.mu.Unlock()
	for _, f := range hooks {
		go f()
	}
	return len(hooks) > 0
}

func TestHostWriteCancellationPreservesSharedConnection(t *testing.T) {
	listener, _ := testisolate.Listener(t, nil)
	peerDone := make(chan struct{})
	srv := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(peerDone)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			var m map[string]any
			if wsjson.Read(r.Context(), conn, &m) != nil {
				return
			}
			if wsjson.Write(r.Context(), conn, m) != nil {
				return
			}
		}
	})}}
	srv.Start()
	defer func() {
		srv.Close()
		select {
		case <-peerDone:
		case <-time.After(3 * time.Second):
			t.Error("inert peer did not exit")
		}
	}()
	var wire *heldBrowserWrite
	transport := &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		wire = &heldBrowserWrite{Conn: conn, entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
		return wire, nil
	}}
	defer transport.CloseIdleConnections()
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{HTTPClient: &http.Client{Transport: transport}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	hs := &host{conn: conn}
	wire.armed.Store(true)
	caller := &browserWriteContext{done: make(chan struct{}), hooks: map[int]func(){}}
	sent := make(chan error, 1)
	go func() { sent <- hs.send(caller, map[string]any{"id": 1}) }()
	select {
	case <-wire.entered:
	case <-ctx.Done():
		t.Fatal("write did not start")
	}
	subscribed := caller.cancel()
	if subscribed {
		// If Write borrowed the caller's context, its cancellation callback owns
		// transport closure. Wait for that observable effect before unblocking.
		select {
		case <-wire.closed:
		case <-ctx.Done():
			t.Fatal("cancel callback did not settle")
		}
	}
	close(wire.release)
	if err := <-sent; err != nil {
		t.Fatalf("cancelled caller destroyed shared write: %v", err)
	}
	var first map[string]any
	if err := wsjson.Read(ctx, conn, &first); err != nil {
		t.Fatalf("first reply: %v", err)
	}
	if err := hs.send(ctx, map[string]any{"id": 2}); err != nil {
		t.Fatalf("next command: %v", err)
	}
	var second map[string]any
	if err := wsjson.Read(ctx, conn, &second); err != nil {
		t.Fatalf("next reply: %v", err)
	}
	b, _ := json.Marshal(second)
	if string(b) != `{"id":2}` {
		t.Fatalf("wrong reply: %s", b)
	}
}
