package server

// A native handoff is history on the original queue item. The conservative
// record reaches disk before the CLI can receive input; only an explicit ACK
// promotes it to accepted. Neither state is ever a sendable queue entry.
import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
)

type nativeHandoff struct {
	State          string `json:"state"`
	Note           string `json:"note"`
	home, terminal string // persisted by sessionQueueItem, never in the wire view
	input          *queueInput
}

const (
	nativeAccepted      = "accepted"
	nativeUnknown       = "unknown"
	nativeAcceptedMax   = 20
	nativeAcceptedNote  = "Codex 已接收；原生会话记录将在 Codex 开始处理后显示"
	nativePreparingNote = "接收结果未知，请查看原会话；已停止重试和再次发送"
	nativeReadOnly      = "这是只读原生交接记录，不能编辑、再次发送或撤回；移除 Argo 记录不会撤回 Codex 消息"
)

func (it queueItem) nativeAccepted() bool {
	return it.Native != nil && it.Native.State == nativeAccepted
}
func pendingCount(items []queueItem) int {
	return len(items) - nativeCount(items)
}
func nativeCount(items []queueItem) int {
	n := 0
	for _, it := range items {
		if it.Native != nil {
			n++
		}
	}
	return n
}
func unknownCount(items []queueItem) int {
	n := 0
	for _, it := range items {
		if it.DeliveryUnknown != "" || (it.Native != nil && !it.nativeAccepted()) {
			n++
		}
	}
	return n
}

// pruneNativeAccepted retains at most maxKeep accepted native handoff records
// in q.doc.Items, archiving evicted rows in q.hidden via retainQueueAttempt.
// Unknown handoffs, uncertain PTY rows, and keepID are never evicted. q is locked.
func (q *runQueue) pruneNativeAccepted(maxKeep int, keepID string) int {
	if maxKeep < 0 {
		maxKeep = 0
	}
	accepted := 0
	for _, it := range q.doc.Items {
		if it.nativeAccepted() && it.DeliveryUnknown == "" {
			accepted++
		}
	}
	need := accepted - maxKeep
	if need <= 0 {
		return 0
	}
	out := make([]queueItem, 0, len(q.doc.Items))
	removed := 0
	for _, it := range q.doc.Items {
		if removed < need && it.nativeAccepted() && it.DeliveryUnknown == "" && it.ID != keepID {
			q.retainQueueAttempt(it, false, "")
			removed++
			continue
		}
		out = append(out, it)
	}
	if removed > 0 {
		q.doc.Items = out
	}
	return removed
}

// makeRoomFromNativeAccepted evicts the oldest accepted native handoff records
// until len(q.doc.Items) <= maxItems (or no accepted records remain). Unknown
// handoffs and pending items are never evicted. q is locked.
func (q *runQueue) makeRoomFromNativeAccepted(maxItems int) int {
	if maxItems < 0 {
		maxItems = 0
	}
	need := len(q.doc.Items) - maxItems
	if need <= 0 {
		return 0
	}
	out := make([]queueItem, 0, len(q.doc.Items))
	removed := 0
	for _, it := range q.doc.Items {
		if removed < need && it.nativeAccepted() && it.DeliveryUnknown == "" {
			q.retainQueueAttempt(it, false, "")
			removed++
			continue
		}
		out = append(out, it)
	}
	if removed > 0 {
		q.doc.Items = out
	}
	return removed
}

func (q *runQueue) nativeUnknownHold() string {
	for _, it := range q.doc.Items {
		if it.Native != nil && !it.nativeAccepted() {
			return unknownDeliveryHold(it)
		}
	}
	return ""
}

// native wraps nativeDeliver for callers that do not track the changed flag
// directly (such as agent_resume.go, which notifies after releasing q.mu).
func (h *queueHub) native(run string, q *runQueue, t target, it queueItem) (bool, error) {
	handled, _, err := h.nativeDeliver(run, q, t, it)
	return handled, err
}

// nativeDeliver is shared by idle, working, explicit send and flush. q is locked.
// handled means the item is retained as accepted/unknown, not delivered chat.
// changed reports that callers must invoke h.changed after unlocking q.mu.
func (h *queueHub) nativeDeliver(run string, q *runQueue, t target, it queueItem) (bool, bool, error) {
	return h.nativeDeliverMode(run, q, t, it, false)
}

// nativeAsyncChatDeliver is the narrow exception for Server.Deliver after it
// has verified a user's ordinary Chat UI auto-send. All other callers retain
// nativeHold's waiting-question refusal, including queued automatic sources.
func (h *queueHub) nativeAsyncChatDeliver(run string, q *runQueue, t target, it queueItem) (bool, bool, error) {
	return h.nativeDeliverMode(run, q, t, it, true)
}

// deliverAsyncChat gives the CLI sole ownership of delivery timing for this
// scoped Chat exception. It never steers or writes the PTY: unsupported native
// queueing leaves the item in Argo's queue under the original waiting holds.
// q is locked. nativeChanged tells Deliver to publish a retained handoff.
func (h *queueHub) deliverAsyncChat(run string, q *runQueue, t target, it queueItem) (res DeliverResult, nativeChanged bool, err error) {
	handled, changed, err := h.nativeAsyncChatDeliver(run, q, t, it)
	if err != nil {
		return DeliverResult{}, changed, err
	}
	if handled {
		item := cloneQueueItem(q.doc.Items[indexOf(q.doc.Items, it.ID)])
		return DeliverResult{Item: &item, Queue: h.view(run, q, t)}, true, nil
	}
	res, err = h.enqueue(run, q, t, it, "")
	return res, changed, err
}

func (h *queueHub) nativeDeliverMode(run string, q *runQueue, t target, it queueItem, asyncChat bool) (bool, bool, error) {
	if it.Native != nil {
		return true, false, markNotSent(errHeld{nativeReadOnly})
	}
	hold := nativeHold(t)
	if asyncChat && isInteractiveChatSource(it.Source) && t.engine == "codex" && t.view.State == state.Waiting && t.asyncAskOnly && t.hold == "" {
		hold = ""
	}
	if !it.Submit || len(it.Images) > 0 || h.s.Native == nil || t.engine != "codex" || hold != "" {
		return false, false, nil
	}
	if why := q.nativeUnknownHold(); why != "" {
		return false, false, markNotSent(errHeld{why})
	}
	key := it.ID
	if it.attempt != nil {
		key = it.attempt.Key
	}
	if err := q.queueAttemptRoomFor(key); err != nil {
		return false, false, err
	}
	defer h.s.lockSubmit(t.info.ID)()
	if err := h.checkIdentity(t, it); err != nil {
		return false, false, markNotSent(err)
	}
	if why := h.debateHold(t, it); why != "" {
		return false, false, markNotSent(errHeld{why})
	}
	m, err := store.Manifest(run)
	if err != nil {
		return false, false, markNotSent(err)
	}
	if queueLaunchChanged(t.info, m) {
		return false, false, markNotSent(errQueueLaunchChanged)
	}
	if m.Profile.Engine != t.engine {
		return false, false, markNotSent(errWakeOrigin)
	}
	origin := managedOrigin(m)
	if q.codexClearedSession != "" {
		relaunch := q.codexClearedLaunch != "" && m.LaunchID != "" && q.codexClearedLaunch != m.LaunchID
		if relaunch || (origin.Session != "" && origin.Session != q.codexClearedSession) {
			q.codexClearedSession = ""
			q.codexClearedLaunch = ""
		} else {
			return false, false, nil
		}
	}
	if !origin.Valid() {
		return false, false, nil
	}
	if it.Source == debateSource {
		origin, err = h.s.debate().queueIdentity(run, it.ID, true)
		if err != nil {
			return false, false, markNotSent(err)
		}
		if !origin.Valid() {
			return false, false, nil
		}
	} else if it.Target != nil && !it.Target.Matches(origin) {
		return false, false, markNotSent(errWakeOrigin)
	}

	before := q.doc
	before.Items = slices.Clone(before.Items)
	beforeHidden := slices.Clone(q.hidden)
	prepared := it
	prepared.Target = &origin
	prepared.Native = &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote, home: providers.NativeHome(m), terminal: t.info.ID, input: queueInputOf(m, it.Text)}
	prepared.DeliveryUnknown = nativePreparingNote
	i := indexOf(q.doc.Items, it.ID)
	if i < 0 {
		q.makeRoomFromNativeAccepted(queueMaxItems - len(q.later) - 1)
		if len(q.doc.Items)+len(q.later) >= queueMaxItems {
			q.doc = before
			q.hidden = beforeHidden
			return false, false, markNotSent(invalid("排队和交接记录最多 %d 条，请先整理记录", queueMaxItems))
		}
		q.doc.Items = append(slices.Clone(q.doc.Items), prepared)
	} else {
		q.doc.Items = slices.Clone(q.doc.Items)
		q.doc.Items[i] = prepared
	}
	if err := q.save(run); err != nil {
		q.doc = before // no native side effect has started
		q.hidden = beforeHidden
		return false, false, markNotSent(errors.Join(err, q.save(run)))
	}

	// Keep manifest replacement ordered with the native request. The PTY
	// submit lock only covers the terminal that was selected earlier.
	unlockLaunch := h.s.agents.lockRun(run)
	current, launchErr := store.Manifest(run)
	var submittedAt time.Time
	var input *queueInput
	var handled bool
	var callErr error
	if launchErr == nil && current.LaunchID != m.LaunchID {
		launchErr = errQueueLaunchChanged
	}
	if launchErr == nil {
		input = q.submissionInput(m, it)
		submittedAt = time.Now()
		handled, callErr = h.s.Native.DeliverNative(context.Background(), NativeMessage{Run: run, Text: it.Text, Submit: true, Target: prepared.Target, Home: prepared.Native.home})
	}
	unlockLaunch()
	if launchErr != nil || !handled && callErr == nil || errors.Is(callErr, errWakeOrigin) {
		// Unsupported or definitely unstarted: persist removal of the marker
		// before the old PTY path can receive any input.
		unknown := q.doc
		unknownHidden := q.hidden
		q.doc = before
		q.hidden = beforeHidden
		if err := q.save(run); err != nil {
			q.doc = unknown
			q.hidden = unknownHidden
			return true, true, markMaybeSent(err)
		}
		if errors.Is(callErr, errWakeOrigin) {
			return false, false, markNotSent(callErr)
		}
		return false, false, markNotSent(launchErr)
	}
	i = indexOf(q.doc.Items, it.ID)
	if callErr != nil {
		prepared.Native.Note = nativePreparingNote + "：" + callErr.Error()
		prepared.DeliveryUnknown = prepared.Native.Note
		q.doc.Items[i] = prepared
		q.doc.Native = nil // no retry timer for a possibly accepted instruction
		return true, true, markMaybeSent(q.save(run))
	}

	beforeAccept := q.doc
	beforeAccept.Items = slices.Clone(beforeAccept.Items)
	beforeAcceptHidden := slices.Clone(q.hidden)
	accepted := prepared
	accepted.Native = &nativeHandoff{State: nativeAccepted, Note: nativeAcceptedNote, home: prepared.Native.home, terminal: prepared.Native.terminal}
	if input != nil {
		boundary := *input
		boundary.Previous = nil
		accepted.Native.input = &boundary
	}
	accepted.DeliveryUnknown = ""
	q.doc.Items[i] = accepted
	q.pruneNativeAccepted(nativeAcceptedMax, it.ID)
	q.doc.Native = nil
	q.submitted(submittedAt, input)
	if err := q.save(run); err != nil {
		// The pre-call unknown is durable. Keep the same conservative state
		// in memory, so an unrelated later save cannot promote a failed ACK.
		q.doc = beforeAccept
		q.hidden = beforeAcceptHidden
		prepared.Native.Note = nativePreparingNote + "；接收确认未能保存，请检查主机存储"
		prepared.DeliveryUnknown = prepared.Native.Note
		q.doc.Items[i] = prepared
		return true, true, markMaybeSent(err)
	}
	return true, true, nil
}

func nativeAttemptID(attempt string) string {
	if attempt == "" {
		return ""
	}
	return "attempt-" + attempt
}

func (s *Server) hideNativeQueueItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.editQueue(w, r, func(q *runQueue) error {
		i := indexOf(q.doc.Items, id)
		if i < 0 {
			return errNoItem
		}
		if q.doc.Items[i].Native == nil {
			return errHeld{"这条是待发消息，请使用撤回"}
		}
		item := q.doc.Items[i]
		q.retainQueueAttempt(item, false, "")
		q.doc.Items = slices.Delete(slices.Clone(q.doc.Items), i, i+1)
		scrubbedPlain := false
		if q.laterErr == "" && len(q.later) > 0 {
			q.later = slices.DeleteFunc(slices.Clone(q.later), func(lit queueItem) bool {
				if lit.ID != id {
					return false
				}
				if !isSessionItem(lit) {
					scrubbedPlain = true
				}
				return true
			})
		}
		if scrubbedPlain || (!item.NotBefore.IsZero() && item.attempt == nil && len(item.Images) == 0) {
			q.retireLaterID(item.ID)
		}
		return nil
	})
}

func (s *Server) hideAcceptedNativeQueueItems(w http.ResponseWriter, r *http.Request) {
	var body struct {
		IDs *[]string `json:"ids"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, 1<<16, &body); err != nil {
			fail(w, markNotSent(err))
			return
		}
	}
	if body.IDs == nil {
		fail(w, markNotSent(invalid("缺少 ids：只清除列出的已接收记录")))
		return
	}
	ids := map[string]bool{}
	for _, id := range *body.IDs {
		if id != "" {
			ids[id] = true
		}
	}
	s.editQueue(w, r, func(q *runQueue) error {
		if len(ids) == 0 {
			return nil
		}
		found := map[string]bool{}
		for _, it := range q.doc.Items {
			if !ids[it.ID] {
				continue
			}
			found[it.ID] = true
			if it.Native == nil {
				return errHeld{"待发消息不能按已接收记录清除，请使用撤回"}
			}
			if !it.nativeAccepted() || it.DeliveryUnknown != "" {
				return errHeld{"接收结果未知的交接记录不能批量清除，请核对原会话后单独移除"}
			}
		}
		for _, it := range q.later {
			if ids[it.ID] && !found[it.ID] {
				return errHeld{"定时待发消息不能按已接收记录清除，请使用撤回"}
			}
		}
		if q.laterErr != "" {
			for id := range ids {
				if !found[id] {
					return errHeld{q.laterErr + "；没有清除"}
				}
			}
		}
		scrubbedPlain := map[string]bool{}
		if q.laterErr == "" && len(q.later) > 0 {
			q.later = slices.DeleteFunc(slices.Clone(q.later), func(lit queueItem) bool {
				if !found[lit.ID] {
					return false
				}
				if !isSessionItem(lit) {
					scrubbedPlain[lit.ID] = true
				}
				return true
			})
		}
		out := make([]queueItem, 0, len(q.doc.Items))
		for _, it := range q.doc.Items {
			if ids[it.ID] {
				q.retainQueueAttempt(it, false, "")
				if scrubbedPlain[it.ID] || (!it.NotBefore.IsZero() && it.attempt == nil && len(it.Images) == 0) {
					q.retireLaterID(it.ID)
				}
				continue
			}
			out = append(out, it)
		}
		q.doc.Items = out
		return nil
	})
}

func (h *queueHub) counts(run string) (pending, history int) {
	pending, history, _ = h.countsContext(context.Background(), run)
	return pending, history
}

func (h *queueHub) countsContext(ctx context.Context, run string) (pending, history int, err error) {
	pending, history, _, _, err = h.cardSummaryContext(ctx, run)
	return pending, history, err
}

func cloneWakeSummary(v *wakeSummary) *wakeSummary {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

// cardSummaryContext reads a run's pending/native-history/unknown counts and scheduled
// wake summary in a single queue load instead of loading and evicting twice.
func (h *queueHub) cardSummaryContext(ctx context.Context, run string) (pending, history, unknown int, sched *wakeSummary, err error) {
	return h.cardSummaryContextChecked(ctx, run, false)
}

// cardSummaryContextChecked avoids a redundant store.ManifestReadOnly when the
// caller already holds a valid manifest from agentHub, and validates an empty
// or evicted run against a stat-stamped summaryCache instead of reloading four
// queue files on every GET /api/agents poll.
func (h *queueHub) cardSummaryContextChecked(ctx context.Context, run string, manifestKnown bool) (pending, history, unknown int, sched *wakeSummary, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, nil, err
	}
	if !manifestKnown {
		if _, err := store.ManifestReadOnly(run); err != nil {
			return 0, 0, 0, nil, errNoAgent
		}
	}
	// Fast path 1: active run already resident in h.runs — pin and read in memory.
	h.mu.Lock()
	active := h.runs[run]
	if active != nil {
		active.users++
	}
	h.mu.Unlock()
	if active != nil {
		defer h.release(run, active)
		active.mu.Lock()
		defer active.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return 0, 0, 0, nil, err
		}
		if !active.loaded {
			if err := active.load(run); err != nil {
				return 0, 0, 0, nil, err
			}
		}
		if err := ctx.Err(); err != nil {
			return 0, 0, 0, nil, err
		}
		return summarizeRunQueueLocked(active)
	}

	// Fast path 2: run is not in h.runs — validate stat-stamped summaryCache.
	h.summaryMu.Lock()
	ent, ok := h.summaries[run]
	h.summaryMu.Unlock()
	if ok && ent.dir != "" {
		valid := false
		if ent.empty {
			curDir := statAnyStamp(ent.dir)
			if curDir.ok && curDir == ent.dirStamp {
				// Steady-state empty runs (>50ms old) validate with 1 stat(runDir).
				// Freshly modified directories also verify absence of the 3 queue
				// files so same-tick direct disk edits are observed immediately.
				if time.Since(time.Unix(0, curDir.mod)) >= 50*time.Millisecond {
					valid = true
				} else {
					valid = !statStamp(filepath.Join(ent.dir, queueFileName)).ok &&
						!statStamp(filepath.Join(ent.dir, laterFileName)).ok &&
						!statStamp(filepath.Join(ent.dir, sessionQueueFile)).ok
				}
			}
		} else {
			valid = statStamp(filepath.Join(ent.dir, queueFileName)) == ent.qStamp &&
				statStamp(filepath.Join(ent.dir, laterFileName)) == ent.lStamp &&
				statStamp(filepath.Join(ent.dir, sessionQueueFile)) == ent.sStamp
		}
		if valid {
			h.summaryHits.Add(1)
			return ent.pending, ent.history, ent.unknown, cloneWakeSummary(ent.sched), nil
		}
	}

	// Slow path: load via getContextChecked and populate summaryCache while
	// keeping release()'s h.runs eviction semantics intact.
	dir, dirErr := store.Dir(run)
	var preDir, preQ, preL, preS fileStamp
	if dirErr == nil {
		preDir = statAnyStamp(dir)
		preQ = statStamp(filepath.Join(dir, queueFileName))
		preL = statStamp(filepath.Join(dir, laterFileName))
		preS = statStamp(filepath.Join(dir, sessionQueueFile))
	}
	q, err := h.getContextChecked(ctx, run, true)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, 0, 0, nil, err
	}
	pending, history, unknown, sched, err = summarizeRunQueueLocked(q)
	if err == nil && dirErr == nil && q.laterErr == "" && !q.laterDirty && q.doc.SubmittedAt.IsZero() && !q.starting {
		postDir := statAnyStamp(dir)
		postQ := statStamp(filepath.Join(dir, queueFileName))
		postL := statStamp(filepath.Join(dir, laterFileName))
		postS := statStamp(filepath.Join(dir, sessionQueueFile))
		if preDir == postDir && preQ == postQ && preL == postL && preS == postS && postDir.ok {
			empty := !postQ.ok && !postL.ok && !postS.ok && pending == 0 && history == 0 && unknown == 0 && sched == nil
			entry := queueSummaryEntry{
				empty:    empty,
				dir:      dir,
				dirStamp: postDir,
				qStamp:   postQ,
				lStamp:   postL,
				sStamp:   postS,
				pending:  pending,
				history:  history,
				unknown:  unknown,
				sched:    cloneWakeSummary(sched),
			}
			h.summaryMu.Lock()
			if h.summaries == nil || len(h.summaries) >= maxQueueSummaryCache {
				h.summaries = map[string]queueSummaryEntry{}
			}
			h.summaries[run] = entry
			h.summaryMu.Unlock()
		}
	}
	return pending, history, unknown, sched, err
}

func summarizeRunQueueLocked(q *runQueue) (pending, history, unknown int, sched *wakeSummary, err error) {
	v := &wakeSummary{}
	for _, it := range q.later {
		v.add(it.NotBefore)
	}
	for _, it := range q.doc.Items {
		if !it.NotBefore.IsZero() {
			v.add(it.NotBefore)
		}
	}
	if v.Count > 0 {
		sched = v
	}
	return pendingCount(q.doc.Items) + len(q.later), nativeCount(q.doc.Items), unknownCount(q.doc.Items), sched, nil
}

// Internal resume bookkeeping records acceptance of input, without changing
// the HTTP delivered flag or claiming that a native chat turn has completed.
func (r DeliverResult) handedOff() bool {
	return r.Delivered || r.Item != nil && r.Item.nativeAccepted()
}
