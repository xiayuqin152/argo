package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ide"
	"loom/internal/ptyd"
	"loom/internal/restore"
	"loom/internal/uibus"
)

// TestAgentIDESessionLifecycle drives the real createAgent path: a Claude
// profile gets a lock file and session environment, and the lock is removed
// when its terminal goes away.
func TestAgentIDESessionLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakecc"), "#!/bin/sh\necho \"IDE=$CLAUDE_CODE_SSE_PORT AUTO=$CLAUDE_CODE_AUTO_CONNECT_IDE SKIP=$CLAUDE_CODE_IDE_SKIP_AUTO_INSTALL\"\nexec sleep 60\n")
	os.Chmod(filepath.Join(bin, "fakecc"), 0755)

	// StartGrace is short so the removal below is quick, which makes it too
	// short to cover a loaded machine between StartSession and the terminal
	// appearing in ptyd's list: a janitor tick in that gap would remove the
	// lock under the test. Live fails (the Manager then keeps every session)
	// until the test has read the lock, and judges only after that.
	var judging atomic.Bool
	m, err := ide.New(ide.Options{
		Bridge: uibus.New(e.s.WS),
		Live: func() (map[string]bool, error) {
			if !judging.Load() {
				return nil, errors.New("terminal not confirmed yet")
			}
			return e.s.LiveAgents()
		},
		StartGrace: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	e.s.AgentIDE = func(run, engine, ws, context, cwd string) ([]string, error) {
		roots, err := e.s.WorkspaceRoots(ws)
		if err != nil {
			return nil, err
		}
		ri := make([]ide.Root, len(roots))
		for i, r := range roots {
			ri[i] = ide.Root{Path: r.Path}
		}
		return m.StartSession(run, ide.SessionInfo{WorkspaceID: ws, Context: context, CWD: cwd, Roots: ri})
	}

	a, _ := e.repos()
	ws := e.workspace(a)
	var term terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, &term)
	conn, _, err := e.dial("/api/terminals/"+term.ID+"/io", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	screen, _ := readScreen(t, conn, "IDE=")
	var port int
	for _, line := range strings.Split(screen, "\n") {
		if strings.HasPrefix(line, "IDE=") {
			fmt.Sscanf(line, "IDE=%d AUTO=true SKIP=true", &port)
		}
	}
	if port == 0 {
		t.Fatalf("IDE env missing in %q", screen)
	}
	lock := filepath.Join(e.home, ".claude", "ide", fmt.Sprintf("%d.lock", port))
	raw, err := os.ReadFile(lock)
	if err != nil {
		t.Fatalf("lock file: %v", err)
	}
	if !strings.Contains(string(raw), `"ideName": "Argo"`) || !strings.Contains(string(raw), `"transport": "ws"`) {
		t.Fatalf("lock content %s", raw)
	}

	// Deleting the agent terminal makes the session janitor remove the lock.
	judging.Store(true)
	if w := e.do(http.MethodDelete, "/api/terminals/"+term.ID, nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("delete terminal: %d %s", w.Code, w.Body)
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		if _, err := os.Stat(lock); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lock still present after the terminal went away")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAgentIDERestartAndTerminalCloseLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{LoadEvery: 10 * time.Millisecond, PollEvery: 50 * time.Millisecond, QueueEvery: 20 * time.Millisecond, EnterDelay: 5 * time.Millisecond})
	fakeAgent(t, e)
	bin := filepath.Dir(e.s.Exe)
	write(t, filepath.Join(bin, "fakeccrestart"), "#!/bin/sh\necho \"IDE=$CLAUDE_CODE_SSE_PORT AUTO=$CLAUDE_CODE_AUTO_CONNECT_IDE\" >> \"$LOOM_RUN_DIR/ide.log\"\nexec sleep 60\n")
	os.Chmod(filepath.Join(bin, "fakeccrestart"), 0755)
	write(t, filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom", "config.json"), `{"profiles":[{"name":"Fake CC Restart","engine":"claude","command":"fakeccrestart"}]}`)

	// Use a long StartGrace so any removal is guaranteed to come from explicit
	// replacement / StopAgentIDE / OnAgentTerminalClosed, not the janitor.
	m, err := ide.New(ide.Options{
		Bridge:     uibus.New(e.s.WS),
		Live:       e.s.LiveAgents,
		StartGrace: 10 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	var closedCalls atomic.Int32
	e.s.AgentIDE = func(run, engine, ws, context, cwd string) ([]string, error) {
		if engine != "claude" {
			return nil, nil
		}
		roots, err := e.s.WorkspaceRoots(ws)
		if err != nil {
			return nil, err
		}
		ri := make([]ide.Root, len(roots))
		for i, r := range roots {
			ri[i] = ide.Root{Path: r.Path}
		}
		return m.StartSession(run, ide.SessionInfo{WorkspaceID: ws, Context: context, CWD: cwd, Roots: ri})
	}
	e.s.StopAgentIDE = m.StopSession
	e.s.OnAgentTerminalClosed = func(ws, run string) {
		closedCalls.Add(1)
		m.StopSession(run)
	}
	rs := restore.New(restore.Options{PTY: func() *ptyd.Client { return e.s.PTY }, WS: e.s.WS, Launch: e.s.LaunchAgent, WithManifest: e.s.WithManifest})
	e.s.ReopenAgent = rs.Reopen
	e.s.AgentResumable = restore.Resumable

	a, _ := e.repos()
	ws := e.workspace(a)
	var term1 terminalView
	e.api(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC Restart", "context": "root:" + a}, &term1)
	run := term1.Agent.Run

	waitIDELines := func(want int) []int {
		t.Helper()
		dir, _ := store.Dir(run)
		deadline := time.Now().Add(10 * time.Second)
		for {
			b, _ := os.ReadFile(filepath.Join(dir, "ide.log"))
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if strings.TrimSpace(string(b)) != "" && len(lines) >= want {
				ports := make([]int, 0, len(lines))
				for _, line := range lines {
					var p int
					fmt.Sscanf(line, "IDE=%d AUTO=true", &p)
					ports = append(ports, p)
				}
				terms, err := e.s.agentTerminals()
				if err != nil {
					t.Fatal(err)
				}
				info := terms[run]
				mf, _ := store.Manifest(run)
				if err := store.Write(run, "runtime.json", model.Runtime{LaunchID: mf.LaunchID, PID: info.PID, ProcessStart: providers.ProcessStart(info.PID), Started: time.Now()}); err != nil {
					t.Fatal(err)
				}
				return ports
			}
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %d IDE log lines: %q", want, string(b))
			}
			time.Sleep(25 * time.Millisecond)
		}
	}

	ports1 := waitIDELines(1)
	if ports1[0] == 0 {
		t.Fatalf("first launch missing IDE port: %v", ports1)
	}
	lock1 := filepath.Join(e.home, ".claude", "ide", fmt.Sprintf("%d.lock", ports1[0]))
	if _, err := os.Stat(lock1); err != nil {
		t.Fatalf("first lock missing: %v", err)
	}

	// Mark the run resumable (first Claude transcript turn) and restart it.
	mf, err := store.Manifest(run)
	if err != nil {
		t.Fatal(err)
	}
	sid := providers.BindExplicit(mf).SessionID
	write(t, providers.ClaudeTranscriptPath(providers.NativeHome(mf), mf.CWD, sid), `{"type":"user","cwd":"`+mf.CWD+`"}`+"\n")

	var restarted restartResult
	e.api(http.MethodPost, "/api/agents/"+run+"/restart", map[string]any{"force": true}, &restarted)
	ports2 := waitIDELines(2)
	if ports2[1] == 0 || ports2[1] == ports1[0] {
		t.Fatalf("restarted launch did not receive a fresh IDE port: %v", ports2)
	}
	lock2 := filepath.Join(e.home, ".claude", "ide", fmt.Sprintf("%d.lock", ports2[1]))
	if _, err := os.Stat(lock1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old lock %s leaked across restart: %v", lock1, err)
	}
	if _, err := os.Stat(lock2); err != nil {
		t.Fatalf("new lock %s missing after restart: %v", lock2, err)
	}
	if got := closedCalls.Load(); got != 0 {
		t.Fatalf("OnAgentTerminalClosed fired %d times during restart, want 0", got)
	}

	// Closing the restarted terminal immediately removes lock2 via StopAgentIDE / OnAgentTerminalClosed.
	if w := e.do(http.MethodDelete, "/api/terminals/"+restarted.Terminal.ID, nil, bearer); w.Code != http.StatusOK {
		t.Fatalf("delete restarted terminal: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(lock2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lock %s not removed immediately on terminal close: %v", lock2, err)
	}
	if got := closedCalls.Load(); got != 1 {
		t.Fatalf("OnAgentTerminalClosed calls = %d, want 1", got)
	}
}

func TestLaunchAgentFailureRollsBackIDEWithoutClosingBrowserResources(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	fakeAgent(t, e)
	m, err := ide.New(ide.Options{Bridge: uibus.New(e.s.WS), StartGrace: 10 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	var createdPort int
	var closedCalls atomic.Int32
	var stopCalls atomic.Int32
	e.s.AgentIDE = func(run, engine, ws, context, cwd string) ([]string, error) {
		env, err := m.StartSession(run, ide.SessionInfo{WorkspaceID: ws, Context: context, CWD: cwd, Roots: []ide.Root{{Path: cwd}}})
		if err == nil {
			for _, kv := range env {
				if strings.HasPrefix(kv, "CLAUDE_CODE_SSE_PORT=") {
					fmt.Sscanf(kv, "CLAUDE_CODE_SSE_PORT=%d", &createdPort)
				}
			}
		}
		return env, err
	}
	e.s.StopAgentIDE = func(run string) {
		stopCalls.Add(1)
		m.StopSession(run)
	}
	e.s.OnAgentTerminalClosed = func(ws, run string) {
		closedCalls.Add(1)
	}
	e.s.AgentEnv = func(model.Manifest) ([]string, error) {
		return nil, errors.New("injected launch failure after AgentIDE")
	}

	a, _ := e.repos()
	ws := e.workspace(a)
	if w := e.do(http.MethodPost, "/api/agents", map[string]any{"ws": ws, "cwd": a, "profile": "Fake CC"}, bearer); w.Code != http.StatusInternalServerError {
		t.Fatalf("expected launch failure, got %d %s", w.Code, w.Body)
	}
	if createdPort == 0 {
		t.Fatal("AgentIDE did not start")
	}
	if stopCalls.Load() != 1 {
		t.Fatalf("StopAgentIDE calls = %d, want 1", stopCalls.Load())
	}
	if closedCalls.Load() != 0 {
		t.Fatalf("OnAgentTerminalClosed calls = %d, want 0", closedCalls.Load())
	}
	lock := filepath.Join(e.home, ".claude", "ide", fmt.Sprintf("%d.lock", createdPort))
	if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rolled-back IDE lock %s still exists: %v", lock, err)
	}
}
