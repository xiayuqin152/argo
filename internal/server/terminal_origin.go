package server

import (
	"context"
	"errors"
	"os"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// Shared with persisted debate participants; deferred delivery has one identity.
type terminalAgentIdentity = model.TerminalAgentIdentity

var errWakeOrigin = errors.New("原 Agent 的进程或 native session 身份已变化或无法确认，已弃送")

func inputLaunchMatches(info ptyd.Info, m model.Manifest) bool {
	a := agentOf(info)
	return info.Alive && !info.AwaitingViewer && info.WS == m.WorkspaceID && a != nil &&
		a.Run == m.ID && a.Engine == m.Profile.Engine && a.Launch != "" && a.Launch == m.LaunchID
}

// A run can switch conversations without changing its terminal or launch.
// Pin the record before reading the screen and check it again after hello.
// This runs under the hook lock for replies, so it cannot reenter the hub.
func (s *Server) managedInputCheck(ctx context.Context, info ptyd.Info, m model.Manifest, expected *terminalAgentIdentity, sameTurn bool) (func() error, error) {
	if !inputLaunchMatches(info, m) {
		return nil, errWakeOrigin
	}
	origin, binding, err := inputBinding(m)
	if err != nil || expected != nil && !expected.Matches(origin) {
		return nil, errWakeOrigin
	}
	mark := pastedMark{Engine: origin.Engine}
	if !mark.matchTranscript(m, binding, true) {
		return nil, errWakeOrigin
	}
	return func() error {
		fresh, err := s.PTY.GetContext(ctx, info.ID)
		if err != nil {
			return err
		}
		if !inputLaunchMatches(fresh, m) || sameTurn && !fresh.InputAt.Equal(info.InputAt) {
			return errWakeOrigin
		}
		now, err := store.ManifestReadOnly(m.ID)
		if err != nil {
			return err
		}
		if launchOf(now) != launchOf(m) || now.WorkspaceID != m.WorkspaceID || now.Autonomy != m.Autonomy {
			return errWakeOrigin
		}
		current, binding, err := inputBinding(now)
		if err != nil || current != origin || !mark.matchTranscript(now, binding, false) {
			return errWakeOrigin
		}
		if sameTurn {
			return mark.checkInterruptTurn()
		}
		return nil
	}, nil
}

// A missing binding is normal at launch. A damaged binding is not evidence
// that the CLI is still in its launch session.
func inputBinding(m model.Manifest) (terminalAgentIdentity, providers.Binding, error) {
	b, err := providers.ReadBinding(m.ID)
	if errors.Is(err, os.ErrNotExist) {
		b = providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
	} else if err != nil {
		return terminalAgentIdentity{}, b, err
	}
	if m.Profile.Engine == "codex" {
		if b.SessionID == "" && b.Transcript != "" {
			b = providers.CodexRootBinding(providers.CodexHome(m), "", b)
		}
		b = providers.ObserveCodexBinding(m, b)
	}
	return terminalAgentIdentity{Run: m.ID, Engine: m.Profile.Engine, Session: b.SessionID}, b, nil
}

// Pin the destination even for quick commands without a client-supplied
// target. The returned check runs under the submit lock, after hello.
func (s *Server) chatInputCheck(ctx context.Context, info ptyd.Info, expected *terminalAgentIdentity, source string, sameTurn bool) (model.Profile, func() error, error) {
	if !info.Alive {
		return model.Profile{}, nil, errWakeClosed
	}
	if a := agentOf(info); a != nil {
		if expected != nil && expected.Run != a.Run {
			return model.Profile{}, nil, errWakeOrigin
		}
		m, err := store.ManifestReadOnly(a.Run)
		if err != nil {
			return model.Profile{}, nil, err
		}
		check, err := s.managedInputCheck(ctx, info, m, expected, sameTurn)
		return m.Profile, check, err
	}
	engine, command, name, ms, ok := s.bindUnmanagedSessionContext(ctx, info, false)
	p := model.Profile{Engine: engine, Command: command, Name: name}
	if !ok && expected == nil {
		return p, nil, nil
	}
	origin := ms.Identity()
	if !ok || !origin.Valid() || expected != nil && !expected.Matches(origin) || providers.ProcessStart(ms.PID) != ms.ProcessStart {
		return p, nil, errWakeOrigin
	}
	dest := localInputDestination(manualSessionSource(ms), ms.Transcript)
	if dest.Native == "" || source != "" && source != dest.SessionSource {
		return p, nil, errWakeOrigin
	}
	var turn *pastedMark
	if sameTurn {
		turn = &pastedMark{Engine: ms.Engine, Path: ms.Transcript, Offset: statStamp(ms.Transcript).size}
	}
	return p, func() error {
		_, err := s.verifyManualInput(ctx, info, origin, dest, turn)
		return err
	}, nil
}

// A hard link can share the inode across homes. Replacing a transcript
// can preserve its source path. Bind both when the layout identifies a
// native home, and keep the file identity for other FD-backed records.
func localInputDestination(source, transcript string) deliveryDestination {
	return deliveryDestination{SessionSource: source, Native: nativeSource(transcript)}
}

// Rebind under the submit lock without the observation cache or its
// degraded-probe fallback. The same CLI can change files during a screen read.
func (s *Server) manualInputSession(ctx context.Context, info ptyd.Info, expected terminalAgentIdentity) (providers.ManualSession, error) {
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

func (s *Server) verifyManualInput(ctx context.Context, before ptyd.Info, origin terminalAgentIdentity, want deliveryDestination, turn *pastedMark) (providers.ManualSession, error) {
	info, err := s.PTY.GetContext(ctx, before.ID)
	if err != nil {
		return providers.ManualSession{}, err
	}
	if info.WS != before.WS || turn != nil && !info.InputAt.Equal(before.InputAt) {
		return providers.ManualSession{}, errWakeOrigin
	}
	ms, err := s.manualInputSession(ctx, info, origin)
	if err != nil {
		return providers.ManualSession{}, err
	}
	if !want.binds(ms) {
		return providers.ManualSession{}, errWakeOrigin
	}
	if turn != nil {
		if statStamp(ms.Transcript).size < turn.Offset {
			return providers.ManualSession{}, errWakeOrigin
		}
		return ms, turn.checkInterruptTurn()
	}
	return ms, nil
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
	return s.captureManagedTerminalOrigin(info, agentOf(info))
}

func (s *Server) captureManagedTerminalOrigin(info ptyd.Info, meta *agentMeta) (terminalAgentIdentity, error) {
	defer s.lockSubmit(info.ID)()
	m, err := s.agents.manifest(meta.Run)
	if err != nil {
		return terminalAgentIdentity{}, err
	}
	if !meta.matchesLaunch(info.WS, m) {
		return terminalAgentIdentity{}, invalid("发起终端不属于当前 Agent 的工作区或启动实例")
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
	u, _, err := s.captureTerminalUnmanaged(id, peer)
	if err != nil {
		return terminalAgentIdentity{}, err
	}
	return u.identity, nil
}

func (s *Server) captureTerminalUnmanaged(id string, peer int) (*terminalUnmanaged, deliveryDestination, error) {
	if id == "" {
		return nil, deliveryDestination{}, invalid("发起方不在 Argo 终端中，没识别出 CLI 的会话身份；请在 Argo 的 Agent 终端中重试")
	}
	defer s.lockSubmit(id)()
	info, err := s.PTY.Get(id)
	if err != nil {
		return nil, deliveryDestination{}, err
	}
	if agentOf(info) == nil && !s.isAdopting(id) {
		if u, native := s.readUnmanagedTerminal(context.Background(), info); u != nil && u.identity.Valid() {
			if peer == 0 || processAncestors(peer)[u.identity.PID] {
				return u, localRetryDestination(u, native), nil
			}
			return nil, deliveryDestination{}, invalid("调用进程不属于终端前台 CLI 的子进程链，无法绑定原会话；请从当前 Agent 会话重新发起")
		}
	}
	return nil, deliveryDestination{}, invalid("没识别出 CLI 的会话身份（缺少可核验的进程或 native session 证据）；请确认 CLI 正在 Argo 终端中运行且已建立原生会话后重试")
}
