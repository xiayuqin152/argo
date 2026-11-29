package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/url"
	"strings"
	"testing"

	"loom/internal/argocli"
	"loom/internal/control"
)

func TestArgoCLISessionResumeCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name      string
		args      []string
		current   string
		contexts  int
		query     url.Values
		wantError string
		help      bool
	}{
		{name: "explicit all flags", args: []string{"s1", "--engine", "codex", "--workspace", "chosen", "--profile", "same name", "--context", "focused", "--new-tab"}, query: url.Values{"engine": {"codex"}, "ws": {"chosen"}, "profile": {"same name"}, "context": {"focused"}, "newTab": {"1"}}},
		{name: "codex source", args: []string{"s1", "--engine", "codex", "--workspace", "chosen", "--source", "opaque+source /"}, query: url.Values{"engine": {"codex"}, "ws": {"chosen"}, "source": {"opaque+source /"}}},
		{name: "claude source", args: []string{"s1", "--engine", "claude", "--workspace", "chosen", "--source", "opaque-source", "--profile", "same name"}, query: url.Values{"engine": {"claude"}, "ws": {"chosen"}, "source": {"opaque-source"}, "profile": {"same name"}}},
		{name: "default workspace", args: []string{"--engine", "claude", "s1"}, current: "trusted", contexts: 1, query: url.Values{"engine": {"claude"}, "ws": {"trusted"}}},
		{name: "workspace alias", args: []string{"s1", "--engine", "codex", "--ws", "alias", "--new-tab=false"}, query: url.Values{"engine": {"codex"}, "ws": {"alias"}, "newTab": {"0"}}},
		{name: "missing workspace", args: []string{"s1", "--engine", "codex"}, contexts: 1, wantError: "--workspace ID"},
		{name: "missing engine", args: []string{"s1", "--workspace", "chosen"}, wantError: "--engine codex|claude"},
		{name: "invalid engine", args: []string{"s1", "--engine", "other"}, wantError: "--engine codex|claude"},
		{name: "missing id", args: []string{"--engine", "codex"}, wantError: "需要 1 个 ID"},
		{name: "reject body", args: []string{"s1", "--engine", "codex", "--data", `{"run":"private","engine":"claude"}`}, wantError: "flag provided but not defined: -data"},
		{name: "reject run", args: []string{"s1", "--engine", "codex", "--run", "private"}, wantError: "flag provided but not defined"},
		{name: "help", args: []string{"--help"}, help: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliHome(t)
			for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
				t.Setenv(key, "")
			}
			t.Setenv("LOOM_WORKSPACE_ID", "untrusted-env")
			server := control.NewServer()
			defer server.Close()
			contexts := make(chan bool, 4)
			requests := make(chan argocli.Request, 4)
			server.Handle("cli.context", func(context.Context, control.Request) (any, error) {
				contexts <- true
				return map[string]string{"workspace": tc.current}, nil
			})
			server.Handle("cli.request", func(_ context.Context, request control.Request) (any, error) {
				var payload argocli.Request
				if err := json.Unmarshal(request.Params, &payload); err != nil {
					return nil, err
				}
				requests <- payload
				return argocli.Response{Status: 200, Body: json.RawMessage(`{"summary":{"profileOrigin":"saved-launch"}}`)}, nil
			})
			socket, err := control.SocketPath()
			if err != nil {
				t.Fatal(err)
			}
			if err := server.Listen(socket); err != nil {
				t.Fatal(err)
			}
			var output strings.Builder
			err = argoCLI(append([]string{"session", "resume-check"}, tc.args...), nil, &output, io.Discard)
			if tc.help {
				if !errors.Is(err, flag.ErrHelp) || commandExitCode(err) != 0 {
					t.Fatalf("help: %v", err)
				}
				for _, text := range []string{"--workspace", "--engine codex|claude", "不自动启动", "不换模型", "不保存设置", "不冻结后续配置", "/model", "wrapper/native profile", "不被冻结", "同 ID 多来源", "原配置未知", "不表示 LD/自主级别"} {
					if !strings.Contains(output.String(), text) {
						t.Errorf("help missing %q", text)
					}
				}
			} else if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) || commandExitCode(err) != control.CodeUsage {
					t.Fatalf("wanted usage %q: %v", tc.wantError, err)
				}
			} else if err != nil || !strings.Contains(output.String(), "saved-launch") {
				t.Fatalf("dispatch: %v %s", err, output.String())
			}
			if len(contexts) != tc.contexts {
				t.Fatalf("context calls: %d want %d", len(contexts), tc.contexts)
			}
			if tc.query == nil {
				if len(requests) != 0 {
					t.Fatal("help/invalid command sent request")
				}
				return
			}
			if len(requests) != 1 {
				t.Fatalf("requests: %d", len(requests))
			}
			request := <-requests
			parsed, err := url.Parse(request.Path)
			if err != nil {
				t.Fatal(err)
			}
			if request.Method != "GET" || parsed.Path != "/api/sessions/s1/resume-check" || parsed.Query().Encode() != tc.query.Encode() || len(request.Body) != 0 {
				t.Fatalf("not an exact read-only GET: %+v", request)
			}
		})
	}
}
