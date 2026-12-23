package ptyd

import (
	"encoding/json"
	"errors"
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
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/peercred"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

// Regressions for v1.0.146 Bug #1 (released EndedAgent terminals) & Bug #3
// (stopped/backgrounded/reparented/ancestor unmanaged Agent CLIs) in ptyd.
func TestV146ReleasedEndedAgentAndNonForegroundUnmanagedAgentHardening(t *testing.T) {
	if testisolate.Run(t) {
		return
	}
	home := shortTemp(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("LOOM_TASK_ID", "")

	socket := filepath.Join(home, "state", SocketName)
	s := NewServer()
	s.loginArgv = []string{"/bin/sh", "-l"}
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)

	selfPID := os.Getpid()
	selfStart := procid.Start(selfPID)
	selfPeer := peercred.Process{PID: selfPID, Start: selfStart}

	peerScopeMembersMu.Lock()
	origScope := peerScopeMembers
	peerScopeMembersMu.Unlock()
	restoreScope := func() {
		peerScopeMembersMu.Lock()
		peerScopeMembers = origScope
		peerScopeMembersMu.Unlock()
	}
	t.Cleanup(restoreScope)

	setMockScope := func(unit string, pids ...int) {
		peerScopeMembersMu.Lock()
		if unit == "" {
			peerScopeMembers = func(pid int) (string, []int, error) {
				return "", nil, errors.New("no systemd scope")
			}
		} else {
			members := append([]int(nil), pids...)
			peerScopeMembers = func(pid int) (string, []int, error) {
				if len(members) == 0 {
					return unit, []int{pid}, nil
				}
				return unit, members, nil
			}
		}
		peerScopeMembersMu.Unlock()
	}

	shellCmd := []string{"/bin/sh"}
	if bashBin, err := exec.LookPath("bash"); err == nil {
		shellCmd = []string{bashBin, "--norc", "--noprofile", "-i"}
	}

	// Seed AutonomyFull and AutonomyReadonly manifests.
	runFull := "run-v146-ptyd-full"
	runRO := "run-v146-ptyd-ro"
	for _, tc := range []struct{ run, level string }{
		{runFull, providers.AutonomyFull},
		{runRO, providers.AutonomyReadonly},
	} {
		if err := store.Create(model.Manifest{
			Version: 1, ID: tc.run, Created: time.Now().UTC(), CWD: home,
			WorkspaceID: "ws-1", LaunchID: "launch-" + tc.run, Autonomy: tc.level,
			Profile: model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// --- Bug #1: Live released Agent terminals (Alive=true, Agent=nil, EndedAgent!=nil) ---
	// 1a. Released AutonomyFull Agent terminal MUST NOT pass checkDetachShutdownPeer via
	//     either argo-term-* scope or non-cgroup process tree.
	releasedFull, err := s.create(CreateSpec{
		WS: "ws-1", CWD: home, Command: shellCmd,
		EndedAgent: json.RawMessage(`{"run":"` + runFull + `","launch":"launch-` + runFull + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	fullChildPID, fullChildStart := spawnChildInTerminal(t, releasedFull)
	setMockScope("argo-term-" + releasedFull.meta.ID + ".scope")
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("released AutonomyFull EndedAgent terminal scope passed checkDetachShutdownPeer")
	}
	helloRelFull, respsRelFull := exchangeViaHandle(t, s, selfPeer, Request{Op: "detach-shutdown"})
	if !helloRelFull.OK || len(respsRelFull) != 1 || respsRelFull[0].OK {
		t.Fatalf("released AutonomyFull EndedAgent terminal scope allowed detach-shutdown: hello=%+v resps=%+v", helloRelFull, respsRelFull)
	}
	setMockScope("")
	if !s.isPeerInLiveAgentTerminal(fullChildPID) {
		t.Fatal("isPeerInLiveAgentTerminal returned false for child of released AutonomyFull EndedAgent terminal")
	}
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: fullChildPID, Start: fullChildStart}); err == nil {
		t.Fatal("child of released AutonomyFull EndedAgent terminal passed checkDetachShutdownPeer")
	}

	// 1b. Released AutonomyReadonly Agent terminal MUST be rejected by peerGate (hello)
	//     AND checkDetachShutdownPeer on BOTH cgroup scope AND non-cgroup process tree.
	releasedRO, err := s.create(CreateSpec{
		WS: "ws-1", CWD: home, Command: shellCmd,
		EndedAgent: json.RawMessage(`{"run":"` + runRO + `","launch":"launch-` + runRO + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	roChildPID, roChildStart := spawnChildInTerminal(t, releasedRO)
	setMockScope("argo-term-" + releasedRO.meta.ID + ".scope")
	if hello, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"}); hello.OK || !strings.Contains(hello.Error, runRO) {
		t.Fatalf("released AutonomyReadonly scope admitted at hello: %+v", hello)
	}
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("released AutonomyReadonly scope passed checkDetachShutdownPeer")
	}
	setMockScope("")
	if hello, _ := exchangeViaHandle(t, s, peercred.Process{PID: roChildPID, Start: roChildStart}, Request{Op: "list"}); hello.OK || !strings.Contains(hello.Error, runRO) {
		t.Fatalf("non-cgroup child of released AutonomyReadonly terminal admitted at hello: %+v", hello)
	}
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: roChildPID, Start: roChildStart}); err == nil {
		t.Fatal("non-cgroup child of released AutonomyReadonly terminal passed checkDetachShutdownPeer")
	}

	// 1c. Real release-agent transition on a live AutonomyFull Agent terminal immediately
	//     blocks subsequent detach-shutdown via scope and process tree.
	liveToRelease, err := s.create(CreateSpec{
		WS: "ws-1", CWD: home, Command: []string{"/bin/sleep", "60"},
		Agent: json.RawMessage(`{"run":"` + runFull + `","launch":"launch-` + runFull + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	setMockScope("")
	relResp := s.releaseAgent(Request{Op: "release-agent", ID: liveToRelease.meta.ID}, peercred.Process{PID: liveToRelease.meta.PID, Start: liveToRelease.shellStart})
	if !relResp.OK {
		t.Fatalf("releaseAgent failed: %+v", relResp)
	}
	setMockScope("argo-term-" + liveToRelease.meta.ID + ".scope")
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("post-releaseAgent terminal scope passed checkDetachShutdownPeer")
	}
	setMockScope("")
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: liveToRelease.meta.PID, Start: liveToRelease.shellStart}); err == nil {
		t.Fatal("post-releaseAgent terminal process passed checkDetachShutdownPeer")
	}

	// --- Bug #3: Backgrounded, stopped (SIGSTOP), scope-member, and ancestor unmanaged Agents ---
	binDir := shortTemp(t)
	fakeClaude := filepath.Join(binDir, "claude")
	if err := os.Symlink("/bin/sleep", fakeClaude); err != nil {
		t.Fatal(err)
	}
	fakeCodex := filepath.Join(binDir, "codex")
	if err := os.Symlink("/bin/sleep", fakeCodex); err != nil {
		t.Fatal(err)
	}

	// 3a. Backgrounded `claude 60 &` inside a plain terminal (NOT foreground TPGID!).
	bgTerm, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: shellCmd})
	if err != nil {
		t.Fatal(err)
	}
	bgPidFile := filepath.Join(binDir, "ptyd-bg-claude.pid")
	if err := bgTerm.input([]byte(fmt.Sprintf("%s 60 >/dev/null 2>&1 & echo $! > %s\n", fakeClaude, bgPidFile))); err != nil {
		t.Fatal(err)
	}
	var bgPID int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(bgPidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 1 {
				if st, ok := procid.StatMeta(p); ok && !st.Zombie {
					if eng, aok := providers.AnyAgentProcessInPIDs([]int{p}); aok && eng == "claude" {
						if fgEng, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(bgTerm.meta.PID)); fgEng == "" {
							bgPID = p
							break
						}
					}
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if bgPID <= 1 {
		t.Fatalf("timed out waiting for backgrounded non-foreground claude in %s", bgTerm.meta.ID)
	}
	t.Cleanup(func() { _ = syscall.Kill(bgPID, syscall.SIGKILL) })

	// Prove foreground-only detection missed it while tree detection catches it!
	if eng, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(bgTerm.meta.PID)); eng != "" {
		t.Fatalf("expected backgrounded claude outside foreground job, got fg=%q", eng)
	}
	setMockScope("argo-term-" + bgTerm.meta.ID + ".scope")
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("backgrounded unmanaged claude terminal scope passed checkDetachShutdownPeer")
	}
	setMockScope("")
	if !s.isPeerInLiveAgentTerminal(bgTerm.meta.PID) {
		t.Fatal("isPeerInLiveAgentTerminal returned false for terminal with backgrounded claude")
	}
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: bgTerm.meta.PID, Start: bgTerm.shellStart}); err == nil {
		t.Fatal("terminal with backgrounded unmanaged claude passed checkDetachShutdownPeer")
	}

	// 3b. Stopped (SIGSTOP) `codex` inside a plain terminal (NOT foreground TPGID!).
	stopTerm, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: shellCmd})
	if err != nil {
		t.Fatal(err)
	}
	stopPidFile := filepath.Join(binDir, "ptyd-stop-codex.pid")
	if err := stopTerm.input([]byte(fmt.Sprintf("%s 60 >/dev/null 2>&1 & echo $! > %s\n", fakeCodex, stopPidFile))); err != nil {
		t.Fatal(err)
	}
	var stopPID int
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(stopPidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 1 {
				if st, ok := procid.StatMeta(p); ok && !st.Zombie {
					if eng, aok := providers.AnyAgentProcessInPIDs([]int{p}); aok && eng == "codex" {
						stopPID = p
						break
					}
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if stopPID <= 1 {
		t.Fatalf("timed out waiting for codex process in %s", stopTerm.meta.ID)
	}
	if err := syscall.Kill(stopPID, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP codex: %v", err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(stopPID, syscall.SIGCONT)
		_ = syscall.Kill(stopPID, syscall.SIGKILL)
	})
	setMockScope("argo-term-" + stopTerm.meta.ID + ".scope")
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("stopped unmanaged codex terminal scope passed checkDetachShutdownPeer")
	}
	setMockScope("")
	if !s.isPeerInLiveAgentTerminal(stopTerm.meta.PID) {
		t.Fatal("isPeerInLiveAgentTerminal returned false for terminal with stopped codex")
	}
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: stopTerm.meta.PID, Start: stopTerm.shellStart}); err == nil {
		t.Fatal("terminal with stopped unmanaged codex passed checkDetachShutdownPeer")
	}

	// 3c. Reparented external/detached fake `claude` outside any ptyd terminal spawning a child:
	//     PeerDescendsFromAgentCLI rejects detach-shutdown, and passing the fake claude PID
	//     in scope memberPIDs also rejects a plain terminal scope!
	extWrapper := filepath.Join(binDir, "claude-ext")
	_ = os.Remove(extWrapper)
	extDir := shortTemp(t)
	extClaude := filepath.Join(extDir, "claude")
	extChildPidFile := filepath.Join(extDir, "ext-child.pid")
	if err := os.WriteFile(extClaude, []byte("#!/bin/sh\nsleep 60 &\necho $! > \"$1\"\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	extCmd := exec.Command(extClaude, extChildPidFile)
	extCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := extCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-extCmd.Process.Pid, syscall.SIGKILL)
		_ = extCmd.Process.Kill()
		_ = extCmd.Wait()
	})
	var extChildPID int
	var extChildStart string
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(extChildPidFile); rerr == nil {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && p > 1 {
				if st, ok := procid.StatMeta(p); ok && !st.Zombie && st.Start != "" {
					extChildPID, extChildStart = p, st.Start
					break
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if extChildPID <= 1 {
		t.Fatal("timed out waiting for external claude child process")
	}
	setMockScope("")
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: extChildPID, Start: extChildStart}); err == nil {
		t.Fatal("child of external/detached unmanaged claude passed checkDetachShutdownPeer")
	}

	// Plain live user terminal remains allowed, unless a reparented claude sits in its scope memberPIDs.
	plainTerm, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: shellCmd})
	if err != nil {
		t.Fatal(err)
	}
	setMockScope("argo-term-"+plainTerm.meta.ID+".scope", selfPID)
	if err := s.checkDetachShutdownPeer(selfPeer); err != nil {
		t.Fatalf("clean plain user terminal scope rejected by checkDetachShutdownPeer: %v", err)
	}
	setMockScope("argo-term-"+plainTerm.meta.ID+".scope", selfPID, extCmd.Process.Pid)
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("plain terminal scope containing reparented claude memberPID passed checkDetachShutdownPeer")
	}
}
