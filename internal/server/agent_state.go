package server

import (
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// agentMarks is a run's attention.json: when the user last saw and reset
// it, whether its PTY exit was already recorded as an interruption, the last
// 「续跑」 claim, and when the last automatic claim ran (v1.22 review).
type agentMarks struct {
	SeenAt time.Time `json:"seen_at,omitzero"`
	// statefile:discard-safe run-attention: 旧版本重写后已读提示可能再次显示；不会发送回答或改变任务状态。
	WaitingSeen []string    `json:"waiting_seen,omitempty"`
	ResetAt     time.Time   `json:"reset_at,omitzero"`
	ExitMarked  bool        `json:"exit_marked,omitempty"`
	Resume      *resumeMark `json:"resume,omitempty"`
	// AutoResumeAt is the last automatic 「续跑」 attempt for this run,
	// across error identities. It stays put when a new StopFailure replaces
	// Resume.Error, so a persistent upstream failure cannot loop one
	// automatic 「继续」 per error. Manual clicks do not move it.
	AutoResumeAt time.Time `json:"auto_resume_at,omitzero"`
	// AutoResumeCount is how many consecutive automatic 「继续」 attempts this
	// run made without its turn settling. The poll resets it on done/waiting;
	// see autoResumeLimit.
	AutoResumeCount int `json:"auto_resume_count,omitempty"`
}

// resumeMark is the last delivered 「继续」 for one error identity. Error is
// the lead's failure timestamp, so a new error may be claimed again while the
// same error is never written twice. Sent is false when the write failed,
// which leaves the error unconsumed for a later claim.
type resumeMark struct {
	Error string `json:"error,omitempty"`
	Sent  bool   `json:"sent,omitempty"`
}

const marksFile = "attention.json"

// loadMarks restores the tracker; e must not be shared yet. A file that is
// absent is the normal first-run case. Any other read error (corrupt, bad
// permissions) is kept on the run: its automatic continuation is paused so a
// lost cooldown cannot turn a persistent upstream failure into a prompt loop,
// and resume/continue report the real cause instead of silently starting from
// zero.
func (e *agentRun) loadMarks() error {
	err := store.Read(e.manifest.ID, marksFile, &e.marks)
	if err == nil {
		e.track.SeenAt, e.track.ResetAt = e.marks.SeenAt, e.marks.ResetAt
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil // absent until first seen/reset
	}
	e.marksErr = err
	log.Printf("auto-resume state %s: %v", e.manifest.ID, marksErrorMessage(e.manifest.ID, err))
	return err
}

// marksErrorMessage is the actionable text shown to the caller and logged.
func marksErrorMessage(run string, err error) string {
	return "读取 " + marksFile + " 失败：" + err.Error() + "；这个 run 的自动续跑已暂停，文件保持原样；" + runAttentionKind.RestoreHint(runFile(run, marksFile))
}

// runFile is the path of a run's file, for a recovery hint ("" when the
// run id is not a valid directory name).
func runFile(run, name string) string {
	dir, err := store.Dir(run)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, name)
}

// saveMarks persists the tracker's marks; e is locked.
func (e *agentRun) saveMarks() error {
	e.marks.SeenAt, e.marks.ResetAt = e.track.SeenAt, e.track.ResetAt
	return store.Write(e.manifest.ID, marksFile, e.marks)
}

// interrupt records evidence that nothing of run runs any more (its PTY
// exited, or the terminal's foreground process went back to the shell): the
// lead and its unfinished members become done(interrupted). The server calls
// it when ptyd reports either.
func (h *agentHub) interrupt(run string, at time.Time) error {
	e, err := h.entry(run)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := providers.MarkInterrupted(run, at); err != nil {
		return err
	}
	e.loadedAt = time.Time{} // reload on the next read
	return nil
}

// ptyExited records a run's PTY exit once.
func (h *agentHub) ptyExited(run string) {
	e, err := h.entry(run)
	if err != nil {
		return
	}
	e.mu.Lock()
	marked := e.marks.ExitMarked
	e.mu.Unlock()
	if marked || h.interrupt(run, time.Now()) != nil {
		return
	}
	e.mu.Lock()
	e.marks.ExitMarked = true
	_ = e.saveMarks()
	e.mu.Unlock()
}

// agentReset is POST /api/agents/{run}/reset, the card's 「重置状态」: the run
// shows done from now, earlier evidence (a stale question, a stuck working)
// no longer counts. It returns the run's team view.
func (s *Server) agentReset(w http.ResponseWriter, r *http.Request) {
	s.agentMark(w, r, true)
}

// agentSeen is POST /api/agents/{run}/seen: the user focused the run, which
// clears its unread mark.
func (s *Server) agentSeen(w http.ResponseWriter, r *http.Request) {
	s.agentMark(w, r, false)
}

func (s *Server) agentMark(w http.ResponseWriter, r *http.Request, reset bool) {
	var body struct {
		WaitingIDs []string `json:"waitingIDs"`
	}
	if !reset && r.ContentLength != 0 {
		if err := decode(r, 64<<10, &body); err != nil {
			fail(w, err)
			return
		}
	}
	run := r.PathValue("run")
	info, err := s.agentViewTerminal(run)
	if err != nil {
		// A run lost on another ptyd has no terminal here, but the user can
		// still look at it (the session library lists it, BG105-02).
		ws, lost := s.ends.lostRuns()[run]
		if !lost || reset {
			agentFail(w, err)
			return
		}
		info = ptyd.Info{WS: ws}
	}
	e, err := s.agents.entry(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	if !reset {
		if _, err := s.agents.team(run, info.ID); err != nil {
			agentFail(w, err)
			return
		}
	}
	e.mu.Lock()
	now := time.Now()
	if reset {
		e.track.Reset(now)
		e.marks.WaitingSeen = nil
		err = e.saveMarks()
	} else {
		e.track.Seen(now)
		// Only the identities the client actually viewed. A later question,
		// even one sharing the same timestamp, stays unseen on the next view.
		err = e.acknowledgeWaiting(body.WaitingIDs)
	}
	e.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	v, err := s.agents.teamDetail(run, info.ID)
	if err != nil {
		agentFail(w, err)
		return
	}
	s.agents.publish(newAgentEvent(run, info.WS, v))
	s.queue.kick(run)
	writeJSON(w, http.StatusOK, v)
}
