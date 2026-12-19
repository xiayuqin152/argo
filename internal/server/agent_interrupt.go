package server

// 「打断」 (FT13-01): POST /api/agents/{run}/interrupt stops the Agent's
// running turn the way the user would in its terminal — its CLI's interrupt
// key (interruptKey: Esc for Claude Code and Codex; the Claude Code wrappers
// are engine claude and run the same binary, measured with a wrapper CLI in
// the interrupt_agent report). The CLI keeps running.
//
//	POST /api/agents/{run}/interrupt → interruptResult
//
// The key is written only while the run is working and its prompt is not
// already empty (Esc on an idle Claude prompt opens its rewind menu, on Codex
// it starts message editing). On a permission dialog that is still on
// screen, Esc declines; it never approves (D69). Messages queued at that
// moment are held (queueDoc.HeldAt) until the user sends again — from Argo or
// a prompt in the terminal itself — so neither they nor automatic ones
// joining them (SCM/CI failure reports) restart the stopped Agent; after a
// /clear they are parked rather than sent into the new conversation.

import (
	"context"
	"errors"
	"log"
	"net/http"
	"time"

	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

// interruptResult says what 「打断」 did. Sent is whether the key was written;
// Stopped whether the turn ended (or the prompt came back) within
// interruptWait. Reason explains Sent=false (not_working, idle) or
// Stopped=false (timeout). TurnStartedAt is when the interrupted turn began:
// the page looks for that turn's automatic checkpoint with it.
type interruptResult struct {
	Run           string      `json:"run"`
	WS            string      `json:"ws"`
	Sent          bool        `json:"sent"`
	Stopped       bool        `json:"stopped"`
	Reason        string      `json:"reason,omitempty"`
	State         state.State `json:"state"`
	Interrupted   bool        `json:"interrupted"`
	TurnStartedAt time.Time   `json:"turnStartedAt,omitzero"`
	Held          int         `json:"held"` // queued messages now held
}

// interruptInput is the PTY write, replaceable in tests to inject a failure.
var interruptInput = func(s *Server, ctx context.Context, info ptyd.Info, data []byte, check func() error) error {
	if agentOf(info) != nil {
		return s.writeAgentChecked(ctx, info, data, true, check)
	}
	return s.writeOriginChecked(ctx, info.ID, data, true, check)
}

func (s *Server) agentInterrupt(w http.ResponseWriter, r *http.Request) {
	res, err := s.interruptAgent(r.Context(), r.PathValue("run"))
	if err != nil {
		if uncertainInput(err) {
			keepAttempt(w)
			queueFail(w, err)
			return
		}
		if errors.Is(err, r.Context().Err()) {
			return
		}
		queueFail(w, markNotSent(err))
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// interruptAgent decides and writes under the run's queue lock and the
// terminal's submit lock (q.mu -> lockSubmit, matching writePTY/steer), so
// neither queued writes nor direct submit-lock writers (quick commands,
// question replies, dialog cancels, model confirmations) can race between the
// screen check and the Esc key, and two clicks write one key.
func (s *Server) interruptAgent(ctx context.Context, run string) (interruptResult, error) {
	h := s.queue
	q, err := h.getContext(ctx, run)
	if err != nil {
		return interruptResult{}, err
	}
	defer h.releaseContext(ctx, run, q)
	terms, err := s.queueTerminals(ctx)
	if err != nil {
		return interruptResult{}, err
	}
	t, err := h.targetOfContext(ctx, run, terms)
	if err != nil {
		return interruptResult{}, err
	}
	if t.hold != "" {
		return interruptResult{}, errHeld{t.hold + "，没有发送打断键"}
	}
	key := interruptKey(t.engine)
	if key == "" {
		return interruptResult{}, errHeld{"这个 CLI 的打断键还没有核对过，请在它的终端里打断"}
	}
	res := interruptResult{Run: run, WS: t.info.WS, State: t.view.State, Interrupted: t.view.Interrupted}
	if err := q.mu.LockContext(ctx); err != nil {
		return interruptResult{}, err
	}
	if q.interrupting {
		q.mu.Unlock()
		return interruptResult{}, errHeld{"正在打断这个 Agent，稍候"}
	}
	if t.view.State != state.Working {
		q.mu.Unlock()
		res.Reason = "not_working"
		return res, nil
	}
	var expected *terminalAgentIdentity
	if t.session != "" {
		expected = &terminalAgentIdentity{Run: run, Engine: t.engine, Session: t.session}
	}
	check, err := s.managedInputCheck(ctx, t.info, t.manifest, expected, true)
	if err != nil {
		q.mu.Unlock()
		return interruptResult{}, markNotSent(err)
	}
	unlockSubmit := func() {}
	if t.info.ID != "" {
		unlockSubmit, err = s.lockSubmitContext(ctx, t.info.ID)
		if err != nil {
			q.mu.Unlock()
			return interruptResult{}, err
		}
	}
	if s.composerIdleContext(ctx, t.info.ID, t.manifest.Profile) {
		unlockSubmit()
		q.mu.Unlock()
		res.Reason = "idle"
		return res, nil
	}
	err = interruptInput(s, ctx, t.info, []byte(key), func() error {
		if s.composerIdleContext(ctx, t.info.ID, t.manifest.Profile) {
			return errHeld{"Agent 已回到空的输入框，没有发送打断键"}
		}
		return check()
	})
	unlockSubmit()
	if err != nil && !uncertainInput(err) {
		q.mu.Unlock()
		return interruptResult{}, err
	}
	// A lost ACK can still mean that Esc stopped the turn.
	// Only messages already queued are held (BG38-01): with none, a later
	// automatic one reaches the stopped Agent like any idle one.
	if res.Held = pendingCount(q.doc.Items); res.Held > 0 {
		q.doc.HeldAt, q.doc.HeldSession = time.Now().UTC(), t.session
		if err := q.save(run); err != nil {
			// The key is written; the hold still applies until loomd restarts.
			log.Printf("queue: 保存打断后的暂停状态失败：%v", err)
		}
	}
	if err != nil {
		q.mu.Unlock()
		return interruptResult{}, err
	}
	res.Sent, res.TurnStartedAt = true, t.view.StateStartedAt
	q.interrupting = true
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.interrupting = false
		q.mu.Unlock()
		h.kick(run)
	}()
	deadline := time.Now().Add(interruptWait)
	for {
		fresh, err := h.targetOf(run, terms)
		if err == nil && (fresh.hold != "" || fresh.view.State != state.Working || s.composerIdle(fresh.info.ID, t.manifest.Profile)) {
			res.Stopped, res.State, res.Interrupted = true, fresh.view.State, fresh.view.Interrupted
			return res, nil
		}
		if time.Now().After(deadline) {
			res.Reason = "timeout"
			return res, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
}
