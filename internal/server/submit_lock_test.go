package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func submitLockCount(s *Server) int {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	return len(s.submitLocks)
}

// A live terminal keeps its lock entry across submits; deleting it drops the
// entry, so closed terminals do not accumulate one mutex each forever
// (bughunt2 #8).
func TestSubmitLockRemovedWithTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh"}}, &term)
	unlock := e.s.lockSubmit(term.ID)
	if n := submitLockCount(e.s); n != 1 {
		t.Fatalf("after one submit: %d lock entries, want 1", n)
	}
	unlock()
	// The terminal is still live: its entry stays for the next submit.
	if n := submitLockCount(e.s); n != 1 {
		t.Fatalf("a live terminal lost its lock between submits: %d entries", n)
	}
	unlock = e.s.lockSubmit(term.ID) // reuses the same entry
	unlock()
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	if n := submitLockCount(e.s); n != 0 {
		t.Fatalf("deleting the terminal left %d submit lock(s)", n)
	}
}

// Closing a terminal while a submit is between its paste and its Enter must
// not replace the lock: the waiting submit keeps the same mutex, so the
// paste→Enter ordering is preserved; the entry is reaped once it finishes.
func TestSubmitLockKeptWhileSubmitInFlight(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh"}}, &term)
	held := e.s.lockSubmit(term.ID)

	acquired := make(chan struct{})
	go func() {
		unlock := e.s.lockSubmit(term.ID)
		close(acquired)
		unlock()
	}()
	select {
	case <-acquired:
		t.Fatal("the second submit entered while the first still held the lock")
	case <-time.After(50 * time.Millisecond):
	}
	e.s.submitMu.Lock()
	l := e.s.submitLocks[term.ID]
	waiters := 0
	if l != nil {
		waiters = l.waiters
	}
	e.s.submitMu.Unlock()
	if waiters != 2 {
		t.Fatalf("waiters=%d, want 2 (one holding, one waiting)", waiters)
	}

	// The terminal is closed while both submits reference the lock.
	e.api(http.MethodDelete, "/api/terminals/"+term.ID, nil, nil)
	if n := submitLockCount(e.s); n != 1 {
		t.Fatalf("closing with an in-flight submit removed the lock: %d entries", n)
	}
	held() // the first submit's paste→Enter finishes
	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		t.Fatal("the waiting submit never acquired the same lock")
	}
	deadline := time.Now().Add(2 * time.Second)
	for submitLockCount(e.s) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("the lock survived its last submit: %d entries", submitLockCount(e.s))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Different terminals keep independent locks: two submits on two terminals
// proceed in parallel, while submits on one terminal stay serialised.
func TestSubmitLocksArePerTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	var a, b terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh"}}, &a)
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh"}}, &b)
	unlockA := e.s.lockSubmit(a.ID)
	unlockB := e.s.lockSubmit(b.ID) // held at the same time as A's
	if n := submitLockCount(e.s); n != 2 {
		t.Fatalf("two terminals: %d lock entries, want 2", n)
	}
	blocked := make(chan struct{})
	go func() {
		unlock := e.s.lockSubmit(a.ID)
		close(blocked)
		unlock()
	}()
	select {
	case <-blocked:
		t.Fatal("a second submit on terminal A did not wait for the first")
	case <-time.After(50 * time.Millisecond):
	}
	unlockB()
	unlockA()
	select {
	case <-blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("the second submit on terminal A never ran")
	}
	e.api(http.MethodDelete, "/api/terminals/"+a.ID, nil, nil)
	e.api(http.MethodDelete, "/api/terminals/"+b.ID, nil, nil)
	if n := submitLockCount(e.s); n != 0 {
		t.Fatalf("after closing both terminals: %d lock entries", n)
	}
}

// A late submit for a removed or never-existing id is still a 404, but it must
// not allocate a lock that no future terminal close can reclaim.
func TestSubmitLockIgnoresMissingTerminal(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("ghost-%d", i)
		w := e.do(http.MethodPost, "/api/terminals/"+id+"/input", map[string]any{"data": "x", "submit": true}, bearer)
		if w.Code != http.StatusNotFound {
			t.Fatalf("submit to %s: HTTP %d, want 404", id, w.Code)
		}
	}
	if n := submitLockCount(e.s); n != 0 {
		t.Fatalf("missing terminals left %d submit locks", n)
	}
}

// Agent restart, profile switch, scheduled cleanup and restore all call
// PTY.Kill directly. Its common removal callback must reap the same state as
// the HTTP DELETE path, without fixing each caller separately.
func TestSubmitLockRemovedByPTYKill(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	root, _ := e.repos()
	ws := e.workspace(root)
	var term terminalView
	e.api(http.MethodPost, "/api/terminals", map[string]any{"ws": ws, "cwd": root, "command": []string{"/bin/sh"}}, &term)
	unlock := e.s.lockSubmit(term.ID)
	unlock()
	if n := submitLockCount(e.s); n != 1 {
		t.Fatalf("live terminal has %d lock entries, want 1", n)
	}
	if err := e.s.PTY.Kill(term.ID); err != nil {
		t.Fatal(err)
	}
	if n := submitLockCount(e.s); n != 0 {
		t.Fatalf("PTY.Kill left %d submit locks", n)
	}
}
