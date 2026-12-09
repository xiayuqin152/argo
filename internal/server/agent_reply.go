package server

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

var errStaleQuestion = errors.New("这个问题已结束、已提交回复或已被新的问题替代；回复未发送，请保留文本并查看当前问题")

// POST /api/agents/{run}/reply answers one exact waiting question. Unlike
// ordinary /queue, it never queues or becomes a later prompt. The native
// record is reloaded under the same cross-process lock used by loomd hook;
// that lock and the run mutex cover validation, the claim and the PTY write.
func (s *Server) replyToQuestion(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Terminal   string `json:"terminal"`
		Agent      string `json:"agent"`
		QuestionID string `json:"questionID"`
		Text       string `json:"text"`
	}
	if err := decode(r, 256<<10, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	text, err := messageText(body.Terminal, body.Text)
	if err != nil {
		fail(w, markNotSent(err))
		return
	}
	if body.QuestionID == "" {
		writeError(w, http.StatusConflict, markNotSent(errStaleQuestion))
		return
	}
	run := r.PathValue("run")
	info, err := s.agentTerminal(run)
	if err != nil {
		agentFail(w, markNotSent(err))
		return
	}
	if info.ID != body.Terminal || !info.Alive {
		writeError(w, http.StatusConflict, markNotSent(errStaleQuestion))
		return
	}
	defer s.lockSubmit(body.Terminal)()
	if s.isAdopting(body.Terminal) {
		writeError(w, http.StatusConflict, markNotSent(errStaleQuestion))
		return
	}
	info, err = s.agentTerminal(run)
	if err != nil {
		if errors.Is(err, errNoAgent) {
			writeError(w, http.StatusConflict, markNotSent(errStaleQuestion))
			return
		}
		agentFail(w, markNotSent(err))
		return
	}
	if info.ID != body.Terminal || !info.Alive {
		writeError(w, http.StatusConflict, markNotSent(errStaleQuestion))
		return
	}
	e, err := s.agents.entry(run)
	if err != nil {
		agentFail(w, markNotSent(err))
		return
	}
	if !e.loaded() {
		s.agents.readAll(e)
		select {
		case <-e.ready:
		case <-r.Context().Done():
			fail(w, markNotSent(r.Context().Err()))
			return
		}
	}
	wrote := false
	for attempt := range 4 {
		var needRebuild bool
		var rebuildManifest model.Manifest
		e.mu.Lock()
		err = store.WithRunLock(run, func() error {
			if now, gerr := s.PTY.Get(info.ID); gerr == nil {
				if !now.Alive || AgentRunOf(now) != run {
					return errStaleQuestion
				}
				info = now
			} else if ptyd.NotFound(gerr) {
				return errStaleQuestion
			}
			// Bypass both the polling cache and debounced view. An earlier GET
			// or Mac snapshot is never authority to answer a waiting question.
			now := time.Now()
			if snap, ok := e.loader.Refresh(e.manifest); ok {
				e.snap, e.metadata, e.loadedAt = snap, e.loader.TaskMetadata(), now
			} else if attempt < 3 {
				needRebuild = true
				rebuildManifest = e.manifest
				return nil
			} else {
				e.snap, e.metadata, e.loadedAt = e.loader.Load(e.manifest), e.loader.TaskMetadata(), now
			}
			// Run-level refusals come before the display state: a key typed in
			// the terminal must not hide a permission dialog (BG1-03).
			if err := remoteRefusal(e.manifest, e.snap, e.track.ResetAt, nil); err != nil {
				return err
			}
			answeredAt := s.agents.permissionAnsweredAt(info.ID, info.InputAt, false) // under e.mu: never wait
			current := answeredPermissions(e.snap, answeredAt, s.agents.permissionDialogOpen(e, info.ID, answeredAt, 0))
			raw := state.Of(current, e.track.ResetAt, time.Now())
			if raw.State != state.Waiting || raw.Interrupted {
				return errStaleQuestion
			}
			base, k := splitItemID(body.QuestionID)
			var matched *model.Ask
			for _, a := range e.snap.Agents {
				if a.Ask == nil || a.Status.Ended() || !a.Ask.At.After(e.track.ResetAt) {
					continue
				}
				member := a.ID
				if a.ParentID == "" {
					member = ""
				}
				if member == body.Agent && questionIdentity(e.manifest, a) == base {
					matched = a.Ask
				}
			}
			if matched == nil {
				return errStaleQuestion
			}
			// Keep only the latest claim for each member. The native question
			// can stay visible until its next hook arrives; a second client or
			// serve restart must not submit it again during that interval.
			claims := map[string]string{}
			if err := store.Read(run, "question-replies.json", &claims); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			// Several questions: only the one the screen shows takes an answer,
			// after a fresh read (BG158-01). The claim then is that question and
			// the terminal's input time after Argo's keys: the same question
			// again with no input since is a second click before the dialog
			// repainted; after the user typed in the terminal it may be answered
			// again (they went back to it).
			claim := body.QuestionID
			target, submit := matched, false
			if n := len(matched.Items); n > 1 {
				if k < 0 || k >= n {
					return errStaleQuestion
				}
				pos, ok := s.dialogPosition(info.ID, e.manifest.Profile.Engine, matched.Items)
				if err := positionRefusal(pos, ok, k); err != nil {
					return err
				}
				now, err := s.PTY.Get(info.ID)
				if err != nil {
					return err
				}
				// A claim without its input time (that read failed) also stands.
				if c := claims[body.Agent]; c == claim || c == claim+"@"+now.InputAt.UTC().Format(time.RFC3339Nano) {
					return errStaleQuestion
				}
				target, submit = itemAsk(matched, k), submitsAfter(e.manifest.Profile.Engine, pos, k, n)
			} else if claims[body.Agent] == claim {
				return errStaleQuestion
			} else if k != 0 {
				return errStaleQuestion
			} else if engine := e.manifest.Profile.Engine; (engine == "claude" || engine == "codex") && info.InputAt.After(matched.At) {
				screen, serr := askScreen(s, info.ID)
				if serr != nil || !(providers.DialogShown(engine, screen.Lines) || (engine == "claude" && providers.ClaudePermissionShown(screen.Lines))) {
					return errStaleQuestion
				}
			}
			if err := remoteRefusal(e.manifest, e.snap, e.track.ResetAt, target); err != nil {
				return err
			}
			keys, err := answerKeys(e.manifest.Profile.Engine, target, text)
			if err != nil {
				return err
			}
			if submit {
				keys = append(keys, '1')
			}
			if err := r.Context().Err(); err != nil {
				return err
			}
			claims[body.Agent] = claim
			wrote = true
			if err := store.Write(run, "question-replies.json", claims); err != nil {
				return err
			}
			// Claim before writing: an uncertain/partial PTY failure retains
			// the reply on the Mac and requires checking the terminal, never
			// an automatic retry that could answer the next question.
			if err := s.writeAgentInput(info, keys, true); err != nil {
				return err
			}
			if len(matched.Items) > 1 {
				// Bind the claim to the input time these keys left.
				if now, err := s.PTY.Get(info.ID); err == nil {
					claims[body.Agent] = claim + "@" + now.InputAt.UTC().Format(time.RFC3339Nano)
					if err := store.Write(run, "question-replies.json", claims); err != nil {
						return err
					}
				}
			}
			// Only a successful PTY write acknowledges this exact question.
			// A retained dedupe claim after a partial/failed write is not a reply.
			if !slices.Contains(e.waitingCurrent, body.QuestionID) {
				e.waitingCurrent = append(e.waitingCurrent, body.QuestionID)
			}
			return e.acknowledgeWaiting([]string{body.QuestionID})
		})
		e.mu.Unlock()
		if !needRebuild || err != nil {
			break
		}
		if rerr := r.Context().Err(); rerr != nil {
			err = rerr
			break
		}
		s.agents.rebuildEntry(e, rebuildManifest)
	}
	if err != nil {
		if wrote {
			err = markMaybeSent(err)
		} else {
			err = markNotSent(err)
		}
	}
	var refused terminalOnly
	if errors.As(err, &refused) {
		writeError(w, refused.status, err)
	} else if errors.Is(err, errStaleQuestion) {
		writeError(w, http.StatusConflict, err)
	} else if err != nil {
		fail(w, err)
	} else {
		s.WakeAgents()
		writeJSON(w, http.StatusOK, map[string]string{"id": body.QuestionID, "status": "sent"})
	}
}

// The two stages of a quick command, worded for a dialog that kept the
// write back (dialogRefusal).
var (
	errAgentWaiting      = errors.New("Agent 正在等你确认或回答，常用命令没有发送；请先在终端里处理")
	errAgentWaitingEnter = errors.New("已填进输入框，回车没有按：Agent 弹出了对话框；请在终端里处理")
)

// refusal is a submit Loom did not write, with the reason the user reads;
// it is errors.Is the stage it stopped at (errAgentWaiting before the paste,
// errAgentWaitingEnter before the Enter). dialog: a dialog of the CLI was
// seen (native record or screen), the page's 「dialog」 codes (FT142-02);
// any other refusal is 「guard」 (BG205-01).
type refusal struct {
	msg    string
	stage  error
	dialog bool
	code   string
}

func (r refusal) Error() string { return r.msg }
func (r refusal) Unwrap() error { return r.stage }

// dialogRefusal is a write a dialog kept back, in the stage's words.
func dialogRefusal(stage error) refusal {
	return refusal{msg: stage.Error(), stage: stage, dialog: true}
}

// guardRefusal is a write kept back for why, not a dialog.
func guardRefusal(stage error, why string) refusal {
	if stage == errAgentWaitingEnter {
		return refusal{msg: "已填进输入框，回车没有按：" + why + "；请在终端里查看", stage: stage}
	}
	return refusal{msg: why + "，常用命令没有发送；请先在终端里看一下", stage: stage}
}

// codedRefusal is a guardRefusal that carries an explicit machine code
// (such as "session_changed" or "terminal_exited") instead of generic "guard".
func codedRefusal(stage error, code, why string) refusal {
	r := guardRefusal(stage, why)
	r.code = code
	return r
}

// writeUnlessWaiting runs write unless run waits on a permission prompt or a
// question: typed text or an Enter would answer it (D69, BG12-01). Like
// replyToQuestion, the native record is reloaded under the hook's run lock,
// which also covers the write. inputAt is the terminal's last input before
// this send, so only an earlier answer typed in the terminal closes a
// permission prompt. → waiting when it waits.
func (s *Server) writeUnlessWaiting(run, terminal string, inputAt time.Time, waiting error, write func() error) error {
	e, err := s.agents.entry(run)
	if err != nil {
		return err
	}
	if !e.loaded() {
		s.agents.readAll(e)
		<-e.ready
	}
	for attempt := range 4 {
		var needRebuild bool
		var rebuildManifest model.Manifest
		e.mu.Lock()
		err := store.WithRunLock(run, func() error {
			now := time.Now()
			if snap, ok := e.loader.Refresh(e.manifest); ok {
				e.snap, e.metadata, e.loadedAt = snap, e.loader.TaskMetadata(), now
			} else if attempt < 3 {
				needRebuild = true
				rebuildManifest = e.manifest
				return nil
			} else {
				e.snap, e.metadata, e.loadedAt = e.loader.Load(e.manifest), e.loader.TaskMetadata(), now
			}
			// A key on a permission dialog answers nothing until the dialog left
			// the screen (BG86-01).
			answeredAt := s.agents.permissionAnsweredAt(terminal, inputAt, false) // under e.mu: never wait
			open := s.agents.permissionDialogOpen(e, terminal, answeredAt, 0)
			snap := answeredPermissions(e.snap, answeredAt, open)
			if e.manifest.Profile.Engine == "claude" && terminal != "" && hasWaitingAsk(snap) && hasStaleIdlePromptAsk(snap) {
				if s.agents.idlePromptCleanLocked(e, terminal, snap.IdlePromptAt, 0) {
					snap = clearIdlePromptAsks(snap, snap.IdlePromptAt)
				}
			}
			if state.Of(snap, e.track.ResetAt, time.Now()).State == state.Waiting {
				return waiting
			}
			return write()
		})
		e.mu.Unlock()
		if !needRebuild || err != nil {
			return err
		}
		s.agents.rebuildEntry(e, rebuildManifest)
	}
	return nil
}

// noHookCLI is a CLI without hooks a submit types into, run or typed by
// hand: it has no native record of its dialogs, so its screen decides
// (BG32-01, BG57-02). byHand marks a CLI the user typed into a plain
// terminal (no run).
type noHookCLI struct {
	kind, name, engine string
	byHand             bool
	managed            *ptyd.Info // original managed launch; nil for a hand-started CLI
}

// writeNoHook writes data into c's terminal id with the queue's checks: the
// paste only at its recognised empty input box, the Enter only while draft is
// still in it. The caller holds lockSubmit(id) across both writes.
//
// A hand-typed CLI whose box Loom cannot read gets the paste, never the
// Enter (BG57-02): its approval dialog would take the Enter, the user presses
// it in the terminal. Its run is refused outright (noHookWait).
func (s *Server) writeNoHook(c noHookCLI, id string, data []byte, user bool, stage error, draft string, allowDraft bool) error {
	write := func() error {
		if c.managed != nil {
			return s.writeAgentInput(*c.managed, data, user)
		}
		return s.PTY.InputOrigin(id, data, user)
	}
	if c.byHand && c.kind == "" {
		// An input box Loom cannot read still gets nothing while a dialog it
		// can read is on screen (D69, BG196-02).
		if stage != errAgentWaitingEnter && s.dialogOnScreen(id, c.engine) {
			return refusal{msg: fmt.Sprintf("%s 的画面上有对话框，%s", c.name, stageText(stage)), stage: stage, dialog: true}
		}
		if stage == errAgentWaitingEnter {
			return refusal{msg: fmt.Sprintf("已粘贴到 %s，Argo 认不出它的输入框，回车没有发送；请在终端里确认后自己按回车", c.name), stage: stage}
		}
		return write()
	}
	why := ""
	if stage == errAgentWaitingEnter {
		why = s.noHookEnterWait(c.kind, c.name, id, draft)
	} else {
		why = s.noHookWaitFor(c.kind, c.name, id, true, allowDraft)
	}
	if why != "" {
		return refusal{msg: why + "，" + stageText(stage), stage: stage, dialog: s.noHookDialog(c, id)}
	}
	return write()
}

// writeNoHookFollowup writes an additional paste part (subsequent image or text
// after an earlier image paste) into a no-hook CLI while preserving post-paste
// refusal semantics (errAgentWaitingEnter omits notSent).
func (s *Server) writeNoHookFollowup(c noHookCLI, id string, data []byte, user bool) error {
	write := func() error {
		if c.managed != nil {
			return s.writeAgentInput(*c.managed, data, user)
		}
		return s.PTY.InputOrigin(id, data, user)
	}
	if c.byHand && c.kind == "" {
		if s.dialogOnScreen(id, c.engine) {
			return refusal{msg: fmt.Sprintf("%s 的画面上有对话框，%s", c.name, stageText(errAgentWaitingEnter)), stage: errAgentWaitingEnter, dialog: true}
		}
		return write()
	}
	if why := s.noHookWaitFor(c.kind, c.name, id, true, true); why != "" {
		return refusal{msg: why + "，" + stageText(errAgentWaitingEnter), stage: errAgentWaitingEnter, dialog: s.noHookDialog(c, id)}
	}
	return write()
}

// noHookDialog reports what kept c's write back was a dialog on its screen
// (its own recogniser or any CLI's dialog shape), not an unread screen or a
// box Loom does not see: only then is it the page's 「dialog」 (BG205-01).
func (s *Server) noHookDialog(c noHookCLI, id string) bool {
	screen, err := resumeScreen(s, id)
	return err == nil && (providers.ComposerBlocked(c.kind, screen.Lines) || providers.DialogShown(c.engine, screen.Lines))
}

// submitLock serialises Loom's submits into one terminal, from the paste to
// its Enter. waiters counts the submits that hold the mutex or are waiting for
// it; closed marks a terminal that has been deleted. A terminal id is never
// reused, so an entry only disappears once its terminal is closed and the
// last submit has released it. That keeps the same mutex for every submit
// that overlaps a close (the paste→Enter ordering a replacement lock would
// break) and stops a closed terminal from leaving the mutex behind.
type submitLock struct {
	mu      sync.Mutex
	waiters int
	closed  bool
	// compact is the bounded, memory-only pending submission for this terminal.
	// It is protected by Server.submitMu, not by mu.
	compact *compactPending
}

func (s *Server) acquireSubmitLock(id string, l *submitLock) func() {
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		s.submitMu.Lock()
		l.waiters--
		if l.closed && l.waiters == 0 && s.submitLocks[id] == l {
			delete(s.submitLocks, id)
		}
		s.submitMu.Unlock()
	}
}

// lockSubmit serialises Loom's submits into terminal id, from the paste to
// its Enter: the queue and a page submit that both find the empty box must
// not paste into each other's draft (BG57-02), nor a submit into a takeover's
// /exit (BG138-01). Taken with no run lock held: queued writes take q.mu
// before this lock, and managed desktop submits take e.mu under it to
// recheck native waiting state. Never wait for q.mu or submit under e.mu.
func (s *Server) lockSubmit(id string) func() {
	for {
		s.submitMu.Lock()
		if l := s.submitLocks[id]; l != nil {
			if l.closed {
				s.submitMu.Unlock()
				return func() {}
			}
			l.waiters++
			s.submitMu.Unlock()
			return s.acquireSubmitLock(id, l)
		}
		pty := s.PTY
		if pty == nil {
			s.submitMu.Unlock()
			return func() {}
		}
		gen := s.submitDropGen
		s.submitMu.Unlock()

		// Other Get errors retain the old locking behaviour; only a definitive
		// not-found answer gets no entry.
		if _, err := pty.Get(id); ptyd.NotFound(err) {
			return func() {}
		}

		s.submitMu.Lock()
		if l := s.submitLocks[id]; l != nil {
			if l.closed {
				s.submitMu.Unlock()
				return func() {}
			}
			l.waiters++
			s.submitMu.Unlock()
			return s.acquireSubmitLock(id, l)
		}
		if s.submitDropGen != gen {
			s.submitMu.Unlock()
			continue
		}
		if s.submitLocks == nil {
			s.submitLocks = map[string]*submitLock{}
		}
		l := &submitLock{waiters: 1}
		s.submitLocks[id] = l
		s.submitMu.Unlock()
		return s.acquireSubmitLock(id, l)
	}
}

// dropSubmitLock marks terminal id's lock as belonging to a closed terminal
// and removes it when no submit holds or waits for it. With a submit in
// flight the entry stays (its id is never reused, so it is not recreated);
// the last release then removes it.
func (s *Server) dropSubmitLock(id string) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	s.submitDropGen++
	l := s.submitLocks[id]
	if l == nil {
		return
	}
	l.closed = true
	if l.waiters == 0 {
		delete(s.submitLocks, id)
	}
}

// setAdopting marks terminal id as being taken over (on) or not; submits
// into it are refused meanwhile (BG138-01).
func (s *Server) setAdopting(id string, on bool) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	if !on {
		delete(s.adopting, id)
		return
	}
	if s.adopting == nil {
		s.adopting = map[string]bool{}
	}
	s.adopting[id] = true
}

func (s *Server) isAdopting(id string) bool {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	return s.adopting[id]
}

// stageText says what was not sent.
func stageText(stage error) string {
	if stage == errAgentWaitingEnter {
		return "回车没有发送；请在终端里查看"
	}
	return "常用命令没有发送；请先在终端里处理"
}

// profileName is how the hints name a profile's CLI.
func profileName(p model.Profile) string {
	if p.Name != "" {
		return p.Name
	}
	return p.Command
}

func messageText(terminal, text string) (string, error) {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	if terminal == "" || strings.TrimSpace(text) == "" || len(text) > 64<<10 || !utf8.ValidString(text) || strings.ContainsFunc(text, func(c rune) bool { return c != '\n' && c != '\t' && unicode.IsControl(c) }) {
		return "", invalid("回复需要 terminal 和非空文本（最多 64 KiB，不含终端控制字符）")
	}
	return text, nil
}

// runProfile is run's profile, read under its entry lock and released.
func (s *Server) runProfile(run string) (model.Profile, error) {
	e, err := s.agents.entry(run)
	if err != nil {
		return model.Profile{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.manifest.Profile, nil
}
