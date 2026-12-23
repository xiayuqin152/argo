package providers

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// callerNestedFixtureProcess spawns an outer process whose argv is
// `/bin/sh <outerArgs...>` which in turn spawns an inner process whose argv is
// `/bin/sh <innerArgs...>`, both staying alive on stdin until cleanup.
func callerNestedFixtureProcess(t *testing.T, outerArgs, innerArgs []string) (outerRT, innerRT model.Runtime) {
	t.Helper()
	outerDir := t.TempDir()
	innerDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(innerDir, innerArgs[0]), []byte("read line\n"), 0600); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "inner.pid")
	var quotedInner []string
	for _, a := range innerArgs {
		quotedInner = append(quotedInner, "'"+strings.ReplaceAll(a, "'", `'\''`)+"'")
	}
	outerScript := "exec 3<&0\n" +
		"cd '" + innerDir + "' && /bin/sh " + strings.Join(quotedInner, " ") + " <&3 &\n" +
		"child=$!\n" +
		"printf '%d\\n' \"$child\" > '" + pidFile + ".tmp' && mv '" + pidFile + ".tmp' '" + pidFile + "'\n" +
		"wait \"$child\"\n"
	if err := os.WriteFile(filepath.Join(outerDir, outerArgs[0]), []byte(outerScript), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", outerArgs...)
	cmd.Dir = outerDir
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		in.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	deadline := time.Now().Add(5 * time.Second)
	var innerPID int
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				innerPID = p
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("nested fixture inner process never reported PID")
		}
		time.Sleep(10 * time.Millisecond)
	}
	outerRT = model.Runtime{PID: cmd.Process.Pid, ProcessStart: ProcessStart(cmd.Process.Pid), Started: time.Now()}
	innerRT = model.Runtime{PID: innerPID, ProcessStart: ProcessStart(innerPID), Started: time.Now()}
	if outerRT.ProcessStart == "" || innerRT.ProcessStart == "" {
		t.Fatalf("missing process start tokens: outer=%+v inner=%+v", outerRT, innerRT)
	}
	return outerRT, innerRT
}

func TestAgentRunsFromPeerRejectsNestedWrappers(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("distinct-runs", func(t *testing.T) {
		taskTestEnvironment(t)
		outerRT, innerRT := callerNestedFixtureProcess(
			t,
			[]string{"_agent", "run-outer", "--"},
			[]string{"_agent", "run-inner", "--"},
		)
		callerFixtureRun(t, "run-outer", outerRT)
		callerFixtureRun(t, "run-inner", innerRT)

		if run, err := AgentRunFromPeer(innerRT.PID); err == nil {
			t.Fatalf("nested wrappers accepted by AgentRunFromPeer: %q", run)
		}
		if run, err := AgentRunFromPeerReadOnly(innerRT.PID); err == nil {
			t.Fatalf("nested wrappers accepted by AgentRunFromPeerReadOnly: %q", run)
		}
		if id, err := PeerIdentityReadOnly(innerRT.PID, "", ""); err == nil {
			t.Fatalf("nested wrappers accepted by PeerIdentityReadOnly: %+v", id)
		}
		if run, err := TaskRunIdentity(innerRT.PID, "", ""); err == nil {
			t.Fatalf("nested wrappers accepted by TaskRunIdentity: %q", run)
		}
	})

	t.Run("same-run-two-pids", func(t *testing.T) {
		taskTestEnvironment(t)
		_, innerRT := callerNestedFixtureProcess(
			t,
			[]string{"_agent", "run-same", "--"},
			[]string{"_agent", "run-same", "--"},
		)
		callerFixtureRun(t, "run-same", innerRT)
		if run, err := AgentRunFromPeer(innerRT.PID); err == nil {
			t.Fatalf("duplicate nested wrapper for same run accepted: %q", run)
		}
	})
}

func TestCallerAutonomyCapCombinesAllLiveAncestorRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	// Outer ancestor (os.Getpid(), non-wrapper) is readonly; direct child
	// (non-wrapper sleep) is registered as full. AgentRunFromPeer still returns
	// the nearer run ("inner-full") for TestControlGate compatibility, while
	// PeerIdentityReadOnly and callerTaskCap enforce the strictest autonomy cap
	// across ALL live ancestor runs.
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	writeRun := func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{Version: 1, ID: id, Autonomy: autonomy, CWD: t.TempDir(), Created: time.Now()}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		rt := model.Runtime{PID: pid, ProcessStart: ProcessStart(pid), Started: time.Now()}
		if err := store.Write(id, "runtime.json", rt); err != nil {
			t.Fatal(err)
		}
	}
	writeRun("outer-ro", AutonomyReadonly, os.Getpid())
	writeRun("inner-full", AutonomyFull, child.Process.Pid)

	if run, err := AgentRunFromPeer(child.Process.Pid); err != nil || run != "inner-full" {
		t.Fatalf("AgentRunFromPeer(child) = (%q, %v), want (\"inner-full\", nil)", run, err)
	}
	id, err := PeerIdentityReadOnly(child.Process.Pid, "", "")
	if err != nil {
		t.Fatalf("PeerIdentityReadOnly(child): %v", err)
	}
	if id.Limit != AutonomyReadonly || id.From != "outer-ro" || !id.FromAgent {
		t.Fatalf("PeerIdentityReadOnly(child) cap = %+v, want Limit=readonly From=outer-ro FromAgent=true", id)
	}

	// Verify callerTaskCap() also combines ancestor runs (parent=readonly, self=full).
	parent := os.Getppid()
	if parent > 1 && ProcessStart(parent) != "" {
		writeRun("parent-shell", AutonomyShell, parent)
		// Replace os.Getpid() with full so parent-shell is strictly outer.
		if dir, err := store.Dir("outer-ro"); err == nil {
			_ = os.RemoveAll(dir)
		}
		writeRun("self-full", AutonomyFull, os.Getpid())
		level, from, fromAgent, err := callerTaskCap()
		if err != nil {
			t.Fatalf("callerTaskCap: %v", err)
		}
		if level != AutonomyShell || from != "parent-shell" || !fromAgent {
			t.Fatalf("callerTaskCap = (%q, %q, %v), want (%q, \"parent-shell\", true)", level, from, fromAgent, AutonomyShell)
		}
	}
}

func TestVerifyAgentRunCaller(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)

	// Unaffiliated caller (test harness) is allowed only when runtime.json does not exist.
	if err := VerifyAgentRunCaller(os.Getpid(), "run-a", ""); err != nil {
		t.Fatalf("unaffiliated caller rejected without runtime.json: %v", err)
	}
	// Empty targetRun always fails closed even when no _agent wrapper is in ancestry.
	if err := VerifyAgentRunCaller(os.Getpid(), "", ""); err == nil {
		t.Fatal("empty targetRun accepted without wrapper")
	}
	// Claimed LOOM_TASK_ID is always rejected.
	if err := VerifyAgentRunCaller(os.Getpid(), "run-a", "task-1"); err == nil {
		t.Fatal("claimed LOOM_TASK_ID accepted")
	}
	// Unknown / init peer is rejected.
	if err := VerifyAgentRunCaller(1, "run-a", ""); err == nil {
		t.Fatal("PID 1 accepted")
	}

	// Matching live wrapper is allowed; foreign wrapper and external non-_agent caller are rejected.
	rtA := callerFixtureProcess(t, "_agent", "run-a", "--")
	callerFixtureRun(t, "run-a", rtA)
	if err := VerifyAgentRunCaller(rtA.PID, "run-a", ""); err != nil {
		t.Fatalf("matching live wrapper rejected: %v", err)
	}
	if err := VerifyAgentRunCaller(rtA.PID, "run-b", ""); err == nil {
		t.Fatal("foreign wrapper accepted for run-b")
	}
	if err := VerifyAgentRunCaller(os.Getpid(), "run-a", ""); err == nil {
		t.Fatal("external non-_agent caller accepted against live runtime.json")
	}

	// Synthetic non-wrapper ancestor matching live runtime.json is still allowed.
	selfRT := model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: time.Now()}
	callerFixtureRun(t, "run-self-rt", selfRT)
	if err := VerifyAgentRunCaller(os.Getpid(), "run-self-rt", ""); err != nil {
		t.Fatalf("synthetic self runtime.json ancestor rejected: %v", err)
	}

	// Exited, zero-PID, and corrupt runtime.json fail closed for non-_agent callers too.
	exitedNonWrapper := selfRT
	exitedAt := time.Now()
	exitedNonWrapper.Exited = &exitedAt
	callerFixtureRun(t, "run-exited-rt", exitedNonWrapper)
	if err := VerifyAgentRunCaller(os.Getpid(), "run-exited-rt", ""); err == nil {
		t.Fatal("exited runtime.json accepted for non-_agent caller")
	}
	callerFixtureRun(t, "run-zero-rt", model.Runtime{})
	if err := VerifyAgentRunCaller(os.Getpid(), "run-zero-rt", ""); err == nil {
		t.Fatal("zero-PID runtime.json accepted for non-_agent caller")
	}
	callerFixtureRun(t, "run-corrupt-rt", selfRT)
	if dir, err := store.Dir("run-corrupt-rt"); err == nil {
		if err := os.WriteFile(filepath.Join(dir, "runtime.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := VerifyAgentRunCaller(os.Getpid(), "run-corrupt-rt", ""); err == nil {
		t.Fatal("corrupt runtime.json accepted for non-_agent caller")
	}

	// Matching wrapper with exited/mismatched runtime is rejected.
	exited := rtA
	now := time.Now()
	exited.Exited = &now
	if err := store.Write("run-a", "runtime.json", exited); err != nil {
		t.Fatal(err)
	}
	if err := VerifyAgentRunCaller(rtA.PID, "run-a", ""); err == nil {
		t.Fatal("exited wrapper accepted")
	}
	if err := store.Write("run-a", "runtime.json", rtA); err != nil {
		t.Fatal(err)
	}

	// Nested wrappers are rejected even when inner matches targetRun.
	outerRT, innerRT := callerNestedFixtureProcess(
		t,
		[]string{"_agent", "run-b", "--"},
		[]string{"_agent", "run-c", "--"},
	)
	callerFixtureRun(t, "run-b", outerRT)
	callerFixtureRun(t, "run-c", innerRT)
	if err := VerifyAgentRunCaller(innerRT.PID, "run-c", ""); err == nil {
		t.Fatal("nested wrapper accepted")
	}

	// Task runner and owner argvs are rejected.
	for _, argv := range [][]string{
		{"task", "_run", "t1"},
		{"task", "_check", "t2"},
		{"task", "_mutate", "t3"},
		{taskProcessOwnerArg, "t4"},
	} {
		rt := callerFixtureProcess(t, argv...)
		if err := VerifyAgentRunCaller(rt.PID, "run-a", ""); err == nil {
			t.Fatalf("task runner argv %v accepted", argv)
		}
	}

	// Task and runner cgroup scopes are rejected.
	standInCgroups(t, map[int]string{
		rtA.PID: cgroupV2(taskScopeUnit("t-scoped", "r0")),
	})
	if err := VerifyAgentRunCaller(rtA.PID, "run-a", ""); err == nil {
		t.Fatal("task cgroup scope accepted")
	}
	standInCgroups(t, map[int]string{
		rtA.PID: cgroupV2(runnerScopeUnit("t-runner")),
	})
	if err := VerifyAgentRunCaller(rtA.PID, "run-a", ""); err == nil {
		t.Fatal("runner cgroup scope accepted")
	}
	standInCgroups(t, map[int]string{})

	// Orphaned/reparented double-forked process is rejected.
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")
	spawn := exec.Command("/bin/sh", "-c", `(sleep 30 & pid=$!; printf '%d\n' "$pid" > "$1.tmp" && mv "$1.tmp" "$1")`, "sh", pidFile)
	if err := spawn.Run(); err != nil {
		t.Fatalf("spawn orphan: %v", err)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read orphan pid: %v", err)
	}
	orphanPID, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || orphanPID <= 0 {
		t.Fatalf("invalid orphan pid %q: %v", string(b), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(orphanPID); err == nil {
			_ = p.Kill()
		}
	})
	// Wait briefly for the intermediate subshell to exit so orphanPID is reparented.
	// Target a run without runtime.json so this genuinely exercises isOrphanedChain.
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := VerifyAgentRunCaller(orphanPID, "run-orphan-no-rt", ""); err != nil {
			if !strings.Contains(err.Error(), "孤儿进程") {
				t.Fatalf("expected orphan error for reparented process, got: %v", err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphaned double-forked process %d was accepted", orphanPID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestIsOrphanedParentFailClosed(t *testing.T) {
	if !IsOrphanedParent(0) || !IsOrphanedParent(1) {
		t.Fatal("init/non-positive parent must be treated as orphaned")
	}
	if !IsOrphanedParent(math.MaxInt32) {
		t.Fatal("unreadable/missing parent must fail closed as orphaned")
	}
	if IsOrphanedParent(os.Getpid()) {
		t.Fatalf("live test process %d unexpectedly marked orphaned", os.Getpid())
	}
}
