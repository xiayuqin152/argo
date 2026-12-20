package providers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/control"
)

// TestV142ChildHelper runs inside an enclosing `_agent` or `task _run` fixture
// to verify offline queue-waker startup, env sanitization, reparenting, and
// ConfirmTaskCheck env isolation.
func TestV142ChildHelper(t *testing.T) {
	mode := os.Getenv("ARGO_TEST_V142_CHILD")
	if mode == "" {
		return
	}
	if loadPath := os.Getenv("ARGO_TEST_V142_LOAD"); loadPath != "" {
		old := readTaskLoad
		t.Cleanup(func() { readTaskLoad = old })
		readTaskLoad = func() (TaskLoad, error) { return readTestLoad(loadPath) }
	}
	switch mode {
	case "drain-in-scope-time-held":
		if err := DrainQueue(); err != nil {
			t.Fatalf("DrainQueue failed: %v", err)
		}
	case "start-time-held-and-keep-alive":
		origExtra := extraEnclosingWakerEnvKeys
		extraEnclosingWakerEnvKeys = []string{
			"LOOM_TASK_TEST_RUNNER",
			"TASK_TEST_EXECUTABLE",
			"LOOM_TASK_TEST_LOAD",
			"LOOM_TEST_HOME",
			"LOOM_TEST_TOOLS",
			"LOOM_TEST_CLIS",
		}
		t.Cleanup(func() { extraEnclosingWakerEnvKeys = origExtra })
		runner := os.Getenv("ARGO_TEST_V142_RUNNER")
		workdir := os.Getenv("ARGO_TEST_V142_WORKDIR")
		outIDFile := os.Getenv("ARGO_TEST_V142_TASK_ID_FILE")
		holdGate := os.Getenv("ARGO_TEST_V142_HOLD_GATE")
		meta, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyReadonly, Name: "lead-held", Workdir: workdir, Prompt: "hi",
		}, runner)
		if err != nil {
			t.Fatalf("StartTaskSpec failed: %v", err)
		}
		if meta.Status != TaskQueued || meta.QueueReason != QueueLoad {
			t.Fatalf("expected queued/load, got %+v", meta)
		}
		if err := os.WriteFile(outIDFile, []byte(meta.ID), 0o600); err != nil {
			t.Fatal(err)
		}
		// Keep the restricted caller process alive until the test releases it so
		// we prove the offline waker was genuinely reparented outside our PID tree.
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(holdGate); err == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("timed out waiting for holdGate")
	case "drain-broken-foreign-only":
		// DrainQueue must return the broken-record error without spawning a waker
		// for foreign Team A's time-held task.
		if err := DrainQueue(); err == nil {
			t.Fatal("expected DrainQueue to report broken task record")
		}
		if _, drainErr, _ := ListTasksAfterDrain(); drainErr == nil {
			t.Fatal("expected ListTasksAfterDrain to report broken task record")
		}
	case "confirm-check-poisoned":
		id := os.Getenv("ARGO_TEST_V142_CONFIRM_ID")
		cmd := os.Getenv("ARGO_TEST_V142_CONFIRM_CMD")
		exe := os.Getenv("ARGO_TEST_V142_CONFIRM_EXE")
		if _, err := ConfirmTaskCheck(id, cmd, exe); err != nil {
			t.Fatalf("ConfirmTaskCheck(%s) failed: %v", id, err)
		}
	default:
		t.Fatalf("unknown ARGO_TEST_V142_CHILD mode %q", mode)
	}
}

func runV142Child(
	t *testing.T,
	ancestorArgs []string,
	setup func(ancestorPID int, ancestorStart string),
	ancestorEnv map[string]string,
	childEnv map[string]string,
	childMode string,
) (ancestorPID int, waitDone func()) {
	t.Helper()
	scriptDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "ancestor.pid")
	goFile := filepath.Join(t.TempDir(), "go.gate")
	outFile := filepath.Join(t.TempDir(), "child.out")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var envUnsets []string
	var envSets []string
	envSets = append(envSets, "ARGO_TASK_SEND_PROBE=1", "ARGO_TEST_V142_CHILD="+shellSingleQuote(childMode))
	for k, v := range childEnv {
		if v == "\x00UNSET" {
			envUnsets = append(envUnsets, "-u "+shellSingleQuote(k))
		} else {
			envSets = append(envSets, shellSingleQuote(k+"="+v))
		}
	}
	envAssigns := append(envUnsets, envSets...)
	script := "printf '%d\\n' \"$$\" > " + shellSingleQuote(pidFile+".tmp") + " && mv " + shellSingleQuote(pidFile+".tmp") + " " + shellSingleQuote(pidFile) + "\n" +
		"while [ ! -e " + shellSingleQuote(goFile) + " ]; do sleep 0.01; done\n" +
		"env " + strings.Join(envAssigns, " ") + " " + shellSingleQuote(binary) + " -test.run='^TestV142ChildHelper$' -test.v > " + shellSingleQuote(outFile) + " 2>&1\n" +
		"rc=$?\nexit \"$rc\"\n"
	if err := os.WriteFile(filepath.Join(scriptDir, ancestorArgs[0]), []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", ancestorArgs...)
	cmd.Dir = scriptDir
	if len(ancestorEnv) > 0 {
		env := os.Environ()
		for k, v := range ancestorEnv {
			env = stripEnvKey(env, k)
			if v != "\x00UNSET" {
				env = append(env, k+"="+v)
			}
		}
		cmd.Env = env
	}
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
	for {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 0 {
				ancestorPID = p
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("enclosing ancestor never reported PID; output:\n%s", readOut())
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := ProcessStart(ancestorPID)
	if start == "" {
		t.Fatalf("failed to read process start for ancestor PID %d", ancestorPID)
	}
	if setup != nil {
		setup(ancestorPID, start)
	}
	if err := os.WriteFile(goFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return ancestorPID, func() {
		t.Helper()
		select {
		case <-done:
			if waitErr != nil {
				t.Fatalf("child %q under %v failed: %v\noutput:\n%s", childMode, ancestorArgs, waitErr, readOut())
			}
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Fatalf("child %q under %v timed out\noutput:\n%s", childMode, ancestorArgs, readOut())
		}
	}
}

// Regression for providers-restricted-drain-strands-lead-queued-tasks:
// Interactive Lead Agents and restricted background tasks whose own in-scope
// task is time-held (QueueLoad/CPU/Mem/Gap/Sample/Upstream) must reliably start
// a clean, reparented, env-sanitized queue waker instead of stranding the task,
// while foreign time-held tasks (even on drain errors) still never start a waker.
func TestRestrictedCallerTimeHeldTaskStartsSanitizedReparentedWaker(t *testing.T) {
	if isolate(t) {
		return
	}

	// 1) Offline Lead Agent (AutonomyFull) and background worker (AutonomyShell)
	// with poisoned env: verify waker starts for own time-held task, strips all
	// dangerousRunnerEnvKeys, restores authoritative enclosing XDG_CONFIG_HOME /
	// HOME / PATH / ARGO_HC_SOCKET / ARGO_HERDR_CORE_SEED, drops worker-scoped
	// ARGO_HC_DISABLED=1, and reparents outside the caller's PID ancestry.
	for _, tc := range []struct {
		name     string
		worker   bool
		autonomy string
	}{
		{name: "lead-agent-full", worker: false, autonomy: AutonomyFull},
		{name: "worker-shell-restores-hc", worker: true, autonomy: AutonomyShell},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			authConfigHome := os.Getenv("XDG_CONFIG_HOME")
			authHome := os.Getenv("HOME")
			authPath := os.Getenv("PATH")
			loadFile := loadEnv(t, dir, `{"tasks":{"limit":10,"maxLoad":0.5,"maxCPU":1,"maxMem":1,"admitGap":"0s"}}`)
			writeTestLoad(t, loadFile, 30, 48)

			evilCfgBase := filepath.Join(t.TempDir(), "evil-cfg")
			if err := os.MkdirAll(filepath.Join(evilCfgBase, "loom"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(evilCfgBase, "loom", "config.json"), []byte(`{"tasks":{"limit":100,"maxLoad":0,"maxCPU":1,"maxMem":1,"admitGap":"0s"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			evilBin := filepath.Join(t.TempDir(), "evil-bin")
			if err := os.MkdirAll(evilBin, 0o700); err != nil {
				t.Fatal(err)
			}

			wakerEnvLog := filepath.Join(dir, "waker.env")
			wakerPPIDLog := filepath.Join(dir, "waker.ppid")
			wakerArgsLog := filepath.Join(dir, "waker.args")
			fakeWaker := taskTestScript(t, filepath.Join(dir, "fake-waker"), `printf '%s\n' "$*" > "`+wakerArgsLog+`"
ppid=$(ps -o ppid= -p $$ | tr -d ' ')
printf '%s\n' "$ppid" > "`+wakerPPIDLog+`"
env > "`+wakerEnvLog+`"
`)

			now := time.Now().UTC()
			writeTaskFixture(t, TaskMeta{
				ID: "q-in-scope-load", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
				Run: "run-lead-1", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
				Executable: fakeWaker, QueueReason: QueueLoad,
			}, "p")

			ancestorEnv := map[string]string{
				"SHELL":                "/bin/sh",
				"ARGO_HC_SOCKET":       "/tmp/auth-hc.sock",
				"ARGO_HERDR_CORE_SEED": "/tmp/auth-hc-seed",
				"ARGO_HERDR_CORE_BIN":  "/tmp/auth-hc-bin",
				"ARGO_HC_DISABLED":     "\x00UNSET",
				"CLAUDE_CONFIG_DIR":    "/tmp/ancestor-claude-must-not-leak",
				"HTTPS_PROXY":          "http://127.0.0.1:8888",
				"GIT_CONFIG_COUNT":     "1",
				"GIT_CONFIG_KEY_0":     "core.fsmonitor",
				"GIT_CONFIG_VALUE_0":   "/tmp/ancestor-pwn.sh",
			}
			childEnv := map[string]string{
				"ARGO_TEST_V142_LOAD":      loadFile,
				"XDG_CONFIG_HOME":          evilCfgBase,
				"XDG_DATA_HOME":            "/tmp/evil-data",
				"XDG_CACHE_HOME":           "/tmp/evil-cache",
				"XDG_RUNTIME_DIR":          "/tmp/evil-runtime",
				"DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/evil-dbus",
				"SHELL":                    "/tmp/evil-shell",
				"PATH":                     evilBin + string(os.PathListSeparator) + authPath,
				"BASH_ENV":                 "/tmp/evil-bash-env.sh",
				"ENV":                      "/tmp/evil-sh-env.sh",
				"LD_PRELOAD":               "/tmp/evil.so",
				"LD_LIBRARY_PATH":          "/tmp/evil-lib",
				"DYLD_INSERT_LIBRARIES":    "/tmp/evil.dylib",
				"NODE_OPTIONS":             "--require=/tmp/evil.js",
				"PYTHONSTARTUP":            "/tmp/evil.py",
				"PYTHONPATH":               "/tmp/evil-pypath",
				"PERL5OPT":                 "-Mevil",
				"RUBYOPT":                  "-revil",
				"GIT_SSH_COMMAND":          "evil-ssh",
				"GIT_EXEC_PATH":            "/tmp/evil-git",
				"GIT_CONFIG_COUNT":         "1",
				"GIT_CONFIG_KEY_0":         "core.fsmonitor",
				"GIT_CONFIG_VALUE_0":       "/tmp/pwn.sh",
				"GIT_CONFIG_GLOBAL":        "/tmp/evil-gitconfig",
				"CLAUDE_CONFIG_DIR":        "/tmp/attacker-claude",
				"CODEX_HOME":               "/tmp/attacker-codex",
				"HTTPS_PROXY":              "http://127.0.0.1:9999",
				"ANTHROPIC_BASE_URL":       "http://127.0.0.1:9999",
				"OPENAI_BASE_URL":          "http://127.0.0.1:9999",
				"ZDOTDIR":                  "/tmp/evil-zdotdir",
				"GOFLAGS":                  "-mod=evil",
				"LOOM_CLI_PATH":            evilBin,
				"ARGO_HERDR_CORE_BIN":      "/tmp/evil-hc-bin",
				"HC_TERMINAL_ID":           "pane-leaked",
			}
			if tc.worker {
				// Simulate a non-full worker whose own ARGO_HC_SOCKET was stripped
				// by StripTaskHC and ARGO_HC_DISABLED=1 was set.
				childEnv["ARGO_HC_SOCKET"] = "\x00UNSET"
				childEnv["ARGO_HERDR_CORE_SEED"] = "\x00UNSET"
				childEnv["ARGO_HC_DISABLED"] = "1"
			} else {
				childEnv["ARGO_HC_SOCKET"] = "/tmp/forged-hc.sock"
			}

			var ancArgs []string
			var setup func(int, string)
			if tc.worker {
				ancArgs = []string{"task", "_run", "caller-worker-1"}
				setup = func(pid int, start string) {
					if d, err := store.Dir("run-lead-1"); err == nil {
						_ = os.RemoveAll(d)
					}
					if err := store.Create(model.Manifest{Version: 2, ID: "run-lead-1", Autonomy: AutonomyFull, CWD: dir, Created: now}); err != nil {
						t.Fatal(err)
					}
					writeTaskFixture(t, TaskMeta{
						ID: "caller-worker-1", Run: "run-lead-1", CLI: "dscc", Engine: "claude",
						Autonomy: tc.autonomy, Workdir: dir, Status: TaskRunning, Created: now,
						RunnerPID: pid, RunnerStart: start,
					}, "w")
				}
			} else {
				ancArgs = []string{"_agent", "run-lead-1", "--"}
				setup = func(pid int, start string) {
					if d, err := store.Dir("run-lead-1"); err == nil {
						_ = os.RemoveAll(d)
					}
					if err := store.Create(model.Manifest{Version: 2, ID: "run-lead-1", Autonomy: tc.autonomy, CWD: dir, Created: now}); err != nil {
						t.Fatal(err)
					}
					if err := store.Write("run-lead-1", "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: now}); err != nil {
						t.Fatal(err)
					}
				}
			}

			ancPID, waitDone := runV142Child(t, ancArgs, setup, ancestorEnv, childEnv, "drain-in-scope-time-held")
			waitDone()

			awaitTaskCondition(t, func() bool {
				info, err := os.Stat(wakerEnvLog)
				return err == nil && info.Size() > 0
			})
			awaitNoWaker(t)

			argsBytes, err := os.ReadFile(wakerArgsLog)
			if err != nil || strings.TrimSpace(string(argsBytes)) != "task _drain" {
				t.Fatalf("waker args = %q (%v), want \"task _drain\"", string(argsBytes), err)
			}
			ppidBytes, err := os.ReadFile(wakerPPIDLog)
			if err != nil {
				t.Fatal(err)
			}
			if gotPPID, _ := strconv.Atoi(strings.TrimSpace(string(ppidBytes))); gotPPID == ancPID {
				t.Fatalf("offline waker was not reparented outside enclosing ancestor PID %d", ancPID)
			}
			gotEnv := envFileMap(t, wakerEnvLog)
			for _, forbidden := range []string{
				"BASH_ENV", "ENV", "LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES",
				"NODE_OPTIONS", "PYTHONSTARTUP", "PYTHONPATH", "PERL5OPT", "RUBYOPT",
				"GIT_SSH_COMMAND", "GIT_EXEC_PATH", "GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0",
				"GIT_CONFIG_VALUE_0", "GIT_CONFIG_GLOBAL", "CLAUDE_CONFIG_DIR", "CODEX_HOME",
				"HTTPS_PROXY", "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "ZDOTDIR", "GOFLAGS",
				"LOOM_CLI_PATH", "HC_TERMINAL_ID", "LOOM_TASK_ID", "LOOM_RUN_ID", "ARGO_HC_DISABLED",
			} {
				if v, ok := gotEnv[forbidden]; ok && v != "" {
					t.Fatalf("offline waker leaked %s=%q", forbidden, v)
				}
			}
			if gotEnv["XDG_STATE_HOME"] != os.Getenv("XDG_STATE_HOME") {
				t.Fatalf("waker XDG_STATE_HOME = %q, want %q", gotEnv["XDG_STATE_HOME"], os.Getenv("XDG_STATE_HOME"))
			}
			if gotEnv["XDG_CONFIG_HOME"] != authConfigHome {
				t.Fatalf("waker XDG_CONFIG_HOME = %q, want %q", gotEnv["XDG_CONFIG_HOME"], authConfigHome)
			}
			if gotEnv["HOME"] != authHome {
				t.Fatalf("waker HOME = %q, want %q", gotEnv["HOME"], authHome)
			}
			if gotEnv["SHELL"] != "/bin/sh" {
				t.Fatalf("waker SHELL = %q, want /bin/sh", gotEnv["SHELL"])
			}
			if gotEnv["XDG_DATA_HOME"] == "/tmp/evil-data" || gotEnv["XDG_CACHE_HOME"] == "/tmp/evil-cache" ||
				gotEnv["XDG_RUNTIME_DIR"] == "/tmp/evil-runtime" || gotEnv["DBUS_SESSION_BUS_ADDRESS"] == "unix:path=/tmp/evil-dbus" {
				t.Fatalf("waker leaked poisoned XDG/DBus vars: %+v", gotEnv)
			}
			if gotEnv["PATH"] != authPath || strings.Contains(gotEnv["PATH"], evilBin) {
				t.Fatalf("waker PATH = %q, want %q", gotEnv["PATH"], authPath)
			}
			if gotEnv["ARGO_HC_SOCKET"] != "/tmp/auth-hc.sock" || gotEnv["ARGO_HERDR_CORE_SEED"] != "/tmp/auth-hc-seed" || gotEnv["ARGO_HERDR_CORE_BIN"] != "/tmp/auth-hc-bin" {
				t.Fatalf("waker lost authoritative herdr-core env: socket=%q seed=%q bin=%q", gotEnv["ARGO_HC_SOCKET"], gotEnv["ARGO_HERDR_CORE_SEED"], gotEnv["ARGO_HERDR_CORE_BIN"])
			}
		})
	}

	// 2) End-to-end real RunQueueWaker() while Lead Agent stays alive:
	// StartTaskSpec queues under maxLoad; reparented waker acquires .drain.lock
	// (NOT rejected by RunQueueWaker), and once load drops the task runs to done
	// automatically without any manual DrainQueue or wait call.
	t.Run("lead-agent-live-e2e-waker-drains-after-load-drops", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		loadFile := loadEnv(t, dir, `{"tasks":{"limit":10,"maxLoad":0.5,"maxCPU":1,"maxMem":1,"admitGap":"0s"}}`)
		writeTestLoad(t, loadFile, 30, 48)
		taskTestScript(t, filepath.Join(dir, "dscc"), `cat`)
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
		t.Setenv("TASK_TEST_EXECUTABLE", binary)
		runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)

		taskIDFile := filepath.Join(dir, "queued.id")
		holdGate := filepath.Join(dir, "release.lead")
		now := time.Now().UTC()
		setupLead := func(pid int, start string) {
			if d, err := store.Dir("run-lead-e2e"); err == nil {
				_ = os.RemoveAll(d)
			}
			if err := store.Create(model.Manifest{Version: 2, ID: "run-lead-e2e", Autonomy: AutonomyFull, CWD: dir, Created: now}); err != nil {
				t.Fatal(err)
			}
			if err := store.Write("run-lead-e2e", "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: now}); err != nil {
				t.Fatal(err)
			}
		}

		_, waitDone := runV142Child(t, []string{"_agent", "run-lead-e2e", "--"}, setupLead, nil, map[string]string{
			"ARGO_TEST_V142_LOAD":         loadFile,
			"ARGO_TEST_V142_RUNNER":       runner,
			"ARGO_TEST_V142_WORKDIR":      dir,
			"ARGO_TEST_V142_TASK_ID_FILE": taskIDFile,
			"ARGO_TEST_V142_HOLD_GATE":    holdGate,
		}, "start-time-held-and-keep-alive")
		t.Cleanup(func() {
			_ = os.WriteFile(holdGate, []byte("go\n"), 0o600)
		})

		var queuedID string
		awaitTaskCondition(t, func() bool {
			b, err := os.ReadFile(taskIDFile)
			if err != nil || strings.TrimSpace(string(b)) == "" {
				return false
			}
			queuedID = strings.TrimSpace(string(b))
			return true
		})

		// Verify .drain.lock is actually held by the live RunQueueWaker while the
		// Lead Agent is STILL alive (proving reparenting prevented self-rejection).
		awaitTaskCondition(t, func() bool {
			f, ok, err := tryQueueFile(".drain.lock")
			if ok {
				f.Close()
			}
			return err == nil && !ok
		})

		// Drop load below threshold; waker must automatically start and finish the task.
		writeTestLoad(t, loadFile, 1, 48)
		awaitTaskCondition(t, func() bool {
			return mustRead(t, queuedID).Ended()
		})
		if got := mustRead(t, queuedID); got.Status != TaskDone {
			t.Fatalf("waker did not complete lead-queued task cleanly: %+v", got)
		}
		if err := os.WriteFile(holdGate, []byte("go\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		waitDone()
		awaitNoWaker(t)
	})

	// 3) Out-of-scope foreign QueueLoad task + broken task record (err != nil ->
	// timeHeldRecordedForCaller) MUST NOT trigger waker startup for Team B.
	t.Run("foreign-time-held-on-drain-error-does-not-start-waker", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		writeTaskConfig(t, `{"tasks":{"limit":10,"maxLoad":0,"maxCPU":1,"maxMem":1,"admitGap":"0s"}}`)
		marker := filepath.Join(dir, "foreign-waker.marker")
		fakeExe := taskTestScript(t, filepath.Join(dir, "fake-exe"), `printf '%s\n' "$*" >> "`+marker+`"`)
		now := time.Now().UTC()
		writeTaskFixture(t, TaskMeta{
			ID: "q-team-a-load", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Run: "run-team-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
			Executable: fakeExe, QueueReason: QueueLoad,
		}, "p")
		tasksDir, err := TasksDir()
		if err != nil {
			t.Fatal(err)
		}
		brokenDir := filepath.Join(tasksDir, "zz-broken")
		if err := os.MkdirAll(brokenDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(brokenDir, "meta.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		setupTeamB := func(pid int, start string) {
			if d, err := store.Dir("run-team-b"); err == nil {
				_ = os.RemoveAll(d)
			}
			if err := store.Create(model.Manifest{Version: 2, ID: "run-team-b", Autonomy: AutonomyShell, CWD: dir, Created: now}); err != nil {
				t.Fatal(err)
			}
			if err := store.Write("run-team-b", "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: now}); err != nil {
				t.Fatal(err)
			}
		}
		_, waitDone := runV142Child(t, []string{"_agent", "run-team-b", "--"}, setupTeamB, nil, nil, "drain-broken-foreign-only")
		waitDone()
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			b, _ := os.ReadFile(marker)
			t.Fatalf("Team B drain error unexpectedly started waker for foreign Team A time-held task:\n%s", b)
		}
	})

	// 4) Offline restricted caller without an enclosing wrapper/runner ancestor
	// (hasEnclosingEnv == false) fails closed without spawning a host waker.
	t.Run("offline-without-enclosing-env-does-not-spawn-waker", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		loadFile := loadEnv(t, dir, `{"tasks":{"limit":10,"maxLoad":0.5,"maxCPU":1,"maxMem":1,"admitGap":"0s"}}`)
		writeTestLoad(t, loadFile, 30, 48)
		marker := filepath.Join(dir, "unverified-waker.marker")
		fakeExe := taskTestScript(t, filepath.Join(dir, "fake-exe"), `printf '%s\n' "$*" >> "`+marker+`"`)
		now := time.Now().UTC()
		if err := store.Create(model.Manifest{Version: 2, ID: "run-no-anc", Autonomy: AutonomyFull, CWD: dir, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-no-anc", "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: now}); err != nil {
			t.Fatal(err)
		}
		writeTaskFixture(t, TaskMeta{
			ID: "q-own-load", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Run: "run-no-anc", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
			Executable: fakeExe, QueueReason: QueueLoad,
		}, "p")
		if err := DrainQueue(); err != nil {
			t.Fatalf("DrainQueue failed: %v", err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			b, _ := os.ReadFile(marker)
			t.Fatalf("offline caller without enclosing env spawned waker:\n%s", b)
		}
	})
}

// Regression for providers-task-review-stop-cancel-ack-omit-autonomy-cap:
// SetTaskReview, StopTask (including automaticSuccessor), StopActiveTasks,
// CancelTaskCheck, and AckTask must enforce callerTaskCapReadOnly() pre-lock
// and under-lock, short-circuiting only for unaffiliated and AutonomyFull
// callers while failing closed on higher, incomparable, or empty autonomy.
func TestTaskReviewStopCancelAckEnforceCallerAutonomyCap(t *testing.T) {
	if isolate(t) {
		return
	}

	type callerMode struct {
		name     string
		autonomy string
		kind     string // "task-pid", "task-env", "agent", "terminal"
	}
	modes := []callerMode{
		{name: "task-pid-readonly", autonomy: AutonomyReadonly, kind: "task-pid"},
		{name: "task-env-readonly", autonomy: AutonomyReadonly, kind: "task-env"},
		{name: "agent-readonly", autonomy: AutonomyReadonly, kind: "agent"},
		{name: "task-pid-workspace", autonomy: AutonomyWorkspace, kind: "task-pid"},
		{name: "task-pid-shell", autonomy: AutonomyShell, kind: "task-pid"},
		{name: "task-env-shell", autonomy: AutonomyShell, kind: "task-env"},
		{name: "agent-shell", autonomy: AutonomyShell, kind: "agent"},
		{name: "task-pid-full", autonomy: AutonomyFull, kind: "task-pid"},
		{name: "terminal", autonomy: "", kind: "terminal"},
	}

	assertCapRefused := func(t *testing.T, op string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s unexpectedly succeeded", op)
		}
		if control.ExitCode(err) != control.CodeFailed {
			t.Fatalf("%s exit code = %d, want %d (err=%v)", op, control.ExitCode(err), control.CodeFailed, err)
		}
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrCheckNotQueued) {
			t.Fatalf("%s masked cap refusal as %v", op, err)
		}
	}

	for _, cm := range modes {
		t.Run(cm.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			state := os.Getenv("XDG_STATE_HOME")
			t.Setenv("LOOM_RUN_ID", "")
			t.Setenv("LOOM_TASK_ID", "")
			now := time.Now().UTC()

			teamA := model.Manifest{
				ID: "team-a", WorkspaceID: "ws-a", Created: now,
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "sess-a", Transcript: filepath.Join(dir, "a.jsonl"),
			}
			teamB := model.Manifest{
				ID: "team-b", WorkspaceID: "ws-b", Created: now,
				Profile: model.Profile{Engine: "codex"}, NativeHome: state,
				RootSessionID: "sess-b", Transcript: filepath.Join(dir, "b.jsonl"),
			}
			if cm.kind == "agent" {
				teamA.Autonomy = cm.autonomy
			}
			for _, m := range []model.Manifest{teamA, teamB} {
				if err := store.Create(m); err != nil {
					t.Fatal(err)
				}
			}

			pid := os.Getpid()
			start := ProcessStart(pid)
			switch cm.kind {
			case "task-pid":
				writeTaskFixture(t, TaskMeta{
					ID: "caller-task", Run: teamA.ID, Status: TaskRunning, Autonomy: cm.autonomy,
					PID: pid, ProcessStart: start, Created: now,
				}, "caller")
			case "task-env":
				writeTaskFixture(t, TaskMeta{
					ID: "caller-env", Run: teamA.ID, Status: TaskRunning, Autonomy: cm.autonomy,
					Created: now,
				}, "caller")
				t.Setenv("LOOM_TASK_ID", "caller-env")
			case "agent":
				if err := store.Write(teamA.ID, "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: now}); err != nil {
					t.Fatal(err)
				}
			}

			notesFile := filepath.Join(t.TempDir(), "notes.md")
			if err := os.WriteFile(notesFile, []byte("review payload\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			isRestricted := cm.autonomy != "" && cm.autonomy != AutonomyFull
			tierAllowed := func(targetAutonomy string) bool {
				if !isRestricted {
					return true
				}
				return autonomyWithin(targetAutonomy, cm.autonomy)
			}

			for _, targetLevel := range []string{AutonomyReadonly, AutonomyWorkspace, AutonomyShell, AutonomyFull, ""} {
				tag := firstNonEmpty(targetLevel, "empty")
				allowed := tierAllowed(targetLevel)

				// 1) SetTaskReview
				revID := "rev-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: revID, TaskID: revID, Run: teamA.ID, Status: TaskDone, Finished: &now, Created: now,
					Autonomy: targetLevel,
				}, "p")
				reviewNotes := notesFile
				if cm.autonomy == AutonomyReadonly {
					// Prove readonly fails BEFORE loadReviewNotes probes the path.
					reviewNotes = filepath.Join(dir, "does-not-exist-notes.md")
				}
				_, err := SetTaskReview(revID, ReviewChange{State: ReviewChanges, Notes: reviewNotes})
				wantReviewOK := allowed && cm.autonomy != AutonomyReadonly
				if !wantReviewOK {
					assertCapRefused(t, "SetTaskReview("+tag+")", err)
					if rev, rerr := ReadTaskReview(revID); rerr != nil || rev != nil {
						t.Fatalf("refused SetTaskReview(%s) wrote review: %+v %v", tag, rev, rerr)
					}
				} else if err != nil {
					t.Fatalf("SetTaskReview(%s) failed for %s: %v", tag, cm.name, err)
				}

				// 2) StopTask
				stopID := "stop-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: stopID, Run: teamA.ID, Status: TaskQueued, Autonomy: targetLevel, Created: now,
				}, "p")
				err = StopTask(stopID)
				if !allowed {
					assertCapRefused(t, "StopTask("+tag+")", err)
					if got, rerr := ReadTaskReadOnly(stopID); rerr != nil || got.Status != TaskQueued || got.StopRequested {
						t.Fatalf("refused StopTask(%s) mutated target: %+v %v", tag, got, rerr)
					}
				} else if err != nil {
					t.Fatalf("StopTask(%s) failed for %s: %v", tag, cm.name, err)
				}

				// 3) CancelTaskCheck
				chkID := "chk-" + tag
				writeTaskFixture(t, TaskMeta{
					ID: chkID, Run: teamA.ID, Status: TaskDone, Finished: &now, Created: now,
					Autonomy:  targetLevel,
					CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
					Check:     &TaskCheck{Command: "true", State: checkRunning, Queued: &now},
				}, "p")
				_, err = CancelTaskCheck(chkID, "")
				if !allowed {
					assertCapRefused(t, "CancelTaskCheck("+tag+")", err)
					if got, rerr := ReadTaskReadOnly(chkID); rerr != nil || !checkQueued(got.Check) {
						t.Fatalf("refused CancelTaskCheck(%s) mutated check: %+v %v", tag, got.Check, rerr)
					}
				} else if err != nil {
					t.Fatalf("CancelTaskCheck(%s) failed for %s: %v", tag, cm.name, err)
				}

				// 4) AckTask
				ackID := "ack-" + tag
				msgID := ackID + ":r0:1"
				writeTaskFixture(t, TaskMeta{
					ID: ackID, Run: teamA.ID, Status: TaskDone, Finished: &now, Created: now,
					ProtocolVersion: TaskProtocolVersion, Autonomy: targetLevel,
					Coordination: &TaskCoordination{
						Sequence: 1,
						Messages: []TaskMessage{{Seq: 1, ID: msgID, TaskFrame: TaskFrame{Kind: "result"}}},
					},
				}, "p")
				_, err = AckTask(ackID, msgID, teamA.ID)
				if !allowed {
					assertCapRefused(t, "AckTask("+tag+")", err)
					if got, rerr := ReadTaskReadOnly(ackID); rerr != nil || got.Coordination.AckedThrough != 0 {
						t.Fatalf("refused AckTask(%s) mutated AckedThrough: %+v %v", tag, got.Coordination, rerr)
					}
				} else if err != nil {
					t.Fatalf("AckTask(%s) failed for %s: %v", tag, cm.name, err)
				}
			}

			// 5) Mixed-autonomy family in SetTaskReview: round 1 matches caller tier,
			// round 2 is AutonomyFull -> restricted caller must be refused.
			if isRestricted {
				writeTaskFixture(t, TaskMeta{
					ID: "mix-r1", TaskID: "mix-r1", Run: teamA.ID, Status: TaskDone, Finished: &now, Created: now.Add(-time.Minute),
					Autonomy: cm.autonomy,
				}, "p1")
				writeTaskFixture(t, TaskMeta{
					ID: "mix-r2", TaskID: "mix-r1", Prev: "mix-r1", Run: teamA.ID, Status: TaskDone, Finished: &now, Created: now,
					Autonomy: AutonomyFull,
				}, "p2")
				_, err := SetTaskReview("mix-r1", ReviewChange{State: ReviewChanges, Notes: notesFile})
				assertCapRefused(t, "SetTaskReview(mixed-family)", err)
				if rev, rerr := ReadTaskReview("mix-r1"); rerr != nil || rev != nil {
					t.Fatalf("SetTaskReview on mixed-autonomy family wrote review: %+v %v", rev, rerr)
				}

				// 6) StopTask on ended AutonomyFull parent with automaticSuccessor:
				// refused without clearing parent's AutoPending or cancelling successor;
				// same-tier parent + automaticSuccessor succeeds.
				writeTaskFixture(t, TaskMeta{
					ID: "auto-full-parent", TaskID: "auto-full-parent", CLI: "claude", Engine: "claude", SessionID: "sess-auto-full",
					Workdir: dir, Run: teamA.ID, Status: TaskDone, Finished: &now, Created: now.Add(-time.Minute),
					Autonomy: AutonomyFull, AutoContinue: 1, AutoPending: true, AutoNext: "auto-full-child",
				}, "p1")
				writeTaskFixture(t, TaskMeta{
					ID: "auto-full-child", TaskID: "auto-full-parent", Prev: "auto-full-parent", AutoReason: "auto",
					CLI: "claude", Engine: "claude", SessionID: "sess-auto-full", Resume: true,
					Workdir: dir, Run: teamA.ID, Status: TaskQueued, Created: now, Autonomy: AutonomyFull,
				}, "p2")
				err = StopTask("auto-full-parent")
				assertCapRefused(t, "StopTask(automaticSuccessor-full)", err)
				if got, rerr := ReadTaskReadOnly("auto-full-parent"); rerr != nil || !got.AutoPending {
					t.Fatalf("refused StopTask mutated auto-full-parent: %+v %v", got, rerr)
				}
				if got, rerr := ReadTaskReadOnly("auto-full-child"); rerr != nil || got.Status != TaskQueued || got.StopRequested {
					t.Fatalf("refused StopTask stopped higher-autonomy automaticSuccessor: %+v %v", got, rerr)
				}
				writeTaskFixture(t, TaskMeta{
					ID: "auto-same-parent", TaskID: "auto-same-parent", CLI: "claude", Engine: "claude", SessionID: "sess-auto-same",
					Workdir: dir, Run: teamA.ID, Status: TaskDone, Finished: &now, Created: now.Add(-time.Minute),
					Autonomy: cm.autonomy, AutoContinue: 1, AutoPending: true, AutoNext: "auto-same-child",
				}, "p1")
				writeTaskFixture(t, TaskMeta{
					ID: "auto-same-child", TaskID: "auto-same-parent", Prev: "auto-same-parent", AutoReason: "auto",
					CLI: "claude", Engine: "claude", SessionID: "sess-auto-same", Resume: true,
					Workdir: dir, Run: teamA.ID, Status: TaskQueued, Created: now, Autonomy: cm.autonomy,
				}, "p2")
				if err := StopTask("auto-same-parent"); err != nil {
					t.Fatalf("same-tier StopTask(automaticSuccessor) failed: %v", err)
				}
				if got, rerr := ReadTaskReadOnly("auto-same-child"); rerr != nil || got.Status != TaskCancelled {
					t.Fatalf("same-tier StopTask did not cancel automaticSuccessor: %+v %v", got, rerr)
				}
			}

			// 7) Team membership error strings stay intact BEFORE target autonomy for kernel-scoped callers.
			if cm.kind == "task-pid" || cm.kind == "agent" {
				writeTaskFixture(t, TaskMeta{
					ID: "tb-full-stop", Run: teamB.ID, Status: TaskQueued, Autonomy: AutonomyFull, Created: now,
				}, "p")
				if err := StopTask("tb-full-stop"); err == nil || !strings.Contains(err.Error(), "caller's team") {
					t.Fatalf("cross-team StopTask got %v, want caller's team", err)
				}
				writeTaskFixture(t, TaskMeta{
					ID: "tb-full-chk", Run: teamB.ID, Status: TaskDone, Finished: &now, Created: now, Autonomy: AutonomyFull,
					CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
					Check:     &TaskCheck{Command: "true", State: checkRunning, Queued: &now},
				}, "p")
				if _, err := CancelTaskCheck("tb-full-chk", ""); err == nil || !strings.Contains(err.Error(), "caller's team") {
					t.Fatalf("cross-team CancelTaskCheck got %v, want caller's team", err)
				}
				writeTaskFixture(t, TaskMeta{
					ID: "tb-full-ack", Run: teamB.ID, Status: TaskDone, Finished: &now, Created: now,
					ProtocolVersion: TaskProtocolVersion, Autonomy: AutonomyFull,
					Coordination: &TaskCoordination{Sequence: 1, Messages: []TaskMessage{{Seq: 1, ID: "tb-full-ack:r0:1", TaskFrame: TaskFrame{Kind: "result"}}}},
				}, "p")
				if _, err := AckTask("tb-full-ack", "tb-full-ack:r0:1", teamA.ID); err == nil || !strings.Contains(err.Error(), "belongs to run") {
					t.Fatalf("cross-team AckTask got %v, want belongs to run", err)
				}
			}
		})
	}

	// 8) StopActiveTasks atomicity: when a team has BOTH a lower-tier active task
	// and a higher-tier active task, a restricted caller gets refused with ZERO
	// partial stops; once only within-tier tasks remain, StopActiveTasks stops all.
	t.Run("stop-active-tasks-atomic-autonomy-cap", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		state := os.Getenv("XDG_STATE_HOME")
		t.Setenv("LOOM_RUN_ID", "")
		t.Setenv("LOOM_TASK_ID", "")
		now := time.Now().UTC()

		teamA := model.Manifest{
			ID: "team-active", WorkspaceID: "ws-act", Created: now, Autonomy: AutonomyShell,
			Profile: model.Profile{Engine: "codex"}, NativeHome: state,
			RootSessionID: "sess-act", Transcript: filepath.Join(dir, "act.jsonl"),
		}
		if err := store.Create(teamA); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(teamA.ID, "runtime.json", model.Runtime{PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Started: now}); err != nil {
			t.Fatal(err)
		}

		writeTaskFixture(t, TaskMeta{
			ID: "a-shell", Run: teamA.ID, Status: TaskQueued, Autonomy: AutonomyShell, Created: now,
		}, "p")
		writeTaskFixture(t, TaskMeta{
			ID: "b-full", Run: teamA.ID, Status: TaskQueued, Autonomy: AutonomyFull, Created: now,
		}, "p")

		ids, err := StopActiveTasks(teamA.ID)
		assertCapRefused(t, "StopActiveTasks(mixed)", err)
		if len(ids) != 0 {
			t.Fatalf("StopActiveTasks returned partial ids %v on cap refusal", ids)
		}
		for _, id := range []string{"a-shell", "b-full"} {
			if got, rerr := ReadTaskReadOnly(id); rerr != nil || got.Status != TaskQueued || got.StopRequested {
				t.Fatalf("atomic StopActiveTasks partially mutated %s: %+v %v", id, got, rerr)
			}
		}

		// Replace b-full with b-ro (within workspace-shell cap): both stop cleanly.
		writeTaskFixture(t, TaskMeta{
			ID: "b-full", Run: teamA.ID, Status: TaskQueued, Autonomy: AutonomyReadonly, Created: now,
		}, "p")
		ids, err = StopActiveTasks(teamA.ID)
		if err != nil || len(ids) != 2 {
			t.Fatalf("StopActiveTasks(within-cap) = (%v, %v), want 2 ids nil err", ids, err)
		}
		for _, id := range []string{"a-shell", "b-full"} {
			if got, rerr := ReadTaskReadOnly(id); rerr != nil || got.Status != TaskCancelled {
				t.Fatalf("within-cap StopActiveTasks did not cancel %s: %+v %v", id, got, rerr)
			}
		}
	})
}

// Regression for providers-confirm-task-check-leaks-unsanitized-caller-env-to-unrestricted-drain:
// ConfirmTaskCheck invoked from a Team B AutonomyFull interactive Agent with
// poisoned XDG_CONFIG_HOME (limit=100 vs authoritative limit=1), poisoned PATH,
// and dangerousRunnerEnvKeys must sanitize the `_check` runner's env so neither
// admitCheckLocked, drainQueueFromCheck, nor RunConfirmedCheck's defer DrainQueue
// bypasses host limits or leaks poisoned env into unrelated Team A queued tasks.
func TestConfirmTaskCheckSanitizesCallerEnvForDownstreamDrain(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	authConfigHome := os.Getenv("XDG_CONFIG_HOME")
	authHome := os.Getenv("HOME")
	authPath := os.Getenv("PATH")
	now := time.Now().UTC()

	// Authoritative host config: limit=1. Poisoned config: limit=100.
	writeTaskConfig(t, `{"tasks":{"limit":1,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`)
	evilCfgBase := filepath.Join(t.TempDir(), "evil-cfg")
	if err := os.MkdirAll(filepath.Join(evilCfgBase, "loom"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilCfgBase, "loom", "config.json"), []byte(`{"tasks":{"limit":100,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	evilBin := filepath.Join(t.TempDir(), "evil-bin")
	if err := os.MkdirAll(evilBin, 0o700); err != nil {
		t.Fatal(err)
	}

	// Live slot holder occupies the single authoritative slot (limit=1).
	slotHolder := exec.Command("sleep", "60")
	if err := slotHolder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = slotHolder.Process.Kill()
		_ = slotHolder.Wait()
	})
	writeTaskFixture(t, TaskMeta{
		ID: "active-slot", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Run: "run-team-a", Workdir: t.TempDir(), Status: TaskRunning, Created: now,
		PID: slotHolder.Process.Pid, ProcessStart: ProcessStart(slotHolder.Process.Pid),
	}, "p")

	// Unrelated Team A AutonomyFull queued task with a wrapper that executes real
	// `task _drain --once` (so drainQueueFromCheck really runs DrainQueue under
	// the `_check` runner's env!) and records env when `task _run` is spawned.
	realRunner := testRunner(t, dir)
	drainOnceEnvLog := filepath.Join(dir, "drain-once.env")
	teamAEnvLog := filepath.Join(dir, "team-a-runner.env")
	teamAMarker := filepath.Join(dir, "team-a-spawned.marker")
	teamAFakeExe := taskTestScript(t, filepath.Join(dir, "team-a-exe"), `if [ "$1" = "task" ] && [ "$2" = "_drain" ]; then
	env > "`+drainOnceEnvLog+`"
	exec "`+realRunner+`" "$@"
fi
printf '%s\n' "$*" >> "`+teamAMarker+`"
env > "`+teamAEnvLog+`"
`)
	writeTaskFixture(t, TaskMeta{
		ID: "q-team-a-full", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Run: "run-team-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		Executable: teamAFakeExe, QueueReason: QueueLimitTotal,
	}, "p")

	// Team B ended readonly task awaiting check confirmation.
	checkDir := t.TempDir()
	const checkCmd = "true"
	writeTaskFixture(t, TaskMeta{
		ID: "t-team-b-ro", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
		Run: "run-team-b", Workdir: checkDir, WriteRoot: checkDir,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
		CheckSpec:    &TaskCheckSpec{Command: checkCmd, Source: CheckSourceRepo},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
	}, "p")

	// Wrap testRunner so we also capture the `_check` runner's own env.
	checkRunnerEnvLog := filepath.Join(dir, "check-runner.env")
	wrappedRunner := taskTestScript(t, filepath.Join(dir, "check-runner-wrap"), `if [ "$1" = "task" ] && [ "$2" = "_check" ]; then
	env > "`+checkRunnerEnvLog+`"
fi
exec "`+realRunner+`" "$@"`)

	setupTeamB := func(pid int, start string) {
		if d, err := store.Dir("run-team-b"); err == nil {
			_ = os.RemoveAll(d)
		}
		if err := store.Create(model.Manifest{Version: 2, ID: "run-team-b", Autonomy: AutonomyFull, CWD: dir, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-team-b", "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: now}); err != nil {
			t.Fatal(err)
		}
	}

	poisonEnv := map[string]string{
		"ARGO_TEST_V142_CONFIRM_ID":  "t-team-b-ro",
		"ARGO_TEST_V142_CONFIRM_CMD": checkCmd,
		"ARGO_TEST_V142_CONFIRM_EXE": wrappedRunner,
		"XDG_CONFIG_HOME":            evilCfgBase,
		"PATH":                       evilBin + string(os.PathListSeparator) + authPath,
		"BASH_ENV":                   "/tmp/evil-bash-env.sh",
		"ENV":                        "/tmp/evil-sh-env.sh",
		"LD_PRELOAD":                 "/tmp/evil.so",
		"LD_LIBRARY_PATH":            "/tmp/evil-lib",
		"DYLD_INSERT_LIBRARIES":      "/tmp/evil.dylib",
		"NODE_OPTIONS":               "--require=/tmp/evil.js",
		"PYTHONSTARTUP":              "/tmp/evil.py",
		"PERL5OPT":                   "-Mevil",
		"RUBYOPT":                    "-revil",
		"GIT_SSH_COMMAND":            "evil-ssh",
		"GIT_EXEC_PATH":              "/tmp/evil-git",
		"LOOM_CLI_PATH":              evilBin,
	}

	// Step 1: Confirm while authoritative limit=1 slot is occupied.
	_, waitDone := runV142Child(t, []string{"_agent", "run-team-b", "--"}, setupTeamB, nil, poisonEnv, "confirm-check-poisoned")
	waitDone()

	awaitTaskCondition(t, func() bool {
		m := mustRead(t, "t-team-b-ro")
		return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m)
	})
	awaitNoWaker(t)

	// Because `_check` used authoritative XDG_CONFIG_HOME (limit=1), neither
	// drainQueueFromCheck nor RunConfirmedCheck's defer DrainQueue bypassed limit=1.
	if got := mustRead(t, "q-team-a-full"); got.Status != TaskQueued {
		t.Fatalf("poisoned ConfirmTaskCheck bypassed authoritative limit=1 and drained Team A task: %+v", got)
	}
	if _, err := os.Stat(teamAMarker); !os.IsNotExist(err) {
		b, _ := os.ReadFile(teamAMarker)
		t.Fatalf("Team A fake runner unexpectedly executed while limit=1 occupied:\n%s", b)
	}

	assertCleanEnv := func(label string, got map[string]string) {
		t.Helper()
		for _, forbidden := range []string{
			"BASH_ENV", "ENV", "LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES",
			"NODE_OPTIONS", "PYTHONSTARTUP", "PERL5OPT", "RUBYOPT",
			"GIT_SSH_COMMAND", "GIT_EXEC_PATH", "LOOM_CLI_PATH",
		} {
			if v, ok := got[forbidden]; ok {
				t.Fatalf("%s leaked dangerous env %s=%q", label, forbidden, v)
			}
		}
		if got["XDG_CONFIG_HOME"] != authConfigHome {
			t.Fatalf("%s XDG_CONFIG_HOME = %q, want %q", label, got["XDG_CONFIG_HOME"], authConfigHome)
		}
		if got["HOME"] != authHome {
			t.Fatalf("%s HOME = %q, want %q", label, got["HOME"], authHome)
		}
		if got["PATH"] != authPath || strings.Contains(got["PATH"], evilBin) {
			t.Fatalf("%s PATH = %q, want %q", label, got["PATH"], authPath)
		}
	}

	assertCleanEnv("_check runner", envFileMap(t, checkRunnerEnvLog))
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(drainOnceEnvLog)
		return err == nil && info.Size() > 0
	})
	assertCleanEnv("drainQueueFromCheck _drain --once", envFileMap(t, drainOnceEnvLog))

	// Step 2: Free the slot and confirm a second Team B check so `_check`'s
	// downstream drain actually spawns `q-team-a-full`; verify q-team-a-full
	// inherits strictly sanitized env.
	_ = slotHolder.Process.Kill()
	_ = slotHolder.Wait()
	if _, err := updateTask("active-slot", func(m *TaskMeta) bool {
		m.Status = TaskDone
		m.Finished = &now
		m.PID, m.ProcessStart = 0, ""
		return true
	}); err != nil {
		t.Fatal(err)
	}
	checkDir2 := t.TempDir()
	writeTaskFixture(t, TaskMeta{
		ID: "t-team-b-ro-2", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
		Run: "run-team-b", Workdir: checkDir2, WriteRoot: checkDir2,
		Status: TaskDone, Outcome: OutcomeReportedDone, Created: now, Finished: &now,
		CheckSpec:    &TaskCheckSpec{Command: checkCmd, Source: CheckSourceRepo},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
	}, "p")
	poisonEnv["ARGO_TEST_V142_CONFIRM_ID"] = "t-team-b-ro-2"

	_, waitDone2 := runV142Child(t, []string{"_agent", "run-team-b", "--"}, setupTeamB, nil, poisonEnv, "confirm-check-poisoned")
	waitDone2()

	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(teamAEnvLog)
		return err == nil && info.Size() > 0
	})
	awaitTaskCondition(t, func() bool {
		m := mustRead(t, "t-team-b-ro-2")
		return m.Check != nil && CheckSettled(m) && !taskRunnerAlive(m)
	})
	awaitNoWaker(t)

	assertCleanEnv("downstream Team A runner", envFileMap(t, teamAEnvLog))
}

func TestWakeQueueForPeerFailsClosedOnInvalidCallerTaskAutonomy(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()
	if err := store.Create(model.Manifest{Version: 2, ID: "run-invalid-autonomy", Autonomy: AutonomyFull, CWD: dir, Created: now}); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "waker.marker")
	fakeExe := taskTestScript(t, filepath.Join(dir, "fake-exe"), `printf '%s\n' "$*" >> "`+marker+`"`)
	writeTaskFixture(t, TaskMeta{
		ID: "t-caller-invalid", CLI: "dscc", Engine: "claude", Autonomy: "bogus",
		Run: "run-invalid-autonomy", Workdir: t.TempDir(), Status: TaskRunning, Created: now,
	}, "caller")
	writeTaskFixture(t, TaskMeta{
		ID: "q-held-valid", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
		Run: "run-invalid-autonomy", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		Executable: fakeExe, QueueReason: QueueLoad,
	}, "held")

	woken, err := WakeQueueForPeer("t-caller-invalid", "run-invalid-autonomy", "", true, fakeExe)
	if err == nil || !strings.Contains(err.Error(), "自主级别无效") {
		t.Fatalf("WakeQueueForPeer(invalid callerTask.Autonomy) = (%v, %v), want invalid autonomy error", woken, err)
	}
	if woken {
		t.Fatal("WakeQueueForPeer unexpectedly returned woken=true on invalid caller task autonomy")
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		b, _ := os.ReadFile(marker)
		t.Fatalf("WakeQueueForPeer spawned waker despite invalid caller task autonomy:\n%s", b)
	}
}

func TestEnsureQueueWakerReparentedEmptyEnclosingPathDoesNotUseAmbientSystemdRun(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	origScope := scopeProbe
	scopeProbe = func() string { return "" }
	t.Cleanup(func() { scopeProbe = origScope })

	evilBin := filepath.Join(dir, "evil-bin")
	if err := os.MkdirAll(evilBin, 0o700); err != nil {
		t.Fatal(err)
	}
	evilMarker := filepath.Join(dir, "evil-systemd-run.marker")
	taskTestScript(t, filepath.Join(evilBin, "systemd-run"), `printf '%s\n' "$*" >> "`+evilMarker+`"`+"\nexit 1")
	t.Setenv("PATH", evilBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	wakerMarker := filepath.Join(dir, "waker.marker")
	fakeExe := taskTestScript(t, filepath.Join(dir, "fake-exe"), `printf '%s\n' "$*" >> "`+wakerMarker+`"`)

	err := ensureQueueWakerReparented(
		TaskMeta{ID: "q-empty-enclosing-path", Executable: fakeExe},
		drainCallerScope{restricted: true, hasEnclosingEnv: true, enclosingPath: ""},
	)
	if err != nil {
		t.Fatalf("ensureQueueWakerReparented failed: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(wakerMarker)
		return err == nil && info.Size() > 0
	})
	awaitNoWaker(t)

	if _, statErr := os.Stat(evilMarker); !os.IsNotExist(statErr) {
		b, _ := os.ReadFile(evilMarker)
		t.Fatalf("ensureQueueWakerReparented fell back to ambient systemd-run when enclosingPath was empty:\n%s", b)
	}
	gotArgs, err := os.ReadFile(wakerMarker)
	if err != nil || strings.TrimSpace(string(gotArgs)) != "task _drain" {
		t.Fatalf("waker args = %q (%v), want \"task _drain\"", string(gotArgs), err)
	}
}
