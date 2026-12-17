package server

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

func (s *Server) resolveDialogEngine(info ptyd.Info, target *terminalAgentIdentity) string {
	if target != nil && target.Engine != "" {
		return target.Engine
	}
	if m := agentOf(info); m != nil && m.Engine != "" {
		return m.Engine
	}
	if info.PID > 0 {
		engine, _ := providers.UnmanagedProcessEngine(providers.ForegroundProcesses(info.PID))
		return engine
	}
	return ""
}

// terminalDialog is GET /api/terminals/{id}/dialog: returns the active
// screen-verified Claude numbered confirmation/choice menu when open.
func (s *Server) terminalDialog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	ctx := r.Context()
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		fail(w, err)
		return
	}
	if !info.Alive {
		writeJSON(w, http.StatusOK, map[string]any{"open": false})
		return
	}
	engine := s.resolveDialogEngine(info, nil)
	if engine != "claude" {
		writeJSON(w, http.StatusOK, map[string]any{"open": false})
		return
	}
	screen, err := s.screenContext(ctx, id)
	if err != nil {
		fail(w, err)
		return
	}
	menu, ok := providers.ClaudeDialogMenu(screen.Lines)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"open": false})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"open":   true,
		"engine": "claude",
		"menu":   menu,
	})
}

// answerTerminalDialog is POST /api/terminals/{id}/dialog: under the terminal
// submit lock, re-verifies terminal liveness, optional target identity, live
// screen fingerprint, and keyboard state before sending the chosen digit key.
func (s *Server) answerTerminalDialog(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Target      *terminalAgentIdentity `json:"target,omitempty"`
		Fingerprint string                 `json:"fingerprint"`
		Index       int                    `json:"index"`
		Label       string                 `json:"label"`
	}
	if err := decode(r, 8192, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	if body.Target != nil && !body.Target.Valid() {
		fail(w, markNotSent(invalid("无效的会话身份")))
		return
	}
	if strings.TrimSpace(body.Fingerprint) == "" || body.Index < 0 || body.Index >= 9 || strings.TrimSpace(body.Label) == "" {
		fail(w, markNotSent(invalid("需要有效的对话框指纹、选项序号与标签")))
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	unlock, err := s.lockSubmitContext(ctx, id)
	if err != nil {
		return
	}
	defer unlock()
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		fail(w, markNotSent(err))
		return
	}
	if body.Target != nil {
		if err := s.verifyChatTargetContext(ctx, id, *body.Target); err != nil {
			writeError(w, http.StatusConflict, markNotSent(err))
			return
		}
	}
	if !info.Alive {
		writeError(w, http.StatusConflict, markNotSent(errors.New("终端已退出")))
		return
	}
	engine := s.resolveDialogEngine(info, body.Target)
	if engine != "claude" {
		writeError(w, http.StatusConflict, markNotSent(errors.New("当前终端没有可确认的 Claude 对话框")))
		return
	}
	screen, err := s.screenContext(ctx, id)
	if err != nil {
		fail(w, markNotSent(err))
		return
	}
	menu, ok := providers.ClaudeDialogMenu(screen.Lines)
	if !ok {
		writeError(w, http.StatusConflict, markNotSent(errors.New("终端对话框已关闭或已变化")))
		return
	}
	if menu.Fingerprint != body.Fingerprint || body.Index >= len(menu.Options) || menu.Options[body.Index] != body.Label {
		writeError(w, http.StatusConflict, markNotSent(errors.New("终端选项已变化，请核对最新提示后再选")))
		return
	}
	if slices.Contains(menu.Options[:body.Index], body.Label) || slices.Contains(menu.Options[body.Index+1:], body.Label) {
		writeError(w, http.StatusConflict, markNotSent(errors.New("相同标签的选项请在终端里选择")))
		return
	}
	if body.Target != nil {
		if err := s.verifyChatTargetContext(ctx, id, *body.Target); err != nil {
			writeError(w, http.StatusConflict, markNotSent(err))
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	guardedCtx := ptyd.WithKeyboard(ctx, info.Keyboard, info.InputAt)
	key := []byte{byte('1' + body.Index)}
	if err := interruptInput(s, guardedCtx, info, key); err != nil {
		var held errHeld
		if errors.As(err, &held) {
			writeError(w, http.StatusConflict, markNotSent(err))
			return
		}
		fail(w, err)
		return
	}
	s.WakeAgents()
	writeJSON(w, http.StatusOK, map[string]any{
		"sent":        true,
		"fingerprint": menu.Fingerprint,
	})
}
