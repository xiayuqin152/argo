package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/argocli"
	"loom/internal/control"
	"loom/internal/usagestats"
)

// Regression for cmd-upstream-gate-cli-request-breaks-nonfull-checks-and-restricted-tasks:
// installUpstreamGateClient() and `argo upstream gate` must query the read-only
// task.upstream-gate control method (not cli.request), only fall back to
// cli.request when talking to a legacy daemon returning unknown-method for
// task.upstream-gate, and not dial any daemon when tasks.upstream is disabled.
func TestUpstreamGateClientUsesControlMethodAndLegacyFallback(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("prefers-task-upstream-gate-without-calling-cli-request", func(t *testing.T) {
		base, writeTaskMeta, _, _ := seedOperatorCLITestEnv(t)
		if tasksDir, err := providers.TasksDir(); err == nil {
			_ = os.RemoveAll(filepath.Join(tasksDir, "unrelated-corrupt"))
		}
		cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		fakeDSCC := filepath.Join(base, "dscc")
		if err := os.WriteFile(fakeDSCC, []byte("#!/bin/sh\ncat >/dev/null\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		cfgJSON, _ := json.Marshal(map[string]any{
			"profiles": []map[string]any{{"name": "DeepSeek CC", "engine": "claude", "command": fakeDSCC}},
			"tasks":    map[string]any{"limit": 10, "maxCPU": 1, "maxMem": 1, "maxLoad": 0, "admitGap": "0s", "upstream": true},
		})
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), cfgJSON, 0o600); err != nil {
			t.Fatal(err)
		}

		// Mark caller as a restricted readonly task to simulate a non-full caller.
		writeTaskMeta("t-ro-caller", providers.AutonomyReadonly)
		t.Setenv("LOOM_TASK_ID", "t-ro-caller")

		var ugCalls, cliReqCalls int
		wantRetry := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("task.upstream-gate", func(_ context.Context, _ control.Request) (any, error) {
				ugCalls++
				return usagestats.UpstreamGateResponse{
					UpstreamGate: providers.UpstreamGate{
						Allowed: false, Mode: providers.UpstreamHold, Limit: 0,
						Reason: "上游异常，暂缓 10 分钟", WaitSec: 600, RetryAt: wantRetry,
					},
				}, nil
			})
			srv.Handle("cli.request", func(_ context.Context, _ control.Request) (any, error) {
				cliReqCalls++
				return nil, &control.Error{Msg: "后台任务（自主级别 readonly）不能调用 cli.request", Code: control.CodeFailed}
			})
		})

		installUpstreamGateClient()
		t.Cleanup(func() {
			providers.SetUpstreamGate(func() (providers.UpstreamGate, error) {
				return providers.UpstreamGate{Allowed: true, Mode: providers.UpstreamOpen, Limit: 1}, nil
			})
		})

		// StartTaskSpec from readonly caller must hit task.upstream-gate and queue on QueueUpstream.
		wd := filepath.Join(base, "wd")
		if err := os.MkdirAll(wd, 0o700); err != nil {
			t.Fatal(err)
		}
		meta, err := providers.StartTaskSpec(providers.TaskSpec{
			CLI: "DeepSeek CC", Autonomy: providers.AutonomyReadonly, Name: "ro-sub", Workdir: wd, Prompt: "hi",
		}, "/bin/true")
		if err != nil {
			t.Fatalf("StartTaskSpec with tasks.upstream=true from readonly task failed: %v", err)
		}
		if meta.Status != providers.TaskQueued || meta.QueueReason != providers.QueueUpstream {
			t.Fatalf("expected queued/upstream, got %+v", meta)
		}
		if ugCalls == 0 {
			t.Fatalf("task.upstream-gate was not called")
		}
		if cliReqCalls != 0 {
			t.Fatalf("cli.request was called %d times, want 0", cliReqCalls)
		}

		// `argo upstream gate --json` must also use task.upstream-gate.
		var out bytes.Buffer
		err = upstreamGateCommand([]string{"--json"}, &out, &out)
		if err == nil || !strings.Contains(err.Error(), "上游异常") {
			t.Fatalf("upstreamGateCommand during hold = %v, want hold error", err)
		}
		if cliReqCalls != 0 {
			t.Fatalf("upstreamGateCommand fell back to cli.request (%d calls)", cliReqCalls)
		}
		var parsed usagestats.UpstreamGateResponse
		if jerr := json.Unmarshal(out.Bytes(), &parsed); jerr != nil || parsed.Mode != providers.UpstreamHold {
			t.Fatalf("upstreamGateCommand --json output = %q (%v), want hold JSON", out.String(), jerr)
		}
	})

	t.Run("legacy-fallback-only-on-unknown-method", func(t *testing.T) {
		seedOperatorCLITestEnv(t)

		// 1) Legacy daemon without task.upstream-gate falls back to cli.request.
		var cliReqCalls int
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.request", func(_ context.Context, req control.Request) (any, error) {
				cliReqCalls++
				var r argocli.Request
				_ = json.Unmarshal(req.Params, &r)
				if r.Method != "GET" || r.Path != "/api/upstream/gate" {
					return nil, &control.Error{Msg: "unexpected path " + r.Path, Code: control.CodeUsage}
				}
				body, _ := json.Marshal(usagestats.UpstreamGateResponse{
					UpstreamGate: providers.UpstreamGate{Allowed: true, Mode: providers.UpstreamOpen, Limit: 10},
				})
				return argocli.Response{Status: 200, Body: body}, nil
			})
		})
		raw, err := fetchUpstreamGateRaw()
		if err != nil {
			t.Fatalf("legacy fallback failed: %v", err)
		}
		if cliReqCalls != 1 {
			t.Fatalf("cli.request calls = %d, want 1", cliReqCalls)
		}
		var gate usagestats.UpstreamGateResponse
		if err := json.Unmarshal(raw, &gate); err != nil || !gate.Allowed || gate.Mode != providers.UpstreamOpen {
			t.Fatalf("legacy gate = %+v (%v)", gate, err)
		}

		// 2) Non-unknown error from task.upstream-gate must NOT fall back to cli.request.
		cliReqCalls = 0
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("task.upstream-gate", func(_ context.Context, _ control.Request) (any, error) {
				return nil, &control.Error{Msg: "上游统计扫描失败", Code: control.CodeFailed}
			})
			srv.Handle("cli.request", func(_ context.Context, _ control.Request) (any, error) {
				cliReqCalls++
				return argocli.Response{Status: 200, Body: json.RawMessage(`{"allowed":true,"mode":"open","limit":10}`)}, nil
			})
		})
		if _, err := fetchUpstreamGateRaw(); err == nil || !strings.Contains(err.Error(), "上游统计扫描失败") {
			t.Fatalf("expected task.upstream-gate failure, got %v", err)
		}
		if cliReqCalls != 0 {
			t.Fatalf("non-unknown error unexpectedly fell back to cli.request (%d calls)", cliReqCalls)
		}
	})

	t.Run("default-off-needs-no-daemon", func(t *testing.T) {
		seedOperatorCLITestEnv(t)
		if tasksDir, err := providers.TasksDir(); err == nil {
			_ = os.RemoveAll(filepath.Join(tasksDir, "unrelated-corrupt"))
		}
		cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfgDir, "config.json"),
			[]byte(`{"tasks":{"limit":10,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s","upstream":false}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		installUpstreamGateClient()
		t.Cleanup(func() {
			providers.SetUpstreamGate(func() (providers.UpstreamGate, error) {
				return providers.UpstreamGate{Allowed: true, Mode: providers.UpstreamOpen, Limit: 1}, nil
			})
		})
		// No control.sock running; DrainQueue must succeed without dialing any daemon.
		if err := providers.DrainQueue(); err != nil {
			t.Fatalf("DrainQueue with upstream=false offline failed: %v", err)
		}
	})
}
