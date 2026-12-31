package server

import (
	"context"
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
	if !ok && screenNeedsRepaint("claude", screen) {
		if fresh, repainted := s.repaintAndRescreenContext(ctx, id, screen); repainted {
			menu, ok = providers.ClaudeDialogMenu(fresh.Lines)
		}
	}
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

// A managed permission may have the same visible command tail and choices
// as the next one. Bind both selection and Esc to the displayed hook request.
type dialogTarget struct {
	Target      *terminalAgentIdentity `json:"target,omitempty"`
	Agent       string                 `json:"agent,omitempty"`
	QuestionID  string                 `json:"questionID,omitempty"`
	Fingerprint string                 `json:"fingerprint,omitempty"`
}

func (s *Server) writeDialogInput(ctx context.Context, info ptyd.Info, target dialogTarget, key []byte, verify func() error) error {
	write := func() error {
		return interruptInput(s, ptyd.WithKeyboard(ctx, info.Keyboard, info.InputAt), info, key, verify)
	}
	if target.QuestionID == "" {
		return write()
	}
	agent := agentOf(info)
	if agent == nil {
		return errStaleQuestion
	}
	return s.agents.withFreshHookLock(ctx, agent.Run, func(e *agentRun) error {
		ask := e.matchQuestion(target.Agent, target.QuestionID)
		if ask == nil || ask.Kind != "permission" || ask.Plan != "" {
			return errStaleQuestion
		}
		return write()
	})
}

// answerTerminalDialog is POST /api/terminals/{id}/dialog: under the terminal
// submit lock, re-verifies terminal liveness, optional target identity, live
// screen fingerprint, and keyboard state (both before and after daemon hello)
// before sending the chosen digit key.
func (s *Server) answerTerminalDialog(w http.ResponseWriter, r *http.Request) {
	var body struct {
		dialogTarget
		Index int    `json:"index"`
		Label string `json:"label"`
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
	profile, check, err := s.chatInputCheck(ctx, info, body.Target, "", false)
	if err != nil {
		writeError(w, http.StatusConflict, markNotSent(err))
		return
	}
	engine := profile.Engine
	if engine == "" {
		engine = s.resolveDialogEngine(info, body.Target)
	}
	if engine != "claude" {
		writeError(w, http.StatusConflict, markNotSent(errors.New("当前终端没有可确认的 Claude 对话框")))
		return
	}
	validateMenu := func(sc ptyd.Screen) (providers.ClaudeMenu, error) {
		m, ok := providers.ClaudeDialogMenu(sc.Lines)
		if !ok {
			return m, errHeld{"终端对话框已关闭或已变化"}
		}
		if m.Fingerprint != body.Fingerprint || body.Index >= len(m.Options) || m.Options[body.Index] != body.Label {
			return m, errHeld{"终端选项已变化，请核对最新提示后再选"}
		}
		if slices.Contains(m.Options[:body.Index], body.Label) || slices.Contains(m.Options[body.Index+1:], body.Label) {
			return m, errHeld{"相同标签的选项请在终端里选择"}
		}
		return m, nil
	}
	screen, err := s.screenContext(ctx, id)
	if err != nil {
		fail(w, markNotSent(err))
		return
	}
	menu, err := validateMenu(screen)
	if err != nil {
		writeError(w, http.StatusConflict, markNotSent(err))
		return
	}
	if ctx.Err() != nil {
		return
	}
	key := dialogAnswerKey(menu, body.Index)
	verify := func() error {
		current, serr := s.screenContext(ctx, id)
		if serr != nil {
			return serr
		}
		curMenu, merr := validateMenu(current)
		if merr != nil {
			return merr
		}
		if curMenu.Numbered != menu.Numbered ||
			(!menu.Numbered && (curMenu.Highlighted != menu.Highlighted || curMenu.NeedsDownArrow != menu.NeedsDownArrow)) ||
			(menu.Numbered && (curMenu.NeedsDownArrow != menu.NeedsDownArrow || curMenu.NotAnsweredYet != menu.NotAnsweredYet ||
				(body.Index == menu.Highlighted && (menu.NeedsDownArrow || menu.NotAnsweredYet) && curMenu.Highlighted != menu.Highlighted))) {
			return errHeld{"终端选项焦点或提示状态已变化，请核对最新提示后再选"}
		}
		if check != nil {
			return check()
		}
		return nil
	}
	err = s.writeDialogInput(ctx, info, body.dialogTarget, key, verify)
	if err != nil {
		if uncertainInput(err) {
			keepAttempt(w)
			writeError(w, http.StatusConflict, withCode(errors.New("终端写入结果未确认，请先在终端核对并手动处理，不要重复发送"), "guard"))
			return
		}
		if errors.Is(err, ctx.Err()) {
			return
		}
		var held errHeld
		var remote *ptyd.RemoteError
		if errors.As(err, &held) || errors.Is(err, errStaleQuestion) || errors.Is(err, errWakeOrigin) || errors.Is(err, errWakeClosed) ||
			errors.As(err, &remote) && remote.Code() == "terminal_exited" {
			writeError(w, http.StatusConflict, markNotSent(err))
			return
		}
		fail(w, markNotSent(err))
		return
	}
	s.WakeAgents()
	writeJSON(w, http.StatusOK, map[string]any{
		"sent":        true,
		"fingerprint": menu.Fingerprint,
	})
}

func dialogAnswerKey(menu providers.ClaudeMenu, index int) []byte {
	if !menu.Numbered {
		if index == menu.Highlighted && menu.NeedsDownArrow {
			return []byte("\x1b[B\x1b[A\r")
		}
		var b strings.Builder
		for i := menu.Highlighted; i < index; i++ {
			b.WriteString("\x1b[B")
		}
		for i := index; i < menu.Highlighted; i++ {
			b.WriteString("\x1b[A")
		}
		b.WriteByte('\r')
		return []byte(b.String())
	}
	if index == menu.Highlighted {
		if menu.NeedsDownArrow {
			return []byte("\x1b[B\x1b[A\r")
		}
		if menu.NotAnsweredYet {
			return []byte("\r")
		}
	}
	return []byte{byte('1' + index)}
}
