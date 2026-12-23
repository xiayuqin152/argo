package server

import (
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

func listedAgent(info ptyd.Info) *agentMeta {
	if m := agentOf(info); m != nil {
		return m
	}
	return endedAgentOf(info)
}

// A read can have legacy metadata or just a process probe. Never combine
// a terminal from a known different launch with this manifest.
func matchesAgentObservation(ws, launch string, m model.Manifest) bool {
	return (ws == "" || m.WorkspaceID == "" || ws == m.WorkspaceID) && sameChatLaunch(launch, m.LaunchID)
}

func matchesAgentTerminal(info ptyd.Info, m model.Manifest) bool {
	if len(info.Agent) == 0 && len(info.EndedAgent) == 0 {
		return matchesAgentObservation(info.WS, "", m)
	}
	a := listedAgent(info)
	return a != nil && a.Run == m.ID && matchesAgentObservation(info.WS, a.Launch, m)
}

// Mutations require the actual terminal's workspace and launch.
func (a *agentMeta) matchesLaunch(ws string, m model.Manifest) bool {
	return a != nil && a.Run == m.ID && a.Launch == m.LaunchID && ws == m.WorkspaceID
}

// Restore advances the manifest before replacing the old terminal. Without
// a launch tag, a retained shell needs the current wrapper's exit record.
func (a *agentMeta) matchesExit(info ptyd.Info, m model.Manifest) bool {
	if a == nil || a.Run != m.ID || !matchesAgentObservation(info.WS, a.Launch, m) {
		return false
	}
	if a.Launch != "" {
		return a.Launch == m.LaunchID
	}
	if m.LaunchID == "" {
		return true
	}
	rt, err := store.ReadLaunchRuntime(m)
	return err == nil && rt.Exited != nil
}

// agentTerminalEnded reports run-wide cleanup only for its current terminal.
// A retained shell belongs to one launch, even after the same run restarts.
// The manifest lock keeps a relaunch from advancing while cleanup runs; the
// fresh PTY listing also rejects old observations and pre-launch-id terminals.
func (s *Server) agentTerminalEnded(info ptyd.Info, userClosed bool) {
	m := listedAgent(info)
	if m == nil {
		if userClosed && s.approvals != nil && info.ID != "" {
			s.approvals.expireForTerminal("", info.ID, "原终端已关闭，审批已过期")
		}
		return
	}
	defer s.agents.lockRun(m.Run)()
	if _, restarting := s.restarting.Load(m.Run); restarting {
		return
	}
	if m.Launch != "" || len(info.EndedAgent) != 0 {
		current, err := store.Manifest(m.Run)
		if err != nil || !m.matchesExit(info, current) {
			if userClosed && s.approvals != nil && info.ID != "" {
				s.approvals.expireForTerminal("", info.ID, "原终端已关闭，审批已过期")
			}
			return
		}
	}
	list, err := s.PTY.List()
	if err != nil {
		return
	}
	for _, current := range list {
		meta := listedAgent(current)
		if current.ID == info.ID && (meta == nil || meta.Run != m.Run || meta.Launch != m.Launch) {
			return
		}
		if meta != nil && meta.Run == m.Run && current.ID != info.ID && current.Created.After(info.Created) {
			if userClosed && s.approvals != nil && info.ID != "" {
				s.approvals.expireForTerminal("", info.ID, "原终端已关闭，审批已过期")
			}
			return
		}
	}
	if userClosed && agentOf(info) != nil && info.Alive {
		s.ends.userClosed(m.Run, time.Now())
	}
	if s.approvals != nil {
		reason := "原 Agent 会话已结束，审批已过期"
		if userClosed {
			reason = "原终端已关闭，审批已过期"
		}
		s.approvals.expireForTerminal(m.Run, info.ID, reason)
	}
	if s.StopAgentIDE != nil {
		s.StopAgentIDE(m.Run)
	}
	if s.OnAgentTerminalClosed != nil {
		s.OnAgentTerminalClosed(info.WS, m.Run)
	}
}
