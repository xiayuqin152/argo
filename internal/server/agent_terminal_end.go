package server

import (
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// agentTerminalEnded reports run-wide cleanup only for its current terminal.
// A retained shell belongs to one launch, even after the same run restarts.
// The manifest lock keeps a relaunch from advancing while cleanup runs; the
// fresh PTY listing also rejects old observations and pre-launch-id terminals.
func (s *Server) agentTerminalEnded(info ptyd.Info, userClosed bool) {
	m := agentOf(info)
	if m == nil {
		m = endedAgentOf(info)
	}
	if m == nil {
		return
	}
	defer s.agents.lockRun(m.Run)()
	if _, restarting := s.restarting.Load(m.Run); restarting {
		return
	}
	if m.Launch != "" {
		current, err := store.Manifest(m.Run)
		if err != nil || current.LaunchID != m.Launch {
			return
		}
	} else if endedAgentOf(info) != nil {
		// Terminals created before launch metadata was recorded still have
		// their exited runtime. Do not end a replacement launch in the gap
		// between its manifest update and the creation of its new terminal.
		current, err := store.Manifest(m.Run)
		var rt model.Runtime
		if err != nil || store.Read(m.Run, "runtime.json", &rt) != nil || rt.LaunchID != current.LaunchID || rt.Exited == nil {
			return
		}
	}
	list, err := s.PTY.List()
	if err != nil {
		return
	}
	for _, current := range list {
		meta := agentOf(current)
		if meta == nil {
			meta = endedAgentOf(current)
		}
		if current.ID == info.ID && (meta == nil || meta.Run != m.Run || meta.Launch != m.Launch) {
			return
		}
		if meta != nil && meta.Run == m.Run && current.ID != info.ID && current.Created.After(info.Created) {
			return
		}
	}
	if userClosed && agentOf(info) != nil && info.Alive {
		s.ends.userClosed(m.Run, time.Now())
	}
	if s.OnAgentTerminalClosed != nil {
		s.OnAgentTerminalClosed(info.WS, m.Run)
	}
}
