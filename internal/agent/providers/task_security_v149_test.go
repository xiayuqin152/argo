package providers

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

func TestMergeManifestAutonomyV149(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want string
	}{
		{name: "readonly_then_full", a: AutonomyReadonly, b: AutonomyFull, want: AutonomyReadonly},
		{name: "full_then_readonly", a: AutonomyFull, b: AutonomyReadonly, want: AutonomyReadonly},
		{name: "empty_then_workspace", a: "", b: AutonomyWorkspace, want: AutonomyWorkspace},
		{name: "workspace_then_empty", a: AutonomyWorkspace, b: "", want: AutonomyWorkspace},
		{name: "workspace_and_workspace_shell", a: AutonomyWorkspace, b: AutonomyShell, want: AutonomyReadonly},
		{name: "invalid_first_preserved", a: "bogus", b: AutonomyFull, want: "bogus"},
		{name: "invalid_second_preserved", a: AutonomyReadonly, b: "bogus", want: "bogus"},
		{name: "both_empty_or_full", a: "", b: AutonomyFull, want: AutonomyFull},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeManifestAutonomy(
				model.Manifest{ID: "run-merge", Autonomy: tc.a},
				model.Manifest{ID: "run-merge", Autonomy: tc.b},
			)
			if got.Autonomy != tc.want {
				t.Fatalf("mergeManifestAutonomy(%q, %q) = %q, want %q", tc.a, tc.b, got.Autonomy, tc.want)
			}
		})
	}
}

// Regression for taskcap-non-orphaned-ancestor-xdg-decoy-autonomy-and-team-bypass:
// 1. Non-orphaned intermediate subshells inside termUnit (ancestors[1..topIdx-1])
//    carrying a decoy XDG_STATE_HOME must NOT be collected or trusted to inject
//    decoy runs at authTermRecordDistance=-1 ahead of a live _agent wrapper or
//    verified callerStateDir.
// 2. An unverified topScopedAncestor inside termUnit (not owned by a live ptyd)
//    must NOT inject decoy runs or override a verified callerStateDir.
// 3. Multiple manifests observed for the same run ID across authoritative dirs
//    and callerStateDir must be combined with stricterAutonomy instead of
//    overwriting or continue-skipping callerStateDir.
func TestTermScopeNonOrphanedAncestorXDGDecoyAndAutonomyMergeV149(t *testing.T) {
	if isolate(t) {
		return
	}

	baseEnv := func() []string {
		env := make([]string, 0, len(os.Environ())+10)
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
		return env
	}

	t.Run("non-orphaned-intermediate-subshell-decoy-xdg-cannot-bypass-live-agent-cap-or-team", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		realXDG := filepath.Join(dir, "real-xdg")
		realState := filepath.Join(realXDG, "loom")
		decoyXDG := filepath.Join(dir, "decoy-xdg")
		decoyState := filepath.Join(decoyXDG, "loom")
		const (
			termID   = "term-v149-mid"
			liveRun  = "run-v149-live-ro"
			decoyRun = "run-v149-decoy-full"
		)
		now := time.Now().UTC()

		// Spawn a live `_agent run-v149-live-ro --` process whose XDG_STATE_HOME
		// matches realXDG (so verifyEnclosingAncestorStateDir verifies callerStateDir).
		t.Setenv("XDG_STATE_HOME", realXDG)
		wrapperRT := callerFixtureProcess(t, "_agent", liveRun, "--")
		wrapperRT.TerminalID = termID
		writeSessionFixtureAt(t, realState, model.Manifest{
			Version: 2, ID: liveRun, Autonomy: AutonomyReadonly, CWD: dir, Created: now,
		}, wrapperRT)

		// Attacker plants BOTH a decoy AutonomyFull run AND a forged AutonomyFull
		// copy of liveRun inside decoyState.
		exited := now.Add(-time.Second)
		code := 0
		writeSessionFixtureAt(t, decoyState, model.Manifest{
			Version: 2, ID: decoyRun, Autonomy: AutonomyFull, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999981, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writeSessionFixtureAt(t, decoyState, model.Manifest{
			Version: 2, ID: liveRun, Autonomy: AutonomyFull, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999982, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})

		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		// Outer shell (topScopedAncestor in termUnit, XDG_STATE_HOME=realXDG) ->
		// intermediate subshell (ancestors[1] in termUnit, XDG_STATE_HOME=decoyXDG) ->
		// test child (ancestors[0] in termUnit, XDG_STATE_HOME=realXDG).
		cmd := exec.Command("/bin/sh", "-c",
			`XDG_STATE_HOME="$1" HOME="$2" /bin/sh -c 'XDG_STATE_HOME="$1" HOME="$2" "$3" -test.run="^TestTermScopeV149Child$" -test.v' sh "$3" "$4" "$5"`,
			"sh", decoyXDG, filepath.Dir(decoyXDG), realXDG, filepath.Dir(realXDG), exe,
		)
		cmd.Env = append(baseEnv(),
			"ARGO_TASK_SEND_PROBE=1",
			"XDG_STATE_HOME="+realXDG,
			"HOME="+filepath.Dir(realXDG),
			"ARGO_V149_MODE=mid-subshell-decoy",
			"ARGO_V149_TERM_ID="+termID,
			"ARGO_V149_DECOY_STATE="+decoyState,
			"ARGO_V149_WRAPPER_PID="+strconv.Itoa(wrapperRT.PID),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("mid-subshell-decoy failed: %v\n%s", err, string(out))
		}
	})

	t.Run("unverified-top-scoped-ancestor-decoy-xdg-cannot-inject-runs-over-verified-caller-state", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		realXDG := filepath.Join(dir, "real-xdg-top")
		realState := filepath.Join(realXDG, "loom")
		decoyXDG := filepath.Join(dir, "decoy-xdg-top")
		decoyState := filepath.Join(decoyXDG, "loom")
		const (
			termID   = "term-v149-top"
			relRun   = "run-v149-rel-ro"
			decoyRun = "run-v149-top-decoy"
		)
		now := time.Now().UTC()
		exited := now.Add(-time.Second)
		code := 0

		realPTYD := spawnFakePTYDProcessForStateDir(t, realXDG, filepath.Dir(realXDG), realState)
		writeSessionFixtureAt(t, realState, model.Manifest{
			Version: 2, ID: relRun, Autonomy: AutonomyReadonly, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999983, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, realState, realPTYD, []map[string]any{
			{"id": termID, "endedAgent": map[string]any{"run": relRun, "engine": "claude"}},
		})

		// Unverified decoy state directory on topScopedAncestor (dead ptyd PID).
		writeSessionFixtureAt(t, decoyState, model.Manifest{
			Version: 2, ID: decoyRun, Autonomy: AutonomyFull, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999984, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writeSessionFixtureAt(t, decoyState, model.Manifest{
			Version: 2, ID: relRun, Autonomy: AutonomyFull, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999985, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, decoyState, 999986, []map[string]any{
			{"id": termID, "endedAgent": map[string]any{"run": decoyRun, "engine": "claude"}},
		})

		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		// Parent shell IS topScopedAncestor (inside termUnit) with XDG_STATE_HOME=decoyXDG,
		// launching child with XDG_STATE_HOME=realXDG.
		cmd := exec.Command("/bin/sh", "-c",
			`XDG_STATE_HOME="$1" HOME="$2" "$3" -test.run="^TestTermScopeV149Child$" -test.v`,
			"sh", realXDG, filepath.Dir(realXDG), exe,
		)
		cmd.Env = append(baseEnv(),
			"ARGO_TASK_SEND_PROBE=1",
			"XDG_STATE_HOME="+decoyXDG,
			"HOME="+filepath.Dir(decoyXDG),
			"ARGO_V149_MODE=unverified-top-decoy",
			"ARGO_V149_TERM_ID="+termID,
			"ARGO_V149_DECOY_STATE="+decoyState,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("unverified-top-decoy failed: %v\n%s", err, string(out))
		}
	})

	t.Run("combines-stricter-autonomy-across-authoritative-dirs-and-caller-state-dir", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		parentXDG := filepath.Join(dir, "parent-xdg")
		parentState := filepath.Join(parentXDG, "loom")
		localXDG := filepath.Join(dir, "local-xdg")
		localState := filepath.Join(localXDG, "loom")
		passwdHome := filepath.Join(dir, "passwd-home")
		passwdState := filepath.Join(passwdHome, ".local", "state", "loom")
		now := time.Now().UTC()
		exited := now.Add(-time.Second)
		code := 0

		// Case 1: scopeParent has AutonomyFull while callerStateDir has AutonomyReadonly
		// for the same runID. Both manifests must apply (never continue-skip local).
		const (
			termCombo = "term-v149-combo"
			runCombo  = "run-v149-combo"
		)
		writeSessionFixtureAt(t, parentState, model.Manifest{
			Version: 2, ID: runCombo, Autonomy: AutonomyFull, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999987, ProcessStart: "dead", TerminalID: termCombo, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, parentState, os.Getpid(), []map[string]any{
			{"id": termCombo, "endedAgent": map[string]any{"run": runCombo, "engine": "claude"}},
		})
		writeSessionFixtureAt(t, localState, model.Manifest{
			Version: 2, ID: runCombo, Autonomy: AutonomyReadonly, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999987, ProcessStart: "dead", TerminalID: termCombo, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})

		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c",
			`XDG_STATE_HOME="$1" HOME="$2" "$3" -test.run="^TestTermScopeV149Child$" -test.v`,
			"sh", localXDG, filepath.Dir(localXDG), exe,
		)
		cmd.Env = append(baseEnv(),
			"ARGO_TASK_SEND_PROBE=1",
			"XDG_STATE_HOME="+parentXDG,
			"HOME="+filepath.Dir(parentXDG),
			"ARGO_V149_MODE=combine-auth-and-caller",
			"ARGO_V149_TERM_ID="+termCombo,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("combine-auth-and-caller failed: %v\n%s", err, string(out))
		}

		// Case 2: Two authoritative dirs (scopeParent=workspace, passwdHome=workspace-shell)
		// for the same runID must combine to stricterAutonomy -> readonly.
		const (
			termMerge = "term-v149-merge"
			runMerge  = "run-v149-merge"
		)
		parentMergeXDG := filepath.Join(dir, "parent-merge-xdg")
		parentMergeState := filepath.Join(parentMergeXDG, "loom")
		localMergeXDG := filepath.Join(dir, "local-merge-xdg")
		writeSessionFixtureAt(t, parentMergeState, model.Manifest{
			Version: 2, ID: runMerge, Autonomy: AutonomyWorkspace, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999988, ProcessStart: "dead", TerminalID: termMerge, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, parentMergeState, os.Getpid(), []map[string]any{
			{"id": termMerge, "endedAgent": map[string]any{"run": runMerge, "engine": "claude"}},
		})
		writeSessionFixtureAt(t, passwdState, model.Manifest{
			Version: 2, ID: runMerge, Autonomy: AutonomyShell, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999988, ProcessStart: "dead", TerminalID: termMerge, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, passwdState, os.Getpid(), []map[string]any{
			{"id": termMerge, "endedAgent": map[string]any{"run": runMerge, "engine": "claude"}},
		})

		cmd2 := exec.Command("/bin/sh", "-c",
			`XDG_STATE_HOME="$1" HOME="$2" "$3" -test.run="^TestTermScopeV149Child$" -test.v`,
			"sh", localMergeXDG, filepath.Dir(localMergeXDG), exe,
		)
		cmd2.Env = append(baseEnv(),
			"ARGO_TASK_SEND_PROBE=1",
			"XDG_STATE_HOME="+parentMergeXDG,
			"HOME="+filepath.Dir(parentMergeXDG),
			"ARGO_V149_MODE=combine-two-auth-dirs",
			"ARGO_V149_TERM_ID="+termMerge,
			"ARGO_V149_PASSWD_HOME="+passwdHome,
		)
		if out, err := cmd2.CombinedOutput(); err != nil {
			t.Fatalf("combine-two-auth-dirs failed: %v\n%s", err, string(out))
		}
	})
}

func TestTermScopeV149Child(t *testing.T) {
	mode := os.Getenv("ARGO_V149_MODE")
	if mode == "" {
		return
	}
	termID := os.Getenv("ARGO_V149_TERM_ID")
	unit := "argo-term-" + termID + ".scope"
	for _, k := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(k, "")
	}

	anc, err := callerAncestors(os.Getpid())
	if err != nil {
		t.Fatalf("callerAncestors: %v", err)
	}

	switch mode {
	case "mid-subshell-decoy":
		if len(anc) < 3 {
			t.Fatalf("expected >=3 ancestors (self, inner sh, outer sh), got %+v", anc)
		}
		wrapperPID, err := strconv.Atoi(os.Getenv("ARGO_V149_WRAPPER_PID"))
		if err != nil || wrapperPID <= 1 {
			t.Fatalf("invalid ARGO_V149_WRAPPER_PID: %q", os.Getenv("ARGO_V149_WRAPPER_PID"))
		}
		cgroups := map[int]string{
			anc[0].PID: cgroupV2(unit),
			anc[1].PID: cgroupV2(unit),
			anc[2].PID: cgroupV2(unit),
			wrapperPID: cgroupV2(unit),
		}
		standInCgroups(t, cgroups)
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{anc[2].PID, anc[1].PID, anc[0].PID, wrapperPID}, nil
		})

		decoyCanon := canonicalPath(os.Getenv("ARGO_V149_DECOY_STATE"))
		ancDirs, _, _ := termScopeAuthoritativeStateDirs(anc, unit)
		if slices.Contains(ancDirs, decoyCanon) {
			t.Fatalf("termScopeAuthoritativeStateDirs collected intermediate subshell decoy %q: %v", decoyCanon, ancDirs)
		}

		const liveRun = "run-v149-live-ro"
		const decoyRun = "run-v149-decoy-full"
		if got, err := AgentRunFromPeer(os.Getpid()); err != nil || got != liveRun {
			t.Fatalf("AgentRunFromPeer = (%q, %v), want (%q, nil)", got, err, liveRun)
		}
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != liveRun || id.Limit != AutonomyReadonly || id.From != liveRun || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=readonly FromAgent=true", id, liveRun)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc-mid-decoy", Workdir: t.TempDir(), Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+liveRun+"（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation = %v, want readonly Agent cap", err)
		}
		if _, err := TaskRunIdentity(os.Getpid(), decoyRun, ""); err == nil {
			t.Fatal("TaskRunIdentity allowed decoy run from intermediate subshell XDG_STATE_HOME")
		}
		if got, err := TaskRunIdentity(os.Getpid(), liveRun, ""); err != nil || got != liveRun {
			t.Fatalf("TaskRunIdentity(own team) = (%q, %v), want (%q, nil)", got, err, liveRun)
		}

	case "unverified-top-decoy":
		if len(anc) < 2 {
			t.Fatalf("expected >=2 ancestors, got %+v", anc)
		}
		cgroups := map[int]string{
			anc[0].PID: cgroupV2(unit),
			anc[1].PID: cgroupV2(unit),
		}
		standInCgroups(t, cgroups)
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{anc[1].PID, anc[0].PID}, nil
		})

		decoyCanon := canonicalPath(os.Getenv("ARGO_V149_DECOY_STATE"))
		ancDirs, _, _ := termScopeAuthoritativeStateDirs(anc, unit)
		if slices.Contains(ancDirs, decoyCanon) {
			t.Fatalf("termScopeAuthoritativeStateDirs collected unverified topScopedAncestor decoy %q: %v", decoyCanon, ancDirs)
		}

		const relRun = "run-v149-rel-ro"
		const decoyRun = "run-v149-top-decoy"
		if got, err := AgentRunFromPeer(os.Getpid()); err != nil || got != relRun {
			t.Fatalf("AgentRunFromPeer = (%q, %v), want (%q, nil)", got, err, relRun)
		}
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != relRun || id.Limit != AutonomyReadonly || id.From != relRun || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=readonly FromAgent=true", id, relRun)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc-top-decoy", Workdir: t.TempDir(), Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+relRun+"（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation = %v, want readonly Agent cap", err)
		}
		if _, err := TaskRunIdentity(os.Getpid(), decoyRun, ""); err == nil {
			t.Fatal("TaskRunIdentity allowed decoy run from unverified topScopedAncestor")
		}

	case "combine-auth-and-caller":
		standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(unit)})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{os.Getpid()}, nil
		})
		const runCombo = "run-v149-combo"
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != runCombo || id.Limit != AutonomyReadonly || id.From != runCombo || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=readonly FromAgent=true", id, runCombo)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc-combo", Workdir: t.TempDir(), Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runCombo+"（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation = %v, want readonly Agent cap from callerStateDir", err)
		}

	case "combine-two-auth-dirs":
		passwdHome := os.Getenv("ARGO_V149_PASSWD_HOME")
		origLookup := termScopeLookupUID
		origUsePasswd := termScopeUsePasswdHome
		termScopeLookupUID = func(uid string) (*user.User, error) {
			return &user.User{Uid: uid, HomeDir: passwdHome}, nil
		}
		termScopeUsePasswdHome = func() bool { return true }
		t.Cleanup(func() {
			termScopeLookupUID = origLookup
			termScopeUsePasswdHome = origUsePasswd
		})

		standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(unit)})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{os.Getpid()}, nil
		})
		const runMerge = "run-v149-merge"
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != runMerge || id.Limit != AutonomyReadonly || id.From != runMerge || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=readonly (workspace+workspace-shell) FromAgent=true", id, runMerge)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyWorkspace, Name: "esc-merge", Workdir: t.TempDir(), Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runMerge+"（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation = %v, want merged readonly cap", err)
		}

	default:
		t.Fatalf("unknown ARGO_V149_MODE %q", mode)
	}
}
