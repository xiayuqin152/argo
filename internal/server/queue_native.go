package server

// A native handoff is history on the original queue item. The conservative
// record reaches disk before the CLI can receive input; only an explicit ACK
// promotes it to accepted. Neither state is ever a sendable queue entry.
import (
	"context"
	"errors"
	"net/http"
	"slices"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
)

type nativeHandoff struct {
	State          string `json:"state"`
	Note           string `json:"note"`
	home, terminal string // persisted by sessionQueueItem, never in the wire view
}

const (
	nativeAccepted      = "accepted"
	nativeUnknown       = "unknown"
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
func (q *runQueue) nativeUnknownHold() string {
	for _, it := range q.doc.Items {
		if it.Native != nil && !it.nativeAccepted() {
			return unknownDeliveryHold(it)
		}
	}
	return ""
}

// native is shared by idle, working, explicit send and flush. q is locked.
// handled means the item is retained as accepted/unknown, not delivered chat.
func (h *queueHub) native(run string, q *runQueue, t target, it queueItem) (bool, error) {
	if it.Native != nil {
		return true, errHeld{nativeReadOnly}
	}
	if !it.Submit || h.s.Native == nil || t.engine != "codex" || nativeHold(t) != "" {
		return false, nil
	}
	if why := q.nativeUnknownHold(); why != "" {
		return false, errHeld{why}
	}
	key := it.ID
	if it.attempt != nil {
		key = it.attempt.Key
	}
	if err := q.queueAttemptRoomFor(key); err != nil {
		return false, err
	}
	defer h.s.lockSubmit(t.info.ID)()
	if err := h.checkIdentity(t, it); err != nil {
		return false, err
	}
	if why := h.debateHold(t, it); why != "" {
		return false, errHeld{why}
	}
	m, err := store.Manifest(run)
	if err != nil {
		return false, err
	}
	if m.Profile.Engine != t.engine {
		return false, errWakeOrigin
	}
	origin := managedOrigin(m)
	if !origin.Valid() {
		return false, nil
	}
	if it.Target != nil && !it.Target.Matches(origin) {
		return false, errWakeOrigin
	}
	if it.Source == debateSource {
		origin, err = h.s.debate().queueIdentity(run, it.ID, false)
		if err != nil {
			return false, err
		}
		if !origin.Valid() {
			return false, nil
		}
	}

	before := q.doc
	before.Items = slices.Clone(before.Items)
	prepared := it
	prepared.Target = &origin
	prepared.Native = &nativeHandoff{State: nativeUnknown, Note: nativePreparingNote, home: providers.NativeHome(m), terminal: t.info.ID}
	prepared.DeliveryUnknown = nativePreparingNote
	i := indexOf(q.doc.Items, it.ID)
	if i < 0 {
		if len(q.doc.Items)+len(q.later) >= queueMaxItems {
			return false, invalid("排队和交接记录最多 %d 条，请先整理记录", queueMaxItems)
		}
		q.doc.Items = append(slices.Clone(q.doc.Items), prepared)
	} else {
		q.doc.Items = slices.Clone(q.doc.Items)
		q.doc.Items[i] = prepared
	}
	if err := q.save(run); err != nil {
		q.doc = before // no native side effect has started
		return false, errors.Join(err, q.save(run))
	}

	defer h.changed(run, map[string]ptyd.Info{run: t.info})
	handled, callErr := h.s.Native.DeliverNative(context.Background(), NativeMessage{Run: run, Text: it.Text, Submit: true, Target: prepared.Target, Home: prepared.Native.home})
	if !handled && callErr == nil || errors.Is(callErr, errWakeOrigin) {
		// Unsupported or definitely unstarted: persist removal of the marker
		// before the old PTY path can receive any input.
		unknown := q.doc
		q.doc = before
		if err := q.save(run); err != nil {
			q.doc = unknown
			return true, err
		}
		return false, callErr
	}
	i = indexOf(q.doc.Items, it.ID)
	if callErr != nil {
		prepared.Native.Note = nativePreparingNote + "：" + callErr.Error()
		prepared.DeliveryUnknown = prepared.Native.Note
		q.doc.Items[i] = prepared
		q.doc.Native = nil // no retry timer for a possibly accepted instruction
		return true, q.save(run)
	}

	accepted := prepared
	accepted.Native = &nativeHandoff{State: nativeAccepted, Note: nativeAcceptedNote, home: prepared.Native.home, terminal: prepared.Native.terminal}
	accepted.DeliveryUnknown = ""
	q.doc.Items[i] = accepted
	q.doc.Native = nil
	q.submitted(t)
	if err := q.save(run); err != nil {
		// The pre-call unknown is durable. Keep the same conservative state
		// in memory, so an unrelated later save cannot promote a failed ACK.
		prepared.Native.Note = nativePreparingNote + "；接收确认未能保存，请检查主机存储"
		prepared.DeliveryUnknown = prepared.Native.Note
		q.doc.Items[i] = prepared
		return true, err
	}
	return true, nil
}

func nativeAttemptID(attempt string) string {
	if attempt == "" {
		return ""
	}
	return "attempt-" + attempt
}

func (s *Server) hideNativeQueueItem(w http.ResponseWriter, r *http.Request) {
	s.editQueue(w, r, func(q *runQueue) error {
		i := indexOf(q.doc.Items, r.PathValue("id"))
		if i < 0 {
			return errNoItem
		}
		if q.doc.Items[i].Native == nil {
			return errHeld{"这条是待发消息，请使用撤回"}
		}
		item := q.doc.Items[i]
		q.retainQueueAttempt(item, false, "")
		q.doc.Items = slices.Delete(slices.Clone(q.doc.Items), i, i+1)
		return nil
	})
}

func (h *queueHub) counts(run string) (pending, history int) {
	pending, history, _ = h.countsContext(context.Background(), run)
	return pending, history
}

func (h *queueHub) countsContext(ctx context.Context, run string) (pending, history int, err error) {
	pending, history, _, err = h.cardSummaryContext(ctx, run)
	return pending, history, err
}

// cardSummaryContext reads a run's pending/native-history counts and scheduled
// wake summary in a single queue load instead of loading and evicting twice.
func (h *queueHub) cardSummaryContext(ctx context.Context, run string) (pending, history int, sched *wakeSummary, err error) {
	q, err := h.getContext(ctx, run)
	if err != nil {
		return 0, 0, nil, err
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, 0, nil, err
	}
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
	return pendingCount(q.doc.Items) + len(q.later), nativeCount(q.doc.Items), sched, nil
}

// Internal resume bookkeeping records acceptance of input, without changing
// the HTTP delivered flag or claiming that a native chat turn has completed.
func (r DeliverResult) handedOff() bool {
	return r.Delivered || r.Item != nil && r.Item.nativeAccepted()
}
