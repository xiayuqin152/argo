package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/procid"
	"loom/internal/supervise"
)

func TestDetachedDaemonSpawnCallsLeaveTerminalScopeV148(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("spawnSupervisor invokes daemonLeaveTermScope with supervise role", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		t.Setenv("LOOM_RUN_ID", "outer-run")
		t.Setenv("LOOM_TERMINAL_ID", "outer-term")
		t.Setenv("LOOM_TASK_ID", "outer-task")
		tokenFile := filepath.Join(base, "state", "loom", "token")
		orig := daemonLeaveTermScope
		t.Cleanup(func() { daemonLeaveTermScope = orig })
		sentinel := errors.New("stop-before-start")
		var gotRole string
		var gotArgs []string
		var gotEnv []string
		daemonLeaveTermScope = func(cmd *exec.Cmd, role string) (string, string) {
			gotRole = role
			gotArgs = append([]string(nil), cmd.Args...)
			gotEnv = append([]string(nil), cmd.Env...)
			cmd.Err = sentinel
			return "", ""
		}
		err := spawnSupervisor(serveOptions{port: 34399, tokenFile: tokenFile}, "tok")
		if !errors.Is(err, sentinel) {
			t.Fatalf("spawnSupervisor err = %v, want %v", err, sentinel)
		}
		if gotRole != "supervise" || len(gotArgs) < 2 || gotArgs[1] != "_supervise" {
			t.Fatalf("daemonLeaveTermScope called with role=%q args=%v, want role=\"supervise\" args[1]=\"_supervise\"", gotRole, gotArgs)
		}
		if len(gotEnv) == 0 {
			t.Fatal("spawnSupervisor did not set stripped cmd.Env")
		}
		for _, kv := range gotEnv {
			key, _, _ := strings.Cut(kv, "=")
			if key == "LOOM_RUN_ID" || key == "LOOM_TERMINAL_ID" || key == "LOOM_TASK_ID" {
				t.Fatalf("spawnSupervisor leaked %q in cmd.Env", kv)
			}
		}
	})

	t.Run("runServeOptions unsets inherited LOOM caller claims", func(t *testing.T) {
		base, _, _, _ := seedOperatorCLITestEnv(t)
		t.Setenv("LOOM_RUN_ID", "outer-run")
		t.Setenv("LOOM_TERMINAL_ID", "outer-term")
		t.Setenv("LOOM_TASK_ID", "outer-task")
		// Pass a directory as tokenFile so auth.LoadToken fails right after
		// runServeOptions scrubs the environment without starting a server.
		err := runServeOptions(serveOptions{port: 34398, tokenFile: base})
		if err == nil {
			t.Fatal("expected runServeOptions to fail on directory tokenFile")
		}
		for _, key := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			if _, ok := os.LookupEnv(key); ok {
				t.Fatalf("runServeOptions left %s set in process env", key)
			}
		}
	})

	t.Run("spawnStackRestart invokes daemonLeaveTermScope with restart-stack role", func(t *testing.T) {
		e := newE2E(t)
		e.startDaemon()
		t.Setenv("XDG_STATE_HOME", e.state)
		t.Setenv("LOOM_RUN_ID", "outer-run")
		t.Setenv("LOOM_TERMINAL_ID", "outer-term")
		t.Setenv("LOOM_TASK_ID", "outer-task")
		sdir, err := superviseDir()
		if err != nil {
			t.Fatal(err)
		}
		supPID, err := supervise.RunningPID(sdir)
		if err != nil || supPID <= 1 {
			t.Fatalf("supervise.RunningPID = (%d, %v)", supPID, err)
		}
		orig := daemonLeaveTermScope
		t.Cleanup(func() { daemonLeaveTermScope = orig })
		sentinel := errors.New("stop-before-start")
		var gotRole string
		var gotArgs []string
		var gotEnv []string
		daemonLeaveTermScope = func(cmd *exec.Cmd, role string) (string, string) {
			gotRole = role
			gotArgs = append([]string(nil), cmd.Args...)
			gotEnv = append([]string(nil), cmd.Env...)
			cmd.Err = sentinel
			return "", ""
		}
		err = spawnStackRestart(stackArgs{
			supervisor:   supPID,
			sdir:         sdir,
			serveOptions: serveOptions{port: e.port(), tokenFile: filepath.Join(e.state, "loom", "token")},
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("spawnStackRestart err = %v, want %v", err, sentinel)
		}
		if gotRole != "restart-stack" || len(gotArgs) < 2 || gotArgs[1] != "_restart-stack" {
			t.Fatalf("daemonLeaveTermScope called with role=%q args=%v, want role=\"restart-stack\" args[1]=\"_restart-stack\"", gotRole, gotArgs)
		}
		for _, kv := range gotEnv {
			key, _, _ := strings.Cut(kv, "=")
			if key == "LOOM_RUN_ID" || key == "LOOM_TERMINAL_ID" || key == "LOOM_TASK_ID" {
				t.Fatalf("spawnStackRestart leaked %q in cmd.Env", kv)
			}
		}
	})
}

// Regression for cmd-supervised-daemon-fails-closed-in-inherited-term-scope:
// When an already-running pre-upgrade `_supervise` or `argo serve` sits inside
// an orphaned `argo-term-*` scope, supervised `argo serve` restart, on-demand
// `argo ptyd`, and `argo _restart-stack` must succeed after verifying the live
// locked daemon parent and clean ancestry, while an orphaned non-supervisor
// Agent/shell process in `argo-term-*` is still rejected fail-closed.
func TestSupervisedDaemonInOrphanedTermScopeV148(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux cgroup terminal scopes only")
	}
	if isolate(t) {
		return
	}

	e := newE2E(t)
	e.startDaemon()

	t.Setenv("XDG_STATE_HOME", e.state)
	sdir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}
	supPID, err := supervise.RunningPID(sdir)
	if err != nil || supPID <= 1 {
		t.Fatalf("supervise.RunningPID = (%d, %v)", supPID, err)
	}
	live, err := lockedServe()
	if err != nil || live.pid <= 1 {
		t.Fatalf("lockedServe = (%+v, %v)", live, err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outFile := filepath.Join(t.TempDir(), "v148-orphan-daemon.txt")
	// Double-fork so the helper test process is genuinely orphaned (reparented
	// to init or systemd --user), ensuring isOrphanedTermScopeChain returns true.
	spawn := exec.Command("/bin/sh", "-c",
		`("$1" -test.run='^TestOrphanedDaemonTermScopeHelperV148$' -test.v > "$2.log" 2>&1 &)`,
		"sh", exe, outFile,
	)
	env := make([]string, 0, len(os.Environ())+8)
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "XDG_STATE_HOME="),
			strings.HasPrefix(kv, "LOOM_SUPERVISED="),
			strings.HasPrefix(kv, "LOOM_SUPERVISE_STAGE_UPDATE="),
			strings.HasPrefix(kv, "LOOM_RUN_ID="),
			strings.HasPrefix(kv, "LOOM_TERMINAL_ID="),
			strings.HasPrefix(kv, "LOOM_TASK_ID="):
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"XDG_STATE_HOME="+e.state,
		"ARGO_TEST_V148_ORPHAN_DAEMON_CHILD=1",
		"ARGO_V148_OUT="+outFile,
		"ARGO_V148_SUP_PID="+strconv.Itoa(supPID),
		"ARGO_V148_SERVE_PID="+strconv.Itoa(live.pid),
		"ARGO_V148_PORT="+strconv.Itoa(e.port()),
		"ARGO_V148_TOKEN="+filepath.Join(e.state, "loom", "token"),
	)
	spawn.Env = env
	if err := spawn.Run(); err != nil {
		t.Fatalf("spawn orphaned daemon helper: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		b, err := os.ReadFile(outFile)
		if err == nil {
			logBytes, _ := os.ReadFile(outFile + ".log")
			if strings.TrimSpace(string(b)) != "ok" {
				t.Fatalf("orphaned daemon helper failed (%s):\n%s", strings.TrimSpace(string(b)), string(logBytes))
			}
			return
		}
		if time.Now().After(deadline) {
			logBytes, _ := os.ReadFile(outFile + ".log")
			t.Fatalf("orphaned daemon helper timed out; log:\n%s", string(logBytes))
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestOrphanedDaemonTermScopeHelperV148(t *testing.T) {
	if os.Getenv("ARGO_TEST_V148_ORPHAN_DAEMON_CHILD") != "1" {
		return
	}
	outFile := os.Getenv("ARGO_V148_OUT")
	writeResult := func(msg string) {
		if outFile == "" {
			return
		}
		_ = os.WriteFile(outFile+".tmp", []byte(msg+"\n"), 0o600)
		_ = os.Rename(outFile+".tmp", outFile)
	}
	defer func() {
		if t.Failed() {
			writeResult("failed")
		}
	}()

	supPID, err := strconv.Atoi(os.Getenv("ARGO_V148_SUP_PID"))
	if err != nil || supPID <= 1 {
		t.Fatalf("invalid ARGO_V148_SUP_PID: %q", os.Getenv("ARGO_V148_SUP_PID"))
	}
	servePID, err := strconv.Atoi(os.Getenv("ARGO_V148_SERVE_PID"))
	if err != nil || servePID <= 1 {
		t.Fatalf("invalid ARGO_V148_SERVE_PID: %q", os.Getenv("ARGO_V148_SERVE_PID"))
	}
	portStr := os.Getenv("ARGO_V148_PORT")
	tokenFile := os.Getenv("ARGO_V148_TOKEN")

	// Wait until genuinely adopted by init (PID 1) or systemd --user.
	deadline := time.Now().Add(5 * time.Second)
	for {
		ppid := os.Getppid()
		if ppid <= 1 {
			break
		}
		if st, ok := procid.Stat(ppid); ok && st.PPID <= 1 && len(st.Argv) >= 2 && filepath.Base(st.Argv[0]) == "systemd" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("helper pid %d was not reparented (ppid=%d)", os.Getpid(), ppid)
		}
		time.Sleep(15 * time.Millisecond)
	}

	const orphanUnit = "argo-term-v148-orphan.scope"
	cgBytes := []byte("0::/user.slice/user-1000.slice/user@1000.service/app.slice/" + orphanUnit + "\n")
	resetOrphanScope := func(t *testing.T) {
		t.Helper()
		restore := providers.StandInProcCgroupForTest(func(pid int) ([]byte, error) {
			if pid == os.Getpid() || pid == servePID || pid == supPID {
				return cgBytes, nil
			}
			return nil, os.ErrNotExist
		})
		t.Cleanup(restore)
	}

	serveArgs := []string{"--port", portStr, "--token-file", tokenFile}

	// 1. Orphaned non-supervisor/non-serve shell process in argo-term-* MUST fail closed
	//    for serve, ptyd, and _restart-stack — even when forging LOOM_SUPERVISED.
	t.Run("orphaned-shell-rejected-even-with-forged-env", func(t *testing.T) {
		resetOrphanScope(t)
		t.Setenv(supervise.EnvSupervised, "")
		t.Setenv(supervise.EnvStageUpdate, "")

		if err := serveCommand(serveArgs); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned shell serveCommand = %v, want 孤立终端进程 refusal", err)
		}
		// Forge LOOM_SUPERVISED to the real supervisor PID while os.Getppid() != supPID.
		t.Setenv(supervise.EnvSupervised, strconv.Itoa(supPID))
		if err := serveCommand(serveArgs); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("forged LOOM_SUPERVISED serveCommand = %v, want 孤立终端进程 refusal", err)
		}
		if err := ptydCLICommand(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned shell ptydCLICommand = %v, want 孤立终端进程 refusal", err)
		}
		if err := restartStackCommand(serveArgs); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned shell restartStackCommand = %v, want 孤立终端进程 refusal", err)
		}
	})

	// 2. Even with a matching daemon parent PID, any `_agent` or task wrapper in
	//    ancestry MUST prevent ignoring the inherited terminal scope.
	t.Run("agent-or-task-ancestry-still-rejected", func(t *testing.T) {
		resetOrphanScope(t)
		origParent := daemonParentPID
		origAnc := hasAgentOrTaskInAncestry
		t.Cleanup(func() {
			daemonParentPID = origParent
			hasAgentOrTaskInAncestry = origAnc
		})
		hasAgentOrTaskInAncestry = func(int) bool { return true }

		daemonParentPID = func() int { return supPID }
		t.Setenv(supervise.EnvSupervised, strconv.Itoa(supPID))
		if err := serveCommand(serveArgs); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("serveCommand with agent/task ancestry = %v, want 孤立终端进程 refusal", err)
		}

		daemonParentPID = func() int { return servePID }
		if err := ptydCLICommand(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("ptydCLICommand with agent/task ancestry = %v, want 孤立终端进程 refusal", err)
		}
		if err := restartStackCommand(serveArgs); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("restartStackCommand with agent/task ancestry = %v, want 孤立终端进程 refusal", err)
		}
	})

	// 3. Supervised `argo serve` restart succeeds when verified `_supervise` parent
	//    runs inside an orphaned `argo-term-*` scope.
	t.Run("supervised-serve-restart-succeeds", func(t *testing.T) {
		resetOrphanScope(t)
		origParent := daemonParentPID
		t.Cleanup(func() { daemonParentPID = origParent })
		daemonParentPID = func() int { return supPID }
		t.Setenv(supervise.EnvSupervised, strconv.Itoa(supPID))
		t.Setenv(supervise.EnvStageUpdate, strconv.Itoa(supPID))

		// Passing requireOperatorCLIWithTargets reaches runServeOptions -> lockPID,
		// which returns "argo serve 已在运行" because the live test serve holds loomd.pid.
		err := serveCommand(serveArgs)
		if err == nil || !strings.Contains(err.Error(), "已在运行") {
			t.Fatalf("supervised serveCommand in orphaned term scope = %v, want already-running after passing operator gate", err)
		}
	})

	// 4. On-demand `argo ptyd` succeeds when verified `argo serve` parent runs
	//    inside an orphaned `argo-term-*` scope.
	t.Run("on-demand-ptyd-succeeds", func(t *testing.T) {
		resetOrphanScope(t)
		origParent := daemonParentPID
		origPTYD := runPTYDCommand
		t.Cleanup(func() {
			daemonParentPID = origParent
			runPTYDCommand = origPTYD
		})
		daemonParentPID = func() int { return servePID }
		ran := false
		runPTYDCommand = func() error {
			ran = true
			return nil
		}
		if err := ptydCLICommand(nil, io.Discard); err != nil {
			t.Fatalf("on-demand ptydCLICommand in orphaned term scope failed: %v", err)
		}
		if !ran {
			t.Fatal("ptydCLICommand did not invoke ptydCommand after passing operator gate")
		}
	})

	// 5. `argo _restart-stack` succeeds when verified `argo serve` parent runs
	//    inside an orphaned `argo-term-*` scope.
	t.Run("restart-stack-succeeds", func(t *testing.T) {
		resetOrphanScope(t)
		origParent := daemonParentPID
		origStop := stopStack
		origStart := startStack
		origSettle := restartStackSettle
		t.Cleanup(func() {
			daemonParentPID = origParent
			stopStack = origStop
			startStack = origStart
			restartStackSettle = origSettle
		})
		daemonParentPID = func() int { return servePID }
		restartStackSettle = 0
		stopped, started := false, false
		stopStack = func() error {
			stopped = true
			return nil
		}
		startStack = func(stackArgs) error {
			started = true
			return nil
		}
		if err := restartStackCommand(serveArgs); err != nil {
			t.Fatalf("restartStackCommand in orphaned term scope failed: %v", err)
		}
		if !stopped || !started {
			t.Fatalf("restartStackCommand did not run stop/start: stopped=%v started=%v", stopped, started)
		}
	})

	if !t.Failed() {
		writeResult("ok")
	}
}
