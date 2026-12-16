package server

import (
	"context"
	"errors"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
)

// Shared with persisted debate participants; deferred delivery has one identity.
type terminalAgentIdentity = model.TerminalAgentIdentity

var errWakeOrigin = errors.New("原 Agent 的进程或 native session 身份已变化或无法确认，已弃送")

// A hard link can share the inode across homes. Replacing a transcript
// can preserve its source path. Bind both when the layout identifies a
// native home, and keep the file identity for other FD-backed records.
func localInputDestination(source, transcript string) deliveryDestination {
	return deliveryDestination{SessionSource: source, Native: nativeSource(transcript)}
}

// Rebind under the submit lock without the observation cache or its
// degraded-probe fallback. The same CLI can change files during a screen read.
func (s *Server) manualInputSession(ctx context.Context, id string, expected terminalAgentIdentity) (providers.ManualSession, error) {
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		return providers.ManualSession{}, err
	}
	if !info.Alive {
		return providers.ManualSession{}, errWakeClosed
	}
	if agentOf(info) != nil {
		return providers.ManualSession{}, errWakeOrigin
	}
	_, _, _, ms, ok := s.bindUnmanagedSessionContext(ctx, info, false)
	if !ok || !expected.Matches(ms.Identity()) || providers.ProcessStart(ms.PID) != ms.ProcessStart {
		return providers.ManualSession{}, errWakeOrigin
	}
	return ms, nil
}

func (s *Server) verifyManualInput(ctx context.Context, id string, origin terminalAgentIdentity, want deliveryDestination) (providers.ManualSession, error) {
	ms, err := s.manualInputSession(ctx, id, origin)
	if err == nil && !want.binds(ms) {
		return providers.ManualSession{}, errWakeOrigin
	}
	return ms, err
}

// managedOrigin reads the authoritative binding, including /clear and /resume.
// The card/queue target can lag behind a hook and is not identity evidence.
func managedOrigin(m model.Manifest) terminalAgentIdentity {
	origin, _ := managedBinding(m)
	return origin
}

func managedBinding(m model.Manifest) (terminalAgentIdentity, providers.Binding) {
	var b providers.Binding
	if m.Profile.Engine == "codex" {
		b = providers.LiveCodexBinding(m)
	} else {
		b = providers.BindExplicit(m)
	}
	return terminalAgentIdentity{Run: m.ID, Engine: m.Profile.Engine, Session: b.SessionID}, b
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
	u, err := s.captureTerminalUnmanaged(id, peer)
	if err != nil {
		return terminalAgentIdentity{}, err
	}
	return u.identity, nil
}

func (s *Server) captureTerminalUnmanaged(id string, peer int) (*terminalUnmanaged, error) {
	if id == "" {
		return nil, invalid("发起方不在 Argo 终端中，没识别出 CLI 的会话身份；请在 Argo 的 Agent 终端中重试")
	}
	defer s.lockSubmit(id)()
	info, err := s.PTY.Get(id)
	if err != nil {
		return nil, err
	}
	if agentOf(info) == nil && !s.isAdopting(id) {
		if u := s.unmanagedOf(info); u != nil && u.identity.Valid() {
			if peer == 0 || processAncestors(peer)[u.identity.PID] {
				return u, nil
			}
			return nil, invalid("调用进程不属于终端前台 CLI 的子进程链，无法绑定原会话；请从当前 Agent 会话重新发起")
		}
	}
	return nil, invalid("没识别出 CLI 的会话身份（缺少可核验的进程或 native session 证据）；请确认 CLI 正在 Argo 终端中运行且已建立原生会话后重试")
}
