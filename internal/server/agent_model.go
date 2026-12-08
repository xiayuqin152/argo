package server

import (
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/ptyd"
)

// modelSwitchWait is how long POST /api/agents/{run}/model and
// POST /api/terminals/{id}/model wait for Claude Code's answer to `/model <id>`,
// which checks the model with one API call first; tests shorten it.
var modelSwitchWait = 30 * time.Second

// modelSwitch is the answer of POST /api/agents/{run}/model and
// POST /api/terminals/{id}/model.
type modelSwitch struct {
	Switched bool          `json:"switched"`
	Model    string        `json:"model,omitempty"`
	Message  string        `json:"message,omitempty"` // Claude Code's own output, or why nothing happened
	Resume   *resumeResult `json:"resume,omitempty"`
}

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
	e, err := s.agents.entry(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	e.mu.Lock()
	m := e.manifest
	e.mu.Unlock()
	if m.Profile.Engine != "claude" {
		fail(w, invalid("这个 CLI 的 /model 不带模型名，请用「打开 /model」在终端里选"))
		return
	}
	if target != nil && (target.Run != run || !target.Matches(managedOrigin(m))) {
		writeError(w, http.StatusConflict, withCode(markNotSent(errWakeOrigin), "session_changed"))
		return
	}
	since := time.Now().Add(-time.Millisecond) // the transcript stamps milliseconds
	deliverRes, err := s.Deliver(run, "/model "+id, DeliverOptions{Submit: true, Source: "model", When: "now", Target: target, User: true})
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
	out, ok, cancelled := waitClaudeModelOutput(r, func() (string, bool) {
		return providers.ClaudeLocalCommandAfter(m, since)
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
	if !strings.HasPrefix(out, "Set model to") {
		writeJSON(w, http.StatusOK, modelSwitch{Message: out})
		return
	}
	if err := s.WithManifest(run, func() error {
		cur, err := store.Manifest(run)
		if err != nil {
			return err
		}
		updated, err := providers.WithModel(cur.Profile, id)
		if err != nil {
			return err
		}
		cur.Profile = updated
		return store.Write(run, "manifest.json", cur)
	}); err != nil {
		log.Printf("agent %s: sync model selection: %v", run, err)
	}
	s.agents.publish(agentEvent{Run: run, WS: m.WorkspaceID})
	if !wantResume {
		writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out})
		return
	}
	res, err := s.claimResume(run, resumeClaim{})
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out, Resume: &res})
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
	info, err := s.PTY.Get(termID)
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
	since := time.Now().Add(-time.Millisecond)
	pasted := string(bracketedPaste("/model " + id))
	err = s.writeTerminalInput(termID, terminalInput{
		Data:        &pasted,
		Submit:      true,
		Guard:       true,
		automatic:   true,
		modelSwitch: true,
		origin:      *body.Target,
		Target:      body.Target,
	})
	if err != nil {
		writeTerminalModelInputErr(w, err)
		return
	}
	out, ok, cancelled := waitClaudeModelOutput(r, func() (string, bool) {
		return providers.ClaudeLocalCommandAfterPath(transcriptPath, since)
	})
	if cancelled {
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
	info = s.resolveExternalTerminal(info, "")
	if info.WS != "" {
		s.agents.publish(agentEvent{WS: info.WS, Terminal: termID, TerminalState: true})
	}
	writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Model: id, Message: out})
}

func writeTerminalModelInputErr(w http.ResponseWriter, err error) {
	var refused refusal
	if errors.As(err, &refused) {
		code := "guard"
		if refused.code != "" {
			code = refused.code
		}
		if refused.dialog {
			code = "dialog"
			if refused.stage == errAgentWaitingEnter {
				code = "dialog_enter"
			}
		}
		resp := map[string]any{"error": refused.Error(), "code": code}
		if refused.stage == errAgentWaiting {
			resp["notSent"] = true
		}
		writeJSON(w, http.StatusConflict, resp)
		return
	}
	var held errHeld
	var postPaste postPasteErr
	if errors.As(err, &held) {
		if errors.As(err, &postPaste) {
			writeError(w, http.StatusConflict, err)
			return
		}
		apierr.WriteBody(w, http.StatusConflict, apierr.BodyOf(err), map[string]any{"notSent": true})
		return
	}
	if errors.Is(err, errWakeOrigin) || errors.Is(err, errWakeClosed) {
		code := "session_changed"
		if errors.Is(err, errWakeClosed) {
			code = "terminal_exited"
		}
		coded := withCode(err, code)
		if errors.As(err, &postPaste) {
			writeError(w, http.StatusConflict, coded)
			return
		}
		apierr.WriteBody(w, http.StatusConflict, apierr.BodyOf(coded), map[string]any{"notSent": true})
		return
	}
	var remote *ptyd.RemoteError
	if errors.As(err, &remote) && remote.Code() == "terminal_exited" {
		writeError(w, http.StatusConflict, err)
		return
	}
	fail(w, err)
}

func waitClaudeModelOutput(r *http.Request, poll func() (string, bool)) (out string, ok bool, cancelled bool) {
	deadline := time.Now().Add(modelSwitchWait)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if out, ok := poll(); ok {
			return out, true, false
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
