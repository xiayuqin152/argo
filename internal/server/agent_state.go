package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// agentMarks is a run's attention.json: when the user last saw and reset
// it, whether its PTY exit was already recorded as an interruption, the last
// 「续跑」 claim, and when the last automatic claim ran (v1.22 review).
type agentMarks struct {
	SeenAt time.Time `json:"seen_at,omitzero"`
	// statefile:discard-safe run-attention: 旧版本重写后已读提示可能再次显示；不会发送回答或改变任务状态。
	WaitingSeen []string  `json:"waiting_seen,omitempty"`
	ResetAt     time.Time `json:"reset_at,omitzero"`
	ExitMarked  bool      `json:"exit_marked,omitempty"`
	// statefile:discard-safe run-attention: an older reader may record the same exit again.
	ExitLaunch string      `json:"exit_launch,omitempty"`
	Resume     *resumeMark `json:"resume,omitempty"`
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
	var marks agentMarks
	err := store.Read(e.manifest.ID, marksFile, &marks)
	if err == nil {
		e.marks = marks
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

// saveMarks persists the tracker's marks; e is locked. A corrupt or unreadable
// attention.json is kept in place and never overwritten.
func (e *agentRun) saveMarks() error {
	if e.marksErr != nil {
		return errors.New(marksErrorMessage(e.manifest.ID, e.marksErr))
	}
	marks := e.marks
	marks.SeenAt, marks.ResetAt = e.track.SeenAt, e.track.ResetAt
	if err := store.Write(e.manifest.ID, marksFile, marks); err != nil {
		return err
	}
	e.marks = marks
	return nil
}

// interrupt records evidence that nothing of run runs any more (its PTY
// exited, or the terminal's foreground process went back to the shell): the
// lead and its unfinished members become done(interrupted). The server calls
// it when ptyd reports either.
func (h *agentHub) interrupt(run string, at time.Time) error {
	return h.interruptContext(context.Background(), run, at, nil)
}

// Record a PTY exit and its mark under one lock. An independent interruption
// (e.g. a foreground CLI returning to the shell) doesn't consume the exit mark.
func (h *agentHub) interruptContext(ctx context.Context, run string, at time.Time, exit *ptyd.Info) error {
	unlock, err := h.lockRunContext(ctx, run)
	if err != nil {
		return err
	}
	defer unlock()
	e, err := h.entryWithRunLock(run)
	if err != nil {
		return err
	}
	if err := e.mu.LockContext(ctx); err != nil {
		return err
	}
	defer e.mu.Unlock()
	if exit != nil {
		a := listedAgent(*exit)
		// Preserve read-only history when both the saved marker and
		// the dead terminal predate launch IDs. Do not mark a new exit.
		if e.marks.ExitMarked && e.marks.ExitLaunch == "" && len(exit.EndedAgent) == 0 &&
			a != nil && a.Launch == "" && matchesAgentTerminal(*exit, e.manifest) {
			return nil
		}
		if !a.matchesExit(*exit, e.manifest) {
			return errNoAgent
		}
		if e.marks.ExitMarked && e.marks.ExitLaunch == e.manifest.LaunchID {
			return nil
		}
	}
	if err := providers.MarkInterruptedContext(ctx, run, at); err != nil {
		return err
	}
	e.loadedAt = time.Time{} // reload on the next read
	if e.loading.Load() != nil {
		e.refreshAfterLoad = true
	}
	if exit != nil {
		e.marks.ExitMarked = true
		e.marks.ExitLaunch = e.manifest.LaunchID
		if e.marksErr != nil {
			return nil
		}
		return e.saveMarks()
	}
	return nil
}

func (h *agentHub) ptyExitedContext(ctx context.Context, run string, info ptyd.Info) error {
	if info.Alive && len(info.EndedAgent) == 0 {
		return nil
	}
	return h.interruptContext(ctx, run, time.Now(), &info)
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
	now := time.Now()
	var body struct {
		WaitingIDs     []string `json:"waitingIDs"`
		StateStartedAt string   `json:"stateStartedAt"`
	}
	if !reset && r.ContentLength != 0 {
		if err := decode(r, 64<<10, &body); err != nil {
			fail(w, err)
			return
		}
	}
	var clientStarted *time.Time
	if !reset {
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
	}
	run := r.PathValue("run")
	ctx := r.Context()
	info, err := s.agentViewTerminalContext(ctx, run)
	if ctx.Err() != nil {
		return
	}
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
	if err := s.agents.mark(ctx, run, info.ID, reset, body.WaitingIDs, clientStarted); err != nil {
		agentFail(w, err)
		return
	}
	ev := agentEvent{WS: info.WS}
	// The mark is committed. Publish its observation even if the client left.
	v, err := s.agents.teamDetailWithEvent(context.WithoutCancel(ctx), run, info.ID, &ev)
	if err != nil {
		agentFail(w, err)
		return
	}
	s.agents.publish(ev)
	s.queue.kick(run)
	if omitProcessImages(r) {
		v.Process = liteProcess(v.Process)
	}
	writeJSON(w, http.StatusOK, v)
}

// A slow view may outlive its cache entry. Save on the current entry, under
// the same lock that a replacement uses to load its marks.
func (h *agentHub) mark(ctx context.Context, run, terminal string, reset bool, ids []string, clientStarted ...*time.Time) error {
	seenAt := time.Now()
	var viewed teamView
	var launch agentLaunch
	if !reset {
		m, err := h.manifestContext(ctx, run)
		if err != nil {
			return err
		}
		launch = launchOf(m)
		viewed, _, err = h.teamWithEvent(ctx, run, terminal, nil, 0, false, nil)
		if err != nil {
			return err
		}
	}
	unlock, err := h.lockRunContext(ctx, run)
	if err != nil {
		return err
	}
	defer unlock()
	e, err := h.entryWithRunLock(run)
	if err != nil {
		return err
	}
	if err := e.mu.LockContext(ctx); err != nil {
		return err
	}
	defer e.mu.Unlock()
	prevTrack := e.track
	if reset {
		prevWaiting := e.marks.WaitingSeen
		e.track.Reset(time.Now())
		e.marks.WaitingSeen = nil
		if err := e.saveMarks(); err != nil {
			e.track = prevTrack
			e.marks.WaitingSeen = prevWaiting
			return err
		}
		return nil
	}
	if launchOf(e.manifest) != launch {
		return nil // the response will show the new launch, still unread
	}
	if seenAt.After(e.track.SeenAt) {
		target := seenAt
		var started *time.Time
		if len(clientStarted) > 0 {
			started = clientStarted[0]
		}
		// The client rendered stateStartedAt before this request. If the
		// server already shows a newer finished/failed turn, acknowledge only
		// up to the turn the client saw instead of swallowing the new one.
		if started != nil {
			client := *started
			if client.After(seenAt) {
				client = seenAt
			}
			if (viewed.View.State == state.Done || viewed.View.State == state.Error) && viewed.View.StateStartedAt.After(client) {
				target = client
			}
		}
		if target.After(e.track.SeenAt) {
			e.track.Seen(target)
		}
	}
	if e.waitingCurrent == nil {
		// A historical entry can be evicted during every long read. Use
		// the questions just observed until this entry has a newer view.
		e.waitingCurrent = waitingQuestionIDs(viewed)
	}
	beforeWaiting := e.marks.WaitingSeen
	nextWaiting, _ := waitingSeen(e.waitingCurrent, beforeWaiting, ids)
	if e.track.SeenAt.Equal(prevTrack.SeenAt) && slices.Equal(nextWaiting, beforeWaiting) {
		// Nothing about the persisted marks changed; avoid rewriting and
		// fsyncing attention.json for every repeated /seen.
		return nil
	}
	e.marks.WaitingSeen = nextWaiting
	if err := e.saveMarks(); err != nil {
		e.track = prevTrack
		e.marks.WaitingSeen = beforeWaiting
		return err
	}
	return nil
}
