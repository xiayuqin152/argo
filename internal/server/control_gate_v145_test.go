package server

import (
	"context"
	"encoding/json"
	"errors"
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
	"loom/internal/ptyd"
	"loom/internal/userscope"
)

// TestServerDrainHelper executes providers.DrainQueue() inside a detached
// daemon-spawned `task _drain` / `task _drain --once` helper process so
// TestControlGateTrustedTaskRunnerWakeQueueEndToEnd verifies end-to-end
// environment propagation into queued AutonomyFull tasks.
func TestServerDrainHelper(t *testing.T) {
	if os.Getenv("ARGO_TEST_SERVER_DRAIN_HELPER") != "1" {
		return
	}
	if err := providers.DrainQueue(); err != nil {
		t.Fatalf("providers.DrainQueue failed: %v", err)
	}
}

func envFileLinesToMap(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read env file %s: %v", path, err)
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

func waitFileNonEmpty(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			return string(b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for non-empty file %s", path)
	return ""
}

func runTrustedRunnerProbe(
	t *testing.T,
	subcmd string,
	taskID string,
	sock string,
	calls []map[string]any,
	setup func(pid int, start string),
) []map[string]any {
	t.Helper()
	dir := t.TempDir()
	readyFile := filepath.Join(dir, "runner.pid")
	goFile := filepath.Join(dir, "runner.go")
	outFile := filepath.Join(dir, "runner.out")
	stopFile := filepath.Join(dir, "runner.stop")
	reqFile := filepath.Join(dir, "runner.req.json")

	rawCalls, err := json.Marshal(calls)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reqFile, rawCalls, 0o600); err != nil {
		t.Fatal(err)
	}

	py := `import json, os, socket, time

ready_path = os.environ["PROBE_READY"]
go_path = os.environ["PROBE_GO"]
out_path = os.environ["PROBE_OUT"]
stop_path = os.environ["PROBE_STOP"]
req_path = os.environ["PROBE_REQ"]
sock_path = os.environ["PROBE_SOCK"]

tmp_ready = ready_path + ".tmp"
with open(tmp_ready, "w") as fh:
    fh.write(str(os.getpid()))
os.replace(tmp_ready, ready_path)

deadline = time.time() + 10.0
while not os.path.exists(go_path):
    if time.time() > deadline:
        raise SystemExit("timed out waiting for go signal")
    time.sleep(0.01)

with open(req_path) as fh:
    calls = json.load(fh)

replies = []
for idx, item in enumerate(calls, 1):
    payload = {"id": idx, "method": item["method"]}
    for k in ("params", "run", "terminal", "task"):
        if k in item:
            payload[k] = item[k]
    with socket.socket(socket.AF_UNIX) as conn:
        conn.settimeout(10)
        conn.connect(sock_path)
        with conn.makefile("rwb") as stream:
            stream.write((json.dumps(payload) + "\n").encode())
            stream.flush()
            line = stream.readline()
            replies.append(json.loads(line))

tmp_out = out_path + ".tmp"
with open(tmp_out, "w") as fh:
    json.dump(replies, fh)
os.replace(tmp_out, out_path)

stop_deadline = time.time() + 10.0
while not os.path.exists(stop_path) and time.time() < stop_deadline:
    time.sleep(0.02)
`
	if err := os.WriteFile(filepath.Join(dir, "task"), []byte(py), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command("python3", "task", subcmd, taskID)
	cmd.Dir = dir
	// Strip operator env vars and LOOM_* caller vars from the runner peer to
	// prove queued AutonomyFull tasks receive the DAEMON's operator env.
	cleanEnv := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_RUN_DIR", "LOOM_LAUNCH_ID", "LOOM_TERMINAL_ID",
			"ANTHROPIC_BASE_URL", "HTTPS_PROXY", "ARGO_OPERATOR_ENV_PROOF":
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv,
		"PROBE_READY="+readyFile,
		"PROBE_GO="+goFile,
		"PROBE_OUT="+outFile,
		"PROBE_STOP="+stopFile,
		"PROBE_REQ="+reqFile,
		"PROBE_SOCK="+sock,
	)
	cmd.Env = cleanEnv
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.WriteFile(stopFile, []byte("stop"), 0o600)
		_ = os.WriteFile(goFile, []byte("go"), 0o600)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	pidStr := strings.TrimSpace(waitFileNonEmpty(t, readyFile))
	pid, err := strconv.Atoi(pidStr)
	if err != nil || pid <= 1 {
		t.Fatalf("bad runner pid %q (%v)", pidStr, err)
	}
	start := providers.ProcessStart(pid)
	if start == "" {
		t.Fatalf("missing start token for runner pid %d", pid)
	}
	setup(pid, start)
	if err := os.WriteFile(goFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	rawOut := waitFileNonEmpty(t, outFile)
	_ = os.WriteFile(stopFile, []byte("stop"), 0o600)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("runner probe failed: %v\nstderr:\n%s", err, stderr.String())
	}
	var replies []map[string]any
	if err := json.Unmarshal([]byte(rawOut), &replies); err != nil {
		t.Fatalf("decode replies %q: %v", rawOut, err)
	}
	if len(replies) != len(calls) {
		t.Fatalf("got %d replies, want %d (%s)", len(replies), len(calls), rawOut)
	}
	return replies
}

// End-to-end regression for providers-wake-daemon-queue-rejected-by-controlgate-and-wakequeueforpeer:
// Wired through REAL Server.ControlGate + RegisterTaskWakeQueueControl + control.sock,
// verifies:
//  1. A finishing `task _run <id>` in `argo-runner-*` scope wakes slot-waiting
//     AutonomyFull / other-team queued tasks under the daemon's operator env.
//  2. A check-waiting `task _check <id>` (taskCheckPIDAncestryActive == true)
//     wakes slot-waiting AutonomyFull / other-team queued tasks under the daemon's
//     operator env.
//  3. When `.drain.lock` is already held by a sleeping waker, `task.wake-queue`
//     immediately spawns daemon-env `task _drain --once` and returns `woken: true`.
//  4. All other control methods (`cli.operator`, `supervise.update`, etc.) stay
//     strictly fail-closed for the exact same trusted runner peer!
func TestControlGateTrustedTaskRunnerWakeQueueEndToEnd(t *testing.T) {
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

	// Set daemon operator environment variables that stripped runner fallbacks drop.
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:19801")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:19802")
	t.Setenv("ARGO_OPERATOR_ENV_PROOF", "daemon-clean-env")

	// Configure permissive task admission so daemon-spawned DrainQueue claims queued tasks immediately.
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"tasks":{"limit":10,"maxLoad":0,"maxCPU":1,"maxMem":1,"admitGap":"0s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	base := t.TempDir()
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	daemonArgsLog := filepath.Join(base, "daemon-wake.args")
	daemonExe := filepath.Join(base, "daemon-argo")
	daemonScript := `#!/bin/sh
printf '%s\n' "$*" >> "` + daemonArgsLog + `"
LOOM_REPLY_HOOK_CHILD=1 ARGO_TEST_SERVER_DRAIN_HELPER=1 exec "` + testBin + `" -test.run='^TestServerDrainHelper$'
`
	if err := os.WriteFile(daemonExe, []byte(daemonScript), 0o755); err != nil {
		t.Fatal(err)
	}
	e.s.wakeQueueExecutable = daemonExe

	ctrl := control.NewServer()
	ctrl.SetGate(e.s.ControlGate)
	e.s.RegisterTaskWakeQueueControl(ctrl)
	e.s.RegisterCLIControl(ctrl)
	ctrl.Handle("supervise.update", func(_ context.Context, _ control.Request) (any, error) {
		return map[string]any{"updated": true}, nil
	})
	ctrlSock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := ctrl.Listen(ctrlSock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Close() })

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	writeTask := func(meta providers.TaskMeta) {
		t.Helper()
		dir := filepath.Join(tasksDir, meta.ID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		meta.ProtocolVersion = providers.TaskProtocolVersion
		if meta.Created.IsZero() {
			meta.Created = now
		}
		if meta.Workdir == "" {
			meta.Workdir = base
		}
		b, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	makeEnvRecorderExe := func(name, envOut string) string {
		t.Helper()
		p := filepath.Join(base, name)
		body := "#!/bin/sh\nenv > \"" + envOut + ".tmp\" && mv \"" + envOut + ".tmp\" \"" + envOut + "\"\n"
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	assertDaemonEnv := func(t *testing.T, label, envOut string) {
		t.Helper()
		waitFileNonEmpty(t, envOut)
		got := envFileLinesToMap(t, envOut)
		if got["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:19801" ||
			got["HTTPS_PROXY"] != "http://127.0.0.1:19802" ||
			got["ARGO_OPERATOR_ENV_PROOF"] != "daemon-clean-env" {
			t.Fatalf("%s did not receive daemon operator env: ANTHROPIC_BASE_URL=%q HTTPS_PROXY=%q PROOF=%q",
				label, got["ANTHROPIC_BASE_URL"], got["HTTPS_PROXY"], got["ARGO_OPERATOR_ENV_PROOF"])
		}
	}
	assertWoken := func(t *testing.T, label string, reply map[string]any) {
		t.Helper()
		if errStr, _ := reply["error"].(string); errStr != "" {
			t.Fatalf("%s task.wake-queue returned error %q (reply=%+v)", label, errStr, reply)
		}
		res, _ := reply["result"].(map[string]any)
		if woken, _ := res["woken"].(bool); !woken {
			t.Fatalf("%s task.wake-queue returned woken=%v (reply=%+v), want true", label, woken, reply)
		}
	}
	assertDenied := func(t *testing.T, label string, reply map[string]any) {
		t.Helper()
		if errStr, _ := reply["error"].(string); errStr == "" {
			t.Fatalf("%s unexpectedly succeeded (reply=%+v), want fail-closed error", label, reply)
		}
	}

	// Case 1: Post-exit `task _run <id>` inside `argo-runner-*` scope wakes a
	// slot-waiting AutonomyFull Team A task, while cli.operator & supervise.update stay denied.
	envOut1 := filepath.Join(base, "full-1.env")
	writeTask(providers.TaskMeta{
		ID: "q-full-1", CLI: "dscc", Engine: "claude", Autonomy: providers.AutonomyFull,
		Run: "run-team-a", Status: providers.TaskQueued, QueueReason: providers.QueueLimitTotal,
		Executable: makeEnvRecorderExe("full-exe-1", envOut1),
	})
	replies1 := runTrustedRunnerProbe(t, "_run", "src-ended-ro", ctrlSock, []map[string]any{
		{"method": "task.wake-queue"},
		{"method": "cli.operator", "params": map[string]string{"action": "argo update"}},
		{"method": "supervise.update"},
	}, func(pid int, start string) {
		writeTask(providers.TaskMeta{
			ID: "src-ended-ro", CLI: "dscc", Engine: "claude", Autonomy: providers.AutonomyReadonly,
			Run: "run-team-b", Status: providers.TaskDone, Finished: &now,
			RunnerPID: pid, RunnerStart: start,
		})
		scopeMembers = func(p int) (string, []int, error) {
			if p == pid {
				return "argo-runner-src-ended-ro-1.scope", []int{pid}, nil
			}
			return "", nil, nil
		}
	})
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }
	assertWoken(t, "post-exit argo-runner-*", replies1[0])
	assertDenied(t, "post-exit argo-runner-* cli.operator", replies1[1])
	assertDenied(t, "post-exit argo-runner-* supervise.update", replies1[2])
	assertDaemonEnv(t, "Case 1 queued AutonomyFull task", envOut1)
	_ = os.RemoveAll(filepath.Join(tasksDir, "q-full-1"))
	_ = os.RemoveAll(filepath.Join(tasksDir, "src-ended-ro"))

	// Case 2: Live check-waiting `task _check <id>` (taskCheckPIDAncestryActive == true)
	// wakes a QueueCheck / slot-waiting AutonomyFull Team A task, while cli.operator
	// and supervise.update remain denied.
	envOut2 := filepath.Join(base, "full-2.env")
	writeTask(providers.TaskMeta{
		ID: "q-full-2", CLI: "dscc", Engine: "claude", Autonomy: providers.AutonomyFull,
		Run: "run-team-a", Workdir: t.TempDir(), Status: providers.TaskQueued, QueueReason: providers.QueueCheck,
		Executable: makeEnvRecorderExe("full-exe-2", envOut2),
	})
	replies2 := runTrustedRunnerProbe(t, "_check", "src-check-wait", ctrlSock, []map[string]any{
		{"method": "task.wake-queue"},
		{"method": "cli.operator", "params": map[string]string{"action": "argo hc update"}},
		{"method": "supervise.update"},
	}, func(pid int, start string) {
		writeTask(providers.TaskMeta{
			ID: "src-check-wait", CLI: "dscc", Engine: "claude", Autonomy: providers.AutonomyReadonly,
			Run: "run-team-b", Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
			Coordination: &providers.TaskCoordination{Messages: []providers.TaskMessage{}, NativeComplete: true},
			Report:       &providers.TaskReport{Status: "done", Summary: "ok", Verified: []providers.VerifiedStep{{Cmd: "true", OK: true}}},
			Finished: &now, RunnerPID: pid, RunnerStart: start,
			CheckSpec: &providers.TaskCheckSpec{Command: "true", Source: providers.CheckSourceRepo, ConfirmedAt: &now},
			Check:     &providers.TaskCheck{State: "running", Queued: &now},
		})
		// Prove ResolveTaskPeer sees taskCheckPIDAncestryActive == true for this peer!
		if peerCap := providers.ResolveTaskPeer(pid, "", true); !peerCap.HasCaller || peerCap.CallerID != "src-check-wait" {
			t.Fatalf("expected active check-slot ResolveTaskPeer caller src-check-wait, got %+v", peerCap)
		}
	})
	assertWoken(t, "waitCheckSlot task _check", replies2[0])
	assertDenied(t, "waitCheckSlot task _check cli.operator", replies2[1])
	assertDenied(t, "waitCheckSlot task _check supervise.update", replies2[2])
	assertDaemonEnv(t, "Case 2 queued AutonomyFull task", envOut2)
	_ = os.RemoveAll(filepath.Join(tasksDir, "q-full-2"))
	_ = os.RemoveAll(filepath.Join(tasksDir, "src-check-wait"))

	// Case 3: `.drain.lock` is ALREADY held (simulating a sleeping global waker up to 30s).
	// Trusted runner calling `task.wake-queue` must immediately trigger daemon-env
	// `task _drain --once` and return `woken: true`.
	_ = os.Remove(daemonArgsLog)
	drainLock, err := os.OpenFile(filepath.Join(tasksDir, ".drain.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(drainLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		drainLock.Close()
		t.Fatalf("lock .drain.lock: %v", err)
	}
	defer drainLock.Close()

	envOut3 := filepath.Join(base, "full-3.env")
	writeTask(providers.TaskMeta{
		ID: "q-full-3", CLI: "dscc", Engine: "claude", Autonomy: providers.AutonomyFull,
		Run: "run-team-a", Status: providers.TaskQueued, QueueReason: providers.QueueLimitTotal,
		Executable: makeEnvRecorderExe("full-exe-3", envOut3),
	})
	replies3 := runTrustedRunnerProbe(t, "_run", "src-ended-locked", ctrlSock, []map[string]any{
		{"method": "task.wake-queue"},
	}, func(pid int, start string) {
		writeTask(providers.TaskMeta{
			ID: "src-ended-locked", CLI: "dscc", Engine: "claude", Autonomy: providers.AutonomyShell,
			Run: "run-team-b", Status: providers.TaskDone, Finished: &now,
			RunnerPID: pid, RunnerStart: start,
		})
		scopeMembers = func(p int) (string, []int, error) {
			if p == pid {
				return "argo-runner-src-ended-locked-1.scope", []int{pid}, nil
			}
			return "", nil, nil
		}
	})
	scopeMembers = func(int) (string, []int, error) { return "", nil, nil }
	assertWoken(t, "held .drain.lock trusted runner", replies3[0])
	assertDaemonEnv(t, "Case 3 queued AutonomyFull task under held .drain.lock", envOut3)
	argsText := waitFileNonEmpty(t, daemonArgsLog)
	if !strings.Contains(argsText, "task _drain --once") {
		t.Fatalf("expected daemon to spawn `task _drain --once` while .drain.lock held, got:\n%s", argsText)
	}
}

func TestControlGateSuperviseUpdateOperatorGate(t *testing.T) {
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
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	peer := child.Process.Pid

	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	// Unrelated corrupt task record must not block an unaffiliated human operator (BG55-02).
	write(t, filepath.Join(tasksDir, "sup-unrelated-corrupt", "meta.json"), "{broken")

	// 1. Unaffiliated human operator is allowed.
	opReq := control.Request{Method: "supervise.update"}
	if err := e.s.ControlGate(peer, &opReq); err != nil {
		t.Fatalf("unaffiliated operator refused on supervise.update: %v", err)
	}
	_ = os.RemoveAll(filepath.Join(tasksDir, "sup-unrelated-corrupt"))

	// 2. Invalid task / forged run / forged terminal claims return CodeUsage.
	for _, tc := range []struct {
		name string
		req  control.Request
		want string
	}{
		{"invalid task", control.Request{Method: "supervise.update", Task: "missing-task"}, "LOOM_TASK_ID"},
		{"forged run", control.Request{Method: "supervise.update", Run: "foreign-run"}, "LOOM_RUN_ID"},
		{"forged terminal", control.Request{Method: "supervise.update", Terminal: "foreign-term"}, "LOOM_TERMINAL_ID"},
	} {
		req := tc.req
		err := e.s.ControlGate(peer, &req)
		var ce *control.Error
		if !errors.As(err, &ce) || ce.Code != control.CodeUsage || !strings.Contains(ce.Msg, tc.want) {
			t.Fatalf("%s: got %v, want CodeUsage mentioning %q", tc.name, err, tc.want)
		}
	}

	// 3. Background tasks (restricted AND full) are refused.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		id := "sup-bg-" + level
		raw, _ := json.Marshal(providers.TaskMeta{
			ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion,
			Engine: "claude", CLI: "claude", Autonomy: level,
			Status: providers.TaskRunning, PID: peer,
			ProcessStart: providers.ProcessStart(peer), Created: time.Now(),
		})
		write(t, filepath.Join(tasksDir, id, "meta.json"), string(raw))
		req := control.Request{Method: "supervise.update"}
		err := e.s.ControlGate(peer, &req)
		_ = os.RemoveAll(filepath.Join(tasksDir, id))
		if err == nil || !req.Agent {
			t.Fatalf("background task (%s) bypassed supervise.update: err=%v agent=%v", level, err, req.Agent)
		}
		if level != providers.AutonomyFull && !strings.Contains(err.Error(), "后台任务 "+id+"（自主级别 "+level+"）无权执行 supervise.update") {
			t.Fatalf("restricted task (%s) error = %v", level, err)
		}
		if level == providers.AutonomyFull && !strings.Contains(err.Error(), "后台任务 "+id+" 不能直接执行 supervise.update") {
			t.Fatalf("full task error = %v", err)
		}
	}

	// 4. Interactive managed Agents (restricted AND full, with and without LOOM_RUN_ID) are refused.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		runID := "sup-agent-" + level
		if err := store.Create(model.Manifest{
			Version: 1, ID: runID, Created: time.Now().UTC(), CWD: e.home,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
			Autonomy: level,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(runID, "runtime.json", model.Runtime{PID: peer, ProcessStart: providers.ProcessStart(peer), Started: time.Now()}); err != nil {
			t.Fatal(err)
		}
		for _, claim := range []string{runID, ""} {
			req := control.Request{Method: "supervise.update", Run: claim}
			err := e.s.ControlGate(peer, &req)
			if err == nil || !req.Agent {
				t.Fatalf("interactive Agent (%s, claim=%q) bypassed supervise.update: err=%v agent=%v", level, claim, err, req.Agent)
			}
			if level != providers.AutonomyFull && !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 "+level+"）无权执行 supervise.update") {
				t.Fatalf("restricted Agent (%s) error = %v", level, err)
			}
			if level == providers.AutonomyFull && !strings.Contains(err.Error(), "Agent "+runID+" 不能直接执行 supervise.update") {
				t.Fatalf("full Agent error = %v", err)
			}
		}
		if d, derr := store.Dir(runID); derr == nil {
			_ = os.RemoveAll(d)
		}
	}

	// 5. Plain live user terminal is allowed; unmanaged Agent CLI in plain terminal is refused.
	var ws wsView
	repo, _ := e.repos()
	e.createProject("sup-ws", []string{repo}, &ws)
	plainTerm, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(plainTerm.ID) })
	userReq := control.Request{Method: "supervise.update", Terminal: plainTerm.ID}
	if err := e.s.ControlGate(plainTerm.PID, &userReq); err != nil {
		t.Fatalf("plain user terminal refused on supervise.update: %v", err)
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

	unmanagedReq := control.Request{Method: "supervise.update", Terminal: unmanagedTerm.ID}
	if err := e.s.ControlGate(unmanagedTerm.PID, &unmanagedReq); err == nil || !unmanagedReq.Agent || !strings.Contains(err.Error(), "Agent 终端不能直接执行 supervise.update") {
		t.Fatalf("unmanaged Agent terminal (ancestry) bypassed supervise.update: err=%v agent=%v", err, unmanagedReq.Agent)
	}

	origScope := scopeMembers
	t.Cleanup(func() { scopeMembers = origScope })
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return userscope.TerminalUnit(unmanagedTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	unmanagedScopeReq := control.Request{Method: "supervise.update"}
	if err := e.s.ControlGate(peer, &unmanagedScopeReq); err == nil || !unmanagedScopeReq.Agent || !strings.Contains(err.Error(), "Agent 终端不能直接执行 supervise.update") {
		t.Fatalf("unmanaged Agent terminal (scope) bypassed supervise.update: err=%v agent=%v", err, unmanagedScopeReq.Agent)
	}
	scopeMembers = origScope
}

func TestControlGateSuperviseUpdateBlocksExternalHostedAgent(t *testing.T) {
	if isolate(t) {
		return
	}
	f := newHostedFixture(t, "claude")
	if caller := f.e.s.externalPeer(f.pid); caller == nil || caller.Session != f.sid {
		t.Fatalf("expected externalPeer for hosted fixture, got %+v", caller)
	}
	req := control.Request{Method: "supervise.update"}
	err := f.e.s.ControlGate(f.pid, &req)
	if err == nil || !req.Agent || !strings.Contains(err.Error(), "外部托管 Agent 会话（"+f.sid+"）不能直接执行 supervise.update") {
		t.Fatalf("external hosted Agent bypassed supervise.update: err=%v agent=%v", err, req.Agent)
	}
}

// Regression for control-gate-cliscopeidentity-dead-terminal-user-escalation:
// An exited plain terminal (`Alive: false`) must NEVER certify a reparented
// peer in `argo-term-<id>.scope` as `user: true`, must be rejected by
// `cli.operator` / `controlGateOperator`, and an exited Agent terminal must
// preserve `endedAgentOf(term).Run` for autonomy-cap enforcement.
func TestCLIScopeIdentityDeadTerminalFailClosed(t *testing.T) {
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
	e.createProject("dead-term-ws", []string{repo}, &ws)

	peer := spawnUnownedSleep(t)

	waitExited := func(id string) ptyd.Info {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			info, err := e.s.PTY.Get(id)
			if err == nil && !info.Alive {
				return info
			}
			time.Sleep(20 * time.Millisecond)
		}
		info, err := e.s.PTY.Get(id)
		t.Fatalf("terminal %s did not exit: info=%+v err=%v", id, info, err)
		return ptyd.Info{}
	}

	// 1. Exited plain terminal (`Alive: false`, `len(Agent) == 0`, `EndedAgent == nil`).
	deadPlain, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: []string{"/bin/true"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	deadPlain = waitExited(deadPlain.ID)
	if deadPlain.Alive || len(deadPlain.Agent) != 0 || len(deadPlain.EndedAgent) != 0 {
		t.Fatalf("unexpected deadPlain fixture: %+v", deadPlain)
	}

	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return userscope.TerminalUnit(deadPlain.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	id, err := e.s.cliScopeIdentity(peer)
	if err != nil {
		t.Fatalf("cliScopeIdentity(deadPlain): %v", err)
	}
	if id.user || !id.agent || id.terminal != "" || id.run != "" {
		t.Fatalf("cliScopeIdentity(deadPlain) = %+v, want {agent:true, user:false, terminal:'', run:''}", id)
	}

	for _, method := range []string{"cli.operator", "supervise.update", "gateway.revoke"} {
		req := control.Request{Method: method}
		err := e.s.ControlGate(peer, &req)
		if err == nil || !req.Agent || !strings.Contains(err.Error(), "Agent 终端不能直接执行 "+method) {
			t.Fatalf("exited plain terminal bypassed %s: err=%v agent=%v", method, err, req.Agent)
		}
	}
	uiReq := control.Request{Method: "ui.open"}
	if err := e.s.ControlGate(peer, &uiReq); err == nil || !strings.Contains(err.Error(), "没有可信的工作区绑定") {
		t.Fatalf("exited plain terminal bypassed ui.open workspace gate: err=%v req=%+v", err, uiReq)
	}
	cliReq := control.Request{Method: "cli.request", Params: json.RawMessage(`{"method":"GET","path":"/api/workspaces"}`)}
	if err := e.s.ControlGate(peer, &cliReq); control.ExitCode(err) != control.CodeFailed || !cliReq.Agent || cliReq.Terminal != "" {
		t.Fatalf("exited plain terminal cli.request = (%+v, %v), want CodeFailed Agent=true Terminal=''", cliReq, err)
	}

	// 2. Exited terminal with EndedAgent preserves endedAgentOf(term).Run for autonomy caps.
	endedRunID := "dead-term-ended-ro"
	if err := store.Create(model.Manifest{
		Version: 1, ID: endedRunID, WorkspaceID: ws.ID, Created: time.Now().UTC(), CWD: repo,
		Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "CC"},
		Autonomy: providers.AutonomyReadonly,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, derr := store.Dir(endedRunID); derr == nil {
			_ = os.RemoveAll(d)
		}
	})
	endedMeta, _ := json.Marshal(agentMeta{Run: endedRunID, Profile: "CC", Engine: "claude"})
	deadAgentTerm, err := e.s.PTY.Create(ptyd.CreateSpec{
		WS: ws.ID, CWD: repo, Command: []string{"/bin/true"}, EndedAgent: endedMeta, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	deadAgentTerm = waitExited(deadAgentTerm.ID)
	if deadAgentTerm.Alive || len(deadAgentTerm.Agent) != 0 || endedAgentOf(deadAgentTerm) == nil {
		t.Fatalf("unexpected deadAgentTerm fixture: %+v", deadAgentTerm)
	}

	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return userscope.TerminalUnit(deadAgentTerm.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	idEnded, err := e.s.cliScopeIdentity(peer)
	if err != nil {
		t.Fatalf("cliScopeIdentity(deadAgentTerm): %v", err)
	}
	if idEnded.user || !idEnded.agent || idEnded.terminal != "" || idEnded.run != endedRunID {
		t.Fatalf("cliScopeIdentity(deadAgentTerm) = %+v, want {run:%q, agent:true, user:false, terminal:''}", idEnded, endedRunID)
	}

	// Non-taskMethod ControlGate call enforces ended Agent's readonly autonomy cap!
	browserReq := control.Request{Method: "browser"}
	if err := e.s.ControlGate(peer, &browserReq); err == nil || !strings.Contains(err.Error(), "Agent "+endedRunID+"（自主级别 readonly）不能调用 browser") {
		t.Fatalf("exited Agent terminal bypassed autonomy cap on browser: err=%v req=%+v", err, browserReq)
	}
	// Operator-gate call enforces ended Agent's readonly autonomy cap!
	for _, method := range []string{"cli.operator", "supervise.update"} {
		req := control.Request{Method: method}
		err := e.s.ControlGate(peer, &req)
		if err == nil || !req.Agent || !strings.Contains(err.Error(), "Agent "+endedRunID+"（自主级别 readonly）无权执行 "+method) {
			t.Fatalf("exited Agent terminal bypassed %s autonomy cap: err=%v req=%+v", method, err, req)
		}
	}

	// 3. Live plain terminal remains certified user: true.
	livePlain, err := e.s.PTY.Create(ptyd.CreateSpec{WS: ws.ID, CWD: repo, Command: []string{"/bin/cat"}, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.s.PTY.Kill(livePlain.ID) })
	scopeMembers = func(pid int) (string, []int, error) {
		if pid == peer {
			return userscope.TerminalUnit(livePlain.ID), []int{pid}, nil
		}
		return "", nil, nil
	}
	idLive, err := e.s.cliScopeIdentity(peer)
	if err != nil {
		t.Fatalf("cliScopeIdentity(livePlain): %v", err)
	}
	if !idLive.user || idLive.agent || idLive.terminal != livePlain.ID {
		t.Fatalf("cliScopeIdentity(livePlain) = %+v, want {terminal:%q, user:true}", idLive, livePlain.ID)
	}
	liveOpReq := control.Request{Method: "cli.operator"}
	if err := e.s.ControlGate(peer, &liveOpReq); err != nil {
		t.Fatalf("live plain terminal refused on cli.operator: %v", err)
	}
}
