package server

import (
	"context"
	"encoding/json"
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
	"loom/internal/usagestats"
)

// Regression for cmd-upstream-gate-cli-request-breaks-nonfull-checks-and-restricted-tasks:
// task.upstream-gate must be allowlisted in taskMethods and readOnlyCap so
// non-full background tasks, automatic/confirmed checks, and restricted
// interactive Agents (below AutonomyFull) can read upstream gate status while
// still enforcing parameter validation, forged LOOM_RUN_ID rejection, and
// forged req.Task clearing.
func TestControlGateTaskUpstreamGateAllowsRestrictedTasksChecksAndAgents(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")
	t.Setenv("LOOM_TASK_ID", "")
	origScope, origInherited := scopeMembers, inheritedDaemonScope
	t.Cleanup(func() {
		scopeMembers = origScope
		inheritedDaemonScope = origInherited
	})
	inheritedDaemonScope = ""
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	now := time.Now().UTC()
	repo1, _ := e.repos()
	ws1 := e.workspace(repo1)
	base := t.TempDir()

	// Seed restricted interactive Agents across all non-full autonomies.
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		runID := "ug-run-" + autonomy
		if err := store.Create(model.Manifest{
			ID: runID, WorkspaceID: ws1, Autonomy: autonomy, Created: now, Profile: model.Profile{Engine: "claude"},
		}); err != nil {
			t.Fatal(err)
		}
		p := exec.Command("/bin/sleep", "60")
		if err := p.Start(); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(runID, "runtime.json", model.Runtime{
			PID: p.Process.Pid, ProcessStart: providers.ProcessStart(p.Process.Pid), Started: now,
		}); err != nil {
			_ = p.Process.Kill()
			_ = p.Wait()
			t.Fatal(err)
		}
		req := control.Request{Method: "task.upstream-gate", Task: "forged-task"}
		err := e.s.ControlGate(p.Process.Pid, &req)
		_ = p.Process.Kill()
		_ = p.Wait()
		if err != nil {
			t.Fatalf("ControlGate(interactive %s, task.upstream-gate) rejected: %v", autonomy, err)
		}
		if req.Task != "" {
			t.Fatalf("ControlGate(interactive %s, task.upstream-gate) did not clear forged req.Task: %+v", autonomy, req)
		}
	}

	// Forged LOOM_RUN_ID must still be rejected with CodeUsage.
	unownedPID := spawnUnownedSleep(t)
	forgedRun := control.Request{Method: "task.upstream-gate", Run: "ug-run-readonly"}
	if err := e.s.ControlGate(unownedPID, &forgedRun); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("ControlGate(forged LOOM_RUN_ID, task.upstream-gate) = %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}

	// Reparented interactive Agent inside argo-term-* scope with LOOM_RUN_ID set must also be allowed.
	reparentedPID := spawnUnownedSleep(t)
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == reparentedPID {
			return "argo-term-ug-reparented.scope", []int{pid}, nil
		}
		return "", nil, nil
	}
	reparentedReq := control.Request{Method: "task.upstream-gate"}
	if err := e.s.ControlGate(reparentedPID, &reparentedReq); err != nil {
		t.Fatalf("ControlGate(reparented term scope, task.upstream-gate) failed: %v", err)
	}
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}

	// Background tasks across all autonomies (readonly, workspace, workspace-shell, full)
	// must be allowed to call task.upstream-gate (while cli.request is still refused below full).
	for _, autonomy := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		bgProc := exec.Command("/bin/sleep", "60")
		if err := bgProc.Start(); err != nil {
			t.Fatal(err)
		}
		id := "ug-bg-" + autonomy
		dir := filepath.Join(tasksDir, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		meta := providers.TaskMeta{
			ID: id, ProtocolVersion: providers.TaskProtocolVersion,
			Run: "ug-run-full", Autonomy: autonomy, Status: providers.TaskRunning,
			Workdir: base, Created: now,
			PID: bgProc.Process.Pid, ProcessStart: providers.ProcessStart(bgProc.Process.Pid),
		}
		b, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		ugReq := control.Request{Method: "task.upstream-gate"}
		ugErr := e.s.ControlGate(bgProc.Process.Pid, &ugReq)

		cliReq := control.Request{Method: "cli.request", Params: json.RawMessage(`{"method":"GET","path":"/api/upstream/gate"}`)}
		cliErr := e.s.ControlGate(bgProc.Process.Pid, &cliReq)

		_ = bgProc.Process.Kill()
		_ = bgProc.Wait()
		_ = os.RemoveAll(dir)

		if ugErr != nil {
			t.Fatalf("ControlGate(bg %s, task.upstream-gate) failed: %v", autonomy, ugErr)
		}
		if autonomy != providers.AutonomyFull && cliErr == nil {
			t.Fatalf("ControlGate(bg %s, cli.request) unexpectedly allowed", autonomy)
		}
	}

	// End-to-end RegisterTaskUpstreamGateControl over control.sock from a restricted
	// readonly background task (current process bound as readonly task).
	selfTaskID := "ug-self-readonly"
	selfTaskDir := filepath.Join(tasksDir, selfTaskID)
	if err := os.MkdirAll(selfTaskDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(selfTaskDir) })
	selfMeta := providers.TaskMeta{
		ID: selfTaskID, ProtocolVersion: providers.TaskProtocolVersion,
		Run: "ug-run-readonly", Autonomy: providers.AutonomyReadonly, Status: providers.TaskRunning,
		Workdir: base, Created: now,
		PID: os.Getpid(), ProcessStart: providers.ProcessStart(os.Getpid()),
	}
	selfBytes, _ := json.Marshal(selfMeta)
	if err := os.WriteFile(filepath.Join(selfTaskDir, "meta.json"), selfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	wantRetry := now.Add(10 * time.Minute).Truncate(time.Second)
	wantResp := usagestats.UpstreamGateResponse{
		UpstreamGate: providers.UpstreamGate{
			Allowed: false, Mode: providers.UpstreamHold, Limit: 0,
			Reason: "上游异常，暂缓 10 分钟", WaitSec: 600, RetryAt: wantRetry,
		},
		Burst: &usagestats.UpstreamBurst{Kind: "no_eligible_upstream", Errors: 6, Sessions: 3},
	}
	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	RegisterTaskUpstreamGateControl(ctrl, func() (usagestats.UpstreamGateResponse, error) {
		return wantResp, nil
	})
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Non-empty params must fail with CodeUsage.
	if err := control.CallWithoutClaims(ctx, "task.upstream-gate", map[string]any{"extra": true}, nil); control.ExitCode(err) != control.CodeUsage {
		t.Fatalf("non-empty params got %v (code %d), want CodeUsage", err, control.ExitCode(err))
	}

	// Readonly task must receive exact UpstreamGateResponse payload.
	var got usagestats.UpstreamGateResponse
	if err := control.CallWithoutClaims(ctx, "task.upstream-gate", nil, &got); err != nil {
		t.Fatalf("readonly task task.upstream-gate RPC failed: %v", err)
	}
	if got.Allowed != wantResp.Allowed || got.Mode != wantResp.Mode || got.Reason != wantResp.Reason ||
		got.WaitSec != wantResp.WaitSec || !got.RetryAt.Equal(wantResp.RetryAt) ||
		got.Burst == nil || got.Burst.Kind != wantResp.Burst.Kind || got.Burst.Errors != wantResp.Burst.Errors {
		t.Fatalf("task.upstream-gate response = %+v, want %+v", got, wantResp)
	}
	if got.Burst != nil && !strings.Contains(got.Reason, "上游异常") {
		t.Fatalf("unexpected reason: %q", got.Reason)
	}
}
