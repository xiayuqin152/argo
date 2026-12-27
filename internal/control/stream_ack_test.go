package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"loom/internal/peercred"
)

// Exercise both sides of the control protocol without a listening socket.
func streamConn(t *testing.T, handler Handler) (net.Conn, net.Conn) {
	t.Helper()
	client, peer := net.Pipe()
	t.Cleanup(func() { client.Close() })
	serveStream(t, peer, handler)
	return client, peer
}

func serveStream(t *testing.T, peer net.Conn, handler Handler) {
	t.Helper()
	s := NewServer()
	s.Handle("stream", handler)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.serve(peer, peercred.Process{})
	}()
	t.Cleanup(func() {
		s.Close()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("control server did not stop")
		}
	})
}

func TestStreamTerminalErrorInterruptsConsumer(t *testing.T) {
	want := &Error{Msg: "流式输出接收端 30 秒未确认，已取消", Code: CodeFailed, Details: json.RawMessage(`{"seq":1}`)}
	conn, _ := streamConn(t, func(ctx context.Context, req Request) (any, error) {
		// Expire the ACK wait via Emit's context instead of waiting 30 seconds.
		emitCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		if err := Emit(emitCtx, "stdout", []byte("blocked")); !errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("expected ACK timeout, got %v", err)
		}
		return nil, want
	})

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	err := callStream(ctx, conn, "stream", nil, nil, func(ctx context.Context, c Chunk) error {
		<-ctx.Done()
		close(stopped)
		return ctx.Err()
	})
	var got *Error
	if !errors.As(err, &got) || got.Msg != want.Msg || got.Code != want.Code || string(got.Details) != string(want.Details) {
		t.Fatalf("lost server error: %#v", err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("client returned before consumer stopped")
	}
}

// Hold the first Write open until cancellation is setting its deadline. Let
// that deadline land before the final Write, even if the server races ahead.
type delayedStreamDeadline struct {
	net.Conn
	started, applied chan struct{}
}

func (c *delayedStreamDeadline) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"chunk"`)) {
		n, err := c.Conn.Write(p)
		select {
		case <-c.started:
		case <-time.After(time.Second):
			return n, errors.New("chunk write was not interrupted")
		}
		return n, err
	}
	select {
	case <-c.applied:
		return c.Conn.Write(p)
	case <-time.After(time.Second):
		return 0, errors.New("chunk deadline was not set")
	}
}

func (c *delayedStreamDeadline) SetWriteDeadline(d time.Time) error {
	if !d.IsZero() && d.Before(time.Now()) {
		close(c.started)
		time.Sleep(25 * time.Millisecond)
		defer close(c.applied)
	}
	return c.Conn.SetWriteDeadline(d)
}

func TestStreamInterruptedWritePreservesFinalReply(t *testing.T) {
	client, peer := net.Pipe()
	abort := make(chan context.CancelFunc, 1)
	delayed := &delayedStreamDeadline{peer, make(chan struct{}), make(chan struct{})}
	serveStream(t, delayed, func(ctx context.Context, _ Request) (any, error) {
		output, cancel := context.WithCancel(ctx)
		defer cancel()
		abort <- cancel
		if err := Emit(output, "stdout", []byte("test")); !errors.Is(err, context.Canceled) {
			return nil, fmt.Errorf("expected interruption, got %v", err)
		}
		return nil, &Error{Msg: "host stopped", Code: CodeDisconnected}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := callStream(ctx, client, "stream", nil, nil, func(ctx context.Context, _ Chunk) error {
		(<-abort)()
		<-ctx.Done()
		return ctx.Err()
	})
	if ExitCode(err) != CodeDisconnected || err.Error() != "host stopped" {
		t.Fatalf("final response lost to stale deadline: %v", err)
	}
}

func TestStreamAckAfterConsumerReturns(t *testing.T) {
	acked := make(chan struct{})
	conn, _ := streamConn(t, func(ctx context.Context, req Request) (any, error) {
		if err := Emit(ctx, "stderr", []byte{0xff}); err != nil {
			return nil, err
		}
		close(acked)
		return "done", nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var result string
	err := callStream(ctx, conn, "stream", nil, &result, func(ctx context.Context, c Chunk) error {
		if c.Seq != 1 || c.Stream != "stderr" || len(c.Data) != 1 || c.Data[0] != 0xff {
			return fmt.Errorf("unexpected chunk: %+v", c)
		}
		select {
		case <-acked:
			return errors.New("premature ACK")
		case <-time.After(50 * time.Millisecond):
			return nil
		}
	})
	if err != nil || result != "done" {
		t.Fatalf("result = %q, err = %v", result, err)
	}
}

func TestStreamCancellationStopsBothSides(t *testing.T) {
	for _, cause := range []string{"no consumer", "output error", "caller canceled", "server disconnected"} {
		t.Run(cause, func(t *testing.T) {
			emitted := make(chan error, 1)
			conn, peer := streamConn(t, func(ctx context.Context, req Request) (any, error) {
				err := Emit(ctx, "stdout", []byte("data"))
				emitted <- err
				return nil, err
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			writeErr := errors.New("write failed")
			consume := func(ctx context.Context, c Chunk) error {
				switch cause {
				case "output error":
					return writeErr
				case "caller canceled":
					cancel()
				case "server disconnected":
					peer.Close()
				}
				<-ctx.Done()
				return ctx.Err()
			}
			if cause == "no consumer" {
				consume = nil
			}
			err := callStream(ctx, conn, "stream", nil, nil, consume)
			switch cause {
			case "no consumer":
				if err == nil || !strings.Contains(err.Error(), "需要流式输出接收端") {
					t.Fatalf("missing consumer: %v", err)
				}
			case "output error":
				if !errors.Is(err, writeErr) {
					t.Fatalf("lost output error: %v", err)
				}
			case "caller canceled":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("lost caller cancellation: %v", err)
				}
			case "server disconnected":
				if ExitCode(err) != CodeDisconnected {
					t.Fatalf("lost disconnect: %v", err)
				}
			}
			select {
			case err := <-emitted:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Emit = %v, want cancellation without ACK", err)
				}
			case <-time.After(time.Second):
				t.Fatal("server still waiting for ACK")
			}
		})
	}
}

// A write deadline can fire before the client reads any of the chunk.
// The response must still carry the host's error on a clean frame boundary.
func TestStreamTimedOutChunkPreservesHostError(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(fmt.Sprintf("partial=%t", partial), func(t *testing.T) {
			client, peer := net.Pipe()
			conn := &timeoutChunkConn{Conn: peer, partial: partial}
			serveStream(t, conn, func(ctx context.Context, req Request) (any, error) {
				if err := Emit(ctx, "stdout", []byte("data")); !errors.Is(err, context.DeadlineExceeded) {
					return nil, fmt.Errorf("expected chunk write timeout, got %v", err)
				}
				return nil, &Error{Msg: "host timeout", Code: CodeFailed}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			err := callStream(ctx, client, "stream", nil, nil, nil)
			if partial {
				if err == nil || strings.Contains(err.Error(), "host timeout") {
					t.Fatalf("final reply appended to partial frame: %v", err)
				}
			} else if ExitCode(err) != CodeFailed || err.Error() != "host timeout" {
				t.Fatalf("lost terminal error: %v", err)
			}
		})
	}
}

type timeoutChunkConn struct {
	net.Conn
	partial bool
}

func (c *timeoutChunkConn) Write(p []byte) (int, error) {
	if !bytes.Contains(p, []byte(`"chunk"`)) {
		return c.Conn.Write(p)
	}
	if c.partial {
		n, _ := c.Conn.Write(p[:1])
		return n, context.DeadlineExceeded
	}
	return 0, context.DeadlineExceeded
}
