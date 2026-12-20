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

func TestControlGateGatewayOperatorEnforcement(t *testing.T) {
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

	type gwCase struct {
		name   string
		method string
		params json.RawMessage
	}
	operatorCases := []gwCase{
		{name: "gateway.pair empty", method: "gateway.pair"},
		{name: "gateway.pair crafted action", method: "gateway.pair", params: json.RawMessage(`{"host":"example.com","action":"bypass"}`)},
		{name: "gateway.revoke", method: "gateway.revoke", params: json.RawMessage(`{"id":"dev1"}`)},
		{name: "gateway.revoke crafted action", method: "gateway.revoke", params: json.RawMessage(`{"id":"dev1","action":"bypass"}`)},
		{name: "gateway.tailcat enable", method: "gateway.tailcat", params: json.RawMessage(`{"action":"enable"}`)},
		{name: "gateway.tailcat disable", method: "gateway.tailcat", params: json.RawMessage(`{"action":"disable"}`)},
		{name: "gateway.tailcat address", method: "gateway.tailcat", params: json.RawMessage(`{"action":"address"}`)},
		{name: "gateway.tailcat unknown", method: "gateway.tailcat", params: json.RawMessage(`{"action":"unknown"}`)},
		{name: "gateway.tailcat padded status", method: "gateway.tailcat", params: json.RawMessage(`{"action":" status "}`)},
		{name: "gateway.tailcat empty obj", method: "gateway.tailcat", params: json.RawMessage(`{}`)},
		{name: "gateway.tailcat null", method: "gateway.tailcat", params: json.RawMessage(`null`)},
		{name: "gateway.tailcat empty params", method: "gateway.tailcat"},
		{name: "gateway.tailcat malformed json", method: "gateway.tailcat", params: json.RawMessage(`{bad`)},
	}
	readOnlyCases := []gwCase{
		{name: "gateway.devices", method: "gateway.devices"},
		{name: "gateway.tailcat.info", method: "gateway.tailcat.info"},
		{name: "gateway.tailcat status", method: "gateway.tailcat", params: json.RawMessage(`{"action":"status"}`)},
	}

	assertDenied := func(t *testing.T, peerPID int, baseReq control.Request, tc gwCase, wantSubstr string) {
		t.Helper()
		req := baseReq
		req.Method = tc.method
		req.Params = tc.params
		err := e.s.ControlGate(peerPID, &req)
		if err == nil || !req.Agent {
			t.Fatalf("%s bypassed ControlGate: err=%v agent=%v", tc.name, err, req.Agent)
		}
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeFailed {
			t.Fatalf("%s got %v, want CodeFailed", tc.name, err)
		}
		if !strings.Contains(ce.Msg, wantSubstr) {
			t.Fatalf("%s error = %q, want substring %q", tc.name, ce.Msg, wantSubstr)
		}
		if strings.Contains(ce.Msg, "直接执行 enable") || strings.Contains(ce.Msg, "直接执行 address") || strings.Contains(ce.Msg, "直接执行 disable") || strings.Contains(ce.Msg, "直接执行 bypass") {
			t.Fatalf("%s leaked params.action into operator refusal: %q", tc.name, ce.Msg)
		}
	}

	// 1. Unaffiliated human operator passes all gateway methods (including over control.sock).
	for _, tc := range append(append([]gwCase(nil), operatorCases...), readOnlyCases...) {
		req := control.Request{Method: tc.method, Params: tc.params}
		if err := e.s.ControlGate(peer, &req); err != nil {
			t.Fatalf("unaffiliated operator refused on %s: %v", tc.name, err)
		}
	}

	c := control.NewServer()
	c.SetGate(e.s.ControlGate)
	c.Handle("gateway.revoke", func(_ context.Context, _ control.Request) (any, error) {
		return map[string]bool{"ok": true}, nil
	})
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	var revokeOut struct {
		OK bool `json:"ok"`
	}
	if err := control.Call(context.Background(), "gateway.revoke", map[string]string{"id": "dev1"}, &revokeOut); err != nil || !revokeOut.OK {
		t.Fatalf("unaffiliated operator socket call gateway.revoke = (%+v, %v), want ok=true", revokeOut, err)
	}

	// 2. Invalid task / forged run / forged terminal claims fail with CodeUsage.
	for _, tc := range []struct {
		name string
		req  control.Request
		want string
	}{
		{"invalid task", control.Request{Method: "gateway.revoke", Task: "missing-task", Params: json.RawMessage(`{"id":"dev1"}`)}, "LOOM_TASK_ID"},
		{"forged run", control.Request{Method: "gateway.pair", Run: "foreign-run"}, "LOOM_RUN_ID"},
		{"forged terminal", control.Request{Method: "gateway.tailcat", Terminal: "foreign-term", Params: json.RawMessage(`{"action":"address"}`)}, "LOOM_TERMINAL_ID"},
	} {
		req := tc.req
		err := e.s.ControlGate(peer, &req)
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeUsage || !strings.Contains(ce.Msg, tc.want) {
			t.Fatalf("%s: got %v, want CodeUsage mentioning %q", tc.name, err, tc.want)
		}
	}

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}

	// 3. Full-autonomy background task is refused on operator gateway methods, allowed on read-only ones.
	fullTaskID := "gw-bg-full"
	fullTaskRaw, _ := json.Marshal(providers.TaskMeta{
		ID: fullTaskID, TaskID: fullTaskID, ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyFull,
		Status: providers.TaskRunning, PID: peer,
		ProcessStart: providers.ProcessStart(peer), Created: time.Now(),
	})
	write(t, filepath.Join(tasksDir, fullTaskID, "meta.json"), string(fullTaskRaw))
	for _, tc := range operatorCases {
		assertDenied(t, peer, control.Request{}, tc, "后台任务 "+fullTaskID+" 不能直接执行 "+tc.method)
	}
	for _, tc := range readOnlyCases {
		req := control.Request{Method: tc.method, Params: tc.params}
		if err := e.s.ControlGate(peer, &req); err != nil {
			t.Fatalf("full background task refused on read-only %s: %v", tc.name, err)
		}
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, fullTaskID))

	// 4. Restricted background task keeps the exact restricted-autonomy refusal wording ("不能调用 ", not "无权执行").
	restrictedTaskID := "gw-bg-shell"
	restrictedTaskRaw, _ := json.Marshal(providers.TaskMeta{
		ID: restrictedTaskID, TaskID: restrictedTaskID, ProtocolVersion: providers.TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Autonomy: providers.AutonomyShell,
		Status: providers.TaskRunning, PID: peer,
		ProcessStart: providers.ProcessStart(peer), Created: time.Now(),
	})
	write(t, filepath.Join(tasksDir, restrictedTaskID, "meta.json"), string(restrictedTaskRaw))
	for _, tc := range append(append([]gwCase(nil), operatorCases...), readOnlyCases...) {
		assertDenied(t, peer, control.Request{}, tc, "后台任务 "+restrictedTaskID+"（自主级别 "+providers.AutonomyShell+"）不能调用 "+tc.method)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, restrictedTaskID))

	// 5. Full-autonomy interactive managed Agent (with and without LOOM_RUN_ID) is refused on operator
	// gateway methods and allowed on read-only ones.
	fullRunID := "gw-agent-full"
	if err := store.Create(model.Manifest{
		Version: 1, ID: fullRunID, Created: time.Now().UTC(), CWD: e.home,
		Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
		Autonomy: providers.AutonomyFull,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(fullRunID, "runtime.json", model.Runtime{PID: peer, ProcessStart: providers.ProcessStart(peer), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []string{fullRunID, ""} {
		for _, tc := range operatorCases {
			assertDenied(t, peer, control.Request{Run: claim}, tc, "Agent "+fullRunID+" 不能直接执行 "+tc.method)
		}
		for _, tc := range readOnlyCases {
			req := control.Request{Method: tc.method, Params: tc.params, Run: claim}
			if err := e.s.ControlGate(peer, &req); err != nil {
				t.Fatalf("full interactive Agent (claim=%q) refused on read-only %s: %v", claim, tc.name, err)
			}
		}
	}
	if d, derr := store.Dir(fullRunID); derr == nil {
		_ = os.RemoveAll(d)
	}

	// 6. Restricted interactive managed Agent keeps existing restricted-autonomy refusal wording ("不能调用 ").
	restrictedRunID := "gw-agent-shell"
	if err := store.Create(model.Manifest{
		Version: 1, ID: restrictedRunID, Created: time.Now().UTC(), CWD: e.home,
		Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
		Autonomy: providers.AutonomyShell,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(restrictedRunID, "runtime.json", model.Runtime{PID: peer, ProcessStart: providers.ProcessStart(peer), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	for _, claim := range []string{restrictedRunID, ""} {
		for _, tc := range append(append([]gwCase(nil), operatorCases...), readOnlyCases...) {
			assertDenied(t, peer, control.Request{Run: claim}, tc, "Agent "+restrictedRunID+"（自主级别 "+providers.AutonomyShell+"）不能调用 "+tc.method)
		}
	}
	if d, derr := store.Dir(restrictedRunID); derr == nil {
		_ = os.RemoveAll(d)
	}

	// 7. Reparented cgroup scopes fail closed on operator gateway methods, stay allowed on read-only ones.
	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	for _, unit := range []string{"argo-runner-task2.scope", "argo-term-stale2.scope"} {
		scopeMembers = func(pid int) (string, []int, error) {
			if pid == peer {
				return unit, []int{peer}, nil
			}
			return "", nil, nil
		}
		for _, tc := range operatorCases {
			assertDenied(t, peer, control.Request{}, tc, "Agent 终端不能直接执行 "+tc.method)
		}
		for _, tc := range readOnlyCases {
			req := control.Request{Method: tc.method, Params: tc.params}
			if err := e.s.ControlGate(peer, &req); err != nil {
				t.Fatalf("scope %s refused on read-only %s: %v", unit, tc.name, err)
			}
		}
	}
	scopeMembers = origScope

	// 8. Plain Argo user terminal is allowed; unmanaged Agent CLI in plain terminal is refused
	// on operator gateway methods (both ancestry and cgroup scope) and allowed on read-only ones.
	var ws wsView
	repo, _ := e.repos()
	e.createProject("gw-op-ws", []string{repo}, &ws)
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })
	for _, tc := range append(append([]gwCase(nil), operatorCases...), readOnlyCases...) {
		req := control.Request{Method: tc.method, Params: tc.params, Terminal: plainTerm.ID}
		if err := e.s.ControlGate(plainTerm.PID, &req); err != nil {
			t.Fatalf("plain user terminal refused on %s: %v", tc.name, err)
		}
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
	for _, tc := range operatorCases {
		assertDenied(t, unmanagedTerm.PID, control.Request{Terminal: unmanagedTerm.ID}, tc, "Agent 终端不能直接执行 "+tc.method)
	}
	for _, tc := range readOnlyCases {
		req := control.Request{Method: tc.method, Params: tc.params, Terminal: unmanagedTerm.ID}
		if err := e.s.ControlGate(unmanagedTerm.PID, &req); err != nil {
			t.Fatalf("unmanaged Agent terminal refused on read-only %s: %v", tc.name, err)
		}
	}

	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return userscope.TerminalUnit(unmanagedTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	for _, tc := range operatorCases {
		assertDenied(t, peer, control.Request{}, tc, "Agent 终端不能直接执行 "+tc.method)
	}
	scopeMembers = origScope
}

func TestControlGateGatewayOperatorBlocksExternalHostedAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	if caller := f.e.s.externalPeer(f.pid); caller == nil || caller.Session != f.sid {
		t.Fatalf("expected externalPeer for hosted fixture, got %+v", caller)
	}

	for _, tc := range []struct {
		method string
		params json.RawMessage
	}{
		{"gateway.pair", nil},
		{"gateway.revoke", json.RawMessage(`{"id":"dev1"}`)},
		{"gateway.tailcat", json.RawMessage(`{"action":"enable"}`)},
		{"gateway.tailcat", json.RawMessage(`{"action":"disable"}`)},
		{"gateway.tailcat", json.RawMessage(`{"action":"address"}`)},
		{"gateway.tailcat", json.RawMessage(`{bad`)},
	} {
		req := control.Request{Method: tc.method, Params: tc.params}
		err := f.e.s.ControlGate(f.pid, &req)
		if err == nil || !req.Agent || !strings.Contains(err.Error(), "外部托管 Agent 会话（"+f.sid+"）不能直接执行 "+tc.method) {
			t.Fatalf("external hosted Agent bypassed %s (%s): err=%v agent=%v", tc.method, tc.params, err, req.Agent)
		}
	}

	for _, tc := range []struct {
		method string
		params json.RawMessage
	}{
		{"gateway.devices", nil},
		{"gateway.tailcat.info", nil},
		{"gateway.tailcat", json.RawMessage(`{"action":"status"}`)},
	} {
		req := control.Request{Method: tc.method, Params: tc.params}
		if err := f.e.s.ControlGate(f.pid, &req); err != nil {
			t.Fatalf("external hosted Agent refused on read-only %s: %v", tc.method, err)
		}
	}
}
