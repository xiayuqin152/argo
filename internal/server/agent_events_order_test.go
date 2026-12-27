package server

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/events"
	"loom/internal/phone"
	"loom/internal/ptyd"
)

func TestAgentEventStreamSignalsBeforeResync(t *testing.T) {
	for _, err := range []error{nil, ptyd.ErrNoAnswer} {
		checkAgentSignals(t, err)
	}
}

func checkAgentSignals(t *testing.T, listErr error) {
	t.Helper()
	s := agentEventStreamFixture(t)
	s.closed = true // no background job observer
	s.bgWatch = newBackgroundWatch(s)
	h := s.agents
	sub, stop := h.subscribe()
	defer stop()
	pinned := false
	want := []agentEvent{
		{WS: "ws", Terminal: "t", Wakes: true},
		{WS: "ws", Terminal: "t", TerminalState: true},
		{WS: "ws", Terminal: "t", Pinned: &pinned},
		{WS: "other", Terminal: "t", Title: "other"},
		{External: true},
		{WS: "ws", Launch: true},
	}
	lists := 0
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		lists++
		h.publish(agentEvent{WS: "ws", Terminal: "t", Title: "old"})
		for range cap(sub.C) {
			h.publish(agentEvent{Run: "noise", Revision: "progress"})
		}
		for range 2 {
			for _, ev := range want {
				h.publish(ev)
			}
		}
		return nil, 0, listErr
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var got []agentEvent
	s.streamAgentEvents(ctx, sub, "", func(ev agentEvent) bool {
		if ev.External {
			t.Fatal("external sent as a card")
		}
		got = append(got, ev)
		return !ev.Launch
	}, func(signal string) bool {
		got = append(got, agentEvent{External: signal == "external"})
		return true
	})
	if lists != 1 || !slices.Equal(got, want) {
		t.Fatalf("initial error=%v lists=%d, signals=%+v", listErr, lists, got)
	}
}

func TestAgentEventStreamRemovalUntilRevival(t *testing.T) {
	s, term, _ := orderedCardFixture(t)
	h := s.agents
	sub, stop := h.subscribe()
	defer stop()
	live := agentEvent{Run: "r", WS: "ws", Revision: "v"}
	gone := agentEvent{Run: "r", WS: "ws", Removed: true}
	bare := agentEvent{Run: "r", WS: "ws"}
	first := agentEvent{Run: "other", WS: "ws", Removed: true}
	end := agentEvent{WS: "ws", Launch: true}
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		h.publish(live)
		h.list = func(context.Context) ([]ptyd.Info, int, error) {
			h.publish(gone)
			h.publish(bare)
			// This read finishes before the second removal but reaches
			// the subscriber after it. Only the later live card revives r.
			delayed := agentEvent{WS: term.WS}
			if _, _, err := h.teamWithEvent(t.Context(), "r", term.ID, &term, 1, false, &delayed); err != nil {
				t.Fatal(err)
			}
			for _, ev := range []agentEvent{gone, delayed, live, gone, first, end} {
				h.publish(ev)
			}
			return nil, 1, nil
		}
		return nil, 0, ptyd.ErrNoAnswer
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var got []agentEvent
	s.streamAgentEvents(ctx, sub, "ws", func(ev agentEvent) bool {
		got = append(got, ev)
		if len(got) == 1 {
			h.retryResyncs()
		}
		return !ev.Launch
	}, nil)
	if !slices.Equal(got, []agentEvent{live, gone, bare, live, gone, first, end}) {
		t.Fatalf("events=%+v", got)
	}
}

func orderedCardFixture(t *testing.T) (*Server, ptyd.Info, agentEvent) {
	t.Helper()
	s := agentEventStreamFixture(t)
	s.continues, s.ends, s.trust = newContinueEngine(s), newEndRecorder(s), newTrustNotices()
	s.loadEvery.Store(int64(time.Hour))
	h := s.agents
	term := ptyd.Info{ID: "t", WS: "ws", Alive: true, Agent: []byte(`{"run":"r","engine":"claude"}`)}
	e := &agentRun{manifest: model.Manifest{ID: "r", WorkspaceID: "ws", CWD: t.TempDir()},
		loadedAt: time.Now(), ready: make(chan struct{})}
	close(e.ready)
	h.runs["r"] = e
	e.snap = model.Snapshot{Revision: "old", Agents: []model.Agent{{ID: "lead", Status: model.Active, StatusAt: time.Now()}}}
	old := agentEvent{WS: term.WS}
	if _, _, err := h.teamWithEvent(t.Context(), "r", term.ID, &term, 1, false, &old); err != nil {
		t.Fatal(err)
	}
	e.snap.Revision = "new"
	return s, term, old
}

func TestAgentEventStreamOrdersSnapshotAndLiveCards(t *testing.T) {
	s, term, old := orderedCardFixture(t)
	h := s.agents
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	gone := agentEvent{Run: "r", WS: "ws", Removed: true}
	for _, phase := range []string{"queued", "restored", "overflow", "removed"} {
		h.list = func(context.Context) ([]ptyd.Info, int, error) {
			h.publish(old)
			if phase == "overflow" {
				for range 64 {
					h.publish(old)
				}
				h.list = func(context.Context) ([]ptyd.Info, int, error) {
					h.publish(agentEvent{WS: "ws", Launch: true})
					return []ptyd.Info{term}, 1, nil
				}
			}
			if phase == "restored" || phase == "overflow" {
				h.publish(gone)
				h.publish(agentEvent{Run: "r", WS: term.WS, Revision: shortRevision("new")})
			}
			return []ptyd.Info{term}, 1, nil
		}
		s.PhoneWaits = func(string) []phone.AgentWait {
			if phase == "removed" {
				h.publish(gone) // List saw the terminal before this removal
			}
			return nil
		}
		sub, stop := h.subscribe()
		old.order = h.eventOrder.Add(1) // observed during this subscription, before List
		var got []int
		s.streamAgentEvents(ctx, sub, "ws", func(ev agentEvent) bool {
			if ev.Launch {
				return false
			}
			if ev.Removed {
				got = append(got, -1)
				return true
			}
			if ev.Revision != shortRevision("new") {
				t.Fatalf("snapshot rolled back to %q", ev.Revision)
			}
			got = append(got, ev.PlanDone)
			if len(got) == 1 && phase != "overflow" {
				h.publish(old) // observed before, enqueued after the snapshot
				ev.PlanDone, ev.PlanTotal = 1, 2
				h.publish(ev)
				h.publish(ev)
				h.publish(agentEvent{WS: "ws", Launch: true})
			}
			return true
		}, nil)
		stop()
		want := []int{0, 1}
		if phase == "overflow" {
			want = []int{0}
		} else if phase == "removed" {
			want = []int{0, -1, 1}
		}
		if ctx.Err() != nil || !slices.Equal(got, want) {
			t.Fatalf("%s: plan progression %v, ctx=%v", phase, got, ctx.Err())
		}
	}
}

func TestAgentWatcherLastFeedRetiresPollBeforeReconnect(t *testing.T) {
	s := agentEventStreamFixture(t)
	h := s.agents
	h.closed, s.timing.PollEvery = false, time.Hour
	entered, release := make(chan struct{}, 2), make(chan struct{})
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		entered <- struct{}{}
		<-release // the old listing is still in flight after Close
		return nil, 0, ptyd.ErrNoAnswer
	}
	defer func() { close(release); s.bg.Wait() }()
	for range 3 {
		feed, err := (agentsFeed{s}).Open(events.Request{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for range 2 { // opening the feed and starting the poll
			select {
			case <-entered:
			case <-time.After(time.Second):
				feed.Close()
				t.Fatal("missing listing")
			}
		}
		feed.Close()
		if h.polling() {
			t.Fatal("next connection would reuse the closing feed's poll")
		}
	}
}

func TestAgentPollAfterSlowListing(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.timing.PollEvery = 20 * time.Millisecond
	s.ends = newEndRecorder(s)
	s.ends.scannedAt = 1
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var observed time.Time
	s.agents.list = func(context.Context) ([]ptyd.Info, int, error) {
		if observed.IsZero() {
			// A tick during List predates the snapshots and the unmanaged scan.
			time.Sleep(2 * s.timing.PollEvery)
			observed = time.Now()
		} else {
			if age := time.Since(observed); age < s.timing.PollEvery {
				t.Fatalf("next regular poll arrived inside the scan throttle after %v", age)
			}
			cancel()
		}
		return nil, 1, nil
	}
	s.agents.poll(ctx)
	if ctx.Err() != context.Canceled {
		t.Fatal("missing second poll")
	}
}

func orderedPollFixture(t *testing.T) (*Server, ptyd.Info, *agentRun) {
	t.Helper()
	s, term, _ := orderedCardFixture(t)
	h, e := s.agents, s.agents.runs["r"]
	s.queue, s.timing.PollEvery = &queueHub{}, time.Hour
	s.continues.loaded, s.ends.scannedAt = true, 1
	h.checkout.init()
	h.checkout.dirs[e.manifest.CWD] = checkoutDirs{} // no Git lookup
	return s, term, e
}

func TestAgentPollBetweenListings(t *testing.T) {
	s, term, e := orderedPollFixture(t)
	h := s.agents
	ch := subscribeSnapshots(t, s)
	h.list = func(context.Context) ([]ptyd.Info, int, error) { return []ptyd.Info{term}, 1, nil }
	sub, stop := h.subscribe()
	defer stop()
	if cards := h.resync(t.Context(), sub, "", map[string]string{}); len(cards) != 1 {
		t.Fatal("initial listing missed the run")
	}
	// Another reader sees the only native Stop. No poll ever saw the run.
	e.snap.Revision = "stop"
	e.snap.Agents[0].Status, e.snap.Agents[0].StatusAt = model.Done, time.Now()
	if _, err := s.AgentSnapshots(t.Context()); err != nil {
		t.Fatal(err)
	}
	late, cancelLate := h.subscribe()
	defer cancelLate()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	pass := 0
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		pass++
		h.wakeSoon()
		switch pass {
		case 1:
			return nil, 0, ptyd.ErrNoAnswer
		case 2:
			if len(sub.C) != 0 {
				t.Fatal("failed List removed the card")
			}
		case 4:
			cancel()
		}
		return nil, 1, nil
	}
	h.poll(ctx)
	if len(sub.C) != 1 || !(<-sub.C).Removed || len(late.C) != 0 {
		t.Error("missing or misdirected removal between polls")
	}
	h.publish(agentEvent{Run: "end", Removed: true})
	if v := <-ch; v.Snapshot.Revision != "stop" || !(<-ch).Removed || (<-ch).Manifest.ID != "end" {
		t.Errorf("missing Stop before removal, first run=%q", v.Manifest.ID)
	}
}

func TestAgentEventStreamPollPublishesOnlyCurrentChanges(t *testing.T) {
	s, term, e := orderedPollFixture(t)
	h := s.agents
	sub, stop := h.subscribe()
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	// Observe 0/2 twice, 1/2 twice, then retire the poll during 2/2.
	pass := 0
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		e.snap.Agents[0].Plan = &model.Plan{Done: pass / 2, Total: 2}
		e.viewAt = time.Time{}
		pass++
		h.wake <- struct{}{}
		return []ptyd.Info{term}, 1, nil
	}
	s.PhoneWaits = func(string) []phone.AgentWait {
		if pass == 5 {
			cancel()
		}
		return nil
	}
	h.poll(ctx)
	if pass != 5 || len(sub.C) != 2 {
		t.Fatalf("%d events from %d passes", len(sub.C), pass)
	}
	for done := range 2 {
		ev := <-sub.C
		if ev.PlanDone != done || ev.PlanTotal != 2 || ev.Revision != shortRevision("new") {
			t.Fatalf("plan event %d: %+v", done, ev)
		}
	}
}

func TestAgentPollStaleLaunch(t *testing.T) {
	s, old, e := orderedPollFixture(t)
	h := s.agents
	e.manifest.LaunchID = "L1"
	old.Agent = []byte(`{"run":"r","launch":"L1"}`)
	current := old
	current.Agent = []byte(`{"run":"r","launch":"L2"}`)
	sub, stop := h.subscribe()
	defer stop()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	pass := 0
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		pass++
		h.wakeSoon()
		switch pass {
		case 2:
			e.manifest.LaunchID = "L2"
		case 3:
			return []ptyd.Info{current}, 1, nil
		case 4:
			old.Alive = false
		case 5:
			cancel()
		}
		return []ptyd.Info{old}, 1, nil
	}
	h.poll(ctx)
	if len(sub.C) != 3 {
		t.Fatalf("want L1, removal, L2. Got %d events", len(sub.C))
	}
	first, gone, next := <-sub.C, <-sub.C, <-sub.C
	if first.launch.id != "L1" || !gone.Removed || gone.launch.id != "L1" || next.launch.id != "L2" {
		t.Fatal("stale listing retired the wrong launch")
	}
	sub.cursor.accept(next, true)
	gone.order = h.eventOrder.Add(1)
	if sub.cursor.accept(gone, true) {
		t.Fatal("late L1 removal evicted L2")
	}
	h.list = func(context.Context) ([]ptyd.Info, int, error) { return []ptyd.Info{old}, 1, nil }
	for _, alive := range []bool{false, true} {
		old.Alive = alive
		if got := h.resync(t.Context(), sub, "ws", sub.cursor.known()); len(got) != 0 {
			t.Errorf("stale listing removed L2 on resync, alive=%v", alive)
		}
	}
	sub.cursor.live["r"] = first
	if got := h.resync(t.Context(), sub, "ws", sub.cursor.known()); len(got) != 1 || !got[0].Removed {
		t.Error("stale listing kept L1 on resync")
	}
}

func TestAgentWatcherRestartsAcrossOverflow(t *testing.T) {
	s, term, _ := orderedCardFixture(t)
	h := s.agents
	restart := func(run string) {
		h.publish(agentEvent{WS: "ws", Run: run, ptyRestarted: true, at: time.Now()})
		h.publish(agentEvent{WS: "ws", Run: run, Removed: true})
	}
	h.list = func(context.Context) ([]ptyd.Info, int, error) {
		restart("late") // races the synthetic removal in this resync
		restart("r")
		h.publish(agentEvent{WS: "ws", Run: "r", State: "working", Revision: shortRevision("new")})
		h.publish(agentEvent{Run: "end", State: "done"})
		return []ptyd.Info{term}, 1, nil
	}
	var got []string
	done := make(chan struct{})
	stop := s.OnAgentState(func(_, run, st string, _ time.Time) {
		switch {
		case run == "gate" && st == "working":
			for range 64 {
				h.publish(agentEvent{Run: "noise", Revision: "progress"})
			}
			restart("r")
			h.publish(agentEvent{Run: "r", State: "working"})
			restart("r")
		case run == "end":
			close(done)
		case run == "r" || run == "late":
			got = append(got, run+"/"+st)
		}
	})
	defer func() { stop(); s.bg.Wait() }()
	h.publish(agentEvent{WS: "ws", Run: "late", State: "working"})
	h.publish(agentEvent{Run: "gate", State: "working"})
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("watcher did not drain")
	}
	want := []string{"late/working", "r/ptyd-restarted", "r/", "r/ptyd-restarted", "r/",
		"late/ptyd-restarted", "late/", "r/ptyd-restarted", "r/", "r/working"}
	if !slices.Equal(got, want) {
		t.Fatalf("callbacks=%q", got)
	}
}

func TestAgentEventStreamCoalescesRepeatedRemoval(t *testing.T) {
	s := agentEventStreamFixture(t)
	h := s.agents
	sub, stop := h.subscribe()
	defer stop()
	for range agentsQueue + 1 {
		h.publish(agentEvent{WS: "ws", Run: "r", Removed: true})
	}
	h.publish(agentEvent{WS: "ws", Launch: true})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	var got []bool
	s.streamAgentEvents(ctx, sub, "ws", func(ev agentEvent) bool {
		got = append(got, ev.Removed)
		return !ev.Launch
	}, nil)
	if !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("repeated removals crowded out launch: %v", got)
	}
}

type agentOverflowSink chan string

func (s agentOverflowSink) Send([]byte) bool   { return true }
func (s agentOverflowSink) End(code, _ string) { s <- code }

func TestAgentEventStreamBoundsPendingSignals(t *testing.T) {
	s := agentEventStreamFixture(t)
	s.agents.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
		for i := range agentsQueue + 1 {
			s.agents.publish(agentEvent{Terminal: strconv.Itoa(i), Wakes: true})
		}
		s.agents.list = func(ctx context.Context) ([]ptyd.Info, int, error) {
			<-ctx.Done()
			return nil, 0, ctx.Err()
		}
		return nil, 1, nil
	}
	ended := make(agentOverflowSink, 1)
	sub, err := (agentsFeed{s}).Open(events.Request{}, ended)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { sub.Close(); s.bg.Wait() }()
	select {
	case code := <-ended:
		if code != events.CodeOverflow {
			t.Fatal(code)
		}
	case <-time.After(time.Second):
		t.Fatal("overflow waited for another listing")
	}
}
