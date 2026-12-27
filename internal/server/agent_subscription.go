package server

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"loom/internal/agent/model"
	"loom/internal/ptyd"
)

// AgentSnapshot is an in-process observation of one hosted run. A replayed
// Stop contains just the completed members, their native times and changes.
type AgentSnapshot struct {
	Manifest model.Manifest
	Snapshot model.Snapshot
	Initial  bool
	Removed  bool
	Error    error
}

// Progress can coalesce in the hub queue. Keep native Stops separately so
// both live reads and overflow recovery see turns superseded by a new prompt.
type snapshotSubscribers struct {
	mu   sync.Mutex
	subs map[*agentSub]*snapshotStops
}

type snapshotStops struct {
	started  time.Time
	pending  []*snapshotStop
	overflow bool
}

type snapshotStop struct {
	AgentSnapshot
	order uint64 // the same observation order as cards and removals
}

// Called under e.mu and snapshots.mu. Only native members decide which turns finished.
func (h *agentHub) observeStopsLocked(e *agentRun, order uint64) {
	ss := &h.snapshots
	if len(ss.subs) == 0 {
		return
	}
	var done map[string]time.Time
	var stopped []model.Agent
	var latest time.Time
	for i := range e.snap.Agents {
		a := &e.snap.Agents[i]
		if a.Status != model.Done || a.Interrupted {
			continue
		}
		if done == nil {
			done = make(map[string]time.Time)
		}
		done[a.ID] = a.StatusAt
		if a.StatusAt.After(e.snapshotDone[a.ID]) {
			if a.StatusAt.After(latest) {
				latest = a.StatusAt
			}
			// Only retain this turn's identity and paths for automation.
			stopped = append(stopped, model.Agent{ID: a.ID, ParentID: a.ParentID, Started: a.Started,
				Status: a.Status, StatusAt: a.StatusAt, Changes: slices.Clone(a.Changes)})
		}
	}
	e.snapshotDone = done
	if len(stopped) == 0 {
		return
	}
	// Share immutable evidence until delivery. Only distinct Stop batches
	// consume this budget, even when the ordinary progress queue overflows.
	m := e.manifest
	stop := &snapshotStop{order: order, AgentSnapshot: AgentSnapshot{
		Manifest: model.Manifest{ID: m.ID, WorkspaceID: m.WorkspaceID, CWD: m.CWD, LaunchID: m.LaunchID,
			Profile: model.Profile{Engine: m.Profile.Engine, Command: m.Profile.Command}},
		Snapshot: model.Snapshot{Revision: e.snap.Revision, Agents: stopped},
	}}
	h.subMu.Lock()
	defer h.subMu.Unlock()
	for sub, q := range ss.subs {
		if latest.Before(q.started) {
			continue // this subscriber saw only historical turns
		}
		if len(q.pending) == cap(sub.C) {
			q.overflow = true
			q.pending = slices.Delete(q.pending, 0, 1)
		}
		q.pending = append(q.pending, stop)
		if r := sub.removals[m.ID]; r.launch == "" || r.launch != m.LaunchID {
			sub.noteRunLocked(m.ID, m.WorkspaceID, m.LaunchID, order)
		}
	}
}

func (ss *snapshotSubscribers) pendingRuns(sub *agentSub) map[string]bool {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	runs := make(map[string]bool)
	for _, stop := range ss.subs[sub].pending {
		runs[stop.Manifest.ID] = true
	}
	return runs
}

// A concurrent List can see the retiring launch's Stop late or its
// replacement's Stop early. Use observation order for untagged records.
func (ss *snapshotSubscribers) take(sub *agentSub, run string, current *agentRun, after, through uint64, launch string) []AgentSnapshot {
	ss.mu.Lock()
	q := ss.subs[sub]
	var out []AgentSnapshot
	if q.overflow {
		out = append(out, AgentSnapshot{Error: errors.New("Agent 完成记录积压，部分记录已丢失")})
		q.overflow = false
	}
	q.pending = slices.DeleteFunc(q.pending, func(stop *snapshotStop) bool {
		if stop.Manifest.ID != run {
			return false
		}
		if id := stop.Manifest.LaunchID; launch != "" && id != "" {
			if id != launch {
				return false
			}
		} else if stop.order <= after || stop.order > through {
			return false
		}
		out = append(out, stop.AgentSnapshot)
		return true
	})
	ss.mu.Unlock()
	// Only copy superseded turns for this subscriber. The current members
	// are delivered in the full snapshot, and other readers share the source.
	for i, stop := range out {
		var done map[string]time.Time
		if current != nil && launchOf(current.manifest) == launchOf(stop.Manifest) {
			done = current.snapshotDone
		}
		out[i].Snapshot.Agents = nil
		for _, a := range stop.Snapshot.Agents {
			if !a.StatusAt.Before(q.started) && !done[a.ID].Equal(a.StatusAt) {
				out[i].Snapshot.Agents = append(out[i].Snapshot.Agents, a.Clone())
			}
		}
	}
	return out
}

func (s *Server) agentSnapshot(run string) (AgentSnapshot, error) {
	return s.agentSnapshotContext(context.Background(), run)
}

func (s *Server) agentSnapshotContext(ctx context.Context, run string) (AgentSnapshot, error) {
	e, err := s.agents.loadContext(ctx, run)
	if err != nil {
		return AgentSnapshot{}, err
	}
	defer e.mu.Unlock()
	return e.snapshotLocked(), nil
}

func (e *agentRun) snapshotLocked() AgentSnapshot {
	view := AgentSnapshot{Manifest: e.manifest, Snapshot: e.snap}
	view.Manifest.Profile.Args = slices.Clone(e.manifest.Profile.Args)
	view.Snapshot.Agents = make([]model.Agent, len(e.snap.Agents))
	for i, a := range e.snap.Agents {
		view.Snapshot.Agents[i] = a.Clone()
	}
	view.Snapshot.Tasks = nil
	view.Snapshot.Warnings = slices.Clone(e.snap.Warnings)
	return view
}

type snapshotVersion struct {
	launch   agentLaunch
	revision string
}

func (v AgentSnapshot) version() snapshotVersion {
	return snapshotVersion{launchOf(v.Manifest), v.Snapshot.Revision}
}

func (h *agentHub) pendingRemoval(sub *agentSub, run, launch string) bool {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	r := sub.removals[run]
	return r.order != 0 && sameChatLaunch(r.launch, launch)
}

// Stamp the card and record its Stops together. A consumer taking a removal
// must not pass the stamp before the associated evidence has been queued.
func (h *agentHub) observeSnapshot(sub *agentSub, run string, e *agentRun, listed bool) uint64 {
	ss := &h.snapshots
	ss.mu.Lock()
	var removal agentMembership
	if sub != nil {
		h.subMu.Lock()
		removal = sub.removals[run]
	}
	order := h.eventOrder.Add(1)
	replaced := e != nil && !sameChatLaunch(removal.launch, e.manifest.LaunchID)
	if sub != nil {
		if listed && e != nil && (removal.order == 0 || replaced) {
			sub.noteRunLocked(run, e.manifest.WorkspaceID, e.manifest.LaunchID, order)
		}
		h.subMu.Unlock()
	}
	if e != nil && (removal.order == 0 || listed || replaced) {
		h.observeStopsLocked(e, order)
	}
	ss.mu.Unlock()
	if removal.order == 0 || replaced && !listed {
		return order
	}
	// List may be the only observation of a replacement, even before its
	// first Stop. Freeze it until the reader reaches the old removal.
	if listed && e != nil && (removal.launch == "" || replaced) {
		if live := ss.live(sub, e, removal.order, order, !replaced); len(live) != 0 {
			if sub.afterRemoval == nil {
				sub.afterRemoval = make(map[uint64][]AgentSnapshot)
			}
			sub.afterRemoval[removal.order] = append(sub.afterRemoval[removal.order], live...)
		}
	}
	return 0
}

// Take pending turns and the live snapshot under one run lock. Several queued
// revisions may all resolve to the same snapshot; clone it only once.
func (h *agentHub) snapshotUpdates(ctx context.Context, sub *agentSub, ev agentEvent, previous snapshotVersion) []AgentSnapshot {
	run := ev.Run
	view := AgentSnapshot{Manifest: model.Manifest{ID: run}, Removed: ev.Removed}
	if ev.Removed {
		h.subMu.Lock()
		if sub.removals[run].order == ev.order {
			delete(sub.removals, run)
		}
		h.subMu.Unlock()
		stops := h.snapshots.take(sub, run, nil, 0, ev.order, ev.launch.id)
		live := sub.afterRemoval[ev.order]
		delete(sub.afterRemoval, ev.order)
		if !sameChatLaunch(previous.launch.id, ev.launch.id) {
			return append(stops, live...) // a newer card already reached this reader
		}
		// List may already have reported this removal. A new Stop also
		// proves a revival when all of that launch's cards were dropped.
		if sub.cursor.remove(ev) || len(stops) != 0 {
			stops = append(stops, view)
		}
		if len(live) != 0 {
			sub.cursor.revive(run)
			stops = append(stops, live...)
		}
		return stops
	}
	if removed, gone := sub.cursor.removed[run]; gone {
		if ev.order != 0 && (ev.order <= removed || !ev.card()) {
			return nil // a late card or a bare invalidation cannot revive a run
		}
		sub.cursor.revive(run)
	}
	// Do not wait on a run lock for a superseded card. observeSnapshot
	// checks again for a removal arriving during the read.
	if ev.order != 0 && h.pendingRemoval(sub, run, ev.launch.id) {
		return nil
	}
	e, err := h.loadContext(ctx, run)
	if e != nil {
		defer e.mu.Unlock()
		if !matchesAgentObservation(ev.WS, ev.launch.id, e.manifest) {
			return nil
		}
	}
	order := h.observeSnapshot(sub, run, e, ev.order == 0)
	if order == 0 {
		return nil
	}
	if err != nil {
		view.Error = err
		return append(h.snapshots.take(sub, run, nil, 0, order, ""), view)
	}
	same := previous.revision != "" && previous == (snapshotVersion{launchOf(e.manifest), e.snap.Revision})
	return h.snapshots.live(sub, e, 0, order, same)
}

func (ss *snapshotSubscribers) live(sub *agentSub, e *agentRun, after, order uint64, same bool) []AgentSnapshot {
	var launch string
	if after != 0 && !same {
		launch = e.manifest.LaunchID
	}
	stops := ss.take(sub, e.manifest.ID, e, after, order, launch)
	if len(stops) == 0 && same {
		return nil
	}
	// A Stop still present in the live snapshot is already represented there.
	stops = slices.DeleteFunc(stops, func(v AgentSnapshot) bool {
		return v.Error == nil && len(v.Snapshot.Agents) == 0
	})
	return append(stops, e.snapshotLocked())
}

// Snapshot reads leave PTY exit bookkeeping to the poller. Marking an exit
// here would take both the run and hook locks without the reader's context.
func (h *agentHub) snapshotRuns(ctx context.Context, sub *agentSub) (map[string]ptyd.Info, int, error) {
	list, _, unclaimed, err := h.listFor(ctx, sub)
	if err != nil {
		return nil, 0, err
	}
	terms := latestAgentTerminals(list)
	for run, info := range terms {
		if !info.Alive || agentOf(info) == nil {
			delete(terms, run)
		}
	}
	return terms, unclaimed, nil
}

// AgentSnapshots lists live, managed terminals only. Background workers remain
// members of their owning run. No caller needs an HTTP/WebSocket loopback.
func (s *Server) AgentSnapshots(ctx context.Context) ([]AgentSnapshot, error) {
	return s.agentSnapshots(ctx, nil)
}

func (s *Server) agentSnapshots(ctx context.Context, sub *agentSub) ([]AgentSnapshot, error) {
	terms, _, err := s.agents.snapshotRuns(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := []AgentSnapshot{}
	var live []AgentSnapshot
	for run, info := range terms {
		e, err := s.agents.loadContext(ctx, run)
		if err != nil {
			return nil, err
		}
		if !matchesAgentTerminal(info, e.manifest) {
			e.mu.Unlock()
			continue
		}
		if order := s.agents.observeSnapshot(sub, run, e, true); order != 0 {
			view := e.snapshotLocked()
			if sub != nil {
				// Automation ignores Initial. Capture any live Stop from this
				// very read before an unbounded wait on the initial send.
				view.Initial = true
				live = append(live, s.agents.snapshots.live(sub, e, 0, order, true)...)
			}
			out = append(out, view)
		}
		e.mu.Unlock()
	}
	return append(out, live...), nil
}

// SubscribeAgentSnapshots shares the existing agent hub and its polling loop.
// It stops even when no page is open, as soon as ctx is cancelled. Initial
// snapshots are labelled so enabling automation never reviews historical Stops.
func (s *Server) SubscribeAgentSnapshots(ctx context.Context) (<-chan AgentSnapshot, error) {
	started := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	stopWatch := context.AfterFunc(s.ctx, cancel) // Server.Close ends the subscription
	ss := &s.agents.snapshots
	// subscribe can start the poll immediately. Register the Stop queue
	// before that poll can finish its first native observation.
	ss.mu.Lock()
	sub, unsubscribe := s.agents.subscribeFor("", agentWatchSnapshots)
	if ss.subs == nil {
		ss.subs = make(map[*agentSub]*snapshotStops)
	}
	ss.subs[sub] = &snapshotStops{started: started}
	ss.mu.Unlock()
	cleanup := func() {
		ss.mu.Lock()
		delete(ss.subs, sub)
		ss.mu.Unlock()
		unsubscribe()
		stopWatch()
		cancel()
	}
	initial, err := s.agentSnapshots(ctx, sub)
	if err != nil {
		cleanup()
		return nil, err
	}
	out := make(chan AgentSnapshot)
	if !s.goBG(func() {
		defer close(out)
		defer cleanup()
		send := func(view AgentSnapshot) bool {
			select {
			case out <- view:
				return true
			case <-ctx.Done():
				return false
			}
		}
		known := map[string]snapshotVersion{}
		for _, view := range initial {
			if !send(view) {
				return
			}
			if view.Error == nil {
				known[view.Manifest.ID] = view.version()
			}
		}
		handle := func(ev agentEvent) bool {
			previous := known[ev.Run]
			if ev.order != 0 && ev.Revision == "" {
				previous.revision = "" // an invalidation forces a read, preserving the launch
			}
			for _, view := range s.agents.snapshotUpdates(ctx, sub, ev, previous) {
				if ctx.Err() != nil || !send(view) {
					return false
				}
				if view.Removed {
					delete(known, ev.Run)
				} else {
					known[ev.Run] = view.version()
				}
			}
			return true
		}
		drain := func(refresh bool) bool {
			for _, ev := range s.agents.takeSignals(sub, "", refresh) {
				if !ev.Removed {
					if prev, ok := known[ev.Run]; ok {
						known[ev.Run] = snapshotVersion{launch: prev.launch}
					}
					continue
				}
				if !handle(ev) {
					return false
				}
			}
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-sub.flush:
				if !drain(false) {
					return
				}
			case <-sub.Resync:
				// Read native snapshots directly: building a team view here
				// would wait on the run lock without the subscription context.
				if !drain(true) {
					return
				}
				// A run can start and disappear entirely within the dropped
				// events. Its Stop still has to precede its removal.
				for run := range ss.pendingRuns(sub) {
					if _, ok := known[run]; !ok {
						known[run] = snapshotVersion{}
					}
				}
				cut := s.agents.eventOrder.Add(1)
				terms, unclaimed, err := s.agents.snapshotRuns(ctx, sub)
				if err != nil {
					continue // the hub retries on the next poll tick
				}
				wait := time.Now().Add(firstLoadWait)
				for run, info := range terms {
					ev := agentEvent{Run: run, WS: info.WS, launch: agentLaunch{id: agentOf(info).Launch}}
					if s.agents.ensureLoadedByContext(ctx, run, wait) && !handle(ev) {
						return
					}
				}
				if unclaimed == 0 {
					for run, prev := range known {
						if _, ok := terms[run]; ok {
							continue
						}
						if !s.agents.pendingRemoval(sub, run, prev.launch.id) && !handle(agentEvent{Run: run, Removed: true, order: cut}) {
							return
						}
					}
				}
			case ev := <-sub.C:
				if ev.Run != "" && !handle(ev) {
					return
				}
			}
		}
	}) {
		cleanup()
		return nil, errors.New("server closed")
	}
	return out, nil
}

// ReviewSnapshot serves the review's Agent attribution (review.SetSnapshots)
// from the agent hub, which reads only what was appended since its last read.
// wait 0 waits for a run's first read; a positive wait reports false when the
// first read is not done by then.
func (s *Server) ReviewSnapshot(m model.Manifest, wait time.Duration) (model.Snapshot, bool) {
	if wait > 0 && !s.agents.ensureLoadedBy(m.ID, time.Now().Add(wait)) {
		return model.Snapshot{}, false
	}
	view, err := s.agentSnapshot(m.ID)
	if err != nil {
		return model.Snapshot{}, false
	}
	return view.Snapshot, true
}
