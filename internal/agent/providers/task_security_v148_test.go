package providers

import (
	"encoding/json"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

func writePTYDManifestAt(t *testing.T, stateDir string, pid int, terminals []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"version":   1,
		"pid":       pid,
		"saved":     time.Now().UTC(),
		"terminals": terminals,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "ptyd-v1-terminals.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeSessionFixtureAt(t *testing.T, stateDir string, m model.Manifest, rt model.Runtime) {
	t.Helper()
	runDir := filepath.Join(stateDir, "sessions", m.ID)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mb, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "manifest.json"), mb, 0o600); err != nil {
		t.Fatal(err)
	}
	rb, err := json.Marshal(rt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "runtime.json"), rb, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Regression for taskcap-released-agent-term-scope-xdg-state-home-bypass:
// Inside argo-term-*/loom-term-* scopes when _agent has already exited or exec'd
// /bin/sh, forging XDG_STATE_HOME/HOME must NOT bypass autonomy caps or team
// identity: authoritative state dirs from ancestors[topIdx+1] (ptyd/herdr-core),
// non-self ancestors inside termUnit, and passwd HomeDir (when !testing.Testing())
// must recover Agent/EndedAgent/runtime.json runs and fail closed when
// paths.StateDir() differs without a verified live plain-user-terminal record.
func TestTermScopeReleasedAgentForgedXDGStateHomeV148(t *testing.T) {
	if isolate(t) {
		return
	}

	runViaParentShell := func(t *testing.T, mode, realXDG, forgedXDG, termID string, ptydPID int, parentInScope bool) {
		t.Helper()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		forgedHome := filepath.Join(filepath.Dir(forgedXDG), "forged-home")
		// Parent /bin/sh holds realXDG in /proc/<ppid>/environ, while launching
		// the child test binary with forged XDG_STATE_HOME and HOME.
		cmd := exec.Command("/bin/sh", "-c",
			`XDG_STATE_HOME="$1" HOME="$2" "$3" -test.run='^TestTermScopeForgedXDGChildV148$' -test.v`,
			"sh", forgedXDG, forgedHome, exe,
		)
		env := make([]string, 0, len(os.Environ())+8)
		for _, kv := range os.Environ() {
			switch {
			case strings.HasPrefix(kv, "XDG_STATE_HOME="),
				strings.HasPrefix(kv, "HOME="),
				strings.HasPrefix(kv, "LOOM_RUN_ID="),
				strings.HasPrefix(kv, "LOOM_TERMINAL_ID="),
				strings.HasPrefix(kv, "LOOM_TASK_ID="):
				continue
			}
			env = append(env, kv)
		}
		inScopeFlag := "0"
		if parentInScope {
			inScopeFlag = "1"
		}
		env = append(env,
			"ARGO_TASK_SEND_PROBE=1",
			"XDG_STATE_HOME="+realXDG,
			"HOME="+filepath.Dir(realXDG),
			"ARGO_V148_MODE="+mode,
			"ARGO_V148_TERM_ID="+termID,
			"ARGO_V148_PTYD_PID="+strconv.Itoa(ptydPID),
			"ARGO_V148_PARENT_IN_SCOPE="+inScopeFlag,
		)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mode %q failed: %v\n%s", mode, err, string(out))
		}
	}

	t.Run("recovers-ended-agent-from-scope-parent-outside-termUnit-despite-forged-xdg-and-manifest", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		realXDG := filepath.Join(dir, "real-xdg")
		realState := filepath.Join(realXDG, "loom")
		forgedXDG := filepath.Join(dir, "forged-xdg")
		forgedState := filepath.Join(forgedXDG, "loom")
		now := time.Now().UTC()
		exited := now.Add(-time.Second)
		code := 0
		const (
			termID = "term-v148-ended"
			runID  = "run-v148-ro"
		)
		writeSessionFixtureAt(t, realState, model.Manifest{
			Version: 2, ID: runID, Autonomy: AutonomyReadonly, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999991, ProcessStart: "dead", Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, realState, os.Getpid(), []map[string]any{
			{"id": termID, "endedAgent": map[string]any{"run": runID, "engine": "claude"}},
		})
		// Even if the attacker plants a forged manifest with autonomy=full under
		// forgedXDG (both for the same runID and a decoy run), the authoritative
		// readonly manifest in realState must win.
		writeSessionFixtureAt(t, forgedState, model.Manifest{
			Version: 2, ID: runID, Autonomy: AutonomyFull, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999992, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writeSessionFixtureAt(t, forgedState, model.Manifest{
			Version: 2, ID: "run-forged-full", Autonomy: AutonomyFull, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999993, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})

		runViaParentShell(t, "recover-ended-ro", realXDG, forgedXDG, termID, 0, false)
	})

	t.Run("recovers-runtime-terminal-id-from-ancestor-inside-termUnit-despite-forged-xdg", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		realXDG := filepath.Join(dir, "real-xdg-rt")
		realState := filepath.Join(realXDG, "loom")
		forgedXDG := filepath.Join(dir, "forged-xdg-rt")
		now := time.Now().UTC()
		exited := now.Add(-time.Second)
		code := 0
		const (
			termID = "term-v148-rt"
			runID  = "run-v148-ws"
		)
		writeSessionFixtureAt(t, realState, model.Manifest{
			Version: 2, ID: runID, Autonomy: AutonomyWorkspace, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999994, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})

		runViaParentShell(t, "recover-rt-ws", realXDG, forgedXDG, termID, 0, true)
	})

	t.Run("forged-xdg-fails-closed-without-authoritative-live-plain-terminal-record", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		realXDG := filepath.Join(dir, "real-xdg-plain")
		realState := filepath.Join(realXDG, "loom")
		forgedXDG := filepath.Join(dir, "forged-xdg-plain")
		forgedState := filepath.Join(forgedXDG, "loom")
		fakePTYD := spawnFakePTYDProcess(t)
		const termID = "term-v148-plain"

		// Plant a forged plain-user manifest pointing to a REAL live ptyd PID
		// inside forgedState — must NOT bypass missing authoritative record.
		writePTYDManifestAt(t, forgedState, fakePTYD, []map[string]any{
			{"id": termID},
		})
		runViaParentShell(t, "fail-closed-mismatch", realXDG, forgedXDG, termID, fakePTYD, false)

		// Dead ptyd PID in authoritative state dir still fails closed.
		writePTYDManifestAt(t, realState, 999995, []map[string]any{
			{"id": termID},
		})
		runViaParentShell(t, "fail-closed-mismatch", realXDG, forgedXDG, termID, fakePTYD, false)

		// Verified live ptyd PID + plain user terminal entry (no Agent/EndedAgent)
		// in authoritative state dir permits plain terminal access cleanly.
		writePTYDManifestAt(t, realState, fakePTYD, []map[string]any{
			{"id": termID},
		})
		runViaParentShell(t, "allow-verified-plain", realXDG, forgedXDG, termID, fakePTYD, false)
	})

	t.Run("passwd-homedir-discovery-gated-on-non-testing-via-injectable-vars", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		passwdHome := filepath.Join(dir, "passwd-home")
		passwdState := filepath.Join(passwdHome, ".local", "state", "loom")
		now := time.Now().UTC()
		exited := now.Add(-time.Second)
		code := 0
		const (
			termID = "term-v148-passwd"
			runID  = "run-v148-passwd-ro"
		)
		unit := "argo-term-" + termID + ".scope"
		standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(unit)})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{os.Getpid()}, nil
		})

		var lookupCalls int
		origLookup := termScopeLookupUID
		origUsePasswd := termScopeUsePasswdHome
		termScopeLookupUID = func(uid string) (*user.User, error) {
			lookupCalls++
			return &user.User{Uid: uid, HomeDir: passwdHome}, nil
		}
		t.Cleanup(func() {
			termScopeLookupUID = origLookup
			termScopeUsePasswdHome = origUsePasswd
		})

		// Under default testing.Testing()==true, passwd lookup is NOT queried.
		if _, err := CallerIdentityReadOnly(); err != nil {
			t.Fatalf("default testing.Testing() call errored: %v", err)
		}
		if lookupCalls != 0 {
			t.Fatalf("termScopeLookupUID called %d times under testing.Testing(), want 0", lookupCalls)
		}

		// Enable passwd HomeDir discovery (matching production !testing.Testing()).
		termScopeUsePasswdHome = func() bool { return true }

		// 1) Without plain-user record in passwdState -> fails closed because
		//    paths.StateDir() (t.TempDir()) differs from passwdState.
		if id, err := CallerIdentityReadOnly(); err == nil || !strings.Contains(err.Error(), "状态目录与终端服务不一致") {
			t.Fatalf("differing passwd state dir without plain record = (%+v, %v), want fail-closed error", id, err)
		}
		if lookupCalls == 0 {
			t.Fatal("termScopeLookupUID was not called when termScopeUsePasswdHome()==true")
		}

		// 2) Live plain-user record in passwdState -> allowed.
		fakePTYD := spawnFakePTYDProcess(t)
		writePTYDManifestAt(t, passwdState, fakePTYD, []map[string]any{{"id": termID}})
		if id, err := CallerIdentityReadOnly(); err != nil || id.RunID != "" || id.Limit != "" {
			t.Fatalf("verified plain-user passwdState = (%+v, %v), want unaffiliated nil err", id, err)
		}

		// 3) EndedAgent in passwdState -> recovers runID and enforces readonly cap + team.
		writeSessionFixtureAt(t, passwdState, model.Manifest{
			Version: 2, ID: runID, Autonomy: AutonomyReadonly, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999996, ProcessStart: "dead", Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, passwdState, fakePTYD, []map[string]any{
			{"id": termID, "endedAgent": map[string]any{"run": runID, "engine": "claude"}},
		})
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly with passwd EndedAgent: %v", err)
		}
		if id.RunID != runID || id.Limit != AutonomyReadonly || id.From != runID || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=readonly FromAgent=true", id, runID)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc-passwd", Workdir: dir, Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation = %v, want readonly Agent cap", err)
		}
		if _, err := TaskRunIdentity(os.Getpid(), "run-other-team", ""); err == nil {
			t.Fatal("TaskRunIdentity allowed cross-team run via forged XDG_STATE_HOME")
		}
		if got, err := TaskRunIdentity(os.Getpid(), runID, ""); err != nil || got != runID {
			t.Fatalf("TaskRunIdentity(own team) = (%q, %v), want (%q, nil)", got, err, runID)
		}
	})
}

func TestTermScopeForgedXDGChildV148(t *testing.T) {
	mode := os.Getenv("ARGO_V148_MODE")
	if mode == "" {
		return
	}
	termID := os.Getenv("ARGO_V148_TERM_ID")
	unit := "argo-term-" + termID + ".scope"
	parentInScope := os.Getenv("ARGO_V148_PARENT_IN_SCOPE") == "1"

	cgroups := map[int]string{os.Getpid(): cgroupV2(unit)}
	members := []int{os.Getpid()}
	if parentInScope {
		cgroups[os.Getppid()] = cgroupV2(unit)
		members = append(members, os.Getppid())
	}
	standInCgroups(t, cgroups)
	standInTermScopeMembers(t, func(pid int) (string, []int, error) {
		return unit, members, nil
	})
	for _, k := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(k, "")
	}

	switch mode {
	case "recover-ended-ro":
		const runID = "run-v148-ro"
		if got, err := AgentRunFromPeer(os.Getpid()); err != nil || got != runID {
			t.Fatalf("AgentRunFromPeer = (%q, %v), want (%q, nil)", got, err, runID)
		}
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != runID || id.Limit != AutonomyReadonly || id.From != runID || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=readonly FromAgent=true", id, runID)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc-forged", Workdir: t.TempDir(), Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation = %v, want readonly Agent cap", err)
		}
		if _, err := TaskRunIdentity(os.Getpid(), "run-other-team", ""); err == nil {
			t.Fatal("TaskRunIdentity allowed cross-team run under forged XDG_STATE_HOME")
		}
		if got, err := TaskRunIdentity(os.Getpid(), runID, ""); err != nil || got != runID {
			t.Fatalf("TaskRunIdentity(own team) = (%q, %v), want (%q, nil)", got, err, runID)
		}
		// Ensure store.ManifestReadOnly on forged XDG did NOT poison our decision.
		if m, err := store.ManifestReadOnly(runID); err != nil || m.Autonomy != AutonomyFull {
			t.Fatalf("expected forged store manifest to have AutonomyFull, got (%+v, %v)", m, err)
		}

	case "recover-rt-ws":
		const runID = "run-v148-ws"
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != runID || id.Limit != AutonomyWorkspace || id.From != runID || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=workspace FromAgent=true", id, runID)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc-ws", Workdir: t.TempDir(), Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace）") {
			t.Fatalf("StartTaskSpec escalation = %v, want workspace Agent cap", err)
		}
		if _, err := TaskRunIdentity(os.Getpid(), "run-other-team", ""); err == nil {
			t.Fatal("TaskRunIdentity allowed cross-team run via runtime.json fallback")
		}

	case "fail-closed-mismatch":
		if id, err := CallerIdentityReadOnly(); err == nil || !strings.Contains(err.Error(), "状态目录与终端服务不一致") {
			t.Fatalf("forged XDG without authoritative plain record = (%+v, %v), want fail-closed error", id, err)
		}
		if run, err := AgentRunFromPeer(os.Getpid()); err == nil {
			t.Fatalf("AgentRunFromPeer bypassed state-dir mismatch: %q", run)
		}

	case "allow-verified-plain":
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("verified plain terminal under custom XDG errored: %v", err)
		}
		if id.RunID != "" || id.Limit != "" || id.TaskID != "" {
			t.Fatalf("verified plain terminal unexpectedly affiliated: %+v", id)
		}

	default:
		t.Fatalf("unknown ARGO_V148_MODE %q", mode)
	}
}

func TestHasAgentOrTaskInAncestryV148(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	if HasAgentOrTaskInAncestry(os.Getpid()) {
		t.Fatal("plain test process reported HasAgentOrTaskInAncestry == true")
	}
	// Task cgroup on self -> true.
	standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(taskScopeUnit("t-anc", "r0"))})
	if !HasAgentOrTaskInAncestry(os.Getpid()) {
		t.Fatal("task cgroup process reported HasAgentOrTaskInAncestry == false")
	}
	// Runner cgroup on self -> true.
	standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(runnerScopeUnit("waker"))})
	if !HasAgentOrTaskInAncestry(os.Getpid()) {
		t.Fatal("runner cgroup process reported HasAgentOrTaskInAncestry == false")
	}
	// Unreadable/nonexistent PID -> fails closed (true).
	if !HasAgentOrTaskInAncestry(0) {
		t.Fatal("invalid pid 0 did not fail closed in HasAgentOrTaskInAncestry")
	}
	// Real `_agent` wrapper argv -> true.
	standInCgroups(t, map[int]string{})
	wrapper := callerFixtureProcess(t, "_agent", "run-anc-test", "--")
	if !HasAgentOrTaskInAncestry(wrapper.PID) {
		t.Fatalf("wrapper pid %d reported HasAgentOrTaskInAncestry == false", wrapper.PID)
	}
}
