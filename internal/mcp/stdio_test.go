package mcp

import (
	"bufio"
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

// When the client closes stdin it cannot receive a reply; the server must
// cancel in-flight tool calls (browser authorization waits, long commands)
// instead of keeping the child process alive until its timeout.
func TestServeCancelsInflightCallsWhenInputEnds(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	s := &Server{
		Name:  "test",
		Tools: func() []map[string]any { return nil },
		Call: func(ctx context.Context, name string, args map[string]any) map[string]any {
			close(started)
			select {
			case <-ctx.Done():
				close(canceled)
			case <-time.After(5 * time.Second):
			}
			return TextResult("late", true)
		},
	}
	in := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x"}}` + "\n")
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), in, io.Discard) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("tool call did not start")
	}
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Serve waited for an in-flight call after stdin ended")
	}
	select {
	case <-canceled:
	default:
		t.Fatal("the in-flight call context was not canceled")
	}
}

// A notifications/cancelled notification cancels the matching in-flight
// tool call (browser grant waits and slow phone operations use this).
func TestServeCancelsCallByNotification(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	s := &Server{
		Name:  "test",
		Tools: func() []map[string]any { return nil },
		Call: func(ctx context.Context, name string, args map[string]any) map[string]any {
			close(started)
			<-ctx.Done()
			close(canceled)
			return TextResult("cancelled", true)
		},
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inW.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outR.Close()
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR, outW) }()
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"x"}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("tool call did not start")
	}
	// An unrelated id must not cancel it.
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":99}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
		t.Fatal("cancel for another request id reached the call")
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("notifications/cancelled did not cancel the call")
	}
	line, err := bufio.NewReader(outR).ReadString('\n')
	if err != nil || !strings.Contains(line, `"isError":true`) {
		t.Fatalf("reply: %q %v", line, err)
	}
	inW.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit after stdin closed")
	}
}

// A canceled context must stop a Serve that is blocked reading stdin (the
// browser MCP process gets SIGTERM from the agent), not only in-flight calls.
func TestServeStopsBlockedReadWhenContextIsCanceled(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- (&Server{Name: "test", Tools: func() []map[string]any { return nil }, Call: func(context.Context, string, map[string]any) map[string]any { return nil }}).Serve(ctx, r, io.Discard)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Serve stayed blocked on stdin after its context was canceled")
	}
}

// F-P6: two in-flight calls may share an id (a protocol violation, but seen
// with broken clients). The first finishing must not delete the second's
// cancellation entry, and a cancel must reach both.
func TestServeCancelsAllDuplicateInflightIDs(t *testing.T) {
	fastRelease := make(chan struct{})
	slowStarted := make(chan struct{})
	slowCanceled := make(chan struct{})
	s := &Server{
		Name:  "test",
		Tools: func() []map[string]any { return nil },
		Call: func(ctx context.Context, name string, args map[string]any) map[string]any {
			switch name {
			case "fast":
				<-fastRelease
				return TextResult("fast", false)
			case "slow":
				close(slowStarted)
				select {
				case <-ctx.Done():
					close(slowCanceled)
				case <-time.After(5 * time.Second):
				}
				return TextResult("slow", true)
			}
			return TextResult("?", true)
		},
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inW.Close()
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer outR.Close()
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR, outW) }()
	write := func(line string) {
		t.Helper()
		if _, err := io.WriteString(inW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"fast"}}`)
	write(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow"}}`)
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow duplicate did not start")
	}
	close(fastRelease)
	line, err := bufio.NewReader(outR).ReadString('\n')
	if err != nil || !strings.Contains(line, "fast") {
		t.Fatalf("fast reply: %q %v", line, err)
	}
	time.Sleep(100 * time.Millisecond) // let the fast handler's defer run
	write(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	select {
	case <-slowCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("duplicate id was not cancellable after the first call finished")
	}
	inW.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit")
	}
}

// F-P6: JSON-RPC string ids round-trip through the cancellation table.
func TestServeCancelsStringID(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})
	s := &Server{
		Name:  "test",
		Tools: func() []map[string]any { return nil },
		Call: func(ctx context.Context, name string, args map[string]any) map[string]any {
			close(started)
			select {
			case <-ctx.Done():
				close(canceled)
			case <-time.After(5 * time.Second):
			}
			return TextResult("late", true)
		},
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer inW.Close()
	done := make(chan error, 1)
	go func() { done <- s.Serve(context.Background(), inR, io.Discard) }()
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":"abc","method":"tools/call","params":{"name":"x"}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("string-id call did not start")
	}
	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"abc"}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("string requestId did not cancel the call")
	}
	inW.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Serve did not exit")
	}
}

// OnInitialize runs once per initialize, after its reply is written, and not
// for other requests or a failed initialize.
func TestOnInitializeRunsAfterTheInitializeReply(t *testing.T) {
	var out strings.Builder
	var seen []string
	s := &Server{Name: "test", Tools: func() []map[string]any { return nil },
		Call:         func(context.Context, string, map[string]any) map[string]any { return TextResult("", false) },
		OnInitialize: func() { seen = append(seen, out.String()) }}
	in := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}` + "\n"
	if err := s.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || !strings.Contains(seen[0], `"serverInfo"`) {
		t.Fatalf("OnInitialize calls %q", seen)
	}
	seen, out = nil, strings.Builder{}
	in = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}` + "\n" + `{"jsonrpc":"2.0","id":3,"method":"ping"}` + "\n"
	if err := s.Serve(context.Background(), strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 0 {
		t.Fatalf("OnInitialize ran for other requests: %d", len(seen))
	}
}
