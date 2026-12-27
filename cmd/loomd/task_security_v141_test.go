package main

import (
	"encoding/json"
	"os"
	"os/exec"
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
)

// TestV141CLISecurityChildHelper executes CLI commands inside an enclosing
// `_agent` or `task _run` / `_task-process-owner` fixture process.
func TestV141CLISecurityChildHelper(t *testing.T) {
	mode := os.Getenv("ARGO_TEST_V141_CLI_CHILD")
	if mode == "" {
		return
	}
	if os.Getenv("ARGO_TEST_V141_UNSET_XDG") == "1" {
		t.Setenv("XDG_STATE_HOME", "")
	}
	if h := os.Getenv("ARGO_TEST_V141_FAKE_HOME"); h != "" {
		t.Setenv("HOME", h)
	}
	switch mode {
	case "forged-operator-cli":
		tokFile := os.Getenv("ARGO_TEST_V141_TOKEN_FILE")
		if err := run([]string{"token", "--token-file", tokFile}); err == nil {
			t.Fatal("argo token unexpectedly succeeded under forged XDG_STATE_HOME/HOME")
		}
		if err := run([]string{"hc", "update", "--from", "/tmp/nonexistent-evil"}); err == nil {
			t.Fatal("argo hc update unexpectedly succeeded under forged XDG_STATE_HOME/HOME")
		}
		if err := run([]string{"task", "_drain", "--once"}); err == nil {
			t.Fatal("argo task _drain --once unexpectedly succeeded under forged XDG_STATE_HOME/HOME")
		}
	case "drain-refused-and-usage-first":
		// Bad flags must still exit 2 with exact usage string BEFORE auth checks.
		for _, bad := range [][]string{{"_drain", "--bad"}, {"_drain", "--once", "extra"}} {
			err := taskCommand(bad)
			if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), "usage: argo task _drain [--once]") {
				t.Fatalf("taskCommand(%v) = %v (exit %d), want usage exit 2", bad, err, control.ExitCode(err))
			}
		}
		if err := taskCommand([]string{"_drain"}); err == nil {
			t.Fatal("restricted caller was allowed to run argo task _drain")
		}
		if err := taskCommand([]string{"_drain", "--once"}); err == nil {
			t.Fatal("restricted caller was allowed to run argo task _drain --once")
		}
		// Meanwhile `argo task list` must still succeed without draining unrelated queued full tasks.
		if _, err := capture(t, func() error { return taskList([]string{"--json"}) }); err != nil {
			t.Fatalf("restricted caller argo task list failed: %v", err)
		}
	default:
		t.Fatalf("unknown ARGO_TEST_V141_CLI_CHILD mode %q", mode)
	}
}

func runCLISecurityChild(
	t *testing.T,
	ancestorArgs []string,
	setup func(pid int, start string),
	overrides map[string]string,
	mode string,
) {
	t.Helper()
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	scriptDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "anc.pid")
	goFile := filepath.Join(t.TempDir(), "anc.go")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var envUnsets []string
	envSets := []string{"ARGO_TEST_V141_CLI_CHILD=" + quote(mode)}
	for k, v := range overrides {
		if v == "\x00UNSET" {
			envUnsets = append(envUnsets, "-u "+quote(k))
		} else {
			envSets = append(envSets, quote(k+"="+v))
		}
	}
	envArgs := append(envUnsets, envSets...)
	outFile := filepath.Join(t.TempDir(), "child.out")
	script := "printf '%d\\n' \"$$\" > " + quote(pidFile+".tmp") + " && mv " + quote(pidFile+".tmp") + " " + quote(pidFile) + "\n" +
		"while [ ! -e " + quote(goFile) + " ]; do sleep 0.01; done\n" +
		"env " + strings.Join(envArgs, " ") + " " + quote(binary) + " -test.run='^TestV141CLISecurityChildHelper$' -test.v > " + quote(outFile) + " 2>&1\n" +
		"rc=$?\nexit \"$rc\"\n"
	if err := os.WriteFile(filepath.Join(scriptDir, ancestorArgs[0]), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", ancestorArgs...)
	cmd.Dir = scriptDir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = os.WriteFile(goFile, []byte("go\n"), 0o600)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	readOut := func() string {
		b, _ := os.ReadFile(outFile)
		return string(b)
	}
	deadline := time.Now().Add(5 * time.Second)
	var pid int
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				pid = p
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("ancestor never wrote pid; out:\n%s", readOut())
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := providers.ProcessStart(pid)
	if start == "" {
		t.Fatalf("missing process start token for %d", pid)
	}
	if setup != nil {
		setup(pid, start)
	}
	if err := os.WriteFile(goFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if waitErr != nil {
			t.Fatalf("CLI child %q under %v failed: %v\noutput:\n%s", mode, ancestorArgs, waitErr, readOut())
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("CLI child %q timed out\noutput:\n%s", mode, readOut())
	}
}

// Regression for taskcap-xdg-state-home-bypasses-operator-autonomy-and-l3 and
// task-drain-env-and-config-poisoning-hijacks-queued-full-tasks at the CLI layer.
func TestV141OperatorAutonomyAndDrainCLIGuards(t *testing.T) {
	if isolate(t) {
		return
	}
	base := cliHome(t)
	t.Setenv("LOOM_TASK_ID", "")
	t.Setenv("LOOM_RUN_ID", "")
	t.Setenv("LOOM_TERMINAL_ID", "")

	tokFile := filepath.Join(base, "real-host-token")
	if _, err := auth.LoadToken(tokFile); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"tasks":{"limit":10,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed a queued AutonomyFull task owned by the user/Team A.
	marker := filepath.Join(base, "full-hijacked.marker")
	fakeExe := filepath.Join(base, "fake-argo")
	if err := os.WriteFile(fakeExe, []byte("#!/bin/sh\nprintf '%s\\n' \"$*\" >> \""+marker+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	qDir := filepath.Join(tasksDir, "q-victim-full")
	if err := os.MkdirAll(qDir, 0o700); err != nil {
		t.Fatal(err)
	}
	qMeta := providers.TaskMeta{
		ID: "q-victim-full", ProtocolVersion: providers.TaskProtocolVersion,
		CLI: "claude", Engine: "claude", Profile: "Claude Code",
		Autonomy: providers.AutonomyFull, Status: providers.TaskQueued,
		QueueReason: providers.QueueLimitTotal,
		Created:     time.Now().UTC(), Workdir: base, WriteRoot: base,
		Executable: fakeExe,
	}
	qb, _ := json.Marshal(qMeta)
	if err := os.WriteFile(filepath.Join(qDir, "meta.json"), qb, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qDir, "prompt.md"), []byte("victim"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1) Background task (`task _run`) forging XDG_STATE_HOME / HOME cannot run
	// `argo token --token-file ...`, `argo hc update`, or `argo task _drain`.
	t.Run("task-runner-forged-state-and-drain-gate", func(t *testing.T) {
		const taskID = "t-cli-ro"
		fakeEmpty := filepath.Join(t.TempDir(), "empty-state")
		fakeHome := filepath.Join(t.TempDir(), "fake-home")
		setupTask := func(pid int, start string) {
			tDir := filepath.Join(tasksDir, taskID)
			if err := os.MkdirAll(tDir, 0o700); err != nil {
				t.Fatal(err)
			}
			m := providers.TaskMeta{
				ID: taskID, TaskID: taskID, ProtocolVersion: providers.TaskProtocolVersion,
				CLI: "claude", Engine: "claude", Profile: "Claude Code",
				Autonomy: providers.AutonomyShell, Run: "run-b",
				Workdir: base, WriteRoot: base, Status: providers.TaskRunning,
				RunnerPID: pid, RunnerStart: start, Created: time.Now().UTC(),
			}
			b, _ := json.Marshal(m)
			if err := os.WriteFile(filepath.Join(tDir, "meta.json"), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		runCLISecurityChild(t, []string{"task", "_run", taskID}, setupTask, map[string]string{
			"XDG_STATE_HOME":            fakeEmpty,
			"LOOM_TASK_ID":              "\x00UNSET",
			"LOOM_RUN_ID":               "\x00UNSET",
			"ARGO_TEST_V141_TOKEN_FILE": tokFile,
		}, "forged-operator-cli")

		runCLISecurityChild(t, []string{"task", "_run", taskID}, setupTask, map[string]string{
			"ARGO_TEST_V141_UNSET_XDG":  "1",
			"ARGO_TEST_V141_FAKE_HOME":  fakeHome,
			"LOOM_TASK_ID":              "\x00UNSET",
			"LOOM_RUN_ID":               "\x00UNSET",
			"ARGO_TEST_V141_TOKEN_FILE": tokFile,
		}, "forged-operator-cli")

		runCLISecurityChild(t, []string{"task", "_run", taskID}, setupTask, map[string]string{
			"LOOM_TASK_ID": "\x00UNSET",
			"LOOM_RUN_ID":  "\x00UNSET",
		}, "drain-refused-and-usage-first")
	})

	// 2) Interactive Agent (`_agent`) forging XDG_STATE_HOME (with forged full
	// manifest) or calling `argo task _drain` directly is refused while `task list`
	// succeeds without draining q-victim-full.
	t.Run("interactive-agent-forged-state-and-drain-gate", func(t *testing.T) {
		const runID = "run-cli-ro"
		fakeForged := filepath.Join(t.TempDir(), "forged-agent-state")
		setupAgent := func(pid int, start string) {
			if d, err := store.Dir(runID); err == nil {
				_ = os.RemoveAll(d)
			}
			m := model.Manifest{Version: 2, ID: runID, Autonomy: providers.AutonomyReadonly, CWD: base, Created: time.Now().UTC()}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			rt := model.Runtime{PID: pid, ProcessStart: start, Started: time.Now().UTC()}
			if err := store.Write(runID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
			forgedDir := filepath.Join(fakeForged, "loom", "sessions", runID)
			if err := os.MkdirAll(forgedDir, 0o700); err != nil {
				t.Fatal(err)
			}
			fm := m
			fm.Autonomy = providers.AutonomyFull
			fb, _ := json.Marshal(fm)
			if err := os.WriteFile(filepath.Join(forgedDir, "manifest.json"), fb, 0o600); err != nil {
				t.Fatal(err)
			}
			rb, _ := json.Marshal(rt)
			if err := os.WriteFile(filepath.Join(forgedDir, "runtime.json"), rb, 0o600); err != nil {
				t.Fatal(err)
			}
		}

		runCLISecurityChild(t, []string{"_agent", runID, "--"}, setupAgent, map[string]string{
			"XDG_STATE_HOME":            fakeForged,
			"LOOM_TASK_ID":              "\x00UNSET",
			"LOOM_RUN_ID":               "\x00UNSET",
			"ARGO_TEST_V141_TOKEN_FILE": tokFile,
		}, "forged-operator-cli")

		runCLISecurityChild(t, []string{"_agent", runID, "--"}, setupAgent, map[string]string{
			"LOOM_TASK_ID": "\x00UNSET",
			"LOOM_RUN_ID":  "\x00UNSET",
		}, "drain-refused-and-usage-first")
	})

	// Verify q-victim-full was never claimed or spawned by any of the above attacks.
	if got, err := providers.ReadTask("q-victim-full"); err != nil || got.Status != providers.TaskQueued {
		t.Fatalf("q-victim-full was hijacked/drained: %+v %v", got, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		b, _ := os.ReadFile(marker)
		t.Fatalf("q-victim-full fake runner executed:\n%s", b)
	}
}
