package server

// 「现在压缩」 for a Claude Code / Codex the user started by hand in an Argo
// terminal (no run, no queue): the card offers it while the CLI is between
// turns and its context is high, so the compaction happens when the user is
// not waiting instead of in the middle of the next turn. Argo neither turns
// the CLI's own automatic compaction off nor learns its threshold: the
// transcript does not carry it, so "high" is the product's existing context
// warning (usageView.Level), the same one the managed card uses. When the
// window is unknown that warning uses the fixed 20万/50万 input thresholds;
// the refusal names that estimate rather than an unknown percentage.
//
// The command name is the CLI's own: Claude Code 2.1.289 registers the slash
// command "compact" ("Free up context by summarizing the conversation so
// far"); Codex's TUI has SlashCommand::Compact ("summarize conversation to
// prevent hitting the context limit", codex-rs/tui/src/slash_command.rs),
// which is not available while a task runs. Both are typed as a bracketed
// paste plus Enter, like every message Argo writes into an Agent CLI.
//
// The write is the terminal-wakes write (writeTerminalInput, automatic +
// compact): under the terminal's submit lock it re-reads the native evidence
// and the screen, and refuses unless the CLI is idle, has no question open,
// has an empty input box and no dialog, is still the CLI and conversation the
// request found, and its context is still high. Nothing is persisted; the
// terminal and its host are the one the request reached.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

const (
	compactText      = "/compact"
	compactDraftHeld = "输入框里有内容或正显示对话框，没有发送压缩命令；清空后再点"
	compactMovedWhy  = "这个终端里的 CLI 或会话已经变了"
	compactMoved     = compactMovedWhy + "，没有发送压缩命令"
)

// compactEngines are the CLIs whose manual compaction command is verified.
var compactEngines = map[string]bool{"claude": true, "codex": true}

// compactPending is one terminal's memory-only submission receipt. It lives in
// submitLock, so terminal close reaps it and pending checks origin identity so
// a reused external terminal id never inherits a receipt from an earlier
// incarnation. Server.submitMu protects every field.
type compactPending struct {
	origin  terminalAgentIdentity
	at      time.Time
	context int
	pasted  bool
	entered bool
}

// pending reports whether independent requests must still wait for the native
// observation to confirm this submission. State or context confirmation and a
// changed identity release it; queueSettle bounds an unsuccessful submission.
func (p *compactPending) pending(u *terminalUnmanaged, now time.Time) bool {
	if !p.origin.Matches(u.identity) || now.Sub(p.at) >= queueSettle || u.StateAt.After(p.at) {
		return false
	}
	return u.Usage == nil || u.Usage.Context == 0 || u.Usage.Context == p.context
}

func (p *compactPending) why() string {
	switch {
	case p.entered:
		return "压缩命令已经提交，正在等 CLI 更新状态，请不要重复发送"
	case p.pasted:
		return "压缩命令已填进输入框，回车没有按；请先检查终端，不要重复发送"
	default:
		return "上一次压缩写入的结果还没有确认，请先检查终端，不要重复发送"
	}
}

// observeCompact clears a pending receipt through the same unmanaged read used
// by terminal views. This also sees a drop and a later rise between API calls.
func (s *Server) observeCompact(id string, u *terminalUnmanaged, now time.Time) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if l := s.submitLocks[id]; l != nil && l.compact != nil && !l.compact.pending(u, now) {
		l.compact = nil
	}
}

// beginCompact atomically rejects an independent duplicate or installs the
// receipt for the paste about to be attempted. The caller holds lockSubmit.
func (s *Server) beginCompact(id string, u *terminalUnmanaged, now time.Time) (*compactPending, string) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	l := s.submitLocks[id]
	if l == nil {
		return nil, "终端已退出，没有发送压缩命令"
	}
	if l.compact != nil && l.compact.pending(u, now) {
		return nil, l.compact.why()
	}
	p := &compactPending{origin: u.identity, at: now, context: u.Usage.Context}
	l.compact = p
	return p, ""
}

// noteCompactWrite preserves the retry boundary. A guard refusal before the
// paste wrote nothing and may be retried; once the paste was attempted, an
// uncertain error or a missing Enter stays pending instead of auto-retrying.
func (s *Server) noteCompactWrite(id string, p *compactPending, stage error, err error) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	l := s.submitLocks[id]
	if l == nil || l.compact != p {
		return
	}
	if err != nil {
		var refused refusal
		// A canceled guard or failed handshake precedes the first input.
		// An uncertain write or an already pasted command keeps its receipt.
		if stage == errAgentWaiting && !uncertainInput(err) && (errors.As(err, &refused) || isNotSent(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			l.compact = nil
		}
		return
	}
	if stage == errAgentWaitingEnter {
		p.entered = true
	} else {
		p.pasted = true
	}
}

// compactHold is why 「现在压缩」 must not type now ("" to write). It runs on
// freshly read evidence, both when the request arrives and under the submit
// lock right before the paste.
func compactHold(u *terminalUnmanaged) string {
	switch {
	case !compactEngines[u.Engine]:
		return "这个 CLI 的压缩命令还没有核实过，没有发送"
	case u.State == string(state.Working):
		return "Agent 正在运行，等这一轮结束后再压缩"
	case u.State == string(state.Waiting) || u.Ask != nil:
		return "Agent 正在等你回答，回答后再压缩"
	case u.State == string(state.Error):
		return "上一轮因错误中断，处理后再压缩"
	case u.State != string(state.Done):
		return "还没有读到这个 CLI 的运行状态，稍后再试"
	case u.Usage == nil || u.Usage.Context == 0:
		return "还没有读到这个会话的上下文占用，没有发送压缩命令"
	case u.Usage.Level == 0:
		if u.Usage.Window <= 0 {
			return "上下文占用还没到提醒线（窗口未知，按上下文大小估算：20万起提示、50万起警示），暂时不需要压缩"
		}
		return "上下文占用还没到提醒线，暂时不需要压缩"
	}
	return ""
}

// compactTerminal is POST /api/terminals/{id}/compact (write-own-ws).
func (s *Server) compactTerminal(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	info, err := s.PTY.GetContext(ctx, id)
	if err != nil {
		if errors.Is(err, ctx.Err()) {
			return
		}
		fail(w, markNotSent(err))
		return
	}
	if agentOf(info) != nil {
		writeError(w, http.StatusConflict, markNotSent(errors.New("这个会话由 Argo 托管，请刷新后使用托管会话的「现在压缩」")))
		return
	}
	u, _ := terminalInputUnmanaged(s, ctx, info)
	if ctx.Err() != nil {
		return
	}
	switch {
	case u == nil:
		writeError(w, http.StatusConflict, markNotSent(errors.New("这个终端里没有识别到正在运行的 Claude Code 或 Codex")))
		return
	case !u.identity.Valid():
		writeError(w, http.StatusConflict, markNotSent(errors.New("还没有确认这个 CLI 的原生会话，读不到上下文占用，没有发送压缩命令")))
		return
	}
	text := pasteStart + compactText + pasteEnd
	err = s.writeTerminalInputContext(ctx, id, terminalInput{Data: &text, Submit: true, Guard: true, automatic: true, compact: true, origin: u.identity})
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return
	}
	var postPaste postPasteErr
	pasted := errors.As(err, &postPaste)
	if uncertainInput(err) {
		keepAttempt(w)
		writeError(w, http.StatusConflict, withCode(errors.New("终端写入结果未确认，请先在终端核对并手动处理，不要重复发送"), "guard"))
		return
	}
	if pasted {
		keepAttempt(w)
		if errors.Is(err, ctx.Err()) {
			err = guardRefusal(errAgentWaitingEnter, "请求已取消，请勿重复粘贴")
		}
	} else if errors.Is(err, ctx.Err()) {
		return
	}
	var refused refusal
	var held errHeld
	var remote *ptyd.RemoteError
	switch {
	case errors.As(err, &refused):
		// The shared guard speaks of 「常用命令」; this write is not one.
		code := refused.code
		if code == "" {
			code = "guard"
		}
		if refused.dialog {
			code = "dialog"
			if refused.stage == errAgentWaitingEnter {
				code = "dialog_enter"
			}
		}
		resp := map[string]any{
			"error": strings.Replace(refused.Error(), "常用命令没有发送", "没有发送压缩命令", 1),
			"code":  code,
		}
		if !pasted && refused.stage == errAgentWaiting {
			resp["notSent"] = true
		}
		writeJSON(w, http.StatusConflict, resp)
	case errors.As(err, &held), errors.As(err, &remote) && remote.Code() == "terminal_exited":
		if !pasted {
			err = markNotSent(err)
		}
		writeError(w, http.StatusConflict, err)
	case errors.Is(err, errWakeOrigin), errors.Is(err, errWakeClosed):
		if pasted {
			writeError(w, http.StatusConflict, withCode(guardRefusal(errAgentWaitingEnter, compactMovedWhy), "guard"))
		} else {
			writeError(w, http.StatusConflict, markNotSent(errors.New(compactMoved)))
		}
	default:
		if pasted {
			writeError(w, http.StatusConflict, err)
		} else {
			fail(w, markNotSent(err))
		}
	}
}
