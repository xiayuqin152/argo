package ptyd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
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

func spawnChildInTerminal(t *testing.T, term *terminal) (int, string) {
	t.Helper()
	pidFile := filepath.Join(shortTemp(t), "child.pid")
	cmd := fmt.Sprintf("sh -c 'echo $$ > %s; exec sleep 60'\n", pidFile)
	if err := term.input([]byte(cmd)); err != nil {
		t.Fatalf("write child spawn command: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(pidFile)
		if err == nil {
			if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
				if st, ok := procid.StatMeta(pid); ok && !st.Zombie && st.Start != "" && st.PGID > 0 && st.PGID == st.TPGID {
					return pid, st.Start
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for foreground child process inside terminal %s", term.meta.ID)
	return 0, ""
}

func TestAttachDetachAgentLifecycleAndEvents(t *testing.T) {
	stateDir := shortTemp(t)
	t.Setenv("XDG_STATE_HOME", stateDir)
	socket := filepath.Join(stateDir, SocketName)
	s := NewServer()
	s.loginArgv = []string{"/bin/sh", "-l"}
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)

	c := &Client{Socket: socket}
	subCtx, cancelSub := context.WithCancel(context.Background())
	defer cancelSub()
	subEvents, err := c.Subscribe(subCtx)
	if err != nil {
		t.Fatal(err)
	}

	term, err := s.create(CreateSpec{
		WS:      "ws-1",
		CWD:     stateDir,
		Command: []string{"/bin/sh"},
	})
	if err != nil {
		t.Fatal(err)
	}
	childPID, childStart := spawnChildInTerminal(t, term)

	stream, _, err := c.Attach(term.meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	streamEvents := make(chan Event, 32)
	go func() {
		for {
			_, ev, err := stream.Next()
			if err != nil {
				close(streamEvents)
				return
			}
			if ev != nil {
				streamEvents <- *ev
			}
		}
	}()

	createRun := func(runID, launchID string) json.RawMessage {
		t.Helper()
		m := model.Manifest{
			Version:     1,
			ID:          runID,
			Created:     time.Now().UTC(),
			CWD:         stateDir,
			WorkspaceID: "ws-1",
			LaunchID:    launchID,
			InPlace:     true,
			Profile:     model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		return json.RawMessage(fmt.Sprintf(`{"run":%q,"launch":%q,"profile":"Claude Code","engine":"claude"}`, runID, launchID))
	}

	// Cycle 1: attach -> verify manifest/events/input-agent -> detach.
	meta1 := createRun("run-ip-1", "launch-ip-1")
	info, err := c.AttachAgent(term.meta.ID, AttachAgentSpec{
		Agent:     meta1,
		Run:       "run-ip-1",
		Launch:    "launch-ip-1",
		PID:       childPID,
		Start:     childStart,
		AutoTitle: "Claude Code",
	})
	if err != nil {
		t.Fatalf("AttachAgent cycle 1: %v", err)
	}
	if compact(info.Agent) != compact(meta1) || info.Title != "Claude Code" || info.Pinned {
		t.Fatalf("attached info: %+v", info)
	}

	// Manifest must immediately hold Agent + AgentOwnerPID + AgentOwnerStart.
	mf, err := readManifest(PathsFor(socket).Manifest)
	if err != nil || len(mf.Terminals) != 1 {
		t.Fatalf("manifest after attach: %+v %v", mf.Terminals, err)
	}
	if mf.Terminals[0].AgentOwnerPID != childPID || mf.Terminals[0].AgentOwnerStart != childStart {
		t.Fatalf("manifest owner mismatch: %+v", mf.Terminals[0])
	}

	// Both WS stream and subscriber receive agent-attached.
	waitEvent := func(ch <-chan Event, wantType, wantRun string) Event {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev, ok := <-ch:
				if !ok {
					t.Fatalf("channel closed waiting for %s", wantType)
				}
				if ev.Type == wantType && (wantRun == "" || ev.Run == wantRun) {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for event %s run=%s", wantType, wantRun)
			}
		}
	}
	evStream := waitEvent(streamEvents, "agent-attached", "run-ip-1")
	if compact(evStream.Agent) != compact(meta1) || evStream.Title != "Claude Code" {
		t.Fatalf("stream agent-attached: %+v", evStream)
	}
	evSub := waitEvent(subEvents, "agent-attached", "run-ip-1")
	if evSub.ID != term.meta.ID || compact(evSub.Agent) != compact(meta1) {
		t.Fatalf("sub agent-attached: %+v", evSub)
	}

	// InputAgent succeeds for matching run/launch and rejects mismatch.
	if err := c.InputAgent(term.meta.ID, "run-ip-1", "wrong", []byte("x"), true); err == nil {
		t.Fatal("InputAgent accepted wrong launch")
	}
	if err := c.InputAgent(term.meta.ID, "run-ip-1", "launch-ip-1", []byte(""), true); err != nil {
		t.Fatalf("InputAgent matching launch failed: %v", err)
	}

	// Non-owner peer cannot detach.
	selfPeer := peercred.Process{PID: os.Getpid(), Start: procid.Start(os.Getpid())}
	if resp := s.detachAgent(Request{Op: "detach-agent", ID: term.meta.ID, Run: "run-ip-1", Launch: "launch-ip-1"}, selfPeer); resp.OK {
		t.Fatalf("non-owner detached in-place agent: %+v", resp)
	}

	// Matching owner peer detaches cleanly.
	ownerPeer := peercred.Process{PID: childPID, Start: childStart}
	if resp := s.detachAgent(Request{Op: "detach-agent", ID: term.meta.ID, Run: "run-ip-1", Launch: "launch-ip-1"}, ownerPeer); !resp.OK {
		t.Fatalf("owner detach failed: %+v", resp)
	}
	afterDetach := term.info()
	if len(afterDetach.Agent) != 0 || compact(afterDetach.EndedAgent) != compact(meta1) || afterDetach.Title != "sh" {
		t.Fatalf("after detach info: %+v", afterDetach)
	}
	evRelStream := waitEvent(streamEvents, "agent-released", "run-ip-1")
	if evRelStream.Title != "sh" || evRelStream.Pinned == nil || *evRelStream.Pinned {
		t.Fatalf("stream agent-released: %+v", evRelStream)
	}
	_ = waitEvent(subEvents, "agent-released", "run-ip-1")

	// Pin custom title, then run Cycle 2 (promote -> detach) and verify custom title stays untouched.
	if err := c.Rename(term.meta.ID, "My Custom Shell"); err != nil {
		t.Fatal(err)
	}
	meta2 := createRun("run-ip-2", "launch-ip-2")
	info2, err := c.AttachAgent(term.meta.ID, AttachAgentSpec{
		Agent:     meta2,
		Run:       "run-ip-2",
		Launch:    "launch-ip-2",
		PID:       childPID,
		Start:     childStart,
		AutoTitle: "Claude Code",
	})
	if err != nil {
		t.Fatalf("AttachAgent cycle 2: %v", err)
	}
	if info2.Title != "My Custom Shell" || !info2.Pinned || len(info2.EndedAgent) != 0 {
		t.Fatalf("cycle 2 pinned attach info: %+v", info2)
	}
	if resp := s.detachAgent(Request{Op: "detach-agent", ID: term.meta.ID, Run: "run-ip-2", Launch: "launch-ip-2"}, ownerPeer); !resp.OK {
		t.Fatalf("cycle 2 detach failed: %+v", resp)
	}
	if after2 := term.info(); after2.Title != "My Custom Shell" || !after2.Pinned {
		t.Fatalf("cycle 2 pinned detach altered title: %+v", after2)
	}
}

func TestAttachAgentDefenseInDepth(t *testing.T) {
	stateDir := shortTemp(t)
	t.Setenv("XDG_STATE_HOME", stateDir)
	socket := filepath.Join(stateDir, SocketName)
	s := NewServer()
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)

	term, err := s.create(CreateSpec{WS: "ws", CWD: stateDir, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	childPID, childStart := spawnChildInTerminal(t, term)

	// Stranger process (not a descendant of term.meta.PID).
	stranger := exec.Command("/bin/sleep", "60")
	if err := stranger.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stranger.Process.Kill(); _ = stranger.Wait() })
	strangerStart := procid.Start(stranger.Process.Pid)

	m := model.Manifest{
		Version:     1,
		ID:          "run-sec",
		Created:     time.Now().UTC(),
		CWD:         stateDir,
		WorkspaceID: "ws",
		LaunchID:    "launch-sec",
		InPlace:     true,
		Profile:     model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	meta := json.RawMessage(`{"run":"run-sec","launch":"launch-sec","profile":"Claude Code","engine":"claude"}`)
	self := peercred.Process{PID: os.Getpid(), Start: procid.Start(os.Getpid())}

	// 1. Non-descendant PID rejected.
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: stranger.Process.Pid, Start: strangerStart, Agent: meta,
	}, self); resp.OK {
		t.Fatalf("accepted non-descendant PID: %+v", resp)
	}

	// 2. Mismatched manifest launch rejected.
	badMeta := json.RawMessage(`{"run":"run-sec","launch":"wrong","profile":"Claude Code","engine":"claude"}`)
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "wrong",
		PID: childPID, Start: childStart, Agent: badMeta,
	}, self); resp.OK {
		t.Fatalf("accepted mismatched launch: %+v", resp)
	}

	// 3. External terminal rejected.
	term.mu.Lock()
	term.meta.External = true
	term.mu.Unlock()
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: childPID, Start: childStart, Agent: meta,
	}, self); resp.OK {
		t.Fatalf("accepted external terminal: %+v", resp)
	}
	term.mu.Lock()
	term.meta.External = false
	term.mu.Unlock()

	// 4. Managed Agent peer rejected.
	agentPeer := exec.Command("/bin/sleep", "60")
	if err := agentPeer.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = agentPeer.Process.Kill(); _ = agentPeer.Wait() })
	if err := store.Create(model.Manifest{
		Version: 1, ID: "peer-agent-run", Created: time.Now().UTC(), CWD: stateDir, LaunchID: "l1",
		Profile: model.Profile{Name: "CC", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Write("peer-agent-run", "runtime.json", model.Runtime{
		LaunchID: "l1", PID: agentPeer.Process.Pid, ProcessStart: providers.ProcessStart(agentPeer.Process.Pid), Started: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: childPID, Start: childStart, Agent: meta,
	}, peercred.Process{PID: agentPeer.Process.Pid, Start: procid.Start(agentPeer.Process.Pid)}); resp.OK {
		t.Fatalf("accepted peer inside managed Agent: %+v", resp)
	}

	// 5. Background task peer rejected.
	taskPeerProc := exec.Command("/bin/sleep", "60")
	if err := taskPeerProc.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = taskPeerProc.Process.Kill(); _ = taskPeerProc.Wait() })
	tasksDir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(tasksDir, "bg-task-1")
	if err := os.MkdirAll(taskDir, 0700); err != nil {
		t.Fatal(err)
	}
	tmBytes, _ := json.Marshal(providers.TaskMeta{
		ID: "bg-task-1", ProtocolVersion: providers.TaskProtocolVersion, Engine: "claude",
		Autonomy: providers.AutonomyFull, Status: providers.TaskRunning,
		PID: taskPeerProc.Process.Pid, ProcessStart: providers.ProcessStart(taskPeerProc.Process.Pid), Created: time.Now(),
	})
	if err := os.WriteFile(filepath.Join(taskDir, "meta.json"), tmBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: childPID, Start: childStart, Agent: meta,
	}, peercred.Process{PID: taskPeerProc.Process.Pid, Start: procid.Start(taskPeerProc.Process.Pid)}); resp.OK {
		t.Fatalf("accepted peer inside background task: %+v", resp)
	}

	// 6. Non-InPlace manifest rejected.
	if err := store.Create(model.Manifest{
		Version: 1, ID: "run-non-ip", Created: time.Now().UTC(), CWD: stateDir, WorkspaceID: "ws", LaunchID: "l-non-ip",
		InPlace: false, Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	nonIPMeta := json.RawMessage(`{"run":"run-non-ip","launch":"l-non-ip","profile":"Claude Code","engine":"claude"}`)
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-non-ip", Launch: "l-non-ip",
		PID: childPID, Start: childStart, Agent: nonIPMeta,
	}, self); resp.OK {
		t.Fatalf("accepted non-InPlace manifest: %+v", resp)
	}

	// 7. Mismatched WorkspaceID rejected.
	if err := store.Create(model.Manifest{
		Version: 1, ID: "run-wrong-ws", Created: time.Now().UTC(), CWD: stateDir, WorkspaceID: "ws-other", LaunchID: "l-ws",
		InPlace: true, Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	wrongWSMeta := json.RawMessage(`{"run":"run-wrong-ws","launch":"l-ws","profile":"Claude Code","engine":"claude"}`)
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-wrong-ws", Launch: "l-ws",
		PID: childPID, Start: childStart, Agent: wrongWSMeta,
	}, self); resp.OK {
		t.Fatalf("accepted mismatched WorkspaceID: %+v", resp)
	}

	// 8. Already-ended launch (runtime.json with Exited != nil) rejected.
	if err := store.Create(model.Manifest{
		Version: 1, ID: "run-ended", Created: time.Now().UTC(), CWD: stateDir, WorkspaceID: "ws", LaunchID: "l-ended",
		InPlace: true, Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.Write("run-ended", "runtime.json", model.Runtime{
		LaunchID: "l-ended", PID: childPID, ProcessStart: childStart, Started: now, Exited: &now,
	}); err != nil {
		t.Fatal(err)
	}
	endedMeta := json.RawMessage(`{"run":"run-ended","launch":"l-ended","profile":"Claude Code","engine":"claude"}`)
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-ended", Launch: "l-ended",
		PID: childPID, Start: childStart, Agent: endedMeta,
	}, self); resp.OK {
		t.Fatalf("accepted already-ended launch: %+v", resp)
	}

	// 9. Peer inside live terminal tree rejected (non-systemd/Darwin coverage).
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: childPID, Start: childStart, Agent: meta,
	}, peercred.Process{PID: childPID, Start: childStart}); resp.OK {
		t.Fatalf("accepted peer inside live terminal tree: %+v", resp)
	}

	// 10. Peer inside argo-term-* systemd scope rejected.
	peerScopeMembersMu.Lock()
	origScope := peerScopeMembers
	peerScopeMembers = func(pid int) (string, []int, error) {
		return "argo-term-t99.scope", []int{pid}, nil
	}
	peerScopeMembersMu.Unlock()
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: childPID, Start: childStart, Agent: meta,
	}, self); resp.OK {
		peerScopeMembersMu.Lock()
		peerScopeMembers = origScope
		peerScopeMembersMu.Unlock()
		t.Fatalf("accepted peer inside argo-term-* cgroup scope: %+v", resp)
	}
	peerScopeMembersMu.Lock()
	peerScopeMembers = origScope
	peerScopeMembersMu.Unlock()

	// 11. Background child in interactive bash (PGID != TPGID) rejected.
	if bashBin, berr := exec.LookPath("bash"); berr == nil {
		bgTerm, err := s.create(CreateSpec{WS: "ws", CWD: stateDir, Command: []string{bashBin, "--norc", "--noprofile", "-i"}})
		if err != nil {
			t.Fatal(err)
		}
		bgPidFile := filepath.Join(shortTemp(t), "bg.pid")
		if err := bgTerm.input([]byte(fmt.Sprintf("sleep 60 & echo $! > %s\n", bgPidFile))); err != nil {
			t.Fatal(err)
		}
		var bgPID int
		var bgStart string
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if b, err := os.ReadFile(bgPidFile); err == nil {
				if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
					if st, ok := procid.StatMeta(pid); ok && st.Start != "" {
						bgPID, bgStart = pid, st.Start
						break
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if bgPID > 1 {
			if resp := s.attachAgent(Request{
				Op: "attach-agent", ID: bgTerm.meta.ID, Run: "run-sec", Launch: "launch-sec",
				PID: bgPID, Start: bgStart, Agent: meta,
			}, self); resp.OK {
				t.Fatalf("accepted background child (PGID != TPGID): %+v", resp)
			}
		}
	}

	// 12. Run uniqueness across live terminals: attaching run-sec on term succeeds,
	//     then attaching the same run-sec on term2 is rejected.
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: childPID, Start: childStart, Agent: meta,
	}, self); !resp.OK {
		t.Fatalf("legitimate attachAgent on term failed: %+v", resp)
	}
	term2, err := s.create(CreateSpec{WS: "ws", CWD: stateDir, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	child2PID, child2Start := spawnChildInTerminal(t, term2)
	if resp := s.attachAgent(Request{
		Op: "attach-agent", ID: term2.meta.ID, Run: "run-sec", Launch: "launch-sec",
		PID: child2PID, Start: child2Start, Agent: meta,
	}, self); resp.OK {
		t.Fatalf("accepted duplicate run attachment across live terminals: %+v", resp)
	}
}

func TestAttachAgentCrashSelfHeal(t *testing.T) {
	oldInterval := agentOwnerWatchInterval
	agentOwnerWatchInterval = 25 * time.Millisecond
	t.Cleanup(func() { agentOwnerWatchInterval = oldInterval })

	stateDir := shortTemp(t)
	t.Setenv("XDG_STATE_HOME", stateDir)
	socket := filepath.Join(stateDir, SocketName)
	s := NewServer()
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)

	c := &Client{Socket: socket}
	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	subEvents, err := c.Subscribe(subCtx)
	if err != nil {
		t.Fatal(err)
	}

	term, err := s.create(CreateSpec{WS: "ws", CWD: stateDir, Command: []string{"/bin/sh"}})
	if err != nil {
		t.Fatal(err)
	}
	childPID, childStart := spawnChildInTerminal(t, term)
	if err := store.Create(model.Manifest{
		Version: 1, ID: "run-crash", Created: time.Now().UTC(), CWD: stateDir, WorkspaceID: "ws", LaunchID: "l-crash", InPlace: true,
		Profile: model.Profile{Name: "Codex", Engine: "codex", Command: "codex"},
	}); err != nil {
		t.Fatal(err)
	}
	meta := json.RawMessage(`{"run":"run-crash","launch":"l-crash","profile":"Codex","engine":"codex"}`)
	if _, err := c.AttachAgent(term.meta.ID, AttachAgentSpec{
		Agent: meta, Run: "run-crash", Launch: "l-crash", PID: childPID, Start: childStart, AutoTitle: "Codex",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate OOM/SIGKILL of _agent without calling DetachAgent.
	_ = syscall.Kill(childPID, syscall.SIGKILL)

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-subEvents:
			if ev.Type == "agent-released" && ev.ID == term.meta.ID && ev.Run == "run-crash" {
				if info := term.info(); len(info.Agent) != 0 || compact(info.EndedAgent) != compact(meta) {
					t.Fatalf("after crash self-heal info: %+v", info)
				}
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for crash self-heal agent-released; info=%+v", term.info())
		}
	}
}

func TestAttachDetachOlderPtydCompatibility(t *testing.T) {
	t.Parallel()
	socket := filepath.Join(shortTemp(t), "old.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req Request
				if readJSON(c, &req) != nil || WriteJSON(c, Response{OK: true, PID: 1}) != nil || readJSON(c, &req) != nil {
					return
				}
				WriteJSON(c, Response{Error: fmt.Sprintf("unknown op %q", req.Op)})
			}(conn)
		}
	}()

	cl := &Client{Socket: socket}
	if _, err := cl.AttachAgent("t1", AttachAgentSpec{Run: "r1", Launch: "l1"}); !errors.Is(err, ErrAttachAgentUnsupported) {
		t.Fatalf("AttachAgent old ptyd: got %v, want ErrAttachAgentUnsupported", err)
	}
	if err := cl.DetachAgent("t1", "r1", "l1"); !errors.Is(err, ErrDetachAgentUnsupported) {
		t.Fatalf("DetachAgent old ptyd: got %v, want ErrDetachAgentUnsupported", err)
	}
}

func TestShellFilesKeepDiscoveredAliases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	// serve has already discovered the login shell. ptyd's own catalog is cold.
	if err := RefreshAutoAliases([]model.Profile{
		{Command: "codex", Engine: "codex", Alias: true, Hidden: true},
		{Command: "persona", Engine: "claude", Alias: true},
	}); err != nil {
		t.Fatal(err)
	}
	dir, err := shellIntegration(true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "auto-aliases.sh"))
	if err != nil || strings.Contains(string(b), "__argo_install_auto_alias 'codex'") || !strings.Contains(string(b), "__argo_install_auto_alias 'persona' 1") {
		t.Fatalf("cold ptyd replaced the login aliases: %v", err)
	}
}

func TestAutoAliasesShellIntegration(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	fakeArgo := filepath.Join(dir, "fake-argo")
	if err := os.WriteFile(fakeArgo, []byte("#!/bin/sh\necho AUTO_CALLED:$*\n"), 0755); err != nil {
		t.Fatal(err)
	}
	fakeBinDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBinDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBinDir, "claude"), []byte("#!/bin/sh\necho REAL_CLAUDE:$*\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBinDir, "codex"), []byte("#!/bin/sh\necho REAL_CODEX:$*\n"), 0755); err != nil {
		t.Fatal(err)
	}

	profiles := []model.Profile{
		{Name: "Claude Code", Engine: "claude", Command: "claude"},
		{Name: "Codex", Engine: "codex", Command: "codex"},
		{Name: "MyFn", Engine: "claude", Command: "myfn", Alias: true},
		{Name: "MyAlias", Engine: "codex", Command: "myal", Alias: true},
		{Name: "HiddenCLI", Engine: "claude", Command: "hiddencli", Hidden: true},
		{Name: "OtherCLI", Engine: "other", Command: "othercli"},
	}
	script := renderAutoAliases(fakeArgo, profiles)
	if strings.Contains(script, "hiddencli") || strings.Contains(script, "othercli") {
		t.Fatalf("hidden/other profile leaked into auto-aliases.sh:\n%s", script)
	}

	// Syntax check with bash -n and zsh -n (if installed).
	for _, sh := range []string{"bash", "zsh"} {
		bin, err := exec.LookPath(sh)
		if err != nil {
			continue
		}
		if out, err := exec.Command(bin, "-n", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("%s -n failed: %v\n%s", sh, err, out)
		}
	}

	aliasFile := filepath.Join(dir, "auto-aliases.sh")
	if err := os.WriteFile(aliasFile, []byte(script), 0600); err != nil {
		t.Fatal(err)
	}

	// Behavioral verification in interactive-like bash (expand_aliases enabled).
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	runBash := func(snippet string, extraEnv ...string) string {
		t.Helper()
		cmd := exec.Command(bashBin, "-c", "shopt -s expand_aliases\n"+snippet)
		cmd.Env = append([]string{"PATH=" + testisolate.Path(fakeBinDir), "HOME=" + dir}, extraEnv...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("bash failed: %v\n%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// 1. Non-TTY stdin/stdout bypasses directly to REAL_CLAUDE without calling fake-argo.
	out := runBash(fmt.Sprintf(". %q\nclaude hello\n", aliasFile), "LOOM_TERMINAL_ID=t1")
	if out != "REAL_CLAUDE:hello" {
		t.Fatalf("non-TTY bypass: got %q, want REAL_CLAUDE:hello", out)
	}

	// 2. Arbitrary existing user alias is NEVER clobbered.
	out = runBash(fmt.Sprintf("alias claude='echo USER_ALIAS'\n. %q\nclaude hi\n", aliasFile), "LOOM_TERMINAL_ID=t1")
	if out != "USER_ALIAS hi" {
		t.Fatalf("user alias clobbered: got %q", out)
	}

	// 3. Detected p.Alias shell function is wrapped as a function (not alias), runs
	//    original function on bypass without recursion, survives re-sourcing a
	//    function definition, is idempotent on double-sourcing, and does not
	//    re-enter __argo_auto_cli or leak ARGO_NO_AUTO_MANAGE on eval-based calls.
	out = runBash(fmt.Sprintf(`myfn() { eval "claude fn-arg $*"; }
. %q
. %q
myfn arg1
echo AFTER=${ARGO_NO_AUTO_MANAGE:-unset}
myfn() { echo "REDEFINED:$*"; }
myfn arg2
`, aliasFile, aliasFile), "LOOM_TERMINAL_ID=t1")
	if !strings.Contains(out, "REAL_CLAUDE:fn-arg arg1") || !strings.Contains(out, "AFTER=unset") || !strings.Contains(out, "REDEFINED:arg2") {
		t.Fatalf("user function wrapping/re-sourcing failed: %q", out)
	}

	// 4. Detected p.Alias user alias (bash 4+) preserves original expansion and does NOT leak ARGO_NO_AUTO_MANAGE.
	out = runBash(fmt.Sprintf("alias myal='echo ORIG_ALIAS'\n. %q\nmyal arg1\necho AFTER=${ARGO_NO_AUTO_MANAGE:-unset}\n", aliasFile), "LOOM_TERMINAL_ID=t1")
	if !strings.Contains(out, "ORIG_ALIAS arg1") || !strings.Contains(out, "AFTER=unset") {
		t.Fatalf("user alias fallback/leak check failed: %q", out)
	}

	// 5. K03: Self-referential aliases (alias claude='claude --model opus' and
	//    alias claude='FOO=1 claude --model opus' with Alias: true) must NOT recurse
	//    infinitely, must preserve args/exit code/wrapper alias, and must not leak ARGO_NO_AUTO_MANAGE.
	selfAliasScript := renderAutoAliases(fakeArgo, []model.Profile{
		{Name: "Claude Alias", Engine: "claude", Command: "claude", Alias: true},
	})
	selfAliasFile := filepath.Join(dir, "self-alias.sh")
	if err := os.WriteFile(selfAliasFile, []byte(selfAliasScript), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBinDir, "claude"), []byte("#!/bin/sh\necho \"SELF_CLAUDE:FOO=${FOO:-unset}:$*\"\nexit 9\n"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		aliasDef string
		wantLine string
	}{
		{"plain_self_ref", "alias claude='claude --model opus'", "SELF_CLAUDE:FOO=unset:--model opus hi"},
		{"env_prefix_self_ref", "alias claude='FOO=1 claude --model opus'", "SELF_CLAUDE:FOO=1:--model opus hi"},
	} {
		t.Run("bash/"+tc.name, func(t *testing.T) {
			snippet := fmt.Sprintf(`%s
. %q
claude hi
ec=$?
echo "EC=$ec AFTER=${ARGO_NO_AUTO_MANAGE:-unset}"
alias claude
`, tc.aliasDef, selfAliasFile)
			got := runBash(snippet, "LOOM_TERMINAL_ID=t1")
			if !strings.Contains(got, tc.wantLine) || !strings.Contains(got, "EC=9 AFTER=unset") || !strings.Contains(got, "__argo_auto_cli_alias claude") {
				t.Fatalf("self-referential bash alias failed:\n%s", got)
			}
		})
	}

	// 6. Zsh integration (if zsh is installed): verify self-referential alias and
	//    function re-sourcing do not corrupt __argo_auto_cli_fn.
	if zshBin, err := exec.LookPath("zsh"); err == nil {
		runZsh := func(snippet string, extraEnv ...string) string {
			t.Helper()
			cmd := exec.Command(zshBin, "-f", "-c", "setopt aliases\n"+snippet)
			cmd.Env = append([]string{"PATH=" + testisolate.Path(fakeBinDir), "HOME=" + dir}, extraEnv...)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("zsh failed: %v\n%s", err, out)
			}
			return strings.TrimSpace(string(out))
		}
		got := runZsh(fmt.Sprintf(`alias claude='FOO=1 claude --model opus'
. %q
claude hi
ec=$?
echo "EC=$ec AFTER=${ARGO_NO_AUTO_MANAGE:-unset}"
alias claude
`, selfAliasFile), "LOOM_TERMINAL_ID=t1")
		if !strings.Contains(got, "SELF_CLAUDE:FOO=1:--model opus hi") || !strings.Contains(got, "EC=9 AFTER=unset") || !strings.Contains(got, "__argo_auto_cli_alias claude") {
			t.Fatalf("self-referential zsh alias failed:\n%s", got)
		}
		gotFn := runZsh(fmt.Sprintf(`myfn() { echo "ZSH_FN:$*"; }
. %q
. %q
myfn a1
echo "AFTER=${ARGO_NO_AUTO_MANAGE:-unset}"
myfn() { echo "ZSH_REDEF:$*"; }
myfn a2
typeset -f __argo_auto_cli_fn | grep -q __argo_orig_fn_ && echo "HELPER_INTACT"
`, aliasFile, aliasFile), "LOOM_TERMINAL_ID=t1")
		if !strings.Contains(gotFn, "ZSH_FN:a1") || !strings.Contains(gotFn, "AFTER=unset") || !strings.Contains(gotFn, "ZSH_REDEF:a2") || !strings.Contains(gotFn, "HELPER_INTACT") {
			t.Fatalf("zsh function wrapping/re-sourcing failed:\n%s", gotFn)
		}
	}
}

func TestHCSessionOnReleaseAgentNilGuardAndGenGuard(t *testing.T) {
	t.Parallel()
	// Nil fc / empty addr must not panic on OnReleaseAgent and returns os.ErrClosed on OnAttachAgent.
	s := &hcSession{}
	s.OnReleaseAgent()
	if err := s.OnAttachAgent("r1", "l1"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("nil fc OnAttachAgent = %v, want os.ErrClosed", err)
	}
}

func TestLateReleaseAfterNextLaunch(t *testing.T) {
	term := newTestTerminal(nil, Info{ID: "t1", Alive: true, Title: "first", Agent: json.RawMessage(`{"run":"same","launch":"first"}`)}, 1024)
	term.prevAutoTitle = "sh"
	c := &client{}
	term.clients[c] = struct{}{}
	events := make(chan Event, 4)
	s := &Server{terms: map[string]*terminal{"t1": term}, subs: map[chan Event]net.Conn{events: nil}}
	first := term.demoteInPlaceLocked()
	// The first release is waiting for persistence. The next launch starts
	// and can even finish on the same shell before that flush returns.
	term.meta.Agent = json.RawMessage(`{"run":"same","launch":"second"}`)
	term.meta.EndedAgent = nil
	s.emitAgentReleased(term, first)
	second := term.demoteInPlaceLocked()
	s.emitAgentReleased(term, first)
	if len(c.events) != 0 || len(events) != 0 {
		t.Errorf("stale release: %d stream events, %d subscriber events", len(c.events), len(events))
	}
	s.emitAgentReleased(term, second)
	if len(c.events) != 1 || c.events[0].ev.Type != "agent-released" || len(events) != 1 || (<-events).Run != "same" {
		t.Error("current launch must release once on both streams")
	}
}
