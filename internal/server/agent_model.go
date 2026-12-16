package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// modelSwitchWait is how long POST /api/agents/{run}/model and
// POST /api/terminals/{id}/model wait for Claude Code's answer to `/model <id>`,
// which checks the model with one API call first; tests shorten it.
var modelSwitchWait = 30 * time.Second

// modelSwitchScreen reads the terminal's live screen while waiting for a Claude
// Code `/model <id>` switch to complete; replaceable in tests.
var modelSwitchScreen = (*ptyd.Client).ScreenContext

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
	origin               terminalAgentIdentity
	launch, path, native string
}

func newModelSwitchTarget(origin terminalAgentIdentity, launch, path string) modelSwitchTarget {
	return modelSwitchTarget{origin: origin, launch: launch, path: providers.SessionDir(path), native: nativeSource(path)}
}

func (t modelSwitchTarget) matchesRecord(path string) bool {
	return t.path != "" && t.path == providers.SessionDir(path) && (t.native == "" || t.native == nativeSource(path))
}

func (t modelSwitchTarget) matchesRun(m model.Manifest) bool {
	origin, binding := managedBinding(m)
	return m.LaunchID == t.launch && t.origin.Matches(origin) && t.matchesRecord(providers.RunTranscriptFor(m, binding))
}

func (s *Server) verifyManualModel(ctx context.Context, id string, t modelSwitchTarget) error {
	ms, err := s.manualInputSession(ctx, id, t.origin)
	if err != nil {
		return err
	}
	if !t.matchesRecord(ms.Transcript) {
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
		fail(w, err)
		return
	}
	wantResume := body.Resume == nil || *body.Resume
	s.switchManagedClaudeModel(w, r, run, body.Model, body.Target, wantResume)
}

func (s *Server) switchManagedClaudeModel(w http.ResponseWriter, r *http.Request, run, rawModel string, target *terminalAgentIdentity, wantResume bool) {
	id, err := validateSwitchModelID(rawModel)
	if err != nil {
		fail(w, err)
		return
	}
	if target != nil && !target.Valid() {
		fail(w, invalid("无效的会话身份"))
		return
	}
	ctx := r.Context()
	m, err := s.agents.manifestContext(ctx, run)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		agentFail(w, err)
		return
	}
	if m.Profile.Engine != "claude" {
		fail(w, invalid("这个 CLI 的 /model 不带模型名，请用「打开 /model」在终端里选"))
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
			writeError(w, http.StatusConflict, errors.New("请求已取消，/model 已粘贴，没有按回车。请在终端核对后手动发送，或清空输入框后撤回排队记录"))
		} else if deliverRes.Item != nil && deliverRes.Item.DeliveryUnknown != "" {
			writeError(w, http.StatusConflict, errors.New(deliverRes.Note))
		}
		return
	}
	if err != nil {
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
	// Claude stamps local command output to the millisecond. The result can
	// be written before the terminal acknowledges the Enter.
	since := deliverRes.submittedAt.Truncate(time.Millisecond).Add(-time.Nanosecond)
	var recorded bool
	out, ok, cancelled := waitClaudeModelOutput(r, func() (string, bool) {
		text, found := providers.ClaudeLocalCommandAfterPath(command.path, since)
		recorded = found
		return text, found
	}, func(allowConfirm bool) (string, bool) {
		return s.confirmClaudeModelSwitch(ctx, deliverRes.terminalID, command, allowConfirm)
	})
	if cancelled {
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
	if recorded {
		if err := s.queue.ackCommand(run, deliverRes.submittedAt); err != nil {
			log.Printf("agent %s: save /model receipt: %v", run, err)
		}
	}
	if !strings.HasPrefix(out, "Set model to") {
		writeJSON(w, http.StatusOK, modelSwitch{Message: out})
		return
	}
	if err := s.WithManifest(run, func() error {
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
	}); err != nil {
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
		return
	}
	res, err := s.claimResume(run, resumeClaim{})
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out, Resume: &res})
}

// A local command finishes without an assistant turn. Leave newer input
// alone when a slow command's output arrives after another submission.
func (h *queueHub) ackCommand(run string, at time.Time) error {
	q, err := h.get(run)
	if err != nil {
		return err
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.doc.SubmittedAt.Equal(at) {
		return nil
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
		fail(w, err)
		return
	}
	id, err := validateSwitchModelID(body.Model)
	if err != nil {
		fail(w, err)
		return
	}
	if body.Target != nil && !body.Target.Valid() {
		fail(w, invalid("无效的会话身份"))
		return
	}
	termID := r.PathValue("id")
	info, err := s.PTY.GetContext(r.Context(), termID)
	if err != nil {
		fail(w, err)
		return
	}
	if a := agentOf(info); a != nil {
		wantResume := body.Resume != nil && *body.Resume
		s.switchManagedClaudeModel(w, r, a.Run, id, body.Target, wantResume)
		return
	}
	if body.Target == nil || !body.Target.Valid() || body.Target.Run != "" {
		fail(w, invalid("需要手动启动会话的当前身份"))
		return
	}
	if body.Target.Engine != "claude" {
		fail(w, invalid("这个 CLI 的 /model 不带模型名，请用「打开 /model」在终端里选"))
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
	since := time.Now().Add(-time.Millisecond)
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
	out, ok, cancelled := waitClaudeModelOutput(r, func() (string, bool) {
		return providers.ClaudeLocalCommandAfterPath(command.path, since)
	}, func(allowConfirm bool) (string, bool) {
		return s.confirmClaudeModelSwitch(r.Context(), termID, command, allowConfirm)
	})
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
	if err := s.verifyManualModel(r.Context(), termID, command); err != nil {
		writeJSON(w, http.StatusOK, modelSwitch{Message: modelSwitchMoved})
		return
	}
	s.terminalObservations.clearManualSession(termID, time.Now())
	info = s.resolveExternalTerminal(info, "")
	if info.WS != "" {
		s.agents.publish(agentEvent{WS: info.WS, Terminal: termID, TerminalState: true})
	}
	writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out})
}

// confirmClaudeModelSwitch checks whether Claude Code opened its mid-session
// "Switch model?" cache-invalidation dialog after `/model <id>` was submitted,
// and confirms the focused "Yes, switch to <model>" option with a single Enter
// under lockSubmit when allowConfirm is true. PreModelSwitch hook asks and
// billing consent prompts are never auto-confirmed; instead they fail fast
// with a clear message both before and after cache confirmation.
func (s *Server) confirmClaudeModelSwitch(ctx context.Context, termID string, command modelSwitchTarget, allowConfirm bool) (blockedMsg string, confirmed bool) {
	if s == nil || s.PTY == nil || termID == "" {
		return "", false
	}
	sc, err := modelSwitchScreen(s.PTY, ctx, termID)
	if err != nil {
		return "", false
	}
	switch providers.ClaudeModelSwitchPrompt(sc.Lines) {
	case providers.ModelSwitchPromptHookAsk:
		return "PreModelSwitch hook 需要确认，请在终端中完成模型切换", false
	case providers.ModelSwitchPromptConsent:
		return "目标模型需要确认计费或额度授权，请在终端中完成确认", false
	case providers.ModelSwitchPromptConfirmCache:
		if !allowConfirm {
			return "", false
		}
	default:
		return "", false
	}
	unlock, err := s.lockSubmitContext(ctx, termID)
	if err != nil {
		return "", false
	}
	defer unlock()
	sc, err = modelSwitchScreen(s.PTY, ctx, termID)
	if err != nil {
		return "", false
	}
	switch providers.ClaudeModelSwitchPrompt(sc.Lines) {
	case providers.ModelSwitchPromptHookAsk:
		return "PreModelSwitch hook 需要确认，请在终端中完成模型切换", false
	case providers.ModelSwitchPromptConsent:
		return "目标模型需要确认计费或额度授权，请在终端中完成确认", false
	case providers.ModelSwitchPromptConfirmCache:
	default:
		return "", false
	}
	// Rebind after the final screen read, immediately before the Enter.
	if ctx.Err() != nil {
		return "", false
	}
	if run := command.origin.Run; run != "" {
		var info ptyd.Info
		info, err = s.PTY.GetContext(ctx, termID)
		if err != nil || !info.Alive {
			return "", false
		}
		a := agentOf(info)
		if a == nil || a.Run != run || a.Launch != command.launch {
			return "", false
		}
		var cur model.Manifest
		cur, err = store.Manifest(run)
		if err != nil || !command.matchesRun(cur) {
			return "", false
		}
		err = s.writeAgentInputContext(ctx, info, []byte("\r"), true)
	} else {
		if err := s.verifyManualModel(ctx, termID, command); err != nil {
			return "", false
		}
		err = s.writeOriginInput(ctx, termID, []byte("\r"), true)
	}
	if err != nil {
		// The dialog may be gone by the next poll. Never press Enter
		// again if the first one could already have reached the CLI.
		if uncertainInput(err) {
			return "模型切换确认结果未知，请在终端核对", false
		}
		return "", false
	}
	return "", true
}

func waitClaudeModelOutput(r *http.Request, poll func() (string, bool), confirm func(allowConfirm bool) (string, bool)) (out string, ok bool, cancelled bool) {
	deadline := time.Now().Add(modelSwitchWait)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	confirmed := false
	for {
		out, ok = poll()
		if r.Context().Err() != nil {
			return "", false, true
		}
		if ok {
			return out, true, false
		}
		if confirm != nil {
			if blockedMsg, didConfirm := confirm(!confirmed); blockedMsg != "" {
				return blockedMsg, true, false
			} else if didConfirm {
				confirmed = true
			}
		}
		if time.Now().After(deadline) {
			return "", false, false
		}
		if timer == nil {
			timer = time.NewTimer(200 * time.Millisecond)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(200 * time.Millisecond)
		}
		select {
		case <-r.Context().Done():
			return "", false, true
		case <-timer.C:
		}
	}
}
