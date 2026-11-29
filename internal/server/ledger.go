package server

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/store"
)

// Requirement ledger (docs/api.md v1.33). The team card shows the待办 count
// and a compact popup edits item statuses; no permanent panel is added.

type ledgerItemView struct {
	ID           string             `json:"id"`
	Parent       string             `json:"parent,omitempty"`
	NativeID     string             `json:"nativeId,omitempty"` // FT159-01: the user's record in the native transcript
	Summary      string             `json:"summary"`
	Text         string             `json:"text,omitempty"`
	Status       string             `json:"status"`
	Evidence     string             `json:"evidence,omitempty"`
	Task         string             `json:"task,omitempty"`
	Assignment   *ledger.Assignment `json:"assignment,omitempty"`
	Reason       string             `json:"reason,omitempty"`
	SupersededBy string             `json:"supersededBy,omitempty"`
	Created      time.Time          `json:"created"`
	Updated      time.Time          `json:"updated"`
}

type ledgerView struct {
	Run   string           `json:"run"`
	Open  int              `json:"open"`
	Items []ledgerItemView `json:"items"`
}

func toLedgerView(l ledger.Ledger) ledgerView {
	v := ledgerView{Run: l.Run, Open: l.Open(), Items: make([]ledgerItemView, 0, len(l.Items))}
	for _, it := range l.Items {
		v.Items = append(v.Items, ledgerItemView{
			ID: it.ID, Parent: it.Parent, NativeID: it.NativeID, Summary: model.Clean(it.Summary), Text: model.Clean(it.Text), Status: it.Status,
			Evidence: model.Clean(it.Evidence), Task: it.Task, Assignment: it.Assignment, Reason: model.Clean(it.Reason), SupersededBy: it.SupersededBy,
			Created: it.Created, Updated: it.Updated,
		})
	}
	return v
}

func (s *Server) getAgentLedger(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := store.Manifest(run); err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个 Agent"))
		return
	}
	l, err := ledger.Load(run)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toLedgerView(l))
}

// splitAgentLedger is POST /api/agents/{run}/ledger/{item}/split {texts}
// (FT159-02): loomd ledger split for the page, with ledger.Split's checks.
func (s *Server) splitAgentLedger(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := store.Manifest(run); err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个 Agent"))
		return
	}
	var body struct {
		Texts []string `json:"texts"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	l, err := ledger.Split(run, r.PathValue("item"), body.Texts)
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrItemNotFound):
			writeError(w, http.StatusNotFound, err)
		case errors.Is(err, ledger.ErrInvalid):
			writeError(w, http.StatusBadRequest, err)
		default:
			fail(w, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, toLedgerView(l))
}

func (s *Server) setAgentLedger(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := store.Manifest(run); err != nil {
		writeError(w, http.StatusNotFound, errors.New("没有这个 Agent"))
		return
	}
	var body struct {
		Status       string `json:"status"`
		Evidence     string `json:"evidence"`
		Task         string `json:"task"`
		Reason       string `json:"reason"`
		SupersededBy string `json:"supersededBy"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	if strings.TrimSpace(body.Status) == "" {
		fail(w, invalid("缺少 status"))
		return
	}
	l, err := ledger.Update(run, r.PathValue("item"), ledger.Change{
		Status: body.Status, Evidence: body.Evidence, Task: body.Task, Reason: body.Reason, SupersededBy: body.SupersededBy,
	})
	if err != nil {
		switch {
		case errors.Is(err, ledger.ErrItemNotFound):
			writeError(w, http.StatusNotFound, err)
		case errors.Is(err, ledger.ErrInvalid):
			writeError(w, http.StatusBadRequest, err)
		default:
			fail(w, err) // I/O or a corrupt ledger is a server failure
		}
		return
	}
	writeJSON(w, http.StatusOK, toLedgerView(l))
}
