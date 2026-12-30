package server

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/ptyd"
)

var errAsyncPanel = terminalOnly{"问题面板已变化或有未发送的草稿，回答未发送，请核对后重试", http.StatusConflict}

// replyCodexAsync runs under the question and terminal locks. Only the last
// write submits an answer, so a failed focus attempt never claims the question.
func (s *Server) replyCodexAsync(ctx context.Context, info ptyd.Info, m model.Manifest, status model.Status, ask *model.Ask, text string, check, claim func() error) error {
	item, _, remaining := ask.AsyncItem()
	target, binding, err := inputBinding(m)
	if err != nil || remaining == 0 || !target.Valid() {
		return errStaleQuestion
	}
	if status == model.Done {
		// Codex drops its panel on task_complete. The refreshed card explicitly
		// offers a follow-up, bound to the same native thread, never PTY input.
		if s.Native == nil || check() != nil {
			return errStaleQuestion
		}
		if err := claim(); err != nil {
			return err
		}
		message := "> " + strings.ReplaceAll(item.Text, "\n", "\n> ") + "\n\n" + text
		handled, err := s.Native.DeliverNative(ctx, NativeMessage{
			Run: m.ID, Submit: true, Text: message, Target: &target,
			Home: providers.SessionDir(providers.RunSessionHomeFor(m, binding)),
		})
		if errors.Is(err, errWakeOrigin) {
			return markNotSent(errStaleQuestion)
		}
		if err != nil {
			return err
		}
		if !handled {
			return markNotSent(terminalOnly{"当前 Codex 不支持消息队列，请在会话输入框里回复", http.StatusConflict})
		}
		return nil
	}
	if status != model.Active {
		return errStaleQuestion
	}
	index := slices.Index(item.Options, text)
	if index >= 0 && slices.Contains(item.Options[index+1:], text) {
		return invalid("选项名称重复，无法确定选择")
	}
	screen := func() ([]string, error) {
		sc, err := askScreen(s.PTY, ctx, info.ID)
		return sc.Lines, err
	}
	panel := func(lines []string, draft string) bool {
		return providers.CodexAsyncPanel(lines, item, remaining, draft)
	}
	// Each distinct key exchange rechecks the live screen *after* the PTY
	// handshake and pins the keyboard owner, launch and last input timestamp.
	write := func(data []byte, expected func([]string) bool, submit bool) error {
		return s.writeAgentChecked(ptyd.WithKeyboard(ctx, info.Keyboard, info.InputAt), info, data, true, func() error {
			lines, err := screen()
			if err != nil || !expected(lines) {
				return errAsyncPanel
			}
			if check() != nil {
				return errStaleQuestion
			}
			if submit {
				return claim()
			}
			return nil
		})
	}
	advance := func(data []byte, expected func([]string) bool, draft string) error {
		if err := write(data, expected, false); err != nil {
			return err
		}
		after, err := s.PTY.GetContext(ctx, info.ID)
		if err != nil {
			return err
		}
		if !after.Alive || after.Keyboard != info.Keyboard || !inputLaunchMatches(after, m) {
			return errStaleQuestion
		}
		info = after
		check, err = s.managedInputCheck(ctx, info, m, &target, true)
		if err != nil {
			return errStaleQuestion
		}
		deadline := time.Now().Add(replyReviewWait)
		for {
			lines, err := screen()
			if err != nil {
				return err
			}
			if panel(lines, draft) {
				return nil
			}
			if !time.Now().Before(deadline) {
				return errAsyncPanel
			}
			if err := s.replySleep(ctx, replyPollInterval); err != nil {
				return err
			}
		}
	}
	empty := func(lines []string) bool { return panel(lines, "") }
	lines, err := screen()
	if err != nil {
		return err
	}
	if !empty(lines) {
		ready := func(lines []string) bool { return providers.CodexAsyncPrompt(lines, remaining) }
		if !ready(lines) {
			return errAsyncPanel
		}
		if err := advance([]byte("\x1b[1;2D"), ready, ""); err != nil {
			return err
		}
	}
	// Number keys submit an absolute choice. Pasting selects Other without
	// submitting. Only press Enter once the panel echoes the exact draft.
	if index >= 0 && index < 9 {
		return write([]byte{byte('1' + index)}, empty, true)
	}
	if err := advance(bracketedPaste(text), empty, text); err != nil {
		return err
	}
	return write([]byte{'\r'}, func(lines []string) bool { return panel(lines, text) }, true)
}
