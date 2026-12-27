package providers

import (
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

func standInTermScopeMembers(t *testing.T, fn func(pid int) (string, []int, error)) {
	t.Helper()
	termScopeMembersMu.Lock()
	orig := termScopeMembers
	termScopeMembers = fn
	termScopeMembersMu.Unlock()
	t.Cleanup(func() {
		termScopeMembersMu.Lock()
		termScopeMembers = orig
		termScopeMembersMu.Unlock()
	})
}

// TestV143TermScopeChild runs as a sibling test binary process of a live `_agent`
// wrapper fixture (so os.Getpid() is neither a descendant nor an ancestor of the
// wrapper, matching a reparented interactive Agent inside argo-term-* without
// leaking any orphaned fixture into the host cgroup).
func TestV143TermScopeChild(t *testing.T) {
	mode := os.Getenv("ARGO_TEST_V143_MODE")
	if mode == "" {
		return
	}
	unit := os.Getenv("ARGO_TEST_V143_UNIT")
	wrapperPID, err := strconv.Atoi(os.Getenv("ARGO_TEST_V143_WRAPPER_PID"))
	if err != nil || wrapperPID <= 0 {
		t.Fatalf("invalid ARGO_TEST_V143_WRAPPER_PID: %q (%v)", os.Getenv("ARGO_TEST_V143_WRAPPER_PID"), err)
	}
	for _, k := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(k, "")
	}
	standInCgroups(t, map[int]string{
		os.Getpid(): cgroupV2(unit),
		wrapperPID:  cgroupV2(unit),
	})
	standInTermScopeMembers(t, func(pid int) (string, []int, error) {
		return unit, []int{wrapperPID, os.Getpid()}, nil
	})

	switch mode {
	case "recover-readonly":
		dir := os.Getenv("ARGO_TEST_V143_WORKDIR")
		if run, err := AgentRunFromPeer(os.Getpid()); err != nil || run != "run-ro-scope" {
			t.Fatalf("AgentRunFromPeer = (%q, %v), want (\"run-ro-scope\", nil)", run, err)
		}
		if run, err := AgentRunFromPeerReadOnly(os.Getpid()); err != nil || run != "run-ro-scope" {
			t.Fatalf("AgentRunFromPeerReadOnly = (%q, %v), want (\"run-ro-scope\", nil)", run, err)
		}
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != "run-ro-scope" || id.Limit != AutonomyReadonly || id.From != "run-ro-scope" || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=run-ro-scope Limit=readonly FromAgent=true", id)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc", Workdir: dir, Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent run-ro-scope（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation error = %v, want readonly Agent cap", err)
		}
		if run, err := TaskRunIdentity(os.Getpid(), "run-other-team", ""); err == nil {
			t.Fatalf("TaskRunIdentity allowed cross-team run %q", run)
		}
		if run, err := TaskRunIdentity(os.Getpid(), "run-ro-scope", ""); err != nil || run != "run-ro-scope" {
			t.Fatalf("TaskRunIdentity(own team) = (%q, %v), want (\"run-ro-scope\", nil)", run, err)
		}
		caller, err := resolveDrainCaller()
		if err != nil {
			t.Fatalf("resolveDrainCaller: %v", err)
		}
		if !caller.restricted || !caller.hasEnclosingEnv || caller.enclosingHome != os.Getenv("HOME") {
			t.Fatalf("resolveDrainCaller = %+v, want restricted with enclosing env", caller)
		}
	case "forged-xdg":
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		if id, err := CallerIdentityReadOnly(); err == nil || !strings.Contains(err.Error(), "状态目录不一致") {
			t.Fatalf("forged XDG_STATE_HOME in term scope = (%+v, %v), want state-dir mismatch error", id, err)
		}
	case "corrupt-wrapper":
		if id, err := CallerIdentityReadOnly(); err == nil {
			t.Fatalf("corrupt wrapper in term scope unexpectedly succeeded: %+v", id)
		}
	default:
		t.Fatalf("unknown ARGO_TEST_V143_MODE %q", mode)
	}
}

func runV143TermScopeChild(t *testing.T, mode, unit string, wrapperPID int, extraEnv map[string]string) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "-test.run=^TestV143TermScopeChild$", "-test.v")
	env := append([]string(nil), os.Environ()...)
	env = append(env,
		"ARGO_TASK_SEND_PROBE=1",
		"ARGO_TEST_V143_MODE="+mode,
		"ARGO_TEST_V143_UNIT="+unit,
		"ARGO_TEST_V143_WRAPPER_PID="+strconv.Itoa(wrapperPID),
	)
	for k, v := range extraEnv {
		env = stripEnvKey(env, k)
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("term-scope child %q (%s) failed: %v\n%s", mode, unit, err, out)
	}
}

// Regression for taskcap-reparented-agent-term-scope-bypass:
// Reparented interactive Agents inside argo-term-* / loom-term-* systemd scopes
// must still have their live `_agent` wrapper recovered for autonomy caps,
// team/ledger identity, XDG_STATE_HOME verification, and resolveDrainCaller(),
// while keeping plain human terminals unaffiliated and preserving in-place
// promotion (`argo _auto` calling PeerIdentityReadOnly(parent)).
func TestReparentedInteractiveAgentTermScopeRecovery(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("argo-and-loom-term-scope-recovers-readonly-wrapper-cap-and-team", func(t *testing.T) {
		for _, unit := range []string{"argo-term-t-ro-1.scope", "loom-term-t-ro-legacy.scope"} {
			t.Run(unit, func(t *testing.T) {
				dir := taskTestEnvironment(t)
				wrapperRT := callerFixtureProcess(t, "_agent", "run-ro-scope", "--")
				now := time.Now().UTC()
				if err := store.Create(model.Manifest{
					Version: 2, ID: "run-ro-scope", Autonomy: AutonomyReadonly, CWD: dir, Created: now,
				}); err != nil {
					t.Fatal(err)
				}
				if err := store.Write("run-ro-scope", "runtime.json", wrapperRT); err != nil {
					t.Fatal(err)
				}
				runV143TermScopeChild(t, "recover-readonly", unit, wrapperRT.PID, map[string]string{
					"ARGO_TEST_V143_WORKDIR": dir,
				})
			})
		}
	})

	t.Run("forged-xdg-state-home-in-term-scope-fails-closed", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		wrapperRT := callerFixtureProcess(t, "_agent", "run-ro-forged", "--")
		now := time.Now().UTC()
		if err := store.Create(model.Manifest{
			Version: 2, ID: "run-ro-forged", Autonomy: AutonomyReadonly, CWD: dir, Created: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-ro-forged", "runtime.json", wrapperRT); err != nil {
			t.Fatal(err)
		}
		runV143TermScopeChild(t, "forged-xdg", "argo-term-t-forged.scope", wrapperRT.PID, nil)
	})

	t.Run("plain-human-term-scope-stays-unaffiliated", func(t *testing.T) {
		taskTestEnvironment(t)
		for _, k := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			t.Setenv(k, "")
		}
		plainShell := exec.Command("sleep", "30")
		if err := plainShell.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = plainShell.Process.Kill()
			_ = plainShell.Wait()
		})
		const unit = "argo-term-t-plain.scope"
		standInCgroups(t, map[int]string{
			os.Getpid():            cgroupV2(unit),
			plainShell.Process.Pid: cgroupV2(unit),
		})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{plainShell.Process.Pid, os.Getpid()}, nil
		})
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("plain human terminal scope errored: %v", err)
		}
		if id.RunID != "" || id.TaskID != "" || id.Limit != "" {
			t.Fatalf("plain human terminal scope unexpectedly affiliated: %+v", id)
		}
	})

	t.Run("in-place-promotion-parent-excludes-starting-child-wrapper", func(t *testing.T) {
		taskTestEnvironment(t)
		// Simulate `argo _auto` / `checkAgentCommandCaller(parent)` calling
		// PeerIdentityReadOnly(parent, "", "") while a child `_agent` without
		// runtime.json is already in the same argo-term-* scope.
		startingWrapper := callerFixtureProcess(t, "_agent", "run-starting", "--")
		// Do NOT write runtime.json for run-starting: it has not been published yet.
		const unit = "argo-term-t-inplace.scope"
		standInCgroups(t, map[int]string{
			os.Getpid():         cgroupV2(unit),
			startingWrapper.PID: cgroupV2(unit),
		})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{os.Getpid(), startingWrapper.PID}, nil
		})
		// os.Getpid() is the parent of startingWrapper; PeerIdentityReadOnly(os.Getpid())
		// must skip descendants of peer so promotion does not self-match.
		id, err := PeerIdentityReadOnly(os.Getpid(), "", "")
		if err != nil {
			t.Fatalf("in-place promotion parent failed closed on starting child: %v", err)
		}
		if id.RunID != "" || id.Limit != "" {
			t.Fatalf("in-place promotion parent matched starting child: %+v", id)
		}
	})

	t.Run("corrupt-wrapper-in-term-scope-fails-closed", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		wrapperRT := callerFixtureProcess(t, "_agent", "run-corrupt-scope", "--")
		if err := store.Create(model.Manifest{
			Version: 2, ID: "run-corrupt-scope", Autonomy: AutonomyReadonly, CWD: dir, Created: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		runDir, err := store.Dir("run-corrupt-scope")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "runtime.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		runV143TermScopeChild(t, "corrupt-wrapper", "argo-term-t-corrupt.scope", wrapperRT.PID, nil)
	})
}

// Regression for providers-reparented-waker-env-poisoning-hijacks-full-tasks:
// detachedWakerEnvForCaller must emit strictly non-empty allowlisted keys from
// the verified enclosing ancestor's procid.Env map, never forwarding arbitrary
// keys from the restricted caller's os.Environ() or returning nil.
func TestDetachedWakerEnvForCallerStrictAllowlist(t *testing.T) {
	poisonAmbient := []string{
		"HOME=/tmp/poison-home",
		"PATH=/tmp/poison-bin:/usr/bin",
		"SHELL=/tmp/poison-shell",
		"XDG_STATE_HOME=/tmp/poison-state",
		"XDG_CONFIG_HOME=/tmp/poison-config",
		"CLAUDE_CONFIG_DIR=/tmp/attacker-claude",
		"CODEX_HOME=/tmp/attacker-codex",
		"HTTPS_PROXY=http://127.0.0.1:9999",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:9999",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.fsmonitor",
		"GIT_CONFIG_VALUE_0=/tmp/pwn.sh",
		"ZDOTDIR=/tmp/evil-zdotdir",
		"GOFLAGS=-mod=evil",
		"PYTHONPATH=/tmp/evil-py",
	}

	// Missing enclosing env must fail closed with non-nil empty slice (never nil).
	empty := detachedWakerEnvForCaller(poisonAmbient, drainCallerScope{
		restricted:      true,
		hasEnclosingEnv: false,
	})
	if empty == nil || len(empty) != 0 {
		t.Fatalf("missing enclosing env returned %#v, want non-nil empty slice", empty)
	}

	got := detachedWakerEnvForCaller(poisonAmbient, drainCallerScope{
		restricted:      true,
		hasEnclosingEnv: true,
		enclosingEnv: map[string]string{
			"HOME":                     "/auth/home",
			"USER":                     "alice",
			"LOGNAME":                  "alice",
			"SHELL":                    "/bin/zsh",
			"PATH":                     "/usr/local/bin:/usr/bin:/bin",
			"XDG_STATE_HOME":           "/auth/state",
			"XDG_CONFIG_HOME":          "/auth/config",
			"XDG_DATA_HOME":            "", // empty must not be emitted
			"XDG_RUNTIME_DIR":          "/run/user/1001",
			"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1001/bus",
			"LANG":                     "en_US.UTF-8",
			"LC_ALL":                   "en_US.UTF-8",
			"TZ":                       "UTC",
			"ARGO_HC_SOCKET":           "/tmp/auth.sock",
			"ARGO_HERDR_CORE_SEED":     "/tmp/auth-seed",
			"ARGO_HERDR_CORE_BIN":      "/tmp/auth-hc",
			"ARGO_HC_DISABLED":         "",
			"ARGO_GO_TEST_OWNER":       "owner-1",
			"ARGO_GO_TEST_SCOPE":       "/tmp/scope-1",
			// Even if a non-allowlisted key was somehow in enclosingEnv, it must not be emitted.
			"CLAUDE_CONFIG_DIR": "/auth/poison-claude",
			"HTTPS_PROXY":       "http://127.0.0.1:7777",
			"GIT_CONFIG_COUNT":  "1",
		},
	})
	gotMap := make(map[string]string, len(got))
	for _, entry := range got {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		gotMap[k] = v
	}
	wantPresent := map[string]string{
		"HOME":                     "/auth/home",
		"USER":                     "alice",
		"LOGNAME":                  "alice",
		"SHELL":                    "/bin/zsh",
		"PATH":                     "/usr/local/bin:/usr/bin:/bin",
		"XDG_STATE_HOME":           "/auth/state",
		"XDG_CONFIG_HOME":          "/auth/config",
		"XDG_RUNTIME_DIR":          "/run/user/1001",
		"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1001/bus",
		"LANG":                     "en_US.UTF-8",
		"LC_ALL":                   "en_US.UTF-8",
		"TZ":                       "UTC",
		"ARGO_HC_SOCKET":           "/tmp/auth.sock",
		"ARGO_HERDR_CORE_SEED":     "/tmp/auth-seed",
		"ARGO_HERDR_CORE_BIN":      "/tmp/auth-hc",
		"ARGO_GO_TEST_OWNER":       "owner-1",
		"ARGO_GO_TEST_SCOPE":       "/tmp/scope-1",
	}
	if len(gotMap) != len(wantPresent) {
		t.Fatalf("emitted %d keys (%v), want exactly %d (%v)", len(gotMap), gotMap, len(wantPresent), wantPresent)
	}
	for k, want := range wantPresent {
		if gotMap[k] != want {
			t.Fatalf("key %s = %q, want %q", k, gotMap[k], want)
		}
	}
}
