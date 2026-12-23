package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func snapshotStopFixture(t *testing.T) (*Server, func(string, model.Status, time.Time)) {
	t.Helper()
	s := agentEventStreamFixture(t)
	t.Cleanup(s.bg.Wait)
	s.continues, s.ends, s.trust = newContinueEngine(s), newEndRecorder(s), newTrustNotices()
	s.loadEvery.Store(int64(time.Hour))
	now := time.Now()
	m := model.Manifest{ID: "run", WorkspaceID: "ws", CWD: t.TempDir(), Profile: model.Profile{Engine: "claude"}}
	lead := model.Agent{ID: "lead", Status: model.Active, StatusAt: now}
	child := model.Agent{ID: "child", ParentID: "lead", Status: model.Done, StatusAt: now,
		Changes: []model.Change{{Path: "history"}}}
	e := &agentRun{manifest: m, loadedAt: now, ready: make(chan struct{})}
	close(e.ready)
	e.snap.Agents = []model.Agent{lead, child}
	s.agents.runs[m.ID] = e
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		return []ptyd.Info{{ID: "term", WS: "ws", Alive: true, Agent: []byte(`{"run":"run","engine":"claude"}`)}}, 1, nil
	}
	publish := func(rev string, status model.Status, at time.Time) {
		t.Helper()
		e := s.agents.runs[m.ID]
		e.mu.Lock()
		child.Status, child.StatusAt, child.Interrupted = status, at, rev == "interrupted"
		child.Changes[0].Path = rev
		e.snap = model.Snapshot{Revision: rev, Agents: []model.Agent{lead, child}}
		e.mu.Unlock()
		v, err := s.agents.team(m.ID, "")
		if err != nil {
			t.Fatal(err)
		}
		s.agents.publish(newAgentEvent(m.ID, m.WorkspaceID, v))
	}
	return s, publish
}

func TestSubscribeAgentSnapshotsOrdersLaunches(t *testing.T) {
	for _, mode := range []string{"removed", "restart", "same-time", "overflow", "during-list", "first-stop", "working", "during-resync", "late-remove"} {
		t.Run(mode, func(t *testing.T) {
			s, publish := snapshotStopFixture(t)
			h := s.agents
			old := h.runs["run"]
			old.manifest.LaunchID, old.snap.Revision = "L1", "initial"
			var at time.Time
			duringList := mode == "during-list" || mode == "first-stop" || mode == "working" || mode == "late-remove"
			resync := mode == "during-resync"
			both := mode == "same-time" || duringList || resync
			restore := func() {
				at = time.Now()
				if both {
					publish("before", model.Done, at)
				}
				if mode != "removed" {
					h.publish(agentEvent{Run: "run", WS: "ws", ptyRestarted: true})
				}
				removed := agentEvent{Run: "run", WS: "ws", Removed: true}
				if mode == "working" || mode == "during-list" || resync || mode == "late-remove" {
					removed.launch = launchOf(old.manifest)
				}
				if mode != "late-remove" {
					h.publish(removed)
				}
				h.forget(map[string]bool{})
				m := old.manifest
				m.LaunchID = "L2"
				h.runs[m.ID] = &agentRun{manifest: m, ready: old.ready, loadedAt: time.Now()}
				if mode == "working" {
					// List is the sole observation of the replacement.
					h.runs[m.ID].snap.Agents = []model.Agent{{ID: "lead", Status: model.Active}}
					return
				}
				if mode == "first-stop" {
					// List sees this Stop first. There is no later publication.
					h.runs[m.ID].snap = model.Snapshot{Revision: "after", Agents: []model.Agent{
						{ID: "lead", Status: model.Active},
						{ID: "child", Status: model.Done, StatusAt: at, Changes: []model.Change{{Path: "after"}}},
					}}
					return
				}
				publish("after", model.Done, at)
				if mode == "late-remove" {
					h.publish(removed)
				}
			}
			list := h.list
			if duringList {
				h.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
					restore()
					return list(ctx)
				}
			}
			ch := subscribeSnapshots(t, s)
			end := agentEvent{Run: "end", Removed: true}
			overflow := mode == "overflow" || resync
			if overflow {
				h.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
					if resync {
						restore()
					}
					h.publish(end) // mark the end of the rescan
					terms, pid, err := list(ctx)
					terms[0].Agent = []byte(`{"run":"run","launch":"L2"}`)
					return terms, pid, err
				}
				for range 65 {
					h.publish(agentEvent{WS: "ws", Launch: true})
				}
			}
			if !duringList {
				if !resync {
					restore() // reader still blocked on the initial send
				}
				if v := <-ch; !v.Initial || v.Manifest.LaunchID != "L1" {
					t.Fatalf("initial = %+v", v)
				}
			}
			if !overflow {
				h.publish(end)
			}
			checkStop := func(launch, path string) {
				t.Helper()
				v := <-ch
				if v.Initial || v.Manifest.LaunchID != launch || len(v.Snapshot.Agents) == 0 {
					t.Fatalf("missing %s completion, got %+v", launch, v)
				}
				if launch == "L2" && len(v.Snapshot.Agents) != 2 {
					t.Fatal("restored launch did not receive the full snapshot")
				}
				a := v.Snapshot.Agents[len(v.Snapshot.Agents)-1]
				if a.ID != "child" || a.Status != model.Done || !a.StatusAt.Equal(at) || len(a.Changes) != 1 || a.Changes[0].Path != path {
					t.Fatalf("%s completion = %+v", launch, a)
				}
			}
			if both {
				checkStop("L1", "before")
			}
			if v := <-ch; !v.Removed || v.Manifest.ID != "run" {
				t.Fatalf("expected the old removal before L2, got launch=%s rev=%s", v.Manifest.LaunchID, v.Snapshot.Revision)
			}
			if mode == "working" {
				if v := <-ch; v.Manifest.LaunchID != "L2" || len(v.Snapshot.Agents) != 1 || v.Snapshot.Agents[0].Status != model.Active {
					t.Errorf("missing active replacement after removal: %q", v.Manifest.ID)
					return
				}
			} else {
				checkStop("L2", "after")
			}
			if v := <-ch; v.Manifest.ID != "end" {
				t.Fatalf("duplicate update after restore: %+v", v)
			}
		})
	}
}

func TestSubscribeAgentSnapshotsRetiringStop(t *testing.T) {
	s, _ := snapshotStopFixture(t)
	h, e := s.agents, s.agents.runs["run"]
	e.manifest.LaunchID = "L1"
	list := h.list
	h.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
		// Removal arrives while this List is reading the retiring launch.
		h.publish(agentEvent{Run: "run", WS: "ws", Removed: true, launch: launchOf(e.manifest)})
		e.snap.Revision = "last"
		e.snap.Agents[0].Status, e.snap.Agents[0].StatusAt = model.Done, time.Now()
		return list(ctx)
	}
	ch := subscribeSnapshots(t, s)
	h.publish(agentEvent{Run: "end", Removed: true})
	if v := <-ch; v.Initial || v.Snapshot.Revision != "last" || !(<-ch).Removed || (<-ch).Manifest.ID != "end" {
		t.Errorf("retiring Stop did not precede removal, first revision=%q", v.Snapshot.Revision)
	}
}

func TestSubscribeAgentSnapshotsInvalidatesSameRevision(t *testing.T) {
	for _, mode := range []string{"relaunch", "late-removal", "engine", "overflow"} {
		t.Run(mode, func(t *testing.T) {
			s, _ := snapshotStopFixture(t)
			h := s.agents
			e := h.runs["run"]
			e.snap.Revision, e.manifest.LaunchID = "same", "L1"
			card := func() agentEvent {
				t.Helper()
				ev := agentEvent{WS: "ws"}
				if _, _, err := h.teamWithEvent(t.Context(), "run", "", nil, 0, false, &ev); err != nil {
					t.Fatal(err)
				}
				return ev
			}
			prev := card()
			ch := subscribeSnapshots(t, s)
			end := agentEvent{Run: "end", Removed: true}
			if mode == "overflow" {
				list := h.list
				h.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
					h.publish(end)
					return list(ctx)
				}
				for range 65 {
					h.publish(agentEvent{WS: "ws", Launch: true})
				}
				e.manifest.Title = "updated"
				h.publish(agentEvent{Run: "run", WS: "ws"}) // bare invalidation
			} else {
				if mode == "engine" {
					e.manifest.Profile.Engine = "codex"
				} else {
					e.manifest.LaunchID = "L2"
				}
				next := card()
				if prev.sameObservation(next) {
					t.Fatal("poll would suppress the new launch")
				}
				h.publish(next)
				if mode == "late-removal" {
					h.publish(agentEvent{Run: "run", WS: "ws", Removed: true, launch: prev.launch})
				}
				h.publish(end)
			}
			if v := <-ch; !v.Initial || v.Manifest.Title != "" || v.Manifest.LaunchID != "L1" {
				t.Fatalf("bad initial snapshot: %+v", v)
			}
			if v := <-ch; v.Initial || v.Manifest.Title != e.manifest.Title || launchOf(v.Manifest) != launchOf(e.manifest) || v.Snapshot.Revision != "same" {
				t.Fatalf("missing refresh at unchanged revision: launch=%q removed=%v", v.Manifest.LaunchID, v.Removed)
			}
			if v := <-ch; v.Manifest.ID != "end" {
				t.Fatalf("duplicate refresh: %+v", v)
			}
		})
	}
}

func TestSubscribeAgentSnapshotsIgnoresPreSubscriptionCard(t *testing.T) {
	s, _, old := orderedCardFixture(t)
	ch := subscribeSnapshots(t, s) // the initial listing was empty
	s.agents.publish(old)
	s.agents.publish(agentEvent{Run: "end", Removed: true})
	if v := <-ch; v.Manifest.ID != "end" {
		t.Fatalf("pre-subscription card revived %q", v.Manifest.ID)
	}
}

func TestSubscribeAgentSnapshotsReloadsLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"first-read", "cached", "rebuild"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			s := agentEventStreamFixture(t)
			t.Cleanup(s.bg.Wait)
			s.loadEvery.Store(int64(time.Hour))
			m := model.Manifest{ID: "run", WorkspaceID: "ws", LaunchID: "L1", RootSessionID: "root",
				CWD: t.TempDir(), NativeHome: t.TempDir(), Profile: model.Profile{Engine: "claude"}}
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "test"})
			at, code := time.Now(), 129
			if err := store.Write(m.ID, "runtime.json", model.Runtime{LaunchID: m.LaunchID, Exited: &at, ExitCode: &code}); err != nil {
				t.Fatal(err)
			}
			h := s.agents
			h.list = func(context.Context) ([]ptyd.Info, int, error) {
				return []ptyd.Info{{ID: "term", WS: "ws", Alive: true, Agent: []byte(`{"run":"run","engine":"claude"}`)}}, 1, nil
			}
			if mode != "first-read" {
				if v, err := s.agentSnapshot(m.ID); err != nil || !v.Snapshot.ProcessExited {
					t.Fatalf("expected cached L1 exit, got %+v, %v", v, err)
				}
			}
			started, release := holdWholeLoad(t, m.ID, 0)
			if mode != "cached" {
				e, err := h.entry(m.ID)
				if err != nil {
					t.Fatal(err)
				}
				h.readAll(e)
				select {
				case <-started:
				case <-time.After(time.Second):
					t.Fatal("L1 read did not start")
				}
			}
			// The old wrapper's runtime can outlive a manifest rewrite.
			m.LaunchID = "L2"
			if err := s.WithManifest(m.ID, func() error { return store.Write(m.ID, "manifest.json", m) }); err != nil {
				t.Fatal(err)
			}
			release()
			v := <-subscribeSnapshots(t, s)
			if !v.Initial || v.Manifest.LaunchID != "L2" || v.Snapshot.ProcessExited ||
				len(v.Snapshot.Agents) != 1 || v.Snapshot.Agents[0].Status != model.Active {
				t.Fatalf("new launch inherited a stale snapshot: %+v", v)
			}
		})
	}
}

func TestAgentSnapshotHandoffKeepsUpdates(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"interrupt-first-read", "refresh-during-rebuild"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			s, _ := snapshotStopFixture(t)
			h := s.agents
			m := h.runs["run"].manifest
			h.forget(nil)
			m.NativeHome, m.RootSessionID = t.TempDir(), "root"
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			notificationHook(t, m, "UserPromptSubmit", map[string]any{"prompt": "test"})
			interrupted := mode == "interrupt-first-read"
			if !interrupted {
				if v, err := s.agentSnapshot(m.ID); err != nil || v.Snapshot.Agents[0].Status != model.Active {
					t.Fatalf("missing active baseline: %+v, %v", v, err)
				}
				<-h.wake
			}
			e, err := h.entry(m.ID)
			if err != nil {
				t.Fatal(err)
			}
			// Hold the parsed result, not the start of the read. The update
			// below must reach the new loader even with a long cache lifetime.
			captured, release := make(chan struct{}), make(chan struct{})
			held := func(l *providers.Loader, m model.Manifest) model.Snapshot {
				snap := defaultWholeLoad(l, m)
				close(captured)
				select {
				case <-release:
				case <-t.Context().Done():
				}
				return snap
			}
			previous := wholeLoad.Swap(&held)
			defer wholeLoad.Store(previous)
			h.readAll(e)
			timed(t, "scan", time.Second, func() { <-captured })
			if !interrupted {
				notificationHook(t, m, "Stop", nil)
				e.mu.Lock()
				e.loadedAt = time.Time{}
				e.mu.Unlock()
				if v, err := s.agentSnapshot(m.ID); err != nil || v.Snapshot.Agents[0].Status != model.Done {
					t.Fatalf("missing incremental completion: %+v, %v", v, err)
				}
			} else if err := h.interrupt(m.ID, time.Now()); err != nil {
				t.Fatal(err)
			}
			close(release)
			timed(t, "handoff", time.Second, func() { <-h.wake })
			v := <-subscribeSnapshots(t, s)
			if !v.Initial || len(v.Snapshot.Agents) == 0 || v.Snapshot.Agents[0].Status != model.Done ||
				v.Snapshot.Agents[0].Interrupted != interrupted {
				t.Fatalf("handoff lost an update: %+v", v)
			}
		})
	}
}

func TestAgentEventRechecksLaunchAfterForkRead(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"rewrite", "evict"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			s, _ := snapshotStopFixture(t)
			h := s.agents
			old := h.runs["run"]
			old.manifest.LaunchID, old.manifest.ForkRunID = "L1", "source"
			src := model.Manifest{ID: "source", CWD: t.TempDir(), NativeHome: t.TempDir()}
			if err := store.Create(src); err != nil {
				t.Fatal(err)
			}
			started, release := holdWholeLoad(t, src.ID, 0)
			done := make(chan error, 1)
			var ev agentEvent
			go func() {
				_, _, err := h.teamWithEvent(t.Context(), "run", "", nil, 0, false, &ev)
				done <- err
			}()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("no source title read")
			}
			m := old.manifest
			m.LaunchID, m.ForkRunID, m.NativeHome = "L2", "", t.TempDir()
			if mode == "evict" {
				h.forget(map[string]bool{})
			}
			if err := s.WithManifest(m.ID, func() error { return store.Create(m) }); err != nil {
				t.Fatal(err)
			}
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			current, err := s.agentSnapshot(m.ID)
			if err != nil || ev.launch != launchOf(m) || ev.Revision != shortRevision(current.Snapshot.Revision) {
				t.Fatalf("late event did not match the current launch: %+v, %v", ev, err)
			}
		})
	}
}

func TestAgentEventRelaunchKeepsPriorPTYEvidence(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s, _ := snapshotStopFixture(t)
	h := s.agents
	e := h.runs["run"]
	e.manifest.LaunchID = "L1"
	info := ptyd.Info{ID: "old", Alive: true}
	if v, _, err := h.teamWithInfo("run", info.ID, &info, 100, false); err != nil || v.State != state.Working {
		t.Fatalf("expected working L1, got %s, %v", v.State, err)
	}

	// The restore may rewrite the manifest before poll sees the new PID.
	m := e.manifest
	m.LaunchID, m.NativeHome = "L2", t.TempDir()
	if err := s.WithManifest(m.ID, func() error { return store.Create(m) }); err != nil {
		t.Fatal(err)
	}
	if len(e.workingAt) != 0 || len(e.observations) != 0 {
		t.Fatal("L2 retained live terminal observations from L1")
	}
	info.ID = "new"
	v, _, err := h.teamWithInfo("run", info.ID, &info, 101, false)
	if err != nil || v.State != state.Done || v.Settling {
		t.Fatalf("L2 inherited L1's debounce: %+v, %v", v.View, err)
	}
	if !h.observedAtPTY(100)["run"].working || h.observedAtPTY(101)["run"].working {
		t.Fatalf("wrong working state by daemon: %v", e.workingAt)
	}
	h.prune(nil)
	h.markActive(map[string]bool{"run": true})
	if h.observedAtPTY(100)["run"].working {
		t.Fatal("closed run retained prior restart evidence")
	}
}

func TestAgentSeenKeepsConcurrentMarksAfterEviction(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, launch := range []string{"L1", "L2"} {
		t.Run(launch, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			s, _ := snapshotStopFixture(t)
			h := s.agents
			old := h.runs["run"]
			old.manifest.LaunchID, old.manifest.ForkRunID = "L1", "source"
			at := time.Now()
			for i := range old.snap.Agents {
				a := &old.snap.Agents[i]
				a.Status, a.StatusAt = model.Waiting, at
				a.Ask = &model.Ask{ID: a.ID, Kind: "question", Text: a.ID + "?", At: at}
			}
			if err := store.Create(model.Manifest{ID: "source", CWD: t.TempDir(), NativeHome: t.TempDir()}); err != nil {
				t.Fatal(err)
			}
			q1 := questionIdentity(old.manifest, old.snap.Agents[0])
			started, release := holdWholeLoad(t, "source", 0)
			done := make(chan error, 1)
			go func() { done <- h.mark(t.Context(), "run", "", false, []string{q1}) }()
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("no source title read")
			}

			h.forget(map[string]bool{})
			m := old.manifest
			m.ForkRunID, m.LaunchID = "", launch
			if err := store.Create(m); err != nil {
				t.Fatal(err)
			}
			cur := &agentRun{manifest: m, ready: old.ready, loadedAt: at, snap: old.snap}
			cur.track.ResetAt = at.Add(-time.Hour)
			h.runs[m.ID] = cur
			q2 := questionIdentity(m, cur.snap.Agents[1])
			if err := h.mark(t.Context(), m.ID, "", false, []string{q2}); err != nil {
				t.Fatal(err)
			}
			seenAt := cur.track.SeenAt
			release()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			want := []string{q2}
			if launch == "L1" {
				want = []string{q1, q2}
			}
			var saved agentMarks
			if err := store.Read(m.ID, marksFile, &saved); err != nil || !slices.Equal(saved.WaitingSeen, want) ||
				!saved.ResetAt.Equal(cur.track.ResetAt) || !saved.SeenAt.Equal(seenAt) {
				t.Fatalf("late request overwrote marks: %+v, want %v, err %v", saved, want, err)
			}
		})
	}
}

func TestSubscribeAgentSnapshotsRemovalDuringResync(t *testing.T) {
	for _, when := range []string{"during-list", "after-list"} {
		t.Run(when, func(t *testing.T) {
			s, _ := snapshotStopFixture(t)
			h := s.agents
			ch := subscribeSnapshots(t, s)
			removed := agentEvent{Run: "run", WS: "ws", Removed: true}
			h.list = func(context.Context) ([]ptyd.Info, int, error) {
				if when == "during-list" {
					h.publish(removed)
				}
				return nil, 1, nil
			}
			for range 65 {
				h.publish(agentEvent{WS: "ws", Launch: true})
			}
			if !(<-ch).Initial {
				t.Fatal("missing initial snapshot")
			}
			if v := <-ch; !v.Removed || v.Manifest.ID != "run" {
				t.Fatalf("missing removal: %+v", v)
			}
			if when == "after-list" {
				h.publish(removed)
			}
			h.publish(agentEvent{Run: "end", Removed: true})
			if v := <-ch; v.Manifest.ID != "end" {
				t.Fatalf("duplicate removal: %+v", v)
			}
		})
	}
}

func TestSubscribeAgentSnapshotsLateCardAfterRemoval(t *testing.T) {
	s, _ := snapshotStopFixture(t)
	h := s.agents
	ch := subscribeSnapshots(t, s)
	old := agentEvent{WS: "ws"}
	if _, _, err := h.teamWithEvent(t.Context(), "run", "", nil, 0, false, &old); err != nil {
		t.Fatal(err)
	}
	// The queued removal makes the first read obsolete even if a new
	// launch is still holding the run lock.
	e := h.runs["run"]
	e.mu.Lock()
	defer e.mu.Unlock()
	h.publish(old)
	h.publish(agentEvent{Run: "run", WS: "ws", Removed: true})
	h.publish(old) // a slow detail request completes after the poll
	h.publish(agentEvent{Run: "end", Removed: true})
	if !(<-ch).Initial || !(<-ch).Removed {
		t.Fatal("missing baseline or removal")
	}
	if v := <-ch; v.Manifest.ID != "end" {
		t.Fatalf("old card revived a removed run: %+v", v)
	}
}

func subscribeSnapshots(t *testing.T, s *Server) <-chan AgentSnapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	t.Cleanup(cancel)
	ch, err := s.SubscribeAgentSnapshots(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

func TestSubscribeAgentSnapshotsDuringListing(t *testing.T) {
	s, publish := snapshotStopFixture(t)
	list := s.agents.list
	s.agents.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
		publish("history", model.Done, time.Now().Add(-time.Hour))
		publish("live", model.Done, time.Now())
		return list(ctx)
	}
	ch := subscribeSnapshots(t, s)
	s.agents.publish(agentEvent{Run: "run", Removed: true})
	if first := <-ch; !first.Initial || first.Snapshot.Revision != "live" {
		t.Fatalf("unexpected initial snapshot: %+v", first)
	}
	// The live Stop is also in the initial snapshot. Automation ignores
	// Initial, so it needs exactly one delivery after the baseline.
	if next := <-ch; next.Initial || next.Snapshot.Revision != "live" || len(next.Snapshot.Agents) != 2 {
		t.Fatalf("lost live Stop during initial List: revision=%q removed=%t", next.Snapshot.Revision, next.Removed)
	}
	if v := <-ch; !v.Removed {
		t.Fatalf("duplicate Stop after initial List: %+v", v)
	}
}

func TestSubscribeAgentSnapshotsStopOnFirstRead(t *testing.T) {
	s, _ := snapshotStopFixture(t)
	list := s.agents.list
	s.agents.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
		// The first read sees this turn before the poll publishes anything.
		e := s.agents.runs["run"]
		e.snap.Revision = "first-stop"
		e.snap.Agents[0].Status, e.snap.Agents[0].StatusAt = model.Done, time.Now()
		return list(ctx)
	}
	ch := subscribeSnapshots(t, s)
	first := <-ch
	if !first.Initial || first.Snapshot.Revision != "first-stop" {
		t.Fatalf("initial snapshot = %+v", first)
	}
	first.Snapshot.Agents[0].Status = model.Active
	select {
	case v := <-ch:
		if v.Initial || v.Snapshot.Revision != "first-stop" || v.Snapshot.Agents[0].Status != model.Done {
			t.Fatalf("missing live Stop: %+v", v)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop seen on first read required a later event")
	}
	s.agents.publish(agentEvent{Run: "run", Revision: "first-stop", State: "done"})
	s.agents.publish(agentEvent{Run: "run", Removed: true})
	if v := <-ch; !v.Removed {
		t.Fatalf("late poll repeated the Stop: %+v", v)
	}
}

func TestSubscribeAgentSnapshotsStopBeforeFirstListing(t *testing.T) {
	s, publish := snapshotStopFixture(t)
	first := true
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		if first {
			first = false
			// Both the Stop and removal overflow before either listing ever
			// includes this short-lived run.
			for range 64 {
				s.agents.publish(agentEvent{Launch: true, WS: "ws"})
			}
			publish("gone", model.Done, time.Now())
			s.agents.publish(agentEvent{Run: "run", Removed: true})
		} else {
			s.agents.publish(agentEvent{Run: "marker", Removed: true})
		}
		return nil, 1, nil
	}
	ch := subscribeSnapshots(t, s)
	if v := <-ch; v.Initial || v.Snapshot.Revision != "gone" {
		t.Fatalf("lost Stop for a vanished run on resync: got %q", v.Manifest.ID)
	}
	if v := <-ch; !v.Removed || v.Manifest.ID != "run" {
		t.Fatalf("missing removal after Stop: %+v", v)
	}
}

func TestSubscribeAgentSnapshotsKeepsNativeStops(t *testing.T) {
	s, publish := snapshotStopFixture(t)
	// Both readers pause on the initial send. Only the first overflows,
	// so the same two child turns exercise resync and ordinary delivery.
	overflow := subscribeSnapshots(t, s)
	for range 64 {
		s.agents.publish(agentEvent{Launch: true, WS: "ws"})
	}
	readers := []<-chan AgentSnapshot{overflow, subscribeSnapshots(t, s)}
	now := time.Now()
	publish("interrupted", model.Done, now.Add(time.Millisecond))
	publish("first", model.Done, now.Add(time.Second))
	publish("next", model.Active, now.Add(2*time.Second))
	publish("second", model.Done, now.Add(3*time.Second))
	publish("latest", model.Active, now.Add(4*time.Second))
	for _, ch := range readers {
		if initial := <-ch; !initial.Initial || len(initial.Snapshot.Agents) != 2 || initial.Snapshot.Agents[1].Changes[0].Path != "history" {
			t.Fatalf("initial snapshot = %+v", initial)
		}
		check := func(path string, status model.Status, offset time.Duration) {
			t.Helper()
			v := <-ch
			agents := v.Snapshot.Agents
			if v.Initial || v.Error != nil || len(agents) == 0 {
				t.Fatalf("missing %s: %+v", path, v)
			}
			a := agents[len(agents)-1]
			if a.ID != "child" || len(a.Changes) != 1 || a.Changes[0].Path != path ||
				a.Interrupted || a.Status != status || !a.StatusAt.Equal(now.Add(offset)) {
				t.Fatalf("want %s, got %s %s %v", path, a.ID, a.Status, a.Changes)
			}
			a.Changes[0].Path = "edited by consumer"
		}
		check("first", model.Done, time.Second)
		check("second", model.Done, 3*time.Second)
		check("latest", model.Active, 4*time.Second)
	}
	publish("latest", model.Active, now.Add(4*time.Second))
	s.agents.publish(agentEvent{Run: "run", Removed: true})
	for _, ch := range readers {
		if v := <-ch; !v.Removed || v.Manifest.ID != "run" {
			t.Fatalf("replayed an already delivered revision: %s", v.Snapshot.Revision)
		}
	}
}

func TestSnapshotStopsBounded(t *testing.T) {
	sub := &agentSub{C: make(chan agentEvent, 2)}
	h := &agentHub{}
	h.snapshots.subs = map[*agentSub]*snapshotStops{sub: {}}
	e := &agentRun{manifest: model.Manifest{ID: "run"}}
	var order uint64
	for i := 1; i <= 3; i++ {
		e.snap.Agents = []model.Agent{{ID: "lead", Status: model.Done, StatusAt: time.Unix(int64(i), 0)}}
		h.observeSnapshot(nil, "run", e, false)
		order = h.observeSnapshot(nil, "run", e, false) // repeated observations of the same turn use one slot
	}
	got := h.snapshots.take(sub, "run", nil, 0, order, "")
	if len(got) != 3 || got[0].Error == nil || got[1].Snapshot.Agents[0].StatusAt.Unix() != 2 ||
		got[2].Snapshot.Agents[0].StatusAt.Unix() != 3 || len(h.snapshots.take(sub, "run", nil, 0, order, "")) != 0 {
		t.Fatalf("expected an overflow warning and the two most recent turns, got %+v", got)
	}
}

func TestAgentRunLockCancellation(t *testing.T) {
	s := agentEventStreamFixture(t)
	m := model.Manifest{ID: store.NewID(), CWD: t.TempDir(), NativeHome: t.TempDir(), Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, fn func(context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		var err error
		timed(t, "cancelled lock wait", time.Second, func() { err = fn(ctx) })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("waiting for lock: %v", err)
		}
	}
	t.Run("cold manifest", func(t *testing.T) {
		h := s.agents
		unlock := h.lockRun(m.ID)
		defer unlock()
		check(t, func(ctx context.Context) error {
			_, err := s.agentSnapshotContext(ctx, m.ID)
			return err
		})
		if h.manifestLocks[m.ID].users != 1 || h.runs[m.ID] != nil {
			t.Fatal("canceled reader retained the manifest lock or loaded the run")
		}
	})
	e, err := s.agents.load(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	e.mu.Unlock()
	t.Run("snapshot", func(t *testing.T) {
		e.mu.Lock()
		defer e.mu.Unlock()
		check(t, func(ctx context.Context) error {
			_, err := s.agentSnapshotContext(ctx, m.ID)
			return err
		})
	})
	t.Run("exit while hook is busy", func(t *testing.T) {
		s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
			return []ptyd.Info{{ID: "term", Agent: []byte(`{"run":"` + m.ID + `","engine":"claude"}`)}}, 1, nil
		}
		sub, stop := s.agents.subscribe()
		defer stop()
		err := store.WithRunLock(m.ID, func() error {
			check(t, func(ctx context.Context) error {
				s.streamAgentEvents(ctx, sub, "", func(agentEvent) bool {
					t.Error("canceled feed published an exit")
					return false
				}, nil)
				return ctx.Err()
			})
			return nil
		})
		if err != nil || e.marks.ExitMarked {
			t.Fatalf("canceled exit: err=%v marked=%v", err, e.marks.ExitMarked)
		}
		terms, _, _ := s.agents.list(t.Context())
		s.agents.ptyExitedContext(t.Context(), m.ID, terms[0])
		if !e.marks.ExitMarked {
			t.Fatal("next observation did not record the exit")
		}
	})
	for _, name := range []string{"resync", "resync-exited"} {
		t.Run(name, func(t *testing.T) {
			defer s.bg.Wait()
			e.mu.Lock()
			defer e.mu.Unlock()
			first := true
			s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
				if first {
					first = false
					return nil, 1, nil
				}
				return []ptyd.Info{{ID: "term", Alive: name == "resync", Agent: []byte(`{"run":"` + m.ID + `","engine":"claude"}`)}}, 1, nil
			}
			check(t, func(ctx context.Context) error {
				views, err := s.SubscribeAgentSnapshots(ctx)
				if err != nil {
					return err
				}
				s.agents.subMu.Lock()
				for sub := range s.agents.subs {
					sub.requestResyncLocked()
				}
				s.agents.subMu.Unlock()
				if _, ok := <-views; ok {
					return errors.New("snapshot sent while run was locked")
				}
				return ctx.Err()
			})
		})
	}
	t.Run("submit", func(t *testing.T) {
		s.submitLocks = map[string]*submitLock{"term": {}}
		if err := store.WithRunLock(m.ID, func() error {
			check(t, func(ctx context.Context) error {
				defer s.lockSubmit("term")()
				return s.writeUnlessWaiting(ctx, m.ID, "term", time.Time{}, errAgentWaiting, func() error {
					return errors.New("unexpected write")
				})
			})
			timed(t, "next submit", time.Second, func() { s.lockSubmit("term")() })
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("guarded write", func(t *testing.T) {
		err := s.writeUnlessWaiting(t.Context(), m.ID, "", time.Time{}, errAgentWaiting, func() error {
			if e.mu.TryLock() {
				e.mu.Unlock()
				t.Fatal("run unlocked during write")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
			defer cancel()
			return store.WithRunLockContext(ctx, m.ID, func() error { return errors.New("hook entered during write") })
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("hook lock during write: %v", err)
		}
	})
}
