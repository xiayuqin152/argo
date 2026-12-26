package server

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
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
func (s *Server) observeManualWaiting(ctx context.Context, info ptyd.Info, u *terminalUnmanaged, snap *model.Snapshot, at ...time.Time) bool {
	current := s.manualWaitingIDs(ctx, info, u, signalOwner(u.ownerPID, u.ownerStart), snap)
	if ctx.Err() != nil {
		return false
	}
	u.waitingCurrent = current
	u.WaitingIDs = s.terminalObservations.waiting(info.ID, current, nil)
	u.Unread = len(u.WaitingIDs) > 0
	done := s.terminalObservations.doneUnread(info.ID, u, at...)
	if u.State == string(state.Done) {
		u.Unread = done
	}
	return true
}

// manualDoneOwner names the CLI process whose finished turn a reminder
// belongs to; a new process starts its own mark.
func manualDoneOwner(u *terminalUnmanaged) string {
	if u == nil {
		return ""
	}
	return fmt.Sprintf("%s\x00%d\x00%s", u.Engine, u.ownerPID, u.ownerStart)
}

// unmanagedSessionParts splits the native session identity into its id and
// source (home/transcript path). A source refinement for the same process and
// session id must not reset the done-turn mark.
func unmanagedSessionParts(m *unmanagedSession) (id, source string) {
	if m == nil {
		return "", ""
	}
	return m.ID, m.Source
}

// doneScopeLocked resets the done-turn mark when the owning CLI process
// changes or the proven native session switches to a different one. A session
// becoming known, or being refined from only an ID to a bound transcript
// source (same process and ID), keeps the mark.
func (o *terminalObservation) doneScopeLocked(u *terminalUnmanaged) {
	owner := manualDoneOwner(u)
	id, source := unmanagedSessionParts(u.Session)
	reset := o.doneOwner != owner
	if !reset {
		switch {
		case id != "" && o.doneSessionID != "":
			reset = id != o.doneSessionID
		case id == "" && o.doneSessionID == "":
			reset = source != "" && o.doneSessionSource != "" && source != o.doneSessionSource
		case id != "" && o.doneSessionID == "":
			reset = source != "" && o.doneSessionSource != "" && source != o.doneSessionSource
		}
	}
	if reset {
		o.doneOwner, o.doneSessionID, o.doneSessionSource = owner, id, source
		o.doneInit, o.doneSeenAt = false, time.Time{}
		o.doneUnseenAt, o.doneArmed = time.Time{}, false
		return
	}
	o.doneOwner = owner
	if id != "" {
		o.doneSessionID = id
	}
	if source != "" {
		o.doneSessionSource = source
	}
}

// doneUnread records the observed manual state and reports whether the current
// done turn has not been acknowledged. Only a real completed turn counts: a
// plain idle (「空闲」) after startup banner, redraw or OSC idle is never
// unread, while 「已完成」/an interrupted turn or a done that follows an observed
// real active turn (native working or waiting) is. The first observation seeds
// doneSeenAt to max(now, stateAt), so historical timestamps start seen while a
// genuine completion after the first observation becomes unread.
func (c *terminalObservations) doneUnread(id string, u *terminalUnmanaged, at ...time.Time) bool {
	if u == nil {
		return false
	}
	now := time.Now()
	if len(at) > 0 && !at[0].IsZero() {
		now = at[0]
	}
	o := c.entry(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.doneScopeLocked(u)
	if !o.doneInit {
		o.doneInit = true
		o.doneSeenAt = later(now, u.StateAt)
	}
	switch state.State(u.State) {
	case state.Waiting:
		o.doneArmed = true
		o.doneUnseenAt = time.Time{}
	case state.Working:
		if u.hasNative {
			o.doneArmed = true
		}
		o.doneUnseenAt = time.Time{}
	case state.Done:
		if !u.StateAt.IsZero() && (u.StateText != "空闲" || o.doneArmed) {
			if o.doneUnseenAt.IsZero() || u.StateAt.After(o.doneUnseenAt) {
				o.doneUnseenAt = u.StateAt
			}
			o.doneArmed = false
		}
	default:
		o.doneUnseenAt = time.Time{}
	}
	if u.State != string(state.Done) {
		return false
	}
	return !o.doneUnseenAt.IsZero() && o.doneUnseenAt.After(o.doneSeenAt)
}

// markDoneSeen acknowledges the current terminal state up to now (or up to the
// client's stateStartedAt when a newer done turn has not been rendered yet).
func (c *terminalObservations) markDoneSeen(id string, u *terminalUnmanaged, now time.Time, clientStarted *time.Time) {
	if u == nil {
		return
	}
	o := c.entry(id)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.doneScopeLocked(u)
	o.doneInit = true
	seenAt := now
	if clientStarted != nil {
		started := *clientStarted
		if started.After(now) {
			started = now
		}
		if u.State == string(state.Done) && !u.StateAt.IsZero() && u.StateAt.After(started) {
			seenAt = started
		}
	}
	if seenAt.After(o.doneSeenAt) {
		o.doneSeenAt = seenAt
	}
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
	now := time.Now()
	var body struct {
		WaitingIDs     []string `json:"waitingIDs"`
		StateStartedAt string   `json:"stateStartedAt"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, 64<<10, &body); err != nil {
			fail(w, err)
			return
		}
	}
	var clientStarted *time.Time
	if raw := strings.TrimSpace(body.StateStartedAt); raw != "" {
		t, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			fail(w, invalid("stateStartedAt 格式错误：%v", err))
			return
		}
		if t.After(now) {
			t = now
		}
		clientStarted = &t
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
		s.terminalObservations.markDoneSeen(info.ID, u, now, clientStarted)
		u.WaitingIDs = s.terminalObservations.waiting(info.ID, u.waitingCurrent, body.WaitingIDs)
		u.Unread = len(u.WaitingIDs) > 0
		switch state.State(u.State) {
		case state.Waiting:
			u.Attention = state.Attention(state.Waiting, u.Unread, u.StateAt, now)
		case state.Done:
			u.Unread = s.terminalObservations.doneUnread(info.ID, u, now)
			u.Attention = state.Attention(state.Done, u.Unread, u.StateAt, now)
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
