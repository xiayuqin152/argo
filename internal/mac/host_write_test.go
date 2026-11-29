package mac

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type heldHostWrite struct {
	entered, release, closed             chan struct{}
	enteredOnce, releaseOnce, closedOnce sync.Once
}

func (g *heldHostWrite) unblock() { g.releaseOnce.Do(func() { close(g.release) }) }

type heldHostListener struct {
	net.Listener
	gate *heldHostWrite
}

func (l heldHostListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &heldHostConn{Conn: c, gate: l.gate}, nil
}

type heldHostConn struct {
	net.Conn
	gate *heldHostWrite
}

func (c *heldHostConn) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("blocked-write")) {
		c.gate.enteredOnce.Do(func() { close(c.gate.entered); <-c.gate.release })
	}
	return c.Conn.Write(p)
}
func (c *heldHostConn) Close() error {
	c.gate.closedOnce.Do(func() { close(c.gate.closed) })
	return c.Conn.Close()
}

func TestHostWriteCancellationPreservesSharedConnection(t *testing.T) {
	gate := &heldHostWrite{entered: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{})}
	serverConn := make(chan *websocket.Conn, 1)
	stop := make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		serverConn <- conn
		<-stop
	}))
	srv.Listener = heldHostListener{Listener: srv.Listener, gate: gate}
	srv.Start()
	defer srv.Close()
	defer close(stop)
	defer gate.unblock()
	ctx, finish := context.WithTimeout(context.Background(), 3*time.Second)
	defer finish()
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()
	var conn *websocket.Conn
	select {
	case conn = <-serverConn:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	hs := &host{conn: conn}
	callCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := make(chan error, 1)
	go func() { sent <- hs.send(callCtx, map[string]string{"op": "blocked-write"}) }()
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal("write never entered underlying connection")
	}
	cancel() // exactly while the frame is held inside the transport Write
	select {
	case <-gate.closed:
		t.Fatal("RPC cancellation closed the shared Mac WebSocket")
	case <-time.After(100 * time.Millisecond):
	}
	gate.unblock()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatalf("bounded transport frame failed: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, _, err = client.Read(ctx); err != nil {
		t.Fatal(err)
	}
	if err = hs.send(ctx, map[string]string{"op": "apps"}); err != nil {
		t.Fatalf("unrelated request failed: %v", err)
	}
	if _, data, err := client.Read(ctx); err != nil || !bytes.Contains(data, []byte("apps")) {
		t.Fatalf("shared transport not usable: %s %v", data, err)
	}
}
