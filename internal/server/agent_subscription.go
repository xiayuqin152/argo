package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"loom/internal/agent/model"
)

// AgentSnapshot is an in-process observation of one hosted run. Consumers use
// each member's native Status/StatusAt, rather than a reset/debounced team state.
type AgentSnapshot struct {
	Manifest model.Manifest
	Snapshot model.Snapshot
	Initial  bool
	Removed  bool
	Error    error
}

func (s *Server) agentSnapshot(run string) (AgentSnapshot, error) {
	e, err := s.agents.load(run)
	if err != nil {
		return AgentSnapshot{}, err
	}
	defer e.mu.Unlock()
	view := AgentSnapshot{Manifest: e.manifest, Snapshot: e.snap}
	view.Manifest.Profile.Args = slices.Clone(e.manifest.Profile.Args)
	view.Snapshot.Agents = make([]model.Agent, len(e.snap.Agents))
	for i, a := range e.snap.Agents {
		view.Snapshot.Agents[i] = a.Clone()
	}
	view.Snapshot.Tasks = nil
	view.Snapshot.Warnings = slices.Clone(e.snap.Warnings)
	return view, nil
}

// AgentSnapshots lists live, managed terminals only. Background workers remain
// members of their owning run. No caller needs an HTTP/WebSocket loopback.
func (s *Server) AgentSnapshots(ctx context.Context) ([]AgentSnapshot, error) {
	terms, err := s.agentTerminals()
	if err != nil {
		return nil, err
	}
	out := []AgentSnapshot{}
	for run, info := range terms {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !info.Alive {
			continue
		}
		view, err := s.agentSnapshot(run)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return out, nil
}

// SubscribeAgentSnapshots shares the existing agent hub and its polling loop.
// It stops even when no page is open, as soon as ctx is cancelled. Initial
// snapshots are labelled so enabling automation never reviews historical Stops.
func (s *Server) SubscribeAgentSnapshots(ctx context.Context) (<-chan AgentSnapshot, error) {
	sub, unsubscribe := s.agents.subscribe()
	initial, err := s.AgentSnapshots(ctx)
	if err != nil {
		unsubscribe()
		return nil, err
	}
	out := make(chan AgentSnapshot)
	ctx, cancel := context.WithCancel(ctx)
	stopWatch := context.AfterFunc(s.ctx, cancel) // Server.Close ends the subscription
	if !s.goBG(func() {
		defer cancel()
		defer stopWatch()
		defer unsubscribe()
		defer close(out)
		send := func(view AgentSnapshot) bool {
			select {
			case out <- view:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for _, view := range initial {
			view.Initial = true
			if !send(view) {
				return
			}
		}
		known := map[string]string{}
		for _, view := range initial {
			known[view.Manifest.ID] = view.Manifest.WorkspaceID
		}
		handle := func(ev agentEvent) bool {
			if ev.Run == "" { // a terminal rename or a launch-list signal
				return true
			}
			if ev.Removed {
				delete(known, ev.Run)
				return send(AgentSnapshot{Manifest: model.Manifest{ID: ev.Run}, Removed: true})
			}
			known[ev.Run] = ev.WS
			view, err := s.agentSnapshot(ev.Run)
			if err != nil {
				return send(AgentSnapshot{Manifest: model.Manifest{ID: ev.Run}, Error: err})
			}
			return send(view)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-sub.Resync:
				// Events were dropped while this consumer was slow: send the
				// current snapshot of every run and Removed for vanished ones.
				for _, ev := range s.agents.resync(sub, "", known) {
					if !handle(ev) {
						return
					}
				}
			case ev := <-sub.C:
				if !handle(ev) {
					return
				}
			}
		}
	}) {
		cancel()
		unsubscribe()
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
