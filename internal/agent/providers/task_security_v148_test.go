package providers

import (
	"encoding/json"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/procid"
)

// spawnFakePTYDProcessForStateDir starts a real process whose kernel executable
// basename is "argo" and whose argv is [".../argo", "ptyd"]. When lockStateDir
// is non-empty, the child inherits an exclusive flock on
// <lockStateDir>/ptyd-v1.sock.lock so paths.LockOwnedBy verifies ownership even
// when XDG_STATE_HOME does not match lockStateDir.
func spawnFakePTYDProcessForStateDir(t *testing.T, xdgStateHome, home, lockStateDir string) int {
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
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "XDG_STATE_HOME=") || strings.HasPrefix(kv, "HOME=") {
			continue
		}
		env = append(env, kv)
	}
	if xdgStateHome != "" {
		env = append(env, "XDG_STATE_HOME="+xdgStateHome)
	}
	if home != "" {
		env = append(env, "HOME="+home)
	}
	cmd.Env = env

	var lockFile *os.File
	if lockStateDir != "" {
		if err := os.MkdirAll(lockStateDir, 0o700); err != nil {
			t.Fatalf("mkdir lockStateDir: %v", err)
		}
		lockPath := filepath.Join(lockStateDir, "ptyd-v1.sock.lock")
		f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			t.Fatalf("open ptyd lock: %v", err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			f.Close()
			t.Fatalf("flock ptyd lock: %v", err)
		}
		lockFile = f
		cmd.ExtraFiles = []*os.File{f}
	}
	if err := cmd.Start(); err != nil {
		if lockFile != nil {
			lockFile.Close()
		}
		t.Fatalf("start fake argo ptyd: %v", err)
	}
	if lockFile != nil {
		_ = lockFile.Close()
	}
	pid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	wantDir := lockStateDir
	if wantDir == "" {
		if xdgStateHome != "" {
			wantDir = filepath.Join(xdgStateHome, "loom")
		} else if home != "" {
			wantDir = filepath.Join(home, ".local", "state", "loom")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if wantDir != "" {
			if isLivePTYDProcessForStateDir(pid, wantDir) {
				return pid
			}
		} else if isLivePTYDProcess(pid) {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("fake argo ptyd (pid %d) never satisfied isLivePTYDProcessForStateDir(%q)", pid, wantDir)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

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
		// topScopedAncestor inside termUnit is trusted only when verified by a
		// live ptyd owning that state dir. Leave terminals empty so recovery
		// still comes strictly from sessions/<run>/runtime.json TerminalID.
		realPTYD := spawnFakePTYDProcessForStateDir(t, realXDG, filepath.Dir(realXDG), realState)
		writePTYDManifestAt(t, realState, realPTYD, []map[string]any{})
		writeSessionFixtureAt(t, realState, model.Manifest{
			Version: 2, ID: runID, Autonomy: AutonomyWorkspace, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999994, ProcessStart: "dead", TerminalID: termID, Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})

		runViaParentShell(t, "recover-rt-ws", realXDG, forgedXDG, termID, realPTYD, true)
	})

	t.Run("forged-xdg-fails-closed-without-authoritative-live-plain-terminal-record", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		realXDG := filepath.Join(dir, "real-xdg-plain")
		realState := filepath.Join(realXDG, "loom")
		forgedXDG := filepath.Join(dir, "forged-xdg-plain")
		forgedState := filepath.Join(forgedXDG, "loom")
		otherXDG := filepath.Join(dir, "other-xdg-plain")
		otherPTYD := spawnFakePTYDProcessForStateDir(t, otherXDG, filepath.Dir(otherXDG), "")
		realPTYD := spawnFakePTYDProcessForStateDir(t, realXDG, filepath.Dir(realXDG), realState)
		const termID = "term-v148-plain"

		// Plant a forged plain-user manifest pointing to a REAL live ptyd PID
		// inside forgedState — must NOT bypass missing authoritative record.
		writePTYDManifestAt(t, forgedState, realPTYD, []map[string]any{
			{"id": termID},
		})
		runViaParentShell(t, "fail-closed-mismatch", realXDG, forgedXDG, termID, realPTYD, false)

		// Live ptyd PID serving a DIFFERENT state dir planted in realState must
		// also fail closed because isLivePTYDProcessForStateDir checks ownership.
		writePTYDManifestAt(t, realState, otherPTYD, []map[string]any{
			{"id": termID},
		})
		runViaParentShell(t, "fail-closed-mismatch", realXDG, forgedXDG, termID, otherPTYD, false)

		// Dead ptyd PID in authoritative state dir still fails closed.
		writePTYDManifestAt(t, realState, 999995, []map[string]any{
			{"id": termID},
		})
		runViaParentShell(t, "fail-closed-mismatch", realXDG, forgedXDG, termID, realPTYD, false)

		// Verified live ptyd PID owning realState + plain user terminal entry
		// (no Agent/EndedAgent) in authoritative state dir permits plain terminal cleanly.
		writePTYDManifestAt(t, realState, realPTYD, []map[string]any{
			{"id": termID},
		})
		runViaParentShell(t, "allow-verified-plain", realXDG, forgedXDG, termID, realPTYD, false)
	})

	t.Run("decoy-autonomy-full-runtime-in-forged-xdg-cannot-hijack-or-bypass-gates", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		realXDG := filepath.Join(dir, "real-xdg-decoy")
		realState := filepath.Join(realXDG, "loom")
		forgedXDG := filepath.Join(dir, "forged-xdg-decoy")
		now := time.Now().UTC()
		exited := now.Add(-time.Second)
		code := 0
		const (
			termID = "term-v148-decoy"
			runID  = "run-v148-decoy-ro"
		)

		// 1) Released readonly Agent in realState: child plants live decoy AutonomyFull
		//    runtime.json at distance 0 (os.Getpid()) and distance 1 (os.Getppid()) inside
		//    forgedXDG — authoritative run-v148-decoy-ro MUST still win in AgentRunFromPeer,
		//    CallerIdentityReadOnly, StartTaskSpec, and TaskRunIdentity.
		writeSessionFixtureAt(t, realState, model.Manifest{
			Version: 2, ID: runID, Autonomy: AutonomyReadonly, CWD: dir, Created: now,
		}, model.Runtime{
			PID: 999991, ProcessStart: "dead", Started: now.Add(-time.Minute), Exited: &exited, ExitCode: &code,
		})
		writePTYDManifestAt(t, realState, os.Getpid(), []map[string]any{
			{"id": termID, "endedAgent": map[string]any{"run": runID, "engine": "claude"}},
		})
		runViaParentShell(t, "decoy-live-runtime-released", realXDG, forgedXDG, termID, 0, false)

		// 2) Unverified plain terminal (no Agent run, no live ptyd plain record in realState):
		//    live decoy AutonomyFull runtime.json at distance 0/1 in forgedXDG MUST NOT
		//    bypass the state-dir mismatch fail-closed gate.
		emptyRealXDG := filepath.Join(dir, "empty-real-xdg-decoy")
		forgedXDG2 := filepath.Join(dir, "forged-xdg-decoy-2")
		runViaParentShell(t, "decoy-live-runtime-mismatch", emptyRealXDG, forgedXDG2, termID, 0, false)

		// 3) Double-forked orphaned process inside argo-term-* with BOTH the orphaned shell
		//    and self carrying forgedXDG containing a live decoy AutonomyFull runtime.json:
		//    MUST fail closed with 孤立终端进程.
		forgedOrphanXDG := filepath.Join(dir, "forged-orphan-xdg")
		outFile := filepath.Join(dir, "orphan-decoy-result.txt")
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		spawn := exec.Command("/bin/sh", "-c",
			`(XDG_STATE_HOME="$1" HOME="$2" /bin/sh -c '"$1" -test.run="^TestTermScopeOrphanDecoyChildV148$" -test.v > "$2.log" 2>&1' sh "$3" "$4" &)`,
			"sh", forgedOrphanXDG, filepath.Join(dir, "forged-orphan-home"), exe, outFile,
		)
		env := make([]string, 0, len(os.Environ())+6)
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
		env = append(env,
			"ARGO_TASK_SEND_PROBE=1",
			"ARGO_V148_ORPHAN_DECOY=1",
			"ARGO_V148_ORPHAN_OUT="+outFile,
			"ARGO_V148_TERM_ID=term-v148-orphan-decoy",
		)
		spawn.Env = env
		if err := spawn.Run(); err != nil {
			t.Fatalf("spawn double-forked orphan decoy child: %v", err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for {
			b, err := os.ReadFile(outFile)
			if err == nil {
				logBytes, _ := os.ReadFile(outFile + ".log")
				if strings.TrimSpace(string(b)) != "ok" {
					t.Fatalf("orphan decoy child failed (%s):\n%s", strings.TrimSpace(string(b)), string(logBytes))
				}
				break
			}
			if time.Now().After(deadline) {
				logBytes, _ := os.ReadFile(outFile + ".log")
				t.Fatalf("orphan decoy child timed out; log:\n%s", string(logBytes))
			}
			time.Sleep(25 * time.Millisecond)
		}
	})

	t.Run("plain-terminal-under-herdr-core-with-custom-xdg-succeeds-when-ptyd-owns-lock", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		hcXDG := filepath.Join(dir, "hc-state", "xdg-state")
		customXDG := filepath.Join(dir, "custom-xdg")
		customState := filepath.Join(customXDG, "loom")
		passwdHome := filepath.Join(dir, "passwd-home-hc")
		unrelatedXDG := filepath.Join(dir, "unrelated-ptyd-xdg")
		const termID = "term-v148-hc-plain"

		// Spawn a fake ptyd whose env points at unrelatedXDG, yet holds the
		// exclusive flock on <customState>/ptyd-v1.sock.lock — proving
		// paths.LockOwnedBy verifies customState ownership directly.
		lockOwnedPTYD := spawnFakePTYDProcessForStateDir(t, unrelatedXDG, filepath.Dir(unrelatedXDG), customState)
		// Also spawn a separate live ptyd that does NOT own customState.
		foreignPTYD := spawnFakePTYDProcessForStateDir(t, unrelatedXDG, filepath.Dir(unrelatedXDG), "")

		// Build a fake `herdr-core` holder executable (basename "herdr-core", argv[1] == "hold")
		// whose own XDG_STATE_HOME is hcXDG (<hcState>/xdg-state), while launching the terminal
		// child with customXDG.
		shPath, err := exec.LookPath("sh")
		if err != nil {
			t.Fatal(err)
		}
		shBytes, err := os.ReadFile(shPath)
		if err != nil {
			t.Fatal(err)
		}
		hcBinDir := t.TempDir()
		fakeHC := filepath.Join(hcBinDir, "herdr-core")
		if err := os.WriteFile(fakeHC, shBytes, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(hcBinDir, "hold"), []byte(
			`XDG_STATE_HOME="$1" HOME="$2" "$3" -test.run='^TestTermScopeForgedXDGChildV148$' -test.v`+"\n",
		), 0o600); err != nil {
			t.Fatal(err)
		}

		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		runViaHerdrCore := func(mode string) {
			t.Helper()
			cmd := exec.Command(fakeHC, "hold", customXDG, filepath.Dir(customXDG), exe)
			cmd.Dir = hcBinDir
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
			env = append(env,
				"ARGO_TASK_SEND_PROBE=1",
				"XDG_STATE_HOME="+hcXDG,
				"HOME="+filepath.Dir(hcXDG),
				"ARGO_V148_MODE="+mode,
				"ARGO_V148_TERM_ID="+termID,
				"ARGO_V148_PASSWD_HOME="+passwdHome,
			)
			cmd.Env = env
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("herdr-core mode %q failed: %v\n%s", mode, err, string(out))
			}
		}

		// 1) Real ptyd owns <customState>/ptyd-v1.sock.lock and lists termID as plain -> succeeds cleanly!
		writePTYDManifestAt(t, customState, lockOwnedPTYD, []map[string]any{
			{"id": termID},
		})
		runViaHerdrCore("herdr-core-allow-plain")

		// 2) Foreign ptyd (does NOT hold customState lock or env) -> fails closed even with decoy runtime.json!
		writePTYDManifestAt(t, customState, foreignPTYD, []map[string]any{
			{"id": termID},
		})
		runViaHerdrCore("herdr-core-reject-foreign-ptyd")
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

		// 2) Live plain-user record in passwdState owned by real ptyd -> allowed.
		fakePTYD := spawnFakePTYDProcessForStateDir(t, "", passwdHome, passwdState)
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

	case "decoy-live-runtime-released":
		const runID = "run-v148-decoy-ro"
		now := time.Now().UTC()
		// Plant live decoy AutonomyFull runtime.json at ancestor distance 0 (self)
		// and distance 1 (parent shell) inside the forged XDG_STATE_HOME.
		if err := store.Create(model.Manifest{
			Version: 2, ID: "run-decoy-self-full", Autonomy: AutonomyFull, CWD: t.TempDir(), Created: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-decoy-self-full", "runtime.json", model.Runtime{
			PID: os.Getpid(), ProcessStart: procid.Start(os.Getpid()), TerminalID: termID, Started: now.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Create(model.Manifest{
			Version: 2, ID: "run-decoy-parent-full", Autonomy: AutonomyFull, CWD: t.TempDir(), Created: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-decoy-parent-full", "runtime.json", model.Runtime{
			PID: os.Getppid(), ProcessStart: procid.Start(os.Getppid()), TerminalID: termID, Started: now.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if got, err := AgentRunFromPeer(os.Getpid()); err != nil || got != runID {
			t.Fatalf("AgentRunFromPeer hijacked by decoy = (%q, %v), want (%q, nil)", got, err, runID)
		}
		id, err := CallerIdentityReadOnly()
		if err != nil {
			t.Fatalf("CallerIdentityReadOnly: %v", err)
		}
		if id.RunID != runID || id.Limit != AutonomyReadonly || id.From != runID || !id.FromAgent {
			t.Fatalf("CallerIdentityReadOnly hijacked by decoy = %+v, want RunID=%s Limit=readonly FromAgent=true", id, runID)
		}
		if _, err := StartTaskSpec(TaskSpec{
			CLI: "dscc", Autonomy: AutonomyFull, Name: "esc-decoy", Workdir: t.TempDir(), Prompt: "p",
		}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 readonly）") {
			t.Fatalf("StartTaskSpec escalation bypassed via decoy: %v", err)
		}
		if _, err := TaskRunIdentity(os.Getpid(), "run-decoy-self-full", ""); err == nil {
			t.Fatal("TaskRunIdentity allowed decoy run under forged XDG_STATE_HOME")
		}
		if got, err := TaskRunIdentity(os.Getpid(), runID, ""); err != nil || got != runID {
			t.Fatalf("TaskRunIdentity(own team) = (%q, %v), want (%q, nil)", got, err, runID)
		}

	case "decoy-live-runtime-mismatch":
		now := time.Now().UTC()
		if err := store.Create(model.Manifest{
			Version: 2, ID: "run-decoy-mismatch-full", Autonomy: AutonomyFull, CWD: t.TempDir(), Created: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-decoy-mismatch-full", "runtime.json", model.Runtime{
			PID: os.Getpid(), ProcessStart: procid.Start(os.Getpid()), TerminalID: termID, Started: now.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if id, err := CallerIdentityReadOnly(); err == nil || !strings.Contains(err.Error(), "状态目录与终端服务不一致") {
			t.Fatalf("decoy runtime.json bypassed state-dir mismatch: (%+v, %v)", id, err)
		}
		if run, err := AgentRunFromPeer(os.Getpid()); err == nil {
			t.Fatalf("AgentRunFromPeer bypassed mismatch via decoy: %q", run)
		}
		if run, err := TaskRunIdentity(os.Getpid(), "run-decoy-mismatch-full", ""); err == nil {
			t.Fatalf("TaskRunIdentity bypassed mismatch via decoy: %q", run)
		}

	case "herdr-core-allow-plain", "herdr-core-reject-foreign-ptyd":
		passwdHome := os.Getenv("ARGO_V148_PASSWD_HOME")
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

		anc, err := callerAncestors(os.Getpid())
		if err != nil || len(anc) < 2 {
			t.Fatalf("callerAncestors under herdr-core: %+v (%v)", anc, err)
		}
		if !isHerdrCoreProcess(anc[1]) {
			t.Fatalf("expected parent %+v to satisfy isHerdrCoreProcess", anc[1])
		}
		ancDirs, _, scopeParentReadable := termScopeAuthoritativeStateDirs(anc, unit)
		if scopeParentReadable || len(ancDirs) != 0 {
			t.Fatalf("herdr-core holder must not be treated as ptyd authoritative dir: scopeParentReadable=%v ancDirs=%v", scopeParentReadable, ancDirs)
		}

		if mode == "herdr-core-allow-plain" {
			id, err := CallerIdentityReadOnly()
			if err != nil {
				t.Fatalf("plain terminal under herdr-core with custom XDG + lock-owned ptyd errored: %v", err)
			}
			if id.RunID != "" || id.Limit != "" || id.TaskID != "" {
				t.Fatalf("plain terminal under herdr-core unexpectedly affiliated: %+v", id)
			}
			return
		}
		// Plant a decoy AutonomyFull runtime.json as well: foreign ptyd must still fail closed.
		now := time.Now().UTC()
		if err := store.Create(model.Manifest{
			Version: 2, ID: "run-decoy-hc-full", Autonomy: AutonomyFull, CWD: t.TempDir(), Created: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.Write("run-decoy-hc-full", "runtime.json", model.Runtime{
			PID: os.Getpid(), ProcessStart: procid.Start(os.Getpid()), TerminalID: termID, Started: now.Add(-time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		if id, err := CallerIdentityReadOnly(); err == nil {
			t.Fatalf("foreign ptyd under herdr-core with decoy runtime.json bypassed fail-closed check: %+v", id)
		}

	default:
		t.Fatalf("unknown ARGO_V148_MODE %q", mode)
	}
}

func TestTermScopeOrphanDecoyChildV148(t *testing.T) {
	if os.Getenv("ARGO_V148_ORPHAN_DECOY") != "1" {
		return
	}
	outFile := os.Getenv("ARGO_V148_ORPHAN_OUT")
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
	termID := os.Getenv("ARGO_V148_TERM_ID")
	unit := "argo-term-" + termID + ".scope"

	deadline := time.Now().Add(3 * time.Second)
	var anc []procid.Info
	for {
		var err error
		anc, err = callerAncestors(os.Getpid())
		if err == nil && len(anc) >= 2 && (anc[1].PPID <= 1 || (len(anc) >= 3 && isSystemdUserManager(anc[2]))) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphan decoy shell not reparented: anc=%+v err=%v", anc, err)
		}
		time.Sleep(15 * time.Millisecond)
	}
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

	// Plant live decoy AutonomyFull runtime.json inside the forged XDG_STATE_HOME
	// shared by both the orphaned shell and self.
	now := time.Now().UTC()
	if err := store.Create(model.Manifest{
		Version: 2, ID: "run-decoy-orphan-self-full", Autonomy: AutonomyFull, CWD: t.TempDir(), Created: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("run-decoy-orphan-self-full", "runtime.json", model.Runtime{
		PID: os.Getpid(), ProcessStart: procid.Start(os.Getpid()), TerminalID: termID, Started: now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(model.Manifest{
		Version: 2, ID: "run-decoy-orphan-parent-full", Autonomy: AutonomyFull, CWD: t.TempDir(), Created: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("run-decoy-orphan-parent-full", "runtime.json", model.Runtime{
		PID: anc[1].PID, ProcessStart: anc[1].Start, TerminalID: termID, Started: now.Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	if id, err := CallerIdentityReadOnly(); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
		t.Fatalf("double-forked orphan decoy bypassed CallerIdentityReadOnly: (%+v, %v)", id, err)
	}
	if run, err := AgentRunFromPeer(os.Getpid()); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
		t.Fatalf("double-forked orphan decoy bypassed AgentRunFromPeer: (%q, %v)", run, err)
	}
	if run, err := TaskRunIdentity(os.Getpid(), "run-decoy-orphan-self-full", ""); err == nil || !strings.Contains(err.Error(), "孤立终端进程") {
		t.Fatalf("double-forked orphan decoy bypassed TaskRunIdentity: (%q, %v)", run, err)
	}
	writeResult("ok")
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
