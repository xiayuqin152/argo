package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

var (
	// modelSwitchWait is how long POST /api/agents/{run}/model and
	// POST /api/terminals/{id}/model wait for Claude Code's answer to `/model <id>`,
	// which checks the model with one API call first; tests shorten it.
	modelSwitchWait = 30 * time.Second

	// modelSwitchConfirmDelay waits past Claude Code 2.1.332's 700ms Ph.drops()
	// early-key guard (measured from both /model submit and dialog first frame)
	// before sending the first confirmation key.
	modelSwitchConfirmDelay = 820 * time.Millisecond

	// modelSwitchConfirmRetryDelay waits past Claude Code 2.1.332's extended
	// 1000ms Ph.drops() quiet window before issuing one bounded retry with the
	// same confirmation key if the cache dialog is still open.
	modelSwitchConfirmRetryDelay = 1150 * time.Millisecond

	// queuedModelSwitchWait bounds the background helper that auto-confirms and
	// syncs queued Claude `/model <id>` switches after turn completion.
	queuedModelSwitchWait = 8 * time.Second
)

var (
	defaultModelSwitchScreen = (*ptyd.Client).ScreenContext
	// modelSwitchScreen reads the terminal's live screen while waiting for a Claude
	// Code `/model <id>` switch to complete; replaceable in tests.
	modelSwitchScreen = defaultModelSwitchScreen
)

func effectiveModelSwitchConfirmDelaysFor(wait time.Duration) (confirmDelay, retryDelay time.Duration) {
	confirmDelay = modelSwitchConfirmDelay
	retryDelay = modelSwitchConfirmRetryDelay
	if wait < 3*time.Second {
		if scaled := wait / 6; scaled < confirmDelay {
			confirmDelay = scaled
		}
		if scaled := wait / 4; scaled < retryDelay {
			retryDelay = scaled
		}
	}
	if confirmDelay < 0 {
		confirmDelay = 0
	}
	if retryDelay < 0 {
		retryDelay = 0
	}
	return confirmDelay, retryDelay
}

func isDefaultModelSwitchScreen() bool {
	return modelSwitchScreen != nil &&
		reflect.ValueOf(modelSwitchScreen).Pointer() == reflect.ValueOf(defaultModelSwitchScreen).Pointer()
}

// modelSwitch is the answer of POST /api/agents/{run}/model and
// POST /api/terminals/{id}/model.
type modelSwitch struct {
	Switched bool          `json:"switched"`
	Model    string        `json:"model,omitempty"`
	Message  string        `json:"message,omitempty"` // Claude Code's own output, or why nothing happened
	Resume   *resumeResult `json:"resume,omitempty"`
}

// A /model command can span several screen reads and a slow API call.
// The same CLI can select another copy of the ID in the meantime. A new
// Claude session may create its first transcript while running the command.
type modelSwitchTarget struct {
	origin       terminalAgentIdentity
	launch, path string
	record       *fileStamp
	submittedAt  time.Time
}

func newModelSwitchTarget(origin terminalAgentIdentity, launch, path string) modelSwitchTarget {
	path = providers.SessionDir(path)
	st := statStamp(path)
	return modelSwitchTarget{origin: origin, launch: launch, path: path, record: &st}
}

func (t modelSwitchTarget) matchesRecord(path string) bool {
	if t.path == "" || t.path != providers.SessionDir(path) {
		return false
	}
	st := statStamp(path)
	if !t.record.ok {
		if !st.ok {
			_, err := os.Stat(path)
			return errors.Is(err, os.ErrNotExist)
		}
		// All phases share the first file observed, even if it was empty.
		*t.record = st
	}
	return st.ok && st.mode.IsRegular() && t.record.transcriptID() == st.transcriptID()
}

func (t modelSwitchTarget) matchesRun(m model.Manifest) bool {
	origin, binding := managedBinding(m)
	return m.LaunchID == t.launch && t.origin.Matches(origin) && t.matchesRecord(providers.RunTranscriptFor(m, binding))
}

func (t modelSwitchTarget) matchesCurrentRun() bool {
	m, err := store.Manifest(t.origin.Run)
	return err == nil && t.matchesRun(m)
}

// For writes, check the screen after the input handshake and rebind in
// case the session changed during that read. Receipts need no screen.
func (s *Server) verifyModelSource(ctx context.Context, info ptyd.Info, t modelSwitchTarget, checkScreen func() error) error {
	if !info.Alive {
		return errWakeClosed
	}
	if checkScreen != nil {
		if err := checkScreen(); err != nil {
			return err
		}
	}
	a := agentOf(info)
	if run := t.origin.Run; run != "" {
		if a == nil || a.Run != run || a.Launch != t.launch || !t.matchesCurrentRun() {
			return errWakeOrigin
		}
		return nil
	}
	if a != nil {
		return errWakeOrigin
	}
	_, _, _, ms, ok := s.bindUnmanagedSessionContext(ctx, info, false)
	if !ok || !t.origin.Matches(ms.Identity()) {
		return errWakeOrigin
	}
	// A manual foreground scan can outlast the prompt. Finish all process
	// discovery before the last screen read, then check the PID and file.
	if checkScreen != nil {
		if err := checkScreen(); err != nil {
			return err
		}
	}
	if providers.ProcessStart(ms.PID) != ms.ProcessStart || !t.matchesRecord(ms.Transcript) {
		return errWakeOrigin
	}
	return nil
}

const modelSwitchMoved = "原聊天会话已变化，请在终端确认模型切换结果"

func validateSwitchModelID(raw string) (string, error) {
	id := strings.TrimSpace(raw)
	if id == "" {
		return "", invalid("模型名不能为空")
	}
	if err := providers.ValidTaskModel(id); err != nil {
		return "", invalid("%s", err)
	}
	return id, nil
}

// agentModel handles POST /api/agents/{run}/model: it types `/model <id>` into
// a managed Claude Code through Deliver (never into a dialog), waits for the
// command's own output in the transcript, syncs the run's manifest
// ModelSelection on success, and optionally claims 「续跑」 (default true when
// resume is omitted, preserving FT100-05).
func (s *Server) agentModel(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	var body struct {
		Model  string                 `json:"model"`
		Resume *bool                  `json:"resume,omitempty"`
		Target *terminalAgentIdentity `json:"target,omitempty"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	wantResume := body.Resume == nil || *body.Resume
	s.switchManagedClaudeModel(w, r, run, body.Model, body.Target, wantResume)
}

func (s *Server) switchManagedClaudeModel(w http.ResponseWriter, r *http.Request, run, rawModel string, target *terminalAgentIdentity, wantResume bool) {
	id, err := validateSwitchModelID(rawModel)
	if err != nil {
		fail(w, markNotSent(err))
		return
	}
	if target != nil && !target.Valid() {
		fail(w, markNotSent(invalid("无效的会话身份")))
		return
	}
	ctx := r.Context()
	m, err := s.agents.manifestContext(ctx, run)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		agentFail(w, markNotSent(err))
		return
	}
	if m.Profile.Engine != "claude" {
		fail(w, markNotSent(invalid("这个 CLI 的 /model 不带模型名，请用「打开 /model」在终端里选")))
		return
	}
	origin, binding := managedBinding(m)
	if target != nil && (target.Run != run || !target.Matches(origin)) {
		writeError(w, http.StatusConflict, withCode(markNotSent(errWakeOrigin), "session_changed"))
		return
	}
	command := newModelSwitchTarget(origin, m.LaunchID, providers.RunTranscriptFor(m, binding))
	deliverRes, err := s.deliverContext(ctx, run, "/model "+id, DeliverOptions{
		modelSwitch:   &command,
		Submit:        true,
		Source:        "model",
		When:          "now",
		Target:        target,
		User:          true,
		RefuseWorking: true,
		CheckDraft:    true,
		KeepHold:      true,
	})
	if ctx.Err() != nil {
		if deliverRes.Pasted {
			keepAttempt(w)
			writeError(w, http.StatusConflict, errors.New("请求已取消，/model 已粘贴，没有按回车。请在终端核对后手动发送，或清空输入框后撤回排队记录"))
		} else if deliverRes.Item != nil && deliverRes.Item.DeliveryUnknown != "" {
			keepAttempt(w)
			writeError(w, http.StatusConflict, errors.New(deliverRes.Note))
		} else if deliverRes.Delivered {
			keepAttempt(w)
			writeError(w, http.StatusConflict, errors.New("/model 已提交，切换结果尚未确认，请在终端核对"))
		} else if err != nil && uncertainInput(err) {
			keepAttempt(w)
			queueFail(w, err)
		}
		return
	}
	if err != nil {
		if uncertainInput(err) {
			keepAttempt(w)
		}
		queueFail(w, err)
		return
	}
	if !deliverRes.Delivered {
		msg := deliverRes.Note
		if msg == "" {
			msg = "没有发送 /model " + id + "，请在终端里查看"
		}
		writeJSON(w, http.StatusOK, modelSwitch{Message: msg})
		return
	}
	command.submittedAt = deliverRes.submittedAt
	if command.submittedAt.IsZero() {
		command.submittedAt = time.Now()
	}
	out, ok, cancelled := s.waitModelSwitch(r, deliverRes.terminalID, command)
	if cancelled {
		keepAttempt(w)
		writeError(w, http.StatusConflict, errors.New("/model 已提交，切换结果尚未确认，请在终端核对"))
		return
	}
	if !ok {
		msg := "已发送 /model " + id + "，但 " + modelSwitchWait.String() + " 内没看到 Claude Code 的结果；请在终端里查看"
		if wantResume {
			msg = "已发送 /model " + id + "，但 " + modelSwitchWait.String() + " 内没看到 Claude Code 的结果，没有发送续跑；请在终端里查看"
		}
		writeJSON(w, http.StatusOK, modelSwitch{Message: msg})
		return
	}
	if !strings.HasPrefix(out, "Set model to") {
		writeJSON(w, http.StatusOK, modelSwitch{Message: out})
		return
	}
	if err := s.syncManagedClaudeModel(run, id, command); err != nil {
		if errors.Is(err, errWakeOrigin) {
			writeJSON(w, http.StatusOK, modelSwitch{Message: modelSwitchMoved})
			return
		}
		log.Printf("agent %s: sync model selection: %v", run, err)
	}
	s.agents.publish(agentEvent{Run: run, WS: m.WorkspaceID})
	if !wantResume {
		writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out})
		return
	}
	if ctx.Err() != nil {
		keepAttempt(w)
		writeError(w, http.StatusConflict, errors.New("模型已切换，但请求已取消，未自动续跑"))
		return
	}
	res, err := s.claimResume(run, resumeClaim{})
	if err != nil {
		keepAttempt(w)
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out, Resume: &res})
}

// A local command finishes without an assistant turn. Leave newer input
// alone when a slow command's output arrives after another submission.
func (h *queueHub) ackCommand(command modelSwitchTarget) error {
	run := command.origin.Run
	q, err := h.get(run)
	if err != nil {
		return err
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.doc.SubmittedAt.Equal(command.submittedAt) {
		return nil
	}
	// The binding can change while waiting for the queue writer.
	if !command.matchesCurrentRun() {
		return errWakeOrigin
	}
	before := q.doc
	q.doc.SubmittedAt, q.doc.SubmittedInput = time.Time{}, nil
	if err := q.writeOrdinaryDoc(run); err != nil {
		q.doc = before
		return err
	}
	q.invalidateSummary(run)
	return nil
}

// terminalModel handles POST /api/terminals/{id}/model: unified in-place Claude
// model switch for both managed (delegating with resume=false default) and
// hand-started unmanaged Claude terminals (guarded via writeTerminalInput).
func (s *Server) terminalModel(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model  string                 `json:"model"`
		Target *terminalAgentIdentity `json:"target,omitempty"`
		Resume *bool                  `json:"resume,omitempty"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	id, err := validateSwitchModelID(body.Model)
	if err != nil {
		fail(w, markNotSent(err))
		return
	}
	if body.Target != nil && !body.Target.Valid() {
		fail(w, markNotSent(invalid("无效的会话身份")))
		return
	}
	termID := r.PathValue("id")
	info, err := s.PTY.GetContext(r.Context(), termID)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		fail(w, markNotSent(err))
		return
	}
	if a := agentOf(info); a != nil {
		wantResume := body.Resume != nil && *body.Resume
		s.switchManagedClaudeModel(w, r, a.Run, id, body.Target, wantResume)
		return
	}
	if body.Target == nil || !body.Target.Valid() || body.Target.Run != "" {
		fail(w, markNotSent(invalid("需要手动启动会话的当前身份")))
		return
	}
	if body.Target.Engine != "claude" {
		fail(w, markNotSent(invalid("这个 CLI 的 /model 不带模型名，请用「打开 /model」在终端里选")))
		return
	}
	uEngine, _, _, liveOrigin, transcriptPath := chatLiveUnmanagedIdentity(s, info)
	if !info.Alive {
		writeError(w, http.StatusConflict, withCode(markNotSent(errWakeClosed), "terminal_exited"))
		return
	}
	if uEngine != "claude" || !liveOrigin.Valid() || !body.Target.Matches(liveOrigin) {
		writeError(w, http.StatusConflict, withCode(markNotSent(errWakeOrigin), "session_changed"))
		return
	}
	command := newModelSwitchTarget(liveOrigin, "", transcriptPath)
	pasted := string(bracketedPaste("/model " + id))
	err = s.writeTerminalInputContext(r.Context(), termID, terminalInput{
		Data:        &pasted,
		Submit:      true,
		Guard:       true,
		automatic:   true,
		modelSwitch: &command,
		origin:      *body.Target,
		Target:      body.Target,
	})
	if err != nil {
		writeTerminalInputErr(w, r, err)
		return
	}
	if command.submittedAt.IsZero() {
		command.submittedAt = time.Now()
	}
	out, ok, cancelled := s.waitModelSwitch(r, termID, command)
	if cancelled {
		keepAttempt(w)
		writeError(w, http.StatusConflict, errors.New("/model 已提交，切换结果尚未确认，请在终端核对"))
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, modelSwitch{Message: "已发送 /model " + id + "，但 " + modelSwitchWait.String() + " 内没看到 Claude Code 的结果；请在终端里查看"})
		return
	}
	if !strings.HasPrefix(out, "Set model to") {
		writeJSON(w, http.StatusOK, modelSwitch{Message: out})
		return
	}
	s.terminalObservations.clearManualSession(termID, time.Now())
	for _, ws := range s.terminalWorkspaces(info) {
		s.agents.publish(agentEvent{WS: ws, Terminal: termID, TerminalState: true})
	}
	writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out})
}

func (s *Server) syncManagedClaudeModel(run, id string, command modelSwitchTarget) error {
	return s.WithManifest(run, func() error {
		cur, err := store.Manifest(run)
		if err != nil {
			return err
		}
		if !command.matchesRun(cur) {
			return errWakeOrigin
		}
		updated, err := providers.WithModel(cur.Profile, id)
		if err != nil {
			return err
		}
		cur.Profile = updated
		return store.Write(run, "manifest.json", cur)
	})
}

func (s *Server) waitModelSwitch(r *http.Request, termID string, command modelSwitchTarget) (out string, ok, cancelled bool) {
	return s.waitModelSwitchContext(r.Context(), termID, command, modelSwitchWait)
}

func (s *Server) waitModelSwitchContext(ctx context.Context, termID string, command modelSwitchTarget, wait time.Duration) (out string, ok, cancelled bool) {
	// Claude timestamps output to the millisecond and can write it before
	// the terminal acknowledges Enter.
	since := command.submittedAt.Truncate(time.Millisecond).Add(-time.Nanosecond)
	confirmer := newModelSwitchConfirmer(s, termID, command, wait)
	var recorded bool
	out, ok, cancelled = waitClaudeModelOutputContext(ctx, wait, func() (string, bool) {
		if !command.matchesRecord(command.path) {
			return modelSwitchMoved, true
		}
		text, found := providers.ClaudeLocalCommandAfterPath(command.path, since)
		if !found {
			return "", false
		}
		// Both success and rejection are receipts. A replacement file or
		// a different foreground session cannot acknowledge this command.
		info, err := s.PTY.GetContext(ctx, termID)
		if err != nil || s.verifyModelSource(ctx, info, command, nil) != nil {
			return modelSwitchMoved, true
		}
		recorded = true
		return text, true
	}, func(allowConfirm bool) (string, bool) {
		return confirmer.step(ctx, allowConfirm)
	})
	if run := command.origin.Run; run != "" && recorded && !cancelled && s.queue != nil {
		if err := s.queue.ackCommand(command); err != nil {
			if errors.Is(err, errWakeOrigin) {
				return modelSwitchMoved, true, false
			}
			log.Printf("agent %s: save /model receipt: %v", run, err)
		}
	}
	return out, ok, cancelled
}

func modelSwitchPromptNotice(kind providers.ModelSwitchPromptKind) string {
	switch kind {
	case providers.ModelSwitchPromptHookAsk:
		return "PreModelSwitch hook 需要确认，请在终端中完成模型切换"
	case providers.ModelSwitchPromptConsent:
		return "目标模型需要确认计费或额度授权，请在终端中完成确认"
	}
	return ""
}

func modelSwitchConfirmKey(kind providers.ModelSwitchPromptKind) ([]byte, bool) {
	switch kind {
	case providers.ModelSwitchPromptConfirmCache:
		return []byte("\r"), true
	case providers.ModelSwitchPromptConfirmCacheYN:
		return []byte("y\r"), true
	default:
		return nil, false
	}
}

func (s *Server) readModelSwitchScreen(ctx context.Context, termID string, allowRepaint bool) (ptyd.Screen, error) {
	sc, err := modelSwitchScreen(s.PTY, ctx, termID)
	if err != nil {
		return sc, err
	}
	if allowRepaint && isDefaultModelSwitchScreen() &&
		providers.ClaudeModelSwitchPrompt(sc.Lines) == providers.ModelSwitchPromptNone &&
		screenNeedsRepaint("claude", sc) {
		if fresh, ok := s.repaintAndRescreenContext(ctx, termID, sc); ok {
			sc = fresh
		}
	}
	return sc, nil
}

type modelSwitchConfirmer struct {
	s                 *Server
	termID            string
	command           modelSwitchTarget
	confirmDelay      time.Duration
	promptFirstSeenAt time.Time
	confirmCount      int
}

func newModelSwitchConfirmer(s *Server, termID string, command modelSwitchTarget, wait time.Duration) *modelSwitchConfirmer {
	confirmDelay, _ := effectiveModelSwitchConfirmDelaysFor(wait)
	return &modelSwitchConfirmer{
		s:            s,
		termID:       termID,
		command:      command,
		confirmDelay: confirmDelay,
	}
}

func (c *modelSwitchConfirmer) step(ctx context.Context, allowConfirm bool) (blockedMsg string, confirmed bool) {
	if c.s == nil || c.s.PTY == nil || c.termID == "" {
		return "", false
	}
	sc, err := c.s.readModelSwitchScreen(ctx, c.termID, true)
	if err != nil {
		return "", false
	}
	kind := providers.ClaudeModelSwitchPrompt(sc.Lines)
	if msg := modelSwitchPromptNotice(kind); msg != "" {
		return msg, false
	}
	if _, ok := modelSwitchConfirmKey(kind); !ok {
		if c.confirmCount == 0 {
			c.promptFirstSeenAt = time.Time{}
		}
		return "", false
	}
	if c.promptFirstSeenAt.IsZero() {
		c.promptFirstSeenAt = time.Now()
	}
	if !allowConfirm {
		return "", false
	}
	if c.confirmCount == 0 {
		anchor := maxTime(c.command.submittedAt, c.promptFirstSeenAt)
		if time.Since(anchor) < c.confirmDelay {
			return "", false
		}
	}
	blockedMsg, confirmed = c.s.sendClaudeModelSwitchConfirm(ctx, c.termID, c.command, kind)
	if confirmed {
		c.confirmCount++
	}
	return blockedMsg, confirmed
}

// confirmClaudeModelSwitch checks whether Claude Code opened its mid-session
// "Switch model?" cache-invalidation dialog after `/model <id>` was submitted,
// and confirms the focused "Yes, switch to <model>" option under lockSubmit
// when allowConfirm is true. PreModelSwitch hook asks and billing consent
// prompts are never auto-confirmed; instead they fail fast with a clear
// message both before and after cache confirmation.
func (s *Server) confirmClaudeModelSwitch(ctx context.Context, termID string, command modelSwitchTarget, allowConfirm bool) (blockedMsg string, confirmed bool) {
	if s == nil || s.PTY == nil || termID == "" {
		return "", false
	}
	sc, err := s.readModelSwitchScreen(ctx, termID, true)
	if err != nil {
		return "", false
	}
	kind := providers.ClaudeModelSwitchPrompt(sc.Lines)
	if msg := modelSwitchPromptNotice(kind); msg != "" {
		return msg, false
	}
	if _, ok := modelSwitchConfirmKey(kind); !ok || !allowConfirm {
		return "", false
	}
	return s.sendClaudeModelSwitchConfirm(ctx, termID, command, kind)
}

func (s *Server) sendClaudeModelSwitchConfirm(ctx context.Context, termID string, command modelSwitchTarget, wantKind providers.ModelSwitchPromptKind) (blockedMsg string, confirmed bool) {
	key, ok := modelSwitchConfirmKey(wantKind)
	if !ok {
		return "", false
	}
	unlock, err := s.lockSubmitContext(ctx, termID)
	if err != nil {
		return "", false
	}
	defer unlock()
	info, err := s.PTY.GetContext(ctx, termID)
	if err != nil || !info.Alive {
		return "", false
	}
	checkPrompt := func() error {
		sc, err := s.readModelSwitchScreen(ctx, termID, false)
		if err != nil {
			return err
		}
		kind := providers.ClaudeModelSwitchPrompt(sc.Lines)
		if msg := modelSwitchPromptNotice(kind); msg != "" {
			blockedMsg = msg
			return errAgentWaiting
		}
		if kind == wantKind {
			return nil
		}
		return errAgentWaiting
	}
	check := func() error {
		return s.verifyModelSource(ctx, info, command, checkPrompt)
	}
	if command.origin.Run != "" {
		err = s.writeAgentChecked(ctx, info, key, true, check)
	} else {
		err = s.writeOriginChecked(ctx, termID, key, true, check)
	}
	if err != nil {
		// The dialog may be gone by the next poll. Never press Enter
		// again if the first one could already have reached the CLI.
		if uncertainInput(err) {
			return "模型切换确认结果未知，请在终端核对", false
		}
		return blockedMsg, false
	}
	return "", true
}

func waitClaudeModelOutput(r *http.Request, poll func() (string, bool), confirm func(allowConfirm bool) (string, bool)) (out string, ok bool, cancelled bool) {
	return waitClaudeModelOutputContext(r.Context(), modelSwitchWait, poll, confirm)
}

func waitClaudeModelOutputContext(ctx context.Context, wait time.Duration, poll func() (string, bool), confirm func(allowConfirm bool) (string, bool)) (out string, ok bool, cancelled bool) {
	deadline := time.Now().Add(wait)
	_, retryDelay := effectiveModelSwitchConfirmDelaysFor(wait)
	pollStep := 200 * time.Millisecond
	if wait > 0 && wait/20 < pollStep {
		pollStep = max(10*time.Millisecond, wait/20)
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	confirmCount := 0
	var lastConfirmAt time.Time
	for {
		out, ok = poll()
		if ctx.Err() != nil {
			return "", false, true
		}
		if ok {
			return out, true, false
		}
		if confirm != nil {
			allowConfirm := confirmCount == 0 || (confirmCount == 1 && time.Since(lastConfirmAt) >= retryDelay)
			if blockedMsg, didConfirm := confirm(allowConfirm); blockedMsg != "" {
				return blockedMsg, true, false
			} else if didConfirm {
				confirmCount++
				lastConfirmAt = time.Now()
			}
			if ctx.Err() != nil {
				return "", false, true
			}
		}
		if time.Now().After(deadline) {
			return "", false, false
		}
		if timer == nil {
			timer = time.NewTimer(pollStep)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(pollStep)
		}
		select {
		case <-ctx.Done():
			return "", false, true
		case <-timer.C:
		}
	}
}
