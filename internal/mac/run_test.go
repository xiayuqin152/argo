package mac

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"loom/internal/control"
)

func runHostIO(t *testing.T, ctx context.Context, host *fakeHost) (func() request, func(map[string]any)) {
	t.Helper()
	read := func() request {
		t.Helper()
		select {
		case r := <-host.msgs:
			return r
		case <-ctx.Done():
			t.Fatal("host message timeout")
			return request{}
		}
	}
	send := func(m map[string]any) {
		t.Helper()
		b, _ := json.Marshal(m)
		if err := host.conn.Write(ctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
	}
	return read, send
}

func TestRunCreditStreamsAndDoesNotBlockOtherCalls(t *testing.T) {
	e := newEnv(t)
	host := e.host(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	read, send := runHostIO(t, ctx, host)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var chunks []control.Chunk
	done := make(chan error, 1)
	go func() {
		var rep Reply
		err := control.CallStream(ctx, "mac.run", map[string]any{"tool": "/usr/bin/xcrun", "argv": []string{"simctl"}, "timeoutMs": 1000}, &rep, func(c control.Chunk) error {
			chunks = append(chunks, c)
			if len(chunks) == 1 {
				close(entered)
				<-release
			}
			return nil
		})
		if err == nil && string(rep.Result) != `{"exitCode":7}` {
			t.Errorf("result %s", rep.Result)
		}
		done <- err
	}()
	r := read()
	send(map[string]any{"type": "run-output", "id": r.ID, "seq": 1, "stream": "stdout", "data": []byte("hello")})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("no streaming output")
	}
	// While this consumer is applying backpressure, the shared Mac read loop
	// must continue serving another request.
	appsDone := make(chan error, 1)
	go func() { _, err := e.hub.Do(ctx, Caller{}, "apps", nil); appsDone <- err }()
	apps := read()
	if apps.Op != "apps" {
		t.Fatalf("unexpected message under backpressure: %+v", apps)
	}
	send(map[string]any{"id": apps.ID, "result": map[string]any{"apps": []any{}}})
	if err := <-appsDone; err != nil {
		t.Fatal(err)
	}
	releaseOnce.Do(func() { close(release) })
	ack := read()
	if ack.Type != "run-ack" || ack.ID != r.ID {
		t.Fatalf("ack %+v", ack)
	}
	send(map[string]any{"type": "run-output", "id": r.ID, "seq": 2, "stream": "stderr", "data": []byte("err")})
	if ack := read(); ack.Type != "run-ack" {
		t.Fatalf("ack %+v", ack)
	}
	send(map[string]any{"id": r.ID, "result": map[string]int{"exitCode": 7}, "effect": "L0"})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 2 || string(chunks[0].Data) != "hello" || chunks[1].Stream != "stderr" {
		t.Fatalf("%+v", chunks)
	}
}

func TestRunHostEndsWhileOutputBlocked(t *testing.T) {
	for _, tc := range []struct {
		end, message string
		code         int
	}{
		{"timeout", "host timeout", control.CodeFailed},
		{"off", "host off", control.CodeDisconnected},
		{"disconnect", "断开", control.CodeDisconnected},
		{"overflow", "超过接收窗口", control.CodeFailed},
	} {
		t.Run(tc.end, func(t *testing.T) {
			e := newEnv(t)
			h := e.host(nil)
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			read, send := runHostIO(t, ctx, h)
			entered := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				args := map[string]any{"tool": "/bin/echo", "argv": []string{}}
				done <- control.CallStreamContext(ctx, "mac.run", args, nil, func(ctx context.Context, c control.Chunk) error {
					close(entered)
					<-ctx.Done()
					return ctx.Err()
				})
			}()
			id := read().ID
			output := func(seq int) {
				send(map[string]any{"id": id, "type": "run-output", "seq": seq, "stream": "stderr", "data": []byte("blocked")})
			}
			output(1)
			select {
			case <-entered:
			case <-ctx.Done():
				t.Fatal("output never arrived")
			}
			switch tc.end {
			case "disconnect":
				h.conn.CloseNow()
			case "overflow":
				// A misbehaving host ignores credit and exceeds the four queued replies.
				for seq := 2; seq <= 6; seq++ {
					output(seq)
				}
			default:
				send(map[string]any{"id": id, "code": tc.end, "error": tc.message})
			}
			select {
			case err := <-done:
				if control.ExitCode(err) != tc.code || !strings.Contains(err.Error(), tc.message) {
					t.Fatalf("lost host %s: %v", tc.end, err)
				}
			case <-time.After(time.Second):
				t.Fatal("host ended but control is still waiting for output ACK")
			}
			if tc.end == "overflow" {
				if r := read(); r.Type != "cancel" || r.ID != id {
					t.Fatalf("expected cancel without ACK, got %+v", r)
				}
			}
		})
	}
}

func TestRunClientCancelAndBadOutputCancelHost(t *testing.T) {
	for _, cause := range []string{"client", "bad-sequence", "write-error", "blocked-output"} {
		t.Run(cause, func(t *testing.T) {
			e := newEnv(t)
			h := e.host(nil)
			ctx, finish := context.WithTimeout(t.Context(), 3*time.Second)
			defer finish()
			read, send := runHostIO(t, ctx, h)
			callCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			entered := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				args := map[string]any{"tool": "/bin/echo", "argv": []string{}}
				done <- control.CallStreamContext(callCtx, "mac.run", args, nil, func(ctx context.Context, c control.Chunk) error {
					if cause == "write-error" {
						return io.ErrClosedPipe
					}
					close(entered)
					<-ctx.Done()
					return ctx.Err()
				})
			}()
			id := read().ID
			if cause == "client" {
				cancel()
			} else {
				seq := 1
				if cause == "bad-sequence" {
					seq = 2
				}
				send(map[string]any{"type": "run-output", "id": id, "seq": seq, "stream": "stdout", "data": []byte("output")})
				if cause == "blocked-output" {
					select {
					case <-entered:
						cancel()
					case <-ctx.Done():
						t.Fatal("output never arrived")
					}
				}
			}
			select {
			case err := <-done:
				switch cause {
				case "bad-sequence":
					if err == nil || !strings.Contains(err.Error(), "序号") {
						t.Fatalf("bad sequence: %v", err)
					}
				case "write-error":
					if !errors.Is(err, io.ErrClosedPipe) {
						t.Fatalf("lost write error: %v", err)
					}
				default:
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("lost cancellation: %v", err)
					}
				}
			case <-time.After(time.Second):
				t.Fatal("CLI hung")
			}
			if c := read(); c.Type != "cancel" || c.ID != id {
				t.Fatalf("expected cancel without ACK, got %+v", c)
			}
		})
	}
}
