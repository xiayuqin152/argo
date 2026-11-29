package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestArgoCLIContextResponse(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name, response string
		states         [5]string // run, terminal, task, external, workspace
		summary        []string
	}{
		{"managed", `{"run":"r1","terminal":"t1","task":"","workspace":"w1"}`, [5]string{"present", "present", "missing", "missing", "present"}, []string{"已返回 workspace 绑定"}},
		{"terminal", `{"run":"","terminal":"t1","task":"","workspace":"w1"}`, [5]string{"missing", "present", "missing", "missing", "present"}, []string{"已返回 workspace 绑定"}},
		{"external", `{"run":"","terminal":"","task":"","external":{"engine":"codex","session":"s1","workspace":"w1","future":true},"workspace":"w1"}`, [5]string{"missing", "missing", "missing", "present", "present"}, []string{"已返回 workspace 绑定"}},
		{"external empty object", `{"external":{}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"external missing engine", `{"external":{"session":"s1"}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"external missing session", `{"external":{"engine":"codex"}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"external empty engine", `{"external":{"engine":"","session":"s1"}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"external empty session", `{"external":{"engine":"codex","session":""}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"external wrong engine type", `{"external":{"engine":42,"session":"s1"}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"external wrong session type", `{"external":{"engine":"codex","session":false}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"external null identifiers", `{"external":{"engine":null,"session":null}}`, [5]string{"missing", "missing", "missing", "unknown", "missing"}, []string{"原因未知"}},
		{"task only", `{"run":"","terminal":"","task":"task1"}`, [5]string{"missing", "missing", "present", "missing", "missing"}, []string{"task 已识别", "该响应没有 workspace 绑定", "原因未知", "workspace list", "--workspace ID"}},
		{"unbound", `{"run":"","terminal":"","task":""}`, [5]string{"missing", "missing", "missing", "missing", "missing"}, []string{"该响应没有 workspace 绑定", "原因未知"}},
		{"unknown fields", `{"run":"r1","terminal":"","task":"","workspace":"w1","future":{"items":[1,true,null,"text"],"detail":{"new":"kept"}}}`, [5]string{"present", "missing", "missing", "missing", "present"}, []string{"已返回 workspace 绑定"}},
		{"unknown formats", `{"run":42,"terminal":false,"task":[],"external":"future-format","workspace":{}}`, [5]string{"unknown", "unknown", "unknown", "unknown", "unknown"}, []string{"workspace 字段格式未知"}},
		{"null bindings", `{"run":null,"terminal":null,"task":null,"external":null,"workspace":null}`, [5]string{"missing", "missing", "missing", "missing", "missing"}, []string{"原因未知"}},
		{"external without top level workspace", `{"external":{"engine":"codex","session":"s1","workspace":"nested-only"}}`, [5]string{"missing", "missing", "missing", "present", "missing"}, []string{"该响应没有 workspace 绑定", "原因未知"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliHome(t)
			for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID", "LOOM_WORKSPACE_ID", "ARGO_WORKSPACE_ID"} {
				t.Setenv(key, "spoofed-environment-value")
			}
			var calls atomic.Int32
			c := control.NewServer()
			defer c.Close()
			c.SetGate(func(_ int, req *control.Request) error {
				calls.Add(1)
				if req.Method != "cli.context" {
					t.Errorf("unexpected method %q", req.Method)
				}
				return nil
			})
			c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
				return json.RawMessage(tc.response), nil
			})
			socket, err := control.SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Listen(socket); err != nil {
				t.Fatal(err)
			}
			var want map[string]any
			if err := json.Unmarshal([]byte(tc.response), &want); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []struct {
				flags   []string
				explain bool
			}{
				{nil, false}, {[]string{"--json"}, false}, {[]string{"--json=false"}, false},
				{[]string{"--explain=false"}, false}, {[]string{"--explain"}, true},
				{[]string{"--json", "--explain=true"}, true},
			} {
				before := calls.Load()
				var out strings.Builder
				err := argoCLI(append([]string{"context"}, mode.flags...), nil, &out, io.Discard)
				if err != nil || commandExitCode(err) != 0 || calls.Load()-before != 1 {
					t.Fatalf("flags %v: err=%v calls=%d", mode.flags, err, calls.Load()-before)
				}
				var got map[string]any
				if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(out.String(), "spoofed-environment-value") {
					t.Fatalf("environment leaked into context: %s", out.String())
				}
				if mode.explain {
					var decoded struct {
						Explanation argoContextExplanation `json:"explanation"`
					}
					if err := json.Unmarshal([]byte(out.String()), &decoded); err != nil {
						t.Fatal(err)
					}
					explanation := decoded.Explanation
					if len(explanation.Dimensions) != 5 || !strings.Contains(explanation.Source, "cli.context") {
						t.Fatalf("missing dimensions or source: %+v", explanation)
					}
					for i, name := range []string{"run", "terminal", "task", "external", "workspace"} {
						d := explanation.Dimensions[name]
						if d.State != tc.states[i] || d.Detail == "" {
							t.Errorf("%s: %+v, want %s and readable detail", name, d, tc.states[i])
						}
						if name == "external" && d.State == "unknown" && strings.Contains(d.Detail, "已识别") {
							t.Errorf("unknown external claimed an identified session: %+v", d)
						}
					}
					for _, text := range tc.summary {
						if !strings.Contains(explanation.Summary, text) {
							t.Errorf("summary missing %q: %s", text, explanation.Summary)
						}
					}
					if !reflect.DeepEqual(explanation.Examples, []string{"argo-cli workspace list", "argo-cli session sources --workspace ID"}) {
						t.Errorf("examples: %v", explanation.Examples)
					}
					delete(got, "explanation")
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("flags %v changed context fields: got %v, want %v", mode.flags, got, want)
				}
			}
			t.Log("default/JSON/explain=false/explain each used exactly one cli.context call and zero other methods")
		})
	}
}

func TestArgoCLIContextExplanationConflict(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, original := range []string{`{"daemon":"original","future":true}`, `"original"`, `null`} {
		t.Run(original, func(t *testing.T) {
			cliHome(t)
			response := `{"run":"r1","terminal":"t1","task":"","workspace":"w1","future":true,"explanation":` + original + `}`
			var calls, contexts, requests atomic.Int32
			c := control.NewServer()
			defer c.Close()
			c.SetGate(func(_ int, req *control.Request) error {
				calls.Add(1)
				return nil
			})
			c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
				contexts.Add(1)
				return json.RawMessage(response), nil
			})
			c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
				requests.Add(1)
				var p argocli.Request
				if err := json.Unmarshal(req.Params, &p); err != nil {
					return nil, err
				}
				if p.Method != "GET" || p.Path != "/api/health" {
					t.Errorf("unexpected request: %+v", p)
				}
				return argocli.Response{Status: 200, Body: json.RawMessage(`{"status":"ok"}`)}, nil
			})
			socket, err := control.SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Listen(socket); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []struct {
				args     []string
				conflict bool
			}{
				{[]string{"context"}, false}, {[]string{"context", "--json"}, false},
				{[]string{"context", "--explain=false"}, false},
				{[]string{"context", "--explain"}, true}, {[]string{"context", "--explain=true", "--json"}, true},
				{[]string{"status"}, false}, {[]string{"status", "--json"}, false},
			} {
				before, beforeContexts, beforeRequests := calls.Load(), contexts.Load(), requests.Load()
				var out strings.Builder
				err := argoCLI(mode.args, nil, &out, io.Discard)
				wantRequests := int32(0)
				if mode.args[0] == "status" {
					wantRequests = 1
				}
				if contexts.Load()-beforeContexts != 1 || requests.Load()-beforeRequests != wantRequests || calls.Load()-before != 1+wantRequests {
					t.Fatalf("%v: context=%d request=%d total=%d", mode.args, contexts.Load()-beforeContexts, requests.Load()-beforeRequests, calls.Load()-before)
				}
				if mode.conflict {
					if err == nil || commandExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "字段冲突") || !strings.Contains(err.Error(), "explanation") || !strings.Contains(err.Error(), "argo-cli context") || out.Len() != 0 {
						t.Fatalf("%v must report conflict without output: err=%v output=%q", mode.args, err, out.String())
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				var got, want map[string]any
				if err := json.Unmarshal([]byte(out.String()), &got); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(response), &want); err != nil {
					t.Fatal(err)
				}
				if wantRequests == 1 {
					want["server"] = map[string]any{"status": "ok"}
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%v changed original fields: got=%v want=%v", mode.args, got, want)
				}
			}
		})
	}
}

func TestArgoCLIContextErrors(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, code := range []int{control.CodeFailed, control.CodeUsage, control.CodeDisconnected} {
		t.Run(string(rune('0'+code)), func(t *testing.T) {
			cliHome(t)
			var calls atomic.Int32
			c := control.NewServer()
			defer c.Close()
			c.Handle("cli.context", func(context.Context, control.Request) (any, error) {
				calls.Add(1)
				return nil, &control.Error{Msg: "fixture context refused", Code: code, Details: json.RawMessage(`{"reason":"fixture"}`)}
			})
			socket, err := control.SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := c.Listen(socket); err != nil {
				t.Fatal(err)
			}
			for _, flags := range [][]string{nil, {"--explain"}} {
				before := calls.Load()
				var out strings.Builder
				err := argoCLI(append([]string{"context"}, flags...), nil, &out, io.Discard)
				var got *control.Error
				if !errors.As(err, &got) || got.Msg != "fixture context refused" || commandExitCode(err) != code || string(got.Details) != `{"reason":"fixture"}` || out.Len() != 0 || calls.Load()-before != 1 {
					t.Fatalf("flags %v: err=%+v output=%q calls=%d", flags, err, out.String(), calls.Load()-before)
				}
			}
		})
	}
	cliHome(t) // No socket: exercise an actual transport error, with no daemon.
	var original string
	for _, flags := range [][]string{nil, {"--explain"}} {
		var out strings.Builder
		err := argoCLI(append([]string{"context"}, flags...), nil, &out, io.Discard)
		if err == nil || commandExitCode(err) != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("transport flags %v: %v %q", flags, err, out.String())
		}
		if original != "" && err.Error() != original {
			t.Fatalf("transport error changed: %q vs %q", err.Error(), original)
		}
		original = err.Error()
	}
}

func TestArgoCLIContextDiscovery(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t) // Discovery/help/invalid flags must work without a daemon.
	var help strings.Builder
	if err := argoCLI([]string{"context", "--help"}, nil, &help, io.Discard); !errors.Is(err, flag.ErrHelp) || commandExitCode(err) != 0 {
		t.Fatal(err)
	}
	var schemaOut strings.Builder
	if err := argoCLI([]string{"agent-context", "--group", "context"}, nil, &schemaOut, io.Discard); err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Commands []struct {
			Command string
			Flags   []struct {
				Name, Type string
				TakesValue bool
			}
		}
		Help map[string]string
	}
	if err := json.Unmarshal([]byte(schemaOut.String()), &schema); err != nil {
		t.Fatal(err)
	}
	if schema.Help["context"] != help.String() || len(schema.Commands) != 1 || schema.Commands[0].Command != "context" {
		t.Fatalf("schema/help mismatch: %s", schemaOut.String())
	}
	found := false
	for _, f := range schema.Commands[0].Flags {
		if f.Name == "--explain" {
			found = f.Type == "boolean" && !f.TakesValue
		}
	}
	if !found {
		t.Fatalf("explain boolean missing: %s", schemaOut.String())
	}
	var guide strings.Builder
	if err := argoCLI([]string{"skills", "get", "argo-cli", "references/discovery.md"}, nil, &guide, io.Discard); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"argo-cli context --explain", "argo-cli workspace list", "argo-cli session sources --workspace ID"} {
		if !strings.Contains(help.String(), text) || !strings.Contains(guide.String(), text) {
			t.Errorf("help or embedded guide missing %q", text)
		}
	}
	if !strings.Contains(help.String(), "字段冲突") || !strings.Contains(help.String(), "null") || !strings.Contains(guide.String(), "field conflict") || !strings.Contains(guide.String(), "null") {
		t.Fatal("help or embedded guide omitted the explanation collision behavior")
	}
	for _, args := range [][]string{
		{"context", "extra"}, {"context", "--explain=invalid"}, {"context", "--unknown"}, {"status", "--explain"},
	} {
		if err := argoCLI(args, nil, io.Discard, io.Discard); commandExitCode(err) != control.CodeUsage {
			t.Errorf("%v: expected usage exit 2, got %v", args, err)
		}
	}
}

func TestArgoCLIAgentContextSessionHelp(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t) // Help discovery is local and must not dispatch session operations.
	type command struct {
		Command     string
		Positionals []string
		Flags       []struct{ Name string }
	}
	type document struct {
		Commands []command
		Help     map[string]string
	}
	read := func(args ...string) document {
		t.Helper()
		var out strings.Builder
		if err := argoCLI(args, nil, &out, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		var doc document
		if err := json.Unmarshal([]byte(out.String()), &doc); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return doc
	}
	var generated strings.Builder
	if err := argoGroupHelp("session", &generated); err != nil {
		t.Fatal(err)
	}
	required := map[string]struct {
		id    bool
		flags []string
	}{
		"session list":       {flags: []string{"--limit", "--offset", "--refresh"}},
		"session transcript": {id: true, flags: []string{"--before", "--after", "--around"}},
		"session resume":     {id: true, flags: []string{"--new-tab", "--leader", "--cols", "--rows", "--codex-context"}},
		"session remove":     {id: true, flags: []string{"--confirm", "--engine", "--source"}},
	}
	for _, group := range []string{"session", "sessions"} {
		doc := read("agent-context", "--group", group)
		if len(doc.Help) != 1 || doc.Help["session"] != generated.String() {
			t.Fatalf("%s help does not reuse the canonical generator: %+v", group, doc.Help)
		}
		commands := map[string]command{}
		for _, cmd := range doc.Commands {
			commands[cmd.Command] = cmd
		}
		if len(doc.Commands) != 11 || len(commands) != len(doc.Commands) {
			t.Fatalf("%s commands were dropped or duplicated: %+v", group, doc.Commands)
		}
		for name, want := range required {
			cmd, ok := commands[name]
			if !ok {
				t.Errorf("%s is missing %s", group, name)
				continue
			}
			hasID := len(cmd.Positionals) == 1 && cmd.Positionals[0] == "id"
			if hasID != want.id {
				t.Errorf("%s positionals = %v, want id=%t", name, cmd.Positionals, want.id)
			}
			flags := map[string]bool{}
			for _, f := range cmd.Flags {
				flags[f.Name] = true
			}
			for _, name := range want.flags {
				if !flags[name] {
					t.Errorf("%s lost flag %s: %+v", cmd.Command, name, cmd.Flags)
				}
			}
		}
	}
	compact := read("agent-context").Help["session"]
	wantCompact := firstUsageLine(generated.String())
	if compact == "" || compact != wantCompact || strings.Contains(compact, "\n") || !strings.HasPrefix(compact, "argo-cli session list ") {
		t.Fatalf("compact session help = %q, want generated usage line %q", compact, wantCompact)
	}
	for _, name := range required["session list"].flags {
		if !strings.Contains(compact, name) {
			t.Errorf("compact session help lost flag %s: %q", name, compact)
		}
	}
}

func TestArgoCLIContextExamples(t *testing.T) {
	if isolate(t) {
		return
	}
	cliHome(t)
	c := control.NewServer()
	defer c.Close()
	requests := make(chan argocli.Request, 2)
	c.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
		var p argocli.Request
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, err
		}
		requests <- p
		return argocli.Response{Status: 200, Body: json.RawMessage(`[]`)}, nil
	})
	socket, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(socket); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		path string
	}{
		{[]string{"workspace", "list"}, "/api/workspaces"},
		{[]string{"session", "sources", "--workspace", "fixture-workspace"}, "/api/sessions/sources?ws=fixture-workspace"},
	} {
		if err := argoCLI(tc.args, nil, io.Discard, io.Discard); err != nil {
			t.Fatal(err)
		}
		select {
		case p := <-requests:
			if p.Method != "GET" || p.Path != tc.path {
				t.Errorf("example %v: %s %s", tc.args, p.Method, p.Path)
			}
		default:
			t.Fatalf("example %v sent no request", tc.args)
		}
	}
}
