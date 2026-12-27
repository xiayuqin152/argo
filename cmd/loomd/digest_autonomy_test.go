package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/server"
	"loom/internal/workspace"
)

func TestDigestAndDigestSendEnforceAutonomyAndControlGate(t *testing.T) {
	if isolate(t) {
		return
	}
	base := cliHome(t)
	for _, key := range []string{"LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_TERMINAL_ID"} {
		t.Setenv(key, "")
	}

	const wantToken = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tokenPath := filepath.Join(base, "root-token")
	if err := os.WriteFile(tokenPath, []byte(wantToken), 0o600); err != nil {
		t.Fatal(err)
	}

	var hits atomic.Int32
	ln, port := testListener(t, 0)
	httpSrv := &httptest.Server{
		Listener: ln,
		Config: &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+wantToken {
					http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case "/api/timezone":
					_, _ = w.Write([]byte(`{"timezone":"UTC"}`))
				case "/api/digest":
					_, _ = w.Write([]byte(`{"markdown":"# Daily Digest\n"}`))
				case "/api/digest/send":
					_, _ = w.Write([]byte(`{"results":[{"target":"feishu-1","name":"feishu-1","ok":true}]}`))
				default:
					http.NotFound(w, r)
				}
			}),
		},
	}
	httpSrv.Start()
	t.Cleanup(httpSrv.Close)
	portStr := strconv.Itoa(port)

	writeTaskMeta := func(id, autonomy string) {
		t.Helper()
		m := providers.TaskMeta{
			ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion,
			CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: autonomy, Workdir: base, Status: providers.TaskRunning,
			Created: time.Now().UTC(),
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeInteractiveRun := func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: base,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "Claude Code"},
			Autonomy: autonomy,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(id, "runtime.json", model.Runtime{PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	removeRun := func(id string) {
		if d, err := store.Dir(id); err == nil {
			_ = os.RemoveAll(d)
		}
	}

	assertBothRefusedNoHTTP := func(t *testing.T, wantDigest, wantSend string) {
		t.Helper()
		before := hits.Load()
		if err := digestCommand([]string{"--port", portStr, "--token-file", tokenPath}); err == nil || !strings.Contains(err.Error(), wantDigest) {
			t.Fatalf("digestCommand: got %v, want %q", err, wantDigest)
		}
		if err := digestSend([]string{"--port", portStr, "--token-file", tokenPath}); err == nil || !strings.Contains(err.Error(), wantSend) {
			t.Fatalf("digestSend: got %v, want %q", err, wantSend)
		}
		if err := argoCLI([]string{"digest", "--port", portStr, "--token-file", tokenPath}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), wantDigest) {
			t.Fatalf("argo-cli digest: got %v, want %q", err, wantDigest)
		}
		if err := argoCLI([]string{"digest", "send", "--port", portStr, "--token-file", tokenPath}, nil, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), wantSend) {
			t.Fatalf("argo-cli digest send: got %v, want %q", err, wantSend)
		}
		if got := hits.Load() - before; got != 0 {
			t.Fatalf("refused digest/digest send issued %d loopback HTTP requests", got)
		}
	}

	// 1. Missing control.sock fails closed even when --port and --token-file are supplied.
	t.Run("missing-control-socket-fails-closed", func(t *testing.T) {
		assertBothRefusedNoHTTP(t, "控制服务未运行", "控制服务未运行")
	})

	// 2. Restricted background tasks (readonly, workspace, workspace-shell) are refused
	// before any HTTP request regardless of --port/--token-file.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "dg-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertBothRefusedNoHTTP(t,
				"后台任务 "+id+"（自主级别 "+level+"）无权执行 argo digest",
				"后台任务 "+id+"（自主级别 "+level+"）无权执行 argo digest send",
			)
			// Usage errors still exit 2 and --help still exits 0 BEFORE auth.
			for _, badArgs := range [][]string{
				{"digest", "--no-such-flag"},
				{"digest", "extra"},
				{"digest", "--json", "--markdown"},
				{"digest", "--days", "99"},
				{"digest", "--yesterday", "--days", "2"},
				{"digest", "send", "--no-such-flag"},
				{"digest", "send", "extra"},
				{"digest", "send", "--days", "99"},
				{"digest", "send", "--yesterday", "--days", "2"},
			} {
				if code := commandExitCode(run(badArgs)); code != control.CodeUsage {
					t.Fatalf("%v under restricted task: exit %d, want 2", badArgs, code)
				}
			}
			for _, helpArgs := range [][]string{{"digest", "--help"}, {"digest", "send", "--help"}} {
				err := run(helpArgs)
				if err != nil && !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("%v: %v", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("%v: exit %d, want 0", helpArgs, code)
				}
			}
		})
	}

	// 3. Restricted interactive Agents (readonly, workspace, workspace-shell) are refused.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "dg-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertBothRefusedNoHTTP(t,
				"Agent "+runID+"（自主级别 "+level+"）无权执行 argo digest",
				"Agent "+runID+"（自主级别 "+level+"）无权执行 argo digest send",
			)
		})
	}

	// 4. Full-autonomy task and full-autonomy interactive Agent are refused.
	t.Run("full-task-and-full-agent-refused", func(t *testing.T) {
		writeTaskMeta("dg-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "dg-task-full")
		assertBothRefusedNoHTTP(t,
			"后台任务 dg-task-full 不能直接执行 argo digest",
			"后台任务 dg-task-full 不能直接执行 argo digest send",
		)
		t.Setenv("LOOM_TASK_ID", "")

		writeInteractiveRun("dg-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("dg-agent-full") })
		assertBothRefusedNoHTTP(t,
			"Agent dg-agent-full 不能直接执行 argo digest",
			"Agent dg-agent-full 不能直接执行 argo digest send",
		)
	})

	// 5. Daemon ControlGate rejection (unmanaged terminal Agent / external hosted tmux Agent).
	t.Run("daemon-controlgate-rejects-unmanaged-or-external-agent", func(t *testing.T) {
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		srv := control.NewServer()
		srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
			return nil, &control.Error{Msg: "外部托管 Agent 会话（ext-1）不能直接执行该操作", Code: control.CodeFailed}
		})
		if err := srv.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })
		assertBothRefusedNoHTTP(t, "外部托管 Agent 会话（ext-1）", "外部托管 Agent 会话（ext-1）")
	})

	// 6. Unaffiliated human operator succeeds against a real server.ControlGate + RegisterCLIControl
	// even when an unrelated corrupt task record exists (BG55-02).
	t.Run("human-operator-allowed-via-real-controlgate", func(t *testing.T) {
		corruptDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "dg-unrelated-corrupt")
		if err := os.MkdirAll(corruptDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(corruptDir, "meta.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		wsStore := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
		s, err := server.New(wantToken, wsStore, nil, nil, "/bin/false")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		ctrl := control.NewServer()
		ctrl.SetGate(s.ControlGate)
		s.RegisterCLIControl(ctrl)
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := ctrl.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ctrl.Close() })

		before := hits.Load()
		if err := digestCommand([]string{"--port", portStr, "--token-file", tokenPath}); err != nil {
			t.Fatalf("human digestCommand failed: %v", err)
		}
		if err := digestSend([]string{"--port", portStr, "--token-file", tokenPath}); err != nil {
			t.Fatalf("human digestSend failed: %v", err)
		}
		if got := hits.Load() - before; got != 4 {
			t.Fatalf("expected 4 HTTP requests (2x timezone + digest + digest/send), got %d", got)
		}
	})
}
