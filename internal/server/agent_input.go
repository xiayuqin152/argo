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

var errKeyboardChanged = errHeld{"终端输入已变化，没有按回车；请在终端核对输入框"}

// hcSingleChunkLimit matches internal/ptyd's hcInputChunkBytes: a single-chunk
// agent write cannot partially flush before ptyd rejects an identity change.
const hcSingleChunkLimit = 2048

// errAgentInputRefused marks a definite 0-byte pre-write refusal from
// writeAgentChecked (missing launch identity, single-chunk identity change,
// terminal exited/not found, unavailable daemon, or legacy ptyd unsupported
// op). It stays distinct from errNotSent so writePTYWith's post-paste Enter
// handler (queue_pty.go) does not route terminal/launch-loss errors into
// keepPasted().
type errAgentInputRefused struct{ err error }

func (e errAgentInputRefused) Error() string { return e.err.Error() }
func (e errAgentInputRefused) Unwrap() error { return e.err }

func isAgentInputRefused(err error) bool {
	if err == nil || uncertainInput(err) {
		return false
	}
	var maybe errMaybeSent
	if errors.As(err, &maybe) {
		return false
	}
	var pasted postPasteErr
	if errors.As(err, &pasted) {
		return false
	}
	var refused errAgentInputRefused
	return errors.As(err, &refused)
}

// definiteInputRefusal allowlists only ptyd exchange errors that guarantee
// zero bytes were written; any other post-exchange error fails closed to
// unconfirmed/maybe-sent.
func definiteInputRefusal(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ptyd.ErrAgentInputUnsupported) || errors.Is(err, ptyd.ErrUnavailable) || ptyd.NotFound(err) {
		return true
	}
	var remote *ptyd.RemoteError
	return errors.As(err, &remote) && remote.Code() == "terminal_exited"
}

func (s *Server) writeOriginInput(ctx context.Context, id string, data []byte, user bool) error {
	return s.writeOriginChecked(ctx, id, data, user, nil)
}

func (s *Server) writeOriginChecked(ctx context.Context, id string, data []byte, user bool, check func() error) error {
	started, err := s.PTY.InputOriginContext(ctx, id, data, user, check)
	return originInputResult(data, started, err)
}

func originInputResult(data []byte, started bool, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ptyd.ErrKeyboardChanged) {
		return markNotSent(errKeyboardChanged)
	}
	if !started || len(data) == 0 {
		return markNotSent(err)
	}
	if definiteInputRefusal(err) {
		return markNotSent(err)
	}
	return markMaybeSent(err)
}

// writeAgentInput binds one write to the launch observed by the caller. Never
// re-resolve it by terminal ID: that terminal may already be the user's shell.
func (s *Server) writeAgentInput(info ptyd.Info, data []byte, user bool) error {
	return s.writeAgentInputContext(context.Background(), info, data, user)
}

func (s *Server) writeAgentInputContext(ctx context.Context, info ptyd.Info, data []byte, user bool) error {
	return s.writeAgentChecked(ctx, info, data, user, nil)
}

func (s *Server) writeAgentChecked(ctx context.Context, info ptyd.Info, data []byte, user bool, check func() error) error {
	m := agentOf(info)
	if m == nil || m.Launch == "" {
		return errAgentInputRefused{errHeld{"无法确认原 Agent 的启动身份，自动投递暂停；可手动在终端输入"}}
	}
	started, err := s.PTY.InputAgentContext(ctx, info.ID, m.Run, m.Launch, data, user, check)
	if err == nil {
		return nil
	}
	if errors.Is(err, ptyd.ErrKeyboardChanged) {
		return markNotSent(errKeyboardChanged)
	}
	if !started {
		return markNotSent(err)
	}
	if len(data) == 0 {
		return errAgentInputRefused{err}
	}
	if ptyd.IdentityChanged(err) {
		held := errHeld{"原 Agent 已退出或启动身份已变化，没有继续投递；请在当前终端查看"}
		if len(data) <= hcSingleChunkLimit {
			return errAgentInputRefused{held}
		}
		return fmt.Errorf("%w: %w", errAgentInputUnknown, held)
	}
	if definiteInputRefusal(err) {
		return errAgentInputRefused{err}
	}
	return fmt.Errorf("%w: %w", errAgentInputUnknown, err)
}

// transcriptID stays stable across normal appends, unlike a full fileStamp.
// Keep the path separately because two homes can use the same session ID.
type transcriptID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

func (st fileStamp) transcriptID() transcriptID {
	return transcriptID{Dev: st.dev, Ino: st.ino}
}
