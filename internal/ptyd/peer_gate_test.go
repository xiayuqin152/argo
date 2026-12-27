package ptyd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

func exchangeViaHandle(t *testing.T, s *Server, peer peercred.Process, reqs ...Request) (helloResp Response, resps []Response) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handle(serverConn, peer)
	}()
	t.Cleanup(func() {
		clientConn.Close()
		serverConn.Close()
		<-done
	})

	if err := WriteJSON(clientConn, Request{Op: "hello", Version: Version}); err != nil {
		t.Fatalf("write hello: %v", err)
	}
	if err := readJSON(clientConn, &helloResp); err != nil {
		t.Fatalf("read hello: %v", err)
	}
	if !helloResp.OK {
		return helloResp, nil
	}
	for _, req := range reqs {
		if err := WriteJSON(clientConn, req); err != nil {
			t.Fatalf("write %s: %v", req.Op, err)
		}
		var resp Response
		if err := readJSON(clientConn, &resp); err != nil {
			t.Fatalf("read %s: %v", req.Op, err)
		}
		resps = append(resps, resp)
	}
	clientConn.Close()
	<-done
	return helloResp, resps
}

func TestInteractiveAgentAutonomyCapBlocksNonWrapperPeersAtHello(t *testing.T) {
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
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)

	selfPID := os.Getpid()
	selfStart := procid.Start(selfPID)
	selfPeer := peercred.Process{PID: selfPID, Start: selfStart}

	// 1. Peer matched via AgentRunFromPeerReadOnly (runtime.json on an interactive run)
	// against a real separate ptyd daemon subprocess (matching production SO_PEERCRED).
	daemonClient, _ := startDaemon(t)
	for _, level := range []string{providers.AutonomyReadonly, providers.AutonomyWorkspace, providers.AutonomyShell, providers.AutonomyFull} {
		runID := "run-peer-" + level
		launchID := "launch-" + level
		m := model.Manifest{
			Version:     1,
			ID:          runID,
			Created:     time.Now().UTC(),
			CWD:         home,
			WorkspaceID: "ws-1",
			LaunchID:    launchID,
			Autonomy:    level,
			Profile:     model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := store.Write(runID, "runtime.json", model.Runtime{
			LaunchID:     launchID,
			PID:          selfPID,
			ProcessStart: selfStart,
			Started:      time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		_, err := daemonClient.List()
		if level == providers.AutonomyFull {
			if err != nil {
				t.Fatalf("AutonomyFull peer list failed: %v", err)
			}
		} else if err == nil || !strings.Contains(err.Error(), runID) {
			t.Fatalf("Autonomy %s peer was not rejected at hello: %v", level, err)
		}
		// Mark exited so subsequent loop iterations only see their own active run.
		now := time.Now().UTC()
		if err := store.Write(runID, "runtime.json", model.Runtime{
			LaunchID:     launchID,
			PID:          selfPID,
			ProcessStart: selfStart,
			Started:      now,
			Exited:       &now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Peer inside argo-term-<id>.scope belonging to a restricted Agent terminal is rejected at hello.
	scopeRun := "run-scope-ws"
	if err := store.Create(model.Manifest{
		Version:     1,
		ID:          scopeRun,
		Created:     time.Now().UTC(),
		CWD:         home,
		WorkspaceID: "ws-1",
		LaunchID:    "launch-scope",
		Autonomy:    providers.AutonomyWorkspace,
		Profile:     model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	agentTerm, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sh"},
		Agent:   json.RawMessage(`{"run":"` + scopeRun + `","launch":"launch-scope","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Non-wrapper child spawned inside the live Agent terminal is rejected by process-tree check too.
	childPID, childStart := spawnChildInTerminal(t, agentTerm)
	helloChild, _ := exchangeViaHandle(t, s, peercred.Process{PID: childPID, Start: childStart})
	if helloChild.OK || !strings.Contains(helloChild.Error, scopeRun) {
		t.Fatalf("restricted agent child admitted at hello: %+v", helloChild)
	}

	// Reparented peer sharing argo-term-<id>.scope is rejected at hello.
	peerScopeMembersMu.Lock()
	origScope := peerScopeMembers
	peerScopeMembers = func(pid int) (string, []int, error) {
		return "argo-term-" + agentTerm.meta.ID + ".scope", []int{pid}, nil
	}
	peerScopeMembersMu.Unlock()
	t.Cleanup(func() {
		peerScopeMembersMu.Lock()
		peerScopeMembers = origScope
		peerScopeMembersMu.Unlock()
	})
	helloScope, _ := exchangeViaHandle(t, s, selfPeer)
	if helloScope.OK || !strings.Contains(helloScope.Error, scopeRun) {
		t.Fatalf("reparented peer in restricted agent term scope admitted at hello: %+v", helloScope)
	}

	// 3. Corrupt manifest of a matched Agent terminal fails closed at hello.
	dir, err := store.Dir(scopeRun)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	helloCorrupt, _ := exchangeViaHandle(t, s, selfPeer)
	if helloCorrupt.OK {
		t.Fatalf("corrupt manifest admitted at hello: %+v", helloCorrupt)
	}
}

func TestInteractiveAgentOwnWrapperRestrictedLifecycleMode(t *testing.T) {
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

	// Regular managed terminal with AutonomyReadonly.
	runReg := "run-wrapper-reg"
	if err := store.Create(model.Manifest{
		Version:     1,
		ID:          runReg,
		Created:     time.Now().UTC(),
		CWD:         home,
		WorkspaceID: "ws-1",
		LaunchID:    "launch-reg",
		Autonomy:    providers.AutonomyReadonly,
		Profile:     model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	regTerm, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sleep", "60"},
		Agent:   json.RawMessage(`{"run":"` + runReg + `","launch":"launch-reg","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	otherTerm, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sleep", "60"},
	})
	if err != nil {
		t.Fatal(err)
	}

	wrapperPeer := peercred.Process{PID: regTerm.meta.PID, Start: regTerm.shellStart}

	// All non-lifecycle ops MUST be rejected in wrapper-restricted mode.
	blockedOps := []Request{
		{Op: "list"},
		{Op: "get", ID: otherTerm.meta.ID},
		{Op: "screen", ID: otherTerm.meta.ID},
		{Op: "search", Query: "x"},
		{Op: "create", Spec: &CreateSpec{WS: "ws-1", CWD: home, Command: []string{"/bin/sh"}}},
		{Op: "create-await-viewer", Spec: &CreateSpec{WS: "ws-1", CWD: home, Command: []string{"/bin/sh"}}},
		{Op: "attach", ID: otherTerm.meta.ID},
		{Op: "attach-agent", ID: otherTerm.meta.ID},
		{Op: "input", ID: otherTerm.meta.ID, Data: []byte("echo hi\n")},
		{Op: "input-agent", ID: regTerm.meta.ID, Run: runReg, Launch: "launch-reg", Data: []byte("x")},
		{Op: "kill", ID: otherTerm.meta.ID},
		{Op: "kill-verified", ID: otherTerm.meta.ID, PID: otherTerm.meta.PID, Start: otherTerm.shellStart},
		{Op: "subscribe"},
		{Op: "resize", ID: regTerm.meta.ID, Cols: 100, Rows: 30},
		{Op: "repaint", ID: regTerm.meta.ID},
		{Op: "rename", ID: regTerm.meta.ID, Title: "hijacked"},
		{Op: "file-grant", ID: regTerm.meta.ID},
		{Op: "detach-shutdown"},
	}
	hello, resps := exchangeViaHandle(t, s, wrapperPeer, blockedOps...)
	if !hello.OK {
		t.Fatalf("own wrapper hello rejected: %+v", hello)
	}
	for i, resp := range resps {
		if resp.OK || !strings.Contains(resp.Error, "自生命周期操作") {
			t.Fatalf("blocked op %q was not rejected in wrapper-restricted mode: %+v", blockedOps[i].Op, resp)
		}
	}

	// Self-lifecycle release-agent on ANOTHER terminal fails identity check; on OWN terminal succeeds.
	hello2, relResps := exchangeViaHandle(t, s, wrapperPeer,
		Request{Op: "release-agent", ID: otherTerm.meta.ID},
		Request{Op: "release-agent", ID: regTerm.meta.ID},
	)
	if !hello2.OK {
		t.Fatalf("own wrapper release hello rejected: %+v", hello2)
	}
	if relResps[0].OK {
		t.Fatalf("wrapper released another terminal: %+v", relResps[0])
	}
	if !relResps[1].OK || len(relResps[1].Command) == 0 {
		t.Fatalf("wrapper release-agent on own terminal failed: %+v", relResps[1])
	}

	// In-place Agent wrapper (t.agentOwnerPID / t.agentOwnerStart) with AutonomyWorkspace:
	// non-lifecycle ops rejected, detach-agent on own terminal succeeds!
	runIP := "run-wrapper-ip"
	if err := store.Create(model.Manifest{
		Version:     1,
		ID:          runIP,
		Created:     time.Now().UTC(),
		CWD:         home,
		WorkspaceID: "ws-1",
		LaunchID:    "launch-ip",
		InPlace:     true,
		Autonomy:    providers.AutonomyWorkspace,
		Profile:     model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	ipTerm, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerPID, ownerStart := spawnChildInTerminal(t, ipTerm)
	selfPeer := peercred.Process{PID: os.Getpid(), Start: procid.Start(os.Getpid())}
	ipMeta := json.RawMessage(`{"run":"` + runIP + `","launch":"launch-ip","engine":"claude"}`)
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: ipTerm.meta.ID, Run: runIP, Launch: "launch-ip",
		PID: ownerPID, Start: ownerStart, Agent: ipMeta,
	}, selfPeer); !resp.OK {
		t.Fatalf("attachAgent for in-place wrapper test failed: %+v", resp)
	}

	ownerPeer := peercred.Process{PID: ownerPID, Start: ownerStart}
	// Mirror argo _agent teardown: runtime.json already carries Exited != nil
	// before DetachAgent connects to ptyd.
	exitedNow := time.Now().UTC()
	if err := store.Write(runIP, "runtime.json", model.Runtime{
		LaunchID:     "launch-ip",
		PID:          ownerPID,
		ProcessStart: ownerStart,
		Started:      exitedNow.Add(-time.Second),
		Exited:       &exitedNow,
	}); err != nil {
		t.Fatal(err)
	}
	helloIP, ipResps := exchangeViaHandle(t, s, ownerPeer,
		Request{Op: "list"},
		Request{Op: "detach-shutdown"},
		Request{Op: "detach-agent", ID: ipTerm.meta.ID, Run: runIP, Launch: "launch-ip"},
	)
	if !helloIP.OK {
		t.Fatalf("in-place wrapper hello rejected: %+v", helloIP)
	}
	if ipResps[0].OK || ipResps[1].OK {
		t.Fatalf("in-place wrapper allowed non-lifecycle ops: %+v", ipResps[:2])
	}
	if !ipResps[2].OK {
		t.Fatalf("in-place wrapper detach-agent failed: %+v", ipResps[2])
	}

	// Viewer lifecycle ops (viewer-started) are permitted for the terminal's own wrapper.
	runViewer := "run-wrapper-viewer"
	if err := store.Create(model.Manifest{
		Version:     1,
		ID:          runViewer,
		Created:     time.Now().UTC(),
		CWD:         home,
		WorkspaceID: "ws-1",
		LaunchID:    "launch-viewer",
		Autonomy:    providers.AutonomyShell,
		Profile:     model.Profile{Name: "Codex", Engine: "codex", Command: "codex"},
	}); err != nil {
		t.Fatal(err)
	}
	child := exec.Command("/bin/sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	vPeer := peercred.Process{PID: child.Process.Pid, Start: procid.Start(child.Process.Pid)}
	vTerm := &terminal{
		server:     s,
		meta:       Info{ID: "t-viewer-cap", PID: vPeer.PID, Agent: json.RawMessage(`{"run":"` + runViewer + `","launch":"launch-viewer","engine":"codex"}`), Alive: true, Created: time.Now().UTC().Add(-time.Second), AwaitingViewer: true, ViewerDeadline: time.Now().UTC().Add(time.Minute)},
		shellStart: vPeer.Start,
		viewer:     &viewerLaunch{run: runViewer, launch: "launch-viewer", start: vPeer.Start, released: true},
		clients:    map[*client]struct{}{},
		replay:     newRing(ReplaySize),
	}
	vTerm.cond = sync.NewCond(&vTerm.mu)
	s.mu.Lock()
	s.terms[vTerm.meta.ID] = vTerm
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		delete(s.terms, vTerm.meta.ID)
		s.mu.Unlock()
	})
	helloV, vResps := exchangeViaHandle(t, s, vPeer,
		Request{Op: "input", ID: otherTerm.meta.ID, Data: []byte("no")},
		Request{Op: "viewer-started", ID: vTerm.meta.ID, Run: runViewer, Launch: "launch-viewer", At: time.Now().UTC()},
	)
	if !helloV.OK {
		t.Fatalf("viewer wrapper hello rejected: %+v", helloV)
	}
	if vResps[0].OK {
		t.Fatalf("viewer wrapper allowed input: %+v", vResps[0])
	}
	if !vResps[1].OK {
		t.Fatalf("viewer wrapper viewer-started failed: %+v", vResps[1])
	}
}

func TestDetachShutdownOperatorPeerGate(t *testing.T) {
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
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	servedDone := make(chan struct{})
	go func() {
		defer close(servedDone)
		_ = s.Serve()
	}()
	t.Cleanup(func() {
		s.Close()
		<-servedDone
	})

	selfPID := os.Getpid()
	selfStart := procid.Start(selfPID)
	selfPeer := peercred.Process{PID: selfPID, Start: selfStart}
	c := &Client{Socket: socket}

	// Create one plain terminal and one AutonomyFull Agent terminal.
	plainTerm, err := c.Create(CreateSpec{WS: "ws-1", CWD: home, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	runFull := "run-detach-full"
	if err := store.Create(model.Manifest{
		Version:     1,
		ID:          runFull,
		Created:     time.Now().UTC(),
		CWD:         home,
		WorkspaceID: "ws-1",
		LaunchID:    "launch-full",
		Autonomy:    providers.AutonomyFull,
		Profile:     model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	agentTerm, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sh"},
		Agent:   json.RawMessage(`{"run":"` + runFull + `","launch":"launch-full","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	assertServerAlive := func(where string) {
		t.Helper()
		if _, err := c.List(); err != nil {
			t.Fatalf("server stopped unexpectedly after %s: %v", where, err)
		}
	}

	// 1. AutonomyFull background task MUST NOT shut down ptyd.
	tdir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	fullTaskDir := filepath.Join(tdir, "task-full-detach")
	if err := os.MkdirAll(fullTaskDir, 0700); err != nil {
		t.Fatal(err)
	}
	tb, _ := json.Marshal(providers.TaskMeta{
		ID:              "task-full-detach",
		ProtocolVersion: providers.TaskProtocolVersion,
		Engine:          "claude",
		Autonomy:        providers.AutonomyFull,
		Status:          providers.TaskRunning,
		PID:             selfPID,
		ProcessStart:    selfStart,
		Created:         time.Now(),
	})
	if err := os.WriteFile(filepath.Join(fullTaskDir, "meta.json"), tb, 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.DetachShutdown(); err == nil || !strings.Contains(err.Error(), "detach-shutdown") {
		t.Fatalf("AutonomyFull task was allowed to detach-shutdown: %v", err)
	}
	assertServerAlive("AutonomyFull task")
	_ = os.RemoveAll(fullTaskDir)

	// 2. AutonomyFull interactive Agent (via runtime.json / AgentRunFromPeerReadOnly) MUST NOT shut down ptyd.
	if err := store.Write(runFull, "runtime.json", model.Runtime{
		LaunchID:     "launch-full",
		PID:          selfPID,
		ProcessStart: selfStart,
		Started:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.DetachShutdown(); err == nil || !strings.Contains(err.Error(), "detach-shutdown") {
		t.Fatalf("AutonomyFull interactive Agent was allowed to detach-shutdown: %v", err)
	}
	assertServerAlive("AutonomyFull interactive Agent")
	now := time.Now().UTC()
	if err := store.Write(runFull, "runtime.json", model.Runtime{
		LaunchID:     "launch-full",
		PID:          selfPID,
		ProcessStart: selfStart,
		Started:      now,
		Exited:       &now,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Child process descending from a live Agent-owned terminal MUST NOT shut down ptyd.
	childPID, childStart := spawnChildInTerminal(t, agentTerm)
	helloTree, respsTree := exchangeViaHandle(t, s, peercred.Process{PID: childPID, Start: childStart}, Request{Op: "detach-shutdown"})
	if !helloTree.OK || len(respsTree) != 1 || respsTree[0].OK {
		t.Fatalf("Agent terminal child was allowed to detach-shutdown: hello=%+v resps=%+v", helloTree, respsTree)
	}
	assertServerAlive("Agent terminal child")

	// 4. Peer in argo-runner-* scope or Agent terminal's argo-term-* scope MUST NOT shut down ptyd.
	peerScopeMembersMu.Lock()
	origScope := peerScopeMembers
	peerScopeMembersMu.Unlock()
	restoreScope := func() {
		peerScopeMembersMu.Lock()
		peerScopeMembers = origScope
		peerScopeMembersMu.Unlock()
	}
	t.Cleanup(restoreScope)

	for _, unit := range []string{"argo-runner-task1.scope", "loom-runner-task2.scope"} {
		peerScopeMembersMu.Lock()
		peerScopeMembers = func(pid int) (string, []int, error) {
			return unit, []int{pid}, nil
		}
		peerScopeMembersMu.Unlock()
		helloS, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "detach-shutdown"})
		if helloS.OK {
			t.Fatalf("runner scope %q was admitted at hello: %+v", unit, helloS)
		}
		if err := s.checkDetachShutdownPeer(selfPeer); err == nil || !strings.Contains(err.Error(), "detach-shutdown") {
			t.Fatalf("runner scope %q passed checkDetachShutdownPeer: %v", unit, err)
		}
		restoreScope()
		assertServerAlive("scope " + unit)
	}
	{
		unit := "argo-term-" + agentTerm.meta.ID + ".scope"
		peerScopeMembersMu.Lock()
		peerScopeMembers = func(pid int) (string, []int, error) {
			return unit, []int{pid}, nil
		}
		peerScopeMembersMu.Unlock()
		helloS, respsS := exchangeViaHandle(t, s, selfPeer, Request{Op: "detach-shutdown"})
		if !helloS.OK || len(respsS) != 1 || respsS[0].OK {
			t.Fatalf("live AutonomyFull agent scope %q was allowed to detach-shutdown: hello=%+v resps=%+v", unit, helloS, respsS)
		}
		restoreScope()
		assertServerAlive("scope " + unit)
	}

	// 5. Exited peer MUST NOT shut down ptyd.
	exitedCmd := exec.Command("/bin/true")
	if err := exitedCmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: exitedCmd.Process.Pid, Start: "stale"}); err == nil {
		t.Fatal("exited peer passed checkDetachShutdownPeer")
	}

	// 6. Plain non-Agent terminal scope is NOT an Agent terminal (human operator allowed).
	peerScopeMembersMu.Lock()
	peerScopeMembers = func(pid int) (string, []int, error) {
		return "argo-term-" + plainTerm.ID + ".scope", []int{pid}, nil
	}
	peerScopeMembersMu.Unlock()
	if err := s.checkDetachShutdownPeer(selfPeer); err != nil {
		t.Fatalf("plain non-Agent terminal scope falsely rejected: %v", err)
	}

	// 7. Unaffiliated operator / test process CAN cleanly invoke DetachShutdown.
	restoreScope()
	if err := c.DetachShutdown(); err != nil {
		t.Fatalf("legitimate operator DetachShutdown failed: %v", err)
	}
	select {
	case <-servedDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not exit after legitimate DetachShutdown")
	}
}

func TestPeerGateAndDetachShutdownFailClosedOnScopesAndUnmanagedAgents(t *testing.T) {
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
	origInherited := inheritedPtydScope
	peerScopeMembersMu.Unlock()
	restoreScope := func() {
		peerScopeMembersMu.Lock()
		peerScopeMembers = origScope
		inheritedPtydScope = origInherited
		peerScopeMembersMu.Unlock()
	}
	t.Cleanup(restoreScope)

	setMockScope := func(unit string) {
		peerScopeMembersMu.Lock()
		if unit == "" {
			peerScopeMembers = func(pid int) (string, []int, error) {
				return "", nil, errors.New("no systemd scope")
			}
		} else {
			peerScopeMembers = func(pid int) (string, []int, error) {
				return unit, []int{pid}, nil
			}
		}
		peerScopeMembersMu.Unlock()
	}

	// 1. Non-inherited argo-runner-* / loom-runner-* scopes fail closed in both peerGate and checkDetachShutdownPeer.
	for _, unit := range []string{"argo-runner-detached.scope", "loom-runner-legacy.scope"} {
		setMockScope(unit)
		hello, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"})
		if hello.OK {
			t.Fatalf("runner scope %q admitted at hello: %+v", unit, hello)
		}
		if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
			t.Fatalf("runner scope %q passed checkDetachShutdownPeer", unit)
		}
	}

	// 2. Deleted / unknown argo-term-* / loom-term-* scopes fail closed in both peerGate and checkDetachShutdownPeer.
	for _, unit := range []string{"argo-term-deleted-001.scope", "loom-term-deleted-002.scope"} {
		setMockScope(unit)
		hello, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"})
		if hello.OK {
			t.Fatalf("unknown term scope %q admitted at hello: %+v", unit, hello)
		}
		if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
			t.Fatalf("unknown term scope %q passed checkDetachShutdownPeer", unit)
		}
	}

	// Create manifests for a restricted Agent and an AutonomyFull Agent.
	runWS := "run-v145-ws"
	runFull := "run-v145-full"
	for _, tc := range []struct {
		run      string
		autonomy string
	}{
		{runWS, providers.AutonomyWorkspace},
		{runFull, providers.AutonomyFull},
	} {
		if err := store.Create(model.Manifest{
			Version:     1,
			ID:          tc.run,
			Created:     time.Now().UTC(),
			CWD:         home,
			WorkspaceID: "ws-1",
			LaunchID:    "launch-" + tc.run,
			Autonomy:    tc.autonomy,
			Profile:     model.Profile{Name: "Claude", Engine: "claude", Command: "claude"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Removing (killGrace window) terminals fail closed in peerGate AND checkDetachShutdownPeer.
	removingPlain, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	removingPlainChildPID, removingPlainChildStart := spawnChildInTerminal(t, removingPlain)
	removingFull, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sleep", "60"},
		Agent:   json.RawMessage(`{"run":"` + runFull + `","launch":"launch-` + runFull + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	removingWS, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sleep", "60"},
		Agent:   json.RawMessage(`{"run":"` + runWS + `","launch":"launch-` + runWS + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}

	s.mu.Lock()
	removingPlain.removing = true
	removingFull.removing = true
	removingWS.removing = true
	s.mu.Unlock()

	for _, tc := range []struct {
		name string
		term *terminal
		unit string
	}{
		{"removing plain argo-term", removingPlain, "argo-term-" + removingPlain.meta.ID + ".scope"},
		{"removing plain loom-term", removingPlain, "loom-term-" + removingPlain.meta.ID + ".scope"},
		{"removing AutonomyFull agent", removingFull, "argo-term-" + removingFull.meta.ID + ".scope"},
		{"removing restricted agent", removingWS, "argo-term-" + removingWS.meta.ID + ".scope"},
	} {
		setMockScope(tc.unit)
		hello, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"})
		if hello.OK {
			t.Fatalf("%s (%q) admitted at hello: %+v", tc.name, tc.unit, hello)
		}
		if tc.term == removingWS && !strings.Contains(hello.Error, runWS) {
			t.Fatalf("%s error did not mention %s: %+v", tc.name, runWS, hello)
		}
		if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
			t.Fatalf("%s (%q) passed checkDetachShutdownPeer", tc.name, tc.unit)
		}
	}

	// Removing restricted Agent's own wrapper PID MUST NOT enter wrapperOnly mode (neither via scope nor via process tree).
	removingWSWrapper := peercred.Process{PID: removingWS.meta.PID, Start: removingWS.shellStart}
	setMockScope("argo-term-" + removingWS.meta.ID + ".scope")
	if hello, _ := exchangeViaHandle(t, s, removingWSWrapper, Request{Op: "release-agent", ID: removingWS.meta.ID}); hello.OK {
		t.Fatalf("removing restricted agent wrapper admitted via scope: %+v", hello)
	}
	setMockScope("")
	if hello, _ := exchangeViaHandle(t, s, removingWSWrapper, Request{Op: "release-agent", ID: removingWS.meta.ID}); hello.OK {
		t.Fatalf("removing restricted agent wrapper admitted via process tree: %+v", hello)
	}
	// Non-cgroup process-tree check also rejects removing plain and Agent terminals from detach-shutdown.
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: removingPlainChildPID, Start: removingPlainChildStart}); err == nil {
		t.Fatal("child of removing plain terminal passed checkDetachShutdownPeer")
	}
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: removingFull.meta.PID, Start: removingFull.shellStart}); err == nil {
		t.Fatal("removing AutonomyFull agent terminal passed checkDetachShutdownPeer")
	}

	// 4. Exited (!Alive) terminals fail closed in peerGate AND checkDetachShutdownPeer.
	exitedPlain, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: []string{"/bin/sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	exitedFull, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sleep", "60"},
		Agent:   json.RawMessage(`{"run":"` + runFull + `","launch":"launch-` + runFull + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	exitedWS, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sleep", "60"},
		Agent:   json.RawMessage(`{"run":"` + runWS + `","launch":"launch-` + runWS + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, term := range []*terminal{exitedPlain, exitedFull, exitedWS} {
		term.mu.Lock()
		term.meta.Alive = false
		term.mu.Unlock()
	}
	for _, tc := range []struct {
		name string
		term *terminal
		unit string
	}{
		{"exited plain", exitedPlain, "argo-term-" + exitedPlain.meta.ID + ".scope"},
		{"exited AutonomyFull agent", exitedFull, "argo-term-" + exitedFull.meta.ID + ".scope"},
		{"exited restricted agent", exitedWS, "argo-term-" + exitedWS.meta.ID + ".scope"},
	} {
		setMockScope(tc.unit)
		hello, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"})
		if hello.OK {
			t.Fatalf("%s (%q) admitted at hello: %+v", tc.name, tc.unit, hello)
		}
		if tc.term == exitedWS && !strings.Contains(hello.Error, runWS) {
			t.Fatalf("%s error did not mention %s: %+v", tc.name, runWS, hello)
		}
		if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
			t.Fatalf("%s (%q) passed checkDetachShutdownPeer", tc.name, tc.unit)
		}
	}

	// 5. Released terminal carrying restricted EndedAgent still restricts detached peers in its argo-term-* scope.
	endedTerm, err := s.create(CreateSpec{
		WS:         "ws-1",
		CWD:        home,
		Command:    []string{"/bin/sleep", "60"},
		EndedAgent: json.RawMessage(`{"run":"` + runWS + `","launch":"launch-` + runWS + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	setMockScope("argo-term-" + endedTerm.meta.ID + ".scope")
	if hello, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"}); hello.OK || !strings.Contains(hello.Error, runWS) {
		t.Fatalf("peer in released restricted EndedAgent scope admitted at hello: %+v", hello)
	}

	// 6. Live non-removing AutonomyFull interactive Agent terminal remains allowed in peerGate,
	// while still rejected by checkDetachShutdownPeer.
	liveFull, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     home,
		Command: []string{"/bin/sleep", "60"},
		Agent:   json.RawMessage(`{"run":"` + runFull + `","launch":"launch-` + runFull + `","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	setMockScope("argo-term-" + liveFull.meta.ID + ".scope")
	if hello, resps := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"}); !hello.OK || len(resps) != 1 || !resps[0].OK {
		t.Fatalf("live AutonomyFull agent scope rejected by peerGate: hello=%+v resps=%+v", hello, resps)
	}
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("live AutonomyFull agent scope passed checkDetachShutdownPeer")
	}

	// 7. Plain live user terminal (bash/sh) is allowed, whereas plain live terminals running
	// unmanaged foreground `claude` or `codex` CLIs are rejected by checkDetachShutdownPeer
	// via BOTH argo-term-* scope AND isPeerInLiveAgentTerminal process tree!
	shellCmd := []string{"/bin/sh"}
	if bashBin, berr := exec.LookPath("bash"); berr == nil {
		shellCmd = []string{bashBin, "--norc", "--noprofile", "-i"}
	}
	plainUserTerm, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: shellCmd})
	if err != nil {
		t.Fatal(err)
	}
	plainChildPID, plainChildStart := spawnChildInTerminal(t, plainUserTerm)
	// Plain user terminal allowed via scope.
	setMockScope("argo-term-" + plainUserTerm.meta.ID + ".scope")
	if hello, resps := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"}); !hello.OK || len(resps) != 1 || !resps[0].OK {
		t.Fatalf("plain live user terminal scope rejected by peerGate: hello=%+v resps=%+v", hello, resps)
	}
	if err := s.checkDetachShutdownPeer(selfPeer); err != nil {
		t.Fatalf("plain live user terminal scope rejected by checkDetachShutdownPeer: %v", err)
	}
	// Plain user terminal allowed via non-cgroup process tree.
	setMockScope("")
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: plainChildPID, Start: plainChildStart}); err != nil {
		t.Fatalf("plain live user terminal child rejected by checkDetachShutdownPeer: %v", err)
	}

	// Unmanaged foreground `claude` launched inside a plain user shell (spawns a child process).
	binDir := shortTemp(t)
	fakeClaude := filepath.Join(binDir, "claude")
	claudePidFile := filepath.Join(binDir, "claude-child.pid")
	if err := os.WriteFile(fakeClaude, []byte("#!/bin/sh\nsleep 60 &\necho $! > \"$1\"\nwait\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	claudeTerm, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: shellCmd})
	if err != nil {
		t.Fatal(err)
	}
	if err := claudeTerm.input([]byte(fmt.Sprintf("%s %s\n", fakeClaude, claudePidFile))); err != nil {
		t.Fatal(err)
	}
	var claudeChildPID int
	var claudeChildStart string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, rerr := os.ReadFile(claudePidFile); rerr == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
				if st, ok := procid.StatMeta(pid); ok && !st.Zombie && st.Start != "" {
					if eng, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(claudeTerm.meta.PID)); eng == "claude" {
						claudeChildPID, claudeChildStart = pid, st.Start
						break
					}
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if claudeChildPID <= 1 {
		t.Fatalf("timed out waiting for unmanaged foreground claude in terminal %s (fg=%+v)", claudeTerm.meta.ID, providers.ForegroundProcesses(claudeTerm.meta.PID))
	}
	t.Cleanup(func() { _ = syscall.Kill(claudeChildPID, syscall.SIGKILL) })

	// Rejected via argo-term-* scope.
	setMockScope("argo-term-" + claudeTerm.meta.ID + ".scope")
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("unmanaged foreground claude terminal scope passed checkDetachShutdownPeer")
	}
	// Rejected via non-cgroup isPeerInLiveAgentTerminal process tree (child of claude).
	setMockScope("")
	if !s.isPeerInLiveAgentTerminal(claudeChildPID) {
		t.Fatal("isPeerInLiveAgentTerminal returned false for child of unmanaged foreground claude")
	}
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: claudeChildPID, Start: claudeChildStart}); err == nil {
		t.Fatal("child of unmanaged foreground claude passed checkDetachShutdownPeer")
	}

	// Unmanaged foreground `codex` running directly in a plain terminal.
	fakeCodex := filepath.Join(binDir, "codex")
	if err := os.Symlink("/bin/cat", fakeCodex); err != nil {
		t.Fatal(err)
	}
	codexTerm, err := s.create(CreateSpec{WS: "ws-1", CWD: home, Command: []string{fakeCodex}})
	if err != nil {
		t.Fatal(err)
	}
	codexReady := false
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if eng, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(codexTerm.meta.PID)); eng == "codex" {
			codexReady = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !codexReady {
		t.Fatalf("timed out waiting for unmanaged foreground codex in terminal %s (fg=%+v)", codexTerm.meta.ID, providers.ForegroundProcesses(codexTerm.meta.PID))
	}
	// Rejected via argo-term-* scope.
	setMockScope("argo-term-" + codexTerm.meta.ID + ".scope")
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("unmanaged foreground codex terminal scope passed checkDetachShutdownPeer")
	}
	// Rejected via non-cgroup process tree.
	setMockScope("")
	if err := s.checkDetachShutdownPeer(peercred.Process{PID: codexTerm.meta.PID, Start: codexTerm.shellStart}); err == nil {
		t.Fatal("unmanaged foreground codex terminal process passed checkDetachShutdownPeer")
	}

	// 8. Inherited inheritedPtydScope AND IgnoreOuterScopeForTest / IgnoreOuterTermScopeForTest
	// keep working cleanly for test processes launched inside an outer host scope.
	for _, outer := range []string{"argo-term-outer-host.scope", "argo-runner-outer-host.scope"} {
		peerScopeMembersMu.Lock()
		inheritedPtydScope = outer
		peerScopeMembers = func(pid int) (string, []int, error) {
			return outer, []int{pid}, nil
		}
		peerScopeMembersMu.Unlock()

		if hello, resps := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"}); !hello.OK || len(resps) != 1 || !resps[0].OK {
			t.Fatalf("inherited outer scope %q rejected by peerGate: hello=%+v resps=%+v", outer, hello, resps)
		}
		if err := s.checkDetachShutdownPeer(selfPeer); err != nil {
			t.Fatalf("inherited outer scope %q rejected by checkDetachShutdownPeer: %v", outer, err)
		}
	}
	// While inheritedPtydScope is set to outer-host, a DIFFERENT unknown scope still fails closed.
	peerScopeMembersMu.Lock()
	inheritedPtydScope = "argo-term-outer-host.scope"
	peerScopeMembers = func(pid int) (string, []int, error) {
		return "argo-term-different-unknown.scope", []int{pid}, nil
	}
	peerScopeMembersMu.Unlock()
	if hello, _ := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"}); hello.OK {
		t.Fatalf("non-inherited unknown scope admitted while inheritedPtydScope set: %+v", hello)
	}
	if err := s.checkDetachShutdownPeer(selfPeer); err == nil {
		t.Fatal("non-inherited unknown scope passed checkDetachShutdownPeer while inheritedPtydScope set")
	}

	// Ordinary non-Argo user scope (e.g. SSH login session) remains allowed.
	setMockScope("session-42.scope")
	if hello, resps := exchangeViaHandle(t, s, selfPeer, Request{Op: "list"}); !hello.OK || len(resps) != 1 || !resps[0].OK {
		t.Fatalf("ordinary non-Argo scope rejected by peerGate: hello=%+v resps=%+v", hello, resps)
	}
	if err := s.checkDetachShutdownPeer(selfPeer); err != nil {
		t.Fatalf("ordinary non-Argo scope rejected by checkDetachShutdownPeer: %v", err)
	}

	// Restoring original TestMain hooks (IgnoreOuterScopeForTest + providers.IgnoreOuterTermScopeForTest)
	// lets a real daemon subprocess accept List and DetachShutdown from this test process cleanly.
	restoreScope()
	daemonClient, _ := startDaemon(t)
	if _, err := daemonClient.List(); err != nil {
		t.Fatalf("daemon List with IgnoreOuterScopeForTest failed: %v", err)
	}
	if err := daemonClient.DetachShutdown(); err != nil {
		t.Fatalf("daemon DetachShutdown with IgnoreOuterScopeForTest failed: %v", err)
	}
}
