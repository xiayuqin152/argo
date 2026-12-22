package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func TestSubscribeAgentSnapshotsLifecycle(t *testing.T) {
	s := agentEventStreamFixture(t)
	list := s.agents.list
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) { return nil, 0, ptyd.ErrNoAnswer }
	if ch, err := s.SubscribeAgentSnapshots(t.Context()); ch != nil || !errors.Is(err, ptyd.ErrNoAnswer) {
		t.Fatalf("initial listing failure: channel=%v err=%v", ch, err)
	}
	s.agents.list = list
	s.closed = true // goBG refuses the subscription after a successful listing
	if ch, err := s.SubscribeAgentSnapshots(t.Context()); ch != nil || err == nil {
		t.Fatalf("closed server accepted subscription: channel=%v err=%v", ch, err)
	}
	stopState := s.OnAgentState(nil)
	stopStuck := s.OnAgentStuck(nil)
	if got := len(s.agents.subs); got != 0 {
		t.Fatalf("failed registrations retained %d subscriptions", got)
	}
	stopState()
	stopStuck()
}

func TestSubscribeAgentSnapshotsInitialAndLive(t *testing.T) {
	if isolate(t) {
		return
	}
	s := agentEventStreamFixture(t)
	s.loadEvery.Store(int64(time.Hour))
	m := model.Manifest{ID: store.NewID(), CWD: t.TempDir(), WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "test"})
	meta := func(run string) []byte {
		t.Helper()
		b, err := json.Marshal(agentMeta{Run: run, Engine: "claude"})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	terms := []ptyd.Info{
		{ID: "term", WS: "ws", Agent: meta(m.ID), Alive: true},
		{ID: "old", WS: "ws", Agent: meta("history"), Alive: true},
		{ID: "new", WS: "ws", EndedAgent: meta("history"), Created: time.Now(), Alive: true},
	}
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) { return terms, 1, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ch, err := s.SubscribeAgentSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	next := func() AgentSnapshot {
		t.Helper()
		select {
		case v, ok := <-ch:
			if !ok {
				t.Fatal("subscription closed early")
			}
			return v
		case <-time.After(2 * time.Second):
			t.Fatal("missing snapshot")
			return AgentSnapshot{}
		}
	}
	first := next()
	if !first.Initial || first.Manifest.ID != m.ID || len(first.Snapshot.Agents) != 1 || first.Snapshot.Agents[0].Status != model.Active {
		t.Fatalf("unexpected initial snapshot: %+v", first)
	}
	first.Snapshot.Agents[0].Name = "changed by consumer"
	s.agents.publish(agentEvent{Run: m.ID, WS: "ws"})
	if v := next(); v.Initial || v.Manifest.ID != m.ID || len(v.Snapshot.Agents) != 1 || v.Snapshot.Agents[0].Name == "changed by consumer" {
		t.Fatalf("live snapshot retained initial marker or consumer edits: %+v", v)
	}
	s.agents.publish(agentEvent{Run: "missing", WS: "ws"})
	if v := next(); v.Error == nil || v.Manifest.ID != "missing" || v.Removed {
		t.Fatalf("missing run did not report a live error: %+v", v)
	}
	s.agents.publish(agentEvent{Run: m.ID, WS: "ws", Removed: true})
	if v := next(); !v.Removed || v.Manifest.ID != m.ID || v.Error != nil {
		t.Fatalf("subscription failed after a live error: %+v", v)
	}
	s.agents.publish(agentEvent{Run: m.ID, WS: "ws"})
	cancel() // no consumer for the last send
	timed(t, "blocked snapshot sender", time.Second, s.bg.Wait)
	if _, ok := <-ch; ok || len(s.agents.subs) != 0 {
		t.Fatal("cancelled subscription still open")
	}
}

func TestSubscribeAgentSnapshotsResyncsStopAfterListFailure(t *testing.T) {
	if isolate(t) {
		return
	}
	s := agentEventStreamFixture(t)
	s.continues, s.ends, s.trust = newContinueEngine(s), newEndRecorder(s), newTrustNotices()
	m := model.Manifest{ID: store.NewID(), CWD: t.TempDir(), WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "test"})
	meta, err := json.Marshal(agentMeta{Run: m.ID, Engine: m.Profile.Engine})
	if err != nil {
		t.Fatal(err)
	}
	lists := 0
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		lists++
		if lists == 2 {
			// This marker is consumed after the failed resync, before we
			// advance the poll clock. No new event for the run will follow.
			s.agents.publish(agentEvent{Run: "marker", WS: "ws", Removed: true})
			return nil, 0, ptyd.ErrNoAnswer
		}
		return []ptyd.Info{{ID: "term", WS: m.WorkspaceID, Agent: meta, Alive: true}}, 1, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer func() { cancel(); s.bg.Wait() }()
	ch, err := s.SubscribeAgentSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The consumer hasn't received the initial snapshot, so the hub queue
	// cannot drain before the final Stop is dropped.
	for range 64 {
		s.agents.publish(agentEvent{WS: "ws", Launch: true})
	}
	notificationHook(t, m, "Stop", nil)
	s.agents.publish(agentEvent{Run: m.ID, WS: "ws", State: "done"})
	if first := <-ch; !first.Initial || len(first.Snapshot.Agents) != 1 || first.Snapshot.Agents[0].Status != model.Active {
		t.Fatalf("initial state = %+v", first)
	}
	if marker := <-ch; !marker.Removed || marker.Manifest.ID != "marker" {
		t.Fatalf("lost subscription on failed list: %+v", marker)
	}
	s.agents.retryResyncs()
	got := <-ch
	if got.Initial || got.Manifest.ID != m.ID || len(got.Snapshot.Agents) != 1 || got.Snapshot.Agents[0].Status != model.Done || got.Snapshot.Agents[0].Interrupted {
		t.Fatalf("dropped Stop not recovered as a live completion: %+v", got)
	}
}

func TestSubscribeAgentSnapshotsCancelsDuringFirstRead(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		name              string
		initial, shutdown bool
	}{
		{"initial", true, false}, {"event", false, false},
		{"shutdown-initial", true, true}, {"shutdown-event", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serverCtx, shutdown := context.WithCancel(t.Context())
			defer shutdown()
			s := &Server{ctx: serverCtx}
			s.loadEvery.Store(int64(time.Hour))
			h := newAgentHub(s)
			s.agents = h
			// Drive the hub directly, with no terminal daemon or poll goroutine.
			poll, stop := context.WithCancel(t.Context())
			defer stop()
			h.stop = stop
			home := t.TempDir()
			rollout := filepath.Join(home, "rollout.jsonl")
			if err := os.WriteFile(rollout, []byte(codexMetaLine("root")+codexStarted), 0600); err != nil {
				t.Fatal(err)
			}
			m := model.Manifest{ID: "cold-subscription-" + tc.name, CWD: home, WorkspaceID: "ws", RootSessionID: "root", Transcript: rollout, NativeHome: home, Profile: model.Profile{Engine: "codex"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			entry, err := h.entry(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			started, release := holdWholeLoad(t, m.ID, 0)
			defer release()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			meta, err := json.Marshal(agentMeta{Run: m.ID, Engine: m.Profile.Engine})
			if err != nil {
				t.Fatal(err)
			}
			h.list = func(context.Context) ([]ptyd.Info, int, error) {
				if tc.initial {
					return []ptyd.Info{{ID: "term", WS: m.WorkspaceID, Agent: meta, Alive: true}}, 1, nil
				}
				return nil, 1, nil
			}
			type subscription struct {
				updates <-chan AgentSnapshot
				err     error
			}
			initial := make(chan subscription, 1)
			var updates <-chan AgentSnapshot
			if tc.initial {
				go func() {
					ch, err := s.SubscribeAgentSnapshots(ctx)
					initial <- subscription{ch, err}
				}()
			} else {
				updates, err = s.SubscribeAgentSnapshots(ctx)
				if err != nil {
					t.Fatal(err)
				}
				h.publish(agentEvent{Run: m.ID, WS: m.WorkspaceID})
			}
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("first read never started")
			}
			if tc.shutdown {
				shutdown()
			} else {
				cancel()
			}
			deadline := time.After(2 * time.Second)
			select {
			case result := <-initial:
				if result.updates != nil || !errors.Is(result.err, context.Canceled) {
					t.Fatalf("initial subscription returned channel %v, error %v", result.updates, result.err)
				}
			case view, ok := <-updates:
				if ok {
					t.Fatalf("cancelled subscription delivered an update: %+v", view)
				}
			case <-deadline:
				t.Fatal("subscription did not exit before the first read was released")
			}
			s.bg.Wait()
			h.subMu.Lock()
			subs := len(h.subs)
			h.subMu.Unlock()
			if subs != 0 {
				t.Fatalf("hub retained %d subscribers", subs)
			}
			select {
			case <-poll.Done():
			default:
				t.Fatal("the last subscriber left the poll running")
			}
			if entry.loaded() || entry.loading.Load() == nil {
				t.Fatal("the shared first read must still be in flight")
			}

			release()
			select {
			case <-entry.ready:
			case <-time.After(3 * time.Second):
				t.Fatal("the shared first read never finished")
			}
			if snap, ok := s.ReviewSnapshot(m, 0); !ok || len(snap.Agents) != 1 || snap.Agents[0].Status != model.Active {
				t.Fatalf("review did not reuse the completed load: available=%v agents=%+v", ok, snap.Agents)
			}
			select {
			case <-started:
				t.Fatal("the hub started another whole read")
			default:
			}
		})
	}
}

func TestSubscribeAgentSnapshotsNormalStopAndCancellation(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnv(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	bin := t.TempDir()
	fake := filepath.Join(bin, "fake-automation-agent")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nread ignored\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	m := model.Manifest{Version: 1, ID: "subscription-coder", Created: time.Now(), CWD: e.home, WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Name: "Fake", Command: "fake-automation-agent", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var events []byte
	appendHook := func(event string) {
		t.Helper()
		line, err := json.Marshal(providers.HookEvent{Event: event, Received: time.Now().UTC(), SessionID: "root"})
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, append(line, '\n')...)
		if err := store.WriteFile(m.ID, "events.jsonl", events); err != nil {
			t.Fatal(err)
		}
	}
	appendHook("UserPromptSubmit")
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Fake", Engine: "claude"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "ws", CWD: e.home, Command: []string{fake}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := e.s.SubscribeAgentSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case view := <-ch:
		if !view.Initial || view.Manifest.ID != m.ID || view.Snapshot.Agents[0].Status != model.Active {
			t.Fatalf("initial: %+v", view)
		}
		view.Snapshot.Agents[0].Name = "changed-by-consumer"
	case <-time.After(3 * time.Second):
		t.Fatal("no initial snapshot")
	}
	views, err := e.s.AgentSnapshots(ctx)
	if err != nil || len(views) != 1 || views[0].Snapshot.Agents[0].Name == "changed-by-consumer" {
		t.Fatalf("snapshot not isolated: %+v %v", views, err)
	}
	appendHook("Stop")
	deadline := time.After(4 * time.Second)
	for {
		select {
		case view := <-ch:
			if len(view.Snapshot.Agents) > 0 && view.Snapshot.Agents[0].Status == model.Done {
				if view.Snapshot.Agents[0].Interrupted {
					t.Fatal("normal Stop became interrupted")
				}
				cancel()
				for {
					select {
					case _, ok := <-ch:
						if !ok {
							return
						}
					case <-time.After(2 * time.Second):
						t.Fatal("subscription leaked after cancellation")
					}
				}
			}
		case <-deadline:
			t.Fatal("normal Stop was not observed")
		}
	}
}

// 审计 #13：订阅者处理得慢、事件队列满时，丢弃的事件必须由一次全量重同步补上，
// 否则状态变化（这里是 Stop）永远不会再通知到订阅者。
func TestSubscribeAgentSnapshotsResyncsAfterDroppedEvents(t *testing.T) {
	if isolate(t) {
		return
	}
	e := newEnvWith(t, Timing{PollEvery: 20 * time.Millisecond})
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	bin := t.TempDir()
	fake := filepath.Join(bin, "fake-automation-agent")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nread ignored\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	m := model.Manifest{Version: 1, ID: "resync-coder", Created: time.Now(), CWD: e.home, WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Name: "Fake", Command: "fake-automation-agent", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	var events []byte
	appendHook := func(event string) {
		t.Helper()
		line, err := json.Marshal(providers.HookEvent{Event: event, Received: time.Now().UTC(), SessionID: "root"})
		if err != nil {
			t.Fatal(err)
		}
		events = append(events, append(line, '\n')...)
		if err := store.WriteFile(m.ID, "events.jsonl", events); err != nil {
			t.Fatal(err)
		}
	}
	appendHook("UserPromptSubmit")
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Profile: "Fake", Engine: "claude"})
	term, err := e.s.PTY.Create(ptyd.CreateSpec{WS: "ws", CWD: e.home, Command: []string{fake}, Agent: meta, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.s.PTY.Kill(term.ID) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := e.s.SubscribeAgentSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The consumer does not read: the first send blocks it, the queue fills up
	// with noise, and the real Stop below is dropped by publish.
	for i := 0; i < 200; i++ {
		e.s.agents.publish(agentEvent{Run: "noise", WS: "ws", Revision: "x"})
	}
	appendHook("Stop")
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		v, err := e.s.agents.team(m.ID, term.ID)
		if err == nil && v.State == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("hub never saw the Stop: %+v %v", v, err)
		}
	}
	time.Sleep(10 * e.s.timing.PollEvery) // the poll has published (and dropped) the Stop by now
	deadline := time.After(10 * time.Second)
	for {
		select {
		case view := <-ch:
			if view.Manifest.ID == m.ID && len(view.Snapshot.Agents) > 0 && view.Snapshot.Agents[0].Status == model.Done {
				return
			}
		case <-deadline:
			t.Fatal("the dropped Stop was never resynced")
		}
	}
}

// WF-06: the review's Agent attribution reads runs through the agent hub;
// the answer matches a direct transcript read, and a run that does not exist
// is reported as not available instead of an empty snapshot.
func TestReviewSnapshotServesTheHubSnapshot(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &Server{}
	s.loadEvery.Store(int64(time.Hour))
	s.agents = newAgentHub(s)
	m := model.Manifest{Version: 1, ID: "review-attribution", Created: time.Now(), CWD: t.TempDir(), WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Name: "Fake", Command: "fake", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(providers.HookEvent{Event: "UserPromptSubmit", Received: time.Now().UTC(), SessionID: "root"})
	if err := store.WriteFile(m.ID, "events.jsonl", append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	snap, ok := s.ReviewSnapshot(m, 0)
	direct := providers.Load(m)
	if !ok || len(snap.Agents) == 0 || len(direct.Agents) == 0 || snap.Agents[0].Status != direct.Agents[0].Status || snap.Agents[0].Status != model.Active {
		t.Fatalf("hub %v %+v, direct %+v", ok, snap.Agents, direct.Agents)
	}
	if _, ok := s.ReviewSnapshot(model.Manifest{ID: "no-such-run"}, 50*time.Millisecond); ok {
		t.Fatal("a missing run reported a snapshot")
	}
}
