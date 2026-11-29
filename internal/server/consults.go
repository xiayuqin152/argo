package server

import (
	"net/http"
	"time"

	"loom/internal/workspace"
)

// Read-only consultations are workspace records, not a delivery backend. The
// existing queue delivers each prompt; these routes only persist the record
// and each column's native-answer collection state.

func consultBody(c workspace.Consultation) map[string]any {
	return map[string]any{"item": c}
}

// listConsults is GET /api/workspaces/{id}/consults → {items}, oldest first.
func (s *Server) listConsults(w http.ResponseWriter, r *http.Request) {
	ws, err := s.WS.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": append([]workspace.Consultation{}, ws.Consults...)})
}

// createConsult is POST /api/workspaces/{id}/consults. The record and reply
// ids exist before delivery, so every prompt can carry a stable marker.
func (s *Server) createConsult(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Question string `json:"question"`
		Evidence string `json:"evidence"`
		Targets  []struct {
			Run      string `json:"run"`
			Name     string `json:"name"`
			Engine   string `json:"engine"`
			Autonomy string `json:"autonomy"`
		} `json:"targets"`
	}
	if err := decodeStrict(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	targets := make([]workspace.ConsultTarget, len(body.Targets))
	for i, t := range body.Targets {
		targets[i] = workspace.ConsultTarget{Run: t.Run, Name: t.Name, Engine: t.Engine, Autonomy: t.Autonomy}
	}
	c, err := s.WS.CreateConsult(r.PathValue("id"), body.Question, body.Evidence, targets)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, consultBody(c))
}

// addConsultReply is POST …/consults/{consult}/targets/{run}/replies.
func (s *Server) addConsultReply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Question string `json:"question"`
	}
	if err := decodeStrict(r, 64<<10, &body); err != nil {
		fail(w, err)
		return
	}
	c, _, err := s.WS.AddConsultReply(r.PathValue("id"), r.PathValue("consult"), r.PathValue("run"), body.Question)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, consultBody(c))
}

// updateConsultReply is PATCH …/targets/{run}/replies/{reply}. Only the
// collector's mutable fields are accepted; question, target and timestamps are
// owned by the store.
func (s *Server) updateConsultReply(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Status   string     `json:"status"`
		Error    *string    `json:"error"`
		FromTurn *int       `json:"fromTurn"`
		Prompt   *string    `json:"prompt"`
		Answer   *string    `json:"answer"`
		Updated  *time.Time `json:"updated"`
	}
	if err := decodeStrict(r, 2<<20, &body); err != nil {
		fail(w, err)
		return
	}
	c, err := s.WS.UpdateConsultReply(r.PathValue("id"), r.PathValue("consult"), r.PathValue("run"), r.PathValue("reply"), workspace.ConsultReplyPatch{
		Status: body.Status, Error: body.Error, FromTurn: body.FromTurn, Prompt: body.Prompt, Answer: body.Answer, Updated: body.Updated,
	})
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, consultBody(c))
}
