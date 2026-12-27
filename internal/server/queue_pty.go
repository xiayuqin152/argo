package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

var errPTYInFlight = errors.New("终端输入可能已开始，尚未保存完成回执")

var queueWriteAgentInput = (*Server).writeAgentChecked

// claimPTY commits the no-replay state before any bytes may reach the PTY.
// The existing session queue keeps it away from legacy queue.json readers.
// Only a definite no-input refusal may restore the original queued item.
// q is locked throughout the claim, input and receipt.
func (q *runQueue) claimPTY(run string, it queueItem) (queued bool, err error) {
	before := q.doc.Items
	q.doc.Items = slices.Clone(before)
	queued = indexOf(before, it.ID) >= 0
	claim := q.markUnknown(it, errPTYInFlight)
	if !queued {
		q.doc.Items = append(q.doc.Items, claim)
	}
	if err := q.saveBeforeInput(run); err != nil {
		q.doc.Items = before
		return queued, err
	}
	return queued, nil
}

func (q *runQueue) saveBeforeInput(run string) error {
	if err := q.save(run); err != nil {
		err = fmt.Errorf("保存消息投递前状态失败，没有写入新的终端输入：%w", err)
		q.doc.Notice = err.Error()
		return err
	}
	return nil
}

// refusePTY is used only when the attempted input definitely wrote no bytes.
// A failed rollback retains the durable conservative claim in memory as well.
func (q *runQueue) refusePTY(run string, it queueItem, queued bool) error {
	claimed := q.doc.Items
	q.doc.Items = slices.Clone(claimed)
	i := indexOf(q.doc.Items, it.ID)
	if queued {
		q.doc.Items[i] = it
	} else {
		q.doc.Items = slices.Delete(q.doc.Items, i, i+1)
	}
	if err := q.save(run); err != nil {
		q.doc.Items = claimed
		return fmt.Errorf("保存消息未写入回执失败：%w", err)
	}
	return nil
}

// pastedHold is why nothing goes in behind a pasted message: the next paste
// would join the text waiting in the CLI's input box (BG129-01).
const pastedHold = "第一条已粘进 Agent 的输入框，没有按回车。请先在终端核对，确认后点「发送（回车）」，或清空输入框后撤回它。在这之前后面的消息不送达"

// keepPasted puts a message whose text is now in the CLI's input box
// (errPasted) first in the queue, marked pasted: it is not sent, and nothing
// is written behind it until the user sends or withdraws it; q is locked.
func (q *runQueue) keepPasted(run string, it queueItem, mark *pastedMark) error {
	if i := indexOf(q.doc.Items, it.ID); i >= 0 {
		q.doc.Items = append(append([]queueItem{}, q.doc.Items[:i]...), q.doc.Items[i+1:]...)
	}
	it.Parked, it.Pasted = false, mark
	q.doc.Items = append([]queueItem{it}, q.doc.Items...)
	if err := q.save(run); err != nil {
		q.markUnknown(it, err)
		return errors.Join(errAgentInputUnknown, err)
	}
	log.Printf("queue %s: %s", run, errPasted.msg)
	return nil
}

// pastedHead is the first message (parked ones aside) when its text waits in the CLI's input
// box (nil otherwise); q is locked.
func (q *runQueue) pastedHead() *queueItem {
	if i := nextLive(q.doc.Items); i >= 0 && q.doc.Items[i].Pasted != nil {
		return &q.doc.Items[i]
	}
	return nil
}

// The cached team session can lag behind the binding. Refresh it before
// observing the draft, and park a draft left in a replaced composer.
func (q *runQueue) syncPastedOwner(t *target) (bool, error) {
	it := q.pastedHead()
	if it == nil || it.Native != nil || it.DeliveryUnknown != "" || t.hold != "" {
		return false, nil
	}
	m, err := store.Manifest(t.run)
	if err != nil {
		return false, err
	}
	origin, binding := managedBinding(m)
	t.session = origin.Session
	clearing, err := q.codexClearing(m, binding)
	if err != nil {
		return false, err
	}
	before := *it.Pasted
	mark := before
	newLaunch := mark.Launch != "" && m.LaunchID != "" && mark.Launch != m.LaunchID
	newSession := mark.Session != "" && origin.Session != "" && mark.Session != origin.Session
	if newLaunch || newSession || !clearing && !mark.matchTranscript(m, binding, false) {
		return true, q.parkPasted(t.run)
	}
	// A draft can predate its first record. Persist that binding even if
	// a manual send stops before Enter or a poll finds no prompt yet.
	if mark != before {
		*it.Pasted = mark
		if err := q.saveBeforeInput(t.run); err != nil {
			*it.Pasted = before
			return false, err
		}
	}
	return false, nil
}

// Both callers hold q.mu and have identified the pasted head.
func (q *runQueue) parkPasted(run string) error {
	before := q.doc
	q.doc.Items = slices.Clone(before.Items)
	q.pastedHead().Parked = true
	if err := q.save(run); err != nil {
		q.doc = before
		return err
	}
	return nil
}

// refreshRev forces an incremental snapshot refresh outside q.mu so callers
// that just detected a user-submitted prompt via pastedSent can observe the
// fresh revision and whether a whole-transcript reload is in flight.
func (h *agentHub) refreshRev(run string) (rev string, loading bool) {
	return h.refreshRevContext(context.Background(), run)
}

func (h *agentHub) refreshRevContext(ctx context.Context, run string) (rev string, loading bool) {
	if h == nil {
		return "", false
	}
	e, err := h.entryContext(ctx, run)
	if err != nil {
		return "", false
	}
	if !e.loaded() {
		return "", true
	}
	if e.mu.LockContext(ctx) != nil {
		return "", false
	}
	h.refresh(e)
	rev = shortRevision(e.snap.Revision)
	loading = e.loading.Load() != nil
	e.mu.Unlock()
	return rev, loading
}

// An unbound draft after /clear must wait for the new rollout.
func (q *runQueue) observablePaste() *queueItem {
	it := q.pastedHead()
	if it == nil || it.DeliveryUnknown != "" || it.Native != nil || q.doc.CodexClear != nil {
		return nil
	}
	return it
}

type pastedCheck struct {
	sent, edited, changed bool
	rev                   string
	loading               bool
}

func (c pastedCheck) needsSubmission(t target) bool {
	return c.loading || c.rev != "" && c.rev != t.rev
}

// pastedSent scans the pasted head outside q.mu. On cancellation while
// reacquiring the lock, locked is false: the caller must leave the queue
// untouched, including its lock. Otherwise revalidate the same draft before
// advancing its cursor, even if the history scan found a matching prompt.
func (q *runQueue) pastedSent(ctx context.Context, t target) (check pastedCheck, locked bool) {
	it := q.observablePaste()
	if it == nil {
		return check, true
	}
	itemID, itemText, draft, mark := it.ID, it.Text, it.Pasted, *it.Pasted
	inputs := q.earlierInputs(t, mark)

	q.mu.Unlock()
	scanned, seen, edited, err := q.scanPasted(ctx, t, mark, itemText, inputs)
	if err == nil && seen && q.hub != nil && q.hub.s != nil {
		check.rev, check.loading = q.hub.s.agents.refreshRevContext(ctx, t.run)
	}
	if q.mu.LockContext(ctx) != nil {
		return pastedCheck{}, false
	}
	if err != nil {
		log.Printf("queue %s: pasted message transcript: %v", t.run, err)
		return pastedCheck{}, true
	}
	cur := q.observablePaste()
	if cur == nil || cur.ID != itemID || cur.Pasted != draft || *cur.Pasted != mark {
		return pastedCheck{}, true
	}
	check.sent, check.edited = seen, edited
	// Do not advance past a receipt until pastedOut commits it.
	if !seen {
		check.changed = mark.Offset != scanned.Offset || mark.Anchor != scanned.Anchor
		*cur.Pasted = scanned
	}
	return check, true
}

// pastedSentLocked performs the same check without releasing q.mu (used only
// while holding lockSubmit, to preserve q.mu -> lockSubmit lock ordering).
func (q *runQueue) pastedSentLocked(ctx context.Context, t target) (sent, edited bool) {
	it := q.observablePaste()
	if it == nil {
		return false, false
	}
	m := it.Pasted
	scanned, seen, anyEdited, err := q.scanPasted(ctx, t, *m, it.Text, q.earlierInputs(t, *m))
	if err != nil {
		log.Printf("queue %s: pasted message transcript: %v", t.run, err)
		return false, false
	}
	if !seen && scanned.Path != "" {
		*m = scanned
	}
	return seen, anyEdited
}

func (q *runQueue) scanPasted(ctx context.Context, t target, mark pastedMark, text string, inputs []queueInput) (pastedMark, bool, bool, error) {
	if mark.Launch != "" && mark.Launch != t.manifest.LaunchID || mark.Session != "" && mark.Session != t.session {
		return mark, false, false, nil
	}
	// syncPastedOwner pins the first available record under q.mu.
	st := statStamp(mark.Path)
	if !st.ok || st.transcriptID() != mark.File {
		return mark, false, false, nil
	}
	if st.size < mark.Offset {
		mark.Anchor = queueAnchor{At: mark.Offset}
		return mark, false, false, nil
	}
	seen, edited, next, err := mark.scanPrompt(text, inputs)
	if err == nil && seen && (edited || mark.Engine == "codex") {
		// Keep a candidate through a pending redraw while the draft is present.
		screen, screenErr := q.hub.s.screenContext(ctx, t.info.ID)
		empty := screenErr == nil &&
			(mark.Engine == "claude" && providers.ClaudeInputBoxEmptyWithDim(screen.Lines, screen.DimRows) ||
				mark.Engine == "codex" && providers.CodexInputBoxEmptyWithDim(screen.Lines, screen.DimRows))
		if !empty {
			return mark, false, false, nil
		}
	}
	// A pre-cursor native handoff uses the original paste boundary.
	// Advancing it would give that handoff another echo on every poll.
	// A paste that predates the rollout cannot have an earlier keyboard
	// echo. Retain zero on disk too, even after reading control records.
	if mark.Engine != "codex" || mark.Offset != 0 && len(inputs) == 0 && !seen {
		if next > mark.Offset && !seen {
			if mark.progress != nil && mark.progress.cursor.At == next {
				mark.Anchor = mark.progress.cursor
			} else {
				mark.Anchor = queueAnchorAt(mark.Path, next)
			}
		}
		mark.Offset = next
	}
	return mark, seen, edited, err
}

// pastedOut records that the pasted head went out from the terminal, for
// the queue view; q is locked. A submission timestamp in the same save lets
// callers with a stale pre-Enter target wait for the new turn to settle.
func (q *runQueue) pastedOut(t target, it queueItem, edited, markSubmitted bool) error {
	// The scan and screen read may have run outside q.mu.
	if err := it.Pasted.checkCurrent(t.run); err != nil {
		return err
	}
	before := q.doc
	if markSubmitted {
		q.submitted(time.Now(), nil)
	}
	q.doc.PastedOut = &pastedOut{ID: it.ID, Text: it.Text, At: time.Now().UTC(), Edited: edited}
	if err := q.completePTYWithOffset(t, it, true, "", 0, false); err != nil {
		q.doc = before
		return err
	}
	return nil
}

// pastedMarkOf is where t's transcript ends now, for a message about to be
// pasted.
func pastedMarkOf(t target) *pastedMark {
	mark := &pastedMark{At: time.Now().UTC(), Engine: t.engine, Launch: t.manifest.LaunchID, Session: t.session}
	if m, err := store.Manifest(t.run); err == nil {
		origin, binding := managedBinding(m)
		mark.Session, mark.Path = origin.Session, providers.SessionDir(providers.RunTranscriptFor(m, binding))
		st := statStamp(mark.Path)
		mark.File, mark.Offset = st.transcriptID(), st.size
	}
	return mark
}

func (mark *pastedMark) matchTranscript(m model.Manifest, b providers.Binding, firstPaste bool) bool {
	// Resolve only the live path. A directory in the saved path may now
	// be a symlink to another home containing a copy of this session.
	path := providers.SessionDir(providers.RunTranscriptFor(m, b))
	if mark.Path == "" {
		mark.Path, mark.Offset = path, 0
	} else if mark.Path != path {
		return false
	}
	// The path can precede the file. Bind the first record, then allow
	// appends but never a replacement or a lost cursor.
	st := statStamp(path)
	if st.size < mark.Offset || mark.File != (transcriptID{}) && mark.File != st.transcriptID() {
		return false
	}
	mark.File = st.transcriptID()
	if firstPaste {
		// A prompt appended during the first handshake predates this paste.
		mark.Offset = st.size
	}
	if mark.Engine == "" {
		mark.Engine = m.Profile.Engine
	}
	if mark.Session == "" && mark.Launch != "" {
		mark.Session = b.SessionID
	}
	return true
}

func (mark *pastedMark) checkCurrent(run string) error {
	return mark.bindCurrent(run, nil, false)
}

func (mark *pastedMark) bindCurrent(run string, clear *codexClear, firstPaste bool) error {
	if mark.Launch == "" && mark.Session == "" && mark.Path == "" {
		return nil
	}
	m, err := store.Manifest(run)
	if err != nil {
		return err
	}
	origin, binding := managedBinding(m)
	if mark.Launch != "" && mark.Launch != m.LaunchID || mark.Session != "" && mark.Session != origin.Session {
		return errWakeOrigin
	}
	if mark.Path == "" && clear != nil && clear.blocks(m, binding) {
		return nil // The cleared rollout cannot own a new paste.
	}
	if !mark.matchTranscript(m, binding, firstPaste) {
		return errWakeOrigin
	}
	return nil
}

func (h *queueHub) checkPTYOrigin(q *runQueue, t target, it queueItem, mark *pastedMark, firstPaste bool) error {
	if it.Target != nil {
		if err := h.checkIdentity(q, t, it); err != nil {
			return err
		}
	}
	if err := mark.bindCurrent(t.run, q.doc.CodexClear, firstPaste && t.interruptOrigin == nil); err != nil {
		return err
	}
	if t.interruptOrigin != nil {
		return mark.checkInterruptTurn()
	}
	return nil
}

// Keep the boundary from before Esc. A different turn may have started
// while the interrupt was waiting for the prompt, even in the same file.
func (mark *pastedMark) checkInterruptTurn() error {
	if mark.Path == "" {
		return nil
	}
	var changed bool
	var err error
	if mark.Engine == "codex" {
		_, err = providers.ScanCodexQueueEvents(mark.Path, mark.Offset, func(e providers.CodexQueueEvent) bool {
			changed = e.Kind == "start" || e.Kind == "prompt" || e.Kind == "response"
			return changed
		})
	} else {
		changed, _, err = providers.SawAnyPrompt(mark.Engine, mark.Path, mark.Offset)
	}
	if changed {
		return errHeld{"Agent 已进入新一轮，原来的打断请求已停止，请核对终端"}
	}
	return err
}

// target is where run's messages go right now.
type target struct {
	run        string
	info       ptyd.Info
	view       state.View
	rev        string    // the run's revision (changes with every native record)
	evidenceAt time.Time // a complete turn can fall between two reads of the same displayed state
	// engine is the run's CLI engine; it picks the paste-to-Enter wait.
	engine string
	// hold is why nothing may be written at all ("" when writing is safe).
	hold string
	// awaitingViewer distinguishes a live protected launch waiting for viewer
	// confirmation from a dead/exited terminal hold so when:"auto" can queue.
	awaitingViewer bool
	session        string
	userTurns      []userTurnView
	// prompt is the recogniser of the CLI's input box (providers.ComposerKind)
	// for a CLI without hooks; "" for claude/codex, whose state is exact.
	prompt string
	// asyncAskOnly is true when every outstanding question is Codex's native,
	// non-modal request_user_input_async. The private native marker, unlike the
	// public Async view, remains true after the turn ends with no answer.
	asyncAskOnly bool
	// name is the CLI's display name, for the hints below.
	name string
	// wait is why a CLI without hooks may not be typed into right now: its
	// empty input box is not on screen (an approval dialog may be, and an
	// Enter there would answer it, BG14-01), or Loom cannot recognise it at
	// all. Messages keep waiting; an explicit 「立即发送」 is refused by write,
	// which looks again right before it types.
	wait string
	// manifest is the run's manifest captured by targetOf so pre-write
	// transcript resolution avoids locking s.agents under q.mu.
	manifest model.Manifest
	// transcriptPath is lazily resolved on the first actual PTY write.
	transcriptPath     string
	transcriptResolved bool
	// An accepted Esc binds the follow-up paste, including native fallback.
	interruptOrigin *pastedMark
	releaseHoldAt   time.Time // the pause observed by this user action
}

// noHooks reports a CLI whose state comes from terminal signals only.
func noHooks(engine string) bool { return engine != "claude" && engine != "codex" }

// errNotAtPrompt is a write refused right before the paste: a CLI without
// hooks left its input box, or Claude Code / Codex shows a dialog. Nothing
// was written.
type errNotAtPrompt struct {
	msg    string
	dialog bool
}

func (e errNotAtPrompt) Error() string { return e.msg }

// errNoEnter is a paste whose Enter was not sent: the draft of a CLI without
// hooks was no longer in its input box, or a dialog took the screen of
// Claude Code / Codex.
type errNoEnter struct {
	msg    string
	dialog bool
}

func (e errNoEnter) Error() string { return e.msg }

// A dialog on the screen of Claude Code / Codex (D69, BG196-01): before the
// paste nothing is written (errNotAtPrompt), after it only the Enter is held
// back (errNoEnter).
const (
	dialogWait    = "Agent 正在等你确认或回答（画面上有对话框）"
	dialogNoEnter = "粘贴之后 Agent 弹出了对话框，回车没有发送；请在终端里查看"
)

// promptWait is why t's CLI (without hooks) may not be typed into now;
// settle as noHookWait's.
func (h *queueHub) promptWait(t target, settle bool) string {
	return h.promptWaitFor(context.Background(), t, settle, false)
}

func (h *queueHub) promptWaitFor(ctx context.Context, t target, settle, allowDraft bool) string {
	return h.s.noHookWait(ctx, t.prompt, t.name, t.info.ID, settle, allowDraft)
}

var errQueueLaunchChanged = errHeld{"Agent 已再次启动，等当前终端就绪后再发送"}

func queueLaunchChanged(info ptyd.Info, m model.Manifest) bool {
	meta := agentOf(info)
	return meta != nil && meta.Launch != "" && meta.Launch != m.LaunchID
}

// targetOf finds run's live terminal and its state; terms is the
// agentTerminals listing.
func (h *queueHub) targetOf(run string, terms map[string]ptyd.Info) (target, error) {
	return h.targetOfContext(context.Background(), run, terms)
}

func (h *queueHub) targetOfContext(ctx context.Context, run string, terms map[string]ptyd.Info) (target, error) {
	if err := ctx.Err(); err != nil {
		return target{}, err
	}
	info, ok := terms[run]
	if !ok {
		return target{hold: "Agent 的终端已关闭"}, errNoAgent
	}
	t := target{run: run, info: info}
	if !info.Alive {
		t.hold = "Agent 的终端已退出"
		return t, nil
	}
	if info.AwaitingViewer {
		t.awaitingViewer = true
		t.hold = "终端页面或 CLI 启动尚未确认，消息保留"
		return t, nil
	}
	v, m, err := h.s.agents.teamWithEvent(ctx, run, info.ID, nil, 0, false, nil)
	if err != nil {
		return t, err
	}
	if queueLaunchChanged(info, m) {
		return t, errQueueLaunchChanged
	}
	t.manifest = m
	t.view, t.rev, t.engine, t.session = v.View, v.Revision, v.Engine, v.Session
	t.evidenceAt = v.evidenceAt
	t.asyncAskOnly = t.engine == "codex" && len(v.Asks) > 0
	for _, ask := range v.Asks {
		if ask.Kind != "question" || !ask.async {
			t.asyncAskOnly = false
			break
		}
	}
	t.userTurns = v.UserTurns
	if noHooks(t.engine) {
		p := m.Profile
		t.prompt, t.name = providers.ComposerKind(p), p.Name
		if t.name == "" {
			t.name = p.Command
		}
		t.wait = h.s.noHookWait(ctx, t.prompt, t.name, info.ID, false, false)
	}
	// The CLI exited (loomd _agent recorded it) while the PTY still lives for
	// a moment: nothing reads the input as a prompt any more. Not the
	// done(interrupted) mark, which a turn the user aborted (Esc in Codex)
	// also sets while the CLI keeps running and takes messages.
	var rt model.Runtime
	if err := store.Read(run, "runtime.json", &rt); err != nil && !errors.Is(err, os.ErrNotExist) {
		return t, err
	}
	if rt.Exited != nil && (rt.LaunchID == "" || m.LaunchID == "" || rt.LaunchID == m.LaunchID) {
		t.hold = "Agent 已退出"
	}
	return t, nil
}

// autoHold is why queued messages wait for this target ("" to deliver).
func autoHold(t target, doc queueDoc, now time.Time) string {
	if t.hold != "" {
		return t.hold
	}
	if !doc.HeldAt.IsZero() {
		return heldAfterInterrupt
	}
	if i := nextLive(doc.Items); i >= 0 && (doc.Items[i].Native != nil || doc.Items[i].DeliveryUnknown != "") {
		return unknownDeliveryHold(doc.Items[i])
	}
	if i := nextLive(doc.Items); i >= 0 && doc.Items[i].Pasted != nil {
		return pastedHold
	}
	if f := doc.headFailure(); f != nil {
		wait := "稍后"
		if d := f.RetryAt.Sub(now); d > 0 {
			wait = fmt.Sprintf("%d 秒后", int(d.Round(time.Second)/time.Second))
		}
		return fmt.Sprintf("交给 Codex 自带队列失败（%d 次）：%s；%s自动重试，可撤回，或「立即发送」改为粘贴进终端", f.Count, f.Error, wait)
	}
	switch t.view.State {
	case state.Working:
		return "Agent 正在工作，完成后按顺序送达"
	case state.Waiting:
		return "Agent 在等你回答，回答后它继续工作，完成后再送达"
	case state.Error:
		// A scheduled message (「额度重置后」 and the like) is the user's
		// decision made for exactly this moment: it goes out like 「续跑」.
		if i := nextLive(doc.Items); i < 0 || doc.Items[i].NotBefore.IsZero() {
			return "Agent 出错停下了，点「立即发送」或「续跑」"
		}
	}
	if t.wait != "" {
		return t.wait
	}
	if justSubmitted(doc, t, now) {
		return "上一条刚发出，等 Agent 处理完"
	}
	return ""
}

// A transcript revision can change for unrelated tool events. Only a state
// transition or fresh, settled turn completion acknowledges the last submit.
func justSubmitted(doc queueDoc, t target, now time.Time) bool {
	if doc.SubmittedAt.IsZero() || now.Sub(doc.SubmittedAt) >= queueSettle {
		return false
	}
	if holding, known := submittedCodexHold(doc, t); known {
		return holding
	}
	if t.view.StateStartedAt.After(doc.SubmittedAt) {
		return false
	}
	return t.view.State != state.Done || t.view.Settling || !t.evidenceAt.After(doc.SubmittedAt)
}

// userFirst is why an automatic 「继续」 gives way to the user's own messages
// (AG-04): some are queued, one is being written right now (an 「打断并发送」
// in flight), or the last one with Enter went in and the Agent has not picked
// it up yet. "" lets the caller write. q is locked; the caller keeps it
// locked across its own write, so the queue cannot slip a message in between.
func userFirst(q *runQueue, t target, now time.Time) string {
	switch {
	case nextLive(q.doc.Items) >= 0:
		return "有排队消息，先送排队"
	case pendingCount(q.doc.Items) > 0:
		return parkedContinue
	case q.interrupting, justSubmitted(q.doc, t, now):
		return "刚送出你的消息，等 Agent 处理"
	}
	return ""
}

// dialogsVisible reports that every dialog the run's CLI can put in front of
// its input box reaches Loom as a waiting state, so "working" really means
// the input box takes a paste (AG-11). Claude Code reports its permission
// prompts through hooks; Codex only when it runs without approval dialogs
// (its approvals never reach Loom, and a paste on one is lost: BG29-01);
// other CLIs are not modelled and keep queueing.
func dialogsVisible(run string) bool {
	m, err := store.Manifest(run)
	if err != nil {
		return false
	}
	switch m.Profile.Engine {
	case "claude":
		return true
	case "codex":
		return providers.ApprovalsBypassed(m)
	}
	return false
}

// codexInputBoxOpen checks positive screen evidence that a working Codex CLI
// is currently focused inside its input box (never on an approval dialog).
// Fails closed on unreadable screens.
func (h *queueHub) codexInputBoxOpen(ctx context.Context, t target) bool {
	if t.engine != "codex" || t.info.ID == "" {
		return false
	}
	screen, err := h.s.screenContext(ctx, t.info.ID)
	if err != nil {
		return false
	}
	return providers.ComposerInBox("codex", screen.Lines, screen.CursorX, screen.CursorY)
}

// draftHold is why an automatic paste must wait although the Agent is idle
// (CMP-Q): the CLI's own input box holds text the user typed and has not
// sent, and a paste plus Enter would submit it together with the message.
// Only positive evidence holds (providers.ComposerDraft knows Claude Code's
// and Codex's prompt): another CLI, a screen loomd cannot read (an older
// ptyd) or one without a recognised prompt keeps the old behaviour rather
// than holding the queue forever. The loop looks again every QueueEvery, so
// the message goes out once the draft is sent or cleared.
func (h *queueHub) draftHold(t target) string {
	return h.draftHoldWithRepaint(context.Background(), t, true)
}

func screenHasDraft(engine string, screen ptyd.Screen) bool {
	if providers.ComposerDraftFull(engine, screen.Lines, screen.CursorX, screen.CursorY, screen.CursorHidden, screen.DimRows) {
		return true
	}
	if !screen.CursorHidden && providers.PromptEmptyCursor(engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return false
	}
	switch engine {
	case "claude":
		return providers.ClaudeInputBoxOpen(screen.Lines) && !providers.ClaudeInputBoxEmptyWithDim(screen.Lines, screen.DimRows)
	case "codex":
		return providers.CodexInputBoxOpen(screen.Lines) && !providers.CodexInputBoxEmptyWithDim(screen.Lines, screen.DimRows)
	default:
		return false
	}
}

const terminalDraftHold = "终端输入框里有你还没发出的内容；发出或清空后再自动送达"

func (h *queueHub) draftHoldWithRepaint(ctx context.Context, t target, allowRepaint bool) string {
	if t.engine != "claude" && t.engine != "codex" {
		return ""
	}
	screen, err := h.s.screenContext(ctx, t.info.ID)
	if err != nil {
		return ""
	}
	if !screenHasDraft(t.engine, screen) {
		return ""
	}
	if allowRepaint && ctx.Err() == nil {
		if fresh, ok := h.s.repaintAndRescreenContext(ctx, t.info.ID, screen); ok {
			if !screenHasDraft(t.engine, fresh) {
				return ""
			}
		}
	}
	return terminalDraftHold
}

// errorChatPromptIdle confirms that a live managed Claude/Codex terminal in
// state.Error is currently sitting cleanly at an idle, dialog-free prompt so
// an interactive Chat UI send can resume the conversation directly.
func (h *queueHub) errorChatPromptIdle(ctx context.Context, t target) bool {
	if t.hold != "" || !t.info.Alive || t.info.AwaitingViewer || t.info.ID == "" {
		return false
	}
	if t.engine != "claude" && t.engine != "codex" {
		return false
	}
	screen, err := h.s.screenContext(ctx, t.info.ID)
	if err != nil {
		return false
	}
	if screenNeedsRepaint(t.engine, screen) {
		if fresh, ok := h.s.repaintAndRescreenContext(ctx, t.info.ID, screen); ok {
			screen = fresh
		}
	}
	if providers.DialogShown(t.engine, screen.Lines) || (t.engine == "claude" && providers.ClaudePermissionShown(screen.Lines)) {
		return false
	}
	if providers.ComposerRunning(t.engine, screen.Lines, screen.CursorY) {
		return false
	}
	return providers.ComposerAtPrompt(t.engine, screen.Lines, screen.CursorY) ||
		(t.engine == "claude" && providers.ClaudeInputBoxEmptyWithDim(screen.Lines, screen.DimRows)) ||
		(t.engine == "codex" && providers.CodexInputBoxEmptyWithDim(screen.Lines, screen.DimRows))
}

// nativeHold is why a submitted message may not be handed to the Agent's own
// queue right now ("" when it may). Working is allowed — native Codex queueing
// exists for exactly that case — but a question the user has to answer and an
// errored turn are not: a message delivered there could answer the prompt.
// The one user-Chat exception is scoped to nativeAsyncChatDeliver, not this
// shared gate used by queued and automatic sources.
func nativeHold(t target) string {
	if t.hold != "" {
		return t.hold
	}
	switch t.view.State {
	case state.Waiting:
		return "Agent 在等你回答，回答后它继续工作，完成后再送达"
	case state.Error:
		return "Agent 出错停下了，点「立即发送」或「续跑」"
	}
	return ""
}

// errDialog refuses a write while Claude shows a permission dialog
// (BG86-01): an Enter there picks the highlighted option (often "Yes").
var errDialog = errHeld{"终端里有权限框还没回答（画面上有对话框）：请先在终端里批准或拒绝，消息没有发送"}

// errPasted is a write whose Enter was blocked by a permission dialog or
// cancellation. The text waits in the CLI's input box. The message stays first
// in the queue, marked pasted (keepPasted, BG129-01); it is never pasted
// again — a second paste would double it (BG103-04).
var errPasted = errHeld{"已写进 Agent 的输入框，没有按回车。请先核对终端并处理可能的权限框，再在排队消息里点「发送（回车）」或在终端里按回车"}

// permissionShown reports that t's Claude terminal shows a permission dialog
// now, whatever loomd's state says: the hook may still be on its way, or the
// user's keys made the state look answered. Only positive evidence counts (a
// screen loomd cannot read keeps the old behaviour, like draftHold).
func (h *queueHub) permissionShown(t target) bool {
	if t.engine != "claude" {
		return false
	}
	screen, err := h.s.screen(t.info.ID)
	return err == nil && providers.ClaudePermissionShown(screen.Lines)
}

func (h *queueHub) screenDialogBlock(t target, hooked, allowRepaint bool) (perm, dialog bool) {
	return h.screenDialogBlockContext(context.Background(), t, hooked, allowRepaint)
}

func (h *queueHub) screenDialogBlockContext(ctx context.Context, t target, hooked, allowRepaint bool) (perm, dialog bool) {
	if t.engine != "claude" && !hooked {
		return false, false
	}
	sc := h.inputScreen(ctx, t, false, allowRepaint)
	return sc.perm, hooked && sc.dialog
}

type queueInputScreen struct {
	ptyd.Screen
	perm, dialog, draft bool
}

// The draft, keyboard and dialog must describe the same frame, including
// when a repaint replaced the initial observation.
func (h *queueHub) inputScreen(ctx context.Context, t target, checkDraft, allowRepaint bool) queueInputScreen {
	screen, err := h.s.screenContext(ctx, t.info.ID)
	if err != nil {
		return queueInputScreen{}
	}
	eval := func(sc ptyd.Screen) queueInputScreen {
		return queueInputScreen{Screen: sc,
			perm:   t.engine == "claude" && providers.ClaudePermissionShown(sc.Lines),
			dialog: providers.DialogShown(t.engine, sc.Lines),
			draft:  checkDraft && screenHasDraft(t.engine, sc)}
	}
	sc := eval(screen)
	if allowRepaint && ctx.Err() == nil && (sc.draft || (sc.perm || sc.dialog) && screenNeedsRepaint(t.engine, screen)) {
		if fresh, ok := h.s.repaintAndRescreenContext(ctx, t.info.ID, screen); ok {
			return eval(fresh)
		}
	}
	return sc
}

// deliverPTY shares the pre-input claim and final receipt between ordinary
// sends and steers. Only unnumbered internal "now" calls own their own claim.
// The caller holds q.mu.
func (h *queueHub) deliverPTY(ctx context.Context, q *runQueue, t target, it queueItem, opt DeliverOptions) (DeliverResult, error) {
	run, steering := t.run, opt.When == "steer"
	persistPTY := opt.When != "now" || opt.User || opt.ID != "" || opt.attempt != nil || t.interruptOrigin != nil
	checkDraft := steering || (opt.When != "now" || opt.CheckDraft || opt.UserFirst || t.interruptOrigin != nil) && opt.Submit
	var path string
	var preOffset int64
	var hasPreOffset bool
	if steering {
		path = steerTranscript(t.manifest, q.doc.CodexClear)
		preOffset, hasPreOffset = transcriptEOF(path)
	} else if persistPTY {
		preOffset, hasPreOffset = t.preWriteTranscriptEOF()
	}
	if err := h.writePTYWith(ctx, q, t, it, persistPTY, checkDraft, opt); err != nil {
		if err == errPasted {
			p := cloneQueueItem(*q.pastedHead())
			return DeliverResult{Pasted: true, Item: &p, Note: errPasted.msg, Queue: h.viewContext(ctx, run, q, t)}, nil
		}
		var notAt errNotAtPrompt
		var noEnter errNoEnter
		switch {
		case errors.Is(err, errAgentInputUnknown) && persistPTY:
			it = q.markUnknown(it, err)
			if err := q.save(run); err != nil {
				return DeliverResult{}, markMaybeSent(err)
			}
			// An immediate send can lose its launch between the paste and
			// Enter. The caller needs the refusal as well as a durable receipt.
			var held errHeld
			if opt.When == "now" && errors.As(err, &held) {
				return DeliverResult{}, err
			}
			return DeliverResult{Item: &it, Queue: h.viewContext(ctx, run, q, t), Note: unknownDeliveryHold(it)}, nil
		case errors.As(err, &notAt):
			if steering {
				return h.enqueue(ctx, run, q, t, it, "没有插话："+notAt.msg+"，已排队")
			}
			if opt.When != "now" {
				// The box disappeared. Wait for it unless the queue is full,
				// in which case report the original on-screen refusal.
				res, err := h.enqueue(ctx, run, q, t, it, "")
				if !errors.Is(err, errQueueFull) {
					return res, err
				}
			}
			heldErr := error(errHeld{notAt.msg + "，没有写入"})
			if notAt.dialog {
				heldErr = withCode(heldErr, "dialog")
			}
			return DeliverResult{}, markNotSent(heldErr)
		case errors.As(err, &noEnter):
			q.doc.Notice = noEnter.msg
			var saveErr error
			if persistPTY {
				saveErr = q.completePTY(run, it, false, noEnter.msg)
			} else {
				saveErr = q.save(run)
			}
			if err := saveErr; err != nil {
				return DeliverResult{}, markMaybeSent(err)
			}
			heldErr := error(errHeld{noEnter.msg})
			if noEnter.dialog {
				heldErr = withCode(heldErr, "dialog_enter")
			}
			return DeliverResult{}, markMaybeSent(heldErr)
		case errors.Is(err, errDialog) && steering:
			return h.enqueue(ctx, run, q, t, it, "没有插话：终端里有权限框还没回答，已排队")
		case errors.Is(err, errDialog) && opt.When != "now":
			return h.enqueue(ctx, run, q, t, it, "终端里有权限框，没有写入，已排队")
		}
		return DeliverResult{}, err
	}
	if steering {
		q.recordSteer(it, t.engine, path, preOffset)
	}
	if persistPTY {
		if err := q.completePTYWithOffset(t, it, true, "", preOffset, hasPreOffset); err != nil {
			return DeliverResult{}, markMaybeSent(err)
		}
	} else if it.Submit {
		if err := q.save(run); err != nil {
			return DeliverResult{}, markMaybeSent(err)
		}
	}
	res := DeliverResult{Delivered: true, submittedAt: q.doc.SubmittedAt, terminalID: t.info.ID, Queue: h.viewContext(ctx, run, q, t)}
	if steering {
		res.Steered, res.Item = true, &it
	}
	return res, nil
}

// write pastes one message into t's terminal; q is locked. A CLI without
// hooks is looked at again right before the paste (errNotAtPrompt: nothing
// written) and before the Enter (errNoEnter: the draft stays in its input
// box, or wherever the dialog put it, and no key answers a dialog). Nothing
// is written onto a Claude permission dialog (errDialog: the caller keeps the
// message; the dialog swallows a paste, report r7), and the Enter is held
// back when one came up after the paste (errPasted: the text is in the
// input box; the message is kept first, marked pasted).
func (h *queueHub) write(q *runQueue, t target, it queueItem) (err error) {
	return h.writePTYWith(context.Background(), q, t, it, it.attempt != nil || indexOf(q.doc.Items, it.ID) >= 0, it.Submit, DeliverOptions{})
}

// persist protects queued items, immediate user messages and numbered
// requests. Internal unnumbered when:now calls retain their claim contract.
func (h *queueHub) writePTYWith(ctx context.Context, q *runQueue, t target, it queueItem, persist, checkDraft bool, opt DeliverOptions) (err error) {
	if err := ctx.Err(); err != nil {
		return markNotSent(err)
	}
	if it.Native != nil {
		return markNotSent(errHeld{nativeReadOnly})
	}
	if why := q.nativeUnknownHold(); why != "" {
		return markNotSent(errHeld{why})
	}
	if it.DeliveryUnknown != "" {
		return markNotSent(errHeld{unknownDeliveryHold(it)})
	}
	if q.switchingModel {
		return markNotSent(errHeld{modelSwitchHold})
	}
	defer func() {
		// Keep the refusal in the existing notice contract for every writer.
		// Ordinary write errors still propagate without becoming this refusal.
		if errors.Is(err, ptyd.ErrAgentInputUnsupported) {
			q.doc.Notice = err.Error()
		}
	}()
	if why := h.debateHold(t, it); why != "" {
		return markNotSent(errHeld{why})
	}
	termID := t.info.ID
	if termID != "" {
		unlock, err := h.s.lockSubmitContext(ctx, termID)
		if err != nil {
			return markNotSent(err)
		}
		defer unlock() // one writer from paste to Enter
	}
	// Pin one composer before reading the screen, including paste-only
	// attachments. Each input has its own daemon handshake.
	mark := t.interruptOrigin
	if mark == nil {
		mark = pastedMarkOf(t)
	}
	if q.doc.CodexClear.covers(mark.Launch, mark.Session, providers.TranscriptHome(mark.Engine, mark.Path)) {
		// The first paste into the fresh composer has no transcript yet.
		mark.Session, mark.Path, mark.File, mark.Offset = "", "", transcriptID{}, 0
	}
	if it.Target != nil {
		if err := h.checkIdentity(q, t, it); err != nil {
			return markNotSent(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return markNotSent(err)
	}
	pasted := false
	checkPastedOrigin := func() error {
		if opt.modelSwitch != nil {
			m, err := store.Manifest(t.run)
			if err != nil {
				return err
			}
			if !opt.modelSwitch.matchesRun(m) {
				return errWakeOrigin
			}
			return nil
		}
		return h.checkPTYOrigin(q, t, it, mark, !pasted)
	}
	// An accepted Esc already owns a durable claim. A later refusal
	// cannot roll the whole interrupt-and-send back to "not written".
	if persist && t.interruptOrigin == nil {
		queued, claimErr := q.claimPTY(t.run, it)
		if claimErr != nil {
			return markNotSent(claimErr)
		}
		defer func() {
			var noEnter errNoEnter
			if err == nil || err == errPasted || errors.As(err, &noEnter) {
				return // a caller records the successful paste/Enter by this ID
			}
			if errors.Is(err, errWakeOrigin) {
				if !pasted {
					if rerr := q.refusePTY(t.run, it, queued); rerr != nil {
						err = markMaybeSent(errors.Join(err, rerr))
					} else {
						err = markNotSent(err)
					}
				} else if !it.sessionFeedback() {
					err = fmt.Errorf("%w: 正文已粘贴，会话变化后没有按回车：%v", errAgentInputUnknown, err)
					q.markUnknown(it, err)
					err = markMaybeSent(err)
				} else {
					err = markMaybeSent(err)
				}
				return
			}
			if pasted || errors.Is(err, errAgentInputUnknown) {
				if !errors.Is(err, errAgentInputUnknown) {
					err = errors.Join(errAgentInputUnknown, err)
				}
				q.markUnknown(it, err)
				err = markMaybeSent(err)
				return
			}
			if rerr := q.refusePTY(t.run, it, queued); rerr != nil {
				err = markMaybeSent(errors.Join(err, rerr))
			}
		}()
	}
	// A separate handshake precedes each image, the caption and Enter.
	// A dialog between pastes stops the message without Enter. A transport
	// failure after any part was pasted leaves the whole delivery unknown.
	chipCount := 0
	preEmptyBox := false
	checkScreen := func() error {
		screen := h.inputScreen(ctx, t, !pasted && (checkDraft || it.Target != nil && it.Submit), !pasted)
		if screen.draft {
			return errNotAtPrompt{msg: terminalDraftHold}
		}
		if screen.perm || screen.dialog {
			if pasted {
				return errNoEnter{msg: dialogNoEnter, dialog: true}
			}
			if screen.perm {
				return errDialog
			}
			return errNotAtPrompt{msg: dialogWait, dialog: true}
		}
		if !pasted {
			mark.Keyboard = screen.Keyboard
			preEmptyBox = inputBoxEmpty(t.engine, screen.Screen)
			if opt.RefuseWorking && (providers.ComposerRunning(t.engine, screen.Lines, screen.CursorY) ||
				providers.ComposerRunning(t.engine, screen.Lines, -1) || providers.ComposerBusy(t.engine, screen.Lines)) {
				return errHeld{"Agent 正在运行，等这一轮结束后再切换模型"}
			}
			if len(it.Images) > 0 {
				chipCount = providers.CountComposerImageChips(t.engine, screen.Lines)
			}
		}
		return nil
	}
	checkPaste := func() error {
		if noHooks(t.engine) {
			keys, wait := h.s.noHookPrompt(ctx, t.prompt, t.name, termID, true, pasted || !it.Submit)
			if wait != "" {
				return errNotAtPrompt{msg: wait}
			}
			if !pasted {
				mark.Keyboard = keys
			}
		} else {
			wait := errNotAtPrompt{msg: waitingRefusal, dialog: true}
			if err := h.s.writeUnlessWaiting(ctx, t.run, termID, t.info.InputAt, wait, checkScreen); err != nil {
				return err
			}
		}
		return checkPastedOrigin()
	}
	paste := func(data []byte) error {
		if err := ctx.Err(); err != nil {
			return markNotSent(err)
		}
		pasteCtx := ctx
		if pasted && it.Submit && mark.Keyboard.ID == "" {
			// A later paste overwrites a legacy daemon's last input time.
			pasteCtx = ptyd.WithKeyboard(ctx, mark.Keyboard, mark.At)
		}
		err := queueWriteAgentInput(h.s, pasteCtx, t.info, data, true, checkPaste)
		if err == nil && mark.Keyboard.ID == "" {
			// Legacy InputAt includes our own paste. Only later input
			// invalidates an opaque draft.
			mark.At = time.Now().UTC()
		}
		if err == nil && !opt.RefuseWorking {
			// An ordinary queue delivery owns the whole message after
			// its first paste. Synchronous /model may still stop at a draft.
			ctx = context.Background()
		}
		return err
	}
	var preTextLines []string
	for _, img := range it.Images {
		if err = paste(bracketedPaste(img + " ")); err != nil {
			if pasted {
				return markMaybeSent(err)
			}
			return err
		}
		// A later image, text, identity, or Enter failure must not replay earlier pastes.
		pasted = true
		var screen ptyd.Screen
		chipCount, screen, err = h.s.waitImagePaste(ctx, termID, t.engine, chipCount)
		if err != nil {
			return markMaybeSent(err)
		}
		preTextLines = screen.Lines
		if t.engine == "claude" && chipCount == len(it.Images) {
			mark.ImageChips = providers.PasteImageChips(screen.Lines, chipCount)
		}
	}
	hasText := strings.TrimSpace(it.Text) != ""
	if len(it.Images) > 0 && it.Text != "" && len(preTextLines) == 0 && (t.engine == "claude" || t.engine == "codex") {
		if snap, serr := h.s.screenContext(ctx, termID); serr == nil {
			preTextLines = snap.Lines
		}
	}
	if it.Text != "" {
		if err = paste(bracketedPaste(it.Text)); err != nil {
			if pasted {
				return markMaybeSent(err)
			}
			return err
		}
		// A later identity or Enter refusal must not replay this successful paste.
		pasted = true
	}
	if !hasText {
		preTextLines = nil
	}
	hasContent := len(it.Images) > 0 || hasText
	if it.Submit {
		// Only a fully acknowledged paste can be recovered with Enter alone.
		keepPasted := func() error {
			if err := q.keepPasted(t.run, it, mark); err != nil {
				return markMaybeSent(err)
			}
			return errPasted
		}
		delay := h.s.timing.enterDelay(t.engine)
		if ctx.Done() == nil {
			time.Sleep(delay)
		} else if h.s.sleepContext(ctx, delay) != nil {
			if err := checkPastedOrigin(); err != nil {
				return markMaybeSent(err)
			}
			return keepPasted()
		}
		sawEchoedDraft := false
		if preEmptyBox && hasContent && (t.engine == "claude" || t.engine == "codex") {
			var waitErr error
			sawEchoedDraft, waitErr = h.s.waitPasteRendered(ctx, termID, t.engine, mark.Keyboard, preTextLines)
			if waitErr != nil {
				if err := checkPastedOrigin(); err != nil {
					return markMaybeSent(err)
				}
				return keepPasted()
			}
		}
		if err := h.submitPTY(ctx, q, t, it, mark, checkPastedOrigin, sawEchoedDraft); err != nil {
			if noHooks(t.engine) && errors.Is(err, errKeyboardChanged) {
				return markMaybeSent(errNoEnter{msg: errKeyboardChanged.msg})
			}
			var noEnter errNoEnter
			if errors.As(err, &noEnter) {
				return markMaybeSent(err)
			}
			if errors.Is(err, errWakeOrigin) {
				return markMaybeSent(err)
			}
			if err == errPasted || isNotSent(err) {
				if err := checkPastedOrigin(); err != nil {
					return markMaybeSent(err)
				}
				return keepPasted()
			}
			return markMaybeSent(err)
		}
	}
	q.doc.Notice = ""
	if opt.modelSwitch == nil {
		h.maybeWatchQueuedClaudeModelSwitch(t, it, q.doc.SubmittedAt)
	}
	return nil
}

func parseQueuedClaudeModelSwitch(text string) (string, bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/model ") {
		return "", false
	}
	id, err := validateSwitchModelID(strings.TrimPrefix(trimmed, "/model "))
	if err != nil {
		return "", false
	}
	return id, true
}

// maybeWatchQueuedClaudeModelSwitch spawns a bounded background watcher when a
// managed Claude queued item with Source == "model" (e.g. ChatUI's
// "本轮结束后切换" queue-slash) is delivered to the PTY. It reuses the same
// Ph.drops() delay, lockSubmit, and origin/session/transcript safety guards as
// confirmClaudeModelSwitch, syncing manifest.Profile and publishing agentEvent
// once Claude records "Set model to".
func (h *queueHub) maybeWatchQueuedClaudeModelSwitch(t target, it queueItem, submittedAt time.Time) {
	if h == nil || h.s == nil || h.s.PTY == nil || t.engine != "claude" || t.info.ID == "" || t.run == "" {
		return
	}
	if !it.Submit || it.Source != "model" || len(it.Images) > 0 {
		return
	}
	modelID, ok := parseQueuedClaudeModelSwitch(it.Text)
	if !ok {
		return
	}
	wait := queuedModelSwitchWait
	if modelSwitchWait < wait {
		wait = modelSwitchWait
	}
	if wait <= 0 {
		return
	}
	m, err := store.Manifest(t.run)
	if err != nil {
		return
	}
	origin, binding := managedBinding(m)
	command := newModelSwitchTarget(origin, m.LaunchID, providers.RunTranscriptFor(m, binding))
	command.submittedAt = submittedAt
	if command.submittedAt.IsZero() {
		command.submittedAt = time.Now()
	}
	s := h.s
	run, termID, ws := t.run, t.info.ID, m.WorkspaceID
	s.goBG(func() {
		parent := s.ctx
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, wait)
		defer cancel()
		out, ok, cancelled := s.waitModelSwitchContext(ctx, termID, command, wait)
		if cancelled || !ok {
			return
		}
		if strings.HasPrefix(out, "Set model to") {
			if err := s.syncManagedClaudeModel(run, modelID, command); err != nil {
				if !errors.Is(err, errWakeOrigin) {
					log.Printf("agent %s: sync queued model selection: %v", run, err)
				}
				return
			}
			if s.agents != nil {
				s.agents.publish(agentEvent{Run: run, WS: ws})
			}
		}
		if s.queue != nil {
			s.queue.kick(run)
		}
	})
}

// The final check runs after Enter's own daemon handshake. A previously
// pasted message may be submitted only while the exact draft is still there.
func (h *queueHub) checkEnter(ctx context.Context, t target, it queueItem, mark *pastedMark, keys ptyd.KeyboardState) error {
	if noHooks(t.engine) {
		draft := it.Text
		if draft == "" && len(it.Images) > 0 {
			draft = it.Images[len(it.Images)-1]
		}
		if wait := h.s.noHookEnterWait(ctx, t.prompt, t.name, t.info.ID, draft, keys); wait != "" {
			return errNoEnter{msg: wait + "；在终端里处理后自己按回车"}
		}
		return nil
	}
	return h.s.writeUnlessWaiting(ctx, t.run, t.info.ID, t.info.InputAt, errHeld{waitingRefusal}, func() error {
		screen := h.inputScreen(ctx, t, false, it.Pasted != nil)
		if screen.perm || screen.dialog && it.Pasted != nil {
			return errDialog
		}
		if screen.dialog {
			return errNoEnter{msg: dialogNoEnter, dialog: true}
		}
		if screen.Keyboard != keys {
			return errKeyboardChanged
		}
		if mark.ImageChips != "" {
			if chips := providers.PasteImageChips(screen.Lines, len(it.Images)); chips != "" && chips != mark.ImageChips {
				return errKeyboardChanged
			}
		}
		if it.Pasted == nil {
			return nil
		}
		placeholder := mark.Placeholder
		if keys.ID == "" && t.info.InputAt.After(mark.At) {
			// A number can be reused after Ctrl+U. Fully visible restored
			// text can still match on an explicit confirmation.
			if len(it.Images) > 0 {
				return errKeyboardChanged
			}
			placeholder = ""
		}
		if keys.ID != "" && keys == mark.Keyboard && placeholder == "" && strings.Contains(it.Text, "\n") {
			// The permission dialog can cover a fold until confirmation.
			placeholder = providers.PastePlaceholderWithImages(t.engine, screen.Lines, it.Text, len(it.Images))
		}
		if keys.ID == "" && len(it.Images) > 0 && mark.ImageChips == "" && t.info.InputAt.IsZero() {
			return errKeyboardChanged
		}
		switch providers.PastedInBoxWithImages(t.engine, screen.Lines, it.Text, placeholder, len(it.Images)) {
		case providers.PasteExact:
			return nil
		case providers.PasteEdited:
			return errHeld{"输入框里的内容和这条不一样（在终端里改过），没有按回车：在终端里自己按回车，或清掉后撤回这条"}
		case providers.PasteGone:
			return errHeld{"输入框里已经没有这段文字（可能已在终端里清掉或改写），没有按回车：请撤回这条，需要的话重新发送"}
		case providers.PasteUnverified:
			return errHeld{"输入框里是折叠的长粘贴，确认不了是不是这条，没有按回车：请在终端里自己按回车"}
		default:
			return errHeld{"终端里看不到 Agent 的输入框，没有按回车：回到输入框后再试"}
		}
	})
}

// A clear can take effect even if loomd dies before the Enter acknowledgement.
// Save its fence at the existing queue checkpoint before writing the key.
func (h *queueHub) submitPTY(ctx context.Context, q *runQueue, t target, it queueItem, mark *pastedMark, checkOrigin func() error, retryOnStuckDraft bool) error {
	keys, since := mark.Keyboard, mark.At
	// An explicit confirmation may approve restored, readable text. Its
	// own handshake is still a race window. Never rebind a fold or an image.
	if it.Pasted != nil && len(it.Images) == 0 {
		confirm := time.Now()
		if sc, err := h.s.screenContext(ctx, t.info.ID); err == nil && (keys.ID == "" || sc.Keyboard.ID == keys.ID) &&
			providers.PastedInBox(t.engine, sc.Lines, it.Text, "") == providers.PasteExact {
			keys, since = sc.Keyboard, confirm
		}
	}
	ctx = ptyd.WithKeyboard(ctx, keys, since)
	check := func() error {
		if err := h.checkEnter(ctx, t, it, mark, keys); err != nil {
			return err
		}
		return checkOrigin()
	}
	maybeRetry := func(postEnterAt time.Time) {
		if !retryOnStuckDraft || !h.s.shouldRetrySubmitEnter(ctx, t.info.ID, t.engine, keys) {
			return
		}
		retryCtx := ptyd.WithKeyboard(ctx, keys, postEnterAt)
		_ = queueWriteAgentInput(h.s, retryCtx, t.info, []byte("\r"), true, func() error {
			if err := check(); err != nil {
				return err
			}
			sc, err := h.s.screenContext(retryCtx, t.info.ID)
			if err != nil || screenShowsDialog(t.engine, sc) || sc.Keyboard != keys || !screenHasDraft(t.engine, sc) {
				return errSubmitRetrySkip
			}
			return nil
		})
	}
	if t.engine != "codex" || !it.clearsSession(t.engine) {
		if ctx.Err() != nil {
			return errPasted
		}
		q.compactInputs(t, *mark)
		// Keep the submit boundary after the final handshake.
		var input *queueInput
		var at time.Time
		err := queueWriteAgentInput(h.s, ctx, t.info, []byte("\r"), true, func() error {
			if err := check(); err != nil {
				return err
			}
			input = queueInputOf(t.manifest, it.Text, q.doc.CodexClear, it.Images...)
			at = time.Now()
			return nil
		})
		if err == nil {
			q.submitted(at, q.submissionInput(it.ID, input))
		}
		// A lost acknowledgement may still be followed by an echo.
		// Reserve it even after the user dismisses the unknown receipt.
		if input != nil && (err == nil || errors.Is(err, errAgentInputUnknown)) {
			q.doc.inputs = append(q.doc.inputs, *input)
		}
		if err == nil {
			maybeRetry(time.Now().UTC())
		}
		return err
	}

	before := q.doc
	// The cached team target can still name a previous conversation.
	if b := providers.LiveCodexBinding(t.manifest); b.SessionID != "" {
		q.doc.CodexClear = &codexClear{
			Session: b.SessionID, Launch: t.manifest.LaunchID,
			Home: providers.SessionDir(providers.RunSessionHomeFor(t.manifest, b)),
		}
		q.submitted(time.Time{}, nil)
		if err := q.writeOrdinaryDoc(t.run); err != nil {
			q.doc = before
			return fmt.Errorf("保存会话切换状态失败，没有按回车：%w", err)
		}
	}
	// The durable fence protects later writes. The check for this Enter
	// must still see the conversation to which /clear itself was pasted.
	fenced := q.doc
	q.doc = before
	err := queueWriteAgentInput(h.s, ctx, t.info, []byte("\r"), true, check)
	if err != nil && !errors.Is(err, errAgentInputUnknown) {
		if fenced.CodexClear != before.CodexClear {
			if saveErr := q.writeOrdinaryDoc(t.run); saveErr != nil {
				q.doc = fenced
				return errors.Join(err, saveErr)
			}
		}
		return err
	}
	if err == nil {
		maybeRetry(time.Now().UTC())
	}
	q.doc = fenced
	q.submitted(time.Time{}, nil)
	return err
}

// waitImagePaste pauses after pasting a native image path into a CLI so async
// disk reads render an [Image #N] chip before the next image, text, or Enter.
// Exits immediately once the chip count increases or a dialog takes the screen;
// the caller retains the partial paste on cancellation or shutdown.
func (s *Server) waitImagePaste(ctx context.Context, termID, engine string, beforeCount int) (int, ptyd.Screen, error) {
	if err := s.sleepContext(ctx, s.timing.ImagePasteGap); err != nil {
		return beforeCount + 1, ptyd.Screen{}, err
	}
	if (engine != "claude" && engine != "codex") || termID == "" {
		return beforeCount + 1, ptyd.Screen{}, nil
	}
	deadline := time.Now().Add(s.timing.ImagePasteSettle)
	for {
		screen, err := s.screenContext(ctx, termID)
		if err != nil {
			return beforeCount + 1, ptyd.Screen{}, nil
		}
		if providers.DialogShown(engine, screen.Lines) || (engine == "claude" && providers.ClaudePermissionShown(screen.Lines)) {
			return beforeCount, ptyd.Screen{}, nil
		}
		if n := providers.CountComposerImageChips(engine, screen.Lines); n > beforeCount {
			return n, screen, nil
		}
		if !time.Now().Before(deadline) {
			return beforeCount + 1, screen, nil
		}
		wait := 25 * time.Millisecond
		if rem := time.Until(deadline); rem < wait {
			wait = rem
		}
		if err := s.sleepContext(ctx, wait); err != nil {
			return beforeCount + 1, ptyd.Screen{}, err
		}
	}
}

// notePlaceholder records the placeholder a folded paste got, at the first
// look that sees the box holding only it.
func (h *queueHub) notePlaceholder(ctx context.Context, t target, it *queueItem) {
	if it.Pasted.Keyboard.ID != "" || t.info.InputAt.After(it.Pasted.At) ||
		it.Pasted.Placeholder != "" || t.engine != "claude" || !strings.Contains(it.Text, "\n") || t.info.ID == "" {
		return
	}
	screen, err := h.s.screenContext(ctx, t.info.ID)
	if err != nil {
		return
	}
	if providers.ClaudePermissionShown(screen.Lines) || providers.DialogShown(t.engine, screen.Lines) {
		return
	}
	it.Pasted.Placeholder = providers.PastePlaceholderWithImages(t.engine, screen.Lines, it.Text, len(it.Images))
}

// enterPasted sends only the missing Enter. As in pastedSent, a false
// locked result means the caller no longer owns q.mu.
func (h *queueHub) enterPasted(ctx context.Context, q *runQueue, t target, it queueItem) (sent, locked bool, err error) {
	if it.Target != nil {
		if err := h.checkIdentity(q, t, it); err != nil {
			return false, true, markNotSent(err)
		}
	}
	if why := h.debateHold(t, it); why != "" {
		return false, true, markNotSent(errHeld{why})
	}
	var scan pastedCheck
	if p := q.pastedHead(); p != nil && p.ID == it.ID {
		if parked, err := q.syncPastedOwner(&t); err != nil {
			return false, true, markNotSent(err)
		} else if parked {
			return false, true, markNotSent(errHeld{detachedQueueHold})
		}
		scan, locked = q.pastedSent(ctx, t)
		if !locked {
			return false, false, ctx.Err()
		}
	}
	sent, err = h.submitPasted(ctx, q, t, it, scan)
	return sent, true, err
}

// Recheck the queue after scanning outside its lock. Only submit an exact
// match in the original composer, never an edited draft or a new session.
func (h *queueHub) submitPasted(ctx context.Context, q *runQueue, t target, it queueItem, scan pastedCheck) (sent bool, err error) {
	if q.interrupting {
		return false, markNotSent(errHeld{"「打断并发送」还在进行，稍后再试"})
	}
	if q.switchingModel {
		return false, markNotSent(errHeld{modelSwitchHold})
	}
	if q.heldNow() && q.doc.HeldAt != t.releaseHoldAt {
		return false, markNotSent(errHeld{heldAfterInterrupt})
	}
	if why := q.nativeUnknownHold(); why != "" {
		return false, markNotSent(errHeld{why})
	}
	idx := indexOf(q.doc.Items, it.ID)
	if idx < 0 {
		if slices.Contains(q.doc.Sent, it.ID) {
			return true, nil
		}
		return false, markNotSent(errHeld{"这条排队消息已变化或被撤回，没有按回车"})
	}
	cur := q.doc.Items[idx]
	if cur.Native != nil {
		return false, markNotSent(errHeld{nativeReadOnly})
	}
	if cur.DeliveryUnknown != "" {
		return false, markNotSent(errHeld{unknownDeliveryHold(cur)})
	}
	if cur.Pasted == nil || cur.Pasted != it.Pasted {
		return false, markNotSent(errHeld{"这条排队消息已变化或被撤回，没有按回车"})
	}
	if p := q.pastedHead(); p != nil && p.ID != cur.ID {
		return false, markNotSent(errHeld{pastedHold})
	}
	if scan.sent {
		return true, q.pastedOut(t, cur, scan.edited, scan.needsSubmission(t))
	}
	it = cur
	if it.Parked {
		return false, markNotSent(errHeld{detachedQueueHold})
	}
	if t.info.ID != "" {
		unlock, err := h.s.lockSubmitContext(ctx, t.info.ID)
		if err != nil {
			return false, markNotSent(err)
		}
		defer unlock()
	}
	checkDraftOwner := func() error {
		err := h.checkPTYOrigin(q, t, it, it.Pasted, false)
		if errors.Is(err, errWakeOrigin) {
			return errHeld{detachedQueueHold}
		}
		return err
	}
	if err := checkDraftOwner(); err != nil {
		return false, markNotSent(err)
	}
	if why := h.debateHold(t, it); why != "" {
		return false, markNotSent(errHeld{why})
	}
	if p := q.pastedHead(); p != nil && p.ID == it.ID {
		if out, edited := q.pastedSentLocked(ctx, t); out {
			return true, q.pastedOut(t, it, edited, true)
		}
	}
	queued, err := q.claimPTY(t.run, it)
	if err != nil {
		return false, markNotSent(err)
	}
	if err := h.submitPTY(ctx, q, t, it, it.Pasted, checkDraftOwner, false); err != nil {
		if !errors.Is(err, errAgentInputUnknown) {
			if rerr := q.refusePTY(t.run, it, queued); rerr != nil {
				return false, markMaybeSent(errors.Join(err, rerr))
			}
			if isNotSent(err) {
				return false, err
			}
		}
		return false, markMaybeSent(err)
	}
	h.maybeWatchQueuedClaudeModelSwitch(t, it, q.doc.SubmittedAt)
	return false, nil
}

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// bracketedPaste is the one way text goes between the paste markers. Both
// markers are removed from the text first (until none is left: removing one
// can join the pieces around it into another), so the text cannot end the
// paste early and have the rest typed as keys. Callers that also clean control
// characters keep doing so; this is the last line.
func bracketedPaste(text string) []byte {
	for {
		clean := strings.ReplaceAll(strings.ReplaceAll(text, pasteStart, ""), pasteEnd, "")
		if clean == text {
			return []byte(pasteStart + text + pasteEnd)
		}
		text = clean
	}
}

func (h *queueHub) debateHold(t target, it queueItem) string {
	d := h.s.debate()
	if it.Source != debateSource || d == nil {
		return ""
	}
	return d.queueHold(t, it.ID)
}

// Automatic feedback waits for page drafts, even before native delivery.
// Skip held feedback during selection so the user's own messages can go first.
// Debate messages keep their own hold, including their participant checks.
func (h *queueHub) automaticPageHold(t target, it queueItem) string {
	if it.Source == debateSource {
		return ""
	}
	if it.sessionFeedback() {
		return h.s.pageDraftHold(t.info.ID)
	}
	if it.Target == nil || !it.Submit {
		return ""
	}
	switch it.Source {
	case "paste-image", "drop", "ios", "chat", "composer", "reference", "note", "quick-command":
		return ""
	}
	return h.s.pageDraftHold(t.info.ID)
}

// parkedHold explains messages parked by BG68-01 when nothing else waits.
// parkedContinue is why an automatic 「继续」 gives way to parked messages:
// the user decides what goes into the cleared conversation.
const parkedContinue = "打断前排队的消息在等你决定（会话已清空），没有自动续跑"

const parkedHold = "会话已清空（/clear）：打断前排队的消息不会自动送进新会话，点「立即发送」确认送出，或撤回"

const detachedQueueHold = "消息仍归属原会话，可查看全文或撤回"

// errUserFirst is a UserFirst delivery that gave way to the user's messages.
type errUserFirst struct{ msg string }

func (e errUserFirst) Error() string { return e.msg }

// errHeld is a refused write: the terminal is not running the Agent, or a
// dialog on its screen waits for the user.
type errHeld struct{ msg string }

func (e errHeld) Error() string { return e.msg }

// waitingRefusal is the 409 of an explicit immediate write while the Agent
// waits on a question or permission prompt (AG-03).
const waitingRefusal = "Agent 正在等你回答，请先回答或改为排队"

// exited reports whether t's hold comes from an exited/dead CLI or terminal
// rather than a live awaitingViewer startup hold.
func (t target) exited() bool {
	return t.hold != "" && !(t.awaitingViewer && t.info.Alive)
}

func (t target) ended() bool {
	return t.info.ID == "" || !t.info.Alive || t.exited()
}

func holdErr(t target, msg string) error {
	err := error(errHeld{msg})
	if t.exited() {
		return withCode(err, "terminal_exited")
	}
	return err
}

// nowHold is why an explicit immediate write is refused ("" to write): the
// terminal no longer runs the Agent, or the Agent waits on the user.
func nowHold(t target) string {
	if t.hold != "" {
		return t.hold + "，没有写入"
	}
	if t.view.State == state.Waiting {
		return waitingRefusal
	}
	return ""
}

func nowHoldErr(t target) error {
	if t.hold != "" {
		return holdErr(t, t.hold+"，没有写入")
	}
	if t.view.State == state.Waiting {
		return errHeld{waitingRefusal}
	}
	return nil
}

// heldNow reports the interrupt hold; q is locked. Deliver reads it for
// loomd's own 「续跑」 (UserFirst) under the lock its write holds
// (BG411-01).
func (q *runQueue) heldNow() bool { return !q.doc.HeldAt.IsZero() }

// errInterruptHeld is a UserFirst delivery refused because 「打断」 stopped
// the run.
type errInterruptHeld struct{}

func (errInterruptHeld) Error() string { return heldContinue }

// heldAfterInterrupt is the queue's hold after 「打断」 (queueDoc.HeldAt).
const heldAfterInterrupt = "已打断：排队的消息（含自动回传）暂停送达，你发新消息、在终端里回车或点「立即发送」后继续"
