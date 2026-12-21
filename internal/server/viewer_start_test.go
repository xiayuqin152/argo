package server

import (
	"context"
	"fmt"
	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/worktreesetup"
	"net"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestViewerPendingIntentSurvivesReloadWithExplicitVersion(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{agents: &agentHub{}}
	h := newLaunchHub(s)
	for _, protected := range []bool{false, true} {
		cwd := "/fixture/headless"
		if protected {
			cwd = "/fixture/viewer"
		}
		w := httptest.NewRecorder()
		launch := resolvedAgent{profile: model.Profile{Name: "Codex", Engine: "codex"}, checkoutID: "fixture"}
		h.add(w, agentRequest{CWD: cwd, AwaitViewer: protected, Prompt: "opening message"}, launch, worktreesetup.Status{Worktree: cwd, State: worktreesetup.StatePending})
		if w.Code != 202 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	loaded := newLaunchHub(s)
	loaded.ensureLoaded()
	for id, rec := range h.recs {
		got := loaded.recs[id]
		if got == nil || got.Request.AwaitViewer != rec.Request.AwaitViewer || got.Request.Prompt != "opening message" {
			t.Fatal("pending intent/content lost", got)
		}
		if got.Version != pendingCheckoutVersion || got.CheckoutID != "fixture" {
			t.Fatal("unsafe pending format", got)
		}
	}
}

func TestViewerFailedStartKeepsQueueHeld(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: store.NewID(), Version: 1, Created: time.Now()}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	s := &Server{ctx: context.Background(), PTY: &ptyd.Client{Socket: "/missing-viewer-test-socket"}}
	q := &runQueue{loaded: true, doc: queueDoc{Items: []queueItem{{ID: "opening", Text: "keep this opening message", Submit: true}}}}
	s.queue = &queueHub{s: s, runs: map[string]*runQueue{m.ID: q}, kickCh: make(chan string, 1)}
	if err := q.beginStart(m.ID, queueItem{}); err != nil {
		t.Fatal(err)
	}
	s.watchQueueStart("term", m, q, false)
	s.bg.Wait()
	if !q.starting || !q.startWaitDone || len(q.doc.Items) != 1 || q.doc.Items[0].Text != "keep this opening message" || len(s.queue.kickCh) != 0 {
		t.Fatal("failure released or lost queued content")
	}
	// Info's hold also protects a server that reloaded the persisted queue.
	target, err := s.queue.targetOf(m.ID, map[string]ptyd.Info{m.ID: {ID: "term", Alive: true, AwaitingViewer: true}})
	if err != nil || target.hold == "" {
		t.Fatal("reloaded queue bypassed pending launch", err)
	}
}

func TestViewerFirstMessageBudgetBeginsAtActualStart(t *testing.T) {
	now := time.Unix(100, 0)
	c := newCLIReadyClock(ptyd.Info{AwaitingViewer: true, ViewerDeadline: now.Add(forkReadyTimeout)}, now)
	if !c.start.IsZero() {
		t.Fatal("viewer waiting consumed native startup budget")
	}
	start := now.Add(85 * time.Second)
	c.started(start)
	if !c.deadline.Equal(start.Add(forkReadyTimeout)) {
		t.Fatal(c)
	}
	c.started(start.Add(time.Minute))
	if !c.start.Equal(start) || !c.deadline.Equal(start.Add(forkReadyTimeout)) {
		t.Fatal("duplicate start extended deadline")
	}
	// Attaching after cmd.Start obtains the same absolute deadline from Info.
	d := newCLIReadyClock(ptyd.Info{ViewerDeadline: now.Add(forkReadyTimeout), CLIStartedAt: start}, start.Add(time.Second))
	if !d.deadline.Equal(c.deadline) {
		t.Fatal("late first-message reader got a different budget")
	}
	old := newCLIReadyClock(ptyd.Info{}, now)
	if old.protected || !old.start.Equal(now) || !old.deadline.Equal(now.Add(forkReadyTimeout)) {
		t.Fatal("non-opt-in contract changed")
	}
}

// Reuse the review's framed Unix socket approach. Only transport/output is
// scripted; production Attach, waitReady and the queue's startup watcher run.
func viewerBoundaryWire(t *testing.T, info ptyd.Info, script func(net.Conn, <-chan struct{})) *ptyd.Client {
	t.Helper()
	socket := fmt.Sprintf("@argo-start-boundary-%d-%d", os.Getpid(), time.Now().UnixNano())
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	stop, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(stop); ln.Close(); <-done })
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(12 * time.Second))
		if _, _, err := ptyd.ReadFrame(conn); err != nil {
			t.Error(err)
			return
		}
		if err := ptyd.WriteJSON(conn, ptyd.Response{OK: true, Version: ptyd.Version, PID: os.Getpid(), AwaitViewer: true}); err != nil {
			t.Error(err)
			return
		}
		if _, _, err := ptyd.ReadFrame(conn); err != nil {
			t.Error(err)
			return
		}
		if err := ptyd.WriteJSON(conn, ptyd.Response{OK: true, Terminal: &info}); err != nil {
			t.Error(err)
			return
		}
		script(conn, stop)
	}()
	return &ptyd.Client{Socket: socket}
}

func viewerBoundaryQueue(t *testing.T, client *ptyd.Client, ctx context.Context) (*Server, *runQueue, model.Manifest) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	m := model.Manifest{ID: store.NewID(), LaunchID: "current-launch", Version: 1, Created: time.Now(), Profile: model.Profile{Engine: "codex"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	q := &runQueue{loaded: true, doc: queueDoc{Items: []queueItem{{ID: "opening", Text: "keep this first message", Submit: true}}}}
	s := &Server{ctx: ctx, PTY: client}
	s.queue = &queueHub{s: s, runs: map[string]*runQueue{m.ID: q}, kickCh: make(chan string, 4)}
	if err := q.beginStart(m.ID, queueItem{}); err != nil {
		t.Fatal(err)
	}
	return s, q, m
}

func viewerBoundaryHeld(t *testing.T, q *runQueue, h *queueHub) {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.starting || len(q.doc.Items) != 1 || q.doc.Items[0].Text != "keep this first message" || len(h.kickCh) != 0 {
		t.Fatal("pre-start output released or lost the first message")
	}
}

func TestViewerNativeOutputBoundary(t *testing.T) {
	t.Run("old-notice-over-idle-then-split-boundary-and-real-prompt", func(t *testing.T) {
		started, marker, sendPrompt := make(chan struct{}), make(chan struct{}), make(chan struct{})
		info := ptyd.Info{ID: "term", Alive: true, AwaitingViewer: true, ViewerDeadline: time.Now().Add(10 * time.Second)}
		client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
			notice := []byte("\r\nArgo：等待终端页面就绪，Codex 尚未启动（可关闭标签取消）。\r\n" + ptyd.ViewerStartBoundary("previous-launch") + codexPrompt)
			end := int64(len(notice))
			ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
			ptyd.WriteFrame(conn, ptyd.FrameData, notice)
			select {
			case <-stop:
				return
			case <-time.After(forkIdle + 150*time.Millisecond):
			}
			ptyd.WriteJSON(conn, ptyd.Event{Type: "viewer-started", At: time.Now().UTC()})
			close(started)
			boundary := ptyd.ViewerStartBoundary("current-launch")
			ptyd.WriteFrame(conn, ptyd.FrameData, []byte(boundary[:len(boundary)-1]))
			ptyd.WriteFrame(conn, ptyd.FrameData, []byte(boundary[len(boundary)-1:]))
			close(marker)
			select {
			case <-stop:
				return
			case <-sendPrompt:
			}
			ptyd.WriteFrame(conn, ptyd.FrameData, []byte(codexPrompt+" type here"))
			// Duplicate confirmation must not create a second release.
			ptyd.WriteJSON(conn, ptyd.Event{Type: "viewer-started", At: time.Now().UTC()})
			<-stop
		})
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		s, q, m := viewerBoundaryQueue(t, client, ctx)
		s.watchQueueStart("term", m, q, false)
		<-started
		<-marker
		select {
		case <-s.queue.kickCh:
			t.Fatal("notice or marker released first message")
		case <-time.After(forkIdle + 100*time.Millisecond):
		}
		viewerBoundaryHeld(t, q, s.queue)
		close(sendPrompt)
		select {
		case run := <-s.queue.kickCh:
			if run != m.ID {
				t.Fatal(run)
			}
		case <-ctx.Done():
			t.Fatal("native prompt did not release first message")
		}
		s.bg.Wait()
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.starting || len(q.doc.Items) != 1 || len(s.queue.kickCh) != 0 {
			t.Fatal("release was not exactly once or text changed")
		}
	})
	t.Run("native-prompt-before-started-rpc-is-retained", func(t *testing.T) {
		output, confirm := make(chan struct{}), make(chan struct{})
		info := ptyd.Info{ID: "term", Alive: true, AwaitingViewer: true, ViewerDeadline: time.Now().Add(5 * time.Second)}
		client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
			end := int64(0)
			ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
			at := time.Now().UTC()
			ptyd.WriteFrame(conn, ptyd.FrameData, []byte(ptyd.ViewerStartBoundary("current-launch")+codexPrompt))
			close(output)
			select {
			case <-stop:
				return
			case <-confirm:
			}
			ptyd.WriteJSON(conn, ptyd.Event{Type: "viewer-started", At: at})
			<-stop
		})
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		s := &Server{PTY: client}
		done := make(chan error, 1)
		go func() {
			done <- s.waitReady(ctx, "term", model.Manifest{LaunchID: "current-launch", Profile: model.Profile{Engine: "codex"}}, false)
		}()
		<-output
		select {
		case err := <-done:
			t.Fatal("output bypassed start confirmation", err)
		case <-time.After(forkQuiet + 100*time.Millisecond):
		}
		close(confirm)
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(300 * time.Millisecond):
			t.Fatal("early native prompt was discarded at RPC")
		}
	})

	t.Run("protected-native-idle-still-releases-without-prompt", func(t *testing.T) {
		info := ptyd.Info{ID: "term", Alive: true, ViewerDeadline: time.Now().Add(5 * time.Second), CLIStartedAt: time.Now().UTC()}
		client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
			data := []byte(codexPrompt + " old prelaunch replay " + ptyd.ViewerStartBoundary("current-launch") + "native startup without prompt")
			end := int64(len(data))
			ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
			ptyd.WriteFrame(conn, ptyd.FrameData, data)
			<-stop
		})
		ctx, cancel := context.WithTimeout(context.Background(), forkIdle+time.Second)
		defer cancel()
		s := &Server{PTY: client}
		at := time.Now()
		if err := s.waitReady(ctx, "term", model.Manifest{LaunchID: "current-launch", Profile: model.Profile{Engine: "codex"}}, false); err != nil {
			t.Fatal(err)
		}
		if time.Since(at) < forkIdle {
			t.Fatal("prelaunch prompt contaminated native idle detection")
		}
	})
	t.Run("no-viewer-deadline-keeps-first-message", func(t *testing.T) {
		info := ptyd.Info{ID: "term", Alive: true, AwaitingViewer: true, ViewerDeadline: time.Now().Add(150 * time.Millisecond)}
		client := viewerBoundaryWire(t, info, func(conn net.Conn, stop <-chan struct{}) {
			notice := []byte("waiting for viewer " + ptyd.ViewerStartBoundary("previous-launch") + codexPrompt)
			end := int64(len(notice))
			ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
			ptyd.WriteFrame(conn, ptyd.FrameData, notice)
			<-stop
		})
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		s, q, m := viewerBoundaryQueue(t, client, ctx)
		s.watchQueueStart("term", m, q, false)
		s.bg.Wait()
		viewerBoundaryHeld(t, q, s.queue)
	})
	for _, body := range []string{codexPrompt, "ordinary non-opt-in CLI startup"} {
		t.Run("non-opt-in-"+body, func(t *testing.T) {
			client := viewerBoundaryWire(t, ptyd.Info{ID: "term", Alive: true}, func(conn net.Conn, stop <-chan struct{}) {
				end := int64(len(body))
				ptyd.WriteJSON(conn, ptyd.Event{Type: "snapshot", End: &end})
				ptyd.WriteFrame(conn, ptyd.FrameData, []byte(body))
				<-stop
			})
			ctx, cancel := context.WithTimeout(context.Background(), forkIdle+time.Second)
			defer cancel()
			s := &Server{PTY: client}
			if err := s.waitReady(ctx, "term", model.Manifest{Profile: model.Profile{Engine: "codex"}}, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}
