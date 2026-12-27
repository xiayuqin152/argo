package providers

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func spawnArgvSleeper(t *testing.T, scriptBody string, args []string, extraEnv map[string]string) (pid int, start string, cleanup func()) {
	t.Helper()
	dir := t.TempDir()
	ready := filepath.Join(dir, "ready.pid")
	if err := os.WriteFile(filepath.Join(dir, args[0]), []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", args...)
	cmd.Dir = dir
	env := stripTaskCallerEnv(os.Environ())
	env = append(env, "READY_PID_FILE="+ready)
	for k, v := range extraEnv {
		env = stripEnvKey(env, k)
		if v != "" {
			env = append(env, k+"="+v)
		}
	}
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(stop)
	awaitTaskCondition(t, func() bool {
		b, err := os.ReadFile(ready)
		return err == nil && strings.TrimSpace(string(b)) != ""
	})
	b, err := os.ReadFile(ready)
	if err != nil {
		t.Fatal(err)
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 1 {
		t.Fatalf("bad sleeper pid %q (%v)", string(b), err)
	}
	start = ProcessStart(pid)
	if start == "" {
		t.Fatalf("missing start token for sleeper pid %d", pid)
	}
	return pid, start, stop
}

func TestIsTrustedTaskRunnerPeer(t *testing.T) {
	if isolate(t) {
		return
	}
	_ = taskTestEnvironment(t)
	now := time.Now().UTC()
	sleepScript := `printf '%d\n' "$$" > "$READY_PID_FILE.tmp" && mv "$READY_PID_FILE.tmp" "$READY_PID_FILE"
sleep 60
`
	reportedCoord := func() *TaskCoordination {
		return &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true}
	}
	reportedDone := func() *TaskReport {
		return &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}}
	}

	t.Run("ended-run-runner-and-check-waiting-runners-trusted", func(t *testing.T) {
		// 1. Ended task whose `task _run <id>` runner is finishing in defer drainQueueAfterRunner.
		runPID, runStart, stopRun := spawnArgvSleeper(t, sleepScript, []string{"task", "_run", "t-ended-run"}, nil)
		defer stopRun()
		writeTaskFixture(t, TaskMeta{
			ID: "t-ended-run", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
			Run: "run-team-b", Workdir: t.TempDir(), Status: TaskDone,
			Created: now, Finished: &now, RunnerPID: runPID, RunnerStart: runStart,
		}, "ended")
		if !IsTrustedTaskRunnerPeer(runPID) {
			t.Fatalf("IsTrustedTaskRunnerPeer(ended task _run pid=%d) = false, want true", runPID)
		}

		// 2. Check-waiting `task _run <id>` during waitCheckSlot (taskCheckPIDAncestryActive == true).
		waitRunPID, waitRunStart, stopWaitRun := spawnArgvSleeper(t, sleepScript, []string{"task", "_run", "t-wait-run"}, nil)
		defer stopWaitRun()
		writeTaskFixture(t, TaskMeta{
			ID: "t-wait-run", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
			Run: "run-team-b", Workdir: t.TempDir(), Status: TaskDone, Outcome: OutcomeReportedDone,
			Coordination: reportedCoord(), Report: reportedDone(),
			Created: now, Finished: &now, RunnerPID: waitRunPID, RunnerStart: waitRunStart,
			CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
			Check:     &TaskCheck{State: checkRunning, Queued: &now},
		}, "wait-run")
		if !taskCheckPIDAncestryActive(mustRead(t, "t-wait-run")) {
			t.Fatal("fixture t-wait-run expected taskCheckPIDAncestryActive == true")
		}
		if !IsTrustedTaskRunnerPeer(waitRunPID) {
			t.Fatalf("IsTrustedTaskRunnerPeer(waitCheckSlot task _run pid=%d) = false, want true", waitRunPID)
		}

		// 3. Confirmed check `task _check <id>` runner during waitCheckSlot.
		chkPID, chkStart, stopChk := spawnArgvSleeper(t, sleepScript, []string{"task", "_check", "t-wait-chk"}, nil)
		defer stopChk()
		writeTaskFixture(t, TaskMeta{
			ID: "t-wait-chk", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
			Run: "run-team-b", Workdir: t.TempDir(), Status: TaskDone, Outcome: OutcomeReportedDone,
			Coordination: reportedCoord(), Report: reportedDone(),
			Created: now, Finished: &now, RunnerPID: chkPID, RunnerStart: chkStart,
			CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceRepo, ConfirmedAt: &now},
			Check:     &TaskCheck{State: checkRunning, Queued: &now},
		}, "wait-chk")
		if !taskCheckPIDAncestryActive(mustRead(t, "t-wait-chk")) {
			t.Fatal("fixture t-wait-chk expected taskCheckPIDAncestryActive == true")
		}
		if !IsTrustedTaskRunnerPeer(chkPID) {
			t.Fatalf("IsTrustedTaskRunnerPeer(waitCheckSlot task _check pid=%d) = false, want true", chkPID)
		}
	})

	t.Run("rejects-spoofed-descendant-worker-cgroup-env-agent-and-mismatches", func(t *testing.T) {
		// 1. Wrong RunnerStart or missing task -> false.
		p1, _, stop1 := spawnArgvSleeper(t, sleepScript, []string{"task", "_run", "t-bad-start"}, nil)
		defer stop1()
		writeTaskFixture(t, TaskMeta{
			ID: "t-bad-start", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
			Workdir: t.TempDir(), Status: TaskDone, Created: now, Finished: &now,
			RunnerPID: p1, RunnerStart: "wrong-start-token",
		}, "bad-start")
		if IsTrustedTaskRunnerPeer(p1) {
			t.Fatal("accepted runner with mismatched RunnerStart")
		}

		// 2. Non-_run/_check subcommand (`task _mutate`) or extra argv -> false.
		mutPID, mutStart, stopMut := spawnArgvSleeper(t, sleepScript, []string{"task", "_mutate", "t-mut"}, nil)
		defer stopMut()
		writeTaskFixture(t, TaskMeta{
			ID: "t-mut", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Workdir: t.TempDir(), Status: TaskDone, Created: now, Finished: &now,
			RunnerPID: mutPID, RunnerStart: mutStart,
		}, "mut")
		if IsTrustedTaskRunnerPeer(mutPID) {
			t.Fatal("accepted task _mutate runner as trusted queue wake peer")
		}

		extraPID, extraStart, stopExtra := spawnArgvSleeper(t, sleepScript, []string{"task", "_run", "t-extra", "--extra"}, nil)
		defer stopExtra()
		writeTaskFixture(t, TaskMeta{
			ID: "t-extra", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Workdir: t.TempDir(), Status: TaskDone, Created: now, Finished: &now,
			RunnerPID: extraPID, RunnerStart: extraStart,
		}, "extra")
		if IsTrustedTaskRunnerPeer(extraPID) {
			t.Fatal("accepted task _run with unexpected extra args")
		}

		// 3. Process carrying LOOM_TASK_ID or LOOM_RUN_ID in launch env -> false.
		for _, tc := range []struct {
			id  string
			key string
			val string
		}{
			{"t-has-task-env", "LOOM_TASK_ID", "t-has-task-env"},
			{"t-has-run-env", "LOOM_RUN_ID", "run-abc"},
		} {
			pid, st, stop := spawnArgvSleeper(t, sleepScript, []string{"task", "_run", tc.id}, map[string]string{tc.key: tc.val})
			writeTaskFixture(t, TaskMeta{
				ID: tc.id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
				Workdir: t.TempDir(), Status: TaskDone, Created: now, Finished: &now,
				RunnerPID: pid, RunnerStart: st,
			}, tc.id)
			got := IsTrustedTaskRunnerPeer(pid)
			stop()
			if got {
				t.Fatalf("accepted runner carrying %s=%s", tc.key, tc.val)
			}
		}

		// 4. Process inside an argo-task-* / loom-task-* worker cgroup -> false.
		cgPID, cgStart, stopCG := spawnArgvSleeper(t, sleepScript, []string{"task", "_run", "t-worker-cg"}, nil)
		defer stopCG()
		writeTaskFixture(t, TaskMeta{
			ID: "t-worker-cg", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
			Workdir: t.TempDir(), Status: TaskDone, Created: now, Finished: &now,
			RunnerPID: cgPID, RunnerStart: cgStart,
		}, "cg")
		origProcCgroup := procCgroup
		t.Cleanup(func() { procCgroup = origProcCgroup })
		for _, unit := range []string{"argo-task-t-worker-cg-r1.scope", "loom-task-t-worker-cg-check.scope"} {
			procCgroup = func(pid int) ([]byte, error) {
				if pid == cgPID {
					return []byte("0::/user.slice/user-1000.slice/user@1000.service/app.slice/" + unit + "\n"), nil
				}
				return origProcCgroup(pid)
			}
			if IsTrustedTaskRunnerPeer(cgPID) {
				t.Fatalf("accepted peer inside worker cgroup %s", unit)
			}
		}
		procCgroup = origProcCgroup

		// 5. Child/descendant of a runner (even with spoofed `task _run <id>` argv) -> false.
		dir := t.TempDir()
		childPIDFile := filepath.Join(dir, "child.pid")
		childBody := `printf '%d\n' "$$" > "` + childPIDFile + `.tmp" && mv "` + childPIDFile + `.tmp" "` + childPIDFile + `"
sleep 60
`
		if err := os.WriteFile(filepath.Join(dir, "task"), []byte(childBody), 0o600); err != nil {
			t.Fatal(err)
		}
		parentScript := `printf '%d\n' "$$" > "$READY_PID_FILE.tmp" && mv "$READY_PID_FILE.tmp" "$READY_PID_FILE"
cd "` + dir + `" && /bin/sh task _run t-parent-runner &
wait
`
		parentPID, parentStart, stopParent := spawnArgvSleeper(t, parentScript, []string{"task", "_run", "t-parent-runner"}, nil)
		defer stopParent()
		awaitTaskCondition(t, func() bool {
			b, err := os.ReadFile(childPIDFile)
			return err == nil && strings.TrimSpace(string(b)) != ""
		})
		cb, err := os.ReadFile(childPIDFile)
		if err != nil {
			t.Fatal(err)
		}
		childPID, err := strconv.Atoi(strings.TrimSpace(string(cb)))
		if err != nil || childPID <= 1 {
			t.Fatalf("bad child pid %q", string(cb))
		}
		t.Cleanup(func() {
			if proc, err := os.FindProcess(childPID); err == nil {
				_ = proc.Kill()
			}
		})
		writeTaskFixture(t, TaskMeta{
			ID: "t-parent-runner", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
			Workdir: t.TempDir(), Status: TaskDone, Created: now, Finished: &now,
			RunnerPID: parentPID, RunnerStart: parentStart,
		}, "parent")
		if !IsTrustedTaskRunnerPeer(parentPID) {
			t.Fatalf("parent runner itself should be trusted")
		}
		if IsTrustedTaskRunnerPeer(childPID) {
			t.Fatalf("descendant of runner must NOT be trusted")
		}

		// 6. Enclosing interactive Agent wrapper (`_agent <run> --`) -> false.
		wrapDir := t.TempDir()
		innerPIDFile := filepath.Join(wrapDir, "inner.pid")
		innerBody := `printf '%d\n' "$$" > "` + innerPIDFile + `.tmp" && mv "` + innerPIDFile + `.tmp" "` + innerPIDFile + `"
sleep 60
`
		if err := os.WriteFile(filepath.Join(wrapDir, "task"), []byte(innerBody), 0o600); err != nil {
			t.Fatal(err)
		}
		wrapperScript := `printf '%d\n' "$$" > "$READY_PID_FILE.tmp" && mv "$READY_PID_FILE.tmp" "$READY_PID_FILE"
cd "` + wrapDir + `" && /bin/sh task _run t-under-agent &
wait
`
		wrapPID, wrapStart, stopWrap := spawnArgvSleeper(t, wrapperScript, []string{"_agent", "run-enclosing-1", "--"}, nil)
		defer stopWrap()
		if err := store.Create(model.Manifest{Version: 2, ID: "run-enclosing-1", Autonomy: AutonomyFull, CWD: wrapDir, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-enclosing-1", "runtime.json", model.Runtime{PID: wrapPID, ProcessStart: wrapStart, Started: now}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if d, err := store.Dir("run-enclosing-1"); err == nil {
				_ = os.RemoveAll(d)
			}
		})
		awaitTaskCondition(t, func() bool {
			b, err := os.ReadFile(innerPIDFile)
			return err == nil && strings.TrimSpace(string(b)) != ""
		})
		ib, err := os.ReadFile(innerPIDFile)
		if err != nil {
			t.Fatal(err)
		}
		innerPID, err := strconv.Atoi(strings.TrimSpace(string(ib)))
		if err != nil || innerPID <= 1 {
			t.Fatalf("bad inner pid %q", string(ib))
		}
		t.Cleanup(func() {
			if proc, err := os.FindProcess(innerPID); err == nil {
				_ = proc.Kill()
			}
		})
		innerStart := ProcessStart(innerPID)
		writeTaskFixture(t, TaskMeta{
			ID: "t-under-agent", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Workdir: t.TempDir(), Status: TaskDone, Created: now, Finished: &now,
			RunnerPID: innerPID, RunnerStart: innerStart,
		}, "under-agent")
		if IsTrustedTaskRunnerPeer(innerPID) {
			t.Fatal("accepted peer with enclosing interactive _agent wrapper")
		}
	})
}

func TestWakeQueueForPeerImmediateDrainOnceWhenDrainLockHeld(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()

	// Set operator env vars in the daemon process.
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:19191")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:19192")
	t.Setenv("ARGO_DAEMON_OPERATOR_MARKER", "present-from-daemon")

	argsLog := filepath.Join(dir, "drain.args")
	envLog := filepath.Join(dir, "drain.env")
	daemonExe := taskTestScript(t, filepath.Join(dir, "daemon-argo"), `printf '%s\n' "$*" >> "`+argsLog+`"
env > "`+envLog+`"
`)

	if err := store.Create(model.Manifest{Version: 2, ID: "run-team-b", Autonomy: AutonomyShell, CWD: dir, Created: now}); err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "q-slot-full", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Run: "run-team-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		QueueReason: QueueLimitTotal,
	}, "slot")
	writeTaskFixture(t, TaskMeta{
		ID: "q-time-shell", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
		Run: "run-team-b", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		QueueReason: QueueLoad,
	}, "time")

	// Hold .drain.lock to simulate an existing sleeping global waker (up to 30s).
	lockFile, ok, err := tryQueueFile(".drain.lock")
	if err != nil || !ok {
		t.Fatalf("acquire .drain.lock: ok=%v err=%v", ok, err)
	}
	defer lockFile.Close()

	// Restricted caller when .drain.lock is held must NOT spawn `_drain --once` (returns false, nil).
	if woken, err := WakeQueueForPeer("", "run-team-b", "run-team-b", true, daemonExe); err != nil || woken {
		t.Fatalf("restricted WakeQueueForPeer while .drain.lock held = (%v, %v), want (false, nil)", woken, err)
	}
	if _, err := os.Stat(argsLog); !os.IsNotExist(err) {
		t.Fatalf("restricted caller unexpectedly spawned drain while .drain.lock held")
	}

	// Unrestricted caller (trusted runner / human operator) MUST immediately spawn
	// daemon-env `task _drain --once` and return woken=true even while .drain.lock is held.
	woken, err := WakeQueueForPeer("", "", "", false, daemonExe)
	if err != nil || !woken {
		t.Fatalf("unrestricted WakeQueueForPeer while .drain.lock held = (%v, %v), want (true, nil)", woken, err)
	}
	awaitTaskCondition(t, func() bool {
		b, err := os.ReadFile(argsLog)
		return err == nil && strings.Contains(string(b), "task _drain --once")
	})
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(envLog)
		return err == nil && info.Size() > 0
	})
	gotEnv := envFileMap(t, envLog)
	if gotEnv["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:19191" ||
		gotEnv["HTTPS_PROXY"] != "http://127.0.0.1:19192" ||
		gotEnv["ARGO_DAEMON_OPERATOR_MARKER"] != "present-from-daemon" {
		t.Fatalf("daemon _drain --once missing operator env: %+v", gotEnv)
	}
}
