package server

import (
	"errors"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// Shared with persisted debate participants; deferred delivery has one identity.
type terminalAgentIdentity = model.TerminalAgentIdentity

var errWakeOrigin = errors.New("原 Agent 的进程或 native session 身份已变化或无法确认，已弃送")

// managedOrigin reads the authoritative binding, including /clear and /resume.
// The card/queue target can lag behind a hook and is not identity evidence.
func managedOrigin(m model.Manifest) terminalAgentIdentity {
	session := providers.BindExplicit(m).SessionID
	if m.Profile.Engine == "codex" {
		session = providers.LiveCodexThread(m)
	}
	return terminalAgentIdentity{Run: m.ID, Engine: m.Profile.Engine, Session: session}
}

func (s *Server) captureManagedOrigin(run string) (terminalAgentIdentity, error) {
	info, err := s.agentTerminal(run)
	if err != nil {
		return terminalAgentIdentity{}, err
	}
	defer s.lockSubmit(info.ID)()
	m, err := s.agents.manifest(run)
	if err != nil {
		return terminalAgentIdentity{}, err
	}
	origin := managedOrigin(m)
	if !origin.Valid() {
		return origin, invalid("没识别出 CLI 的 native session 身份；请先在这个 Agent 会话中发一条消息后重试")
	}
	return origin, nil
}

// captureTerminalOrigin runs at creation, never when an approval is decided.
// The peer (when present) must descend from the proven CLI, not just share its
// shell or scope: an old background caller cannot claim a replacement CLI.
func (s *Server) captureTerminalOrigin(id string, peer int) (terminalAgentIdentity, error) {
	if id == "" {
		return terminalAgentIdentity{}, invalid("发起方不在 Argo 终端中，没识别出 CLI 的会话身份；请在 Argo 的 Agent 终端中重试")
	}
	defer s.lockSubmit(id)()
	info, err := s.PTY.Get(id)
	if err != nil {
		return terminalAgentIdentity{}, err
	}
	if agentOf(info) == nil && !s.isAdopting(id) {
		if u := s.unmanagedOf(info); u != nil && u.identity.Valid() {
			if peer == 0 || processAncestors(peer)[u.identity.PID] {
				return u.identity, nil
			}
			return terminalAgentIdentity{}, invalid("调用进程不属于终端前台 CLI 的子进程链，无法绑定原会话；请从当前 Agent 会话重新发起")
		}
	}
	return terminalAgentIdentity{}, invalid("没识别出 CLI 的会话身份（缺少可核验的进程或 native session 证据）；请确认 CLI 正在 Argo 终端中运行且已建立原生会话后重试")
}
