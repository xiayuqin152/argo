package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func tcpConnPair(t *testing.T) (peer, pipeEnd net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	peerCh := make(chan net.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			errCh <- err
			return
		}
		peerCh <- c
	}()
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case peer = <-peerCh:
	case err := <-errCh:
		server.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		peer.Close()
		server.Close()
	})
	return peer, server
}

type failingCloseWriteConn struct{ net.Conn }

func (c failingCloseWriteConn) CloseWrite() error { return errors.New("half-close failed") }

type noCloseWriteConn struct{ net.Conn }

func TestPipeHalfCloseTimeoutReclaimsSilentPeer(t *testing.T) {
	old := pipeHalfCloseTimeout
	pipeHalfCloseTimeout = 100 * time.Millisecond
	t.Cleanup(func() { pipeHalfCloseTimeout = old })

	client, a := tcpConnPair(t)
	upstream, b := tcpConnPair(t)
	done := make(chan struct{})
	go func() {
		Pipe(context.Background(), a, b)
		close(done)
	}()

	if _, err := io.WriteString(client, "request"); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	upstream.SetReadDeadline(time.Now().Add(2 * time.Second))
	got := make([]byte, len("request"))
	if _, err := io.ReadFull(upstream, got); err != nil || string(got) != "request" {
		t.Fatalf("upstream did not receive half-closed request: %q %v", got, err)
	}
	// The opposite direction is silent; the pipe must wait for the bounded
	// half-close timeout rather than tearing down immediately.
	select {
	case <-done:
		t.Fatal("Pipe closed before the half-close timeout")
	case <-time.After(25 * time.Millisecond):
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Pipe did not reclaim a half-closed connection after the timeout")
	}
	for name, conn := range map[string]net.Conn{"upstream": upstream, "client": client} {
		conn.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := conn.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Fatalf("%s after half-close timeout: %v, want EOF", name, err)
		}
	}
}

func TestPipeHalfCloseIdleTimeoutRenewsWhilePeerStreams(t *testing.T) {
	old := pipeHalfCloseTimeout
	pipeHalfCloseTimeout = 120 * time.Millisecond
	t.Cleanup(func() { pipeHalfCloseTimeout = old })

	client, a := tcpConnPair(t)
	upstream, b := tcpConnPair(t)
	done := make(chan struct{})
	go func() {
		Pipe(context.Background(), a, b)
		close(done)
	}()

	if _, err := io.WriteString(client, "request"); err != nil {
		t.Fatal(err)
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	upstream.SetReadDeadline(time.Now().Add(time.Second))
	got := make([]byte, len("request"))
	if _, err := io.ReadFull(upstream, got); err != nil || string(got) != "request" {
		t.Fatalf("upstream read: %q %v", got, err)
	}

	// The peer keeps streaming for well beyond the half-close timeout; every
	// chunk must renew the idle window until the peer sends its own EOF.
	deadline := time.Now().Add(3 * pipeHalfCloseTimeout)
	chunks := 0
	for time.Now().Before(deadline) {
		upstream.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := upstream.Write([]byte{'x'}); err != nil {
			t.Fatalf("upstream write %d at %v: %v", chunks, time.Since(deadline.Add(-3*pipeHalfCloseTimeout)), err)
		}
		client.SetReadDeadline(time.Now().Add(time.Second))
		buf := make([]byte, 1)
		if _, err := io.ReadFull(client, buf); err != nil || buf[0] != 'x' {
			t.Fatalf("client read %d: %q %v", chunks, buf, err)
		}
		chunks++
		select {
		case <-done:
			t.Fatal("Pipe closed a streaming half-closed connection before the peer finished")
		default:
		}
		time.Sleep(10 * time.Millisecond)
	}
	if chunks < 4 {
		t.Fatalf("only streamed %d chunks in the test window", chunks)
	}
	if err := upstream.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	client.SetReadDeadline(time.Now().Add(time.Second))
	if tail, err := io.ReadAll(client); err != nil || len(tail) != 0 {
		t.Fatalf("client tail after peer EOF: %q %v", tail, err)
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Pipe did not exit after the peer finished streaming")
	}
}

func TestPipeHalfCloseTimeoutDoesNotAffectLiveBidirectionalStream(t *testing.T) {
	old := pipeHalfCloseTimeout
	pipeHalfCloseTimeout = 60 * time.Millisecond
	t.Cleanup(func() { pipeHalfCloseTimeout = old })

	client, a := tcpConnPair(t)
	upstream, b := tcpConnPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Pipe(ctx, a, b)
		close(done)
	}()

	for i := 0; i < 4; i++ {
		msg := []byte{byte('a' + i)}
		client.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := client.Write(msg); err != nil {
			t.Fatal(err)
		}
		upstream.SetReadDeadline(time.Now().Add(time.Second))
		got := make([]byte, 1)
		if _, err := io.ReadFull(upstream, got); err != nil || got[0] != msg[0] {
			t.Fatalf("client->upstream round %d: %q %v", i, got, err)
		}
		upstream.SetWriteDeadline(time.Now().Add(time.Second))
		if _, err := upstream.Write(msg); err != nil {
			t.Fatal(err)
		}
		client.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := io.ReadFull(client, got); err != nil || got[0] != msg[0] {
			t.Fatalf("upstream->client round %d: %q %v", i, got, err)
		}
		time.Sleep(35 * time.Millisecond)
		select {
		case <-done:
			t.Fatal("Pipe closed a live bidirectional stream before either direction ended")
		default:
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Pipe did not exit after context cancellation")
	}
}

func TestPipeHalfCloseUnsupportedOrFailedClosesBothImmediately(t *testing.T) {
	for _, tc := range []struct {
		name string
		wrap func(net.Conn) net.Conn
	}{
		{"failed CloseWrite", func(c net.Conn) net.Conn { return failingCloseWriteConn{Conn: c} }},
		{"missing CloseWrite", func(c net.Conn) net.Conn { return noCloseWriteConn{Conn: c} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := pipeHalfCloseTimeout
			pipeHalfCloseTimeout = 5 * time.Second
			t.Cleanup(func() { pipeHalfCloseTimeout = old })

			client, a := tcpConnPair(t)
			upstream, b := tcpConnPair(t)
			done := make(chan struct{})
			go func() {
				Pipe(context.Background(), a, tc.wrap(b))
				close(done)
			}()

			if _, err := io.WriteString(client, "request"); err != nil {
				t.Fatal(err)
			}
			if err := client.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			upstream.SetReadDeadline(time.Now().Add(time.Second))
			got := make([]byte, len("request"))
			if _, err := io.ReadFull(upstream, got); err != nil || string(got) != "request" {
				t.Fatalf("upstream read: %q %v", got, err)
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("Pipe waited for the timeout instead of closing both sides immediately")
			}
			upstream.SetReadDeadline(time.Now().Add(time.Second))
			if _, err := upstream.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
				t.Fatalf("upstream after failed half-close: %v, want EOF", err)
			}
		})
	}
}
