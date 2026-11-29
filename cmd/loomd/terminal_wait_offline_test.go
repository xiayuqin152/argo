package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/control"
	"loom/internal/server"
)

func TestTerminalWaitTimeoutPrecisionOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	c := control.NewServer()
	defer c.Close()
	var calls atomic.Int32
	c.Handle("terminal.wait", func(context.Context, control.Request) (any, error) {
		calls.Add(1)
		return server.TerminalWaitResult{ID: "fixture", Reason: "timeout"}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		name string
		run  func([]string) error
	}{
		{"argo terminal", func(args []string) error { return terminalRun(args, io.Discard, io.Discard) }},
		{"argo-cli terminal", func(args []string) error {
			return argoCLI(append([]string{"terminal"}, args...), strings.NewReader(""), io.Discard, io.Discard)
		}},
	} {
		for _, timeout := range []string{"1ns", "500us", "999us", "0.1ns", "-0.1ns"} {
			err := entry.run([]string{"wait", "fixture", "--for", "exit", "--timeout", timeout})
			if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "1ms") {
				t.Errorf("%s --timeout %s: exit %d err %v, want usage with 1ms minimum", entry.name, timeout, control.ExitCode(err), err)
			}
		}
	}
	if calls.Load() != 0 {
		t.Errorf("sub-millisecond waits reached the server %d times; timeoutMs=0 selects its 100s default", calls.Load())
	}
}

func TestTerminalWaitZeroAndBoundaryOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	c := control.NewServer()
	defer c.Close()
	requests := make(chan server.TerminalWaitParams, 1)
	c.Handle("terminal.wait", func(_ context.Context, req control.Request) (any, error) {
		var p server.TerminalWaitParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		requests <- p
		return server.TerminalWaitResult{ID: "fixture", Met: true, Reason: "exit", State: "exited"}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		name string
		run  func([]string) error
	}{
		{"argo terminal", func(args []string) error { return terminalRun(args, io.Discard, io.Discard) }},
		{"argo-cli terminal", func(args []string) error {
			return argoCLI(append([]string{"terminal"}, args...), strings.NewReader(""), io.Discard, io.Discard)
		}},
	} {
		for _, tc := range []struct {
			value string
			ms    int64
		}{
			{"", 0}, {"0", 0}, {"-0", 0}, {"+000", 0}, {"0s", 0},
			{"-0.0ns", 0}, {"+0h0m0.000s", 0}, {"0µs", 0}, {"0μs", 0},
			{"1ms", 1}, {"0.001s", 1}, {"30m", 1800000},
		} {
			args := []string{"wait", "fixture", "--for", "exit", "--json"}
			if tc.value != "" {
				args = append(args, "--timeout", tc.value)
			}
			if err := entry.run(args); err != nil {
				t.Fatalf("%s --timeout %q: %v", entry.name, tc.value, err)
			}
			if p := <-requests; p.ID != "fixture" || p.For != "exit" || p.TimeoutMs != tc.ms {
				t.Errorf("%s --timeout %q: params %+v, want timeoutMs %d", entry.name, tc.value, p, tc.ms)
			}
		}
	}
}

func TestTerminalReadWaitForwardingOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	c := control.NewServer()
	defer c.Close()
	requests := make(chan control.Request, 1)
	for _, method := range []string{"terminal.read", "terminal.wait"} {
		c.Handle(method, func(_ context.Context, req control.Request) (any, error) {
			requests <- req
			return map[string]any{"id": "fixture", "text": "prompt 中文🙂", "lines": 1, "met": true, "reason": "exit"}, nil
		})
	}
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	mark := int64(9)
	for _, tc := range []struct {
		args   []string
		method string
		params any
	}{
		{[]string{"read", "fixture", "--lines", "1", "--since", "9"}, "terminal.read", server.TerminalReadParams{ID: "fixture", Lines: 1, Since: &mark}},
		{[]string{"read", "fixture", "--lines", "2000", "--screen"}, "terminal.read", server.TerminalReadParams{ID: "fixture", Lines: 2000, Screen: true}},
		{[]string{"wait", "fixture", "--for", "exit", "--timeout", "1ms"}, "terminal.wait", server.TerminalWaitParams{ID: "fixture", For: "exit", TimeoutMs: 1}},
		{[]string{"wait", "fixture", "--for", "exit", "--timeout", "30m"}, "terminal.wait", server.TerminalWaitParams{ID: "fixture", For: "exit", TimeoutMs: 1800000}},
		{[]string{"wait", "fixture", "--for", "exit", "--timeout", "0"}, "terminal.wait", server.TerminalWaitParams{ID: "fixture", For: "exit"}},
	} {
		var out strings.Builder
		args := append(append([]string{"terminal"}, tc.args...), "--json")
		if err := argoCLI(args, strings.NewReader(""), &out, io.Discard); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		req := <-requests
		want, err := json.Marshal(tc.params)
		if err != nil {
			t.Fatal(err)
		}
		if req.Method != tc.method || string(req.Params) != string(want) || !json.Valid([]byte(out.String())) {
			t.Errorf("%v: method %s params %s want %s output %s", tc.args, req.Method, req.Params, want, out.String())
		}
	}
}

func TestTerminalReadWaitUsageFeedbackOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	c := control.NewServer()
	defer c.Close()
	// Invalid parameters are rejected before workspace/terminal lookup, so
	// the real handlers can be tested without a PTY or an Argo workspace.
	new(server.Server).RegisterTerminalReadControl(c)
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"read", "fixture", "--lines", "-1"},
		{"read", "fixture", "--lines", "2001"},
		{"read", "fixture", "--screen", "--since", "0"},
		{"wait", "fixture", "--for", "exit", "--timeout", "30m1ms"},
		{"wait", "fixture", "--for", "exit", "--timeout", "-1"},
		{"wait", "fixture", "--for", "exit", "--timeout", "soon"},
	} {
		err := argoCLI(append([]string{"terminal"}, args...), strings.NewReader(""), io.Discard, io.Discard)
		if control.ExitCode(err) != control.CodeUsage {
			t.Errorf("%v: exit %d err %v, want usage", args, control.ExitCode(err), err)
		}
	}
}
