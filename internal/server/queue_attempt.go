package server

// Queue attempts are bindings on the original queue item, not a second
// receipt store. Both active entries and hidden outcomes live in the same
// versioned session queue, under the queue mutex.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"loom/internal/agent/handoff"
	"loom/internal/agent/store"
)

type queueAttemptMetadata struct {
	Key              string    `json:"key"`
	Fingerprint      string    `json:"fingerprint"`
	ItemID           string    `json:"item_id"`
	ExpiresAt        time.Time `json:"expires_at"`
	normalizedText   string
	normalizedImages []string
}

type queuePostBody struct {
	Text      *string                `json:"text"`
	Images    []string               `json:"images,omitempty"`
	Submit    bool                   `json:"submit"`
	Source    string                 `json:"source"`
	When      string                 `json:"when"`
	NotBefore time.Time              `json:"notBefore"`
	Target    *terminalAgentIdentity `json:"target,omitempty"`
	Readonly  bool                   `json:"readonly"`
}

type queueAttemptRequest struct {
	Body     queuePostBody
	Metadata *queueAttemptMetadata
	LegacyID string
}
type queueAttemptKey struct{}

func queueRequest(r *http.Request) *queueAttemptRequest {
	v, _ := r.Context().Value(queueAttemptKey{}).(*queueAttemptRequest)
	return v
}

func queueDigest(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Authentication has one host-owner realm, not a per-browser/device
// principal. Socket Agent callers additionally carry a trusted run/terminal
// or external native identity. Never derive identity from an auth token,
// request body or the socket peer's short-lived PID.
func (s *Server) prepareQueueAttempt(r *http.Request, body queuePostBody, id string) (*queueAttemptRequest, error) {
	m, err := store.Manifest(r.PathValue("run"))
	if err != nil {
		return nil, err
	}
	c := cliCallerFrom(r.Context())
	caller := struct {
		Realm, Run, Terminal, Workspace, Engine, Session string
	}{Realm: "host-owner"}
	if c.Agent {
		caller.Realm, caller.Run, caller.Terminal, caller.Workspace = "agent", c.Run, c.Terminal, c.Workspace
		if c.External != nil {
			caller.Engine, caller.Session = c.External.Engine, c.External.Session
		}
	}
	key, err := queueDigest(struct {
		Method, Path, Workspace, Attempt string
		Caller                           any
	}{r.Method, "/api/agents/" + r.PathValue("run") + "/queue", m.WorkspaceID, id, caller})
	if err != nil {
		return nil, err
	}
	semantic := body
	text := *body.Text
	if body.Readonly {
		text = handoff.DiscussPrefix + text
	}
	text = cleanQueueText(text)
	if len(body.Images) > 0 && strings.TrimSpace(text) == "" {
		text = ""
	}
	semantic.Text = &text
	semantic.Images = slices.Clone(body.Images)
	if semantic.When == "" {
		semantic.When = "auto"
	}
	semantic.NotBefore = semantic.NotBefore.UTC()
	fingerprint, err := queueDigest(semantic)
	if err != nil {
		return nil, invalid("消息投递参数无法规范化：%v", err)
	}
	return &queueAttemptRequest{Body: body, LegacyID: nativeAttemptID(id), Metadata: &queueAttemptMetadata{
		Key: key, Fingerprint: fingerprint, ItemID: queueID(), ExpiresAt: time.Now().UTC().Add(attemptTTL), normalizedText: text, normalizedImages: slices.Clone(body.Images),
	}}, nil
}

// Decode before the response cache: a changed request must never replay a
// previously successful response. Durable state also supersedes a cached
// pending snapshot after asynchronous delivery or removal.
func (s *Server) queueAttempt(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(attemptHeader)
		if id != "" && !attemptPattern.MatchString(id) {
			fail(w, markNotSent(invalid("%s 只能是 8–64 个字母、数字、- 或 _", attemptHeader)))
			return
		}
		var body queuePostBody
		if err := decode(r, queueMaxBody, &body); err != nil {
			fail(w, markNotSent(err))
			return
		}
		images, err := checkQueueImages(body.Images)
		if err != nil {
			fail(w, markNotSent(err))
			return
		}
		body.Images = images
		if body.Text == nil {
			if len(body.Images) == 0 {
				fail(w, markNotSent(invalid("缺少 text")))
				return
			}
			empty := ""
			body.Text = &empty
		}
		req := &queueAttemptRequest{Body: body}
		if id != "" {
			var err error
			req, err = s.prepareQueueAttempt(r, body, id)
			if err != nil {
				queueFail(w, markNotSent(err))
				return
			}
		}
		r = r.WithContext(context.WithValue(r.Context(), queueAttemptKey{}, req))
		// The response cache owns in-flight serialization. postQueue rechecks
		// durable state after that wait, before validation or delivery effects.
		next(w, r)
	}
}

func (s *Server) replayQueueAttempt(w http.ResponseWriter, r *http.Request) bool {
	req := queueRequest(r)
	if req == nil || req.Metadata == nil {
		return false
	}
	ctx, run := r.Context(), r.PathValue("run")
	q, t, _ := s.lockRequestQueue(w, r)
	if q == nil {
		return true
	}
	defer s.queue.releaseContext(ctx, run, q)
	row, found, err := q.lookupQueueAttempt(req.Metadata, req.LegacyID, time.Now())
	var res DeliverResult
	if found && err == nil {
		res = row.attemptResultMeta(s.queue.viewContext(ctx, run, q, t), req.Metadata)
	}
	q.mu.Unlock()
	if err != nil {
		queueFail(w, err)
		return true
	}
	if found {
		w.Header().Set("X-Loom-Duplicate", "1")
		s.writeQueueResponse(w, r, run, res)
	}
	return found
}

func queueSessionItem(it queueItem) sessionQueueItem {
	it.Images = slices.Clone(it.Images)
	row := sessionQueueItem{Item: it, Attempt: it.attempt, NativeHome: it.targetHome}
	if it.Native != nil {
		row.NativeHome, row.Terminal = it.Native.home, it.Native.terminal
		row.NativeInput = it.Native.input
	}
	return row
}

func (row sessionQueueItem) restoreItem() queueItem {
	it := cloneQueueItem(row.Item)
	it.attempt = row.Attempt
	if it.Native != nil {
		it.Native.home, it.Native.terminal = row.NativeHome, row.Terminal
		it.Native.input = row.NativeInput
	} else {
		it.targetHome = row.NativeHome
	}
	return it
}

func (row sessionQueueItem) attemptResult(v queueView, requestText string) DeliverResult {
	it := row.restoreItem()
	if it.Text == "" && requestText != "" {
		it.Text = requestText
	}
	note := row.Note
	pasted := it.Pasted != nil && !it.Parked && it.DeliveryUnknown == ""
	if note == "" && !row.Delivered {
		switch {
		case it.DeliveryUnknown != "":
			note = unknownDeliveryHold(it)
		case pasted:
			note = errPasted.msg
		}
	}
	return DeliverResult{Item: &it, Delivered: row.Delivered, Steered: row.Steered, Pasted: pasted, Note: note, Queue: v}
}

func (row sessionQueueItem) attemptResultMeta(v queueView, meta *queueAttemptMetadata) DeliverResult {
	if meta == nil {
		return row.attemptResult(v, "")
	}
	res := row.attemptResult(v, meta.normalizedText)
	if res.Item != nil && len(res.Item.Images) == 0 && len(meta.normalizedImages) > 0 {
		res.Item.Images = slices.Clone(meta.normalizedImages)
	}
	return res
}

func queueHiddenExpired(row sessionQueueItem, now time.Time) bool {
	if row.Attempt != nil {
		return !now.Before(row.Attempt.ExpiresAt)
	}
	return row.HiddenAt.IsZero() || now.Sub(row.HiddenAt) > attemptTTL
}

// Active entries remain authoritative even after the short response TTL:
// expiry never turns a visible unknown back into a sendable instruction.
func (q *runQueue) lookupQueueAttempt(meta *queueAttemptMetadata, legacyID string, now time.Time) (sessionQueueItem, bool, error) {
	check := func(row sessionQueueItem) (sessionQueueItem, bool, error) {
		if row.Attempt != nil && row.Attempt.Key == meta.Key {
			if row.Attempt.Fingerprint != meta.Fingerprint {
				return row, true, markNotSent(errHeld{"同一 X-Loom-Attempt 的消息内容或投递参数已改变，没有写入"})
			}
			return row, true, nil
		}
		if row.Attempt == nil && legacyID != "" && row.Item.ID == legacyID && row.Item.Native != nil {
			return row, true, errHeld{"旧版交接记录没有请求指纹，无法安全重放此 attempt；请核对原会话记录，没有再次写入"}
		}
		return sessionQueueItem{}, false, nil
	}
	for _, items := range [][]queueItem{q.doc.Items, q.later} {
		for _, it := range items {
			if row, found, err := check(queueSessionItem(it)); found {
				return row, found, err
			}
		}
	}
	for _, row := range q.hidden {
		if !queueHiddenExpired(row, now) {
			if row, found, err := check(row); found {
				return row, found, err
			}
		}
	}
	return sessionQueueItem{}, false, nil
}

// Retries and post-drain responses must report the same item's outcome,
// even when the drain sent another message.
func (q *runQueue) lookupDelivery(opt DeliverOptions) (DeliverResult, bool, error) {
	if opt.attempt != nil {
		row, found, err := q.lookupQueueAttempt(opt.attempt, opt.legacyAttemptID, time.Now())
		if err != nil || !found {
			return DeliverResult{}, false, err
		}
		return row.attemptResultMeta(queueView{}, opt.attempt), true, nil
	}
	if opt.ID == "" {
		return DeliverResult{}, false, nil
	}
	for _, items := range [][]queueItem{q.doc.Items, q.later} {
		if i := indexOf(items, opt.ID); i >= 0 {
			return queueSessionItem(items[i]).attemptResult(queueView{}, ""), true, nil
		}
	}
	if slices.Contains(q.doc.Sent, opt.ID) {
		return DeliverResult{Delivered: true}, true, nil
	}
	for _, row := range q.hidden {
		if row.Item.ID == opt.ID && !queueHiddenExpired(row, time.Now()) {
			if row.Item.Native == nil && row.Attempt == nil {
				return DeliverResult{Note: row.Note}, true, nil
			}
			return row.attemptResult(queueView{}, ""), true, nil
		}
	}
	return DeliverResult{}, false, nil
}

func (q *runQueue) queueAttemptRoom(meta *queueAttemptMetadata) error {
	if meta == nil {
		return nil
	}
	return q.queueAttemptRoomFor(meta.Key)
}

func (q *runQueue) queueAttemptRoomFor(key string) error {
	keys := map[string]bool{}
	for _, items := range [][]queueItem{q.doc.Items, q.later} {
		for _, it := range items {
			if it.attempt != nil {
				keys[it.attempt.Key] = true
			} else if it.Native != nil {
				keys[it.ID] = true
			}
		}
	}
	for _, row := range q.hidden {
		if !queueHiddenExpired(row, time.Now()) {
			key := row.Item.ID
			if row.Attempt != nil {
				key = row.Attempt.Key
			}
			keys[key] = true
		}
	}
	if !keys[key] && len(keys) >= attemptMax {
		return markNotSent(errHeld{"消息 attempt 保护记录已满，请等待有效期结束后再发送；没有写入"})
	}
	return nil
}

// Retain before hiding/removing the sole active row. This is the only hidden
// result collection for native, PTY, withdrawn and completed HTTP messages.
func (q *runQueue) retainQueueAttempt(it queueItem, delivered bool, note string) {
	if it.attempt == nil && it.Native == nil {
		return
	}
	row := queueSessionItem(it)
	row.Item.Text = ""
	row.Item.Images = nil
	row.Item.Pasted = nil
	row.Delivered, row.Note, row.HiddenAt = delivered, note, time.Now().UTC()
	row.Steered = slices.ContainsFunc(q.doc.Steers, func(mark steerMark) bool { return mark.ID == it.ID })
	q.hidden = slices.DeleteFunc(slices.Clone(q.hidden), func(old sessionQueueItem) bool { return old.Item.ID == it.ID })
	q.hidden = append(q.hidden, row)
}

// The pre-input unknown remains the authoritative result if saving the
// successful receipt fails. Neither memory nor a reload may promote a 500
// into a second sendable item.
func (q *runQueue) completePTY(run string, it queueItem, delivered bool, note string) error {
	return q.completePTYWithOffset(target{run: run}, it, delivered, note, 0, false)
}

func (q *runQueue) completePTYWithOffset(t target, it queueItem, delivered bool, note string, preOffset int64, hasOffset bool) error {
	before, hidden := q.doc, q.hidden
	it.DeliveryUnknown = ""
	it.Pasted = nil
	q.retainQueueAttempt(it, delivered, note)
	q.doc.Items = slices.DeleteFunc(slices.Clone(q.doc.Items), func(x queueItem) bool { return x.ID == it.ID })
	if delivered {
		q.markSentWithOffset(it.ID, preOffset, hasOffset)
		q.releaseHold(t, it.clearsSession(t.engine))
	} else if it.attempt == nil {
		// The paste was consumed without Enter. A retry must not paste it
		// again, but the ID must not appear in Sent either.
		q.hidden = append(q.hidden, sessionQueueItem{Item: queueItem{ID: it.ID}, HiddenAt: time.Now().UTC(), Note: note})
	}
	q.doc.Notice = note
	if err := q.save(t.run); err != nil {
		q.doc, q.hidden = before, hidden
		return err
	}
	return nil
}
