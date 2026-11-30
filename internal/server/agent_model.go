package server

import (
	"net/http"
	"regexp"
	"strings"
	"time"

	"loom/internal/agent/providers"
)

// modelID is a model name `/model` may take: no spaces or controls.
var modelID = regexp.MustCompile(`^[\w.:/@\[\]-]{1,80}$`)

// modelSwitchWait is how long POST /api/agents/{run}/model waits for Claude
// Code's answer to `/model <id>`, which checks the model with one API call
// first; tests shorten it.
var modelSwitchWait = 30 * time.Second

// modelSwitch is the answer of POST /api/agents/{run}/model.
type modelSwitch struct {
	Switched bool          `json:"switched"`
	Message  string        `json:"message,omitempty"` // Claude Code's own output, or why nothing happened
	Resume   *resumeResult `json:"resume,omitempty"`
}

// agentModel is the 「模型不可用」 card's 「换成 X 并续跑」 (FT100-05): it types
// `/model X` into the Agent's Claude Code through Deliver (never into a
// dialog), waits for the command's own output in the transcript, and only
// when the model was set claims 「续跑」 like the button. A paste sent before
// that output is lost or joins the model name (measured on 2.1.289), so
// the two cannot simply be sent one after the other.
func (s *Server) agentModel(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	var body struct {
		Model string `json:"model"`
	}
	if err := decode(r, 1<<12, &body); err != nil {
		fail(w, err)
		return
	}
	id := strings.TrimSpace(body.Model)
	if !modelID.MatchString(id) {
		fail(w, invalid("模型名只能是字母、数字和 . : / @ [ ] - _，最长 80 个字符"))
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
	since := time.Now().Add(-time.Millisecond) // the transcript stamps milliseconds
	if _, err := s.Deliver(run, "/model "+id, DeliverOptions{Submit: true, Source: "model", When: "now"}); err != nil {
		queueFail(w, err)
		return
	}
	deadline := time.Now().Add(modelSwitchWait)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if out, ok := providers.ClaudeLocalCommandAfter(m, since); ok {
			if !strings.HasPrefix(out, "Set model to") {
				writeJSON(w, http.StatusOK, modelSwitch{Message: out})
				return
			}
			res, err := s.claimResume(run, resumeClaim{})
			if err != nil {
				agentFail(w, err)
				return
			}
			writeJSON(w, http.StatusOK, modelSwitch{Switched: true, Message: out, Resume: &res})
			return
		}
		if time.Now().After(deadline) {
			writeJSON(w, http.StatusOK, modelSwitch{Message: "已发送 /model " + id + "，但 " + modelSwitchWait.String() + " 内没看到 Claude Code 的结果，没有发送续跑；请在终端里查看"})
			return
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
			return
		case <-timer.C:
		}
	}
}
