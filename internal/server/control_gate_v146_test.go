package server

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/procid"
	"loom/internal/ptyd"
	"loom/internal/userscope"
)

// Regression for v1.0.146 Bug #1:
// Live released managed Agent terminals (Alive=true, Agent=nil, EndedAgent!=nil)
// must NEVER be certified user=true by cliScopeIdentity or cliPeerTerminal, must
// reject operator methods (cli.operator, supervise.update, gateway.pair/revoke/tailcat)
// and terminal.promote, must enforce restricted EndedAgent autonomy on non-taskMethods,
// and must fail closed when EndedAgent metadata lacks a valid run ID.
func TestControlGateReleasedAgentEndedAgentHardening(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""

	var ws wsView
	repo, _ := e.repos()
	e.createProject("v146-rel-ws", []string{repo}, &ws)

	runRO := "v146-released-ro"
	runFull := "v146-released-full"
	for _, tc := range []struct{ id, level string }{
		{runRO, providers.AutonomyReadonly},
		{runFull, providers.AutonomyFull},
	} {
		if err := store.Create(model.Manifest{
			Version: 1, ID: tc.id, WorkspaceID: ws.ID, Created: time.Now().UTC(), CWD: repo,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
			Autonomy: tc.level,
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if d, err := store.Dir(tc.id); err == nil {
				_ = os.RemoveAll(d)
			}
		})
	}

	roMeta, _ := json.Marshal(agentMeta{Run: runRO, Profile: "CC", Engine: "claude"})
	fullMeta, _ := json.Marshal(agentMeta{Run: runFull, Profile: "CC", Engine: "claude"})
	corruptMeta := json.RawMessage(`{"run":""}`)

	shellCmd := []string{"/bin/sh"}
	if bashBin, err := exec.LookPath("bash"); err == nil {
		shellCmd = []string{bashBin, "--norc", "--noprofile", "-i"}
	}

	spawnTermChild := func(termID string) int {
		t.Helper()
		pidFile := filepath.Join(t.TempDir(), "child.pid")
		if err := e.s.PTY.Input(termID, []byte(fmt.Sprintf("sh -c 'echo $$ > %s; exec sleep 60' &\n", pidFile))); err != nil {
			t.Fatalf("input child spawn: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(pidFile); err == nil {
				if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 1 {
					if st, ok := procid.StatMeta(p); ok && !st.Zombie {
						t.Cleanup(func() { _ = syscall.Kill(p, syscall.SIGKILL) })
						return p
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for child in terminal %s", termID)
		return 0
	}

	peer := spawnUnownedSleep(t)

	// 1. Released AutonomyReadonly Agent terminal (live shell with EndedAgent).
	relROTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws.ID, CWD: repo, Command: shellCmd, EndedAgent: roMeta, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(relROTerm.ID) })
	roChildPID := spawnTermChild(relROTerm.ID)

	for _, mode := range []struct {
		name  string
		pid   int
		scope string
	}{
		{"cgroup-scope", peer, userscope.TerminalUnit(relROTerm.ID)},
		{"non-cgroup-tree", roChildPID, ""},
	} {
		t.Run("released-readonly/"+mode.name, func(t *testing.T) {
			scopeMembers = func(pid int) (string, []int, error) {
				if mode.scope != "" && pid == mode.pid {
					return mode.scope, []int{pid}, nil
				}
				return "", nil, nil
			}
			var id cliScopeIdentity
			if mode.scope != "" {
				id, err = e.s.cliScopeIdentity(mode.pid)
			} else {
				id, err = e.s.cliPeerTerminal(mode.pid)
			}
			if err != nil || id.user || !id.agent || id.unresolved || id.run != runRO || id.terminal != relROTerm.ID {
				t.Fatalf("identity = (%+v, %v), want {run:%q terminal:%q agent:true user:false unresolved:false}", id, err, runRO, relROTerm.ID)
			}
			for _, op := range []string{"cli.operator", "supervise.update", "gateway.pair", "gateway.revoke"} {
				req := control.Request{Method: op}
				err := e.s.ControlGate(mode.pid, &req)
				if control.ExitCode(err) != control.CodeFailed || !req.Agent || !strings.Contains(err.Error(), "Agent "+runRO+"（自主级别 readonly）") {
					t.Fatalf("%s bypassed released readonly Agent: err=%v req=%+v", op, err, req)
				}
			}
			for _, method := range []string{"browser", "mac.open", "channel.send", "phone.call", "device.bridge.exec", "cli.request", "review.reply", "terminal.promote"} {
				req := control.Request{Method: method}
				err := e.s.ControlGate(mode.pid, &req)
				if control.ExitCode(err) != control.CodeFailed || !req.Agent || !strings.Contains(err.Error(), "Agent "+runRO+"（自主级别 readonly）不能调用 "+method) {
					t.Fatalf("%s bypassed released readonly autonomy cap: err=%v req=%+v", method, err, req)
				}
			}
			uiReq := control.Request{Method: "ui.open"}
			if err := e.s.ControlGate(mode.pid, &uiReq); err != nil || !uiReq.Agent || uiReq.Run != runRO || uiReq.Terminal != relROTerm.ID {
				t.Fatalf("released readonly ui.open = (%+v, %v), want allowed with Agent=true Run=%q Terminal=%q", uiReq, err, runRO, relROTerm.ID)
			}
		})
	}

	// 2. Released AutonomyFull Agent terminal (live shell with EndedAgent).
	relFullTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws.ID, CWD: repo, Command: shellCmd, EndedAgent: fullMeta, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(relFullTerm.ID) })
	fullChildPID := spawnTermChild(relFullTerm.ID)

	for _, mode := range []struct {
		name  string
		pid   int
		scope string
	}{
		{"cgroup-scope", peer, userscope.TerminalUnit(relFullTerm.ID)},
		{"non-cgroup-tree", fullChildPID, ""},
	} {
		t.Run("released-full/"+mode.name, func(t *testing.T) {
			scopeMembers = func(pid int) (string, []int, error) {
				if mode.scope != "" && pid == mode.pid {
					return mode.scope, []int{pid}, nil
				}
				return "", nil, nil
			}
			var id cliScopeIdentity
			if mode.scope != "" {
				id, err = e.s.cliScopeIdentity(mode.pid)
			} else {
				id, err = e.s.cliPeerTerminal(mode.pid)
			}
			if err != nil || id.user || !id.agent || id.unresolved || id.run != runFull || id.terminal != relFullTerm.ID {
				t.Fatalf("identity = (%+v, %v), want {run:%q terminal:%q agent:true user:false unresolved:false}", id, err, runFull, relFullTerm.ID)
			}
			for _, op := range []string{"cli.operator", "supervise.update", "gateway.pair", "gateway.revoke"} {
				req := control.Request{Method: op}
				err := e.s.ControlGate(mode.pid, &req)
				if control.ExitCode(err) != control.CodeFailed || !req.Agent || !strings.Contains(err.Error(), "Agent "+runFull+" 不能直接执行 "+op) {
					t.Fatalf("%s bypassed released full Agent: err=%v req=%+v", op, err, req)
				}
			}
			promoteReq := control.Request{Method: "terminal.promote"}
			if err := e.s.ControlGate(mode.pid, &promoteReq); control.ExitCode(err) != control.CodeFailed {
				t.Fatalf("terminal.promote bypassed released full Agent: err=%v req=%+v", err, promoteReq)
			}
			// Workspace-scoped CLI request in released AutonomyFull shell stays allowed as Agent with Run+Terminal.
			cliReq := control.Request{Method: "cli.request", Params: json.RawMessage(`{"method":"GET","path":"/api/worktrees"}`)}
			if err := e.s.ControlGate(mode.pid, &cliReq); err != nil || !cliReq.Agent || cliReq.Run != runFull || cliReq.Terminal != relFullTerm.ID {
				t.Fatalf("released full cli.request = (%+v, %v), want allowed with Agent=true Run=%q Terminal=%q", cliReq, err, runFull, relFullTerm.ID)
			}
		})
	}

	// 3. Released terminal with malformed/empty EndedAgent fails closed as unresolved.
	corruptTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws.ID, CWD: repo, Command: []string{"/bin/cat"}, EndedAgent: corruptMeta, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(corruptTerm.ID) })
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return userscope.TerminalUnit(corruptTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	idCorrupt, err := e.s.cliScopeIdentity(peer)
	if err != nil || idCorrupt.user || !idCorrupt.agent || !idCorrupt.unresolved {
		t.Fatalf("cliScopeIdentity(corrupt EndedAgent) = (%+v, %v), want {agent:true unresolved:true}", idCorrupt, err)
	}
	for _, method := range []string{"cli.operator", "mac.open", "cli.request"} {
		req := control.Request{Method: method}
		if err := e.s.ControlGate(peer, &req); control.ExitCode(err) != control.CodeFailed || !req.Agent {
			t.Fatalf("corrupt EndedAgent bypassed %s: err=%v req=%+v", method, err, req)
		}
	}
}

// Regression for v1.0.146 Bug #2:
// Unresolved scopes (argo-runner-*/loom-runner-*, ptyd unavailable/List error,
// deleted/removing argo-term-*, exited terminal without EndedAgent) must set
// scope.unresolved=true, propagate req.Agent=true even when !recoverPeer, and
// fail closed with CodeFailed on ALL non-taskMethods unless a verified
// AutonomyFull run identity was established.
func TestControlGateUnresolvedScopeFailsClosedOnNonTaskMethods(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""

	var ws wsView
	repo, _ := e.repos()
	e.createProject("v146-unres-ws", []string{repo}, &ws)

	deadPlain, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: []string{"/bin/true"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		info, gerr := e.s.PTY.Get(deadPlain.ID)
		if gerr == nil && !info.Alive {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	peer := spawnUnownedSleep(t)

	nonTaskCalls := []control.Request{
		{Method: "mac.open"},
		{Method: "mac.clipboard"},
		{Method: "channel.send"},
		{Method: "phone.call"},
		{Method: "device.bridge.exec"},
		{Method: "cli.request", Params: json.RawMessage(`{"method":"GET","path":"/api/workspaces"}`)},
		{Method: "cli.context"},
		{Method: "browser"},
		{Method: "review.reply"},
		{Method: "review.open", Params: json.RawMessage(`{"fetch":true}`)},
		{Method: "gateway.devices"},
		{Method: "gateway.tailcat.info"},
		{Method: "gateway.tailcat", Params: json.RawMessage(`{"action":"status"}`)},
		{Method: "gateway.pair"},
		{Method: "cli.operator"},
		{Method: "supervise.update"},
		{Method: "ui.url"},
		{Method: "terminal.promote"},
	}

	cases := []struct {
		name      string
		unit      string
		breakPTYD bool
	}{
		{"argo-runner-scope", "argo-runner-v146.scope", false},
		{"loom-runner-scope", "loom-runner-v146.scope", false},
		{"deleted-or-removing-term-scope", "argo-term-missing-v146.scope", false},
		{"exited-plain-term-scope", userscope.TerminalUnit(deadPlain.ID), false},
		{"ptyd-unavailable-term-scope", "argo-term-down-v146.scope", true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origPTY := e.s.PTY
			if tc.breakPTYD {
				e.s.PTY = &ptyd.Client{Socket: filepath.Join(t.TempDir(), "missing-ptyd.sock")}
			}
			t.Cleanup(func() { e.s.PTY = origPTY })

			scopeMembers = func(pid int) (string, []int, error) {
				if pid == peer {
					return tc.unit, []int{pid}, nil
				}
				return "", nil, nil
			}
			id, idErr := e.s.cliScopeIdentity(peer)
			if idErr != nil || !id.agent || !id.unresolved || id.user {
				t.Fatalf("cliScopeIdentity(%s) = (%+v, %v), want {agent:true unresolved:true user:false}", tc.unit, id, idErr)
			}
			for _, base := range nonTaskCalls {
				req := base
				err := e.s.ControlGate(peer, &req)
				if control.ExitCode(err) != control.CodeFailed || !req.Agent {
					t.Fatalf("%s on %s = (%+v, %v), want CodeFailed and Agent=true", tc.name, base.Method, req, err)
				}
			}
			// Allowed read-only taskMethods (e.g. task.upstream-gate, ui.notify) remain allowed.
			ugReq := control.Request{Method: "task.upstream-gate"}
			if err := e.s.ControlGate(peer, &ugReq); err != nil || !ugReq.Agent {
				t.Fatalf("%s task.upstream-gate = (%+v, %v), want nil with Agent=true", tc.name, ugReq, err)
			}
			notifyReq := control.Request{Method: "ui.notify"}
			if err := e.s.ControlGate(peer, &notifyReq); err != nil || !notifyReq.Agent {
				t.Fatalf("%s ui.notify = (%+v, %v), want nil with Agent=true", tc.name, notifyReq, err)
			}
		})
	}

	// When ptyd is temporarily down but peer HAS a verified live AutonomyFull wrapper
	// in ancestry, non-operator non-taskMethods succeed (verifiedFullRun=true);
	// a verified AutonomyReadonly wrapper still fails closed with its autonomy refusal.
	t.Run("ptyd-down-verified-live-wrapper", func(t *testing.T) {
		origPTY := e.s.PTY
		e.s.PTY = &ptyd.Client{Socket: filepath.Join(t.TempDir(), "missing-ptyd.sock")}
		t.Cleanup(func() { e.s.PTY = origPTY })

		scopeMembers = func(pid int) (string, []int, error) {
			if pid == peer {
				return "argo-term-ptyd-restart.scope", []int{pid}, nil
			}
			return "", nil, nil
		}

		for _, level := range []string{providers.AutonomyFull, providers.AutonomyReadonly} {
			runID := "v146-ptyd-down-" + level
			if err := store.Create(model.Manifest{
				Version: 1, ID: runID, WorkspaceID: ws.ID, Created: time.Now().UTC(), CWD: repo,
				Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
				Autonomy: level,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.Write(runID, "runtime.json", model.Runtime{
				PID: peer, ProcessStart: providers.ProcessStart(peer), Started: time.Now().UTC(),
			}); err != nil {
				t.Fatal(err)
			}
			macReq := control.Request{Method: "mac.open"}
			err := e.s.ControlGate(peer, &macReq)
			if level == providers.AutonomyFull {
				if err != nil || !macReq.Agent {
					t.Fatalf("verified AutonomyFull wrapper during ptyd restart: err=%v req=%+v", err, macReq)
				}
			} else {
				if control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 readonly）") {
					t.Fatalf("verified AutonomyReadonly wrapper during ptyd restart: err=%v req=%+v", err, macReq)
				}
			}
			if d, derr := store.Dir(runID); derr == nil {
				_ = os.RemoveAll(d)
			}
		}
	})
}

// Regression for v1.0.146 Bug #3:
// Non-foreground unmanaged Agent CLIs (backgrounded `&`, stopped `SIGSTOP`,
// reparented in scope members, or ancestor of peer outside ptyd terminals)
// must be classified as Agent across cliScopeIdentity, cliPeerTerminal,
// ControlGate, controlGateOperator, and ReviewCallerWorkspaces, while keeping
// plain test/user processes isolated from an enclosing outer Claude Code session.
func TestControlGateNonForegroundAndAncestorUnmanagedAgentHardening(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(key, "")
	}
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	var ws wsView
	repo, _ := e.repos()
	e.createProject("v146-unmanaged-ws", []string{repo}, &ws)

	shellCmd := []string{"/bin/sh"}
	if bashBin, err := exec.LookPath("bash"); err == nil {
		shellCmd = []string{bashBin, "--norc", "--noprofile", "-i"}
	}

	binDir := t.TempDir()
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.Symlink("/bin/sleep", fakeClaude); err != nil {
		t.Fatal(err)
	}
	fakeCodex := filepath.Join(binDir, "codex")
	if err := os.Symlink("/bin/sleep", fakeCodex); err != nil {
		t.Fatal(err)
	}

	// 1. Plain idle user terminal remains user=true even inside an outer Claude Code session.
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: shellCmd, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })
	plainPeer := spawnUnownedSleep(t)
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == plainPeer {
			return userscope.TerminalUnit(plainTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	plainOp := control.Request{Method: "cli.operator"}
	if err := e.s.ControlGate(plainPeer, &plainOp); err != nil {
		t.Fatalf("clean plain user terminal refused on cli.operator: %v", err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }
	plainTreeOp := control.Request{Method: "cli.operator"}
	if err := e.s.ControlGate(plainTerm.PID, &plainTreeOp); err != nil {
		t.Fatalf("clean plain user terminal (tree) refused on cli.operator: %v", err)
	}

	// 2. Backgrounded `claude 60 &` in a plain terminal (shell stays foreground TPGID).
	bgTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: shellCmd, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(bgTerm.ID) })
	bgPidFile := filepath.Join(binDir, "srv-bg-claude.pid")
	if err := e.s.PTY.Input(bgTerm.ID, []byte(fmt.Sprintf("%s 60 >/dev/null 2>&1 & echo $! > %s\n", fakeClaude, bgPidFile))); err != nil {
		t.Fatal(err)
	}
	var bgPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(bgPidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 1 {
				if st, ok := procid.StatMeta(p); ok && !st.Zombie {
					if eng, aok := providers.AnyAgentProcessInPIDs([]int{p}); aok && eng == "claude" {
						if fgEng, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(bgTerm.PID)); fgEng == "" {
							bgPID = p
							break
						}
					}
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if bgPID <= 1 {
		t.Fatalf("timed out waiting for backgrounded non-foreground claude in %s", bgTerm.ID)
	}
	t.Cleanup(func() { _ = syscall.Kill(bgPID, syscall.SIGKILL) })

	// Verify foreground-only missed it, while ControlGate (both scope and tree) catches it.
	if eng, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(bgTerm.PID)); eng != "" {
		t.Fatalf("expected backgrounded claude outside foreground job, got %q", eng)
	}
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == plainPeer {
			return userscope.TerminalUnit(bgTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	for _, op := range []string{"cli.operator", "supervise.update", "gateway.pair"} {
		req := control.Request{Method: op}
		if err := e.s.ControlGate(plainPeer, &req); control.ExitCode(err) != control.CodeFailed || !req.Agent {
			t.Fatalf("backgrounded claude (scope) bypassed %s: err=%v req=%+v", op, err, req)
		}
	}
	promoteBG := control.Request{Method: "terminal.promote"}
	if err := e.s.ControlGate(plainPeer, &promoteBG); control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("backgrounded claude (scope) bypassed terminal.promote: err=%v", err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }
	for _, op := range []string{"cli.operator", "supervise.update", "gateway.pair"} {
		req := control.Request{Method: op}
		if err := e.s.ControlGate(bgTerm.PID, &req); control.ExitCode(err) != control.CodeFailed || !req.Agent {
			t.Fatalf("backgrounded claude (tree) bypassed %s: err=%v req=%+v", op, err, req)
		}
	}

	// 3. Stopped (SIGSTOP) `codex` in a plain terminal.
	stopTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: shellCmd, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(stopTerm.ID) })
	stopPidFile := filepath.Join(binDir, "srv-stop-codex.pid")
	if err := e.s.PTY.Input(stopTerm.ID, []byte(fmt.Sprintf("%s 60 >/dev/null 2>&1 & echo $! > %s\n", fakeCodex, stopPidFile))); err != nil {
		t.Fatal(err)
	}
	var stopPID int
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(stopPidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 1 {
				if st, ok := procid.StatMeta(p); ok && !st.Zombie {
					if eng, aok := providers.AnyAgentProcessInPIDs([]int{p}); aok && eng == "codex" {
						stopPID = p
						break
					}
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if stopPID <= 1 {
		t.Fatalf("timed out waiting for codex in %s", stopTerm.ID)
	}
	if err := syscall.Kill(stopPID, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP codex: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(stopPID, syscall.SIGCONT)
		_ = syscall.Kill(stopPID, syscall.SIGKILL)
	})

	scopeMembers = func(pid int) (string, []int, error) {
		if pid == plainPeer {
			return userscope.TerminalUnit(stopTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	for _, op := range []string{"cli.operator", "supervise.update", "gateway.pair"} {
		req := control.Request{Method: op}
		if err := e.s.ControlGate(plainPeer, &req); control.ExitCode(err) != control.CodeFailed || !req.Agent {
			t.Fatalf("stopped codex (scope) bypassed %s: err=%v req=%+v", op, err, req)
		}
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }
	for _, op := range []string{"cli.operator", "supervise.update", "gateway.pair"} {
		req := control.Request{Method: op}
		if err := e.s.ControlGate(stopTerm.PID, &req); control.ExitCode(err) != control.CodeFailed || !req.Agent {
			t.Fatalf("stopped codex (tree) bypassed %s: err=%v req=%+v", op, err, req)
		}
	}

	// 4. External/detached unmanaged `claude` OUTSIDE any ptyd terminal (not in tmux).
	extDir := t.TempDir()
	extClaude := filepath.Join(extDir, "claude")
	extChildFile := filepath.Join(extDir, "ext-child.pid")
	if err := os.WriteFile(extClaude, []byte("#!/bin/sh\nsleep 60 &\necho $! > \"$1\"\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	extCmd := exec.Command(extClaude, extChildFile)
	extCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := extCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-extCmd.Process.Pid, syscall.SIGKILL)
		_ = extCmd.Process.Kill()
		_ = extCmd.Wait()
	})
	var extChildPID int
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(extChildFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 1 {
				if st, ok := procid.StatMeta(p); ok && !st.Zombie {
					extChildPID = p
					break
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if extChildPID <= 1 {
		t.Fatal("timed out waiting for external unmanaged claude child")
	}

	for _, op := range []string{"cli.operator", "supervise.update", "gateway.pair", "gateway.revoke"} {
		req := control.Request{Method: op}
		err := e.s.ControlGate(extChildPID, &req)
		if control.ExitCode(err) != control.CodeFailed || !req.Agent || !strings.Contains(err.Error(), "Agent 进程（claude）不能直接执行 "+op) {
			t.Fatalf("external unmanaged claude child bypassed %s: err=%v req=%+v", op, err, req)
		}
	}
	cliReq := control.Request{Method: "cli.request"}
	if err := e.s.ControlGate(extChildPID, &cliReq); err != nil || !cliReq.Agent {
		t.Fatalf("external unmanaged claude cli.request = (%+v, %v), want Agent=true", cliReq, err)
	}
	newTermReq := control.Request{Method: "ui.terminal.new"}
	if err := e.s.ControlGate(extChildPID, &newTermReq); err != nil || !newTermReq.Agent {
		t.Fatalf("external unmanaged claude ui.terminal.new = (%+v, %v), want Agent=true", newTermReq, err)
	}
	if _, bound, err := e.s.ReviewCallerWorkspaces(context.Background(), control.Request{Peer: extChildPID}); !bound || control.ExitCode(err) != control.CodeFailed {
		t.Fatalf("ReviewCallerWorkspaces(unhosted external claude) = (bound=%v, err=%v), want bound=true CodeFailed", bound, err)
	}

	// Regression: unhosted external Agent CLI children must also fail closed across
	// non-create ui.*, agent.continue, task.wake-queue, task.stuck,
	// worktree.protection, and index.def/index.symbols.
	for _, op := range []string{"ui.open", "ui.terminal.focus"} {
		uiReq := control.Request{Method: op}
		err := e.s.ControlGate(extChildPID, &uiReq)
		if control.ExitCode(err) != control.CodeFailed || !uiReq.Agent || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
			t.Fatalf("external unmanaged claude %s = (%+v, %v), want Agent=true CodeFailed", op, uiReq, err)
		}
	}

	contReq := control.Request{Method: "agent.continue", Params: json.RawMessage(`{"run":"v146-unhosted-target","action":"cancel"}`)}
	if err := e.s.ControlGate(extChildPID, &contReq); err != nil {
		t.Fatalf("ControlGate(unhosted external claude, agent.continue) = %v, want gate pass to handler fail-closed", err)
	}
	contReq.Peer = extChildPID
	if _, err := e.s.handleContinueControl(context.Background(), contReq); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("handleContinueControl(unhosted external claude) = %v, want CodeFailed workspace binding error", err)
	}

	wakeReq := control.Request{Method: "task.wake-queue"}
	if err := e.s.ControlGate(extChildPID, &wakeReq); err != nil {
		t.Fatalf("ControlGate(unhosted external claude, task.wake-queue) = %v, want gate pass to handler fail-closed", err)
	}
	wakeReq.Peer = extChildPID
	if _, err := e.s.handleTaskWakeQueueControl(context.Background(), wakeReq); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的任务或团队身份") {
		t.Fatalf("handleTaskWakeQueueControl(unhosted external claude) = %v, want CodeFailed identity error", err)
	}

	stuckReq := control.Request{Method: "task.stuck", Params: json.RawMessage(`{"ids":["t-unhosted"]}`)}
	if err := e.s.ControlGate(extChildPID, &stuckReq); err != nil {
		t.Fatalf("ControlGate(unhosted external claude, task.stuck) = %v, want gate pass to handler fail-closed", err)
	}
	stuckReq.Peer = extChildPID
	if _, err := e.s.handleTaskStuckControl(context.Background(), stuckReq); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("handleTaskStuckControl(unhosted external claude) = %v, want CodeFailed workspace binding error", err)
	}

	wtParams, err := json.Marshal(worktreeProtectionParams{Paths: []string{repo}})
	if err != nil {
		t.Fatal(err)
	}
	wtReq := control.Request{Method: "worktree.protection", Params: wtParams}
	if err := e.s.ControlGate(extChildPID, &wtReq); err != nil {
		t.Fatalf("ControlGate(unhosted external claude, worktree.protection) = %v, want gate pass to handler fail-closed", err)
	}
	wtReq.Peer = extChildPID
	if _, err := e.s.handleWorktreeProtectionControl(context.Background(), wtReq); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("handleWorktreeProtectionControl(unhosted external claude) = %v, want CodeFailed workspace binding error", err)
	}

	for _, tc := range []struct {
		method string
		def    bool
		params indexParams
	}{
		{method: "index.def", def: true, params: indexParams{Name: "Foo", WS: ws.ID, Cwd: repo}},
		{method: "index.symbols", def: false, params: indexParams{Query: "Foo", WS: ws.ID, Cwd: repo}},
	} {
		raw, err := json.Marshal(tc.params)
		if err != nil {
			t.Fatal(err)
		}
		idxReq := control.Request{Method: tc.method, Params: raw}
		if err := e.s.ControlGate(extChildPID, &idxReq); err != nil {
			t.Fatalf("ControlGate(unhosted external claude, %s) = %v, want gate pass to handler fail-closed", tc.method, err)
		}
		idxReq.Peer = extChildPID
		if _, err := e.s.indexQuery(context.Background(), idxReq, tc.def); control.ExitCode(err) != control.CodeFailed || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
			t.Fatalf("indexQuery(unhosted external claude, %s) = %v, want CodeFailed workspace binding error", tc.method, err)
		}
	}
}
