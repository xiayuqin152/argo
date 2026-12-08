package server

// Resuming a closed Agent's session starts a new run (sessions.go
// launchSession), and queues are kept per run: without this the messages the
// user queued for the old run stayed there and were never delivered
// (FT16-02). The new run takes them over, in their order and before anything
// queued later, and waits for its CLI to come up before the normal queue
// rules apply.

import (
	"errors"
	"log"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
)

// startingHold is the queue hold of a resumed run whose CLI is not ready yet.
const startingHold = "Agent 正在启动，就绪后按顺序送达"

// movable reports that a queued item was sent by the user (a page or the
// composer) rather than by Loom itself for that run (automation reports).
func movable(it queueItem) bool {
	return it.Native == nil && it.Source != "automation" && it.Target == nil && it.Source != debateSource && it.Source != "approval" && it.DeliveryUnknown == ""
}

// runsOfSession lists the runs bound to m's native session other than m itself,
// oldest first, so their messages keep the order they were queued in.
func runsOfSession(m model.Manifest, home, session string) ([]string, error) {
	runs, err := store.List() // newest first
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range runs {
		if r.ID == m.ID {
			continue
		}
		ok, err := providers.MatchesNativeSession(r, m.Profile.Engine, home, session)
		if err != nil {
			continue // a run whose native home cannot be resolved is not this session's
		}
		if ok {
			out = append(out, r.ID)
		}
	}
	slices.Reverse(out)
	return out, nil
}

// adopt moves the user's undelivered messages of the runs from into run's
// queue and returns how many moved. Each source is written only after run's
// queue holds its messages; when the source cannot be written, run's queue
// is put back, so a message is never in both (nor lost). Items run already
// has (by id) are not added twice.
func (h *queueHub) adopt(run string, from []string) (int, error) {
	dst, err := h.get(run)
	if err != nil {
		return 0, err
	}
	defer h.release(run, dst)
	moved := 0
	for _, src := range from {
		n, err := h.adoptFrom(run, dst, src)
		moved += n
		if err != nil {
			return moved, err
		}
	}
	return moved, nil
}

func (h *queueHub) adoptFrom(run string, dst *runQueue, src string) (int, error) {
	q, err := h.get(src)
	if err != nil {
		return 0, err
	}
	defer h.release(src, q)
	// Lock order: the source, then the new run (never a source itself).
	q.mu.Lock()
	defer q.mu.Unlock()
	dst.mu.Lock()
	defer dst.mu.Unlock()
	dstItems, dstLater, dstHidden := slices.Clone(dst.doc.Items), dst.later, slices.Clone(dst.hidden)
	movableCount := 0
	for _, it := range q.doc.Items {
		if movable(it) {
			movableCount++
		}
	}
	if q.laterErr == "" && dst.laterErr == "" {
		for _, it := range q.later {
			if movable(it) {
				movableCount++
			}
		}
	}
	if movableCount > 0 {
		dst.makeRoomFromNativeAccepted(queueMaxItems - len(dst.later) - movableCount)
	}
	room := queueMaxItems - len(dst.doc.Items) - len(dst.later)
	take, keep := split(q.doc.Items, &room)
	take = slices.Clone(take)
	for i := range take {
		take[i].Pasted = nil // the new run's input box does not hold it
	}
	var takeLater, keepLater []queueItem
	if q.laterErr == "" && dst.laterErr == "" {
		takeLater, keepLater = split(q.later, &room)
	}
	if len(take)+len(takeLater) == 0 {
		dst.doc.Items, dst.hidden = dstItems, dstHidden
		return 0, nil
	}
	// The new run holds them first; the source is written only then, and a
	// failed source write puts the new run back.
	undoDst := func() {
		dst.doc.Items, dst.later, dst.hidden = dstItems, dstLater, dstHidden
		if err := errors.Join(dst.save(run), dst.saveLater(run)); err != nil {
			log.Printf("queue %s: undo of a failed move from %s: %v", run, src, err)
		}
	}
	dst.doc.Items = append(append([]queueItem{}, dst.doc.Items...), take...)
	dst.later = append(append([]queueItem{}, dstLater...), takeLater...)
	if err := errors.Join(dst.save(run), dst.saveLater(run)); err != nil {
		undoDst()
		return 0, err
	}
	oldDoc, oldLater, oldHidden := q.doc, q.later, q.hidden
	for _, items := range [][]queueItem{take, takeLater} {
		for _, it := range items {
			q.retainQueueAttempt(it, false, "此消息已随原会话移至 "+run+"，没有重新排队")
		}
	}
	q.doc.Items = keep
	if q.doc.headFailure() == nil {
		q.doc.Native = nil
	}
	q.doc.Moved = &queueMove{Run: run, Count: len(take) + len(takeLater), At: time.Now().UTC()}
	if err := q.save(src); err != nil {
		q.doc, q.hidden = oldDoc, oldHidden
		undoDst()
		return 0, err
	}
	if len(takeLater) > 0 {
		q.later = keepLater
		if err := q.saveLater(src); err != nil {
			q.doc, q.later, q.hidden = oldDoc, oldLater, oldHidden
			if rerr := q.save(src); rerr != nil {
				log.Printf("queue %s: undo of a failed move to %s: %v", src, run, rerr)
			}
			undoDst()
			return 0, err
		}
	}
	dst.starting = true
	dst.startWaitDone = false
	return len(take) + len(takeLater), nil
}

// split separates the messages the user sent (up to *room of them) from the
// ones that stay.
func split(items []queueItem, room *int) (take, keep []queueItem) {
	for _, it := range items {
		if movable(it) && *room > 0 {
			take = append(take, it)
			*room--
		} else {
			keep = append(keep, it)
		}
	}
	return take, keep
}

// adoptQueues runs after a resume launched run on the native session: it
// takes over the older runs' messages and lets them go once the CLI is
// ready. Failures are logged; the messages then stay in the old run, where a
// later resume finds them again.
func (s *Server) adoptQueues(m model.Manifest, term, home, session string) {
	from, err := runsOfSession(m, home, session)
	if err != nil {
		log.Printf("queue %s: %v", m.ID, err)
		return
	}
	n, err := s.queue.adopt(m.ID, from)
	if err != nil {
		log.Printf("queue %s: moving the queued messages of the resumed session: %v", m.ID, err)
	}
	if n == 0 {
		return
	}
	s.goBG(func() {
		if err := s.waitReady(s.ctx, term, m); err != nil {
			if errors.Is(err, errViewerStart) {
				log.Printf("queue %s: %v; queued messages retained", m.ID, err)
				if q, qerr := s.queue.get(m.ID); qerr == nil {
					q.mu.Lock()
					if q.starting {
						q.startWaitDone = true
					}
					q.mu.Unlock()
					s.queue.release(m.ID, q)
				}
				return
			}
			log.Printf("queue %s: %v; delivering by the normal rules", m.ID, err)
		}
		if q, err := s.queue.get(m.ID); err == nil {
			q.mu.Lock()
			q.starting = false
			q.startWaitDone = false
			q.mu.Unlock()
			s.queue.release(m.ID, q)
		}
		s.queue.kick(m.ID)
	})
}
