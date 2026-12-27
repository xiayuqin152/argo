package ptyd

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestShutdownClosesAcceptedConnections(t *testing.T) {
	for _, detach := range []bool{false, true} {
		name := "close"
		if detach {
			name = "detach"
		}
		t.Run(name, func(t *testing.T) {
			s := NewServer()
			socket := filepath.Join(shortTemp(t), "p.sock")
			if err := s.Listen(socket); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			served := make(chan error, 1)
			go func() { served <- s.Serve() }()
			c := &Client{Socket: socket}
			control, _, err := c.dialDaemon()
			if err != nil {
				t.Fatal(err)
			}
			defer control.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			events, err := c.Subscribe(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if detach {
				s.CloseDetach()
			} else {
				s.Close()
			}
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			connections, subscriptions := len(s.conns), len(s.subs)
			s.mu.Unlock()
			if connections != 0 || subscriptions != 0 {
				t.Errorf("shutdown left %d connections and %d subscriptions", connections, subscriptions)
			}
			control.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
			var b [1]byte
			_, err = control.Read(b[:])
			if timeout, ok := err.(net.Error); err == nil || ok && timeout.Timeout() {
				t.Errorf("shutdown retained the accepted control connection: %v", err)
			}
			select {
			case _, ok := <-events:
				if ok {
					t.Error("subscription produced an event after shutdown")
				}
			case <-time.After(200 * time.Millisecond):
				t.Error("shutdown retained its event subscription")
			}
		})
	}
}

func TestShutdownClosesConnectionsWaitingForHello(t *testing.T) {
	s := NewServer()
	socket := filepath.Join(shortTemp(t), "p.sock")
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	go s.Serve()
	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The following hello completes after the first connection was accepted.
	// The first peer intentionally never sends its own handshake.
	c := &Client{Socket: socket}
	if _, err := c.Ping(); err != nil {
		t.Fatal(err)
	}
	s.Close()
	conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	var b [1]byte
	_, err = conn.Read(b[:])
	if timeout, ok := err.(net.Error); err == nil || ok && timeout.Timeout() {
		t.Fatalf("shutdown retained a peer waiting for hello: %v", err)
	}
}
