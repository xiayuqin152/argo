package server

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

// autoResumeCooldown is the per-run automatic claim interval. It applies
// across error identities: a persistent 429/503 that produces one StopFailure
// after another must not turn automatic continuation into a prompt loop. A
// manual click ignores it.
const autoResumeCooldown = time.Minute

// autoResumeLimit is how many consecutive automatic 「继续」 attempts a run may
// make without its turn settling. A persistent failure keeps producing new
// error identities (each StopFailure has a new timestamp), so neither the
// per-error mark nor the cooldown can stop it; the consecutive counter can.
// The counter resets when the continued turn finishes, asks the user, or makes
// progress (settleAutoResume).
const autoResumeLimit = 3

// autoResumeWait is the cooldown used by decisions; tests shorten it.
var autoResumeWait = autoResumeCooldown

// resumeClaim is POST /api/agents/{run}/resume. Error is the identity the
// client saw (errorAt); an empty value means "whatever is current".
type resumeClaim struct {
	Auto  bool   `json:"auto,omitempty"`
	Error string `json:"error,omitempty"`
	// Only loomd's own engine follows the global switch. An explicit
	// /resume request retains its own automatic safety checks (Auto).
	daemon bool
}

// resumeResult is the claim outcome. Sent reports that loomd wrote 「继续」;
// reason is ok, duplicate, cooldown, not-error, stale, exited or failed.
type resumeResult struct {
	Sent         bool   `json:"sent"`
	Reason       string `json:"reason"`
	Error        string `json:"error,omitempty"`
	RetryAfterMS int64  `json:"retryAfterMs,omitempty"`
	Message      string `json:"message,omitempty"`
}

// resumeDecision decides whether a claim writes to the PTY. It is pure so
// the per-error consumption and per-run automatic cooldown are testable apart
// from the PTY.
type resumeDecision struct {
	send       bool
	reason     string
	retryAfter time.Duration
}

// decideResume applies the automatic rules, then the once-per-error rule:
//   - duplicate: this exact error was already delivered (Sent true);
//   - quota: the account's usage quota is exhausted; only a reset can help, so
//     automatic 「继续」 does nothing and the page shows 「额度用尽」. Once a
//     known reset time has passed (resetsAt), the error is continued like an
//     upstream one — once, by the per-error rule; retryAfter says how long
//     until then;
//   - not-upstream: the error needs the user (authentication, billing, an
//     invalid request, an output limit …);
//   - limit: three consecutive automatic attempts did not settle the run;
//   - cooldown: an automatic claim ran less than the cooldown ago, for this
//     error or any earlier one (autoAt is run-scoped).
//
// A manual claim skips every automatic rule. A failed automatic write leaves
// Sent false so a later claim can retry after the cooldown.
func decideResume(m *resumeMark, upstream, quota bool, resetsAt time.Time, autoCount int, autoAt time.Time, identity string, now time.Time, auto bool) resumeDecision {
	if m != nil && m.Error == identity && m.Sent {
		return resumeDecision{reason: "duplicate"}
	}
	if auto {
		switch {
		case quota && resetsAt.IsZero():
			return resumeDecision{reason: "quota"}
		case quota && now.Before(resetsAt):
			return resumeDecision{reason: "quota", retryAfter: resetsAt.Sub(now)}
		case !quota && !upstream:
			return resumeDecision{reason: "not-upstream"}
		}
		// A quota past its reset takes the same checks as an upstream error.
		if autoCount >= autoResumeLimit {
			return resumeDecision{reason: "limit"}
		}
		if !autoAt.IsZero() {
			if wait := autoResumeWait - now.Sub(autoAt); wait > 0 {
				return resumeDecision{reason: "cooldown", retryAfter: wait}
			}
		}
	}
	return resumeDecision{send: true}
}

// Automatic continuation uses the same refusal for page and CLI drafts.
const managedAutomaticInputUnavailable = "输入框里有内容或不在空闲状态，没有自动续跑"

// heldContinue is why an automatic 「继续」 was not typed (BG79-01).
const heldContinue = "Agent 被打断后在等你，没有自动续跑"

// The terminal lookup and screen are replaceable in tests.
var resumeTerminal = (*Server).agentViewTerminal
var resumeScreen = func(s *Server, id string) (ptyd.Screen, error) { return s.PTY.Screen(id) }

// repaintTerminal sends a non-destructive same-size SIGWINCH to a live terminal,
// replaceable in tests.
var repaintTerminal = func(s *Server, id string) error {
	if s == nil || s.PTY == nil {
		return nil
	}
	return s.PTY.Repaint(id)
}

var (
	repaintSettleMax = 200 * time.Millisecond
	repaintCooldown  = time.Second
)

func screenNeedsRepaint(engine string, sc ptyd.Screen) bool {
	if engine != "claude" && engine != "codex" {
		return false
	}
	allBlank := true
	for _, line := range sc.Lines {
		if strings.TrimSpace(line) != "" {
			allBlank = false
			break
		}
	}
	return allBlank || !providers.HasPromptRow(engine, sc.Lines)
}

func screensEqual(a, b ptyd.Screen) bool {
	return a.Cols == b.Cols && a.Rows == b.Rows &&
		a.CursorX == b.CursorX && a.CursorY == b.CursorY &&
		a.CursorHidden == b.CursorHidden &&
		slices.Equal(a.Lines, b.Lines) &&
		slices.Equal(a.DimRows, b.DimRows)
}

// repaintAndRescreen triggers at most one rate-limited non-destructive SIGWINCH
// repaint on a live, unblocked terminal and polls resumeScreen until the screen
// changes (plus one short settle tick) or repaintSettleMax elapses.
func (s *Server) repaintAndRescreen(id string, before ptyd.Screen) (ptyd.Screen, bool) {
	if s == nil || s.PTY == nil || id == "" {
		return before, false
	}
	info, err := s.PTY.Get(id)
	if err != nil || !info.Alive || info.AwaitingViewer || info.StartupTrust == ptyd.TrustPending {
		return before, false
	}
	if !s.terminalObservations.tryClaimRepaintScreen(id, before, time.Now(), repaintCooldown) {
		return before, false
	}
	if err := repaintTerminal(s, id); err != nil {
		return before, false
	}
	sleepStep := func(d time.Duration) bool {
		if d <= 0 {
			return true
		}
		if s.ctx == nil {
			time.Sleep(d)
			return true
		}
		return s.sleep(d)
	}
	deadline := time.Now().Add(repaintSettleMax)
	fresh := before
	for {
		step := 25 * time.Millisecond
		if rem := time.Until(deadline); rem < step {
			step = rem
		}
		if step > 0 && !sleepStep(step) {
			s.terminalObservations.noteRepaintScreen(id, fresh)
			return fresh, !screensEqual(fresh, before)
		}
		sc, serr := resumeScreen(s, id)
		if serr == nil {
			fresh = sc
			if !screensEqual(sc, before) {
				if rem := time.Until(deadline); rem > 0 {
					if sleepStep(min(25*time.Millisecond, rem)) {
						if sc2, serr2 := resumeScreen(s, id); serr2 == nil {
							fresh = sc2
						}
					}
				}
				s.terminalObservations.noteLiveScreen(id, fresh)
				s.terminalObservations.noteRepaintScreen(id, fresh)
				return fresh, true
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
	}
	s.terminalObservations.noteLiveScreen(id, fresh)
	s.terminalObservations.noteRepaintScreen(id, fresh)
	return fresh, true
}

// composerIdle reports that the run's CLI is at an empty prompt, so 「继续」
// would be a new instruction and not part of a draft or an answer.
func (s *Server) composerIdle(id string, p model.Profile) bool {
	kind := providers.ComposerKind(p)
	if kind == "" {
		return false
	}
	screen, err := resumeScreen(s, id)
	if err != nil {
		return false
	}
	if kind != "claude" && kind != "codex" {
		return providers.ComposerIdle(kind, screen.Lines, screen.CursorX, screen.CursorY)
	}
	if screenNeedsRepaint(kind, screen) {
		if fresh, ok := s.repaintAndRescreen(id, screen); ok {
			screen = fresh
		}
	}
	if providers.DialogShown(kind, screen.Lines) || (kind == "claude" && providers.ClaudePermissionShown(screen.Lines)) {
		return false
	}
	// Pass -1 in addition to CursorY because ComposerRunning returns false early
	// whenever 0 <= y < prompt, which would otherwise miss running banners when
	// the CLI parks its cursor at (0,0) above the input box. Also check
	// ComposerBusy so active turns with >=2 output/blank/bordered rows between
	// the interrupt spinner and input box, or borderless Codex workflow/progress
	// footers, never fall through to ClaudeInputBoxEmptyWithDim /
	// CodexInputBoxEmptyWithDim.
	if providers.ComposerRunning(kind, screen.Lines, screen.CursorY) ||
		providers.ComposerRunning(kind, screen.Lines, -1) ||
		providers.ComposerBusy(kind, screen.Lines) {
		return false
	}
	if providers.ComposerIdle(kind, screen.Lines, screen.CursorX, screen.CursorY) {
		return true
	}
	if kind == "claude" {
		return providers.ClaudeInputBoxEmptyWithDim(screen.Lines, screen.DimRows)
	}
	return providers.CodexInputBoxEmptyWithDim(screen.Lines, screen.DimRows)
}

// resumeDeliver writes the resume sentence: the delivery path every message
// takes (paste, then Enter as a second write, ED-1), which writes nothing
// while a dialog is on screen (D69, BG196-01). An automatic one (auto) gives
// way to the user's own messages (AG-04, DeliverOptions.UserFirst).
// Replaceable in tests to exercise a failed write without a broken ptyd.
var resumeDeliver = func(s *Server, run, text string, auto bool) (DeliverResult, error) {
	return s.Deliver(run, text, DeliverOptions{Submit: true, Source: "resume", When: "now", UserFirst: auto})
}

// errResumeQueued is a resume Deliver kept in the run's queue instead of
// writing it (a failed native Codex call): not delivered, not consumed.
var errResumeQueued = errors.New("续跑没有写入，已留在排队消息里")

// A phone Stop can land while the terminal is being checked. Read the
// appended records before an automatic claim drains the queue or types.
func (h *agentHub) stoppedDuringResume(e *agentRun) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.manifest.Profile.Engine != "claude" {
		return false
	}
	h.refreshFreshLocked(e)
	return e.snap.Agents[0].AutoContinueHeld
}

// autoContinue types one automatic prompt (FT50-01) with write. The record
// goes first, so the CLI's user turn for it can never be read without it and
// is not shown as the user's own words; a failed write removes it again.
// When the record cannot be written nothing is typed.
func (s *Server) autoContinue(run string, in model.AutoInput, write func() error) error {
	if err := store.AppendAutoInput(run, in); err != nil {
		return fmt.Errorf("续跑记录未能写入，没有发送：%w", err)
	}
	err := write()
	if err != nil {
		if rmErr := store.RemoveAutoInput(run, in.At); rmErr != nil {
			log.Printf("auto input record %s: %v", run, rmErr)
		}
	}
	return err
}

// agentResume is POST /api/agents/{run}/resume, the button's and the
// command's 「续跑」 (v1.22); claimResume decides and writes.
func (s *Server) agentResume(w http.ResponseWriter, r *http.Request) {
	var body resumeClaim
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	res, err := s.claimResume(r.PathValue("run"), body)
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// claimResume is the single decider and writer for 「续跑」: the button,
// loomd's own automatic resume (FT154-01, continueEngine.handleError) and
// any client claim through it, so two of them cannot both write for one
// error. Per-error delivery is keyed by the lead's failure timestamp; the
// automatic cooldown is keyed by the run and survives a new error identity.
// Both live in the run's attention.json. A write that did not happen is not
// consumed, so it can be retried after the cooldown.
func (s *Server) claimResume(run string, body resumeClaim) (resumeResult, error) {
	info, err := resumeTerminal(s, run)
	if err != nil {
		return resumeResult{}, err
	}
	if !info.Alive || endedAgentOf(info) != nil {
		return resumeResult{Reason: "exited", Message: "终端已退出"}, nil
	}
	e, err := s.agents.load(run)
	if err != nil {
		return resumeResult{}, err
	}
	// An automatic claim must not run on an unreadable attention.json: the
	// per-error mark and the run cooldown would silently restart from zero,
	// turning a persistent upstream failure into a prompt loop. Refuse and say
	// why; a manual click is the user's own act and still goes through.
	if body.Auto && e.marksErr != nil {
		msg := marksErrorMessage(e.manifest.ID, e.marksErr)
		e.mu.Unlock()
		return resumeResult{Reason: "failed", Message: msg}, nil
	}
	// Read the run's files now: the error the client saw must still be the
	// current one, not a snapshot from before a newer StopFailure.
	now := s.agents.refreshFreshLocked(e)
	if body.Auto && e.marksErr != nil {
		msg := marksErrorMessage(e.manifest.ID, e.marksErr)
		e.mu.Unlock()
		return resumeResult{Reason: "failed", Message: msg}, nil
	}
	result := state.Of(e.snap, e.track.ResetAt, now)
	if result.State != state.Error {
		e.mu.Unlock()
		return resumeResult{Reason: "not-error", Message: "现在不是出错状态"}, nil
	}
	identity := result.At.UTC()
	id := identity.Format(time.RFC3339Nano)
	if body.Error != "" && !sameError(body.Error, identity) {
		e.mu.Unlock()
		return resumeResult{Reason: "stale", Error: id, Message: "错误已经变化"}, nil
	}
	if e.resuming {
		e.mu.Unlock()
		return resumeResult{Reason: "duplicate", Error: id}, nil
	}
	if body.Auto && e.snap.Agents[0].AutoContinueHeld {
		e.mu.Unlock()
		return resumeResult{Reason: "held", Error: id, Message: heldContinue}, nil
	}
	if d := decideResume(e.marks.Resume, result.Upstream, result.Quota, result.ResetsAt, e.marks.AutoResumeCount, e.marks.AutoResumeAt, id, now, body.Auto); !d.send {
		e.mu.Unlock()
		msg := ""
		switch d.reason {
		case "quota":
			msg = "额度用尽，额度重置前不会自动续跑"
			if !result.ResetsAt.IsZero() {
				msg = fmt.Sprintf("额度用尽，%s 重置后自动续跑一次", s.userClock(result.ResetsAt, now))
			}
		case "not-upstream":
			msg = "这个错误需要你处理，不会自动续跑"
		case "limit":
			msg = fmt.Sprintf("已连续自动续跑 %d 次仍失败，已停止，请手动处理", autoResumeLimit)
		}
		return resumeResult{Reason: d.reason, Error: id, RetryAfterMS: d.retryAfter.Milliseconds(), Message: msg}, nil
	}
	profile := e.manifest.Profile
	session := providers.BindExplicit(e.manifest).SessionID
	rev := shortRevision(e.snap.Revision)
	var text string
	if len(e.snap.Agents) > 0 {
		text, _ = leadError(e.snap.Agents[0])
	}
	// Keep one owner for this error while inspecting/draining the queue.
	// Never wait for the queue or terminal submit lock with e.mu held:
	// a desktop submit takes the run lock to recheck native waiting state.
	e.resuming = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.resuming = false
		e.mu.Unlock()
	}()
	// An automatic 「续跑」 types into the CLI unasked: only into an empty
	// prompt. Otherwise nothing is written and the user is told (the claim
	// is not consumed, a manual click still works).
	if body.Auto {
		// Before reading the screen: a run 「打断」 stopped is not continued (BG79-01).
		held, err := s.queue.held(run)
		if err != nil {
			return resumeResult{Reason: "failed", Error: id, Message: heldUnknown(err)}, nil
		}
		if held {
			return resumeResult{Reason: "held", Error: id, Message: heldContinue}, nil
		}
		if s.pageDraftHold(info.ID) != "" || !s.composerIdle(info.ID, profile) {
			return resumeResult{Reason: "needs-you", Error: id, Message: managedAutomaticInputUnavailable}, nil
		}
		if s.agents.stoppedDuringResume(e) {
			return resumeResult{Reason: "held", Error: id, Message: heldContinue}, nil
		}
	}
	if body.daemon {
		// The terminal, transcript and screen reads above may have waited
		// while the user switched off. Check again before either write path
		// (the queued messages or the resume sentence), and keep that check
		// ordered with settings updates through the completed write.
		s.continues.errorClaims.RLock()
		defer s.continues.errorClaims.RUnlock()
		settings, err := s.continues.settingsSnapshot()
		if err != nil {
			return resumeResult{}, err
		}
		if !settings.Errors {
			return resumeResult{Reason: "disabled", Error: id}, nil
		}
	}
	// The user's own messages go first (AG-04). An automatic claim with
	// messages queued delivers them, in queue order up to the first one with
	// Enter, instead of the sentence: the user already said how to go on.
	// Only q.mu covers queued writes. The sentence goes through Deliver,
	// which checks again under the queue's lock (UserFirst), so the delivery
	// loop cannot slip a message in between. Record the claim after q.mu is
	// released; resuming keeps other claims out until accounting completes.
	// An 「打断」 since the check above is seen under the queue lock: here
	// before the user's queued messages are written, and in Deliver
	// (UserFirst) before the sentence is (BG411-01).
	if body.Auto {
		q, err := s.queue.get(run)
		if err != nil {
			return resumeResult{}, err
		}
		q.mu.Lock()
		t := target{run: run, info: info, view: state.View{State: result.State, StateStartedAt: result.At}, rev: rev, engine: profile.Engine, session: session}
		if noHooks(profile.Engine) {
			t.prompt = providers.ComposerKind(profile)
			t.name = firstText(profile.Name, profile.Command)
		}
		if q.heldNow() {
			q.mu.Unlock()
			s.queue.release(run, q)
			return resumeResult{Reason: "held", Error: id, Message: heldContinue}, nil
		}
		if why := userFirst(q, t, now); why != "" {
			res := resumeResult{Reason: "queued", Error: id, Message: why}
			drain := nextLive(q.doc.Items) >= 0 && !q.interrupting && !q.switchingModel && !q.starting
			var n int
			var queueChanged bool
			if drain {
				n, queueChanged, err = s.resumeWithQueueTracked(q, t)
			}
			q.mu.Unlock()
			s.queue.release(run, q)
			if drain {
				res = recordQueuedResume(e, id, now, n, err)
			}
			if res.Sent || queueChanged {
				s.queue.changed(run, map[string]ptyd.Info{run: info})
			}
			return res, nil
		}
		q.mu.Unlock()
		s.queue.release(run, q)
	}
	sentence := s.errorResumeText(result.At, text, now)
	deliver := func() error {
		res, err := resumeDeliver(s, run, sentence, body.Auto)
		if err == nil && !res.handedOff() {
			err = errResumeQueued
		}
		return err
	}
	// A button press is the user's own 续跑; only an automatic one is
	// recorded as Argo's.
	if body.Auto {
		err = s.autoContinue(run, model.AutoInput{At: now.UTC(), Text: sentence, Reason: model.AutoErrorResume, Error: model.Clip(model.OneLine(text), 200)}, deliver)
	} else {
		err = deliver()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var held errHeld
	var stopped errInterruptHeld
	var first errUserFirst
	switch {
	case err != nil && (terminalGone(err) || errors.Is(err, errNoAgent)):
		return resumeResult{Reason: "exited", Error: id, Message: "终端已退出"}, nil
	case errors.As(err, &stopped):
		// 「打断」 landed after the checks above (BG411-01): nothing typed,
		// the error stays unconsumed.
		return resumeResult{Reason: "held", Error: id, Message: heldContinue}, nil
	case errors.As(err, &first):
		// A message of the user's went in after the check above: it goes
		// first (AG-04); this error stays unconsumed.
		return resumeResult{Reason: "queued", Error: id, Message: first.msg}, nil
	case errors.As(err, &held):
		// A dialog on screen (or the CLI left its prompt): nothing was typed
		// that could answer it, and the error stays unconsumed.
		return resumeResult{Reason: "needs-you", Error: id, Message: held.msg}, nil
	}
	e.marks.Resume = &resumeMark{Error: id, Sent: err == nil}
	if body.Auto {
		// Run-scoped, kept across error identities so a new StopFailure
		// cannot bypass the cooldown.
		e.marks.AutoResumeAt = now.UTC()
		if err == nil {
			// Only a delivered 「续跑」 is one consecutive attempt; a failed
			// write leaves the error unconsumed for a retry.
			e.marks.AutoResumeCount++
		}
	}
	saveErr := e.saveMarks()
	switch {
	case err != nil:
		return resumeResult{Reason: "failed", Error: id, Message: err.Error(), RetryAfterMS: autoResumeWait.Milliseconds()}, nil
	case saveErr != nil:
		// Delivered, but the claim may not survive a restart. Say so instead
		// of pretending the state was recorded.
		return resumeResult{Sent: true, Reason: "ok", Error: id, Message: "已发送；续跑状态未能写入：" + saveErr.Error()}, nil
	}
	return resumeResult{Sent: true, Reason: "ok", Error: id}, nil
}

// resumeWithQueue is an automatic claim answered by the user's queued
// messages (AG-04): they are handed off in order up to and including the first
// one with Enter. Only q is locked; its writer may wait for a desktop submit
// that needs the run lock. The caller records the claim after releasing q.
// Native accepted counts as received input; unknown never consumes the claim.
func (s *Server) resumeWithQueue(q *runQueue, t target) (int, error) {
	n, _, err := s.resumeWithQueueTracked(q, t)
	return n, err
}

func (s *Server) resumeWithQueueTracked(q *runQueue, t target) (int, bool, error) {
	n := 0
	changed := false
	var err error
	for {
		i := nextLive(q.doc.Items) // parked messages (BG68-01) wait for the user
		if i < 0 {
			break
		}
		it := q.doc.Items[i]
		if it.Pasted != nil {
			err = errHeld{pastedHold}
			break
		}
		if it.Native == nil && it.DeliveryUnknown == "" {
			var handled, nChanged bool
			handled, nChanged, err = s.queue.nativeDeliver(t.run, q, t, it)
			if nChanged {
				changed = true
			}
			if errors.Is(err, errWakeOrigin) {
				// Pre-delivery session mismatch (isNotSent) was already rolled back
				// and must keep the queued item for a later recovery; only a
				// post-handoff mismatch discards it.
				if !isNotSent(err) {
					changed = true
					if derr := s.queue.discardSession(t.run, q, it, err); derr != nil {
						err = errors.Join(err, derr)
					}
				}
				break
			}
			if err != nil {
				break
			}
			if handled {
				i = indexOf(q.doc.Items, it.ID)
				if i < 0 || !q.doc.Items[i].nativeAccepted() {
					err = errHeld{q.nativeUnknownHold()}
					break
				}
				// Accepted is only an input handoff. Keep the read-only row and
				// do not add a PTY send receipt or claim a native turn finished.
				n++
				if it.Submit {
					break
				}
				continue
			}
		}
		notice := q.doc.Notice
		if err = s.queue.write(q, t, it); err != nil {
			if errors.Is(err, errWakeOrigin) {
				// Pre-delivery session mismatch (isNotSent) was already rolled back
				// and must keep the queued item for a later recovery; only a
				// post-handoff mismatch discards it.
				if !isNotSent(err) {
					changed = true
					if derr := s.queue.discardSession(t.run, q, it, err); derr != nil {
						err = errors.Join(err, derr)
					}
				}
				break
			}
			if errors.Is(err, errAgentInputUnknown) {
				changed = true
				q.markUnknown(it, err)
				err = errors.Join(err, q.save(t.run))
				break
			}
			if err == errPasted {
				changed = true
				break
			}
			if q.doc.Notice != notice {
				changed = true
				if saveErr := q.save(t.run); saveErr != nil {
					err = errors.Join(err, saveErr)
					break
				}
			}
			var noEnter errNoEnter
			if errors.As(err, &noEnter) {
				changed = true
				n++
				err = q.completePTY(t.run, it, false, noEnter.msg)
				if err != nil || it.Submit {
					break
				}
				continue
			}
			break
		}
		changed = true
		n++
		if err = q.completePTY(t.run, it, true, ""); err != nil || it.Submit {
			break
		}
	}
	return n, changed, err
}

// recordQueuedResume preserves the same per-error mark, cooldown and count
// as a delivered 「继续」. resuming still owns the claim; no queue or submit
// lock is held when reacquiring e.mu.
func recordQueuedResume(e *agentRun, id string, now time.Time, n int, err error) resumeResult {
	e.mu.Lock()
	defer e.mu.Unlock()
	if n == 0 {
		if err != nil && terminalGone(err) {
			return resumeResult{Reason: "exited", Error: id, Message: "终端已退出"}
		}
		e.marks.AutoResumeAt = now.UTC()
		_ = e.saveMarks()
		return resumeResult{Reason: "failed", Error: id, Message: firstText(errText(err), "排队消息没有送出"), RetryAfterMS: autoResumeWait.Milliseconds()}
	}
	e.marks.Resume = &resumeMark{Error: id, Sent: true}
	e.marks.AutoResumeAt = now.UTC()
	e.marks.AutoResumeCount++
	msg := fmt.Sprintf("先送了排队的 %d 条消息，没有发「继续」", n)
	if err != nil {
		msg += "；后面的没有送出：" + err.Error()
	}
	if saveErr := e.saveMarks(); saveErr != nil {
		msg += "；续跑状态未能写入：" + saveErr.Error()
	}
	return resumeResult{Sent: true, Reason: "queued", Error: id, Message: msg}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// madeProgressSince reports that the lead did real work after since (the time
// of an automatic 「继续」): the continued turn is working again and it ran a
// tool or printed an assistant message, both stamped by the native record after
// since. A turn that is continued and fails at once leaves only the failure
// (an error entry, no tool call), so it is not progress; local Codex rollouts
// have both kinds of continued turn that end in a second error (16 with tool
// calls or assistant messages before it, 14 without).
func madeProgressSince(snap model.Snapshot, st state.State, since time.Time) bool {
	if st != state.Working || len(snap.Agents) == 0 {
		return false
	}
	lead := snap.Agents[0]
	if lead.ActivityAt.After(since) {
		return true
	}
	for i := len(lead.Entries) - 1; i >= 0 && lead.Entries[i].Time.After(since); i-- {
		if lead.Entries[i].Role == "assistant" {
			return true
		}
	}
	return false
}

// settleAutoResume clears the consecutive automatic-「继续」 counter once the
// continued turn has made its mark: it finished or asked the user (done,
// waiting), or it is working and has run a tool or produced output since the
// 「继续」 (madeProgressSince), so a later failure is a new episode. An overnight
// run that does hours of work between occasional upstream errors never reaches
// the limit; a turn that fails again at once still counts. The poll calls it
// with the state it publishes, and a counter at zero makes it a no-op.
func (h *agentHub) settleAutoResume(run string, st state.State) {
	if st == state.Error {
		return
	}
	e, err := h.entry(run)
	if err != nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.marks.AutoResumeCount == 0 {
		return
	}
	if st == state.Working && !madeProgressSince(e.snap, st, e.marks.AutoResumeAt) {
		return
	}
	e.marks.AutoResumeCount = 0
	if err := e.saveMarks(); err != nil {
		log.Printf("reset auto-resume count %s: %v", run, err)
	}
}

// sameError compares the identity a client saw with the current one. Both
// are RFC3339Nano; parse so a different but equivalent representation works.
func sameError(got string, want time.Time) bool {
	t, err := time.Parse(time.RFC3339Nano, got)
	if err != nil {
		return false
	}
	return t.Equal(want)
}

// terminalGone reports a ptyd write failure because the terminal exited.
func terminalGone(err error) bool {
	if ptyd.NotFound(err) {
		return true
	}
	return strings.Contains(err.Error(), "terminal has exited")
}

func sameManifestReload(a, b model.Manifest) bool {
	return reflect.DeepEqual(a, b)
}

// rebuildEntry parses m's full transcript on a fresh Loader without holding
// e.mu (or any run lock), then installs the new Loader, snapshot, and paired
// task metadata together when e.manifest still matches m.
func (h *agentHub) rebuildEntry(e *agentRun, m model.Manifest) {
	l := h.teams.Loader()
	snap := (*wholeLoad.Load())(l, m)
	now := time.Now()
	e.mu.Lock()
	if sameManifestReload(e.manifest, m) {
		e.loader, e.snap, e.metadata, e.loadedAt = l, snap, l.TaskMetadata(), now
	}
	e.mu.Unlock()
}

// refreshFreshLocked refreshes e's snapshot and paired task metadata directly
// from disk; e.mu is held on entry and on return. When the transcript was
// replaced, truncated, or rebound (Refresh returns false), it releases e.mu,
// parses the full transcript on a fresh Loader, reacquires e.mu, and installs
// the new Loader, snapshot, and metadata atomically.
func (h *agentHub) refreshFreshLocked(e *agentRun) time.Time {
	for range 3 {
		now := time.Now()
		if snap, ok := e.loader.Refresh(e.manifest); ok {
			e.snap, e.metadata, e.loadedAt = snap, e.loader.TaskMetadata(), now
			return now
		}
		m := e.manifest
		e.mu.Unlock()
		l := h.teams.Loader()
		_ = (*wholeLoad.Load())(l, m)
		e.mu.Lock()
		if sameManifestReload(e.manifest, m) {
			now = time.Now()
			if refreshed, ok := l.Refresh(e.manifest); ok {
				e.loader, e.snap, e.metadata, e.loadedAt = l, refreshed, l.TaskMetadata(), now
				return now
			}
		}
	}
	now := time.Now()
	e.snap, e.metadata, e.loadedAt = e.loader.Load(e.manifest), e.loader.TaskMetadata(), now
	return now
}
