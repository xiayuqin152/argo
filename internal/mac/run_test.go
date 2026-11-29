package mac

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"loom/internal/control"
)

func TestRunCreditStreamsAndDoesNotBlockOtherCalls(t *testing.T) {
	e := newEnv(t)
	host := e.host(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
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
func TestRunClientCancelAndBadOutputCancelHost(t *testing.T) {
	for _, bad := range []bool{false, true} {
		t.Run(map[bool]string{false: "client", true: "bad-sequence"}[bad], func(t *testing.T) {
			e := newEnv(t)
			h := e.host(nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- control.CallStream(ctx, "mac.run", map[string]any{"tool": "/bin/echo", "argv": []string{}}, nil, func(control.Chunk) error { return nil })
			}()
			var r request
			select {
			case r = <-h.msgs:
			case <-time.After(time.Second):
				t.Fatal("not sent")
			}
			if bad {
				b, _ := json.Marshal(map[string]any{"type": "run-output", "id": r.ID, "seq": 2, "stream": "stdout", "data": []byte("bad")})
				h.conn.Write(context.Background(), websocket.MessageText, b)
			} else {
				cancel()
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("expected failure")
				}
			case <-time.After(time.Second):
				t.Fatal("CLI hung")
			}
			select {
			case c := <-h.msgs:
				if c.Type != "cancel" || c.ID != r.ID {
					t.Fatalf("cancel %+v", c)
				}
			case <-time.After(time.Second):
				t.Fatal("Mac not cancelled")
			}
		})
	}
}
