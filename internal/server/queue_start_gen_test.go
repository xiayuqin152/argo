package server

import (
	"context"
	"net"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func setupAdoptFixture(t *testing.T, client *ptyd.Client, sCtx context.Context) (*Server, model.Manifest, model.Manifest, string, string) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	home := t.TempDir()
	sid := "sess-gen-guard"
	now := time.Now().UTC()
	src := model.Manifest{
		ID:            store.NewID(),
		Version:       1,
		Created:       now.Add(-time.Minute),
		WorkspaceID:   "ws-1",
		CWD:           home,
		LaunchID:      "launch-src",
		NativeHome:    home,
		RootSessionID: sid,
		Profile:       model.Profile{Name: "Codex", Engine: "codex"},
	}
	if err := store.Create(src); err != nil {
		t.Fatal(err)
	}
	dst := model.Manifest{
		ID:            store.NewID(),
		Version:       1,
		Created:       now,
		WorkspaceID:   "ws-1",
		CWD:           home,
		LaunchID:      "launch-1",
		NativeHome:    home,
		RootSessionID: sid,
		Profile:       model.Profile{Name: "Codex", Engine: "codex"},
	}
	if err := store.Create(dst); err != nil {
		t.Fatal(err)
	}
	if err := store.Write(src.ID, "binding.json", providers.Binding{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	s := &Server{ctx: sCtx, PTY: client}
	s.queue = &queueHub{s: s, runs: map[string]*runQueue{}, kickCh: make(chan string, 8)}

	srcQ, err := s.queue.get(src.ID)
	if err != nil {
		t.Fatal(err)
	}
	srcQ.mu.Lock()
	if err := srcQ.appendItem(src.ID, queueItem{ID: "u1", Text: "queued user msg", Submit: true}); err != nil {
		srcQ.mu.Unlock()
		t.Fatal(err)
	}
	srcQ.mu.Unlock()
	s.queue.release(src.ID, srcQ)
	return s, src, dst, home, sid
}

func TestWatchQueueStartStaleLaunchDoesNotClearNewerLaunchHold(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	attached := make(chan struct{})
	exitT1 := make(chan struct{})
	info := ptyd.Info{ID: "term-1", Alive: true, AwaitingViewer: true, ViewerDeadline: time.Now().Add(10 * time.Second)}
	client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
		end := int64(0)
		ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
		close(attached)
		select {
		case <-exitT1:
			ptyd.WriteJSON(conn, ptyd.Event{Type: "exit"})
		case <-stop:
		}
	})
	m := model.Manifest{
		ID:       store.NewID(),
		Version:  1,
		Created:  time.Now(),
		LaunchID: "launch-1",
		Profile:  model.Profile{Engine: "codex"},
	}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	q := &runQueue{loaded: true, doc: queueDoc{Items: []queueItem{{ID: "opening", Text: "hold me", Submit: true}}}}
	// Deliberately leave s.ctx == nil to verify launchContext() fallback.
	s := &Server{PTY: client}
	s.queue = &queueHub{s: s, runs: map[string]*runQueue{m.ID: q}, kickCh: make(chan string, 4)}

	gen1, err := q.beginStartLaunch(m.ID, "launch-1", queueItem{})
	if err != nil {
		t.Fatal(err)
	}
	s.watchQueueStartGen("term-1", m, q, false, gen1)
	<-attached

	// Supersede launch-1 with launch-2 on the same runQueue.
	gen2, err := q.beginStartLaunch(m.ID, "launch-2", queueItem{})
	if err != nil {
		t.Fatal(err)
	}
	if gen2 <= gen1 {
		t.Fatalf("startGen did not advance: gen1=%d gen2=%d", gen1, gen2)
	}
	close(exitT1)
	s.bg.Wait()

	q.mu.Lock()
	starting, waitDone, curGen, curLaunch := q.starting, q.startWaitDone, q.startGen, q.startLaunch
	q.mu.Unlock()
	if !starting || waitDone || curGen != gen2 || curLaunch != "launch-2" || len(s.queue.kickCh) != 0 {
		t.Fatalf("stale launch-1 watcher mutated launch-2 state: starting=%v waitDone=%v gen=%d launch=%q kicks=%d",
			starting, waitDone, curGen, curLaunch, len(s.queue.kickCh))
	}

	// Even direct stale finishStartGen(gen1, true/false) calls must be no-ops.
	if q.finishStartGen(gen1, true) || q.finishStartGen(gen1, false) {
		t.Fatal("stale finishStartGen unexpectedly applied")
	}
	q.mu.Lock()
	if !q.starting || q.startWaitDone {
		q.mu.Unlock()
		t.Fatal("stale finishStartGen altered launch-2 hold")
	}
	q.mu.Unlock()
}

func TestAdoptQueuesStaleWatcherAndEvictionAliasingDoNotClearReplacementHold(t *testing.T) {
	t.Run("stale-adopt-watcher-does-not-clear-relaunch", func(t *testing.T) {
		attached := make(chan struct{})
		exitT1 := make(chan struct{})
		info := ptyd.Info{ID: "term-1", Alive: true}
		client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
			end := int64(0)
			ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
			close(attached)
			select {
			case <-exitT1:
				ptyd.WriteJSON(conn, ptyd.Event{Type: "exit"})
			case <-stop:
			}
		})
		s, _, dst, home, sid := setupAdoptFixture(t, client, nil)
		s.adoptQueues(dst, "term-1", home, sid)
		<-attached

		q, err := s.queue.get(dst.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer s.queue.release(dst.ID, q)

		// Relaunch onto launch-2 before T1 exits.
		gen2, err := q.beginStartLaunch(dst.ID, "launch-2", queueItem{})
		if err != nil {
			t.Fatal(err)
		}
		close(exitT1)
		s.bg.Wait()

		q.mu.Lock()
		starting, waitDone, curGen := q.starting, q.startWaitDone, q.startGen
		q.mu.Unlock()
		if !starting || waitDone || curGen != gen2 || len(s.queue.kickCh) != 0 {
			t.Fatalf("stale adopt watcher cleared launch-2 hold: starting=%v waitDone=%v gen=%d kicks=%d",
				starting, waitDone, curGen, len(s.queue.kickCh))
		}
	})

	t.Run("deliverAll-eviction-cancels-watcher-and-prevents-gen-aliasing", func(t *testing.T) {
		attached := make(chan struct{})
		release := make(chan struct{})
		info := ptyd.Info{ID: "term-1", Alive: true}
		client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
			end := int64(0)
			ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
			close(attached)
			select {
			case <-release:
				ptyd.WriteFrame(conn, ptyd.FrameData, []byte(codexPrompt+" ready"))
			case <-stop:
			}
		})
		s, _, dst, home, sid := setupAdoptFixture(t, client, context.Background())
		stubQueueTerminals(t, map[string]ptyd.Info{})

		s.adoptQueues(dst, "term-1", home, sid)
		<-attached

		// Evict q1 via deliverAll (simulating T1 offline between kill and T2 start).
		s.queue.deliverAll()
		s.queue.mu.Lock()
		_, stillPresent := s.queue.runs[dst.ID]
		s.queue.mu.Unlock()
		if stillPresent {
			t.Fatal("expected deliverAll to evict offline q1")
		}

		// Allocate a brand-new q2 for launch-2; its startGen starts from 0 -> 1,
		// matching q1's numeric startGen=1.
		q2, err := s.queue.get(dst.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer s.queue.release(dst.ID, q2)
		gen2, err := q2.beginStartLaunch(dst.ID, "launch-2", queueItem{})
		if err != nil {
			t.Fatal(err)
		}
		if gen2 != 1 {
			t.Fatalf("expected fresh q2 startGen=1 to exercise aliasing, got %d", gen2)
		}

		close(release)
		s.bg.Wait()

		q2.mu.Lock()
		starting, waitDone := q2.starting, q2.startWaitDone
		q2.mu.Unlock()
		if !starting || waitDone || len(s.queue.kickCh) != 0 {
			t.Fatalf("evicted q1 watcher aliased into q2: starting=%v waitDone=%v kicks=%d",
				starting, waitDone, len(s.queue.kickCh))
		}
	})
}

func TestAdoptQueuesSameLaunchCoordination(t *testing.T) {
	t.Run("active-launch-watch-not-cancelled-or-duplicated", func(t *testing.T) {
		attached := make(chan struct{})
		sendPrompt := make(chan struct{})
		info := ptyd.Info{ID: "term-1", Alive: true, AwaitingViewer: true, ViewerDeadline: time.Now().Add(10 * time.Second)}
		client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
			end := int64(0)
			ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
			ptyd.WriteJSON(conn, ptyd.Event{Type: "viewer-started", At: time.Now().UTC()})
			ptyd.WriteFrame(conn, ptyd.FrameData, []byte(ptyd.ViewerStartBoundary("launch-1")))
			close(attached)
			select {
			case <-sendPrompt:
				ptyd.WriteFrame(conn, ptyd.FrameData, []byte(codexPrompt+" ready"))
			case <-stop:
			}
			<-stop
		})
		s, _, dst, home, sid := setupAdoptFixture(t, client, context.Background())
		q, err := s.queue.get(dst.ID)
		if err != nil {
			t.Fatal(err)
		}
		gen1, err := q.beginStartLaunch(dst.ID, dst.LaunchID, queueItem{})
		if err != nil {
			t.Fatal(err)
		}
		s.watchQueueStartGen("term-1", dst, q, false, gen1)
		s.queue.release(dst.ID, q)
		<-attached

		// adoptQueues for the same launch must reuse the existing watcher without
		// bumping startGen, cancelling G1, or spawning a second watcher.
		s.adoptQueues(dst, "term-1", home, sid)

		q.mu.Lock()
		if q.startGen != gen1 || !q.starting || q.startWaitDone || len(q.doc.Items) != 1 {
			q.mu.Unlock()
			t.Fatalf("adoptQueues disrupted active launch watcher: gen=%d want=%d starting=%v waitDone=%v items=%d",
				q.startGen, gen1, q.starting, q.startWaitDone, len(q.doc.Items))
		}
		q.mu.Unlock()

		close(sendPrompt)
		select {
		case got := <-s.queue.kickCh:
			if got != dst.ID {
				t.Fatalf("unexpected kick %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("existing watcher did not release adopted queue on prompt")
		}
		s.bg.Wait()
		if len(s.queue.kickCh) != 0 {
			t.Fatalf("duplicate watcher sent extra kick: %d", len(s.queue.kickCh))
		}
	})

	t.Run("already-ready-launch-kicks-instead-of-relatching", func(t *testing.T) {
		s, _, dst, home, sid := setupAdoptFixture(t, &ptyd.Client{Socket: "/missing-unused"}, context.Background())
		q, err := s.queue.get(dst.ID)
		if err != nil {
			t.Fatal(err)
		}
		// Keep q pinned in h.runs (e.g. concurrent reader / existing queue state)
		// after launchAgent's watcher finished ready so adoptQueues sees q.startReady.
		defer s.queue.release(dst.ID, q)
		gen1, err := q.beginStartLaunch(dst.ID, dst.LaunchID, queueItem{})
		if err != nil {
			t.Fatal(err)
		}
		if !q.finishStartGen(gen1, true) {
			t.Fatal("finishStartGen(true) did not apply")
		}

		s.adoptQueues(dst, "term-1", home, sid)
		s.bg.Wait()

		q.mu.Lock()
		starting, waitDone, items := q.starting, q.startWaitDone, len(q.doc.Items)
		q.mu.Unlock()
		if starting || waitDone || items != 1 {
			t.Fatalf("already-ready launch re-latched starting: starting=%v waitDone=%v items=%d", starting, waitDone, items)
		}
		select {
		case got := <-s.queue.kickCh:
			if got != dst.ID {
				t.Fatalf("unexpected kick %q", got)
			}
		default:
			t.Fatal("expected kick for already-ready launch")
		}
	})

	t.Run("already-failed-launch-preserves-startWaitDone", func(t *testing.T) {
		s, _, dst, home, sid := setupAdoptFixture(t, &ptyd.Client{Socket: "/missing-unused"}, context.Background())
		q, err := s.queue.get(dst.ID)
		if err != nil {
			t.Fatal(err)
		}
		gen1, err := q.beginStartLaunch(dst.ID, dst.LaunchID, queueItem{})
		if err != nil {
			t.Fatal(err)
		}
		if !q.finishStartGen(gen1, false) {
			t.Fatal("finishStartGen(false) did not apply")
		}
		s.queue.release(dst.ID, q)

		s.adoptQueues(dst, "term-1", home, sid)
		s.bg.Wait()

		q.mu.Lock()
		starting, waitDone, items := q.starting, q.startWaitDone, len(q.doc.Items)
		q.mu.Unlock()
		if !starting || !waitDone || items != 1 || len(s.queue.kickCh) != 0 {
			t.Fatalf("failed launch state corrupted: starting=%v waitDone=%v items=%d kicks=%d",
				starting, waitDone, items, len(s.queue.kickCh))
		}
	})

	t.Run("unwrapped-attach-error-keeps-starting-held", func(t *testing.T) {
		s, _, dst, home, sid := setupAdoptFixture(t, &ptyd.Client{Socket: "/missing-adopt-attach-socket"}, nil)
		s.adoptQueues(dst, "term-1", home, sid)
		s.bg.Wait()

		q, err := s.queue.get(dst.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer s.queue.release(dst.ID, q)
		q.mu.Lock()
		starting, waitDone, items := q.starting, q.startWaitDone, len(q.doc.Items)
		q.mu.Unlock()
		if !starting || !waitDone || items != 1 || len(s.queue.kickCh) != 0 {
			t.Fatalf("unwrapped attach error cleared starting hold: starting=%v waitDone=%v items=%d kicks=%d",
				starting, waitDone, items, len(s.queue.kickCh))
		}
	})

	t.Run("cancelStartIfPresent-does-not-allocate-and-cancels-lingering-watch", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		s := &Server{}
		s.queue = &queueHub{s: s, runs: map[string]*runQueue{}, kickCh: make(chan string, 2)}

		// Absent run must not be inserted into h.runs or touch disk.
		s.queue.cancelStartIfPresent("missing-run")
		if s.queue.hasLiveOrDiskQueue("missing-run") {
			t.Fatal("cancelStartIfPresent allocated queue for absent run")
		}

		// Present run with an active watcher has its watcher cancelled and startWaitDone set.
		ctx, cancel := context.WithCancel(context.Background())
		q := &runQueue{loaded: true, starting: true, startWaitDone: false, startGen: 3, startLaunch: "L1", startCancel: cancel}
		s.queue.runs["live-run"] = q
		s.queue.cancelStartIfPresent("live-run")

		if ctx.Err() == nil {
			t.Fatal("cancelStartIfPresent did not cancel prior watcher context")
		}
		q.mu.Lock()
		if q.startGen != 4 || !q.starting || !q.startWaitDone || q.startLaunch != "" || q.startCancel != nil {
			q.mu.Unlock()
			t.Fatalf("unexpected state after cancelStartIfPresent: gen=%d starting=%v waitDone=%v launch=%q cancel=%v",
				q.startGen, q.starting, q.startWaitDone, q.startLaunch, q.startCancel != nil)
		}
		q.mu.Unlock()
	})
}
