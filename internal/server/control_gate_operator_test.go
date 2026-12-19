package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/ptyd"
	"loom/internal/userscope"
)

func TestControlGateOperatorMethod(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}

	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	peer := child.Process.Pid

	// Unrelated corrupt task record must not block an unaffiliated human operator (BG55-02).
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(tasksDir, "op-unrelated-corrupt", "meta.json"), "{broken")

	// 1. Unaffiliated human operator passes ControlGate and cli.operator handler.
	req := control.Request{Method: "cli.operator", Params: json.RawMessage(`{"action":"argo digest"}`)}
	if err := e.s.ControlGate(peer, &req); err != nil {
		t.Fatalf("unaffiliated operator refused: %v", err)
	}

	// End-to-end socket call for unaffiliated human operator.
	c := control.NewServer()
	c.SetGate(e.s.ControlGate)
	e.s.RegisterCLIControl(c)
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	var opRes struct {
		Operator bool `json:"operator"`
	}
	if err := control.Call(context.Background(), "cli.operator", map[string]string{"action": "argo digest"}, &opRes); err != nil || !opRes.Operator {
		t.Fatalf("cli.operator socket call = (%+v, %v), want operator=true", opRes, err)
	}

	// 2. Claiming the corrupt task fails closed.
	corruptReq := control.Request{Method: "cli.operator", Task: "op-unrelated-corrupt"}
	if err := e.s.ControlGate(peer, &corruptReq); err == nil {
		t.Fatal("claimed corrupt task bypassed cli.operator")
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "op-unrelated-corrupt"))

	// 3. Invalid LOOM_TASK_ID / forged LOOM_RUN_ID / forged LOOM_TERMINAL_ID return CodeUsage.
	for _, tc := range []struct {
		name string
		req  control.Request
		want string
	}{
		{"invalid task", control.Request{Method: "cli.operator", Task: "missing-task"}, "LOOM_TASK_ID"},
		{"forged run", control.Request{Method: "cli.operator", Run: "foreign-run"}, "LOOM_RUN_ID"},
		{"forged terminal", control.Request{Method: "cli.operator", Terminal: "foreign-term"}, "LOOM_TERMINAL_ID"},
	} {
		err := e.s.ControlGate(peer, &tc.req)
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeUsage || !strings.Contains(ce.Msg, tc.want) {
			t.Fatalf("%s: got %v, want CodeUsage mentioning %q", tc.name, err, tc.want)
		}
	}

	// 4. Restricted & full background tasks are refused.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		id := "op-bg-" + level
		meta := providers.TaskMeta{
			ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion,
			Engine: "claude", CLI: "claude", Autonomy: level,
			Status: providers.TaskRunning, PID: peer,
			ProcessStart: providers.ProcessStart(peer), Created: time.Now(),
		}
		raw, _ := json.Marshal(meta)
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))

		r := control.Request{Method: "cli.operator", Params: json.RawMessage(`{"action":"argo digest send"}`)}
		err := e.s.ControlGate(peer, &r)
		_ = os.RemoveAll(filepath.Join(tasksDir, id))
		if err == nil || !r.Agent {
			t.Fatalf("background task (%s) bypassed cli.operator: err=%v agent=%v", level, err, r.Agent)
		}
		if level != providers.AutonomyFull && !strings.Contains(err.Error(), "后台任务 "+id+"（自主级别 "+level+"）无权执行 argo digest send") {
			t.Fatalf("restricted task (%s) error = %v", level, err)
		}
		if level == providers.AutonomyFull && !strings.Contains(err.Error(), "后台任务 "+id+" 不能直接执行 argo digest send") {
			t.Fatalf("full task error = %v", err)
		}
	}

	// 5. Restricted & full interactive managed Agents are refused (with and without LOOM_RUN_ID).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		runID := "op-agent-" + level
		m := model.Manifest{
			Version: 1, ID: runID, Created: time.Now().UTC(), CWD: e.home,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
			Autonomy: level,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(runID, "runtime.json", model.Runtime{PID: peer, ProcessStart: providers.ProcessStart(peer), Started: time.Now()}); err != nil {
			t.Fatal(err)
		}
		for _, claim := range []string{runID, ""} {
			r := control.Request{Method: "cli.operator", Run: claim, Params: json.RawMessage(`{"action":"argo worktree setup set"}`)}
			err := e.s.ControlGate(peer, &r)
			if err == nil || !r.Agent {
				t.Fatalf("interactive Agent (%s, claim=%q) bypassed cli.operator: err=%v agent=%v", level, claim, err, r.Agent)
			}
			if level != providers.AutonomyFull && !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 "+level+"）无权执行 argo worktree setup set") {
				t.Fatalf("restricted Agent (%s, claim=%q) error = %v", level, claim, err)
			}
			if level == providers.AutonomyFull && !strings.Contains(err.Error(), "Agent "+runID+" 不能直接执行 argo worktree setup set") {
				t.Fatalf("full Agent (%s, claim=%q) error = %v", level, claim, err)
			}
		}
		if d, derr := store.Dir(runID); derr == nil {
			_ = os.RemoveAll(d)
		}
	}

	// 6. Reparented cgroup scopes (argo-runner-* and unresolved/Agent argo-term-*) fail closed.
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	for _, unit := range []string{"argo-runner-task1.scope", "argo-term-stale.scope"} {
		scopeMembers = func(pid int) (string, []int, error) {
			if pid == peer {
				return unit, []int{peer}, nil
			}
			return "", nil, nil
		}
		r := control.Request{Method: "cli.operator", Params: json.RawMessage(`{"action":"argo digest"}`)}
		err := e.s.ControlGate(peer, &r)
		if err == nil || !r.Agent || !strings.Contains(err.Error(), "Agent 终端不能直接执行 argo digest") {
			t.Fatalf("scope %s bypassed cli.operator: err=%v agent=%v", unit, err, r.Agent)
		}
	}
	scopeMembers = origScope

	// 7. Plain Argo user terminal (no Agent) is allowed; unmanaged Agent CLI
	// (`claude` foreground in a plain terminal) is detected via unmanagedOf and refused.
	var ws wsView
	repo, _ := e.repos()
	e.createProject("op-ws", []string{repo}, &ws)
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })

	userReq := control.Request{Method: "cli.operator", Terminal: plainTerm.ID, Params: json.RawMessage(`{"action":"argo digest"}`)}
	if err := e.s.ControlGate(plainTerm.PID, &userReq); err != nil {
		t.Fatalf("plain Argo user terminal refused: %v", err)
	}

	fakeClaude := filepath.Join(t.TempDir(), "claude")
	if err := os.Symlink("/bin/cat", fakeClaude); err != nil {
		t.Fatal(err)
	}
	unmanagedTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: []string{fakeClaude}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(unmanagedTerm.ID) })

	// Test both direct ancestry (cliPeerTerminal) and cgroup scope (cliScopeIdentity).
	unmanagedReq := control.Request{Method: "cli.operator", Terminal: unmanagedTerm.ID, Params: json.RawMessage(`{"action":"argo digest send"}`)}
	if err := e.s.ControlGate(unmanagedTerm.PID, &unmanagedReq); err == nil || !unmanagedReq.Agent || !strings.Contains(err.Error(), "Agent 终端不能直接执行 argo digest send") {
		t.Fatalf("unmanaged Agent terminal (ancestry) bypassed cli.operator: err=%v agent=%v", err, unmanagedReq.Agent)
	}
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return userscope.TerminalUnit(unmanagedTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	unmanagedScopeReq := control.Request{Method: "cli.operator", Params: json.RawMessage(`{"action":"argo worktree setup set"}`)}
	if err := e.s.ControlGate(peer, &unmanagedScopeReq); err == nil || !unmanagedScopeReq.Agent || !strings.Contains(err.Error(), "Agent 终端不能直接执行 argo worktree setup set") {
		t.Fatalf("unmanaged Agent terminal (scope) bypassed cli.operator: err=%v agent=%v", err, unmanagedScopeReq.Agent)
	}
}
