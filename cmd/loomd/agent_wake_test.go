package main

import (
	"context"
	"encoding/json"
	"flag"
	"io"
	"strings"
	"testing"
	"time"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestWakeTime(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.FixedZone("PRC", 8*3600))
	for _, tc := range []struct {
		in, at  string
		minutes int
		bad     bool
	}{
		{"30m", "", 30, false}, {"", "2026-11-11T04:30:00Z", 30, false}, {"", "2026-11-11T12:30", 30, false},
		{"", "", 0, true}, {"30m", "2026-11-11T12:30", 0, true}, {"-1s", "", 0, true}, {"0m", "", 0, true}, {"169h", "", 0, true}, {"wat", "", 0, true}, {"", "2026-11-11T11:00", 0, true},
	} {
		t.Run(tc.in+tc.at, func(t *testing.T) {
			got, err := wakeTime(tc.in, tc.at, now)
			if (err != nil) != tc.bad {
				t.Fatalf("%s %s: %s %v", tc.in, tc.at, got, err)
			}
			if !tc.bad && !got.Equal(now.Add(time.Duration(tc.minutes)*time.Minute)) {
				t.Fatalf("got %s", got)
			}
		})
	}
}

func TestWakeManagedListResolvesOwnTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	c := control.NewServer()
	defer c.Close()
	c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
		return map[string]string{"run": "own-run"}, nil
	})
	seen := make(chan string, 8)
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		seen <- p.Method + " " + p.Path
		body := map[string]string{
			"/api/agents/own-run":               `{"terminal":"own-terminal"}`,
			"/api/agents/own-run/queue":         `{"items":[],"later":[]}`,
			"/api/terminals/own-terminal/wakes": `{"items":[{"id":"cw-1","source":"condition","status":"observing"}]}`,
		}[p.Path]
		return argocli.Response{Status: 200, Body: json.RawMessage(body)}, nil
	})
	path, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(path); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := argoAgentWake([]string{"list"}, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var list struct{ Conditions []struct{ ID string } }
	if err := json.Unmarshal([]byte(out.String()), &list); err != nil || len(list.Conditions) != 1 || list.Conditions[0].ID != "cw-1" {
		t.Fatalf("managed conditions missing: %s %v", out.String(), err)
	}
	for _, want := range []string{"GET /api/agents/own-run", "GET /api/agents/own-run/queue", "GET /api/terminals/own-terminal/wakes"} {
		if got := <-seen; got != want {
			t.Fatalf("requested %s, want %s", got, want)
		}
	}
}

func TestAgentDeferredHelp(t *testing.T) {
	for _, args := range [][]string{{"agent", "wake", "--help"}, {"agent", "queue", "--help"}, {"agent", "queue", "add", "--help"}} {
		var out, errout strings.Builder
		if err := argoCLI(args, strings.NewReader(""), &out, &errout); err != nil && err != flag.ErrHelp {
			t.Fatalf("%v: %v %s", args, err, errout.String())
		}
		if !strings.Contains(out.String(), "argo agent") {
			t.Fatalf("missing help %v: %s", args, out.String())
		}
	}
	for _, args := range [][]string{{"--in", "1m", "--at", "2030-01-01T00:00:00Z", "x"}, {"--in", "-1s", "x"}, {"--until", "true", "x"}, {"cancel"}} {
		if err := argoAgentWake(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("invalid wake admitted: %v", args)
		}
	}
}

func TestWakeConditionArgs(t *testing.T) {
	for _, tc := range []struct {
		spec, max string
		ok        bool
	}{{"terminal:t1 exit", "1s", true}, {"terminal:t1 idle", "7d", true}, {"terminal:t1 idle", "168h", true}, {"terminal:t1 idle", "", false}, {"terminal:t1 idle", "999ms", false}, {"terminal:t1 exit", "169h", false}, {"terminal:t1 exit", "8d", false}, {"terminal:host:t1 idle", "2h", false}, {"terminal:t1 shell:true", "2h", false}, {"terminal:t1 text:ready", "2h", true}, {"terminal:t1 text:partition registered", "2h", true}, {"terminal:t1 text:", "2h", false}, {"terminal:t1 text", "2h", false}, {"terminal:t1 text:(?=x)", "2h", false}, {"terminal:t1 text:" + strings.Repeat("x", 1025), "2h", false}} {
		got, err := wakeConditionArgs(tc.spec, tc.max)
		if (err == nil) != tc.ok {
			t.Fatalf("%+v: %v %v", tc, got, err)
		}
	}
	for _, args := range [][]string{{"--when", "terminal:t1 idle", "--in", "1m", "--max", "2h", "x"}, {"--max", "2h", "--in", "1m", "x"}, {"--when", "terminal:t1 idle", "x"}, {"list", "--max", "2h"}, {"--when", "terminal:t1 text:ready", "--max", "2h", "--since", "0", "x"}} {
		if err := argoAgentWake(args, io.Discard, io.Discard); err == nil {
			t.Fatalf("invalid flags accepted: %v", args)
		}
	}
	var out strings.Builder
	if err := argoAgentWake([]string{"--help"}, &out, io.Discard); err != flag.ErrHelp {
		t.Fatal(err)
	}
	got, err := wakeConditionArgs("terminal:t1 text:partition registered ", "2h")
	if err != nil || got["pattern"] != "partition registered " || got["kind"] != "text" {
		t.Fatalf("regex whitespace changed: %v %v", got, err)
	}
	for _, want := range []string{"--when", "--max", "1s–7d", "sleep", "text:<RE2>", "--since"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("help missing %q", want)
		}
	}
}

func TestWakeExternalTimingBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	privateDirs(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	c := control.NewServer()
	defer c.Close()
	c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
		return map[string]any{"external": map[string]any{"engine": "claude", "session": "native-id", "workspace": "fixture-ws", "expected": map[string]any{"native": "fixture-native"}}}, nil
	})
	requests := make(chan argocli.Request, 4)
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		requests <- p
		return argocli.Response{Status: 200, Body: json.RawMessage(`{"status":"pending"}`)}, nil
	})
	path, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(path); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		deny bool
	}{
		{"condition", []string{"--when", "terminal:t1 idle", "--max", "2h", "message"}, true},
		{"relative", []string{"--in", "1h", "message"}, false},
		{"absolute", []string{"--at", time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "message"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := argoAgentWake(tc.args, io.Discard, io.Discard)
			if tc.deny {
				if err == nil || commandExitCode(err) != 2 || !strings.Contains(err.Error(), "--when 仅适用于 Argo 终端") || !strings.Contains(err.Error(), "tmux 会话请用 --in/--at") {
					t.Fatalf("external condition must have a clear usage refusal: %v", err)
				}
				select {
				case p := <-requests:
					t.Fatalf("refused condition sent a request: %s %s", p.Method, p.Path)
				default:
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case p := <-requests:
				if p.Method != "POST" || p.Path != "/api/sessions/native-id/wakes?engine=claude&ws=fixture-ws" {
					t.Fatalf("timed tmux wake route: %s %s", p.Method, p.Path)
				}
				var body struct {
					Text      string
					NotBefore time.Time
					Expected  json.RawMessage
					Condition json.RawMessage
				}
				if err := json.Unmarshal(p.Body, &body); err != nil || body.Text != "message" || body.NotBefore.IsZero() || len(body.Expected) == 0 || len(body.Condition) != 0 {
					t.Fatalf("timed wake lost its schedule or identity: %s %v", p.Body, err)
				}
			default:
				t.Fatal("timed tmux wake was not posted")
			}
		})
	}
	for _, word := range []string{"--when 仅适用于 Argo 终端", "tmux 会话请用 --in/--at"} {
		if !strings.Contains(agentWakeHelp, word) {
			t.Fatalf("help missing native timing boundary: %q", word)
		}
	}
}
