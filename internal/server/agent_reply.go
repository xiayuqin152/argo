package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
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

func (e *agentRun) matchQuestion(agent, id string) *model.Ask {
	for i := range e.snap.Agents {
		a := &e.snap.Agents[i]
		member, ok := currentAskMember(a, e.track.ResetAt)
		if ok && member == agent && questionIdentity(e.manifest, *a) == id {
			return a.Ask
		}
	}
	return nil
}

// POST /api/agents/{run}/reply answers one exact waiting question. Unlike
// ordinary /queue, it is never held for a different question. The native
// record is reloaded under the same cross-process lock used by loomd hook;
// that lock and the run mutex cover validation, the claim and the PTY write.
func (s *Server) replyToQuestion(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Terminal   string `json:"terminal"`
		Agent      string `json:"agent"`
		QuestionID string `json:"questionID"`
		Text       string `json:"text"`
		FollowUp   bool   `json:"followUp,omitempty"`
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
	ctx := r.Context()
	info, err := s.agentTerminalContext(ctx, run)
	if err != nil {
		agentFail(w, markNotSent(err))
		return
	}
	if info.ID != body.Terminal || !info.Alive {
		writeError(w, http.StatusConflict, markNotSent(errStaleQuestion))
		return
	}
	unlock, err := s.lockSubmitContext(ctx, body.Terminal)
	if err != nil {
		return
	}
	defer unlock()
	if s.isAdopting(body.Terminal) {
		writeError(w, http.StatusConflict, markNotSent(errStaleQuestion))
		return
	}
	info, err = s.agentTerminalContext(ctx, run)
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
	wrote := false
	var (
		followBase     string
		followEngine   string
		followItems    []model.AskItem
		followIndex    int
		followSubmit   bool
		followKeyboard ptyd.KeyboardState
		followAfter    ptyd.Info
		needFollow     bool
	)
	err = s.agents.withFreshHookLock(ctx, run, func(e *agentRun) error {
		now, err := s.PTY.GetContext(ctx, info.ID)
		if ptyd.NotFound(err) {
			return errStaleQuestion
		}
		if err != nil {
			return err
		}
		info = now
		check, err := s.managedInputCheck(ctx, info, e.manifest, nil, true)
		if err != nil {
			return errStaleQuestion
		}
		// Run-level refusals come before the display state: a key typed in
		// the terminal must not hide a permission dialog (BG1-03).
		if err := remoteRefusal(e.manifest, e.snap, e.track.ResetAt, nil); err != nil {
			return err
		}
		answeredAt := s.agents.permissionAnsweredAt(info.ID, info.InputAt, false) // under e.mu: never wait
		current := answeredPermissions(e.snap, answeredAt, s.agents.permissionDialogOpen(ctx, e, info.ID, answeredAt, 0))
		raw := state.Of(current, e.track.ResetAt, time.Now())
		if raw.State != state.Waiting || raw.Interrupted {
			return errStaleQuestion
		}
		base, k := splitItemID(body.QuestionID)
		matched := e.matchQuestion(body.Agent, base)
		if matched == nil {
			return errStaleQuestion
		}
		// Finishing a turn never changes a panel click into a new message.
		if body.FollowUp != (matched.Async && e.snap.Agents[0].Status == model.Done) {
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
		target, submit, reviewStep := matched, false, false
		engine, n := e.manifest.Profile.Engine, len(matched.Items)
		if matched.Async {
			// Native per-item events, not modal screen tabs, advance these questions.
			n = 0
		}
		if n > 1 {
			if k < 0 || k > n {
				return errStaleQuestion
			}
			reviewStep = k == n
			if reviewStep && engine != "claude" {
				return errStaleQuestion
			}
			pos, ok := s.dialogPositionContext(ctx, info.ID, engine, matched.Items)
			if reviewStep {
				if err := reviewPositionRefusal(pos, ok); err != nil {
					return err
				}
			} else if err := positionRefusal(pos, ok, k); err != nil {
				return err
			}
			// A claim without its input time (that read failed) also stands.
			if c := claims[body.Agent]; c == claim || c == claim+"@"+info.InputAt.UTC().Format(time.RFC3339Nano) {
				return errStaleQuestion
			}
			if reviewStep {
				target = reviewAsk(matched)
			} else {
				target, submit = itemAsk(matched, k), submitsAfter(engine, pos, k, n)
			}
		} else if claims[body.Agent] == claim || k != 0 {
			return errStaleQuestion
		}
		if err := remoteRefusal(e.manifest, e.snap, e.track.ResetAt, target); err != nil {
			return err
		}
		var steps []replyKeyStep
		switch {
		case matched.Async:
			if engine != "codex" || body.Agent != "" || matched.Kind != "question" {
				return errStaleQuestion
			}
		case reviewStep:
			if text != reviewConfirmOption {
				return invalid("确认提交页只支持点击「提交答案」，如需修改请在终端里操作")
			}
			steps = []replyKeyStep{{data: []byte{'1'}}}
		default:
			steps, err = answerKeySteps(engine, target, text)
			if err != nil {
				return err
			}
		}
		previous, hadClaim := claims[body.Agent]
		claimed := false
		beforeOutputAt := info.OutputAt
		claimAnswer := func() error {
			claims[body.Agent] = claim
			err := store.Write(run, "question-replies.json", claims)
			claimed = err == nil
			return err
		}
		if matched.Async {
			err = s.replyCodexAsync(ctx, info, e.manifest, e.snap.Agents[0].Status, matched, text, check, claimAnswer)
		} else {
			err = s.writeAgentChecked(ctx, info, steps[0].data, true, func() error {
				// A different question or a changed Submit page can give the
				// same key sequence another meaning while hello is in flight.
				if n > 1 {
					pos, ok := s.dialogPositionContext(ctx, info.ID, engine, matched.Items)
					if reviewStep {
						if err := reviewPositionRefusal(pos, ok); err != nil {
							return err
						}
					} else {
						if err := positionRefusal(pos, ok, k); err != nil {
							return err
						}
						if submitsAfter(engine, pos, k, n) != submit {
							return errStaleQuestion
						}
					}
				} else if (engine == "claude" || engine == "codex") && info.InputAt.After(matched.At) {
					// A highlighted menu alone could be a permission request.
					item := model.AskItem{Text: matched.Text, Options: matched.Options}
					pos, ok := s.dialogPositionContext(ctx, info.ID, engine, []model.AskItem{item})
					if !ok || pos.Review {
						return errStaleQuestion
					}
				}
				if err := check(); err != nil {
					return errStaleQuestion
				}
				// Claim only once the input is still valid. Keep the claim if
				// the write later has an uncertain or partial outcome.
				return claimAnswer()
			})
		}
		if !claimed {
			return err
		}
		if isNotSent(err) || isAgentInputRefused(err) {
			// No input exchange wrote bytes. Restore the prior dedupe state
			// under the same hook lock so a user retry remains possible.
			if hadClaim {
				claims[body.Agent] = previous
			} else {
				delete(claims, body.Agent)
			}
			return errors.Join(err, store.Write(run, "question-replies.json", claims))
		}
		wrote = true
		if err != nil {
			return err
		}
		if len(steps) > 1 {
			stepInfo, getErr := s.PTY.GetContext(ctx, info.ID)
			if ptyd.NotFound(getErr) {
				return errStaleQuestion
			}
			if getErr != nil {
				return getErr
			}
			if (!info.InputAt.IsZero() && stepInfo.InputAt.IsZero()) || (info.Keyboard.ID != "" && stepInfo.Keyboard != info.Keyboard) {
				return errStaleQuestion
			}
			for i := 1; i < len(steps); i++ {
				cur, waitErr := s.waitReplyStep(ctx, info.ID, beforeOutputAt, stepInfo.InputAt, info.Keyboard, steps[i-1])
				if waitErr != nil {
					return waitErr
				}
				stepInfo = cur
				stepCheck, checkErr := s.managedInputCheck(ctx, stepInfo, e.manifest, nil, true)
				if checkErr != nil {
					return errStaleQuestion
				}
				beforeOutputAt = stepInfo.OutputAt
				stepCtx := ptyd.WithKeyboard(ctx, stepInfo.Keyboard, stepInfo.InputAt)
				if err := s.writeAgentChecked(stepCtx, stepInfo, steps[i].data, true, func() error {
					if err := stepCheck(); err != nil {
						return errStaleQuestion
					}
					return nil
				}); err != nil {
					return err
				}
				if i+1 < len(steps) {
					next, getErr := s.PTY.GetContext(ctx, info.ID)
					if ptyd.NotFound(getErr) {
						return errStaleQuestion
					}
					if getErr != nil {
						return getErr
					}
					if (!info.InputAt.IsZero() && next.InputAt.IsZero()) || (info.Keyboard.ID != "" && next.Keyboard != info.Keyboard) {
						return errStaleQuestion
					}
					stepInfo = next
				}
			}
		}
		if n > 1 {
			// Bind the claim to the input time these keys left.
			haveFollowAfter := false
			if now, err := s.PTY.GetContext(ctx, info.ID); err == nil {
				haveFollowAfter = true
				followAfter = now
				if info.InputAt.IsZero() || !now.InputAt.IsZero() {
					claims[body.Agent] = claim + "@" + now.InputAt.UTC().Format(time.RFC3339Nano)
					if err := store.Write(run, "question-replies.json", claims); err != nil {
						return err
					}
				}
			}
			if !reviewStep {
				followBase = base
				followEngine = engine
				followItems = slices.Clone(matched.Items)
				followIndex = k
				followKeyboard = info.Keyboard
				followSubmit = submit && haveFollowAfter &&
					(info.InputAt.IsZero() || !followAfter.InputAt.IsZero()) &&
					(info.Keyboard.ID == "" || followAfter.Keyboard == info.Keyboard)
				needFollow = true
			}
		}
		// Only a successful delivery acknowledges this exact question.
		// A retained dedupe claim after a partial/failed write is not a reply.
		if !slices.Contains(e.waitingCurrent, body.QuestionID) {
			e.waitingCurrent = append(e.waitingCurrent, body.QuestionID)
		}
		return e.acknowledgeWaiting([]string{body.QuestionID})
	})
	var submittedReviewID string
	if err == nil && needFollow {
		// Still holding lockSubmitContext(ctx, body.Terminal) while waiting
		// for Claude's TUI to render the Review page or next question.
		if followSubmit {
			var submitted bool
			submitted, err = s.finishReviewSubmit(ctx, run, body.Agent, followBase, info.ID, followEngine, followItems, followKeyboard, followAfter)
			if err == nil && submitted {
				submittedReviewID = itemID(followBase, len(followItems))
				s.waitReviewDismiss(ctx, info.ID, followEngine, followItems)
			}
		} else if followIndex < len(followItems)-1 || followEngine == "claude" {
			s.waitDialogAdvance(ctx, info.ID, followEngine, followItems, followIndex)
		}
	}
	if err != nil {
		if wrote {
			keepAttempt(w)
			s.agents.clearDialogPosition(run)
			err = markMaybeSent(err)
		} else {
			err = markNotSent(err)
		}
	}
	var refused terminalOnly
	var held errHeld
	var remote *ptyd.RemoteError
	if errors.As(err, &refused) {
		writeError(w, refused.status, err)
	} else if errors.Is(err, errStaleQuestion) || errors.As(err, &held) ||
		errors.As(err, &remote) && remote.Code() == "terminal_exited" {
		writeError(w, http.StatusConflict, err)
	} else if err != nil {
		fail(w, err)
	} else {
		s.agents.clearDialogPosition(run)
		s.WakeAgents()
		resp := map[string]string{"id": body.QuestionID, "status": "sent"}
		if submittedReviewID != "" {
			resp["submittedID"] = submittedReviewID
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

func (s *Server) replySleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s != nil && s.ctx != nil && s.ctx.Err() != nil {
			return errors.New("Argo 正在退出")
		}
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	var serverDone <-chan struct{}
	if s != nil && s.ctx != nil {
		serverDone = s.ctx.Done()
	}
	select {
	case <-t.C:
	case <-ctx.Done():
	case <-serverDone:
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s != nil && s.ctx != nil && s.ctx.Err() != nil {
		return errors.New("Argo 正在退出")
	}
	return nil
}

// waitReplyStep pauses between discrete PTY key writes for a single question
// (e.g. Claude preview number -> Enter, or "Type something" digit -> paste ->
// Enter). It returns early once PTY OutputAt advances after the minimum wait,
// skips wall-clock waits for mock PTYs without OutputAt timestamps, and aborts
// immediately if the user typed into the terminal or the terminal exited.
func (s *Server) waitReplyStep(ctx context.Context, termID string, beforeOutputAt, afterInputAt time.Time, expectedKeyboard ptyd.KeyboardState, step replyKeyStep) (ptyd.Info, error) {
	checkInfo := func() (ptyd.Info, error) {
		cur, err := s.PTY.GetContext(ctx, termID)
		if ptyd.NotFound(err) {
			return ptyd.Info{}, errStaleQuestion
		}
		if err != nil {
			return ptyd.Info{}, err
		}
		if !cur.Alive {
			return ptyd.Info{}, errStaleQuestion
		}
		if !afterInputAt.IsZero() && !cur.InputAt.Equal(afterInputAt) {
			return ptyd.Info{}, errStaleQuestion
		}
		if expectedKeyboard.ID != "" && cur.Keyboard != expectedKeyboard {
			return ptyd.Info{}, errStaleQuestion
		}
		return cur, nil
	}
	if beforeOutputAt.IsZero() {
		return checkInfo()
	}
	maxWait := max(step.maxWait, step.minWait)
	deadline := time.Now().Add(maxWait)
	firstWait := step.minWait
	if firstWait <= 0 {
		firstWait = step.poll
		if firstWait <= 0 || firstWait > maxWait {
			firstWait = maxWait
		}
	}
	if firstWait > 0 {
		if err := s.replySleep(ctx, firstWait); err != nil {
			return ptyd.Info{}, err
		}
	}
	for {
		cur, err := checkInfo()
		if err != nil {
			return ptyd.Info{}, err
		}
		if !step.waitOutput || cur.OutputAt.After(beforeOutputAt) || !time.Now().Before(deadline) {
			return cur, nil
		}
		wait := step.poll
		if wait <= 0 {
			wait = replyPollInterval
		}
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if err := s.replySleep(ctx, wait); err != nil {
			return ptyd.Info{}, err
		}
	}
}

func (s *Server) postWriteContext() (context.Context, context.CancelFunc) {
	base := context.Background()
	if s != nil && s.ctx != nil && s.ctx.Err() == nil {
		base = s.ctx
	}
	return context.WithTimeout(base, 2*time.Second)
}

// finishReviewSubmit waits for Claude's 「Review your answers」 screen after
// the final question's choice was sent, then re-acquires withFreshHookLock to
// re-validate native state, permissions, claims, and screen position before
// sending '1' ("Submit answers") as a separate checked PTY write. Sending both
// digits in one chunk causes Ink's useInput to drop the combined "11" string.
func (s *Server) finishReviewSubmit(ctx context.Context, run, agent, base, termID, engine string, items []model.AskItem, beforeKeyboard ptyd.KeyboardState, afterWrite ptyd.Info) (bool, error) {
	deadline := time.Now().Add(replyReviewWait)
	reviewReady := false
	for {
		pos, ok := s.dialogPositionContext(ctx, termID, engine, items)
		if ok && pos.Review {
			reviewReady = true
			break
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		wait := replyPollInterval
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if s.replySleep(ctx, wait) != nil {
			break
		}
	}
	if !reviewReady {
		return false, nil
	}
	reviewID := itemID(base, len(items))
	var (
		submitted bool
		entered   bool
	)
	err := s.agents.withFreshHookLock(ctx, run, func(e *agentRun) error {
		entered = true
		if e.manifest.Profile.Engine != "claude" {
			return nil
		}
		reviewInfo, err := s.PTY.GetContext(ctx, termID)
		if err != nil || !reviewInfo.Alive {
			return nil
		}
		if !reviewInfo.InputAt.Equal(afterWrite.InputAt) {
			return nil
		}
		if beforeKeyboard.ID != "" && reviewInfo.Keyboard != beforeKeyboard {
			return nil
		}
		reviewCheck, err := s.managedInputCheck(ctx, reviewInfo, e.manifest, nil, true)
		if err != nil {
			return nil
		}
		// Run-level refusals come before the display state (D69, BG1-02/03).
		if err := remoteRefusal(e.manifest, e.snap, e.track.ResetAt, nil); err != nil {
			return nil
		}
		answeredAt := s.agents.permissionAnsweredAt(reviewInfo.ID, reviewInfo.InputAt, false) // under e.mu: never wait
		current := answeredPermissions(e.snap, answeredAt, s.agents.permissionDialogOpen(ctx, e, reviewInfo.ID, answeredAt, 0))
		raw := state.Of(current, e.track.ResetAt, time.Now())
		if raw.State != state.Waiting || raw.Interrupted {
			return nil
		}
		matched := e.matchQuestion(agent, base)
		if matched == nil || len(matched.Items) != len(items) {
			return nil
		}
		if err := remoteRefusal(e.manifest, e.snap, e.track.ResetAt, reviewAsk(matched)); err != nil {
			return nil
		}
		claims := map[string]string{}
		if err := store.Read(run, "question-replies.json", &claims); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if c := claims[agent]; c == reviewID || c == reviewID+"@"+reviewInfo.InputAt.UTC().Format(time.RFC3339Nano) {
			return nil
		}
		previous, hadClaim := claims[agent]
		claimed := false
		reviewCtx := ptyd.WithKeyboard(ctx, reviewInfo.Keyboard, reviewInfo.InputAt)
		werr := s.writeAgentChecked(reviewCtx, reviewInfo, []byte{'1'}, true, func() error {
			pos, ok := s.dialogPositionContext(ctx, reviewInfo.ID, e.manifest.Profile.Engine, matched.Items)
			if err := reviewPositionRefusal(pos, ok); err != nil {
				return err
			}
			if err := reviewCheck(); err != nil {
				return errStaleQuestion
			}
			// Claim before starting the exchange; retain on uncertain/partial writes.
			claims[agent] = reviewID
			err := store.Write(run, "question-replies.json", claims)
			claimed = err == nil
			return err
		})
		if !claimed {
			return nil
		}
		if isNotSent(werr) || isAgentInputRefused(werr) {
			if hadClaim {
				claims[agent] = previous
			} else {
				delete(claims, agent)
			}
			return store.Write(run, "question-replies.json", claims)
		}
		if werr != nil {
			return werr
		}
		// Use a bounded non-cancelled context so post-write claim binding and
		// acknowledgement still complete if the HTTP request cancelled while
		// ptyd's exchange finished '1'.
		postCtx, cancel := s.postWriteContext()
		defer cancel()
		if now, gerr := s.PTY.GetContext(postCtx, reviewInfo.ID); gerr == nil && (reviewInfo.InputAt.IsZero() || !now.InputAt.IsZero()) {
			claims[agent] = reviewID + "@" + now.InputAt.UTC().Format(time.RFC3339Nano)
			if err := store.Write(run, "question-replies.json", claims); err != nil {
				return err
			}
		}
		if !slices.Contains(e.waitingCurrent, reviewID) {
			e.waitingCurrent = append(e.waitingCurrent, reviewID)
		}
		submitted = true
		return e.acknowledgeWaiting([]string{reviewID})
	})
	if !entered {
		return false, nil
	}
	return submitted, err
}

// waitReviewDismiss waits briefly after auto-submitting Review so Ink can clear
// the Review screen before WakeAgents broadcasts the next snapshot.
func (s *Server) waitReviewDismiss(ctx context.Context, termID, engine string, items []model.AskItem) {
	deadline := time.Now().Add(250 * time.Millisecond)
	for {
		pos, ok := s.dialogPositionContext(ctx, termID, engine, items)
		if !ok || !pos.Review {
			return
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return
		}
		wait := replyPollInterval
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if s.replySleep(ctx, wait) != nil {
			return
		}
	}
}

// waitDialogAdvance waits briefly for the CLI to paint the next question (or
// Review page) onto the PTY screen before WakeAgents notifies ChatUI.
func (s *Server) waitDialogAdvance(ctx context.Context, termID, engine string, items []model.AskItem, k int) {
	deadline := time.Now().Add(replyAdvanceWait)
	for {
		pos, ok := s.dialogPositionContext(ctx, termID, engine, items)
		if ok && (pos.Index != k || pos.Review) {
			return
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return
		}
		wait := replyPollInterval
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if s.replySleep(ctx, wait) != nil {
			return
		}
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

// A guarded key and a question reply both need fresh native records under
// the same locks, in run-then-hook order. On truncation join one shared
// read outside both locks, then validate its tail under the hook lock.
func (h *agentHub) withFreshHookLock(ctx context.Context, run string, change func(*agentRun) error) error {
	for attempt := 0; ; attempt++ {
		var rebuild *agentRead
		err := func() error {
			e, err := h.lockEntry(ctx, run, false)
			if err != nil {
				return err
			}
			defer e.mu.Unlock()
			return store.WithRunLockContext(ctx, run, func() error {
				now := time.Now()
				snap, ok := e.loader.Refresh(e.manifest)
				if !ok {
					if attempt < 3 {
						rebuild = h.readAll(e)
						return nil
					}
					// Repeated replacements: finish against one locked generation.
					snap = e.loader.Load(e.manifest)
				}
				e.loadedAt = now
				h.installSnapshot(e, snap)
				if err := ctx.Err(); err != nil {
					return err
				}
				return change(e)
			})
		}()
		if err != nil || rebuild == nil {
			return err
		}
		select {
		case <-rebuild.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// writeUnlessWaiting runs write unless run waits on a permission prompt or a
// question: typed text or an Enter would answer it (D69, BG12-01). Like
// replyToQuestion, the native record is reloaded under the hook's run lock,
// which also covers the write. inputAt is the terminal's last input before
// this send, so only an earlier answer typed in the terminal closes a
// permission prompt. → waiting when it waits.
func (s *Server) writeUnlessWaiting(ctx context.Context, run, terminal string, inputAt time.Time, waiting error, write func() error) error {
	return s.agents.withFreshHookLock(ctx, run, func(e *agentRun) error {
		// A key on a permission dialog answers nothing until the dialog left
		// the screen (BG86-01).
		now := time.Now()
		answeredAt := s.agents.permissionAnsweredAt(terminal, inputAt, false) // under e.mu: never wait
		open := s.agents.permissionDialogOpen(ctx, e, terminal, answeredAt, 0)
		snap := answeredPermissions(e.snap, answeredAt, open)
		if e.manifest.Profile.Engine == "claude" && terminal != "" && s.PTY != nil && hasStaleIdlePermissionCandidate(snap, answeredAt, now) {
			if info, err := s.PTY.GetContext(ctx, terminal); err == nil && hasStaleIdlePermissionAsk(snap, &info, answeredAt, now) {
				sc, serr := s.screenContext(ctx, terminal)
				idleClean := serr == nil && claudeIdlePermissionScreenClean(sc)
				e.dialog = dialogCheck{
					terminal:  terminal,
					inputAt:   answeredAt,
					outputAt:  info.OutputAt,
					at:        now,
					open:      serr != nil || providers.ClaudePermissionShown(sc.Lines),
					idleClean: idleClean,
				}
				if idleClean {
					snap = clearStaleIdlePermissionAsks(snap, info.OutputAt, now)
				}
			}
		}
		if e.manifest.Profile.Engine == "claude" && terminal != "" && hasWaitingAsk(snap) && hasStaleIdlePromptAsk(snap) {
			if s.agents.idlePromptCleanLocked(ctx, e, terminal, snap.IdlePromptAt, 0) {
				snap = clearIdlePromptAsks(snap, snap.IdlePromptAt)
			}
		}
		if state.Of(snap, e.track.ResetAt, now).State == state.Waiting {
			return waiting
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return write()
	})
}

// noHookCLI is a CLI without hooks a submit types into, run or typed by
// hand: it has no native record of its dialogs, so its screen decides
// (BG32-01, BG57-02). byHand marks a CLI the user typed into a plain
// terminal (no run).
type noHookCLI struct {
	kind, name, engine string
	byHand             bool
}

// checkNoHook applies the queue's checks to c's terminal after hello: the
// paste only at its recognised empty input box, the Enter only while draft is
// still in it. The caller holds lockSubmit(id) across both writes.
//
// A hand-typed CLI whose box Loom cannot read gets the paste, never the
// Enter (BG57-02): its approval dialog would take the Enter, the user presses
// it in the terminal. Its run is refused outright (noHookWait).
func (s *Server) checkNoHook(ctx context.Context, c noHookCLI, id string, stage error, draft string, allowDraft bool, keys *ptyd.KeyboardState) error {
	if c.byHand && c.kind == "" {
		// An input box Loom cannot read still gets nothing while a dialog it
		// can read is on screen (D69, BG196-02).
		if stage != errAgentWaitingEnter && s.dialogOnScreenContext(ctx, id, c.engine) {
			return refusal{msg: fmt.Sprintf("%s 的画面上有对话框，%s", c.name, stageText(stage)), stage: stage, dialog: true}
		}
		if stage == errAgentWaitingEnter {
			return refusal{msg: fmt.Sprintf("已粘贴到 %s，Argo 认不出它的输入框，回车没有发送；请在终端里确认后自己按回车", c.name), stage: stage}
		}
		return nil
	}
	why := ""
	if stage == errAgentWaitingEnter {
		why = s.noHookEnterWait(ctx, c.kind, c.name, id, draft, *keys)
	} else {
		*keys, why = s.noHookPrompt(ctx, c.kind, c.name, id, true, allowDraft)
	}
	if why != "" {
		return refusal{msg: why + "，" + stageText(stage), stage: stage, dialog: s.noHookDialog(ctx, c, id)}
	}
	return nil
}

// checkNoHookFollowup checks an additional paste part (subsequent image or text
// after an earlier image paste) into a no-hook CLI while preserving post-paste
// refusal semantics (errAgentWaitingEnter omits notSent).
func (s *Server) checkNoHookFollowup(ctx context.Context, c noHookCLI, id string) error {
	if c.byHand && c.kind == "" {
		if s.dialogOnScreenContext(ctx, id, c.engine) {
			return refusal{msg: fmt.Sprintf("%s 的画面上有对话框，%s", c.name, stageText(errAgentWaitingEnter)), stage: errAgentWaitingEnter, dialog: true}
		}
		return nil
	}
	if why := s.noHookWait(ctx, c.kind, c.name, id, true, true); why != "" {
		return refusal{msg: why + "，" + stageText(errAgentWaitingEnter), stage: errAgentWaitingEnter, dialog: s.noHookDialog(ctx, c, id)}
	}
	return nil
}

// noHookDialog reports what kept c's write back was a dialog on its screen
// (its own recogniser or any CLI's dialog shape), not an unread screen or a
// box Loom does not see: only then is it the page's 「dialog」 (BG205-01).
func (s *Server) noHookDialog(ctx context.Context, c noHookCLI, id string) bool {
	screen, err := s.screenContext(ctx, id)
	return err == nil && (providers.ComposerBlocked(c.kind, screen.Lines) || providers.DialogShown(c.engine, screen.Lines))
}

// submitLock serialises Loom's submits into one terminal, from the paste to
// its Enter. waiters counts the submits that hold the mutex or are waiting for
// it; closed marks a terminal that has been deleted. While submits are in
// flight, the entry stays in s.submitLocks so overlapping submits and a reused
// external terminal id (hc-<addr>) keep serialising on the same mutex; once
// the last submit releases a still-closed entry it is removed so a deleted
// terminal does not leave its mutex behind.
type submitLock struct {
	mu      contextMutex
	waiters int
	closed  bool
	// compact is the bounded, memory-only pending submission for this terminal.
	// It is protected by Server.submitMu, not by mu.
	compact *compactPending
}

// lockSubmit serialises Loom's submits into terminal id, from the paste to
// its Enter: the queue and a page submit that both find the empty box must
// not paste into each other's draft (BG57-02), nor a submit into a takeover's
// /exit (BG138-01). Taken with no run lock held: queued writes take q.mu
// before this lock, and managed desktop submits take e.mu under it to
// recheck native waiting state. Never wait for q.mu or submit under e.mu.
func (s *Server) lockSubmit(id string) func() {
	unlock, _ := s.lockSubmitContext(context.Background(), id)
	return unlock
}

func (s *Server) lockSubmitContext(ctx context.Context, id string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.submitMu.Lock()
	l := s.submitLocks[id]
	for (l == nil || l.closed) && s.PTY != nil {
		pty, gen := s.PTY, s.submitDropGen
		s.submitMu.Unlock()

		// Only a definitive not-found answer skips locking a live request.
		_, getErr := pty.GetContext(ctx, id)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if ptyd.NotFound(getErr) {
			return func() {}, nil
		}

		s.submitMu.Lock()
		l = s.submitLocks[id]
		// Retry a lookup that raced a close; a concurrent live registration is
		// reused on the next loop check.
		if s.submitDropGen != gen {
			continue
		}
		if l == nil {
			if s.submitLocks == nil {
				s.submitLocks = map[string]*submitLock{}
			}
			// Do not retain a permanent unclosed entry when pty.GetContext failed
			// with a transient error; serialize in-flight callers and reap on last
			// release unless a subsequent successful probe reopens it.
			l = &submitLock{closed: getErr != nil}
			s.submitLocks[id] = l
			if l.closed {
				break
			}
		} else if l.closed {
			if getErr == nil {
				l.closed = false
			} else {
				break
			}
		}
	}
	if l == nil || (s.PTY == nil && l.closed) {
		s.submitMu.Unlock()
		return func() {}, nil
	}
	l.waiters++
	s.submitMu.Unlock()

	unregister := func() {
		s.submitMu.Lock()
		l.waiters--
		if l.closed && l.waiters == 0 && s.submitLocks[id] == l {
			delete(s.submitLocks, id)
		}
		s.submitMu.Unlock()
	}
	if err := l.mu.LockContext(ctx); err != nil {
		unregister()
		return nil, err
	}
	return func() {
		l.mu.Unlock()
		unregister()
	}, nil
}

// dropSubmitLock marks terminal id's lock as belonging to a closed terminal
// and removes it when no submit holds or waits for it. With a submit in
// flight the entry stays until the last release removes it, or until a reused
// external terminal id probes live again in lockSubmitContext and reopens it.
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

// keepSubmitLocks drops idle submit locks for terminals that are no longer
// alive in a full ptyd listing. Hosted tmux locks ("tmux:...") manage their
// own lifecycle in lockHostedSubmit and are skipped; locks with active waiters
// stay intact until their last waiter releases.
func (s *Server) keepSubmitLocks(alive map[string]bool) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()
	deleted := false
	for id, l := range s.submitLocks {
		if strings.HasPrefix(id, "tmux:") || alive[id] || l.waiters > 0 {
			continue
		}
		delete(s.submitLocks, id)
		deleted = true
	}
	if deleted {
		s.submitDropGen++
	}
}

// onTerminalRemoved cleans up per-terminal caches and submit locks once a PTY
// is removed from ptyd.
func (s *Server) onTerminalRemoved(id string) {
	if id == "" {
		return
	}
	s.terminalObservations.remove(id)
	s.remotes.remove(id)
	s.dropSubmitLock(id)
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
