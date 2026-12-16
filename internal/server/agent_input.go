package server

import (
	"context"
	"errors"
	"fmt"

	"loom/internal/ptyd"
)

// A daemon's write error can follow partial input. Keep that outcome apart
// from a definite refusal so queue callers never replay the original text.
var errAgentInputUnknown = errors.New("Agent 输入投递结果未知")

// Only classify an actual input exchange. Hello can fail with the same
// errors before any input was attempted.
func inputUnconfirmed(err error) bool {
	var remote *ptyd.RemoteError
	return errors.Is(err, ptyd.ErrNoAnswer) || errors.As(err, &remote) &&
		remote.Code() != "terminal_not_found" && remote.Code() != "terminal_exited"
}

func (s *Server) writeOriginInput(ctx context.Context, id string, data []byte, user bool) error {
	started, err := s.PTY.InputOriginContext(ctx, id, data, user)
	if !started {
		return markNotSent(err)
	}
	if len(data) > 0 && inputUnconfirmed(err) {
		return markMaybeSent(err)
	}
	return err
}

// writeAgentInput binds one write to the launch observed by the caller. Never
// re-resolve it by terminal ID: that terminal may already be the user's shell.
func (s *Server) writeAgentInput(info ptyd.Info, data []byte, user bool) error {
	return s.writeAgentInputContext(context.Background(), info, data, user)
}

func (s *Server) writeAgentInputContext(ctx context.Context, info ptyd.Info, data []byte, user bool) error {
	m := agentOf(info)
	if m == nil || m.Launch == "" {
		return errHeld{"无法确认原 Agent 的启动身份，自动投递暂停；可手动在终端输入"}
	}
	started, err := s.PTY.InputAgentContext(ctx, info.ID, m.Run, m.Launch, data, user)
	if !started {
		return markNotSent(err)
	}
	if ptyd.IdentityChanged(err) {
		return errHeld{"原 Agent 已退出或启动身份已变化，没有继续投递；请在当前终端查看"}
	}
	if inputUnconfirmed(err) {
		return fmt.Errorf("%w: %w", errAgentInputUnknown, err)
	}
	return err
}
