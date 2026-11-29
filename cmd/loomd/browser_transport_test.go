package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"loom/internal/browser"
	"loom/internal/control"
)

// Exercise the actual private Unix control transport, without a real Argo host
// or a long wall-clock wait. CLI and stdio MCP use the same browserCall adapter.
func TestBrowserNavigationTransport(t *testing.T) {
	cliHome(t)
	calls := make(chan browser.Params, 3)
	cancelled := make(chan struct{})
	srv := control.NewServer()
	srv.Handle(browser.Method, func(ctx context.Context, request control.Request) (any, error) {
		var p browser.Params
		if err := json.Unmarshal(request.Params, &p); err != nil {
			return nil, err
		}
		calls <- p
		if p.Tab == "t9" {
			<-ctx.Done()
			close(cancelled)
			return nil, ctx.Err()
		}
		return map[string]any{"tab": map[string]any{"id": "t1", "url": "https://a.test/"}}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	output, err := capture(t, func() error {
		return browserCommand([]string{"open", "https://a.test/", "--timeout", "585000"})
	})
	if err != nil || !strings.Contains(output, "t1") {
		t.Fatalf("CLI transport: %q %v", output, err)
	}
	cliParams := <-calls
	if cliParams.GrantWaitMS != 60000 || !strings.Contains(string(cliParams.Args), `"timeout":585000`) {
		t.Fatalf("CLI changed command payload: %+v", cliParams)
	}

	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	m := &browser.MCP{Call: browserCall, GrantWait: time.Minute}
	done := make(chan error, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		err := m.Serve(ctx, inR, outW)
		outW.Close()
		done <- err
	}()
	t.Cleanup(func() {
		// Also release a blocked pipe read/write if an earlier assertion fails.
		stop()
		inW.Close()
		inR.Close()
		outR.Close()
		outW.Close()
		select {
		case <-finished:
		case <-time.After(time.Second):
			t.Error("MCP fixture goroutine did not finish")
		}
	})
	if _, err := fmt.Fprintln(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"browser_open","arguments":{"url":"https://a.test/","timeout":585000}}}`); err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	decodeErr := json.NewDecoder(outR).Decode(&reply)
	inW.Close()
	serveErr := <-done
	outR.Close()
	if decodeErr != nil || serveErr != nil || reply.Result.IsError || len(reply.Result.Content) == 0 || !strings.Contains(reply.Result.Content[0].Text, "t1") {
		t.Fatalf("MCP transport: %+v decode=%v serve=%v", reply, decodeErr, serveErr)
	}
	mcpParams := <-calls
	if mcpParams.GrantWaitMS != cliParams.GrantWaitMS || string(mcpParams.Args) != string(cliParams.Args) {
		t.Fatalf("MCP/CLI transport payload differs: %+v / %+v", mcpParams, cliParams)
	}

	short, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	deadline, _ := short.Deadline()
	cliParams.Tab = "t9"
	_, err = browserCall(short, cliParams)
	var timeout net.Error
	// control sets the socket to this same deadline. Its read can time out
	// before the context timer publishes Err(), so either timeout is valid.
	if !errors.Is(err, context.DeadlineExceeded) && !(errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatalf("shorter caller deadline was lost: %v", err)
	}
	if time.Now().Before(deadline) {
		t.Fatal("transport timed out before the caller deadline")
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("caller deadline did not cancel the control handler")
	}
}
