package server

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
	"loom/internal/ptyd/ptydtest"
	"loom/internal/workspace"
)

func TestEndRecorderRunLocksReclaimedAndSerialized(t *testing.T) {
	r := newEndRecorder(&Server{})

	unlock1 := r.lockRun("run-a")
	if !r.runLocks.has("run-a") {
		t.Fatal("run-a lock missing while held")
	}

	acquired2 := make(chan struct{})
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		u := r.lockRun("run-a")
		close(acquired2)
		u()
	}()
	time.Sleep(15 * time.Millisecond)
	select {
	case <-acquired2:
		t.Fatal("second lockRun bypassed first holder")
	default:
	}

	unlock1()
	<-acquired2
	<-done2

	if r.runLocks.has("run-a") {
		t.Fatal("run-a lock leaked in keyedLocks after last holder released")
	}

	for _, id := range []string{"run-1", "run-2", "run-3"} {
		r.lockRun(id)()
		if r.runLocks.has(id) {
			t.Fatalf("%s lock leaked after release", id)
		}
	}
}

func TestNativeTitleSyncerDropRunsRespectsActivity(t *testing.T) {
	s := &Server{}
	s.nativeTitles = newNativeTitleSyncer(s)
	s.agents = newAgentHub(s)

	n := s.nativeTitles
	n.mu.Lock()
	n.synced["r-idle"] = syncedNativeTitle{sessionID: "s1", title: "Idle"}
	n.synced["r-active"] = syncedNativeTitle{sessionID: "s2", title: "Active"}
	n.active["r-active"] = 1
	n.synced["r-watching"] = syncedNativeTitle{sessionID: "s3", title: "Watching"}
	n.watching["r-watching"] = true
	n.synced["r-pending"] = syncedNativeTitle{sessionID: "s4", title: "Pending"}
	n.pending["r-pending"] = &pendingNativeTitle{title: "Pending", gen: 1}
	n.synced["r-keep"] = syncedNativeTitle{sessionID: "s5", title: "Keep"}
	n.mu.Unlock()

	// Evict via agentHub.forget to verify hub wiring as well as dropRuns rules.
	s.agents.mu.Lock()
	for _, id := range []string{"r-idle", "r-active", "r-watching", "r-pending", "r-keep"} {
		s.agents.runs[id] = &agentRun{}
	}
	s.agents.mu.Unlock()

	s.agents.forget(map[string]bool{"r-keep": true})

	n.mu.Lock()
	if _, ok := n.synced["r-idle"]; ok {
		n.mu.Unlock()
		t.Fatal("r-idle stayed in nativeTitles.synced after eviction")
	}
	for _, id := range []string{"r-active", "r-watching", "r-pending", "r-keep"} {
		if _, ok := n.synced[id]; !ok {
			n.mu.Unlock()
			t.Fatalf("%s was unexpectedly dropped from nativeTitles.synced", id)
		}
	}
	n.synced["r-pruned"] = syncedNativeTitle{sessionID: "s6", title: "Pruned"}
	n.mu.Unlock()

	// Verify agentHub.prune also drops evicted closed runs from nativeTitles.synced.
	prevLimit := maxClosedCachedRuns
	maxClosedCachedRuns = 0
	t.Cleanup(func() { maxClosedCachedRuns = prevLimit })

	s.agents.mu.Lock()
	s.agents.runs["r-pruned"] = &agentRun{}
	s.agents.mu.Unlock()

	s.agents.prune(map[string]bool{"r-keep": true})

	n.mu.Lock()
	_, stillPruned := n.synced["r-pruned"]
	n.mu.Unlock()
	if stillPruned {
		t.Fatal("r-pruned stayed in nativeTitles.synced after prune eviction")
	}
}

func TestTerminalObservationsReadOnlyMethodsDoNotAllocate(t *testing.T) {
	s := &Server{}
	now := time.Now().UTC()

	if _, ok := s.peekManualScreen(ptyd.Info{ID: "absent-screen", PID: 100, Cols: 80, Rows: 24, OutputAt: now}); ok {
		t.Fatal("peekManualScreen returned true for absent terminal")
	}
	if _, ok := s.peekManualSession(context.Background(), "absent-session", "claude", 100, "start-1"); ok {
		t.Fatal("peekManualSession returned true for absent terminal")
	}
	s.terminalObservations.clearManualSession("absent-clear", now)

	s.terminalObservations.mu.Lock()
	n := len(s.terminalObservations.terms)
	s.terminalObservations.mu.Unlock()
	if n != 0 {
		t.Fatalf("read-only/clear methods allocated %d terminalObservations entries, want 0", n)
	}
}

func TestSubmitLocksKeepAndTransientErrorNoLeak(t *testing.T) {
	t.Run("keepSubmitLocks drops idle dead entries and preserves live tmux and active", func(t *testing.T) {
		s := &Server{
			submitLocks: map[string]*submitLock{
				"t-live":         {waiters: 0},
				"t-dead-idle":    {waiters: 0},
				"t-dead-busy":    {waiters: 1},
				"t-exited-idle":  {waiters: 0},
				"tmux:/tmp/s:%0": {waiters: 0},
				"tmux:/tmp/s:%1": {waiters: 1},
			},
		}
		s.keepSubmitLocks(map[string]bool{
			"t-live":        true,
			"t-exited-idle": false,
		})

		s.submitMu.Lock()
		defer s.submitMu.Unlock()
		for _, wantGone := range []string{"t-dead-idle", "t-exited-idle"} {
			if _, ok := s.submitLocks[wantGone]; ok {
				t.Fatalf("%s was not dropped by keepSubmitLocks", wantGone)
			}
		}
		for _, wantKept := range []string{"t-live", "t-dead-busy", "tmux:/tmp/s:%0", "tmux:/tmp/s:%1"} {
			if _, ok := s.submitLocks[wantKept]; !ok {
				t.Fatalf("%s was unexpectedly dropped by keepSubmitLocks", wantKept)
			}
		}
	})

	t.Run("cold-miss transient pty.GetContext error serializes without leaking", func(t *testing.T) {
		client := fakePTYForSubmitTest(t, func(req ptyd.Request) ptyd.Response {
			return ptyd.Response{Error: "temporary ipc failure"}
		})
		s := &Server{PTY: client}

		unlockA, err := s.lockSubmitContext(context.Background(), "t-transient")
		if err != nil {
			t.Fatalf("lockSubmitContext A: %v", err)
		}

		reqBAcquired := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlockB, berr := s.lockSubmitContext(context.Background(), "t-transient")
			if berr != nil {
				t.Errorf("lockSubmitContext B: %v", berr)
				return
			}
			close(reqBAcquired)
			unlockB()
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			s.submitMu.Lock()
			l := s.submitLocks["t-transient"]
			waiting := l != nil && l.closed && l.waiters == 2
			s.submitMu.Unlock()
			if waiting {
				break
			}
			time.Sleep(time.Millisecond)
		}
		select {
		case <-reqBAcquired:
			t.Fatal("second caller bypassed transient submit lock")
		default:
		}

		unlockA()
		<-reqBAcquired
		wg.Wait()

		if n := submitLockCount(s); n != 0 {
			t.Fatalf("cold-miss transient pty.GetContext error leaked %d submitLocks entries, want 0", n)
		}
	})
}

func TestTerminalRemovalAndAgentPollCleanCaches(t *testing.T) {
	t.Run("onTerminalRemoved cleans observations remotes and submitLocks", func(t *testing.T) {
		s := &Server{
			submitLocks: map[string]*submitLock{"t1": {}, "t2": {}},
		}
		s.terminalObservations.entry("t1")
		s.terminalObservations.entry("t2")
		s.remotes.observe("t1", &terminalRemote{Via: "ssh", Host: "box"}, providers.ForegroundProcess{PID: 10}, time.Now())
		s.remotes.observe("t2", &terminalRemote{Via: "ssh", Host: "box2"}, providers.ForegroundProcess{PID: 11}, time.Now())

		s.onTerminalRemoved("t1")

		if s.terminalObservations.lookup("t1") != nil || s.terminalObservations.lookup("t2") == nil {
			t.Fatalf("terminalObservations after onTerminalRemoved(t1): t1=%v t2=%v", s.terminalObservations.lookup("t1"), s.terminalObservations.lookup("t2"))
		}
		s.remotes.mu.Lock()
		_, hasR1 := s.remotes.m["t1"]
		_, hasR2 := s.remotes.m["t2"]
		s.remotes.mu.Unlock()
		if hasR1 || !hasR2 {
			t.Fatalf("remotes after onTerminalRemoved(t1): t1=%v t2=%v", hasR1, hasR2)
		}
		s.submitMu.Lock()
		_, hasL1 := s.submitLocks["t1"]
		_, hasL2 := s.submitLocks["t2"]
		s.submitMu.Unlock()
		if hasL1 || !hasL2 {
			t.Fatalf("submitLocks after onTerminalRemoved(t1): t1=%v t2=%v", hasL1, hasL2)
		}
	})

	t.Run("agentHub.poll prunes observations remotes and submitLocks from full listing", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := &Server{
			ctx:    ctx,
			cancel: cancel,
			timing: Timing{PollEvery: 10 * time.Millisecond}.withDefaults(),
			submitLocks: map[string]*submitLock{
				"t-alive":        {},
				"t-gone":         {},
				"tmux:/tmp/s:%0": {},
			},
		}
		s.ends = newEndRecorder(s)
		s.agents = newAgentHub(s)
		s.terminalObservations.entry("t-alive")
		s.terminalObservations.entry("t-gone")
		s.remotes.observe("t-alive", &terminalRemote{Via: "ssh", Host: "h1"}, providers.ForegroundProcess{PID: 10}, time.Now())
		s.remotes.observe("t-gone", &terminalRemote{Via: "ssh", Host: "h2"}, providers.ForegroundProcess{PID: 11}, time.Now())

		s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
			return []ptyd.Info{{ID: "t-alive", Alive: true}}, 1, nil
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			s.agents.poll(ctx)
		}()

		deadline := time.Now().Add(3 * time.Second)
		for s.agents.pollPasses.Load() < 1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		<-done

		if s.terminalObservations.lookup("t-gone") != nil || s.terminalObservations.lookup("t-alive") == nil {
			t.Fatalf("poll terminalObservations: gone=%v alive=%v", s.terminalObservations.lookup("t-gone"), s.terminalObservations.lookup("t-alive"))
		}
		s.remotes.mu.Lock()
		_, goneR := s.remotes.m["t-gone"]
		_, aliveR := s.remotes.m["t-alive"]
		s.remotes.mu.Unlock()
		if goneR || !aliveR {
			t.Fatalf("poll remotes: gone=%v alive=%v", goneR, aliveR)
		}
		s.submitMu.Lock()
		_, goneL := s.submitLocks["t-gone"]
		_, aliveL := s.submitLocks["t-alive"]
		_, tmuxL := s.submitLocks["tmux:/tmp/s:%0"]
		s.submitMu.Unlock()
		if goneL || !aliveL || !tmuxL {
			t.Fatalf("poll submitLocks: gone=%v alive=%v tmux=%v", goneL, aliveL, tmuxL)
		}
	})

	t.Run("server.New chains pty.OnRemoved and conditionHub cleans on removed event", func(t *testing.T) {
		base := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
		t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
		t.Chdir(base)
		client := ptydtest.Start(t, "pty.sock")
		prevCalled := ""
		client.OnRemoved = func(id string) { prevCalled = id }

		ws := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
		s, err := newServer(Timing{PollEvery: time.Hour, QueueEvery: time.Hour, LoadEvery: time.Hour}, testToken, ws, client,
			fstest.MapFS{
				"index.html":  {Data: []byte(testPage)},
				"favicon.svg": {Data: []byte("<svg/>")},
				"js/app.js":   {Data: []byte("console.log(1)")},
				"css/app.css": {Data: []byte("body{}")},
			}, "/bin/false")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		// 1. pty.OnRemoved chained via newServer.
		s.terminalObservations.entry("t-killed")
		s.remotes.observe("t-killed", &terminalRemote{Via: "ssh", Host: "h"}, providers.ForegroundProcess{PID: 9}, time.Now())
		s.submitMu.Lock()
		s.submitLocks = map[string]*submitLock{"t-killed": {}}
		s.submitMu.Unlock()

		client.OnRemoved("t-killed")

		if prevCalled != "t-killed" {
			t.Fatalf("chained previous OnRemoved got %q, want t-killed", prevCalled)
		}
		if s.terminalObservations.lookup("t-killed") != nil {
			t.Fatal("OnRemoved did not remove terminalObservations entry")
		}
		if submitLockCount(s) != 0 {
			t.Fatalf("OnRemoved left %d submitLocks entries", submitLockCount(s))
		}

		// 2. External ptyd removal broadcast ("removed" event) cleans caches via conditionHub.
		info, err := client.Create(ptyd.CreateSpec{WS: "w1", CWD: base, Command: []string{"/bin/sh"}})
		if err != nil {
			t.Fatal(err)
		}
		s.terminalObservations.entry(info.ID)
		s.remotes.observe(info.ID, &terminalRemote{Via: "ssh", Host: "h"}, providers.ForegroundProcess{PID: info.PID}, time.Now())
		unlock := s.lockSubmit(info.ID)
		unlock()

		// Kill via a separate client so client.OnRemoved does not run; cleanup must come from conditionHub's "removed" event.
		otherClient := &ptyd.Client{Socket: client.Socket}
		if err := otherClient.Kill(info.ID); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if s.terminalObservations.lookup(info.ID) == nil && submitLockCount(s) == 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if s.terminalObservations.lookup(info.ID) != nil || submitLockCount(s) != 0 {
			t.Fatalf("conditionHub did not clean removed terminal %s: obs=%v submitLocks=%d", info.ID, s.terminalObservations.lookup(info.ID), submitLockCount(s))
		}
	})
}
