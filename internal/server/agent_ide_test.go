package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/ide"
)

// noopBridge satisfies ide.Bridge for the lock/env lifecycle test.
type noopBridge struct{}

func (noopBridge) IDEOpen(context.Context, string, string, string, bool, bool, int, int) error {
	return nil
}
func (noopBridge) IDEDiff(context.Context, string, string, string, string, string, string, bool, bool) error {
	return nil
}
func (noopBridge) IDEDiagnostics(context.Context, string, string, string) ([]byte, error) {
	return []byte("[]"), nil
}
func (noopBridge) IDECloseTab(context.Context, string, string, string) error { return nil }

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
		Bridge: noopBridge{},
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
