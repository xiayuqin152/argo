package main

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/channel"
	"loom/internal/control"
)

func TestChannelUsageKeepsInvokedCLIName(t *testing.T) {
	for _, command := range []string{"argo", "argo-cli"} {
		for _, args := range [][]string{{"edit"}, {"close"}, {"unknown"}} {
			err := channelMain(args, command)
			if err == nil || !strings.Contains(err.Error(), command+" channel") {
				t.Fatalf("%s %v: %v", command, args, err)
			}
			if command == "argo-cli" && strings.Contains(err.Error(), "argo channel") {
				t.Fatalf("wrong CLI hint: %v", err)
			}
		}
	}
}

// Regression for cli-browser-and-channel-help-dispatches-rpcs-and-pluck-corrupts-json-values:
// channel subcommand -h/--help must exit 0 without dispatching control RPCs,
// bad flags must exit 2 without dispatching RPCs, and valid close/edit calls
// (including interspersed flags) continue to dispatch properly.
func TestChannelSubcommandHelpDoesNotDispatchRPC(t *testing.T) {
	cliHome(t)
	var rpcCount atomic.Int32
	var lastMethod string
	var lastParams json.RawMessage
	srv := control.NewServer()
	for _, method := range []string{"channel.close", "channel.update", "channel.open", "channel.list"} {
		m := method
		srv.Handle(m, func(ctx context.Context, req control.Request) (any, error) {
			rpcCount.Add(1)
			lastMethod = m
			lastParams = req.Params
			if m == "channel.list" {
				return map[string]any{"channels": []channel.Info{}}, nil
			}
			return channel.Info{Spec: channel.Spec{Name: "mychan", Kind: channel.ToMac, Port: 8080}, State: "open"}, nil
		})
	}
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Listen(socket); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })

	helpCases := [][]string{
		{"close", "--help"},
		{"close", "-h"},
		{"close", "mychan", "--help"},
		{"close", "mychan", "-h"},
		{"edit", "--help"},
		{"edit", "-h"},
		{"edit", "mychan", "--help"},
		{"edit", "--to-mac", "8080", "--help"},
		{"open", "--help"},
		{"open", "-h"},
		{"list", "--help"},
		{"list", "-h"},
	}
	for _, command := range []string{"argo", "argo-cli"} {
		for _, args := range helpCases {
			out, err := capture(t, func() error { return channelMain(args, command) })
			if code := commandExitCode(err); code != 0 {
				t.Errorf("%s channel %v: exit %d (err %v), want 0", command, args, code, err)
			}
			if args[0] == "close" && !strings.Contains(out, command+" channel close") {
				t.Errorf("%s channel %v: stdout lacked help text: %q", command, args, out)
			}
		}
	}
	if rpcCount.Load() != 0 {
		t.Fatalf("channel subcommand help dispatched %d live RPCs, want 0", rpcCount.Load())
	}

	for _, args := range [][]string{
		{"close", "--no-such-flag"},
		{"edit", "--no-such-flag"},
		{"nope", "--help"},
		{"edit", "--to-mac", "8080"},
	} {
		out, err := capture(t, func() error { return channelMain(args, "argo") })
		if code := commandExitCode(err); code != control.CodeUsage {
			t.Errorf("argo channel %v: exit %d (err %v), want %d", args, code, err, control.CodeUsage)
		}
		if out != "" {
			t.Errorf("argo channel %v: bad flag polluted stdout: %q", args, out)
		}
	}
	if rpcCount.Load() != 0 {
		t.Fatalf("channel invalid flags dispatched %d RPCs, want 0", rpcCount.Load())
	}

	// Valid close (including after "--") and interspersed edit still dispatch properly.
	if _, err := capture(t, func() error { return channelMain([]string{"close", "--", "mychan"}, "argo") }); err != nil {
		t.Fatalf("channel close -- mychan: %v", err)
	}
	if lastMethod != "channel.close" || !strings.Contains(string(lastParams), `"name":"mychan"`) {
		t.Fatalf("close RPC = %s %s", lastMethod, lastParams)
	}
	if _, err := capture(t, func() error { return channelMain([]string{"edit", "--to-mac", "8080", "mychan"}, "argo") }); err != nil {
		t.Fatalf("channel edit --to-mac 8080 mychan: %v", err)
	}
	if lastMethod != "channel.update" || !strings.Contains(string(lastParams), `"name":"mychan"`) || !strings.Contains(string(lastParams), `"toMac":8080`) {
		t.Fatalf("edit RPC = %s %s", lastMethod, lastParams)
	}
}
