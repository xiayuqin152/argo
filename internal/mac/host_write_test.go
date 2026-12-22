package mac

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"loom/internal/control"
)

type heldHostListener chan net.Conn

func (l heldHostListener) Accept() (net.Conn, error) {
	c, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l heldHostListener) Addr() net.Addr { return &net.TCPAddr{} }
func (l heldHostListener) Close() error   { close(l); return nil }

type heldHostConn struct {
	net.Conn
	entered chan struct{}
}

func (c *heldHostConn) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("blocked-write")) {
		close(c.entered)
	}
	return c.Conn.Write(p)
}

func TestHostWriteCancellationPreservesSharedConnection(t *testing.T) {
	// net.Pipe holds the first transport write until the peer reads it.
	h := New(Options{Token: func() string { return testToken }})
	peer, server := net.Pipe()
	defer peer.Close()
	defer server.Close()
	entered := make(chan struct{})
	ln := make(heldHostListener, 1)
	ln <- &heldHostConn{Conn: server, entered: entered}
	srv := &http.Server{Handler: http.HandlerFunc(h.serveHost)}
	go srv.Serve(ln)
	defer srv.Close()
	ctx, finish := context.WithTimeout(t.Context(), 5*time.Second)
	defer finish()
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return peer, nil }}
	client, _, err := websocket.Dial(ctx, "ws://mac.test/", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr},
		HTTPHeader: http.Header{"Authorization": {"Bearer " + testToken}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()
	waitFor(t, h.Connected)
	call := func(ctx context.Context, op, args string) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := h.Do(ctx, Caller{}, op, []byte(args))
			done <- err
		}()
		return done
	}
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sent := call(callCtx, "windows", `{"app":"blocked-write"}`)
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("write never entered underlying connection")
	}
	cancel() // exactly while the frame is held inside the transport Write

	// A second call is only waiting for the writer. It must leave without
	// sending either a request or a cancel, even while the first write stalls.
	queued, drop := context.WithCancel(ctx)
	defer drop()
	dropped := make(chan error, 1)
	go func() { dropped <- h.Request(queued, "channel.open", nil) }()
	waitFor(t, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.host != nil && len(h.host.pending) == 2
	})
	drop()
	select {
	case err := <-dropped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued request: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled request still waiting for the Mac writer")
	}
	short, expire := context.WithTimeout(ctx, 50*time.Millisecond)
	defer expire()
	select {
	case err := <-call(short, "apps", ""):
		if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "超时") {
			t.Fatalf("queued timeout: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("expired request still waiting for the Mac writer")
	}

	h.mu.Lock()
	pending, activities := len(h.host.pending), len(h.inflight)
	h.mu.Unlock()
	if pending != 1 || activities != 1 {
		t.Fatalf("expected only the held call, pending=%d activities=%d", pending, activities)
	}
	read := func() request {
		t.Helper()
		var r request
		if err := wsjson.Read(ctx, client, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := read()
	if first.Op != "windows" || first.ID == 0 {
		t.Fatalf("held request: %+v", first)
	}
	if r := read(); r.Type != "cancel" || r.ID != first.ID {
		t.Fatalf("expected cancel for held request, got %+v", r)
	}
	if err := <-sent; !errors.Is(err, context.Canceled) {
		t.Fatalf("held request: %v", err)
	}
	live := call(ctx, "status", "")
	next := read()
	if next.Op != "status" {
		t.Fatalf("unexpected frame after cancel: %+v", next)
	}
	if err := wsjson.Write(ctx, client, map[string]any{"id": next.ID, "result": map[string]bool{"ready": true}}); err != nil {
		t.Fatal(err)
	}
	if err := <-live; err != nil {
		t.Fatalf("unrelated request failed: %v", err)
	}
}
