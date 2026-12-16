package server

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"time"

	"loom/internal/ptyd"
)

// codedError attaches a stable machine code to an error while preserving
// errors.Is/As unwrapping and avoiding duplicate apierr detail fields.
type codedError struct {
	err  error
	code string
}

func (e codedError) Error() string   { return e.err.Error() }
func (e codedError) Unwrap() error   { return e.err }
func (e codedError) Summary() string { return e.err.Error() }
func (e codedError) Code() string    { return e.code }

func withCode(err error, code string) error {
	if err == nil || code == "" {
		return err
	}
	return codedError{err: err, code: code}
}

func queueFail(w http.ResponseWriter, err error) {
	var held errHeld
	switch {
	case errors.Is(err, errWakeOrigin):
		writeError(w, http.StatusConflict, withCode(err, "session_changed"))
		return
	case errors.Is(err, errDialog):
		writeError(w, http.StatusConflict, withCode(err, "dialog"))
		return
	case errors.As(err, &held):
		writeError(w, http.StatusConflict, err)
		return
	}
	agentFail(w, err)
}

// queueOf loads run's queue and its current target for a handler.
func (s *Server) queueOf(run string) (*runQueue, target, map[string]ptyd.Info, error) {
	return s.queueOfContext(context.Background(), run)
}

func (s *Server) queueOfContext(ctx context.Context, run string) (*runQueue, target, map[string]ptyd.Info, error) {
	q, err := s.queue.getContext(ctx, run)
	if err != nil {
		return nil, target{}, nil, err
	}
	terms, err := s.queueTerminals(ctx)
	if err != nil {
		s.queue.releaseContext(ctx, run, q)
		return nil, target{}, nil, err
	}
	t, err := s.queue.targetOfContext(ctx, run, terms)
	if err != nil && !errors.Is(err, errNoAgent) {
		s.queue.releaseContext(ctx, run, q)
		return nil, target{}, nil, err
	}
	return q, t, terms, nil
}

// lockRequestQueue pins the queue and acquires its writer lock. The caller
// unlocks before publishing changes and releases the pin when it returns.
func (s *Server) lockRequestQueue(w http.ResponseWriter, r *http.Request) (*runQueue, target, map[string]ptyd.Info) {
	ctx, run := r.Context(), r.PathValue("run")
	q, t, terms, err := s.queueOfContext(ctx, run)
	if err != nil {
		if ctx.Err() == nil {
			if r.Method != http.MethodGet {
				err = markNotSent(err)
			}
			queueFail(w, err)
		}
		return nil, target{}, nil
	}
	if q.mu.LockContext(ctx) != nil {
		s.queue.releaseContext(ctx, run, q)
		return nil, target{}, nil
	}
	return q, t, terms
}

func (s *Server) getQueue(w http.ResponseWriter, r *http.Request) {
	ctx, run := r.Context(), r.PathValue("run")
	q, t, _ := s.lockRequestQueue(w, r)
	if q == nil {
		return
	}
	defer s.queue.releaseContext(ctx, run, q)
	v := s.queue.viewContext(ctx, run, q, t)
	q.mu.Unlock()
	s.writeQueueResponse(w, r, run, v)
}

func (s *Server) postQueue(w http.ResponseWriter, r *http.Request) {
	ctx, run := r.Context(), r.PathValue("run")
	req := queueRequest(r)
	body := req.Body
	// A waiter in the short cache may arrive here after the first request
	// failed after input. Recheck durable state before target validation.
	if s.replayQueueAttempt(w, r) {
		return
	}

	caller := cliCallerFrom(ctx)
	limit := 0
	if caller.Agent {
		limit = agentPendingMax
	}
	requestID := ""
	if req.Metadata != nil {
		requestID = req.Metadata.ItemID
	}

	var target *terminalAgentIdentity
	if body.Target != nil || caller.Agent && !body.NotBefore.IsZero() {
		m, err := s.agents.manifestContext(ctx, run)
		if err != nil {
			if ctx.Err() == nil {
				queueFail(w, markNotSent(err))
			}
			return
		}
		// Even an ended run without a native session binds a scheduled
		// Agent message. Never deliver it to a later conversation.
		origin := managedOrigin(m)
		if body.Target != nil && !body.Target.Matches(origin) {
			queueFail(w, markNotSent(errWakeOrigin))
			return
		}
		target = &origin
	}
	res, err := s.deliverContext(ctx, run, *body.Text, DeliverOptions{ID: requestID, attempt: req.Metadata, legacyAttemptID: req.LegacyID, Images: body.Images, Submit: body.Submit, Source: body.Source, When: body.When, NotBefore: body.NotBefore, Readonly: body.Readonly, User: !caller.Agent, MaxPending: limit, Target: target})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		queueFail(w, err)
		return
	}
	s.writeQueueResponse(w, r, run, res)
}

// editQueue runs change on run's locked queue, saves it and answers with the
// queue view; change returns a client error to refuse.
func (s *Server) editQueue(w http.ResponseWriter, r *http.Request, change func(q *runQueue) error) {
	ctx, run := r.Context(), r.PathValue("run")
	q, t, terms := s.lockRequestQueue(w, r)
	if q == nil {
		return
	}
	defer s.queue.releaseContext(ctx, run, q)
	beforeDoc := q.doc
	beforeDoc.Items = append([]queueItem{}, q.doc.Items...)
	beforeDoc.RetiredLater = slices.Clone(q.doc.RetiredLater)
	beforeLater := slices.Clone(q.later)
	beforePlainLater := withoutSession(beforeLater)
	beforeSessionLater := onlySession(beforeLater)
	beforeHidden := slices.Clone(q.hidden)
	beforeLaterDirty := q.laterDirty
	rollback := func() {
		q.doc = beforeDoc
		q.later = beforeLater
		q.hidden = beforeHidden
		q.laterDirty = beforeLaterDirty
	}
	if err := change(q); err != nil {
		rollback()
		q.mu.Unlock()
		var held errHeld
		switch {
		case errors.Is(err, errDelivered):
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "delivered": true, "notSent": true})
		case errors.Is(err, errNoItem):
			writeError(w, http.StatusNotFound, markNotSent(err))
		case errors.Is(err, errQueueChanged), errors.As(err, &held):
			writeError(w, http.StatusConflict, markNotSent(err))
		default:
			fail(w, markNotSent(err))
		}
		return
	}
	itemsChanged := len(q.doc.Items) != len(beforeDoc.Items)
	if !itemsChanged {
		for i := range q.doc.Items {
			if q.doc.Items[i].ID != beforeDoc.Items[i].ID {
				itemsChanged = true
				break
			}
		}
	}
	afterPlainLater := withoutSession(q.later)
	plainLaterChanged := len(afterPlainLater) != len(beforePlainLater)
	if !plainLaterChanged {
		for i := range afterPlainLater {
			if afterPlainLater[i].ID != beforePlainLater[i].ID {
				plainLaterChanged = true
				break
			}
		}
	}
	afterSessionLater := onlySession(q.later)
	sessionLaterChanged := len(afterSessionLater) != len(beforeSessionLater)
	if !sessionLaterChanged {
		for i := range afterSessionLater {
			if afterSessionLater[i].ID != beforeSessionLater[i].ID {
				sessionLaterChanged = true
				break
			}
		}
	}
	if !itemsChanged && !sessionLaterChanged && plainLaterChanged && q.laterErr == "" {
		// Pure plain q.later edit: persist only queue-later.json first so a
		// failure rolls back cleanly in memory without touching queue.json or
		// queue-session.json (no disk undo and no redundant saveSession).
		if err := q.savePlainLater(run); err != nil {
			rollback()
			q.mu.Unlock()
			fail(w, err)
			return
		}
		if err := q.writeOrdinaryDoc(run); err != nil {
			log.Printf("queue %s: persist retired scheduled ids: %v", run, err)
		}
		q.invalidateSummary(run)
	} else {
		if err := q.save(run); err != nil {
			rollback()
			q.mu.Unlock()
			fail(w, err)
			return
		}
		if q.laterErr == "" && (plainLaterChanged || q.laterDirty) {
			if err := q.savePlainLater(run); err != nil {
				// queue.json (and queue-session.json) already committed the edit +
				// RetiredLater; mark dirty so deliverAll retries queue-later.json.
				q.laterDirty = true
				log.Printf("queue %s: scheduled file: %v", run, err)
			}
		}
	}
	v := s.queue.viewContext(ctx, run, q, t)
	q.mu.Unlock()
	s.queue.changed(run, terms)
	s.writeQueueResponse(w, r, run, v)
}

var (
	errNoItem       = errors.New("这条排队消息不存在")
	errDelivered    = errors.New("这条消息已经送达")
	errQueueChanged = errors.New("排队消息已经变了，请刷新后再排序")
)

func (s *Server) putQueueItem(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text   *string `json:"text"`
		Submit *bool   `json:"submit"`
	}
	if err := decode(r, queueMaxBody, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	id := r.PathValue("id")
	s.editQueue(w, r, func(q *runQueue) error {
		i := indexOf(q.doc.Items, id)
		if i < 0 {
			return errNoItem
		}
		it := q.doc.Items[i]
		if it.Native != nil {
			return errHeld{nativeReadOnly}
		}
		if it.DeliveryUnknown != "" {
			return errHeld{unknownDeliveryHold(it)}
		}
		if it.Pasted != nil {
			return errHeld{"这条已粘进 Agent 的输入框，不能再改：撤回后重新发送"}
		}
		if body.Text != nil {
			text, err := checkQueueTextFor(*body.Text, len(it.Images) > 0)
			if err != nil {
				return err
			}
			it.Text = text
		}
		if body.Submit != nil {
			it.Submit = *body.Submit
		}
		it.Updated = time.Now().UTC()
		if f := q.doc.Native; f != nil && f.Item == id {
			q.doc.Native = nil // an edited message gets a fresh try
		}
		items := append([]queueItem{}, q.doc.Items...)
		items[i] = it
		q.doc.Items = items
		return nil
	})
}

func (s *Server) deleteQueueItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.editQueue(w, r, func(q *runQueue) error {
		removedItems := false
		if i := indexOf(q.doc.Items, id); i >= 0 {
			if q.doc.Items[i].Native != nil {
				return errHeld{nativeReadOnly}
			}
			item := q.doc.Items[i]
			q.retainQueueAttempt(item, false, "此消息的 Argo 记录已移除；没有重新发送")
			q.doc.Items = append(append([]queueItem{}, q.doc.Items[:i]...), q.doc.Items[i+1:]...)
			if !item.NotBefore.IsZero() && item.Target == nil && item.attempt == nil && len(item.Images) == 0 {
				q.retireLaterID(id)
			}
			removedItems = true
		}
		if !removedItems && q.laterErr != "" {
			// It may be one of the scheduled messages loomd cannot read.
			return errHeld{q.laterErr + "；没有撤回"}
		}
		removedLater := false
		if q.laterErr == "" && len(q.later) > 0 {
			kept := make([]queueItem, 0, len(q.later))
			for _, it := range q.later {
				if it.ID == id {
					if !removedItems && !removedLater {
						q.retainQueueAttempt(it, false, "此定时消息已撤回，没有发送")
					}
					if !isSessionItem(it) {
						q.retireLaterID(id)
					}
					removedLater = true
					continue
				}
				kept = append(kept, it)
			}
			if removedLater {
				q.later = kept
			}
		}
		if !removedItems && !removedLater {
			if slices.Contains(q.doc.Sent, id) {
				return errDelivered
			}
			return errNoItem
		}
		return nil
	})
}

func (s *Server) clearQueue(w http.ResponseWriter, r *http.Request) {
	// AG-16: the page sends the ids it asked about; a message queued after
	// the question stays. The ids are required (BG76-02).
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
		fail(w, markNotSent(invalid("缺少 ids：清空只撤回列出的消息")))
		return
	}
	gone := func(it queueItem) bool { return slices.Contains(*body.IDs, it.ID) }
	s.editQueue(w, r, func(q *runQueue) error {
		for _, it := range q.doc.Items {
			if it.Native != nil && gone(it) {
				return errHeld{nativeReadOnly}
			}
		}
		retained := map[string]bool{}
		for _, it := range q.doc.Items {
			if gone(it) {
				q.retainQueueAttempt(it, false, "此消息的 Argo 记录已移除；没有重新发送")
				retained[it.ID] = true
				if !it.NotBefore.IsZero() && it.Target == nil && it.attempt == nil && len(it.Images) == 0 {
					q.retireLaterID(it.ID)
				}
			}
		}
		if q.laterErr == "" {
			for _, it := range q.later {
				if gone(it) {
					if !retained[it.ID] {
						q.retainQueueAttempt(it, false, "此消息的 Argo 记录已移除；没有重新发送")
						retained[it.ID] = true
					}
					if !isSessionItem(it) {
						q.retireLaterID(it.ID)
					}
				}
			}
			q.later = slices.DeleteFunc(slices.Clone(q.later), gone)
		}
		q.doc.Items = slices.DeleteFunc(slices.Clone(q.doc.Items), gone)
		if q.doc.Items == nil {
			q.doc.Items = []queueItem{}
		}
		return nil
	})
}

func (s *Server) reorderQueue(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Order []string `json:"order"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, markNotSent(err))
		return
	}
	s.editQueue(w, r, func(q *runQueue) error {
		if why := q.nativeUnknownHold(); why != "" {
			return errHeld{why}
		}
		if len(body.Order) != len(q.doc.Items) {
			return errQueueChanged
		}
		out := make([]queueItem, 0, len(body.Order))
		seen := map[string]bool{}
		for _, id := range body.Order {
			i := indexOf(q.doc.Items, id)
			if i < 0 || seen[id] {
				return errQueueChanged
			}
			seen[id] = true
			out = append(out, q.doc.Items[i])
		}
		for i, it := range q.doc.Items {
			if it.Native != nil && out[i].ID != it.ID {
				return errHeld{nativeReadOnly}
			}
		}
		if p := q.pastedHead(); p != nil && out[0].ID != p.ID {
			return errHeld{pastedHold}
		}
		q.doc.Items = out
		return nil
	})
}

// sendQueue is 「立即发送」: one item (id) or all of them, in order, while
// the Agent works or is idle — but never into a terminal that no longer runs
// it, nor into a question waiting on the user (nowHold).
func (s *Server) sendQueue(w http.ResponseWriter, r *http.Request, id string) {
	ctx, run := r.Context(), r.PathValue("run")
	q, t, terms := s.lockRequestQueue(w, r)
	if q == nil {
		return
	}
	defer s.queue.releaseContext(ctx, run, q)
	if err := nowHoldErr(t); err != nil {
		q.mu.Unlock()
		writeError(w, http.StatusConflict, markNotSent(err))
		return
	}
	s.queue.maybeClearTimedOutStartingContext(ctx, q, t)
	if ctx.Err() != nil {
		q.mu.Unlock()
		return
	}
	if q.starting {
		q.mu.Unlock()
		writeError(w, http.StatusConflict, markNotSent(errHeld{startingHold}))
		return
	}
	if q.interrupting {
		q.mu.Unlock()
		writeError(w, http.StatusConflict, markNotSent(errors.New("「打断并发送」还在进行，稍后再试")))
		return
	}
	if q.switchingModel {
		q.mu.Unlock()
		writeError(w, http.StatusConflict, markNotSent(errors.New(modelSwitchHold)))
		return
	}
	handedOff, locked := false, true
	n, err := func() (int, error) {
		if !q.doc.HeldAt.IsZero() {
			// 「立即发送」 is the user's go-ahead after 「打断」.
			i := indexOf(q.doc.Items, id)
			q.releaseHold(t, id != "" && i >= 0 && q.doc.Items[i].clearsSession(t.engine))
			if err := q.save(run); err != nil {
				return 0, err
			}
		}
		n := 0
		for {
			if err := ctx.Err(); err != nil {
				return n, markNotSent(err)
			}
			i := 0
			if id != "" {
				if i = indexOf(q.doc.Items, id); i < 0 {
					return n, markNotSent(errNoItem)
				}
			} else {
				i = slices.IndexFunc(q.doc.Items, func(it queueItem) bool { return !it.nativeAccepted() && !it.detached() })
				if i < 0 {
					return n, nil
				}
			}
			it := q.doc.Items[i]
			if it.Native != nil {
				return n, markNotSent(errHeld{nativeReadOnly + ": " + it.Native.Note})
			}
			if why := q.nativeUnknownHold(); why != "" {
				return n, markNotSent(errHeld{why})
			}
			if it.DeliveryUnknown != "" {
				return n, markNotSent(errHeld{unknownDeliveryHold(it)})
			}
			if it.Target != nil {
				if err := s.queue.checkIdentity(q, t, it); errors.Is(err, errWakeOrigin) {
					if err := s.queue.discardSession(run, q, it, err); err != nil {
						return n, err
					}
					return n, markNotSent(errWakeOrigin)
				}
			}
			if p := q.pastedHead(); p != nil && p.ID != it.ID {
				return n, markNotSent(errHeld{pastedHold}) // it would join the pasted text
			}
			// After a failed native hand-off, 「立即发送」 is the user's way out:
			// it pastes, as the hold says. A pasted message gets its Enter.
			var handled, changed bool
			var nativeErr error
			var preOffset int64
			var hasPreOffset bool
			if it.Pasted != nil {
				preOffset, hasPreOffset = it.Pasted.Offset, true
				var out bool
				var err error
				out, locked, err = s.queue.enterPasted(ctx, q, t, it)
				if err != nil {
					if errors.Is(err, errAgentInputUnknown) {
						q.markUnknown(it, err)
						return n, markMaybeSent(errors.Join(err, q.save(run)))
					}
					return n, err
				}
				if out { // sent from the terminal meanwhile: already taken out
					n++
					if err := q.save(run); err != nil || id != "" {
						return n, err
					}
					continue
				}
				handled = true
			} else if f := q.doc.Native; f == nil || f.Item != it.ID {
				handled, changed, nativeErr = s.queue.nativeDeliverMode(ctx, run, q, t, it, false)
				if changed {
					handedOff = true
				}
			}
			if errors.Is(nativeErr, errWakeOrigin) {
				if err := s.queue.discardSession(run, q, it, nativeErr); err != nil {
					return n, err
				}
				return n, nativeErr
			}
			if nativeErr != nil {
				return n, nativeErr
			}
			if f := q.doc.Native; f != nil && f.Item == it.ID {
				q.doc.Native = nil
			}
			if idx := indexOf(q.doc.Items, it.ID); handled && idx >= 0 && q.doc.Items[idx].Native != nil {
				handedOff = true
				if id != "" {
					return n, nil
				}
				continue
			}
			if !handled {
				preOffset, hasPreOffset = t.preWriteTranscriptEOF()
				if err := s.queue.writePTYWith(ctx, q, t, it, true, false, false); err != nil {
					if errors.Is(err, errWakeOrigin) {
						if serr := s.queue.discardSession(run, q, it, err); serr != nil {
							return n, markMaybeSent(serr)
						}
						return n, err
					}
					if errors.Is(err, errAgentInputUnknown) {
						q.markUnknown(it, err)
						return n, markMaybeSent(errors.Join(err, q.save(run)))
					}
					var noEnter errNoEnter
					if errors.As(err, &noEnter) {
						// Pasted without its Enter: used up, not sent again.
						if err := q.completePTY(run, it, false, noEnter.msg); err != nil {
							return n + 1, markMaybeSent(err)
						}
						heldErr := error(errHeld{noEnter.msg})
						if noEnter.dialog {
							heldErr = withCode(heldErr, "dialog_enter")
						}
						return n + 1, markMaybeSent(heldErr)
					}
					var notAt errNotAtPrompt
					if errors.As(err, &notAt) {
						heldErr := error(errHeld{notAt.msg + "，没有写入"})
						if notAt.dialog {
							heldErr = withCode(heldErr, "dialog")
						}
						return n, markNotSent(heldErr)
					}
					return n, err
				}
			}
			n++
			if err := q.completePTYWithOffset(run, it, true, "", preOffset, hasPreOffset); err != nil {
				return n, err
			}
			if id != "" {
				return n, nil
			}
		}
	}()
	if !locked {
		s.queue.changed(run, terms)
		return
	}
	v := s.queue.viewContext(ctx, run, q, t)
	var item *queueItem
	if i := indexOf(q.doc.Items, id); id != "" && i >= 0 && q.doc.Items[i].Native != nil {
		row := cloneQueueItem(q.doc.Items[i])
		item = &row
	}
	q.mu.Unlock()
	s.queue.changed(run, terms)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		if n > 0 || handedOff {
			err = markMaybeSent(err)
		}
		if errors.Is(err, errNoItem) {
			writeError(w, http.StatusNotFound, err)
			return
		}
		queueFail(w, err) // errDialog: 409, the message stays queued
		return
	}
	s.writeQueueResponse(w, r, run, DeliverResult{Delivered: n > 0, Item: item, Queue: v})
}

func (s *Server) sendQueueItem(w http.ResponseWriter, r *http.Request) {
	s.sendQueue(w, r, r.PathValue("id"))
}

func (s *Server) flushQueue(w http.ResponseWriter, r *http.Request) { s.sendQueue(w, r, "") }

// registerQueue mounts the queue routes.
func (s *Server) registerQueue(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/agents/{run}/queue", boundedQueueResponse(s.getQueue))
	mux.HandleFunc("GET /api/agents/{run}/queue/{id}", s.getQueueItem)
	mux.HandleFunc("POST /api/agents/{run}/queue", boundedQueueResponse(s.queueAttempt(s.idempotent(s.postQueue))))

	mux.HandleFunc("PUT /api/agents/{run}/queue", boundedQueueResponse(s.reorderQueue))
	mux.HandleFunc("DELETE /api/agents/{run}/queue", boundedQueueResponse(s.clearQueue))
	mux.HandleFunc("DELETE /api/agents/{run}/queue/native", boundedQueueResponse(s.hideAcceptedNativeQueueItems))
	mux.HandleFunc("POST /api/agents/{run}/queue/flush", boundedQueueResponse(s.flushQueue))
	mux.HandleFunc("PUT /api/agents/{run}/queue/{id}", boundedQueueResponse(s.putQueueItem))
	mux.HandleFunc("DELETE /api/agents/{run}/queue/{id}", boundedQueueResponse(s.deleteQueueItem))
	mux.HandleFunc("DELETE /api/agents/{run}/queue/{id}/native", boundedQueueResponse(s.hideNativeQueueItem))
	mux.HandleFunc("POST /api/agents/{run}/queue/{id}/send", boundedQueueResponse(s.sendQueueItem))
	mux.HandleFunc("GET /api/complete", s.complete)                       // composer @ completion (complete.go)
	mux.HandleFunc("GET /api/slash-commands", s.slashCommands)            // composer / completion (FT118-01)
	mux.HandleFunc("GET /api/complete/sessions", s.completeSessionList)   // composer @ sessions (FT177-01)
	mux.HandleFunc("GET /api/complete/session-ref", s.completeSessionRef) // the picked session's reference block
}
