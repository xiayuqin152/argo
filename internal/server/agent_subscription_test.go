package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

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
	e := newEnv(t)
	m := model.Manifest{Version: 1, ID: "review-attribution", Created: time.Now(), CWD: e.home, WorkspaceID: "ws", RootSessionID: "root", Profile: model.Profile{Name: "Fake", Command: "fake", Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(providers.HookEvent{Event: "UserPromptSubmit", Received: time.Now().UTC(), SessionID: "root"})
	if err := store.WriteFile(m.ID, "events.jsonl", append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	snap, ok := e.s.ReviewSnapshot(m, 0)
	direct := providers.Load(m)
	if !ok || len(snap.Agents) == 0 || len(direct.Agents) == 0 || snap.Agents[0].Status != direct.Agents[0].Status || snap.Agents[0].Status != model.Active {
		t.Fatalf("hub %v %+v, direct %+v", ok, snap.Agents, direct.Agents)
	}
	if _, ok := e.s.ReviewSnapshot(model.Manifest{ID: "no-such-run"}, 50*time.Millisecond); ok {
		t.Fatal("a missing run reported a snapshot")
	}
}
