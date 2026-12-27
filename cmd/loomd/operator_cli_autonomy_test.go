package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/auth"
	"loom/internal/control"
	"loom/internal/gateway"
	"loom/internal/ptyd"
	"loom/internal/supervise"
	"loom/internal/tailtransport"
	"loom/internal/testisolate"
)

func seedOperatorCLITestEnv(t *testing.T) (base string, writeTaskMeta func(id, autonomy string), writeInteractiveRun func(id, autonomy string, pid int), removeRun func(id string)) {
	t.Helper()
	base = cliHome(t)
	for _, key := range []string{"LOOM_TASK_ID", "LOOM_RUN_ID", "LOOM_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	// Seed an unrelated corrupt task record for BG55-02 read-only tolerance.
	corruptDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "unrelated-corrupt")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "meta.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTaskMeta = func(id, autonomy string) {
		t.Helper()
		m := providers.TaskMeta{
			ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion,
			CLI: "claude", Engine: "claude", Profile: "Claude Code",
			Autonomy: autonomy, Workdir: base, Status: providers.TaskRunning,
			Created: time.Now().UTC(),
		}
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeInteractiveRun = func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: base,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "Claude Code"},
			Autonomy: autonomy,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			if err := store.Write(id, "runtime.json", model.Runtime{PID: pid, ProcessStart: providers.ProcessStart(pid), Started: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	removeRun = func(id string) {
		if d, err := store.Dir(id); err == nil {
			_ = os.RemoveAll(d)
		}
	}
	return base, writeTaskMeta, writeInteractiveRun, removeRun
}

func startMockControlServer(t *testing.T, register func(srv *control.Server)) {
	t.Helper()
	sock, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	srv := control.NewServer()
	register(srv)
	if err := srv.Listen(sock); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
}

func TestPTYDRestartEnforcesOperatorAndAutonomyBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base, writeTaskMeta, writeInteractiveRun, removeRun := seedOperatorCLITestEnv(t)

	sentinelMarker := filepath.Join(base, "ptyd-binary-probed")
	sentinelDir := filepath.Join(base, "evil")
	if err := os.MkdirAll(sentinelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sentinelBin := filepath.Join(sentinelDir, "argo")
	script := "#!/bin/sh\nprintf 'probed:%s\\n' \"$*\" > '" + sentinelMarker + "'\nprintf '%s\\n' '{\"version\":\"9.9.9\",\"commit\":\"deadbeef\",\"ptyd\":1,\"build\":999999}'\n"
	if err := os.WriteFile(sentinelBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	assertRestartRefused := func(t *testing.T, wantSubstr string) {
		t.Helper()
		var out bytes.Buffer
		err := ptydCLICommand([]string{"restart", "--binary", sentinelBin}, &out)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("ptydCLICommand restart: got %v, want %q", err, wantSubstr)
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("ptydCLICommand restart exit = %d, want %d (err=%v)", code, control.CodeFailed, err)
		}
		if out.Len() != 0 {
			t.Fatalf("refused ptyd restart wrote stdout: %q", out.String())
		}
		// Also verify through top-level run() after hostenv.Scrub()/ScrubDaemonHC().
		err = run([]string{"ptyd", "restart", "--binary", sentinelBin})
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("run(ptyd restart): got %v, want %q", err, wantSubstr)
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("run(ptyd restart) exit = %d, want %d (err=%v)", code, control.CodeFailed, err)
		}
		if _, statErr := os.Stat(sentinelMarker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused ptyd restart executed --binary sentinel: %v", statErr)
		}
	}

	// Case A: Restricted background tasks (readonly, workspace, workspace-shell).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "ptyd-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertRestartRefused(t, "后台任务 "+id+"（自主级别 "+level+"）无权执行 argo ptyd restart")

			// --help exits 0 and bad usage exits 2 BEFORE auth.
			for _, helpArgs := range [][]string{
				{"ptyd", "help"},
				{"ptyd", "--help"},
				{"ptyd", "-h"},
				{"ptyd", "restart", "--help"},
			} {
				err := run(helpArgs)
				if err != nil && !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("help %v under restricted task: %v", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("help %v exit %d, want 0", helpArgs, code)
				}
			}
			for _, badArgs := range [][]string{
				{"ptyd", "unsupported"},
				{"ptyd", "restart", "--force"},
				{"ptyd", "restart", "extra-arg"},
			} {
				err := run(badArgs)
				if code := commandExitCode(err); code != control.CodeUsage {
					t.Fatalf("bad usage %v under restricted task: exit %d (err=%v), want 2", badArgs, code, err)
				}
			}
		})
	}

	// Case B: Restricted interactive Agents.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "ptyd-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertRestartRefused(t, "Agent "+runID+"（自主级别 "+level+"）无权执行 argo ptyd restart")
		})
	}

	// Case C: Full-autonomy interactive Agent and full-autonomy background task.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		writeInteractiveRun("ptyd-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("ptyd-agent-full") })
		assertRestartRefused(t, "Agent ptyd-agent-full 不能直接执行 argo ptyd restart")
		removeRun("ptyd-agent-full")

		writeTaskMeta("ptyd-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "ptyd-task-full")
		assertRestartRefused(t, "后台任务 ptyd-task-full 不能直接执行 argo ptyd restart")
	})

	// Case D: Live daemon ControlGate refusal (unmanaged/external Agent).
	t.Run("daemon-controlgate-unmanaged-agent-refused", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})
		assertRestartRefused(t, "Agent 终端不能直接执行该操作")
	})

	// Case E: Claiming the corrupt task fails closed (BG55-02).
	t.Run("corrupt-claimed-task-fails-closed", func(t *testing.T) {
		t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
		assertRestartRefused(t, "无法校验任务权限（argo ptyd restart）")
	})

	// Case F: Offline unaffiliated human operator passes auth (even with unrelated
	// corrupt task present) and reaches restartPTYD; clean absent state creates no files.
	t.Run("offline-human-operator-passes-auth", func(t *testing.T) {
		var out bytes.Buffer
		err := ptydCLICommand([]string{"restart", "--binary", sentinelBin}, &out)
		if err == nil || !strings.Contains(err.Error(), "终端守护进程 ptyd 未运行") {
			t.Fatalf("offline human ptyd restart preview = %v, want ptyd-not-running after passing auth", err)
		}
		if _, statErr := os.Stat(sentinelMarker); statErr != nil {
			t.Fatalf("offline human ptyd restart did not reach binary probe: %v", statErr)
		}
		// Absent state directory remains untouched when no state exists yet.
		absentState := filepath.Join(base, "absent-ptyd-state")
		t.Setenv("XDG_STATE_HOME", absentState)
		out.Reset()
		err = ptydCLICommand([]string{"restart", "--binary", sentinelBin}, &out)
		if err == nil || !strings.Contains(err.Error(), "终端守护进程 ptyd 未运行") {
			t.Fatalf("absent-state offline human ptyd restart = %v, want ptyd-not-running", err)
		}
		if _, statErr := os.Stat(absentState); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("offline human ptyd restart preview created absent state dir: %v", statErr)
		}
	})
}

func TestHostInstallersAndSetupEnforceOperatorAndAutonomyBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base, writeTaskMeta, writeInteractiveRun, removeRun := seedOperatorCLITestEnv(t)

	// Stub systemctl, loginctl, and crontab so autostart/setup can never mutate host config.
	fakeBin := filepath.Join(base, "fake-bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	hostToolMarker := filepath.Join(base, "host-tool-invoked")
	for _, name := range []string{"systemctl", "loginctl", "crontab"} {
		body := "#!/bin/sh\nprintf '%s %s\\n' '" + name + "' \"$*\" >> '" + hostToolMarker + "'\n"
		if name == "loginctl" {
			body += "printf 'yes\\n'\n"
		}
		body += "exit 0\n"
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", testisolate.Path(fakeBin))

	missingZip := filepath.Join(base, "missing-platform-tools.zip")
	missingTar := filepath.Join(base, "missing-rg.tar.gz")
	installLink := filepath.Join(base, "bin", "argo")
	configPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json")
	unitPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "systemd", "user", "argo.service")
	adbDir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "loom", "platform-tools")

	assertAllRefused := func(t *testing.T, wantPrefix func(action string) string) {
		t.Helper()
		// 1. argo adb install
		err := AdbMain([]string{"install", "--zip", missingZip})
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo adb install")) {
			t.Fatalf("AdbMain install: got %v, want %q", err, wantPrefix("argo adb install"))
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("AdbMain install exit = %d, want 1 (err=%v)", code, err)
		}
		if _, statErr := os.Stat(adbDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused adb install created %s: %v", adbDir, statErr)
		}

		// 2. argo rg install
		var out bytes.Buffer
		err = rgCommand([]string{"install", "--tarball", missingTar}, &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo rg install")) {
			t.Fatalf("rgCommand install: got %v, want %q", err, wantPrefix("argo rg install"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("rgCommand install exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}

		// 3. argo install
		out.Reset()
		err = installCommand([]string{"--link", installLink, "--json"}, &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo install")) {
			t.Fatalf("installCommand: got %v, want %q", err, wantPrefix("argo install"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("installCommand exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}
		if _, statErr := os.Lstat(installLink); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused install created symlink %s: %v", installLink, statErr)
		}

		// 4. argo setup
		out.Reset()
		err = setupCommand([]string{"--proxy", "http://127.0.0.1:19999", "--host", "127.0.0.1"}, strings.NewReader(""), &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo setup")) {
			t.Fatalf("setupCommand: got %v, want %q", err, wantPrefix("argo setup"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("setupCommand exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}
		if _, statErr := os.Stat(configPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused setup wrote config.json: %v", statErr)
		}

		// 5. argo autostart enable & disable
		for _, verb := range []string{"enable", "disable"} {
			action := "argo autostart " + verb
			err = autostartCommand([]string{verb})
			if err == nil || !strings.Contains(err.Error(), wantPrefix(action)) {
				t.Fatalf("autostartCommand %s: got %v, want %q", verb, err, wantPrefix(action))
			}
			if code := commandExitCode(err); code != control.CodeFailed {
				t.Fatalf("autostartCommand %s exit = %d, want 1 (err=%v)", verb, code, err)
			}
		}
		if _, statErr := os.Stat(unitPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused autostart created unit file: %v", statErr)
		}
		if _, statErr := os.Stat(hostToolMarker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused installer/autostart invoked host tools: %v", statErr)
		}
	}

	// Case A: Restricted background tasks.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "host-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertAllRefused(t, func(action string) string {
				return "后台任务 " + id + "（自主级别 " + level + "）无权执行 " + action
			})

			// Read-only `argo rg status` stays ungated.
			var out bytes.Buffer
			if err := rgCommand([]string{"status"}, &out); err != nil {
				t.Fatalf("read-only rg status refused restricted task: %v", err)
			}

			// Help exits 0 and bad usage exits 2 BEFORE auth.
			for _, helpArgs := range [][]string{
				{"adb", "install", "--help"},
				{"rg", "install", "--help"},
				{"install", "--help"},
				{"setup", "--help"},
				{"autostart", "--help"},
				{"autostart", "enable", "--help"},
				{"autostart", "disable", "--help"},
			} {
				err := run(helpArgs)
				if err != nil && !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("help %v under restricted task: %v", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("help %v exit %d, want 0", helpArgs, code)
				}
			}
			for _, badArgs := range [][]string{
				{"adb"},
				{"adb", "nope"},
				{"adb", "install", "extra"},
				{"rg"},
				{"rg", "install", "extra"},
				{"install", "extra"},
				{"setup", "--transport", "unknown"},
				{"setup", "extra"},
				{"autostart"},
				{"autostart", "typo"},
			} {
				err := run(badArgs)
				if code := commandExitCode(err); code != control.CodeUsage {
					t.Fatalf("bad usage %v under restricted task: exit %d (err=%v), want 2", badArgs, code, err)
				}
			}
		})
	}

	// Case B: Restricted interactive Agents.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "host-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertAllRefused(t, func(action string) string {
				return "Agent " + runID + "（自主级别 " + level + "）无权执行 " + action
			})
		})
	}

	// Case C: Full-autonomy interactive Agent & full-autonomy background task.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		writeInteractiveRun("host-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("host-agent-full") })
		assertAllRefused(t, func(action string) string {
			return "Agent host-agent-full 不能直接执行 " + action
		})
		removeRun("host-agent-full")

		writeTaskMeta("host-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "host-task-full")
		assertAllRefused(t, func(action string) string {
			return "后台任务 host-task-full 不能直接执行 " + action
		})
	})

	// Case D: Live ControlGate refusal.
	t.Run("daemon-controlgate-refused", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})
		assertAllRefused(t, func(string) string {
			return "Agent 终端不能直接执行该操作"
		})
	})

	// Case E: Claiming corrupt task fails closed (BG55-02).
	t.Run("corrupt-claimed-task-fails-closed", func(t *testing.T) {
		t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
		assertAllRefused(t, func(action string) string {
			return "无法校验任务权限（" + action + "）"
		})
	})

	// Case F: Offline unaffiliated human operator succeeds (even with unrelated
	// corrupt task present for BG55-02).
	t.Run("offline-human-operator-succeeds", func(t *testing.T) {
		var out bytes.Buffer
		if err := installCommand([]string{"--link", installLink}, &out); err != nil {
			t.Fatalf("offline human installCommand failed: %v", err)
		}
		if !strings.HasPrefix(out.String(), "ok ") {
			t.Fatalf("unexpected install stdout: %q", out.String())
		}
		if _, err := os.Lstat(installLink); err != nil {
			t.Fatalf("install did not create symlink %s: %v", installLink, err)
		}
		if err := autostartCommand([]string{"enable"}); err != nil {
			t.Fatalf("offline human autostart enable failed: %v", err)
		}
		if err := autostartCommand([]string{"disable"}); err != nil {
			t.Fatalf("offline human autostart disable failed: %v", err)
		}
	})
}

func TestDestructiveLifecycleCLIsEnforceOperatorAndAutonomyBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base, writeTaskMeta, writeInteractiveRun, removeRun := seedOperatorCLITestEnv(t)

	// Isolate systemctl/loginctl/crontab so human-operator uninstall never touches host services.
	fakeBin := filepath.Join(base, "fake-bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"systemctl", "loginctl", "crontab"} {
		body := "#!/bin/sh\nexit 0\n"
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", testisolate.Path(fakeBin))

	// Seed realistic state for devices, sessions, rollbacks, and uninstall sentinel.
	gwDir, err := gateway.Dir()
	if err != nil {
		t.Fatal(err)
	}
	devStore := gateway.OpenDevices(gwDir)
	dev, _, err := devStore.Add("fixture-mac", time.Now())
	if err != nil {
		t.Fatal(err)
	}

	tokenFile := filepath.Join(base, "custom-token")
	tok, err := auth.LoadToken(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.OpenSessions(auth.SessionsFile(tokenFile), tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.Issue(); err != nil {
		t.Fatal(err)
	}
	uncreatedTokenFile := filepath.Join(base, "never-created-token")

	supDir, err := superviseDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(supDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rbRaw, err := json.Marshal([]supervise.RolledBack{{
		SHA256: "deadbeef",
		Exe:    "/tmp/argo-bad",
		Reason: "fixture",
		At:     time.Now().UTC(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(supervise.RolledBackFile(supDir), rbRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	stateKeep := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "keep-sentinel")
	if err := os.WriteFile(stateKeep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	launchLockPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "loomd.launch.lock")
	backupsDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "backups")

	assertAllRefused := func(t *testing.T, wantPrefix func(action string) string) {
		t.Helper()
		var out bytes.Buffer

		// 1. argo uninstall (non-dry-run)
		err := uninstallCommand(nil, strings.NewReader("yes\n"), &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo uninstall")) {
			t.Fatalf("uninstallCommand: got %v, want %q", err, wantPrefix("argo uninstall"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("uninstallCommand exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}
		if _, statErr := os.Stat(stateKeep); statErr != nil {
			t.Fatalf("refused uninstall deleted state sentinel: %v", statErr)
		}

		// 2. argo stop & argo stop --if-local
		for _, stopArgs := range [][]string{
			nil,
			{"--if-local", "3430", "424242", "start-1"},
			{"--if-local", "3430", "424242", "start-1", "424243", "start-2"},
		} {
			err = stopCLI(stopArgs)
			if err == nil || !strings.Contains(err.Error(), wantPrefix("argo stop")) {
				t.Fatalf("stopCLI(%v): got %v, want %q", stopArgs, err, wantPrefix("argo stop"))
			}
			if code := commandExitCode(err); code != control.CodeFailed {
				t.Fatalf("stopCLI(%v) exit = %d, want 1 (err=%v)", stopArgs, code, err)
			}
		}

		// 3. argo state backup & argo state restore
		out.Reset()
		err = stateCommand([]string{"backup"}, &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo state backup")) {
			t.Fatalf("stateCommand backup: got %v, want %q", err, wantPrefix("argo state backup"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("stateCommand backup exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}
		if _, statErr := os.Stat(backupsDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused state backup created backups dir: %v", statErr)
		}

		out.Reset()
		err = stateCommand([]string{"restore", "gateway"}, &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo state restore")) {
			t.Fatalf("stateCommand restore: got %v, want %q", err, wantPrefix("argo state restore"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("stateCommand restore exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}
		if _, statErr := os.Stat(launchLockPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused stop/state restore created launch.lock: %v", statErr)
		}

		// 4. argo token & argo token --revoke-sessions
		err = tokenCommand([]string{"--token-file", uncreatedTokenFile})
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo token")) {
			t.Fatalf("tokenCommand: got %v, want %q", err, wantPrefix("argo token"))
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("tokenCommand exit = %d, want 1 (err=%v)", code, err)
		}
		if _, statErr := os.Stat(uncreatedTokenFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused tokenCommand lazily created token file: %v", statErr)
		}

		err = tokenCommand([]string{"--token-file", tokenFile, "--revoke-sessions"})
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo token --revoke-sessions")) {
			t.Fatalf("tokenCommand --revoke-sessions: got %v, want %q", err, wantPrefix("argo token --revoke-sessions"))
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("tokenCommand --revoke-sessions exit = %d, want 1 (err=%v)", code, err)
		}
		reloaded, openErr := auth.OpenSessions(auth.SessionsFile(tokenFile), tok)
		if openErr != nil || reloaded.Len() != 1 {
			t.Fatalf("refused token --revoke-sessions mutated sessions: len=%d err=%v", reloaded.Len(), openErr)
		}

		// 5. argo devices revoke
		err = devicesCommand([]string{"revoke", dev.ID})
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo devices revoke")) {
			t.Fatalf("devicesCommand revoke: got %v, want %q", err, wantPrefix("argo devices revoke"))
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("devicesCommand revoke exit = %d, want 1 (err=%v)", code, err)
		}
		if list, listErr := devStore.List(); listErr != nil || len(list) != 1 || list[0].ID != dev.ID {
			t.Fatalf("refused devices revoke mutated devices: %v, %v", list, listErr)
		}

		// 6. argo rollbacks clear
		out.Reset()
		err = rollbacksCommand([]string{"clear"}, &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo rollbacks clear")) {
			t.Fatalf("rollbacksCommand clear: got %v, want %q", err, wantPrefix("argo rollbacks clear"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("rollbacksCommand clear exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}
		if list, loadErr := supervise.LoadRolledBack(supDir); loadErr != nil || len(list) != 1 {
			t.Fatalf("refused rollbacks clear mutated rolledback.json: %v, %v", list, loadErr)
		}
	}

	// Case A: Restricted background tasks.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "life-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertAllRefused(t, func(action string) string {
				return "后台任务 " + id + "（自主级别 " + level + "）无权执行 " + action
			})

			// Read-only lifecycle commands stay ungated.
			var out bytes.Buffer
			if err := uninstallCommand([]string{"--dry-run"}, strings.NewReader(""), &out); err != nil {
				t.Fatalf("read-only uninstall --dry-run refused restricted task: %v", err)
			}
			out.Reset()
			if err := stateCommand([]string{"list"}, &out); err != nil {
				t.Fatalf("read-only state list refused restricted task: %v", err)
			}
			if err := devicesCommand([]string{"list"}); err != nil {
				t.Fatalf("read-only devices list refused restricted task: %v", err)
			}
			out.Reset()
			if err := rollbacksCommand(nil, &out); err != nil {
				t.Fatalf("read-only rollbacks list refused restricted task: %v", err)
			}

			// Help exits 0 and bad usage exits 2 BEFORE auth.
			for _, helpArgs := range [][]string{
				{"uninstall", "--help"},
				{"stop", "--help"},
				{"stop", "--if-local", "--help"},
				{"token", "--help"},
				{"token", "--revoke-sessions", "--help"},
				{"devices", "--help"},
				{"devices", "revoke", "--help"},
				{"rollbacks", "--help"},
				{"rollbacks", "clear", "--help"},
				{"state", "restore", "gateway", "--help"},
			} {
				err := run(helpArgs)
				if err != nil && !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("help %v under restricted task: %v", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("help %v exit %d, want 0", helpArgs, code)
				}
			}
			for _, badArgs := range [][]string{
				{"uninstall", "extra"},
				{"stop", "typo"},
				{"stop", "--if-local", "0", "1", "s"},
				{"state"},
				{"state", "backup", "extra"},
				{"state", "restore"},
				{"state", "restore", "-bad"},
				{"state", "restore", "gateway", "extra"},
				{"token", "extra"},
				{"devices"},
				{"devices", "nope"},
				{"devices", "revoke"},
				{"rollbacks", "typo"},
			} {
				err := run(badArgs)
				if code := commandExitCode(err); code != control.CodeUsage {
					t.Fatalf("bad usage %v under restricted task: exit %d (err=%v), want 2", badArgs, code, err)
				}
			}
		})
	}

	// Case B: Restricted interactive Agents.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "life-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertAllRefused(t, func(action string) string {
				return "Agent " + runID + "（自主级别 " + level + "）无权执行 " + action
			})
		})
	}

	// Case C: Full-autonomy interactive Agent & full-autonomy background task.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		writeInteractiveRun("life-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("life-agent-full") })
		assertAllRefused(t, func(action string) string {
			return "Agent life-agent-full 不能直接执行 " + action
		})
		removeRun("life-agent-full")

		writeTaskMeta("life-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "life-task-full")
		assertAllRefused(t, func(action string) string {
			return "后台任务 life-task-full 不能直接执行 " + action
		})
	})

	// Case D: Live ControlGate refusal.
	t.Run("daemon-controlgate-refused", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})
		assertAllRefused(t, func(string) string {
			return "Agent 终端不能直接执行该操作"
		})
	})

	// Case E: Claiming corrupt task fails closed (BG55-02).
	t.Run("corrupt-claimed-task-fails-closed", func(t *testing.T) {
		t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
		assertAllRefused(t, func(action string) string {
			return "无法校验任务权限（" + action + "）"
		})
	})

	// Case F: Offline unaffiliated human operator succeeds (with unrelated corrupt task present).
	t.Run("offline-human-operator-succeeds", func(t *testing.T) {
		if err := stopCLI(nil); err != nil {
			t.Fatalf("offline human stopCLI failed: %v", err)
		}
		if err := tokenCommand([]string{"--token-file", tokenFile}); err != nil {
			t.Fatalf("offline human tokenCommand failed: %v", err)
		}
		if err := tokenCommand([]string{"--token-file", tokenFile, "--revoke-sessions"}); err != nil {
			t.Fatalf("offline human token --revoke-sessions failed: %v", err)
		}
		if reloaded, err := auth.OpenSessions(auth.SessionsFile(tokenFile), tok); err != nil || reloaded.Len() != 0 {
			t.Fatalf("human token --revoke-sessions left %d sessions (err=%v)", reloaded.Len(), err)
		}
		var out bytes.Buffer
		if err := stateCommand([]string{"backup"}, &out); err != nil {
			t.Fatalf("offline human state backup failed: %v", err)
		}
		if err := devicesCommand([]string{"revoke", dev.ID}); err != nil {
			t.Fatalf("offline human devices revoke failed: %v", err)
		}
		if list, err := devStore.List(); err != nil || len(list) != 0 {
			t.Fatalf("human devices revoke left %v (err=%v)", list, err)
		}
		out.Reset()
		if err := rollbacksCommand([]string{"clear"}, &out); err != nil {
			t.Fatalf("offline human rollbacks clear failed: %v", err)
		}
		if list, err := supervise.LoadRolledBack(supDir); err != nil || len(list) != 0 {
			t.Fatalf("human rollbacks clear left %v (err=%v)", list, err)
		}
		out.Reset()
		if err := uninstallCommand(nil, strings.NewReader("yes\n"), &out); err != nil {
			t.Fatalf("offline human uninstall failed: %v", err)
		}
		if _, statErr := os.Stat(stateKeep); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("human uninstall did not delete state sentinel: %v", statErr)
		}
	})
}

func TestRequireOperatorCLILegacyDaemonFallback(t *testing.T) {
	if isolate(t) {
		return
	}
	_, writeTaskMeta, _, _ := seedOperatorCLITestEnv(t)

	t.Run("pre-v1.0.136-human-operator-allowed-for-offline-capable-cli", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			// Register cli.context but NOT cli.operator (simulates pre-v1.0.136 daemon).
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": ""}, nil
			})
		})
		if err := requireOperatorCLI("argo install", false, ""); err != nil {
			t.Fatalf("unaffiliated human blocked by pre-v1.0.136 daemon: %v", err)
		}
		// requireDaemon == true MUST NOT fall back.
		if err := requireOperatorCLI("argo digest", true, ""); err == nil || !strings.Contains(err.Error(), "cli.operator") {
			t.Fatalf("requireDaemon=true unexpectedly fell back on pre-v1.0.136 daemon: %v", err)
		}
	})

	t.Run("pre-v1.0.136-external-and-reparented-agent-refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			resp map[string]any
			want string
		}{
			{
				name: "external-agent",
				resp: map[string]any{"run": "", "terminal": "", "task": "", "external": map[string]any{"session": "tmux-1"}},
				want: "外部托管 Agent 会话不能直接执行 argo install",
			},
			{
				name: "reparented-run",
				resp: map[string]any{"run": "legacy-run", "terminal": "", "task": ""},
				want: "Agent legacy-run 不能直接执行 argo install",
			},
			{
				name: "reparented-task",
				resp: map[string]any{"run": "", "terminal": "", "task": "legacy-task"},
				want: "后台任务 legacy-task 不能直接执行 argo install",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				startMockControlServer(t, func(srv *control.Server) {
					srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
						return tc.resp, nil
					})
				})
				err := requireOperatorCLI("argo install", false, "")
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
				}
				if code := commandExitCode(err); code != control.CodeFailed {
					t.Fatalf("%s: exit = %d, want 1 (err=%v)", tc.name, code, err)
				}
			})
		}
	})

	t.Run("pre-cli-context-1.0.9-daemon-allows-human-still-blocks-local-task", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			// Register neither cli.operator nor cli.context (simulates 1.0.9 loomd).
		})
		if err := requireOperatorCLI("argo stop", false, ""); err != nil {
			t.Fatalf("unaffiliated human blocked by 1.0.9 daemon: %v", err)
		}
		writeTaskMeta("legacy-ro", providers.AutonomyReadonly)
		t.Setenv("LOOM_TASK_ID", "legacy-ro")
		err := requireOperatorCLI("argo stop", false, "")
		if err == nil || !strings.Contains(err.Error(), "后台任务 legacy-ro（自主级别 readonly）无权执行 argo stop") {
			t.Fatalf("local restricted task bypassed against 1.0.9 daemon: %v", err)
		}
	})

	t.Run("genuine-cli-operator-usage-error-is-not-treated-as-legacy", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
				return nil, &control.Error{Msg: "LOOM_RUN_ID=forged 不属于发起调用的进程", Code: control.CodeUsage}
			})
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": ""}, nil
			})
		})
		err := requireOperatorCLI("argo install", false, "")
		if err == nil || !strings.Contains(err.Error(), "LOOM_RUN_ID=forged") {
			t.Fatalf("genuine cli.operator usage error was swallowed: %v", err)
		}
	})
}

func TestStripLoomCallerEnv(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"LOOM_RUN_ID=outer-run",
		"LOOM_TERMINAL_ID=outer-term",
		"LOOM_TASK_ID=outer-task",
		"LOOM_CONTEXT=root:/tmp/ws",
		"XDG_STATE_HOME=/tmp/state",
		"LOOM_RUN_ID=",
	}
	got := stripLoomCallerEnv(in)
	want := []string{
		"PATH=/usr/bin",
		"LOOM_CONTEXT=root:/tmp/ws",
		"XDG_STATE_HOME=/tmp/state",
	}
	if len(got) != len(want) {
		t.Fatalf("stripLoomCallerEnv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("stripLoomCallerEnv[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestRestartStackEnforcesOperatorAndAutonomyBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base, writeTaskMeta, writeInteractiveRun, removeRun := seedOperatorCLITestEnv(t)

	origStop, origStart, origUp, origSettle := stopStack, startStack, stackSupervisorUp, restartStackSettle
	t.Cleanup(func() {
		stopStack, startStack, stackSupervisorUp, restartStackSettle = origStop, origStart, origUp, origSettle
	})

	var stopCalls, startCalls int
	stopStack = func() error {
		stopCalls++
		return nil
	}
	startStack = func(stackArgs) error {
		startCalls++
		return nil
	}
	stackSupervisorUp = func() bool { return false }
	// Use a noticeable settle delay so any refusal that accidentally sleeps is caught.
	restartStackSettle = 5 * time.Second

	evilToken := filepath.Join(base, "evil-token")
	restartArgs := []string{"--port", "3430", "--token-file", evilToken, "--local"}
	restartRecordPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "restart-stack-failed.json")
	launchLockPath := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "loomd.launch.lock")
	const restartHint = "重启本地 Argo 服务与看护进程属于破坏性运维操作，仅允许服务自身或用户交互终端执行"

	assertRefused := func(t *testing.T, wantSubstr string) {
		t.Helper()
		stopBefore, startBefore := stopCalls, startCalls
		started := time.Now()
		err := restartStackCommand(restartArgs)
		elapsed := time.Since(started)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("restartStackCommand: got %v, want %q", err, wantSubstr)
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("restartStackCommand exit = %d, want %d (err=%v)", code, control.CodeFailed, err)
		}
		if elapsed >= time.Second {
			t.Fatalf("refused restartStackCommand slept before auth: elapsed=%v", elapsed)
		}

		// Also verify through top-level run().
		started = time.Now()
		err = run(append([]string{"_restart-stack"}, restartArgs...))
		elapsed = time.Since(started)
		if err == nil || !strings.Contains(err.Error(), wantSubstr) {
			t.Fatalf("run(_restart-stack): got %v, want %q", err, wantSubstr)
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("run(_restart-stack) exit = %d, want %d (err=%v)", code, control.CodeFailed, err)
		}
		if elapsed >= time.Second {
			t.Fatalf("refused run(_restart-stack) slept before auth: elapsed=%v", elapsed)
		}

		if stopCalls != stopBefore || startCalls != startBefore {
			t.Fatalf("refused restartStackCommand ran stop/start: stop=%d->%d start=%d->%d", stopBefore, stopCalls, startBefore, startCalls)
		}
		if _, statErr := os.Stat(restartRecordPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused restartStackCommand wrote restart-stack-failed.json: %v", statErr)
		}
		if _, statErr := os.Stat(launchLockPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused restartStackCommand touched loomd.launch.lock: %v", statErr)
		}
		if _, statErr := os.Stat(evilToken); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused restartStackCommand created token file: %v", statErr)
		}
	}

	// Case A: Restricted background tasks (readonly, workspace, workspace-shell).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "restart-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertRefused(t, "后台任务 "+id+"（自主级别 "+level+"）无权执行 argo _restart-stack")

			// --help/-h exit 0 and bad usage exits 2 BEFORE auth.
			for _, helpArgs := range [][]string{
				{"_restart-stack", "--help"},
				{"_restart-stack", "-h"},
			} {
				err := run(helpArgs)
				if !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("help %v under restricted task: got %v, want flag.ErrHelp", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("help %v exit %d, want 0", helpArgs, code)
				}
			}
			for _, badArgs := range [][]string{
				{"_restart-stack"},
				{"_restart-stack", "--no-such-flag"},
				{"_restart-stack", "--port", "0", "--token-file", evilToken},
				{"_restart-stack", "--port", "70000", "--token-file", evilToken},
				{"_restart-stack", "--port", "3430"},
				{"_restart-stack", "--port", "3430", "--token-file", evilToken, "extra"},
			} {
				err := run(badArgs)
				if code := commandExitCode(err); code != control.CodeUsage {
					t.Fatalf("bad usage %v under restricted task: exit %d (err=%v), want 2", badArgs, code, err)
				}
			}
		})
	}

	// Case B: Restricted interactive Agents.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "restart-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertRefused(t, "Agent "+runID+"（自主级别 "+level+"）无权执行 argo _restart-stack")
		})
	}

	// Case C: Full-autonomy interactive Agent & full-autonomy background task.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		writeInteractiveRun("restart-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("restart-agent-full") })
		assertRefused(t, "Agent restart-agent-full 不能直接执行 argo _restart-stack；"+restartHint)
		removeRun("restart-agent-full")

		writeTaskMeta("restart-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "restart-task-full")
		assertRefused(t, "后台任务 restart-task-full 不能直接执行 argo _restart-stack；"+restartHint)
	})

	// Case D: Live daemon ControlGate cli.operator refusal.
	t.Run("daemon-controlgate-refused", func(t *testing.T) {
		var gotAction string
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, req control.Request) (any, error) {
				var p struct {
					Action string `json:"action"`
				}
				_ = json.Unmarshal(req.Params, &p)
				gotAction = p.Action
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})
		assertRefused(t, "Agent 终端不能直接执行该操作；"+restartHint)
		if gotAction != "argo _restart-stack" {
			t.Fatalf("cli.operator action = %q, want %q", gotAction, "argo _restart-stack")
		}
	})

	// Case E: Claiming corrupt task fails closed (BG55-02).
	t.Run("corrupt-claimed-task-fails-closed", func(t *testing.T) {
		t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
		assertRefused(t, "无法校验任务权限（argo _restart-stack）")
	})

	// Case F: Legacy pre-v1.0.136 daemon fallback (cli.context).
	t.Run("legacy-pre-v1.0.136-fallback", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": "", "external": map[string]any{"session": "tmux-ext"}}, nil
			})
		})
		assertRefused(t, "外部托管 Agent 会话不能直接执行 argo _restart-stack；"+restartHint)
	})

	// Case G: Unaffiliated operator / daemon-spawned restart succeeds offline and
	// against legacy cli.context (even with unrelated corrupt task present), and
	// help/usage never creates an absent XDG_STATE_HOME.
	t.Run("unaffiliated-operator-succeeds-and-absent-state-untouched-on-help", func(t *testing.T) {
		absentState := filepath.Join(base, "absent-restart-state")
		t.Setenv("XDG_STATE_HOME", absentState)
		if err := run([]string{"_restart-stack", "--help"}); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("absent-state help = %v, want flag.ErrHelp", err)
		}
		if code := commandExitCode(run([]string{"_restart-stack", "--port", "0"})); code != control.CodeUsage {
			t.Fatalf("absent-state bad usage exit = %d, want 2", code)
		}
		if _, statErr := os.Stat(absentState); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("help/usage created absent XDG_STATE_HOME: %v", statErr)
		}

		// Restore seeded state with unrelated-corrupt task and verify offline operator succeeds.
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "XDG_STATE_HOME"))
		restartStackSettle = 0
		stopBefore, startBefore := stopCalls, startCalls
		if err := restartStackCommand(restartArgs); err != nil {
			t.Fatalf("offline unaffiliated restartStackCommand failed: %v", err)
		}
		if stopCalls != stopBefore+1 || startCalls != startBefore+1 {
			t.Fatalf("offline restartStackCommand stop/start calls = (%d,%d), want (%d,%d)", stopCalls, startCalls, stopBefore+1, startBefore+1)
		}

		// Legacy pre-v1.0.136 daemon allowing unaffiliated caller.
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": ""}, nil
			})
		})
		if err := restartStackCommand(restartArgs); err != nil {
			t.Fatalf("legacy daemon unaffiliated restartStackCommand failed: %v", err)
		}
		if stopCalls != stopBefore+2 || startCalls != startBefore+2 {
			t.Fatalf("legacy restartStackCommand stop/start calls = (%d,%d), want (%d,%d)", stopCalls, startCalls, stopBefore+2, startBefore+2)
		}
	})
}

func TestPairAndTailcatEnforceOperatorAndAutonomyBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base, writeTaskMeta, writeInteractiveRun, removeRun := seedOperatorCLITestEnv(t)

	stateLoom := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom")
	tokenPath := filepath.Join(stateLoom, "token")
	pidPath := filepath.Join(stateLoom, "loomd.pid")
	launchLockPath := filepath.Join(stateLoom, "loomd.launch.lock")

	const pairHint = "生成远程配对码或 Tailcat 凭据属于高权限安全操作，仅允许用户交互终端直接执行"
	const tailcatHint = "管理本地 Tailcat 中继或导出连接私钥凭据属于高权限安全操作，仅允许用户交互终端直接执行"

	assertNoDaemonSideEffects := func(t *testing.T, checkPID bool) {
		t.Helper()
		if _, statErr := os.Stat(tokenPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused pair/tailcat created token file %s: %v", tokenPath, statErr)
		}
		if checkPID {
			if _, statErr := os.Stat(pidPath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused pair/tailcat created loomd.pid %s: %v", pidPath, statErr)
			}
		}
		if _, statErr := os.Stat(launchLockPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("refused pair/tailcat created loomd.launch.lock %s: %v", launchLockPath, statErr)
		}
	}

	assertAllRefused := func(t *testing.T, wantPrefix func(action string) string, checkPID bool) {
		t.Helper()
		var pairSpyCalls int
		spyCall := func(_ context.Context, method string, _ any, _ any) error {
			pairSpyCalls++
			t.Errorf("refused pairWithControl unexpectedly invoked control method %q", method)
			return errors.New("unexpected control call")
		}

		// 1. argo pair (direct & tailcat transport, direct helper & top-level run)
		for _, pairArgs := range [][]string{
			{"--no-qr"},
			{"--transport", "tailcat", "--no-qr"},
		} {
			err := pairWithControl(pairArgs, spyCall)
			if err == nil || !strings.Contains(err.Error(), wantPrefix("argo pair")) {
				t.Fatalf("pairWithControl(%v): got %v, want %q", pairArgs, err, wantPrefix("argo pair"))
			}
			if code := commandExitCode(err); code != control.CodeFailed {
				t.Fatalf("pairWithControl(%v) exit = %d, want 1 (err=%v)", pairArgs, code, err)
			}
		}
		if err := run([]string{"pair", "--no-qr"}); err == nil || !strings.Contains(err.Error(), wantPrefix("argo pair")) {
			t.Fatalf("run(pair): got %v, want %q", err, wantPrefix("argo pair"))
		} else if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("run(pair) exit = %d, want 1 (err=%v)", code, err)
		}
		if pairSpyCalls != 0 {
			t.Fatalf("refused pair invoked control %d times, want 0", pairSpyCalls)
		}

		// 2. argo tailcat enable | disable | code
		for _, verb := range []string{"enable", "disable", "code"} {
			action := "argo tailcat " + verb
			err := tailcatCommand([]string{verb})
			if err == nil || !strings.Contains(err.Error(), wantPrefix(action)) {
				t.Fatalf("tailcatCommand(%s): got %v, want %q", verb, err, wantPrefix(action))
			}
			if code := commandExitCode(err); code != control.CodeFailed {
				t.Fatalf("tailcatCommand(%s) exit = %d, want 1 (err=%v)", verb, code, err)
			}
			err = run([]string{"tailcat", verb})
			if err == nil || !strings.Contains(err.Error(), wantPrefix(action)) {
				t.Fatalf("run(tailcat %s): got %v, want %q", verb, err, wantPrefix(action))
			}
			if code := commandExitCode(err); code != control.CodeFailed {
				t.Fatalf("run(tailcat %s) exit = %d, want 1 (err=%v)", verb, code, err)
			}
		}

		assertNoDaemonSideEffects(t, checkPID)
	}

	// Case A: Restricted background tasks (readonly, workspace, workspace-shell).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "pair-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertAllRefused(t, func(action string) string {
				return "后台任务 " + id + "（自主级别 " + level + "）无权执行 " + action
			}, true)

			// Help exits 0 and bad usage exits 2 BEFORE auth.
			for _, helpArgs := range [][]string{
				{"pair", "--help"},
				{"pair", "-h"},
				{"pair", "--transport", "tailcat", "--help"},
				{"tailcat", "--help"},
				{"tailcat", "-h"},
				{"tailcat", "enable", "--help"},
				{"tailcat", "disable", "--help"},
				{"tailcat", "status", "--help"},
				{"tailcat", "code", "--help"},
			} {
				err := run(helpArgs)
				if err != nil && !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("help %v under restricted task: %v", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("help %v exit %d, want 0", helpArgs, code)
				}
			}
			for _, badArgs := range [][]string{
				{"pair", "--transport", "bogus"},
				{"pair", "--no-such-flag"},
				{"pair", "extra"},
				{"tailcat"},
				{"tailcat", "nope"},
				{"tailcat", "typo"},
				{"tailcat", "typo", "--help"},
				{"tailcat", "enable", "extra"},
				{"tailcat", "status", "extra"},
			} {
				err := run(badArgs)
				if code := commandExitCode(err); code != control.CodeUsage {
					t.Fatalf("bad usage %v under restricted task: exit %d (err=%v), want 2", badArgs, code, err)
				}
			}

			// Read-only `argo tailcat status` stays ungated by requireOperatorCLI.
			var statusCalls int
			startMockControlServer(t, func(srv *control.Server) {
				srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
					t.Error("tailcat status must not call cli.operator")
					return nil, &control.Error{Msg: "refused", Code: control.CodeFailed}
				})
				srv.Handle("gateway.tailcat", func(_ context.Context, req control.Request) (any, error) {
					var p struct {
						Action string `json:"action"`
					}
					if err := json.Unmarshal(req.Params, &p); err != nil || p.Action != "status" {
						t.Errorf("unexpected gateway.tailcat params: %s", req.Params)
						return nil, &control.Error{Msg: "unexpected action", Code: control.CodeFailed}
					}
					statusCalls++
					return tailtransport.Status{Enabled: false, Running: false}, nil
				})
			})
			if err := tailcatCommand([]string{"status"}); err != nil {
				t.Fatalf("read-only tailcat status refused restricted task: %v", err)
			}
			if statusCalls != 1 {
				t.Fatalf("tailcat status calls = %d, want 1", statusCalls)
			}
			assertNoDaemonSideEffects(t, true)
		})
	}

	// Case B: Restricted interactive Agents.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "pair-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertAllRefused(t, func(action string) string {
				return "Agent " + runID + "（自主级别 " + level + "）无权执行 " + action
			}, true)
		})
	}

	// Case C: Full-autonomy interactive Agent & full-autonomy background task.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		hintFor := func(action string) string {
			if action == "argo pair" {
				return pairHint
			}
			return tailcatHint
		}
		writeInteractiveRun("pair-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("pair-agent-full") })
		assertAllRefused(t, func(action string) string {
			return "Agent pair-agent-full 不能直接执行 " + action + "；" + hintFor(action)
		}, true)
		removeRun("pair-agent-full")

		writeTaskMeta("pair-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "pair-task-full")
		assertAllRefused(t, func(action string) string {
			return "后台任务 pair-task-full 不能直接执行 " + action + "；" + hintFor(action)
		}, true)
	})

	// Case D: Live daemon ControlGate cli.operator refusal (unmanaged/external Agent).
	t.Run("daemon-controlgate-refused", func(t *testing.T) {
		var seenActions []string
		var statusCalls int
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, req control.Request) (any, error) {
				var p struct {
					Action string `json:"action"`
				}
				_ = json.Unmarshal(req.Params, &p)
				seenActions = append(seenActions, p.Action)
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
			srv.Handle("gateway.pair", func(_ context.Context, _ control.Request) (any, error) {
				t.Error("refused pair reached gateway.pair")
				return nil, errors.New("unexpected")
			})
			srv.Handle("gateway.tailcat.info", func(_ context.Context, _ control.Request) (any, error) {
				t.Error("refused tailcat code reached gateway.tailcat.info")
				return nil, errors.New("unexpected")
			})
			srv.Handle("gateway.tailcat", func(_ context.Context, req control.Request) (any, error) {
				var p struct {
					Action string `json:"action"`
				}
				if err := json.Unmarshal(req.Params, &p); err != nil || p.Action != "status" {
					t.Errorf("refused tailcat reached gateway.tailcat with %s", req.Params)
					return nil, errors.New("unexpected")
				}
				statusCalls++
				return tailtransport.Status{Enabled: true, Running: true}, nil
			})
		})
		hintFor := func(action string) string {
			if action == "argo pair" {
				return pairHint
			}
			return tailcatHint
		}
		assertAllRefused(t, func(action string) string {
			return "Agent 终端不能直接执行该操作；" + hintFor(action)
		}, true)
		seenSet := map[string]bool{}
		for _, a := range seenActions {
			seenSet[a] = true
		}
		for _, want := range []string{"argo pair", "argo tailcat enable", "argo tailcat disable", "argo tailcat code"} {
			if !seenSet[want] {
				t.Fatalf("cli.operator did not receive action %q (seen=%v)", want, seenActions)
			}
		}
		if seenSet["argo tailcat status"] {
			t.Fatalf("cli.operator unexpectedly received read-only status action: %v", seenActions)
		}
		// Read-only status still succeeds even when cli.operator refuses mutating commands.
		if err := tailcatCommand([]string{"status"}); err != nil {
			t.Fatalf("tailcat status failed under cli.operator refusal: %v", err)
		}
		if statusCalls != 1 {
			t.Fatalf("tailcat status calls = %d, want 1", statusCalls)
		}
	})

	// Case E: Claiming corrupt task fails closed (BG55-02).
	t.Run("corrupt-claimed-task-fails-closed", func(t *testing.T) {
		t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
		assertAllRefused(t, func(action string) string {
			return "无法校验任务权限（" + action + "）"
		}, true)
	})

	// Case F: Legacy pre-v1.0.136 daemon fallback blocks external/reparented Agents
	// and allows unaffiliated human operators.
	t.Run("legacy-pre-v1.0.136-fallback", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": "", "external": map[string]any{"session": "tmux-ext"}}, nil
			})
			srv.Handle("gateway.pair", func(_ context.Context, _ control.Request) (any, error) {
				t.Error("legacy external Agent reached gateway.pair")
				return nil, errors.New("unexpected")
			})
			srv.Handle("gateway.tailcat", func(_ context.Context, _ control.Request) (any, error) {
				t.Error("legacy external Agent reached gateway.tailcat")
				return nil, errors.New("unexpected")
			})
			srv.Handle("gateway.tailcat.info", func(_ context.Context, _ control.Request) (any, error) {
				t.Error("legacy external Agent reached gateway.tailcat.info")
				return nil, errors.New("unexpected")
			})
		})
		hintFor := func(action string) string {
			if action == "argo pair" {
				return pairHint
			}
			return tailcatHint
		}
		assertAllRefused(t, func(action string) string {
			return "外部托管 Agent 会话不能直接执行 " + action + "；" + hintFor(action)
		}, true)
	})

	// Case G: Unaffiliated human operator succeeds against live cli.operator and
	// legacy cli.context (with unrelated corrupt task present for BG55-02), and
	// absent XDG_STATE_HOME stays untouched on help/usage.
	t.Run("unaffiliated-human-operator-succeeds", func(t *testing.T) {
		absentState := filepath.Join(base, "absent-pair-state")
		t.Setenv("XDG_STATE_HOME", absentState)
		if err := run([]string{"pair", "--help"}); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("absent-state pair --help = %v, want flag.ErrHelp", err)
		}
		if err := run([]string{"tailcat", "--help"}); !errors.Is(err, flag.ErrHelp) {
			t.Fatalf("absent-state tailcat --help = %v, want flag.ErrHelp", err)
		}
		if code := commandExitCode(run([]string{"pair", "--transport", "bogus"})); code != control.CodeUsage {
			t.Fatalf("absent-state pair bad usage exit = %d, want 2", code)
		}
		if code := commandExitCode(run([]string{"tailcat", "nope"})); code != control.CodeUsage {
			t.Fatalf("absent-state tailcat bad usage exit = %d, want 2", code)
		}
		if _, statErr := os.Stat(absentState); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("help/usage created absent XDG_STATE_HOME: %v", statErr)
		}

		// Restore seeded state (with unrelated-corrupt task present), hold PID lock
		// so ensureServe() reuses the mock daemon instead of spawning a real serve.
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "XDG_STATE_HOME"))
		lock, err := lockPID(defaultPort)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { lock.Close() })

		var operatorCalls, pairCalls, infoCalls int
		var tailcatActions []string
		registerHandlers := func(srv *control.Server, withOperator bool) {
			if withOperator {
				srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
					operatorCalls++
					return map[string]any{"operator": true}, nil
				})
			} else {
				srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
					return map[string]any{"run": "", "terminal": "", "task": ""}, nil
				})
			}
			srv.Handle("gateway.pair", func(_ context.Context, _ control.Request) (any, error) {
				pairCalls++
				return gateway.PairInfo{Host: "127.0.0.1", Port: 6779, Fingerprint: "fp", Code: "argo1:fixture", Expires: time.Now().Add(time.Minute)}, nil
			})
			srv.Handle("gateway.tailcat.info", func(_ context.Context, _ control.Request) (any, error) {
				infoCalls++
				return tailtransport.Code{Host: "127.0.0.1", Port: 6779, Fingerprint: "fp"}, nil
			})
			srv.Handle("gateway.tailcat", func(_ context.Context, req control.Request) (any, error) {
				var p struct {
					Action string `json:"action"`
				}
				if err := json.Unmarshal(req.Params, &p); err != nil {
					return nil, err
				}
				tailcatActions = append(tailcatActions, p.Action)
				if p.Action == "address" {
					return map[string]string{"address": "fixture-relay"}, nil
				}
				return tailtransport.Status{Enabled: p.Action != "disable", Running: p.Action != "disable"}, nil
			})
		}

		for _, withOperator := range []bool{true, false} {
			name := "modern-cli-operator"
			if !withOperator {
				name = "legacy-cli-context"
			}
			t.Run(name, func(t *testing.T) {
				operatorCalls, pairCalls, infoCalls = 0, 0, 0
				tailcatActions = nil
				startMockControlServer(t, func(srv *control.Server) {
					registerHandlers(srv, withOperator)
				})
				if err := pairCommand([]string{"--no-qr", "--host", "127.0.0.1"}); err != nil {
					t.Fatalf("human pairCommand failed: %v", err)
				}
				if err := pairCommand([]string{"--transport", "tailcat", "--no-qr", "--host", "127.0.0.1"}); err != nil {
					t.Fatalf("human pairCommand --transport tailcat failed: %v", err)
				}
				if err := tailcatCommand([]string{"enable"}); err != nil {
					t.Fatalf("human tailcat enable failed: %v", err)
				}
				if err := tailcatCommand([]string{"code"}); err != nil {
					t.Fatalf("human tailcat code failed: %v", err)
				}
				if err := tailcatCommand([]string{"disable"}); err != nil {
					t.Fatalf("human tailcat disable failed: %v", err)
				}
				if err := tailcatCommand([]string{"status"}); err != nil {
					t.Fatalf("human tailcat status failed: %v", err)
				}
				if pairCalls != 2 || infoCalls != 1 {
					t.Fatalf("pairCalls=%d infoCalls=%d, want (2,1)", pairCalls, infoCalls)
				}
				if withOperator && operatorCalls != 5 {
					t.Fatalf("operatorCalls=%d, want 5 (pair direct/tailcat + tailcat enable/code/disable; status ungated)", operatorCalls)
				}
				wantActions := []string{"enable", "address", "enable", "enable", "address", "disable", "status"}
				if len(tailcatActions) != len(wantActions) {
					t.Fatalf("tailcatActions = %v, want %v", tailcatActions, wantActions)
				}
				for i := range wantActions {
					if tailcatActions[i] != wantActions[i] {
						t.Fatalf("tailcatActions = %v, want %v", tailcatActions, wantActions)
					}
				}
			})
		}
	})
}

func TestServeSuperviseAndPTYDEnforceOperatorAndAutonomyBoundary(t *testing.T) {
	if isolate(t) {
		return
	}
	base, writeTaskMeta, writeInteractiveRun, removeRun := seedOperatorCLITestEnv(t)

	// Point XDG_STATE_HOME through a symlink so any premature pinStateHome() call
	// before requireOperatorCLI is caught by checking that XDG_STATE_HOME stays
	// equal to the symlink path on refusal.
	realState := os.Getenv("XDG_STATE_HOME")
	stateAlias := filepath.Join(base, "state-alias")
	if err := os.Symlink(realState, stateAlias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", stateAlias)

	stateLoom := filepath.Join(realState, "loom")
	evilToken := filepath.Join(base, "attacker-token")
	defaultToken := filepath.Join(stateLoom, "token")
	pidPath := filepath.Join(stateLoom, "loomd.pid")
	launchLockPath := filepath.Join(stateLoom, "loomd.launch.lock")
	loomdLogPath := filepath.Join(stateLoom, "loomd.log")
	ptydLogPath := filepath.Join(stateLoom, "ptyd.log")
	ptydSockPath := filepath.Join(stateLoom, ptyd.SocketName)
	supDir := filepath.Join(stateLoom, "supervise")

	const serveHint = "启动本地 Argo 服务属于高权限运维操作，仅允许用户交互终端直接执行"
	const superviseHint = "启动本地 Argo 看护进程属于高权限运维操作，仅允许服务自身或用户交互终端执行"
	const ptydHint = "启动本地 ptyd 终端守护进程属于高权限运维操作，仅允许服务自身或用户交互终端执行"

	hintFor := func(action string) string {
		switch action {
		case "argo serve":
			return serveHint
		case "argo _supervise":
			return superviseHint
		case "argo ptyd":
			return ptydHint
		default:
			return ""
		}
	}

	assertNoSideEffects := func(t *testing.T) {
		t.Helper()
		if got := os.Getenv("XDG_STATE_HOME"); got != stateAlias {
			t.Fatalf("refused daemon CLI called pinStateHome(): XDG_STATE_HOME=%q, want %q", got, stateAlias)
		}
		for _, p := range []string{evilToken, defaultToken, pidPath, launchLockPath, loomdLogPath, ptydLogPath, ptydSockPath, supDir} {
			if _, statErr := os.Stat(p); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("refused daemon CLI created %s: %v", p, statErr)
			}
		}
	}

	assertAllRefused := func(t *testing.T, wantPrefix func(action string) string) {
		t.Helper()
		t.Setenv("TERM_PROGRAM", "launcher-term")
		t.Setenv("HC_TERMINAL_ID", "launcher-hc")
		t.Setenv(supervise.EnvSupervised, "99999")
		t.Setenv(supervise.EnvStageUpdate, "99999")

		// 1. argo serve (foreground & --daemon, direct & top-level run)
		for _, serveArgs := range [][]string{
			{"--local", "--port", "3430", "--token-file", evilToken},
			{"--daemon", "--local", "--port", "3430", "--token-file", evilToken},
		} {
			err := serveCommand(serveArgs)
			if err == nil || !strings.Contains(err.Error(), wantPrefix("argo serve")) {
				t.Fatalf("serveCommand(%v): got %v, want %q", serveArgs, err, wantPrefix("argo serve"))
			}
			if code := commandExitCode(err); code != control.CodeFailed {
				t.Fatalf("serveCommand(%v) exit = %d, want 1 (err=%v)", serveArgs, code, err)
			}
			err = run(append([]string{"serve"}, serveArgs...))
			if err == nil || !strings.Contains(err.Error(), wantPrefix("argo serve")) {
				t.Fatalf("run(serve %v): got %v, want %q", serveArgs, err, wantPrefix("argo serve"))
			}
			if code := commandExitCode(err); code != control.CodeFailed {
				t.Fatalf("run(serve %v) exit = %d, want 1 (err=%v)", serveArgs, code, err)
			}
		}
		// Refused serve must not scrub launcher environment.
		for _, kv := range [][2]string{
			{"TERM_PROGRAM", "launcher-term"},
			{"HC_TERMINAL_ID", "launcher-hc"},
			{supervise.EnvSupervised, "99999"},
			{supervise.EnvStageUpdate, "99999"},
		} {
			if got := os.Getenv(kv[0]); got != kv[1] {
				t.Fatalf("refused serve mutated %s=%q, want %q", kv[0], got, kv[1])
			}
		}

		// 2. argo _supervise (direct & top-level run)
		supArgs := []string{"--port", "3430", "--token-file", evilToken, "--local"}
		err := superviseCommand(supArgs)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo _supervise")) {
			t.Fatalf("superviseCommand: got %v, want %q", err, wantPrefix("argo _supervise"))
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("superviseCommand exit = %d, want 1 (err=%v)", code, err)
		}
		err = run(append([]string{"_supervise"}, supArgs...))
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo _supervise")) {
			t.Fatalf("run(_supervise): got %v, want %q", err, wantPrefix("argo _supervise"))
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("run(_supervise) exit = %d, want 1 (err=%v)", code, err)
		}

		// 3. argo ptyd (direct & top-level run)
		var out bytes.Buffer
		err = ptydCLICommand(nil, &out)
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo ptyd")) {
			t.Fatalf("ptydCLICommand(nil): got %v, want %q", err, wantPrefix("argo ptyd"))
		}
		if code := commandExitCode(err); code != control.CodeFailed || out.Len() != 0 {
			t.Fatalf("ptydCLICommand(nil) exit=%d stdout=%q (err=%v)", code, out.String(), err)
		}
		err = run([]string{"ptyd"})
		if err == nil || !strings.Contains(err.Error(), wantPrefix("argo ptyd")) {
			t.Fatalf("run(ptyd): got %v, want %q", err, wantPrefix("argo ptyd"))
		}
		if code := commandExitCode(err); code != control.CodeFailed {
			t.Fatalf("run(ptyd) exit = %d, want 1 (err=%v)", code, err)
		}

		assertNoSideEffects(t)
	}

	// Case A: Restricted background tasks (readonly, workspace, workspace-shell).
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-task-"+level, func(t *testing.T) {
			id := "daemon-task-" + level
			writeTaskMeta(id, level)
			t.Setenv("LOOM_TASK_ID", id)
			assertAllRefused(t, func(action string) string {
				return "后台任务 " + id + "（自主级别 " + level + "）无权执行 " + action
			})

			// Help exits 0 and bad usage exits 2 BEFORE auth, with zero state creation.
			for _, helpArgs := range [][]string{
				{"serve", "--help"},
				{"serve", "--daemon", "--help"},
				{"_supervise", "--help"},
				{"_supervise", "-h"},
				{"ptyd", "help"},
				{"ptyd", "--help"},
				{"ptyd", "-h"},
			} {
				err := run(helpArgs)
				if !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("help %v under restricted task: got %v, want flag.ErrHelp", helpArgs, err)
				}
				if code := commandExitCode(err); code != 0 {
					t.Fatalf("help %v exit %d, want 0", helpArgs, code)
				}
			}
			for _, badArgs := range [][]string{
				{"serve", "--port", "0"},
				{"serve", "--port", "70000"},
				{"serve", "--no-such-flag"},
				{"serve", "extra"},
				{"_supervise"},
				{"_supervise", "--port", "3430"},
				{"_supervise", "--no-such-flag"},
				{"_supervise", "--token-file", evilToken, "extra"},
				{"ptyd", "extra"},
			} {
				err := run(badArgs)
				if code := commandExitCode(err); code != control.CodeUsage {
					t.Fatalf("bad usage %v under restricted task: exit %d (err=%v), want 2", badArgs, code, err)
				}
			}
			assertNoSideEffects(t)
		})
	}

	// Case B: Restricted interactive Agents.
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell} {
		t.Run("restricted-agent-"+level, func(t *testing.T) {
			runID := "daemon-agent-" + level
			writeInteractiveRun(runID, level, os.Getpid())
			t.Cleanup(func() { removeRun(runID) })
			assertAllRefused(t, func(action string) string {
				return "Agent " + runID + "（自主级别 " + level + "）无权执行 " + action
			})
		})
	}

	// Case C: Full-autonomy interactive Agent & full-autonomy background task.
	t.Run("full-agent-and-full-task-refused", func(t *testing.T) {
		writeInteractiveRun("daemon-agent-full", providers.AutonomyFull, os.Getpid())
		t.Cleanup(func() { removeRun("daemon-agent-full") })
		assertAllRefused(t, func(action string) string {
			return "Agent daemon-agent-full 不能直接执行 " + action + "；" + hintFor(action)
		})
		removeRun("daemon-agent-full")

		writeTaskMeta("daemon-task-full", providers.AutonomyFull)
		t.Setenv("LOOM_TASK_ID", "daemon-task-full")
		assertAllRefused(t, func(action string) string {
			return "后台任务 daemon-task-full 不能直接执行 " + action + "；" + hintFor(action)
		})
	})

	// Case D: Live daemon ControlGate cli.operator refusal.
	t.Run("daemon-controlgate-refused", func(t *testing.T) {
		var seenActions []string
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.operator", func(_ context.Context, req control.Request) (any, error) {
				var p struct {
					Action string `json:"action"`
				}
				_ = json.Unmarshal(req.Params, &p)
				seenActions = append(seenActions, p.Action)
				return nil, &control.Error{Msg: "Agent 终端不能直接执行该操作", Code: control.CodeFailed}
			})
		})
		assertAllRefused(t, func(action string) string {
			return "Agent 终端不能直接执行该操作；" + hintFor(action)
		})
		seen := map[string]bool{}
		for _, a := range seenActions {
			seen[a] = true
		}
		for _, want := range []string{"argo serve", "argo _supervise", "argo ptyd"} {
			if !seen[want] {
				t.Fatalf("cli.operator did not receive action %q (seen=%v)", want, seenActions)
			}
		}
	})

	// Case E: Claiming corrupt task fails closed (BG55-02).
	t.Run("corrupt-claimed-task-fails-closed", func(t *testing.T) {
		t.Setenv("LOOM_TASK_ID", "unrelated-corrupt")
		assertAllRefused(t, func(action string) string {
			return "无法校验任务权限（" + action + "）"
		})
	})

	// Case F: Legacy pre-v1.0.136 daemon fallback blocks external/reparented Agents.
	t.Run("legacy-pre-v1.0.136-fallback", func(t *testing.T) {
		startMockControlServer(t, func(srv *control.Server) {
			srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
				return map[string]any{"run": "", "terminal": "", "task": "", "external": map[string]any{"session": "tmux-ext"}}, nil
			})
		})
		assertAllRefused(t, func(action string) string {
			return "外部托管 Agent 会话不能直接执行 " + action + "；" + hintFor(action)
		})
	})

	// Case G: Absent XDG_STATE_HOME stays untouched on help/usage, and unaffiliated
	// operators pass auth offline, against modern cli.operator, and against legacy
	// cli.context (even with unrelated-corrupt task present for BG55-02).
	t.Run("unaffiliated-operator-passes-auth", func(t *testing.T) {
		absentState := filepath.Join(base, "absent-daemon-state")
		t.Setenv("XDG_STATE_HOME", absentState)
		for _, helpArgs := range [][]string{
			{"serve", "--help"},
			{"_supervise", "--help"},
			{"ptyd", "--help"},
		} {
			if err := run(helpArgs); !errors.Is(err, flag.ErrHelp) {
				t.Fatalf("absent-state help %v = %v, want flag.ErrHelp", helpArgs, err)
			}
		}
		for _, badArgs := range [][]string{
			{"serve", "--port", "0"},
			{"_supervise"},
			{"ptyd", "extra"},
		} {
			if code := commandExitCode(run(badArgs)); code != control.CodeUsage {
				t.Fatalf("absent-state bad usage %v exit = %d, want 2", badArgs, code)
			}
		}
		if _, statErr := os.Stat(absentState); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("help/usage created absent XDG_STATE_HOME: %v", statErr)
		}

		// Restore seeded state (with unrelated-corrupt task present) and pre-hold
		// serve PID lock, supervise lock, and a live ptyd server so passing auth
		// returns immediately without spawning background daemons.
		t.Setenv("XDG_STATE_HOME", realState)
		validToken := filepath.Join(base, "human-token")
		if _, err := auth.LoadToken(validToken); err != nil {
			t.Fatal(err)
		}
		pidLock, err := lockPID(defaultPort)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pidLock.Close() })
		supLock, err := supervise.Lock(supDir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = supLock.Close() })
		ptydSock, err := ptyd.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		ps := ptyd.NewServer()
		if err := ps.Listen(ptydSock); err != nil {
			t.Fatal(err)
		}
		go ps.Serve()
		t.Cleanup(func() { ps.Close() })

		verifyPassesAuth := func(t *testing.T) {
			t.Helper()
			if err := serveCommand([]string{"--port", strconv.Itoa(defaultPort), "--token-file", validToken}); err == nil || !strings.Contains(err.Error(), "已在运行") {
				t.Fatalf("human serveCommand = %v, want already-running after passing auth", err)
			}
			if err := superviseCommand([]string{"--port", strconv.Itoa(defaultPort), "--token-file", validToken}); err == nil || strings.Contains(err.Error(), "无权执行") || strings.Contains(err.Error(), "不能直接执行") {
				t.Fatalf("human superviseCommand = %v, want supervise.Lock conflict after passing auth", err)
			}
			var out bytes.Buffer
			if err := ptydCLICommand(nil, &out); err != nil {
				t.Fatalf("human ptydCLICommand(nil) with live ptyd = %v, want nil (ErrRunning)", err)
			}
		}

		t.Run("offline", verifyPassesAuth)
		t.Run("modern-cli-operator", func(t *testing.T) {
			var opCalls int
			startMockControlServer(t, func(srv *control.Server) {
				srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
					opCalls++
					return map[string]any{"operator": true}, nil
				})
			})
			verifyPassesAuth(t)
			if opCalls != 3 {
				t.Fatalf("cli.operator calls = %d, want 3 (serve, _supervise, ptyd)", opCalls)
			}
		})
		t.Run("legacy-cli-context", func(t *testing.T) {
			startMockControlServer(t, func(srv *control.Server) {
				srv.Handle("cli.context", func(_ context.Context, _ control.Request) (any, error) {
					return map[string]any{"run": "", "terminal": "", "task": ""}, nil
				})
			})
			verifyPassesAuth(t)
		})
	})
}
