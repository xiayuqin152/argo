package ide

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func envPort(t *testing.T, env []string) int {
	t.Helper()
	for _, kv := range env {
		if strings.HasPrefix(kv, "CLAUDE_CODE_SSE_PORT=") {
			var port int
			fmt.Sscanf(kv, "CLAUDE_CODE_SSE_PORT=%d", &port)
			if port > 0 {
				return port
			}
		}
	}
	t.Fatalf("no CLAUDE_CODE_SSE_PORT in %v", env)
	return 0
}

func TestStartSessionReplacesExistingAtomically(t *testing.T) {
	home, root := testEnv(t)
	lockDir := filepath.Join(home, ".claude", "ide")
	file := filepath.Join(root, "main.go")
	if err := os.WriteFile(file, []byte("package main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, &fakeBridge{}, nil)

	env1, err := m.StartSession("run1", SessionInfo{
		WorkspaceID: "w1", Context: "root:" + root, CWD: root, Roots: []Root{{Path: root}},
	})
	if err != nil {
		t.Fatalf("first StartSession: %v", err)
	}
	port1 := envPort(t, env1)
	m.mu.Lock()
	s1 := m.sessions["run1"]
	m.mu.Unlock()
	if s1 == nil {
		t.Fatal("s1 not registered")
	}

	// Put s1 into manualContext so we verify replacement resets manualContext
	// for the fresh Claude process and cleanly serializes on <state>/ide/run1.json.
	if err := s1.useManualContext(context.Background(), file); err != nil {
		t.Fatalf("useManualContext on s1: %v", err)
	}
	if !s1.isManualContext() {
		t.Fatal("s1 manualContext should be true")
	}

	// Hold s1.manualMu briefly from another goroutine while calling StartSession
	// to verify atomic replacement wakes/waits on s1.manualMu before writing s2.saved.
	s1.manualMu.Lock()
	var (
		env2 []string
		err2 error
		wg   sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		env2, err2 = m.StartSession("run1", SessionInfo{
			WorkspaceID: "w1", Context: "root:" + root, CWD: root, Roots: []Root{{Path: root}},
		})
	}()
	select {
	case <-s1.done:
	case <-time.After(2 * time.Second):
		s1.manualMu.Unlock()
		t.Fatal("StartSession did not signalClose old session before waiting on manualMu")
	}
	s1.manualMu.Unlock()
	wg.Wait()
	if err2 != nil {
		t.Fatalf("replacement StartSession failed: %v", err2)
	}
	port2 := envPort(t, env2)
	if port2 == port1 {
		t.Fatalf("replacement reused old port %d", port1)
	}

	// Late manualContext call on s1 must return errSessionClosed without touching s2's saved file.
	if err := s1.useManualContext(context.Background(), file); !errors.Is(err, errSessionClosed) {
		t.Fatalf("late useManualContext on replaced s1 = %v, want errSessionClosed", err)
	}

	m.mu.Lock()
	s2 := m.sessions["run1"]
	m.mu.Unlock()
	if s2 == nil || s2 == s1 {
		t.Fatal("m.sessions[run1] was not replaced")
	}
	if s2.isManualContext() {
		t.Fatal("replacement session inherited manualContext=true")
	}

	// Old lock file must be gone; new lock file must exist; old listener must refuse dials.
	if _, err := os.Stat(filepath.Join(lockDir, fmt.Sprintf("%d.lock", port1))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old lock file still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lockDir, fmt.Sprintf("%d.lock", port2))); err != nil {
		t.Fatalf("new lock file missing: %v", err)
	}
	if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port1), 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatalf("old listener on port %d still accepting", port1)
	}

	// Saved record must describe s2 with ManualContext=false.
	sdir, err := savedDir()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(sdir, "run1.json"))
	if err != nil {
		t.Fatalf("saved record missing: %v", err)
	}
	var got saved
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Port != port2 || got.Token != s2.Token || got.ManualContext {
		t.Fatalf("saved record = %+v, want port=%d token=%s manualContext=false", got, port2, s2.Token)
	}
}

func TestRestoreDoesNotClobberActiveStartSession(t *testing.T) {
	home, root := testEnv(t)
	lockDir := filepath.Join(home, ".claude", "ide")
	m := newTestManager(t, &fakeBridge{}, nil)

	env, err := m.StartSession("run1", SessionInfo{
		WorkspaceID: "w1", Context: "root:" + root, CWD: root, Roots: []Root{{Path: root}},
	})
	if err != nil {
		t.Fatal(err)
	}
	port1 := envPort(t, env)
	m.mu.Lock()
	s1 := m.sessions["run1"]
	m.mu.Unlock()

	// Restore with a live run already in m.sessions must leave s1 untouched.
	m.Restore(map[string]bool{"run1": true})
	m.mu.Lock()
	cur := m.sessions["run1"]
	m.mu.Unlock()
	if cur != s1 || cur.Port != port1 {
		t.Fatalf("Restore clobbered active session: cur=%v want=%v", cur, s1)
	}

	// Calling open with replace=false (Restore's path) directly must reject duplicate.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stalePort := ln.Addr().(*net.TCPAddr).Port
	if _, err := m.open(saved{
		Run: "run1", Port: stalePort, Token: "stale-token",
		WS: "w1", Context: "root:" + root, CWD: root, Roots: []string{root},
	}, ln, lockDir, false); err == nil {
		t.Fatal("open(replace=false) replaced an active session")
	}
	m.mu.Lock()
	cur = m.sessions["run1"]
	m.mu.Unlock()
	if cur != s1 {
		t.Fatal("failed replace=false open modified m.sessions[run1]")
	}
}

func TestReapAndRollbackUsePointerIdentity(t *testing.T) {
	home, root := testEnv(t)
	lockDir := filepath.Join(home, ".claude", "ide")
	var m *Manager
	replaced := make(chan struct{}, 1)
	var err error
	m, err = New(Options{
		Bridge:     &fakeBridge{},
		StartGrace: 20 * time.Millisecond,
		Live: func() (map[string]bool, error) {
			// Simulate StartSession replacing run1 while reap()'s Live() probe runs.
			if _, serr := m.StartSession("run1", SessionInfo{
				WorkspaceID: "w1", Context: "root:" + root, CWD: root, Roots: []Root{{Path: root}},
			}); serr != nil {
				return nil, serr
			}
			select {
			case replaced <- struct{}{}:
			default:
			}
			return map[string]bool{"run1": false}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })

	if _, err := m.StartSession("run1", SessionInfo{
		WorkspaceID: "w1", Context: "root:" + root, CWD: root, Roots: []Root{{Path: root}},
	}); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	s1 := m.sessions["run1"]
	s1.started = time.Now().Add(-time.Second)
	m.mu.Unlock()

	m.reap()
	select {
	case <-replaced:
	default:
		t.Fatal("Live callback did not run")
	}

	m.mu.Lock()
	s2 := m.sessions["run1"]
	m.mu.Unlock()
	if s2 == nil || s2 == s1 {
		t.Fatalf("reap stopped brand-new replacement session: s2=%v", s2)
	}
	if _, err := os.Stat(filepath.Join(lockDir, fmt.Sprintf("%d.lock", s2.Port))); err != nil {
		t.Fatalf("replacement lock removed: %v", err)
	}

	// Pointer-guarded stopSessionIf with stale s1 must NOT stop s2.
	m.stopSessionIf("run1", s1)
	m.mu.Lock()
	still := m.sessions["run1"]
	m.mu.Unlock()
	if still != s2 {
		t.Fatal("stopSessionIf(s1) stopped replacement s2")
	}
}
