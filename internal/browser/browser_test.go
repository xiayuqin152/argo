package browser

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/control"
)

func TestRegisterControlTaskRunAndFailClosedAgent(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	var gotCaller control.Caller
	var gotExplicit string
	resolveCalls := 0
	e := newBrokerEnvWith(t, func(opts *Options) {
		opts.Resolve = func(_ context.Context, c control.Caller, explicit string) (string, error) {
			resolveCalls++
			gotCaller, gotExplicit = c, explicit
			if c.TaskRun == "lead-w2" {
				if explicit != "" && explicit != "w2" {
					return "", errors.New("workspace 与可信 caller 元数据不一致")
				}
				return "w2", nil
			}
			if c.Run == "run-w2" {
				if explicit != "" && explicit != "w2" {
					return "", errors.New("workspace 与可信 caller 元数据不一致")
				}
				return "w2", nil
			}
			if explicit == "" {
				return "", errors.New("未绑定的 CLI 需要 --workspace <id>")
			}
			return explicit, nil
		}
	})

	var mutate func(*control.Request)
	cs := control.NewServer()
	cs.SetGate(func(_ int, req *control.Request) error {
		if mutate != nil {
			mutate(req)
		}
		return nil
	})
	e.h.RegisterControl(cs)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	callDownloads := func(ws string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var out map[string]any
		return control.Call(ctx, Method, Params{Op: "downloads", WS: ws}, &out)
	}

	// 1. Background task with TaskRun="lead-w2": TaskRun is forwarded to Resolve,
	//    ws2 succeeds and cross-workspace ws1 is refused.
	mutate = func(req *control.Request) {
		req.Agent = true
		req.Task = "bg-task-1"
		req.TaskRun = "lead-w2"
		req.Session = "999:1"
	}
	if err := callDownloads(""); err != nil {
		t.Fatalf("background task downloads in own ws2 failed: %v", err)
	}
	if gotCaller != (control.Caller{TaskRun: "lead-w2"}) || gotExplicit != "" {
		t.Fatalf("Resolve caller = %+v explicit=%q, want TaskRun=lead-w2 explicit=''", gotCaller, gotExplicit)
	}
	if err := callDownloads("w1"); err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("background task cross-workspace downloads: got %v (code %d), want scope mismatch", err, control.ExitCode(err))
	}

	// 2. Unbound verified Agent / standalone task (Agent=true with empty Run,
	//    Terminal, TaskRun) must fail closed before Resolve is even called.
	before := resolveCalls
	mutate = func(req *control.Request) {
		req.Agent = true
		req.Task = "standalone-task"
		req.Session = "999:1"
	}
	if err := callDownloads("w1"); err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("unbound agent downloads: got %v (code %d), want fail-closed scope_mismatch", err, control.ExitCode(err))
	}
	if resolveCalls != before {
		t.Fatalf("Resolve was called %d times for unbound Agent, want 0", resolveCalls-before)
	}

	// 3. Genuine external non-Agent CLI (Agent=false, Session set) may pass --workspace.
	mutate = func(req *control.Request) {
		req.Agent = false
		req.Session = "1234:5678"
	}
	if err := callDownloads("w1"); err != nil {
		t.Fatalf("external non-Agent CLI downloads in w1 failed: %v", err)
	}
	if gotCaller != (control.Caller{}) || gotExplicit != "w1" {
		t.Fatalf("external Resolve caller = %+v explicit=%q, want empty caller explicit=w1", gotCaller, gotExplicit)
	}
}

func TestRegisterControlExternalWSIsolation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")

	var extWS string
	var extOK bool
	var gotExplicit string
	resolveCalls := 0
	e := newBrokerEnvWith(t, func(opts *Options) {
		opts.Resolve = func(_ context.Context, _ control.Caller, explicit string) (string, error) {
			resolveCalls++
			gotExplicit = explicit
			if explicit == "" {
				return "", errors.New("未绑定的 CLI 需要 --workspace <id>")
			}
			return explicit, nil
		}
		opts.ExternalWS = func(peer int) (string, bool) {
			if peer <= 0 {
				return "", false
			}
			return extWS, extOK
		}
	})

	var mutate func(*control.Request)
	cs := control.NewServer()
	cs.SetGate(func(_ int, req *control.Request) error {
		if mutate != nil {
			mutate(req)
		}
		return nil
	})
	e.h.RegisterControl(cs)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	callDownloads := func(ws string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var out map[string]any
		return control.Call(ctx, Method, Params{Op: "downloads", WS: ws}, &out)
	}

	// 1. External hosted Agent bound to w1: cross-workspace w2 rejected, own w1 and "" resolve to w1.
	extWS, extOK = "w1", true
	mutate = func(req *control.Request) {
		req.Agent = true
		req.Session = "1001:1"
	}
	before := resolveCalls
	if err := callDownloads("w2"); err == nil || control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("external hosted Agent downloads(w2): got %v (code %d), want scope mismatch", err, control.ExitCode(err))
	}
	if resolveCalls != before {
		t.Fatalf("Resolve called %d times on cross-workspace external Agent, want 0", resolveCalls-before)
	}
	for _, ws := range []string{"", "w1"} {
		gotExplicit = ""
		if err := callDownloads(ws); err != nil {
			t.Fatalf("external hosted Agent downloads(ws=%q) failed: %v", ws, err)
		}
		if gotExplicit != "w1" {
			t.Fatalf("external hosted Agent downloads(ws=%q) resolved %q, want w1", ws, gotExplicit)
		}
	}

	// 2. External hosted Agent with empty verified workspace fails closed.
	extWS, extOK = "", true
	if err := callDownloads("w1"); err == nil || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("external hosted Agent empty ws: got %v, want fail-closed scope_mismatch", err)
	}

	// 3. Even if ExternalWS returns false (or is unwired), req.Agent=true fails closed.
	extWS, extOK = "", false
	if err := callDownloads("w1"); err == nil || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("agent without external ws: got %v, want fail-closed scope_mismatch", err)
	}

	// 4. Plain non-Agent caller (ExternalWS=false, Agent=false) keeps --workspace access.
	mutate = func(req *control.Request) {
		req.Agent = false
		req.Session = "2002:1"
	}
	if err := callDownloads("w2"); err != nil || gotExplicit != "w2" {
		t.Fatalf("non-Agent external caller downloads(w2): err=%v resolved=%q", err, gotExplicit)
	}
}
