package server

// Resuming a closed Agent's session starts a new run (sessions.go
// launchSession), and queues are kept per run: without this the messages the
// user queued for the old run stayed there and were never delivered
// (FT16-02). The new run takes them over, in their order and before anything
// queued later, and waits for its CLI to come up before the normal queue
// rules apply.

import (
	"context"
	"errors"
	"log"
	"os"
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
	return !it.detached() && it.Native == nil && it.Source != "automation" && it.Target == nil && it.Source != debateSource && it.Source != "approval" && it.DeliveryUnknown == ""
}

// runsOfSession lists the runs bound to m's native session other than m itself,
// excluding runs created after m, oldest first, so their messages keep the
// order they were queued in.
func runsOfSession(m model.Manifest, home, session string) ([]string, error) {
	runs, _, err := store.ListReadOnly() // newest first
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range runs {
		if r.ID == m.ID || r.WorkspaceID != m.WorkspaceID || r.Profile.Engine != m.Profile.Engine {
			continue
		}
		if !m.Created.IsZero() && r.Created.After(m.Created) {
			continue
		}
		// A launch alias still guards concurrent writers, but it must not
		// claim a queue after /clear or /resume moved the conversation.
		b, err := providers.ReadBinding(r.ID)
		if errors.Is(err, os.ErrNotExist) {
			b = providers.Binding{SessionID: r.RootSessionID, Transcript: r.Transcript}
		} else if err != nil {
			continue
		}
		if r.Profile.Engine == "codex" && b.SessionID == "" && b.Transcript != "" {
			b = providers.CodexRootBinding(home, "", b)
		}
		if b.SessionID != session || !providers.SameSessionDir(providers.RunSessionHomeFor(r, b), home) {
			continue
		}
		if m.Transcript != "" {
			if r.Profile.Engine == "claude" && b.Transcript == "" {
				// No hook yet. A launch only identifies this project's
				// transcript, even when a sibling uses the same session ID.
				files := providers.ClaudeLaunchTranscripts(context.Background(), home, r.CWD, session)
				if !slices.ContainsFunc(files, func(path string) bool { return providers.SameSessionDir(path, m.Transcript) }) {
					continue
				}
			} else if b.Transcript != "" && !providers.SameSessionDir(providers.RunTranscriptFor(r, b), m.Transcript) {
				continue
			}
		}
		if r.Profile.Engine == "codex" {
			var doc queueDoc
			if err := store.Read(r.ID, queueFileName, &doc); err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					continue
				}
			} else if session != "" && doc.CodexClear.covers(r.LaunchID, session, home) {
				continue
			}
		}
		out = append(out, r.ID)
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
	return h.adoptSession(run, from, "", "")
}

type adoptResult struct {
	moved     int
	watchGen  uint64
	needWatch bool
	needKick  bool
}

// holdForAdoptLocked updates q's startup hold when messages are adopted for
// launch. If launchAgent already armed or finished a readiness watch for this
// exact launch, it preserves that state instead of superseding or wedging it.
// q.mu must be held.
func (q *runQueue) holdForAdoptLocked(launch string) (watchGen uint64, needWatch bool, needKick bool, prevCancel context.CancelFunc) {
	if launch != "" && q.startLaunch == launch {
		if q.startReady && !q.starting {
			return 0, false, true, nil
		}
		if q.starting {
			return 0, false, false, nil
		}
	}
	prevCancel = q.startCancel
	q.startCancel = nil
	q.startGen++
	q.starting = true
	q.startWaitDone = false
	q.startLaunch = launch
	q.startReady = false
	return q.startGen, true, false, prevCancel
}

func (h *queueHub) adoptSession(run string, from []string, home, session string) (int, error) {
	dst, err := h.get(run)
	if err != nil {
		return 0, err
	}
	defer h.release(run, dst)
	res, err := h.adoptInto(run, dst, from, home, session, "")
	return res.moved, err
}

func (h *queueHub) adoptInto(run string, dst *runQueue, from []string, home, session, launch string) (adoptResult, error) {
	var out adoptResult
	for _, src := range from {
		res, err := h.adoptFromSessionLaunch(run, dst, src, home, session, launch)
		out.moved += res.moved
		if res.needWatch {
			out.needWatch = true
			out.watchGen = res.watchGen
			out.needKick = false
		} else if res.needKick && !out.needWatch {
			out.needKick = true
		}
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// Enter can land between the last live poll and terminal close. With no
// composer to check, require an exact prompt in the original transcript.
func (q *runQueue) reconcileResumePaste(src string) error {
	head := q.pastedHead()
	if head == nil || !movable(*head) {
		return nil
	}
	it := cloneQueueItem(*head)
	mark := it.Pasted
	if err := mark.bindCurrent(src, q.doc.CodexClear, false); errors.Is(err, errWakeOrigin) {
		return q.parkPasted(src)
	} else if err != nil || !it.Submit || mark.Path == "" || len(it.Images) != 0 {
		return err
	}
	m, err := store.ManifestReadOnly(src)
	if err != nil {
		return err
	}
	t := target{run: src, manifest: m, session: mark.Session}
	seen, edited, _, err := mark.scanPrompt(it.Text, q.earlierInputs(t, *mark))
	if err != nil || !seen || edited || mark.Engine == "codex" && !mark.progress.confirmed {
		return err
	}
	return q.pastedOut(t, it, false, false)
}

func (h *queueHub) adoptFrom(run string, dst *runQueue, src string) (int, error) {
	return h.adoptFromSession(run, dst, src, "", "")
}

func (h *queueHub) adoptFromSession(run string, dst *runQueue, src, home, session string) (int, error) {
	res, err := h.adoptFromSessionLaunch(run, dst, src, home, session, "")
	return res.moved, err
}

func (h *queueHub) adoptFromSessionLaunch(run string, dst *runQueue, src, home, session, launch string) (adoptResult, error) {
	if src == run {
		return adoptResult{}, nil
	}
	q, err := h.get(src)
	if err != nil {
		return adoptResult{}, err
	}
	defer h.release(src, q)
	var prevCancel context.CancelFunc
	defer func() {
		if prevCancel != nil {
			prevCancel()
		}
	}()
	// Lock both queues in canonical run-ID order so concurrent adoptions in
	// opposite directions cannot AB-BA deadlock.
	if src < run {
		q.mu.Lock()
		defer q.mu.Unlock()
		dst.mu.Lock()
		defer dst.mu.Unlock()
	} else {
		dst.mu.Lock()
		defer dst.mu.Unlock()
		q.mu.Lock()
		defer q.mu.Unlock()
	}
	if q.doc.CodexClear != nil {
		m, err := store.ManifestReadOnly(src)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return adoptResult{}, nil
			}
		} else if m.Profile.Engine == "codex" {
			checkHome, checkSession := home, session
			if checkSession == "" {
				b, berr := providers.ReadBinding(src)
				if errors.Is(berr, os.ErrNotExist) {
					b = providers.Binding{SessionID: m.RootSessionID, Transcript: m.Transcript}
					berr = nil
				}
				if berr != nil {
					return adoptResult{}, nil
				}
				if b.SessionID == "" && b.Transcript != "" {
					b = providers.CodexRootBinding(providers.RunSessionHomeFor(m, b), "", b)
				}
				checkSession = b.SessionID
				if checkHome == "" {
					checkHome = providers.RunSessionHomeFor(m, b)
				}
			}
			if checkSession != "" && q.doc.CodexClear.covers(m.LaunchID, checkSession, checkHome) {
				return adoptResult{}, nil
			}
		}
	}
	if err := q.reconcileResumePaste(src); err != nil {
		return adoptResult{}, err
	}
	dstItems, dstLater, dstHidden := slices.Clone(dst.doc.Items), dst.later, slices.Clone(dst.hidden)
	seen := make(map[string]bool, len(dst.doc.Items)+len(dst.later)+len(dst.doc.Sent)+len(dst.hidden)+len(dst.doc.RetiredLater))
	for _, it := range dst.doc.Items {
		seen[it.ID] = true
	}
	for _, it := range dst.later {
		seen[it.ID] = true
	}
	for _, id := range dst.doc.Sent {
		seen[id] = true
	}
	for _, row := range dst.hidden {
		seen[row.Item.ID] = true
	}
	for _, id := range dst.doc.RetiredLater {
		seen[id] = true
	}
	countSeen := make(map[string]bool, len(seen))
	for id := range seen {
		countSeen[id] = true
	}
	movableCount := 0
	for _, it := range q.doc.Items {
		if movable(it) && !countSeen[it.ID] {
			countSeen[it.ID] = true
			movableCount++
		}
	}
	if q.laterErr == "" && dst.laterErr == "" {
		for _, it := range q.later {
			if movable(it) && !countSeen[it.ID] {
				countSeen[it.ID] = true
				movableCount++
			}
		}
	}
	if movableCount > 0 {
		dst.makeRoomFromNativeAccepted(queueMaxItems - len(dst.later) - movableCount)
	}
	room := queueMaxItems - len(dst.doc.Items) - len(dst.later)
	take, keep, dropped := splitDedup(q.doc.Items, &room, seen)
	var takeLater, keepLater, droppedLater []queueItem
	laterDropped := false
	if q.laterErr == "" && dst.laterErr == "" {
		takeLater, keepLater, droppedLater = splitDedup(q.later, &room, seen)
		laterDropped = len(keepLater) != len(q.later)
	}
	if len(take)+len(takeLater) == 0 {
		dst.doc.Items, dst.hidden = dstItems, dstHidden
		return adoptResult{}, nil
	}
	// The new run holds them first; the source is written only then, and a
	// failed source write puts the new run back.
	saveDst := func() error {
		if err := dst.save(run); err != nil {
			return err
		}
		if len(takeLater) > 0 {
			return dst.savePlainLater(run)
		}
		return nil
	}
	undoDst := func() {
		dst.doc.Items, dst.later, dst.hidden = dstItems, dstLater, dstHidden
		if err := saveDst(); err != nil {
			log.Printf("queue %s: undo of a failed move from %s: %v", run, src, err)
		}
	}
	dst.doc.Items = slices.Clone(dst.doc.Items)
	for _, it := range take {
		if it.Pasted != nil && it.Submit {
			it.DeliveryUnknown = "原终端关闭前已粘贴，无法确认是否手动提交，请核对会话记录"
		}
		it.Pasted = nil // the new run's input box does not hold it
		dst.doc.Items = append(dst.doc.Items, it)
	}
	dst.later = append(append([]queueItem{}, dstLater...), takeLater...)
	if err := saveDst(); err != nil {
		undoDst()
		return adoptResult{}, err
	}
	oldDoc, oldLater, oldHidden := q.doc, q.later, q.hidden
	oldDoc.RetiredLater = slices.Clone(q.doc.RetiredLater)
	for _, items := range [][]queueItem{take, dropped} {
		for _, it := range items {
			q.retainQueueAttempt(it, false, "此消息已随原会话移至 "+run+"，没有重新排队")
			if !it.NotBefore.IsZero() && !isSessionItem(it) {
				q.retireLaterID(it.ID)
			}
		}
	}
	for _, items := range [][]queueItem{takeLater, droppedLater} {
		for _, it := range items {
			q.retainQueueAttempt(it, false, "此消息已随原会话移至 "+run+"，没有重新排队")
			if !isSessionItem(it) {
				q.retireLaterID(it.ID)
			}
		}
	}
	q.doc.Items = keep
	if laterDropped {
		q.later = keepLater
	}
	if q.doc.headFailure() == nil {
		q.doc.Native = nil
	}
	q.doc.Moved = &queueMove{Run: run, Count: len(take) + len(takeLater), At: time.Now().UTC()}
	if err := q.save(src); err != nil {
		q.doc, q.later, q.hidden = oldDoc, oldLater, oldHidden
		undoDst()
		return adoptResult{}, err
	}
	if laterDropped {
		if err := q.savePlainLater(src); err != nil {
			q.doc, q.later, q.hidden = oldDoc, oldLater, oldHidden
			if rerr := q.save(src); rerr != nil {
				log.Printf("queue %s: undo of a failed move to %s: %v", src, run, rerr)
			}
			undoDst()
			return adoptResult{}, err
		}
	}
	watchGen, needWatch, needKick, cancel := dst.holdForAdoptLocked(launch)
	prevCancel = cancel
	return adoptResult{
		moved:     len(take) + len(takeLater),
		watchGen:  watchGen,
		needWatch: needWatch,
		needKick:  needKick,
	}, nil
}

// splitDedup separates the unique messages the user sent (up to *room of them,
// skipping ids already in seen) from the ones that stay and the deduplicated
// ones omitted from both.
func splitDedup(items []queueItem, room *int, seen map[string]bool) (take, keep, dropped []queueItem) {
	for _, it := range items {
		if !movable(it) {
			keep = append(keep, it)
			continue
		}
		if seen[it.ID] {
			dropped = append(dropped, it)
			continue
		}
		if *room > 0 {
			seen[it.ID] = true
			take = append(take, it)
			*room--
		} else {
			keep = append(keep, it)
		}
	}
	return take, keep, dropped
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
	if len(from) == 0 {
		return
	}
	dst, err := s.queue.get(m.ID)
	if err != nil {
		log.Printf("queue %s: moving the queued messages of the resumed session: %v", m.ID, err)
		return
	}
	defer s.queue.release(m.ID, dst)
	res, err := s.queue.adoptInto(m.ID, dst, from, home, session, m.LaunchID)
	if err != nil {
		log.Printf("queue %s: moving the queued messages of the resumed session: %v", m.ID, err)
	}
	if res.moved == 0 {
		return
	}
	if res.needWatch {
		s.watchQueueStartGen(term, m, dst, false, res.watchGen)
		return
	}
	if res.needKick {
		s.queue.kick(m.ID)
	}
}
