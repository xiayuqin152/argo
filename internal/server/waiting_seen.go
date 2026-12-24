package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/ptyd"
)

// Waiting acknowledgements name questions, never a wall-clock cutoff. Two
// members (or two native calls) can ask at the same time. Keep only identities
// of the current questions; this is a read marker, not an answered-question log.
func waitingSeen(current, seen, acknowledge []string) (kept, unread []string) {
	kept, unread = []string{}, []string{}
	for _, id := range current {
		if slices.Contains(seen, id) || slices.Contains(acknowledge, id) {
			kept = append(kept, id)
		} else {
			unread = append(unread, id)
		}
	}
	return
}

func waitingQuestionIDs(v teamView) []string {
	ids := []string{}
	if v.State != state.Waiting {
		return ids
	}
	for _, ask := range v.Asks {
		if ask.QuestionID != "" && !slices.Contains(ids, ask.QuestionID) {
			ids = append(ids, ask.QuestionID)
		}
	}
	if len(ids) == 0 {
		// A generic CLI can report blocked without a structured native ask.
		ids = append(ids, fmt.Sprintf("%s:waiting:%s", v.Run, v.StateStartedAt.UTC().Format(time.RFC3339Nano)))
	}
	return ids
}

// Called with the run locked, after native, browser and phone asks are merged.
// The raw state/asks and all delivery guards remain unchanged.
func (e *agentRun) waitingView(v teamView) teamView {
	var unread []string
	e.waitingCurrent = waitingQuestionIDs(v)
	e.marks.WaitingSeen, unread = waitingSeen(e.waitingCurrent, e.marks.WaitingSeen, nil)
	v.WaitingIDs = unread
	if v.State == state.Waiting {
		v.Unread = len(unread) > 0
		v.Attention = state.Attention(v.State, v.Unread, v.StateStartedAt, time.Now())
		for i := range v.Asks {
			v.Asks[i].Unread = slices.Contains(unread, v.Asks[i].QuestionID)
		}
	}
	return v
}

// The caller has just validated a native reply or obtained a current view.
// Roll back the in-memory mark if it could not be persisted.
func (e *agentRun) acknowledgeWaiting(ids []string) error {
	before := e.marks.WaitingSeen
	e.marks.WaitingSeen, _ = waitingSeen(e.waitingCurrent, before, ids)
	if err := e.saveMarks(); err != nil {
		e.marks.WaitingSeen = before
		return err
	}
	return nil
}

// Only a complete observation may retire earlier acknowledgements.
func (s *Server) observeManualWaiting(ctx context.Context, info ptyd.Info, u *terminalUnmanaged, snap *model.Snapshot) bool {
	current := s.manualWaitingIDs(ctx, info, u, signalOwner(u.ownerPID, u.ownerStart), snap)
	if ctx.Err() != nil {
		return false
	}
	u.waitingCurrent = current
	u.WaitingIDs = s.terminalObservations.waiting(info.ID, current, nil)
	u.Unread = len(u.WaitingIDs) > 0
	return true
}

// A manual question belongs to this CLI process and native session, rather
// than just its terminal or its text. Native call ids win over timestamps.
func (s *Server) manualWaitingIDs(ctx context.Context, info ptyd.Info, u *terminalUnmanaged, owner string, snap *model.Snapshot) []string {
	ids := []string{}
	u.waitingAsks = nil
	if u.State != string(state.Waiting) {
		return ids
	}
	m := model.Manifest{ID: "unmanaged:" + info.ID, LaunchID: owner, RootSessionID: u.Session.key()}
	if snap != nil {
		for _, a := range snap.Agents {
			if a.Ask != nil && !a.Status.Ended() {
				if id := questionIdentity(m, a); id != "" {
					ask := a.Ask
					if n := len(ask.Items); n > 1 {
						pos, ok := s.dialogPositionContext(ctx, info.ID, u.Engine, ask.Items)
						if !ok {
							// Unknown position is explicit and has its own identity;
							// never show or acknowledge a guessed item.
							id += ":unknown"
							ask = &model.Ask{Kind: ask.Kind, Text: errScreenUnknown.Error(), At: ask.At}
						} else if pos.Review {
							id = itemID(id, n)
							ask = reviewAsk(ask)
						} else {
							id = itemID(id, pos.Index)
							ask = itemAsk(ask, pos.Index)
						}
					}
					u.waitingAsks = append(u.waitingAsks, askView{QuestionID: id, Agent: a.ID, Name: a.Name,
						Kind: ask.Kind, Text: ask.Text, Options: ask.Options, OptionNotes: ask.OptionNotes, OptionPreviews: ask.OptionPreviews, At: ask.At})
					ids = append(ids, id)
				}
			}
		}
	}
	if len(u.waitingAsks) > 0 {
		ask := u.waitingAsks[0]
		u.Ask = &unmanagedAsk{QuestionID: ask.QuestionID, Kind: ask.Kind, Text: ask.Text, Options: ask.Options, OptionPreviews: ask.OptionPreviews}
	}
	if len(ids) == 0 {
		ids = append(ids, questionIdentity(m, model.Agent{Ask: &model.Ask{Kind: "question", At: u.StateAt}}))
	}
	return ids
}

func (c *terminalObservations) waiting(id string, current, acknowledge []string) []string {
	o := c.entry(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	var unread []string
	o.waitingSeen, unread = waitingSeen(current, o.waitingSeen, acknowledge)
	return unread
}

// POST /api/terminals/{id}/seen is UI-only, like /agents/{run}/seen (not in
// the Agent CLI route allowlist). Normal API authentication and PTY.Get use
// the same terminal boundary as GET /terminals/{id}. It never writes input.
func (s *Server) terminalSeen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WaitingIDs []string `json:"waitingIDs"`
	}
	if err := decode(r, 64<<10, &body); err != nil {
		fail(w, err)
		return
	}
	info, err := s.PTY.Get(r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	if agentOf(info) != nil {
		writeError(w, http.StatusConflict, invalid("托管 Agent 请使用 run 的已看入口"))
		return
	}
	view := s.terminalView(info)
	if u := view.Unmanaged; u != nil {
		u.WaitingIDs = s.terminalObservations.waiting(info.ID, u.waitingCurrent, body.WaitingIDs)
		u.Unread = len(u.WaitingIDs) > 0
		if u.State == string(state.Waiting) {
			u.Attention = state.Attention(state.Waiting, u.Unread, u.StateAt, time.Now())
		}
		if s.agents != nil {
			workspaces := s.terminalWorkspaces(info)
			if len(workspaces) == 0 && view.WS != "" {
				workspaces = []string{view.WS}
			}
			if len(workspaces) == 0 {
				s.agents.publish(agentEvent{External: true})
			} else {
				for _, ws := range workspaces {
					s.agents.publish(agentEvent{WS: ws, Terminal: info.ID, TerminalState: true})
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, view)
}
