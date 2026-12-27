package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/ptyd"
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

func fakePTYForSubmitTest(t *testing.T, handle func(req ptyd.Request) ptyd.Response) *ptyd.Client {
	t.Helper()
	return fakePTYWithHello(t, func() *ptyd.Response {
		return &ptyd.Response{OK: true, Version: ptyd.Version}
	}, handle)
}

func fakePTYWithHello(t *testing.T, hello func() *ptyd.Response, handle func(ptyd.Request) ptyd.Response) *ptyd.Client {
	t.Helper()
	// t.TempDir includes the full subtest name, which can exceed the Unix
	// socket path limit. Match newEnv's short socket root and clean it after
	// the listener and all connection goroutines have stopped.
	dir, err := os.MkdirTemp("/tmp", "submit-lock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "submit.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, _, err := ptyd.ReadFrame(c); err != nil {
					return
				}
				reply := hello()
				if reply == nil || ptyd.WriteJSON(c, reply) != nil || !reply.OK {
					return
				}
				_, data, err := ptyd.ReadFrame(c)
				if err != nil {
					return
				}
				var req ptyd.Request
				if json.Unmarshal(data, &req) != nil {
					return
				}
				_ = ptyd.WriteJSON(c, handle(req))
			}(conn)
		}
	}()
	return &ptyd.Client{Socket: sock}
}

func TestSubmitLockWarmFastPathAndDropGenConcurrency(t *testing.T) {
	t.Parallel()

	t.Run("warm lockSubmit issues 0 PTY.Get and does not block behind slow cold PTY.Get or dropSubmitLock", func(t *testing.T) {
		var mu sync.Mutex
		exists := map[string]bool{"warm": true, "cold": true}
		var warmGets, coldGets atomic.Int32
		coldEntered := make(chan struct{})
		coldRelease := make(chan struct{})

		client := fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if req.Op != "get" {
				return ptyd.Response{OK: true}
			}
			switch req.ID {
			case "warm":
				warmGets.Add(1)
			case "cold":
				if coldGets.Add(1) == 1 {
					close(coldEntered)
					<-coldRelease
				}
			}
			mu.Lock()
			ok := exists[req.ID]
			mu.Unlock()
			if !ok {
				return ptyd.Response{Error: "terminal not found"}
			}
			return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}}
		})
		s := &Server{PTY: client}

		// Cold prime for "warm": exactly 1 PTY.Get.
		u := s.lockSubmit("warm")
		u()
		if warmGets.Load() != 1 {
			t.Fatalf("cold warmGets = %d, want 1", warmGets.Load())
		}

		// Start a slow cold lockSubmit on "cold" that stalls inside PTY.Get.
		coldDone := make(chan struct{})
		go func() {
			defer close(coldDone)
			release := s.lockSubmit("cold")
			release()
		}()
		<-coldEntered

		// Warm lockSubmit on "warm" MUST proceed immediately with 0 additional PTY.Get calls.
		warmDone := make(chan struct{})
		go func() {
			defer close(warmDone)
			for range 5 {
				rel := s.lockSubmit("warm")
				rel()
			}
		}()
		select {
		case <-warmDone:
		case <-time.After(time.Second):
			close(coldRelease)
			t.Fatal("warm lockSubmit blocked behind slow cold PTY.Get on another terminal")
		}
		if warmGets.Load() != 1 {
			close(coldRelease)
			t.Fatalf("warm lockSubmit issued extra PTY.Get calls: %d, want 1", warmGets.Load())
		}

		// dropSubmitLock on an unrelated terminal MUST NOT block on in-flight PTY.Get.
		dropDone := make(chan struct{})
		go func() {
			defer close(dropDone)
			s.dropSubmitLock("warm")
		}()
		select {
		case <-dropDone:
		case <-time.After(time.Second):
			close(coldRelease)
			t.Fatal("dropSubmitLock blocked on in-flight PTY.Get")
		}

		close(coldRelease)
		<-coldDone
		s.dropSubmitLock("cold")
		if n := submitLockCount(s); n != 0 {
			t.Fatalf("leftover submit locks = %d, want 0", n)
		}
	})

	t.Run("cold-miss racing dropSubmitLock leaves 0 leaked entries", func(t *testing.T) {
		var mu sync.Mutex
		alive := true
		entered := make(chan struct{})
		release := make(chan struct{})
		var gets atomic.Int32

		client := fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			n := gets.Add(1)
			mu.Lock()
			ok := alive
			mu.Unlock()
			if n == 1 {
				close(entered)
				<-release
				// Simulate Get succeeding just before terminal removal completed.
				return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}}
			}
			if !ok {
				return ptyd.Response{Error: "terminal not found"}
			}
			return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}}
		})
		s := &Server{PTY: client}

		done := make(chan struct{})
		go func() {
			defer close(done)
			rel := s.lockSubmit("raced")
			rel()
		}()
		<-entered

		// Terminal is removed while cold-miss PTY.Get is in flight.
		mu.Lock()
		alive = false
		mu.Unlock()
		s.dropSubmitLock("raced")
		close(release)
		<-done

		if gets.Load() < 2 {
			t.Fatalf("expected retry after submitDropGen bump, got %d PTY.Get calls", gets.Load())
		}
		if n := submitLockCount(s); n != 0 {
			t.Fatalf("cold-miss racing dropSubmitLock leaked %d lock(s)", n)
		}
	})

	t.Run("closed draining lock is never overwritten", func(t *testing.T) {
		var alive atomic.Bool
		alive.Store(true)
		client := fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if !alive.Load() {
				return ptyd.Response{Error: "terminal not found"}
			}
			return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, Alive: true}}
		})
		s := &Server{PTY: client}

		held := s.lockSubmit("drain")
		s.submitMu.Lock()
		orig := s.submitLocks["drain"]
		s.submitMu.Unlock()

		// Close while held: fake PTY reports terminal not found and lock stays
		// draining in map with closed=true, waiters=1.
		alive.Store(false)
		s.dropSubmitLock("drain")

		// Another lockSubmit must return no-op and never overwrite orig or bump waiters.
		noop := s.lockSubmit("drain")
		noop()
		s.submitMu.Lock()
		cur := s.submitLocks["drain"]
		waiters := 0
		if cur != nil {
			waiters = cur.waiters
		}
		s.submitMu.Unlock()
		if cur != orig || waiters != 1 {
			t.Fatalf("draining lock mutated: same=%v waiters=%d, want true/1", cur == orig, waiters)
		}

		held()
		if n := submitLockCount(s); n != 0 {
			t.Fatalf("after draining lock released: %d entries, want 0", n)
		}
	})

	t.Run("reused external id reopens draining lock and serializes beginCompact", func(t *testing.T) {
		var alive atomic.Bool
		alive.Store(true)
		client := fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if !alive.Load() {
				return ptyd.Response{Error: "terminal not found"}
			}
			return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, External: true, Alive: true}}
		})
		s := &Server{PTY: client}

		unlockA := s.lockSubmit("hc-t1")
		s.submitMu.Lock()
		orig := s.submitLocks["hc-t1"]
		s.submitMu.Unlock()

		// Delete old hc-t1 while Request A is in flight; herdr-core immediately
		// reuses address t1 so fake PTY still serves a live hc-t1.
		s.dropSubmitLock("hc-t1")

		now := time.Now()
		u := &terminalUnmanaged{
			identity: terminalAgentIdentity{Engine: "claude", PID: 1001, Start: "s1", Started: now, Session: "sess-reused"},
			Usage:    &usageView{Context: 180000},
		}

		reqBStarted := make(chan struct{})
		reqBAcquired := make(chan struct{})
		reqBRelease := make(chan struct{})
		reqBDone := make(chan error, 1)
		go func() {
			close(reqBStarted)
			unlockB, err := s.lockSubmitContext(context.Background(), "hc-t1")
			if err != nil {
				reqBDone <- err
				return
			}
			defer unlockB()
			close(reqBAcquired)
			p, why := s.beginCompact("hc-t1", u, now)
			if p == nil || why != "" {
				reqBDone <- fmt.Errorf("beginCompact failed: p=%v why=%q", p, why)
				return
			}
			// A duplicate beginCompact on the same identity while pending must be refused.
			if dup, dupWhy := s.beginCompact("hc-t1", u, now); dup != nil || dupWhy == "" {
				reqBDone <- fmt.Errorf("duplicate beginCompact not rejected: dup=%v why=%q", dup, dupWhy)
				return
			}
			<-reqBRelease
			reqBDone <- nil
		}()
		<-reqBStarted

		// Wait until Request B has probed PTY, reopened orig, and queued on orig.mu.
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.submitMu.Lock()
			cur := s.submitLocks["hc-t1"]
			ready := cur == orig && !cur.closed && cur.waiters == 2
			s.submitMu.Unlock()
			if ready {
				break
			}
			time.Sleep(time.Millisecond)
		}
		// Request B must still be blocked behind Request A (serialization preserved).
		select {
		case <-reqBAcquired:
			t.Fatal("Request B acquired submit lock while Request A still held it")
		default:
		}

		// Releasing Request A must keep orig in s.submitLocks and unblock Request B.
		unlockA()
		select {
		case <-reqBAcquired:
		case <-time.After(2 * time.Second):
			t.Fatal("Request B did not acquire reopened submit lock after Request A released")
		}

		// Request C must also serialize behind Request B on the same mutex.
		reqCAcquired := make(chan struct{})
		reqCDone := make(chan struct{})
		go func() {
			defer close(reqCDone)
			unlockC := s.lockSubmit("hc-t1")
			close(reqCAcquired)
			unlockC()
		}()
		time.Sleep(20 * time.Millisecond)
		select {
		case <-reqCAcquired:
			t.Fatal("Request C acquired submit lock while Request B still held it")
		default:
		}

		close(reqBRelease)
		if err := <-reqBDone; err != nil {
			t.Fatal(err)
		}
		select {
		case <-reqCAcquired:
		case <-time.After(2 * time.Second):
			t.Fatal("Request C did not acquire submit lock after Request B released")
		}
		<-reqCDone

		// Finally close hc-t1 for real and confirm the lock is reaped.
		alive.Store(false)
		s.dropSubmitLock("hc-t1")
		if n := submitLockCount(s); n != 0 {
			t.Fatalf("after final hc-t1 close: %d lock entries, want 0", n)
		}
	})

	t.Run("transient error while draining still serializes and reaps without leak", func(t *testing.T) {
		var failTransient atomic.Bool
		client := fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			if failTransient.Load() {
				return ptyd.Response{Error: "temporary ipc failure"}
			}
			return ptyd.Response{OK: true, Terminal: &ptyd.Info{ID: req.ID, External: true, Alive: true}}
		})
		s := &Server{PTY: client}

		unlockA := s.lockSubmit("hc-transient")
		failTransient.Store(true)
		s.dropSubmitLock("hc-transient")

		reqBAcquired := make(chan struct{})
		reqBDone := make(chan struct{})
		go func() {
			defer close(reqBDone)
			unlockB := s.lockSubmit("hc-transient")
			close(reqBAcquired)
			unlockB()
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.submitMu.Lock()
			l := s.submitLocks["hc-transient"]
			ready := l != nil && l.closed && l.waiters == 2
			s.submitMu.Unlock()
			if ready {
				break
			}
			time.Sleep(time.Millisecond)
		}
		select {
		case <-reqBAcquired:
			t.Fatal("Request B bypassed draining lock during transient PTY error")
		default:
		}
		unlockA()
		select {
		case <-reqBAcquired:
		case <-time.After(2 * time.Second):
			t.Fatal("Request B did not unblock after Request A released")
		}
		<-reqBDone
		if n := submitLockCount(s); n != 0 {
			t.Fatalf("transient draining lock leaked %d entries, want 0", n)
		}
	})
}

func TestBeginCompactMissingLockRefusesWithoutPanic(t *testing.T) {
	now := time.Now()
	u := &terminalUnmanaged{
		identity: terminalAgentIdentity{Engine: "claude", PID: 42, Start: "s", Started: now, Session: "sess"},
		Usage:    &usageView{Context: 200000},
	}
	s := &Server{}
	p, why := s.beginCompact("hc-gone", u, now)
	if p != nil || why == "" {
		t.Fatalf("beginCompact with nil lock = (%v, %q), want (nil, non-empty refusal)", p, why)
	}
}
