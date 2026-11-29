package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/argocli"
	"loom/internal/control"
)

// Public parser and control transport, using the existing private-socket
// fixture. No daemon, native CLI or real session is started.
func TestCodexContextCLITransport(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	c := control.NewServer()
	defer c.Close()
	requests := make(chan argocli.Request, 1)
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		requests <- p
		var typed struct {
			Context model.CodexContextUpdate `json:"codexContext"`
		}
		if err := json.Unmarshal(p.Body, &typed); err != nil {
			return argocli.Response{Status: 400, Body: json.RawMessage(`{"error":"invalid token integer"}`)}, nil
		}
		return argocli.Response{Status: 200, Body: json.RawMessage(`{"ok":true}`)}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	commands := [][]string{{"agent", "create"}, {"agent", "restart", "run"}, {"session", "resume", "session"}}
	for _, method := range []string{"flag", "data", "file"} {
		for i, tc := range []struct {
			value string
			bad   bool
		}{
			{`{"windowTokens":1200,"autoCompactTokens":900}`, false},
			{`{"autoCompactTokens":1}`, false}, {`null`, false},
			{`{"windowTokens":9007199254740991}`, false},
			{`{"windowTokens":1.00000000000000001}`, true},
			{`{"windowTokens":9007199254740990.5}`, true},
			{`{"windowTokens":9007199254740992}`, true}, {`{"windowTokens":0}`, true},
		} {
			t.Run(method+tc.value, func(t *testing.T) {
				args := append([]string(nil), commands[i%len(commands)]...)
				var stdin io.Reader
				if method == "flag" {
					if i%len(commands) != 1 {
						args = append(args, "--workspace", "w")
					}
					args = append(args, "--codex-context", tc.value)
				} else {
					body := `{"ws":"w","codexContext":` + tc.value + `}`
					if method == "file" {
						args = append(args, "--file", "-")
						stdin = strings.NewReader(body)
					} else {
						args = append(args, "--data", body)
					}
				}
				err := argoCLI(args, stdin, io.Discard, io.Discard)
				if (err != nil) != tc.bad {
					t.Fatalf("args %q: %v", args, err)
				}
				if len(requests) != 1 {
					t.Fatal("expected one private request")
				}
				got := <-requests
				var exact map[string]json.RawMessage
				if err := json.Unmarshal(got.Body, &exact); err != nil || string(exact["codexContext"]) != tc.value {
					t.Fatalf("JSON precision/presence changed: %s %v", got.Body, err)
				}
			})
		}
	}
}
