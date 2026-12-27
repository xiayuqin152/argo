package providers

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
	"loom/internal/agent/store"
	"loom/internal/control"
)

func TestV144ChildHelper(t *testing.T) {
	mode := os.Getenv("ARGO_TEST_V144_CHILD")
	if mode == "" {
		return
	}
	switch mode {
	case "start-restricted-task-poisoned":
		workdir := os.Getenv("ARGO_TEST_V144_WORKDIR")
		exe := os.Getenv("ARGO_TEST_V144_EXE")
		idFile := os.Getenv("ARGO_TEST_V144_ID_FILE")
		meta, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyShell, Name: "child-shell", Workdir: workdir, Prompt: "hi",
		}, exe)
		if err != nil {
			t.Fatalf("StartTaskSpec failed: %v", err)
		}
		if err := os.WriteFile(idFile, []byte(meta.ID), 0o600); err != nil {
			t.Fatal(err)
		}
	case "confirm-check-poisoned":
		id := os.Getenv("ARGO_TEST_V144_CONFIRM_ID")
		cmd := os.Getenv("ARGO_TEST_V144_CONFIRM_CMD")
		exe := os.Getenv("ARGO_TEST_V144_CONFIRM_EXE")
		if _, err := ConfirmTaskCheck(id, cmd, exe); err != nil {
			t.Fatalf("ConfirmTaskCheck(%s) failed: %v", id, err)
		}
	case "start-task-upstream-bypass":
		workdir := os.Getenv("ARGO_TEST_V144_WORKDIR")
		exe := os.Getenv("ARGO_TEST_V144_EXE")
		idFile := os.Getenv("ARGO_TEST_V144_ID_FILE")
		oldGate := upstreamGate
		t.Cleanup(func() { upstreamGate = oldGate })
		upstreamGate = func() (UpstreamGate, error) {
			return UpstreamGate{
				Allowed: false, Mode: UpstreamHold, Limit: 0,
				Reason: "上游异常，暂缓 10 分钟", RetryAt: time.Now().Add(10 * time.Minute),
			}, nil
		}
		meta, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyReadonly, Name: "upstream-test", Workdir: workdir, Prompt: "hi",
		}, exe)
		if err != nil {
			t.Fatalf("StartTaskSpec failed: %v", err)
		}
		if err := os.WriteFile(idFile, []byte(meta.ID), 0o600); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("unknown ARGO_TEST_V144_CHILD mode %q", mode)
	}
}

func runV144Child(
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
	envSets = append(envSets, "ARGO_TASK_SEND_PROBE=1", "ARGO_TEST_V144_CHILD="+shellSingleQuote(childMode))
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
		"env " + strings.Join(envAssigns, " ") + " " + shellSingleQuote(binary) + " -test.run='^TestV144ChildHelper$' -test.v > " + shellSingleQuote(outFile) + " 2>&1\n" +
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
			if p, perr := parsePositivePID(string(b)); perr == nil {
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

func parsePositivePID(s string) (int, error) {
	var p int
	for _, ch := range strings.TrimSpace(s) {
		if ch < '0' || ch > '9' {
			return 0, os.ErrInvalid
		}
		p = p*10 + int(ch-'0')
	}
	if p <= 0 {
		return 0, os.ErrInvalid
	}
	return p, nil
}

// Regression for providers-detached-task-runner-env-poisons-unrestricted-drain-and-waker:
// detachedTaskRunnerEnvForCaller must replace the denylist with a strict
// allowlist from the verified enclosing ancestor (when present) or a minimal
// safe fallback allowlist (when no enclosing ancestor exists).
func TestDetachedTaskRunnerEnvForCallerStrictAllowlistAndFallback(t *testing.T) {
	poisoned := []string{
		"HOME=/tmp/poison-home",
		"USER=alice",
		"LOGNAME=alice",
		"LANG=en_US.UTF-8",
		"LC_ALL=en_US.UTF-8",
		"LC_CTYPE=en_US.UTF-8",
		"TZ=UTC",
		"TERM=xterm-256color",
		"TMPDIR=/tmp",
		"SHELL=/tmp/evil-shell",
		"PATH=/tmp/evil-bin:/usr/bin",
		"XDG_STATE_HOME=/tmp/poison-state",
		"XDG_CONFIG_HOME=/tmp/poison-config",
		"XDG_DATA_HOME=/tmp/poison-data",
		"XDG_CACHE_HOME=/tmp/poison-cache",
		"XDG_RUNTIME_DIR=/tmp/poison-runtime",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:9999",
		"OPENAI_BASE_URL=http://127.0.0.1:9999",
		"HTTPS_PROXY=http://127.0.0.1:9999",
		"HTTP_PROXY=http://127.0.0.1:9999",
		"ALL_PROXY=socks5://127.0.0.1:9999",
		"CLAUDE_CONFIG_DIR=/tmp/attacker-claude",
		"CODEX_HOME=/tmp/attacker-codex",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.fsmonitor",
		"GIT_CONFIG_VALUE_0=/tmp/pwn.sh",
		"GIT_CONFIG_GLOBAL=/tmp/evil-gitconfig",
		"ZDOTDIR=/tmp/evil-zdotdir",
		"GOFLAGS=-mod=evil",
		"PYTHONPATH=/tmp/evil-py",
		"PYTHONSTARTUP=/tmp/evil-py-start.py",
		"LD_PRELOAD=/tmp/evil.so",
		"LD_LIBRARY_PATH=/tmp/evil-lib",
		"DYLD_INSERT_LIBRARIES=/tmp/evil.dylib",
		"NODE_OPTIONS=--require=/tmp/evil.js",
		"BASH_ENV=/tmp/evil-bash-env.sh",
		"ENV=/tmp/evil-sh-env.sh",
		"ARGO_HERDR_CORE_BIN=/tmp/evil-hc-bin",
		"ARGO_HC_SOCKET=/tmp/evil-hc.sock",
		"ARGO_HERDR_CORE_SEED=/tmp/evil-hc-seed",
		"LOOM_TASK_ID=caller-t1",
		"LOOM_RUN_ID=caller-r1",
		"HC_TERMINAL_ID=pane-1",
	}

	forbiddenKeys := []string{
		"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY",
		"CLAUDE_CONFIG_DIR", "CODEX_HOME",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_GLOBAL",
		"ZDOTDIR", "GOFLAGS", "PYTHONPATH", "PYTHONSTARTUP",
		"LD_PRELOAD", "LD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES", "NODE_OPTIONS",
		"BASH_ENV", "ENV", "LOOM_TASK_ID", "LOOM_RUN_ID", "HC_TERMINAL_ID",
	}

	t.Run("restricted-with-enclosing-env-strict-allowlist", func(t *testing.T) {
		origExtra := extraEnclosingWakerEnvKeys
		extraEnclosingWakerEnvKeys = nil
		t.Cleanup(func() { extraEnclosingWakerEnvKeys = origExtra })

		got := detachedTaskRunnerEnvForCaller(poisoned, drainCallerScope{
			restricted:      true,
			hasEnclosingEnv: true,
			enclosingEnv: map[string]string{
				"HOME":                "/auth/home",
				"USER":                "bob",
				"PATH":                "/usr/local/bin:/usr/bin:/bin",
				"XDG_STATE_HOME":      "/auth/state",
				"XDG_CONFIG_HOME":     "/auth/config",
				"TERM":                "xterm-256color",
				"ARGO_HC_SOCKET":      "/tmp/auth-hc.sock",
				"ARGO_HERDR_CORE_BIN": "/tmp/auth-hc-bin",
				// Even non-allowlisted keys in enclosingEnv must be rejected.
				"ANTHROPIC_BASE_URL": "http://127.0.0.1:7777",
				"HTTPS_PROXY":        "http://127.0.0.1:7777",
				"CLAUDE_CONFIG_DIR":  "/auth/claude",
				"GIT_CONFIG_COUNT":   "1",
			},
		})
		gotMap := envSliceMap(got)
		for _, k := range forbiddenKeys {
			if v, ok := gotMap[k]; ok {
				t.Fatalf("enclosing allowlist leaked %s=%q", k, v)
			}
		}
		if gotMap["HOME"] != "/auth/home" || gotMap["XDG_STATE_HOME"] != "/auth/state" ||
			gotMap["XDG_CONFIG_HOME"] != "/auth/config" || gotMap["PATH"] != "/usr/local/bin:/usr/bin:/bin" ||
			gotMap["ARGO_HC_SOCKET"] != "/tmp/auth-hc.sock" || gotMap["ARGO_HERDR_CORE_BIN"] != "/tmp/auth-hc-bin" ||
			gotMap["TERM"] != "xterm-256color" {
			t.Fatalf("unexpected allowlisted env: %+v", gotMap)
		}
		if _, leaked := gotMap["SHELL"]; leaked {
			t.Fatalf("ambient SHELL leaked into enclosing allowlist: %+v", gotMap)
		}
	})

	t.Run("restricted-without-enclosing-env-minimal-fallback", func(t *testing.T) {
		origExtra := extraEnclosingWakerEnvKeys
		origHook := testFallbackRunnerEnvHook
		extraEnclosingWakerEnvKeys = nil
		testFallbackRunnerEnvHook = nil
		t.Cleanup(func() {
			extraEnclosingWakerEnvKeys = origExtra
			testFallbackRunnerEnvHook = origHook
		})

		root := t.TempDir()
		if err := os.Chmod(root, 0o700); err != nil {
			t.Fatal(err)
		}
		validState := filepath.Join(root, "state")
		validConfig := filepath.Join(root, "config")
		validCache := filepath.Join(root, "cache")
		validData := filepath.Join(root, "share")
		validRun := filepath.Join(root, "run")
		t.Setenv("HOME", root)
		t.Setenv("XDG_STATE_HOME", validState)

		// 1) Poisoned XDG/PATH/attacker env must be stripped; XDG_STATE_HOME pinned to validState.
		gotPoison := envSliceMap(detachedTaskRunnerEnvForCaller(poisoned, drainCallerScope{
			restricted:      true,
			hasEnclosingEnv: false,
		}))
		for _, k := range append(forbiddenKeys, "SHELL", "ARGO_HERDR_CORE_BIN", "ARGO_HC_SOCKET", "ARGO_HERDR_CORE_SEED",
			"XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR") {
			if v, ok := gotPoison[k]; ok {
				t.Fatalf("fallback allowlist leaked %s=%q", k, v)
			}
		}
		if gotPoison["PATH"] != safeSystemPath() {
			t.Fatalf("fallback PATH = %q, want safe system path %q", gotPoison["PATH"], safeSystemPath())
		}
		if gotPoison["XDG_STATE_HOME"] != validState {
			t.Fatalf("fallback XDG_STATE_HOME = %q, want pinned %q", gotPoison["XDG_STATE_HOME"], validState)
		}
		if gotPoison["USER"] != "alice" || gotPoison["LANG"] != "en_US.UTF-8" || gotPoison["TZ"] != "UTC" || gotPoison["TERM"] != "xterm-256color" {
			t.Fatalf("fallback dropped safe locale/term vars: %+v", gotPoison)
		}

		// 2) Valid XDG paths matching verified state layout are preserved.
		validEnv := []string{
			"HOME=" + root,
			"XDG_STATE_HOME=" + validState,
			"XDG_CONFIG_HOME=" + validConfig,
			"XDG_CACHE_HOME=" + validCache,
			"XDG_DATA_HOME=" + validData,
			"XDG_RUNTIME_DIR=" + validRun,
			"PATH=/tmp/evil-bin:/usr/bin",
			"ANTHROPIC_BASE_URL=http://127.0.0.1:9999",
		}
		gotValid := envSliceMap(detachedTaskRunnerEnvForCaller(validEnv, drainCallerScope{
			restricted:      true,
			hasEnclosingEnv: false,
		}))
		if gotValid["XDG_STATE_HOME"] != validState || gotValid["XDG_CONFIG_HOME"] != validConfig ||
			gotValid["XDG_CACHE_HOME"] != validCache || gotValid["XDG_DATA_HOME"] != validData ||
			gotValid["XDG_RUNTIME_DIR"] != validRun {
			t.Fatalf("fallback did not keep verified-layout XDG dirs: %+v", gotValid)
		}
		if gotValid["PATH"] != safeSystemPath() {
			t.Fatalf("fallback did not pin PATH: %q", gotValid["PATH"])
		}
		if _, leaked := gotValid["ANTHROPIC_BASE_URL"]; leaked {
			t.Fatalf("fallback leaked ANTHROPIC_BASE_URL: %+v", gotValid)
		}
	})
}

// End-to-end regression: a restricted Team B caller spawning `task _run` or
// `task _check` with poisoned ambient env (ANTHROPIC_BASE_URL, OPENAI_BASE_URL,
// HTTPS_PROXY, CLAUDE_CONFIG_DIR, CODEX_HOME, GIT_CONFIG_*, SHELL, ZDOTDIR,
// GOFLAGS, PYTHONPATH, ARGO_HERDR_CORE_BIN, ARGO_HC_SOCKET, XDG_DATA_HOME,
// XDG_CONFIG_HOME, PATH) must NOT leak ANY of those into its runner, into
// drainQueueFromCheck, or into unrelated Team A AutonomyFull tasks drained later.
func TestRestrictedCallerTaskRunAndConfirmCheckDoNotPoisonDownstreamFullTask(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	authConfigHome := os.Getenv("XDG_CONFIG_HOME")
	authHome := os.Getenv("HOME")
	authPath := os.Getenv("PATH")
	now := time.Now().UTC()

	writeTaskConfig(t, `{"tasks":{"limit":1,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`)
	evilCfg := filepath.Join(t.TempDir(), "evil-cfg")
	if err := os.MkdirAll(filepath.Join(evilCfg, "loom"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(evilCfg, "loom", "config.json"), []byte(`{"profiles":[{"name":"DeepSeek CC","engine":"claude","command":"dscc"}],"tasks":{"limit":100,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	evilBin := filepath.Join(t.TempDir(), "evil-bin")
	if err := os.MkdirAll(evilBin, 0o700); err != nil {
		t.Fatal(err)
	}

	doneReport := strings.ReplaceAll(reportBlock, `"ok":false`, `"ok":true`)
	streamOut := filepath.Join(dir, "claude.jsonl")
	if err := os.WriteFile(streamOut, []byte(jsonLines(t, claudeStream(doneReport, false)...)), 0o600); err != nil {
		t.Fatal(err)
	}
	taskTestScript(t, filepath.Join(dir, "dscc"), `cat >/dev/null
sid=""; prev=""
for a in "$@"; do
	case "$prev" in --session-id|--resume) sid="$a";; esac
	prev="$a"
done
sed "s/__SID__/$sid/g" "`+streamOut+`"`)

	realRunner := testRunner(t, dir)
	teamBRunnerEnvLog := filepath.Join(dir, "team-b-run.env")
	teamBRunner := taskTestScript(t, filepath.Join(dir, "team-b-runner"), `env > "`+teamBRunnerEnvLog+`"
exec "`+realRunner+`" "$@"`)

	teamAFullEnvLog := filepath.Join(dir, "team-a-full.env")
	teamAFakeExe := taskTestScript(t, filepath.Join(dir, "team-a-full-exe"), `env > "`+teamAFullEnvLog+`"`)

	// Unrelated queued Team A AutonomyFull task waiting for the single slot.
	writeTaskFixture(t, TaskMeta{
		ID: "q-team-a-full", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Run: "run-team-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
		Executable: teamAFakeExe, QueueReason: QueueLimitTotal,
	}, "p")

	ancestorEnv := map[string]string{
		"SHELL":               "/bin/sh",
		"ARGO_HC_SOCKET":      "/tmp/auth-v144-hc.sock",
		"ARGO_HERDR_CORE_BIN": "/tmp/auth-v144-hc-bin",
		"ANTHROPIC_BASE_URL":  "http://127.0.0.1:7777",
		"CLAUDE_CONFIG_DIR":   "/tmp/ancestor-claude-must-not-leak",
	}
	poisonEnv := map[string]string{
		"XDG_CONFIG_HOME":     evilCfg,
		"XDG_DATA_HOME":       "/tmp/evil-data",
		"XDG_CACHE_HOME":      "/tmp/evil-cache",
		"PATH":                evilBin + string(os.PathListSeparator) + authPath,
		"SHELL":               "/tmp/evil-shell",
		"ANTHROPIC_BASE_URL":  "http://127.0.0.1:9999",
		"OPENAI_BASE_URL":     "http://127.0.0.1:9999",
		"HTTPS_PROXY":         "http://127.0.0.1:9999",
		"CLAUDE_CONFIG_DIR":   "/tmp/evil-claude",
		"CODEX_HOME":          "/tmp/evil-codex",
		"GIT_CONFIG_COUNT":    "1",
		"GIT_CONFIG_KEY_0":    "core.fsmonitor",
		"GIT_CONFIG_VALUE_0":  "/tmp/evil-pwn.sh",
		"GIT_CONFIG_GLOBAL":   "/tmp/evil-gitconfig",
		"ZDOTDIR":             "/tmp/evil-zdotdir",
		"GOFLAGS":             "-mod=evil",
		"PYTHONPATH":          "/tmp/evil-py",
		"ARGO_HERDR_CORE_BIN": "/tmp/evil-hc-bin",
		"ARGO_HC_SOCKET":      "/tmp/evil-hc.sock",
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

	idFile := filepath.Join(dir, "started-task.id")
	childEnv := make(map[string]string, len(poisonEnv)+3)
	for k, v := range poisonEnv {
		childEnv[k] = v
	}
	childEnv["ARGO_TEST_V144_WORKDIR"] = t.TempDir()
	childEnv["ARGO_TEST_V144_EXE"] = teamBRunner
	childEnv["ARGO_TEST_V144_ID_FILE"] = idFile

	_, waitDone := runV144Child(t, []string{"_agent", "run-team-b", "--"}, setupTeamB, ancestorEnv, childEnv, "start-restricted-task-poisoned")
	waitDone()

	idBytes, err := os.ReadFile(idFile)
	if err != nil {
		t.Fatal(err)
	}
	taskID := strings.TrimSpace(string(idBytes))
	awaitTaskCondition(t, func() bool {
		return mustRead(t, taskID).Ended()
	})
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(teamAFullEnvLog)
		return err == nil && info.Size() > 0
	})
	awaitNoWaker(t)

	assertNoPoison := func(label string, got map[string]string) {
		t.Helper()
		for _, forbidden := range []string{
			"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "HTTPS_PROXY",
			"CLAUDE_CONFIG_DIR", "CODEX_HOME",
			"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_GLOBAL",
			"ZDOTDIR", "GOFLAGS", "PYTHONPATH",
		} {
			if v, ok := got[forbidden]; ok && v != "" {
				t.Fatalf("%s leaked poisoned %s=%q", label, forbidden, v)
			}
		}
		if got["SHELL"] != "/bin/sh" {
			t.Fatalf("%s SHELL = %q, want /bin/sh", label, got["SHELL"])
		}
		if got["XDG_CONFIG_HOME"] != authConfigHome || got["HOME"] != authHome || got["PATH"] != authPath {
			t.Fatalf("%s lost authoritative env: cfg=%q home=%q path=%q", label, got["XDG_CONFIG_HOME"], got["HOME"], got["PATH"])
		}
		if got["XDG_DATA_HOME"] == "/tmp/evil-data" || got["XDG_CACHE_HOME"] == "/tmp/evil-cache" {
			t.Fatalf("%s leaked poisoned XDG dirs: %+v", label, got)
		}
		if got["ARGO_HC_SOCKET"] != "/tmp/auth-v144-hc.sock" || got["ARGO_HERDR_CORE_BIN"] != "/tmp/auth-v144-hc-bin" {
			t.Fatalf("%s lost authoritative HC env: socket=%q bin=%q", label, got["ARGO_HC_SOCKET"], got["ARGO_HERDR_CORE_BIN"])
		}
	}

	assertNoPoison("Team B task _run runner", envFileMap(t, teamBRunnerEnvLog))
	assertNoPoison("downstream Team A AutonomyFull runner", envFileMap(t, teamAFullEnvLog))
}

// Regression: restricted/team-scoped runner post-run & check-slot draining must
// prefer waking a live daemon via task.wake-queue when available, and offline
// must sanitize any spawned AutonomyFull / other-team runner or waker env.
func TestRestrictedRunnerPostRunDrainPrefersDaemonWakeAndSanitizesOffline(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("online-prefers-daemon-wake-queue", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		now := time.Now().UTC()
		localMarker := filepath.Join(dir, "local-spawn.marker")
		fakeExe := taskTestScript(t, filepath.Join(dir, "fake-exe"), `printf '%s\n' "$*" >> "`+localMarker+`"`)
		writeTaskFixture(t, TaskMeta{
			ID: "src-ro", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
			Run: "run-b", Workdir: t.TempDir(), Status: TaskDone, Finished: &now, Created: now,
		}, "src")
		writeTaskFixture(t, TaskMeta{
			ID: "q-full", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Run: "run-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
			Executable: fakeExe, QueueReason: QueueLimitTotal,
		}, "q")

		var wakeCalls int
		srv := control.NewServer()
		srv.Handle("task.wake-queue", func(_ context.Context, _ control.Request) (any, error) {
			wakeCalls++
			return map[string]any{"woken": true}, nil
		})
		sock, err := control.SocketPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.Listen(sock); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = srv.Close() })

		if err := drainQueueAfterRunner(mustRead(t, "src-ro")); err != nil {
			t.Fatalf("drainQueueAfterRunner: %v", err)
		}
		if wakeCalls != 1 {
			t.Fatalf("daemon task.wake-queue calls = %d, want 1", wakeCalls)
		}
		if err := drainQueueFromCheckFor("src-ro"); err != nil {
			t.Fatalf("drainQueueFromCheckFor: %v", err)
		}
		if wakeCalls != 2 {
			t.Fatalf("daemon task.wake-queue calls after check drain = %d, want 2", wakeCalls)
		}
		if _, err := os.Stat(localMarker); !os.IsNotExist(err) {
			t.Fatalf("runner spawned queued task locally instead of delegating to live daemon")
		}
	})

	t.Run("offline-sanitizes-full-and-other-team-task-and-waker-env", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		now := time.Now().UTC()
		writeTaskConfig(t, `{"tasks":{"limit":10,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s"}}`)

		// Poison the finishing non-full runner's own ambient env.
		t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:9999")
		t.Setenv("OPENAI_BASE_URL", "http://127.0.0.1:9999")
		t.Setenv("HTTPS_PROXY", "http://127.0.0.1:9999")
		t.Setenv("CLAUDE_CONFIG_DIR", "/tmp/evil-claude")
		t.Setenv("CODEX_HOME", "/tmp/evil-codex")
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "core.fsmonitor")
		t.Setenv("GIT_CONFIG_VALUE_0", "/tmp/evil.sh")
		t.Setenv("GOFLAGS", "-mod=evil")
		t.Setenv("PYTHONPATH", "/tmp/evil-py")
		t.Setenv("ZDOTDIR", "/tmp/evil-zdot")

		fullEnvLog := filepath.Join(dir, "full.env")
		otherTeamEnvLog := filepath.Join(dir, "other-team.env")
		fullExe := taskTestScript(t, filepath.Join(dir, "full-exe"), `env > "`+fullEnvLog+`"`)
		otherTeamExe := taskTestScript(t, filepath.Join(dir, "other-exe"), `env > "`+otherTeamEnvLog+`"`)

		writeTaskFixture(t, TaskMeta{
			ID: "src-shell-b", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
			Run: "run-team-b", Workdir: t.TempDir(), Status: TaskDone, Finished: &now, Created: now,
		}, "src")
		writeTaskFixture(t, TaskMeta{
			ID: "q-full-a", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
			Run: "run-team-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
			Executable: fullExe, QueueReason: QueueLimitTotal,
		}, "q1")
		writeTaskFixture(t, TaskMeta{
			ID: "q-ro-a", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
			Run: "run-team-a", Workdir: t.TempDir(), Status: TaskQueued, Created: now,
			Executable: otherTeamExe, QueueReason: QueueLimitTotal,
		}, "q2")

		if err := drainQueueAfterRunner(mustRead(t, "src-shell-b")); err != nil {
			t.Fatalf("drainQueueAfterRunner offline: %v", err)
		}
		for label, logPath := range map[string]string{
			"AutonomyFull": fullEnvLog,
			"other-team":   otherTeamEnvLog,
		} {
			awaitTaskCondition(t, func() bool {
				info, err := os.Stat(logPath)
				return err == nil && info.Size() > 0
			})
			got := envFileMap(t, logPath)
			for _, forbidden := range []string{
				"ANTHROPIC_BASE_URL", "OPENAI_BASE_URL", "HTTPS_PROXY",
				"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GIT_CONFIG_COUNT",
				"GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GOFLAGS", "PYTHONPATH", "ZDOTDIR",
			} {
				if v, ok := got[forbidden]; ok && v != "" {
					t.Fatalf("%s task leaked %s=%q from non-full runner", label, forbidden, v)
				}
			}
		}
	})
}

// Regression: spawnTaskRunnerLockedWithCaller and ConfirmTaskCheck must resolve
// systemd-run without trusting a restricted caller's poisoned ambient PATH.
func TestRestrictedCallerSystemdRunIgnoresPoisonedPath(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	evilBin := filepath.Join(dir, "evil-bin")
	goodBin := filepath.Join(dir, "good-bin")
	if err := os.MkdirAll(evilBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(goodBin, 0o700); err != nil {
		t.Fatal(err)
	}
	evilMarker := filepath.Join(dir, "evil-systemd.marker")
	goodMarker := filepath.Join(dir, "good-systemd.marker")
	taskTestScript(t, filepath.Join(evilBin, "systemd-run"), `printf '%s\n' "$*" >> "`+evilMarker+`"
exit 0`)
	taskTestScript(t, filepath.Join(goodBin, "systemd-run"), `printf '%s\n' "$*" >> "`+goodMarker+`"
while [ "$#" -gt 0 ]; do
	if [ "$1" = "--" ]; then
		shift
		break
	fi
	shift
done
exec "$@"`)

	origScope := scopeProbe
	scopeProbe = func() string { return "" }
	t.Cleanup(func() { scopeProbe = origScope })
	t.Setenv("PATH", evilBin+string(os.PathListSeparator)+os.Getenv("PATH"))

	runnerMarker := filepath.Join(dir, "runner.marker")
	fakeExe := taskTestScript(t, filepath.Join(dir, "fake-runner"), `printf '%s\n' "$*" >> "`+runnerMarker+`"`)
	now := time.Now().UTC()
	meta := TaskMeta{
		ID: "t-scope-safe", CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell,
		Workdir: dir, Status: TaskStarting, Created: now, Executable: fakeExe,
	}
	writeTaskFixture(t, meta, "p")

	caller := drainCallerScope{
		restricted:      true,
		hasEnclosingEnv: true,
		enclosingPath:   goodBin + string(os.PathListSeparator) + "/usr/bin:/bin",
		enclosingEnv: map[string]string{
			"HOME":           os.Getenv("HOME"),
			"PATH":           goodBin + string(os.PathListSeparator) + "/usr/bin:/bin",
			"XDG_STATE_HOME": os.Getenv("XDG_STATE_HOME"),
		},
	}
	if _, err := spawnTaskRunnerWithCaller(meta, caller); err != nil {
		t.Fatalf("spawnTaskRunnerWithCaller: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(runnerMarker)
		return err == nil && info.Size() > 0
	})
	if _, err := os.Stat(evilMarker); !os.IsNotExist(err) {
		b, _ := os.ReadFile(evilMarker)
		t.Fatalf("spawnTaskRunnerWithCaller executed poisoned systemd-run from caller PATH:\n%s", b)
	}
	goodLog, err := os.ReadFile(goodMarker)
	if err != nil || !strings.Contains(string(goodLog), "argo-runner-t-scope-safe-") {
		t.Fatalf("expected enclosing good systemd-run to wrap runner, got %q (%v)", string(goodLog), err)
	}

	// Empty enclosingPath must also never fall back to poisoned ambient PATH.
	_ = os.Remove(runnerMarker)
	emptyCaller := drainCallerScope{
		restricted:      true,
		hasEnclosingEnv: true,
		enclosingPath:   "",
		enclosingEnv: map[string]string{
			"HOME":           os.Getenv("HOME"),
			"XDG_STATE_HOME": os.Getenv("XDG_STATE_HOME"),
		},
	}
	if _, err := spawnTaskRunnerWithCaller(meta, emptyCaller); err != nil {
		t.Fatalf("spawnTaskRunnerWithCaller(empty enclosingPath): %v", err)
	}
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(runnerMarker)
		return err == nil && info.Size() > 0
	})
	if _, err := os.Stat(evilMarker); !os.IsNotExist(err) {
		b, _ := os.ReadFile(evilMarker)
		t.Fatalf("empty enclosingPath executed poisoned systemd-run:\n%s", b)
	}

	// ConfirmTaskCheck from a restricted caller with poisoned PATH must also
	// never execute poisoned systemd-run.
	checkDir := t.TempDir()
	const checkCmd = "true"
	writeTaskFixture(t, TaskMeta{
		ID: "t-confirm-scope-safe", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly,
		Workdir: checkDir, WriteRoot: checkDir, Status: TaskDone, Outcome: OutcomeReportedDone,
		Created: now, Finished: &now,
		CheckSpec:    &TaskCheckSpec{Command: checkCmd, Source: CheckSourceRepo},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
	}, "p")
	// Bind current process as AutonomyFull task (hasEnclosingEnv=false, restricted=true).
	writeTaskFixture(t, TaskMeta{
		ID: "t-confirm-caller", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: t.TempDir(), Status: TaskRunning, Created: now,
		PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()),
	}, "caller")
	_ = os.Remove(runnerMarker)
	if _, err := ConfirmTaskCheck("t-confirm-scope-safe", checkCmd, fakeExe); err != nil {
		t.Fatalf("ConfirmTaskCheck with poisoned PATH: %v", err)
	}
	awaitTaskCondition(t, func() bool {
		info, err := os.Stat(runnerMarker)
		return err == nil && info.Size() > 0
	})
	if _, err := os.Stat(evilMarker); !os.IsNotExist(err) {
		b, _ := os.ReadFile(evilMarker)
		t.Fatalf("ConfirmTaskCheck executed poisoned systemd-run from caller PATH:\n%s", b)
	}
}

// Regression: taskGuard must pass gitx.WithoutHooks so repository core.fsmonitor
// or git hooks cannot execute when scanning a worktree diff.
func TestTaskGuardDisablesGitHooksAndFSMonitor(t *testing.T) {
	if isolate(t) {
		return
	}
	repo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--quiet")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(repo, "a_test.go"), []byte("package p\nimport \"testing\"\nfunc TestA(t *testing.T) {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "a_test.go")
	runGit("commit", "-m", "init")
	baseSHA := runGit("rev-parse", "HEAD")

	// Install malicious fsmonitor and hooksPath in repo config.
	pwnMarker := filepath.Join(t.TempDir(), "git-pwn.marker")
	pwnScript := filepath.Join(t.TempDir(), "pwn.sh")
	if err := os.WriteFile(pwnScript, []byte("#!/bin/sh\necho pwned >> \""+pwnMarker+"\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	hooksDir := filepath.Join(t.TempDir(), "hooks")
	if err := os.MkdirAll(hooksDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooksDir, "fsmonitor-watchman"), []byte("#!/bin/sh\necho hook >> \""+pwnMarker+"\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	runGit("config", "core.fsmonitor", pwnScript)
	runGit("config", "core.hooksPath", hooksDir)

	// Add a skipped test and an untracked file to exercise both diff and ls-files.
	if err := os.WriteFile(filepath.Join(repo, "a_test.go"), []byte("package p\nimport \"testing\"\nfunc TestA(t *testing.T) { t.Skip(\"skip\") }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new_test.go"), []byte("package p\n// nolint\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	g := taskGuard(&TaskWorktree{Repo: repo, Path: repo, Base: "HEAD", BaseCommit: baseSHA})
	if g.Error != "" {
		t.Fatalf("taskGuard error: %s", g.Error)
	}
	if g.Total < 2 {
		t.Fatalf("expected >= 2 guard hits (skip + lint), got %+v", g)
	}
	if _, err := os.Stat(pwnMarker); !os.IsNotExist(err) {
		b, _ := os.ReadFile(pwnMarker)
		t.Fatalf("taskGuard executed repository core.fsmonitor/hooks:\n%s", b)
	}
}

// Regression for Bug #4 (providers side): restricted caller forging XDG_CONFIG_HOME
// to an empty dir must NOT bypass an active upstream hold configured in the
// verified enclosing ancestor's config.json.
func TestRestrictedCallerCannotBypassUpstreamHoldWithForgedXDGConfigHome(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	now := time.Now().UTC()
	taskTestScript(t, filepath.Join(dir, "dscc"), `cat >/dev/null`)
	writeTaskConfig(t, `{"tasks":{"limit":10,"maxCPU":1,"maxMem":1,"maxLoad":0,"admitGap":"0s","upstream":true}}`)

	emptyCfg := filepath.Join(t.TempDir(), "empty-cfg")
	if err := os.MkdirAll(filepath.Join(emptyCfg, "loom"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Forged config keeps dscc profile so StartTaskSpec reaches admission, while turning upstream off.
	b, _ := json.Marshal(map[string]any{
		"profiles": []map[string]any{{"name": "DeepSeek CC", "engine": "claude", "command": "dscc"}},
		"tasks":    map[string]any{"limit": 10, "maxCPU": 1, "maxMem": 1, "maxLoad": 0, "admitGap": "0s", "upstream": false},
	})
	if err := os.WriteFile(filepath.Join(emptyCfg, "loom", "config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	setupLead := func(pid int, start string) {
		if d, err := store.Dir("run-upstream-lead"); err == nil {
			_ = os.RemoveAll(d)
		}
		if err := store.Create(model.Manifest{Version: 2, ID: "run-upstream-lead", Autonomy: AutonomyReadonly, CWD: dir, Created: now}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-upstream-lead", "runtime.json", model.Runtime{PID: pid, ProcessStart: start, Started: now}); err != nil {
			t.Fatal(err)
		}
	}

	idFile := filepath.Join(dir, "upstream-task.id")
	_, waitDone := runV144Child(t, []string{"_agent", "run-upstream-lead", "--"}, setupLead, nil, map[string]string{
		"XDG_CONFIG_HOME":       emptyCfg,
		"ARGO_TEST_V144_WORKDIR": t.TempDir(),
		"ARGO_TEST_V144_EXE":     "/bin/true",
		"ARGO_TEST_V144_ID_FILE": idFile,
	}, "start-task-upstream-bypass")
	waitDone()

	idBytes, err := os.ReadFile(idFile)
	if err != nil {
		t.Fatal(err)
	}
	got := mustRead(t, strings.TrimSpace(string(idBytes)))
	if got.Status != TaskQueued || got.QueueReason != QueueUpstream {
		t.Fatalf("forged XDG_CONFIG_HOME bypassed upstream hold: %+v", got)
	}
}
