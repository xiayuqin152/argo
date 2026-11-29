package server

import (
	"errors"
	"fmt"

	"loom/internal/ptyd"
)

// A daemon's write error can follow partial input. Keep that outcome apart
// from a definite refusal so queue callers never replay the original text.
var errAgentInputUnknown = errors.New("Agent 输入投递结果未知")

// writeAgentInput binds one write to the launch observed by the caller. Never
// re-resolve it by terminal ID: that terminal may already be the user's shell.
func (s *Server) writeAgentInput(info ptyd.Info, data []byte, user bool) error {
	m := agentOf(info)
	if m == nil || m.Launch == "" {
		return errHeld{"无法确认原 Agent 的启动身份，自动投递暂停；可手动在终端输入"}
	}
	err := s.PTY.InputAgent(info.ID, m.Run, m.Launch, data, user)
	if ptyd.IdentityChanged(err) {
		return errHeld{"原 Agent 已退出或启动身份已变化，没有继续投递；请在当前终端查看"}
	}
	var remote *ptyd.RemoteError
	if errors.Is(err, ptyd.ErrNoAnswer) || errors.As(err, &remote) && remote.Code() != "terminal_not_found" && remote.Code() != "terminal_exited" {
		return fmt.Errorf("%w: %w", errAgentInputUnknown, err)
	}
	return err
}
