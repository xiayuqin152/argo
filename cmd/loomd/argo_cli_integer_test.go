package main

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestArgoCLIIntegerQueries(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	requests := make(chan argocli.Request, 1)
	c := control.NewServer()
	defer c.Close()
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		requests <- p
		return argocli.Response{Status: 200, Body: json.RawMessage(`{"start":9007199254740993,"end":9223372036854775807,"cursor":"opaque:9007199254740993"}`)}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, args []string, method, path, key, want string) {
		t.Helper()
		var out strings.Builder
		if err := argoCLI(args, nil, &out, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		select {
		case p := <-requests:
			u, err := url.Parse(p.Path)
			if err != nil || p.Method != method || u.Path != path {
				t.Fatalf("%v: request %s %s, want %s %s: %v", args, p.Method, p.Path, method, path, err)
			}
			if key != "" && u.Query().Get(key) != want {
				t.Fatalf("%v: %s=%q, want %q", args, key, u.Query().Get(key), want)
			}
			if method == "POST" && string(p.Body) != `{"x":1.25,"y":-2.5}` {
				t.Fatalf("floating-point body changed: %s", p.Body)
			}
		default:
			t.Fatalf("%v: no request", args)
		}
		for _, want := range []string{`"start": 9007199254740993`, `"end": 9223372036854775807`, `"cursor": "opaque:9007199254740993"`} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("response precision lost: %s", out.String())
			}
		}
	}
	for _, group := range []string{"session", "sessions"} {
		for _, cursor := range []string{"before", "after", "around"} {
			for _, value := range []string{"0", "1", "999999", "1000000", "1993308", "9007199254740991", "9007199254740992", "9007199254740993", "9223372036854775807"} {
				t.Run(group+"/"+cursor+"/"+value, func(t *testing.T) {
					check(t, []string{group, "transcript", "s1", "--workspace", "ws1", "--engine", "codex", "--" + cursor, value}, "GET", "/api/sessions/s1/transcript", cursor, value)
				})
			}
		}
	}
	for _, tc := range []struct {
		args             []string
		path, key, value string
	}{
		{[]string{"session", "transcript", "s1", "--ws", "ws1", "--after=+001993308"}, "/api/sessions/s1/transcript", "after", "1993308"},
		{[]string{"session", "transcript", "s1", "--ws", "ws1", "--after=01993308"}, "/api/sessions/s1/transcript", "after", "1993308"},
		{[]string{"session", "transcript", "s1", "--ws", "ws1"}, "/api/sessions/s1/transcript", "after", ""},
		{[]string{"session", "list", "--workspace", "ws1", "--offset", "1000000"}, "/api/sessions/vault", "offset", "1000000"},
		{[]string{"sessions", "search", "--workspace", "ws1", "--q", "needle", "--offset=1000000"}, "/api/sessions/vault", "offset", "1000000"},
		{[]string{"session", "handoff", "s1", "--ws", "ws1", "--from", "9007199254740993"}, "/api/sessions/s1/handoff", "from", "9007199254740993"},
		{[]string{"agent", "handoff", "a1", "--from=9007199254740993"}, "/api/agents/a1/handoff", "from", "9007199254740993"},
		{[]string{"repo", "scan", "--depth", "10", "--limit", "1000", "--timeout-ms", "30000", "--dir-timeout-ms", "1000"}, "/api/repositories/scan", "timeoutMs", "30000"},
		{[]string{"automation", "runs", "a1", "--limit", "200"}, "/api/scheduled/tasks/a1/runs", "limit", "200"},
		{[]string{"timeline", "--workspace", "ws1", "--cursor", "opaque:9007199254740993", "--json"}, "/api/activity", "cursor", "opaque:9007199254740993"},
	} {
		check(t, tc.args, "GET", tc.path, tc.key, tc.value)
	}
	check(t, []string{"simulator", "input", "ws1", "--x", "1.25", "--y", "-2.5"}, "POST", "/api/workspaces/ws1/simulator/input", "", "")
}

func TestArgoCLIInvalidIntegerQueries(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t) // Malformed values must be rejected before opening any socket.
	for _, cursor := range []string{"before", "after", "around"} {
		for _, value := range []string{"", "1.5", "9007199254740992.5", "1e6", "1.993308e+06", "9223372036854775808", "-9223372036854775809", "NaN", "Inf", "0x100000", "1_000_000", " 1993308", "oops"} {
			t.Run(cursor+"/"+value, func(t *testing.T) {
				err := argoCLI([]string{"session", "transcript", "s1", "--workspace", "ws1", "--" + cursor + "=" + value}, nil, io.Discard, io.Discard)
				if commandExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), cursor) || !strings.Contains(err.Error(), "十进制 int64 整数") || !strings.Contains(err.Error(), "argo-cli session transcript --help") {
					t.Fatalf("%s=%q: wanted exit 2 with field/type/help, got %v", cursor, value, err)
				}
			})
		}
	}
}

func TestArgoCLIIntegerQuerySchema(t *testing.T) {
	var out strings.Builder
	if err := argoAgentContext(nil, &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Commands []struct {
			Command string `json:"command"`
			Flags   []struct {
				Name       string `json:"name"`
				Type       string `json:"type"`
				TakesValue bool   `json:"takesValue"`
			} `json:"flags"`
		} `json:"commands"`
	}
	if err := json.Unmarshal([]byte(out.String()), &schema); err != nil {
		t.Fatal(err)
	}
	wants := map[string]bool{"session transcript --before": false, "session transcript --after": false, "session transcript --around": false, "session list --offset": false, "session list --limit": false, "project scan --timeout-ms": false, "agent handoff --from": false, "session handoff --from": false, "simulator input --x": false}
	for _, cmd := range schema.Commands {
		for _, f := range cmd.Flags {
			key := cmd.Command + " " + f.Name
			if _, ok := wants[key]; ok {
				if f.Type != "number" || !f.TakesValue {
					t.Errorf("%s: type=%s takesValue=%v", key, f.Type, f.TakesValue)
				}
				wants[key] = true
			}
		}
	}
	for key, found := range wants {
		if !found {
			t.Errorf("missing %s", key)
		}
	}
}
