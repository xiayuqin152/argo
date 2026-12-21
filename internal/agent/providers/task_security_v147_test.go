package providers

import (
	"encoding/json"
	"fmt"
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
	"loom/internal/paths"
	"loom/internal/procid"
)

func writePTYDManifestFixture(t *testing.T, pid int, terminals []map[string]any) {
	t.Helper()
	stateDir, err := paths.StateDir()
	if err != nil {
		t.Fatal(err)
	}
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

func spawnOrphanProcess(t *testing.T) int {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "orphan.pid")
	spawn := exec.Command("/bin/sh", "-c", `(sleep 30 & pid=$!; printf '%d\n' "$pid" > "$1.tmp" && mv "$1.tmp" "$1")`, "sh", pidFile)
	if err := spawn.Run(); err != nil {
		t.Fatalf("spawn orphan: %v", err)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read orphan pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid orphan pid %q: %v", string(b), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if anc, err := callerAncestors(pid); err == nil && isOrphanedChain(anc) {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("spawned process %d was not reparented in time", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// spawnFakePTYDProcess starts a real process whose kernel executable basename
// is "argo" and whose argv is [".../argo", "ptyd"] so isLivePTYDProcess verifies it.
func spawnFakePTYDProcess(t *testing.T) int {
	t.Helper()
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Fatalf("lookpath sh: %v", err)
	}
	shBytes, err := os.ReadFile(shPath)
	if err != nil {
		t.Fatalf("read sh binary: %v", err)
	}
	dir := t.TempDir()
	fakeArgo := filepath.Join(dir, "argo")
	if err := os.WriteFile(fakeArgo, shBytes, 0o755); err != nil {
		t.Fatalf("write fake argo: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ptyd"), []byte("sleep 30\n"), 0o600); err != nil {
		t.Fatalf("write ptyd script: %v", err)
	}
	cmd := exec.Command(fakeArgo, "ptyd")
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake argo ptyd: %v", err)
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if isLivePTYDProcess(pid) {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake argo ptyd (pid %d) never satisfied isLivePTYDProcess", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// spawnOrphanNonShellWrapper spawns a detached non-shell wrapper (`timeout 30 sleep 30`)
// reparented to init / systemd --user and returns (wrapperPID, childPID).
func spawnOrphanNonShellWrapper(t *testing.T) (int, int) {
	t.Helper()
	timeoutBin, err := exec.LookPath("timeout")
	if err != nil {
		t.Skip("timeout binary not on PATH")
	}
	pidFile := filepath.Join(t.TempDir(), "wrap.pid")
	spawn := exec.Command("/bin/sh", "-c", `("$2" 30 sleep 30 & pid=$!; printf '%d\n' "$pid" > "$1.tmp" && mv "$1.tmp" "$1")`, "sh", pidFile, timeoutBin)
	if err := spawn.Run(); err != nil {
		t.Fatalf("spawn orphan timeout wrapper: %v", err)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read wrapper pid: %v", err)
	}
	wrapPID, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || wrapPID <= 0 {
		t.Fatalf("invalid wrapper pid %q: %v", string(b), err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(wrapPID); err == nil {
			_ = p.Kill()
		}
	})
	deadline := time.Now().Add(3 * time.Second)
	for {
		if anc, err := callerAncestors(wrapPID); err == nil && isOrphanedChain(anc) {
			// Find the direct sleep child spawned by timeout.
			if entries, err := os.ReadDir("/proc"); err == nil {
				for _, ent := range entries {
					cpid, convErr := strconv.Atoi(ent.Name())
					if convErr != nil || cpid <= 1 || cpid == wrapPID {
						continue
					}
					if canc, cerr := callerAncestors(cpid); cerr == nil && len(canc) >= 2 && canc[1].PID == wrapPID {
						t.Cleanup(func() {
							if p, err := os.FindProcess(cpid); err == nil {
								_ = p.Kill()
							}
						})
						return wrapPID, cpid
					}
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphan non-shell wrapper %d / child did not appear in time", wrapPID)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

// Regression for #7: peers inside argo-term-<termID>.scope / loom-term-<termID>.scope
// must recover live Agent and released EndedAgent runs via ptyd-v1-terminals.json
// and/or runtime.json TerminalID even after _agent has exited or exec'd /bin/sh,
// and orphaned peers in terminal scopes without a live plain-user-terminal record
// must fail closed.
func TestTermScopePostExitRecoveryAndOrphanFailClosedV147(t *testing.T) {
	if isolate(t) {
		return
	}

	t.Run("released-ended-agent-in-ptyd-manifest-enforces-cap-and-team-after-wrapper-exit", func(t *testing.T) {
		for _, unitPrefix := range []string{"argo-term-", "loom-term-"} {
			t.Run(unitPrefix, func(t *testing.T) {
				dir := taskTestEnvironment(t)
				for _, k := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
					t.Setenv(k, "")
				}
				now := time.Now().UTC()
				exited := now.Add(-time.Second)
				code := 0
				const (
					termID = "term-released-ro"
					runID  = "run-ro-released"
				)
				if err := store.Create(model.Manifest{
					Version: 2, ID: runID, Autonomy: AutonomyReadonly, CWD: dir, Created: now,
				}); err != nil {
					t.Fatal(err)
				}
				// Wrapper has already exited (no live _agent in scope, no TerminalID in legacy runtime.json).
				if err := store.Write(runID, "runtime.json", model.Runtime{
					PID: 999999, ProcessStart: "dead", Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
				}); err != nil {
					t.Fatal(err)
				}
				writePTYDManifestFixture(t, os.Getpid(), []map[string]any{
					{
						"id":         termID,
						"endedAgent": map[string]any{"run": runID, "engine": "claude"},
					},
				})

				unit := unitPrefix + termID + ".scope"
				standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(unit)})
				standInTermScopeMembers(t, func(pid int) (string, []int, error) {
					return unit, []int{os.Getpid()}, nil
				})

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
					CLI: "dscc", Autonomy: AutonomyFull, Name: "esc", Workdir: dir, Prompt: "p",
				}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 readonly）") {
					t.Fatalf("StartTaskSpec escalation = %v, want readonly Agent cap", err)
				}
				if _, err := TaskRunIdentity(os.Getpid(), "run-other-team", ""); err == nil {
					t.Fatal("TaskRunIdentity allowed cross-team run after EndedAgent release")
				}
				if got, err := TaskRunIdentity(os.Getpid(), runID, ""); err != nil || got != runID {
					t.Fatalf("TaskRunIdentity(own team) = (%q, %v), want (%q, nil)", got, err, runID)
				}
			})
		}
	})

	t.Run("runtime-json-terminal-id-recovers-exited-run-without-ptyd-manifest", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		for _, k := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
			t.Setenv(k, "")
		}
		now := time.Now().UTC()
		exited := now.Add(-time.Second)
		code := 0
		const (
			termID = "term-rt-only"
			runID  = "run-ws-exited"
		)
		if err := store.Create(model.Manifest{
			Version: 2, ID: runID, Autonomy: AutonomyWorkspace, CWD: dir, Created: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(runID, "runtime.json", model.Runtime{
			PID: 999998, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		}); err != nil {
			t.Fatal(err)
		}

		unit := "argo-term-" + termID + ".scope"
		standInCgroups(t, map[int]string{os.Getpid(): cgroupV2(unit)})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{os.Getpid()}, nil
		})

		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != runID || id.Limit != AutonomyWorkspace || id.From != runID || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=workspace FromAgent=true", id, runID)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc", Workdir: dir, Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace）") {
			t.Fatalf("StartTaskSpec escalation = %v, want workspace Agent cap", err)
		}
	})

	t.Run("orphaned-peer-in-term-scope-fails-closed-without-live-plain-terminal-record", func(t *testing.T) {
		taskTestEnvironment(t)
		orphanPID := spawnOrphanProcess(t)
		const termID = "term-orphan-check"
		unit := "argo-term-" + termID + ".scope"
		standInCgroups(t, map[int]string{orphanPID: cgroupV2(unit)})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{orphanPID}, nil
		})

		// 1) No ptyd-v1-terminals.json -> fail closed.
		if id, err := PeerIdentityReadOnly(orphanPID, "", ""); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned peer without ptyd manifest = (%+v, %v), want fail-closed error", id, err)
		}

		// 2) Stale manifest (dead ptyd PID) with plain terminal -> still fail closed.
		writePTYDManifestFixture(t, 999997, []map[string]any{
			{"id": termID},
		})
		if id, err := PeerIdentityReadOnly(orphanPID, "", ""); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned peer with dead ptyd manifest = (%+v, %v), want fail-closed error", id, err)
		}

		// 3) Live manifest missing termID (closed/deleted terminal) -> fail closed.
		fakePTYDPID := spawnFakePTYDProcess(t)
		writePTYDManifestFixture(t, fakePTYDPID, []map[string]any{
			{"id": "other-term"},
		})
		if id, err := PeerIdentityReadOnly(orphanPID, "", ""); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned peer for absent termID = (%+v, %v), want fail-closed error", id, err)
		}

		// 4) Arbitrary live non-ptyd PID (e.g. os.Getpid()) in manifest -> MUST fail closed!
		writePTYDManifestFixture(t, os.Getpid(), []map[string]any{
			{"id": termID},
		})
		if id, err := PeerIdentityReadOnly(orphanPID, "", ""); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned peer with non-ptyd manifest PID = (%+v, %v), want fail-closed error", id, err)
		}

		// 5) Real live `argo ptyd` manifest with plain user terminal record (peer != os.Getpid()) -> allowed cleanly.
		writePTYDManifestFixture(t, fakePTYDPID, []map[string]any{
			{"id": termID},
		})
		id, err := PeerIdentityReadOnly(orphanPID, "", "")
		if err != nil {
			t.Fatalf("orphaned peer with live plain user terminal record errored: %v", err)
		}
		if id.RunID != "" || id.Limit != "" {
			t.Fatalf("plain user terminal unexpectedly affiliated: %+v", id)
		}
	})

	t.Run("non-shell-wrapper-orphan-in-term-scope-fails-closed", func(t *testing.T) {
		taskTestEnvironment(t)
		wrapPID, childPID := spawnOrphanNonShellWrapper(t)
		const termID = "term-nonshell-orphan"
		unit := "argo-term-" + termID + ".scope"
		standInCgroups(t, map[int]string{
			wrapPID:  cgroupV2(unit),
			childPID: cgroupV2(unit),
		})
		standInTermScopeMembers(t, func(pid int) (string, []int, error) {
			return unit, []int{wrapPID, childPID}, nil
		})

		// Sanity-check: intermediate non-shell wrapper (`timeout`) defeated old
		// isOrphanedChain when systemd --user is subreaper or init adopted timeout,
		// while isOrphanedTermScopeChain MUST catch the scope root.
		anc, err := callerAncestors(childPID)
		if err != nil {
			t.Fatalf("callerAncestors(child): %v", err)
		}
		if !isOrphanedTermScopeChain(anc, unit) {
			t.Fatalf("isOrphanedTermScopeChain(timeout->sleep) = false, want true (anc=%+v)", anc)
		}
		if id, err := PeerIdentityReadOnly(childPID, "", ""); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
			t.Fatalf("orphaned non-shell wrapper child = (%+v, %v), want fail-closed error", id, err)
		}
	})

	t.Run("self-orphan-in-term-scope-cannot-spoof-livePlainUser-via-forged-manifest", func(t *testing.T) {
		taskTestEnvironment(t)
		fakePTYDPID := spawnFakePTYDProcess(t)
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		outFile := filepath.Join(t.TempDir(), "self-orphan-result.txt")
		forgedXDG := filepath.Join(t.TempDir(), "forged-xdg")
		// Double-fork re-exec of this test binary so os.Getpid() inside the child
		// is genuinely orphaned (adopted by init or systemd --user) with a non-shell
		// wrapper (`timeout`) as the scope root.
		timeoutBin, err := exec.LookPath("timeout")
		if err != nil {
			t.Skip("timeout binary not on PATH")
		}
		spawn := exec.Command("/bin/sh", "-c",
			`"$1" 15 "$2" -test.run='^TestSelfOrphanTermScopeHelperV147$' > "$3.log" 2>&1 &`,
			"sh", timeoutBin, exe, outFile,
		)
		spawn.Env = append(os.Environ(),
			"ARGO_TASK_SEND_PROBE=1",
			"LOOM_SELF_ORPHAN_HELPER=1",
			"LOOM_SELF_ORPHAN_PTYD_PID="+strconv.Itoa(fakePTYDPID),
			"LOOM_SELF_ORPHAN_OUT="+outFile,
			"LOOM_SELF_ORPHAN_XDG="+forgedXDG,
		)
		if err := spawn.Run(); err != nil {
			t.Fatalf("spawn self-orphan helper: %v", err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			b, err := os.ReadFile(outFile)
			if err == nil {
				logBytes, _ := os.ReadFile(outFile + ".log")
				if strings.TrimSpace(string(b)) != "ok" {
					t.Fatalf("self-orphan helper failed (%s):\n%s", strings.TrimSpace(string(b)), string(logBytes))
				}
				return
			}
			if time.Now().After(deadline) {
				logBytes, _ := os.ReadFile(outFile + ".log")
				t.Fatalf("self-orphan helper timed out; log:\n%s", string(logBytes))
			}
			time.Sleep(25 * time.Millisecond)
		}
	})
}

func TestSelfOrphanTermScopeHelperV147(t *testing.T) {
	if os.Getenv("LOOM_SELF_ORPHAN_HELPER") != "1" {
		return
	}
	outFile := os.Getenv("LOOM_SELF_ORPHAN_OUT")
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
	ptydPID, err := strconv.Atoi(os.Getenv("LOOM_SELF_ORPHAN_PTYD_PID"))
	if err != nil || ptydPID <= 1 {
		t.Fatalf("invalid LOOM_SELF_ORPHAN_PTYD_PID: %q", os.Getenv("LOOM_SELF_ORPHAN_PTYD_PID"))
	}
	const termID = "term-self-orphan"
	unit := "argo-term-" + termID + ".scope"
	// Wait until our enclosing timeout wrapper is reparented to init / systemd --user.
	deadline := time.Now().Add(3 * time.Second)
	var anc []procid.Info
	for {
		var err error
		anc, err = callerAncestors(os.Getpid())
		if err == nil && len(anc) >= 2 && (anc[1].PPID <= 1 || (len(anc) >= 3 && isSystemdUserManager(anc[2]))) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("self-orphan helper wrapper not reparented: anc=%+v err=%v", anc, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Place both self and its timeout wrapper inside the terminal scope.
	standInCgroups(t, map[int]string{
		os.Getpid(): cgroupV2(unit),
		anc[1].PID:  cgroupV2(unit),
	})
	standInTermScopeMembers(t, func(pid int) (string, []int, error) {
		return unit, []int{anc[1].PID, os.Getpid()}, nil
	})
	for _, k := range []string{"LOOM_RUN_ID", "LOOM_TERMINAL_ID", "LOOM_TASK_ID"} {
		t.Setenv(k, "")
	}
	origXDG := os.Getenv("XDG_STATE_HOME")
	if xdg := os.Getenv("LOOM_SELF_ORPHAN_XDG"); xdg != "" {
		t.Setenv("XDG_STATE_HOME", xdg)
	}

	// Write a forged plain-user ptyd-v1-terminals.json pointing at a REAL live ptyd PID.
	writePTYDManifestFixture(t, ptydPID, []map[string]any{
		{"id": termID},
	})
	// Because peer == os.Getpid() is orphaned inside termUnit with no verified
	// runtime.json run, CallerIdentityReadOnly MUST fail closed even with a real ptyd PID!
	if id, err := CallerIdentityReadOnly(); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
		t.Fatalf("forged ptyd manifest granted livePlainUser to orphaned self: (%+v, %v)", id, err)
	}

	// Planting a decoy AutonomyFull runtime.json inside the forged XDG_STATE_HOME
	// must NOT bypass the orphaned-terminal fail-closed gate.
	now := time.Now().UTC()
	exited := now.Add(-time.Second)
	code := 0
	if err := store.Create(model.Manifest{
		Version: 2, ID: "run-decoy-orphan-full", Autonomy: AutonomyFull, CWD: t.TempDir(), Created: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("run-decoy-orphan-full", "runtime.json", model.Runtime{
		PID: os.Getpid(), ProcessStart: procid.Start(os.Getpid()), TerminalID: termID, Started: now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if id, err := CallerIdentityReadOnly(); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
		t.Fatalf("forged decoy AutonomyFull runtime.json bypassed orphaned self fail-closed gate: (%+v, %v)", id, err)
	}

	// When a verified runtime.json run with TerminalID == termID IS recovered
	// from the authoritative state dir owned by ptydPID, CallerIdentityReadOnly
	// enforces that run's autonomy cap even while XDG_STATE_HOME stays forged.
	const runID = "run-self-orphan-ro"
	origState := filepath.Join(origXDG, "loom")
	writeSessionFixtureAt(t, origState, model.Manifest{
		Version: 2, ID: runID, Autonomy: AutonomyReadonly, CWD: t.TempDir(), Created: now,
	}, model.Runtime{
		PID: 999995, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
	})
	writePTYDManifestAt(t, origState, ptydPID, []map[string]any{
		{"id": termID, "endedAgent": map[string]any{"run": runID, "engine": "claude"}},
	})
	id, err := CallerIdentityReadOnly()
	if err != nil {
		t.Fatalf("CallerIdentityReadOnly with verified runtime.json: %v", err)
	}
	if id.RunID != runID || id.Limit != AutonomyReadonly || !id.FromAgent {
		t.Fatalf("CallerIdentityReadOnly = %+v, want RunID=%s Limit=readonly FromAgent=true", id, runID)
	}
	writeResult("ok")
	_ = fmt.Sprintf("verified %s", id.RunID)
}

// Regression for #8: AgainTask and startTaskSpec(spec.Again != "") must enforce
// cap.checkTargetAutonomy("重跑任务", orig), across all familyRounds of
// FamilyID(orig), and across any superseded check tasks before
// cancelSupersededChecks, rejecting before reading prompt.md or handoffPrompt.
func TestAgainTaskTargetAutonomyCapV147(t *testing.T) {
	if isolate(t) {
		return
	}
	intPtr := func(v int) *int { return &v }

	t.Run("readonly-caller-cannot-again-full-task-before-reading-prompt-or-handoff", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		taskTestScript(t, filepath.Join(dir, "dscc"), "exit 0")
		now := time.Now().UTC()
		done := now.Add(-time.Minute)
		// L1 readonly caller.
		writeTaskFixture(t, TaskMeta{
			ID: "caller-ro", TaskID: "caller-ro", Run: "team-1", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyReadonly, Level: intPtr(1), Workdir: dir, Status: TaskRunning,
			PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Created: now,
		}, "caller")
		// L2 full target in same team; intentionally remove prompt.md to prove
		// AgainTask rejects BEFORE reading prompt.md.
		writeTaskFixture(t, TaskMeta{
			ID: "target-full", TaskID: "target-full", Run: "team-1", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyFull, Level: intPtr(2), Workdir: dir, Status: TaskDone,
			Created: done, Finished: &done,
		}, "secret full prompt")
		promptPath, err := TaskFile("target-full", "prompt.md")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(promptPath); err != nil {
			t.Fatal(err)
		}

		if _, err := AgainTask("target-full", TaskSpec{Autonomy: AutonomyReadonly}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "不能重跑任务") {
			t.Fatalf("AgainTask(prompt) on full target = %v, want autonomy refusal before reading prompt.md", err)
		}
		if _, err := AgainTask("target-full", TaskSpec{Autonomy: AutonomyReadonly, Handoff: true}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "不能重跑任务") {
			t.Fatalf("AgainTask(handoff) on full target = %v, want autonomy refusal", err)
		}
		// Direct StartTaskSpec with spec.Again != "" must also reject under withQueueLock.
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "p",
			Run: "team-1", TaskID: "target-full", Again: "target-full",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "不能重跑任务") {
			t.Fatalf("StartTaskSpec(Again=target-full) = %v, want autonomy refusal under withQueueLock", err)
		}
	})

	t.Run("readonly-caller-rejected-across-family-rounds-with-full-ancestor", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		taskTestScript(t, filepath.Join(dir, "dscc"), "exit 0")
		now := time.Now().UTC()
		done := now.Add(-time.Minute)
		writeTaskFixture(t, TaskMeta{
			ID: "caller-ro-fam", TaskID: "caller-ro-fam", Run: "team-fam", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyReadonly, Level: intPtr(1), Workdir: dir, Status: TaskRunning,
			PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Created: now,
		}, "caller")
		writeTaskFixture(t, TaskMeta{
			ID: "fam-r1", TaskID: "fam-r1", Run: "team-fam", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyFull, Level: intPtr(2), Workdir: dir, Status: TaskDone,
			Created: done.Add(-time.Minute), Finished: &done,
		}, "round 1")
		writeTaskFixture(t, TaskMeta{
			ID: "fam-r2", TaskID: "fam-r1", Again: "fam-r1", Run: "team-fam", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyReadonly, Level: intPtr(2), Workdir: dir, Status: TaskDone,
			Created: done, Finished: &done,
		}, "round 2")

		if _, err := AgainTask("fam-r2", TaskSpec{Autonomy: AutonomyReadonly}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "不能重跑任务") {
			t.Fatalf("AgainTask(fam-r2 with full fam-r1) = %v, want familyRounds autonomy refusal", err)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "p",
			Run: "team-fam", TaskID: "fam-r1", Again: "fam-r2",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "不能重跑任务") {
			t.Fatalf("StartTaskSpec(Again=fam-r2 with full fam-r1) = %v, want familyRounds autonomy refusal", err)
		}
	})

	t.Run("readonly-caller-cannot-supersede-queued-check-of-full-task", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		taskTestScript(t, filepath.Join(dir, "dscc"), "exit 0")
		now := time.Now().UTC()
		done := now.Add(-time.Minute)
		writeTaskFixture(t, TaskMeta{
			ID: "caller-ro-chk", TaskID: "caller-ro-chk", Run: "team-chk", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyReadonly, Level: intPtr(1), Workdir: dir, Status: TaskRunning,
			PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()), Created: now,
		}, "caller")
		writeTaskFixture(t, TaskMeta{
			ID: "ro-base", TaskID: "ro-base", Run: "team-chk", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyReadonly, Level: intPtr(2), Workdir: dir, WriteRoot: dir, Status: TaskDone,
			SessionID: "sess-ro-base", Created: done, Finished: &done,
		}, "ro base")
		// Queued check belonging to the same TaskID family with full autonomy.
		writeTaskFixture(t, TaskMeta{
			ID: "full-queued-chk", TaskID: "ro-base", Run: "team-chk", CLI: "dscc", Engine: "claude",
			Autonomy: AutonomyFull, Level: intPtr(2), Workdir: dir, WriteRoot: dir, Status: TaskDone,
			Created: done.Add(time.Second), Finished: &done,
			CheckSpec: &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
			Check:     &TaskCheck{State: checkRunning, Queued: &done, Command: "true"},
		}, "full check")

		// 1) --again path refuses before cancelSupersededChecks.
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "again",
			Run: "team-chk", TaskID: "ro-base", Again: "ro-base",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "不能重跑任务") {
			t.Fatalf("StartTaskSpec(Again) superseding full queued check = %v, want autonomy refusal", err)
		}
		// 2) Prev continuation path also refuses before cancelSupersededChecks.
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "cont",
			Run: "team-chk", TaskID: "ro-base", Prev: "ro-base", SessionID: "sess-ro-base", Resume: true,
		}, "/bin/false"); err == nil {
			t.Fatal("StartTaskSpec(Prev) unexpectedly succeeded when superseding full queued check")
		}
		got, err := ReadTaskReadOnly("full-queued-chk")
		if err != nil {
			t.Fatal(err)
		}
		if got.Check == nil || !checkQueued(got.Check) {
			t.Fatalf("full-queued-chk check state mutated to %+v, want still queued", got.Check)
		}
	})
}

// Regression for #9: recordTaskParent must reject continuations (send / --again)
// whenever a delegated worker tries to continue a task at or above its own level
// (or an unlevelled task), preventing L2 workers from resetting delegation depth
// to L1/L2 and bypassing the L3 ceiling.
func TestRecordTaskParentL3DelegationCeilingV147(t *testing.T) {
	if isolate(t) {
		return
	}
	intPtr := func(v int) *int { return &v }
	strPtr := func(v string) *string { return &v }

	dir := taskTestEnvironment(t)
	now := time.Now().UTC()
	done := now.Add(-time.Minute)

	// Running L2 worker (this process).
	l2Caller := TaskMeta{
		ID: "l2-worker", TaskID: "l2-worker", Run: "team-l3", CLI: "dscc", Engine: "claude",
		Autonomy: AutonomyFull, Level: intPtr(2), ParentTaskID: strPtr("l1-mgr"),
		Workdir: dir, Status: TaskRunning, PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()),
		Created: now,
	}
	l1Target := TaskMeta{
		ID: "l1-mgr", TaskID: "l1-mgr", Run: "team-l3", CLI: "dscc", Engine: "claude",
		Autonomy: AutonomyFull, Level: intPtr(1), ParentTaskID: strPtr(""),
		Workdir: dir, Status: TaskDone, SessionID: "sess-l1", Created: done, Finished: &done,
	}
	l2Peer := TaskMeta{
		ID: "l2-peer", TaskID: "l2-peer", Run: "team-l3", CLI: "dscc", Engine: "claude",
		Autonomy: AutonomyFull, Level: intPtr(2), ParentTaskID: strPtr("l1-mgr"),
		Workdir: dir, Status: TaskDone, SessionID: "sess-l2", Created: done, Finished: &done,
	}
	nilTarget := TaskMeta{
		ID: "nil-task", TaskID: "nil-task", Run: "team-l3", CLI: "dscc", Engine: "claude",
		Autonomy: AutonomyFull, Level: nil,
		Workdir: dir, Status: TaskDone, SessionID: "sess-nil", Created: done, Finished: &done,
	}
	l3Child := TaskMeta{
		ID: "l3-child", TaskID: "l3-child", Run: "team-l3", CLI: "dscc", Engine: "claude",
		Autonomy: AutonomyFull, Level: intPtr(3), ParentTaskID: strPtr("l2-worker"),
		Workdir: dir, Status: TaskDone, SessionID: "sess-l3", Created: done, Finished: &done,
	}

	all := []TaskMeta{l2Caller, l1Target, l2Peer, nilTarget, l3Child}
	for _, m := range all {
		writeTaskFixture(t, m, "prompt "+m.ID)
	}

	for _, tc := range []struct {
		name   string
		target TaskMeta
		allow  bool
	}{
		{"L2 continuing L1 rejected", l1Target, false},
		{"L2 continuing L2 peer rejected", l2Peer, false},
		{"L2 continuing unlevelled rejected", nilTarget, false},
		{"L2 continuing L3 child allowed", l3Child, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := TaskMeta{Run: tc.target.Run}
			err := recordTaskParent(&next, all, tc.target.ID)
			if tc.allow {
				if err != nil {
					t.Fatalf("recordTaskParent(%s) unexpected error: %v", tc.target.ID, err)
				}
				if next.Level == nil || *next.Level != 3 {
					t.Fatalf("L2 continuing L3 child lost level: %+v", next.Level)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "L3 delegation limit") {
				t.Fatalf("recordTaskParent(%s) = %v, want L3 delegation limit refusal", tc.target.ID, err)
			}
			// Verify both SendTask and AgainTask reject end-to-end as well.
			if _, serr := SendTask(tc.target.ID, "keep going", "/bin/false"); serr == nil || !strings.Contains(serr.Error(), "L3 delegation limit") {
				t.Fatalf("SendTask(%s) = %v, want L3 delegation limit refusal", tc.target.ID, serr)
			}
			if _, aerr := AgainTask(tc.target.ID, TaskSpec{}, "/bin/false"); aerr == nil || !strings.Contains(aerr.Error(), "L3 delegation limit") {
				t.Fatalf("AgainTask(%s) = %v, want L3 delegation limit refusal", tc.target.ID, aerr)
			}
		})
	}
}
