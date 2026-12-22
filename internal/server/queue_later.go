package server

// 「稍后发送」 (FT23-02): a message with a time (notBefore) waits in the run's
// queue-later.json until then and joins the end of the ordinary queue when
// it is due; from there the queue rules deliver it (an Agent waiting on a
// question keeps it queued). The file is separate from queue.json and
// versioned (D68): an older loomd ignores it, so after a rollback scheduled
// messages are kept rather than sent early or dropped by a rewrite, and a
// file of another version is only read, never delivered or rewritten.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"loom/internal/agent/store"
)

const (
	laterFileName = "queue-later.json"
	laterVersion  = 1
	// laterMax is how far ahead a message may be scheduled.
	laterMax = 7 * 24 * time.Hour
)

type laterDoc struct {
	Version int         `json:"version"`
	Items   []queueItem `json:"items"`
}

// loadLater reads run's scheduled messages into q; q is locked. A missing
// file is an empty list; an unreadable one or another version sets
// q.laterErr, which keeps the file untouched.
func (q *runQueue) loadLater(run string) {
	var d laterDoc
	err := store.Read(run, laterFileName, &d)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		q.laterErr = fmt.Sprintf("定时消息文件读不出（%v），没有送达，也不会改写", err)
	case d.Version != laterVersion:
		q.laterErr = fmt.Sprintf("定时消息文件是第 %d 版（这个 Argo 只认第 %d 版），没有送达，也不会改写", d.Version, laterVersion)
	default:
		q.later = d.Items
	}
}

// writePlainLater persists only non-session items in queue-later.json; q is locked.
func (q *runQueue) writePlainLater(run string) error {
	items := withoutSession(q.later)
	if len(items) == 0 {
		dir, err := store.Dir(run)
		if err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(dir, laterFileName)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return store.Write(run, laterFileName, laterDoc{Version: laterVersion, Items: items})
}

// savePlainLater persists only queue-later.json without re-running saveSession;
// q is locked and q.laterErr is empty.
func (q *runQueue) savePlainLater(run string) error {
	err := q.writePlainLater(run)
	if err == nil {
		q.laterDirty = false
	}
	q.invalidateSummary(run)
	return err
}

// saveLater persists q.later; q is locked and q.laterErr is empty.
func (q *runQueue) saveLater(run string) error {
	err := q.saveSession(run, func() error { return q.writePlainLater(run) })
	if err == nil {
		q.laterDirty = false
	}
	q.invalidateSummary(run)
	return err
}

// checkNotBefore validates the time of a scheduled message.
func checkNotBefore(at, now time.Time) error {
	if !at.After(now) {
		return invalid("定时发送的时间已经过了")
	}
	if at.Sub(now) > laterMax {
		return invalid("定时发送最多提前 7 天")
	}
	return nil
}

// schedule adds it to run's scheduled messages; q is locked.
func (q *runQueue) schedule(run string, it queueItem) error {
	if q.laterErr != "" {
		return markNotSent(invalid("%s", q.laterErr))
	}
	beforeItems := slices.Clone(q.doc.Items)
	beforeHidden := slices.Clone(q.hidden)
	q.makeRoomFromNativeAccepted(queueMaxItems - len(q.later) - 1)
	if len(q.doc.Items)+len(q.later) >= queueMaxItems {
		q.doc.Items = beforeItems
		q.hidden = beforeHidden
		return markNotSent(invalid("排队消息已满（%d 条），先发送或撤回一些", queueMaxItems))
	}
	q.later = append(append([]queueItem{}, q.later...), it)
	if err := q.saveLater(run); err != nil {
		q.later = q.later[:len(q.later)-1]
		q.doc.Items = beforeItems
		q.hidden = beforeHidden
		return err
	}
	return nil
}

// promoteDue moves the scheduled messages whose time has come to the end of
// the queue, in their time order, and returns how many moved; q is locked.
// Plain scheduled items record their retirement in queue.json atomically with
// promotion, while session-constrained items move Later -> Items atomically in
// a single queue-session.json write (never retiring them in queue.json ahead of
// queue-session.json). If rewriting queue-later.json fails afterwards,
// q.laterDirty stays set so subsequent ticks retry it.
func (h *queueHub) promoteDue(run string, q *runQueue, now time.Time) (int, error) {
	if q.laterErr != "" {
		return 0, nil
	}
	retryDirty := func() {
		if !q.laterDirty {
			return
		}
		if err := q.saveLater(run); err != nil {
			log.Printf("queue %s: scheduled file: %v", run, err)
		} else {
			q.laterDirty = false
		}
	}
	if len(q.later) == 0 {
		retryDirty()
		return 0, nil
	}
	var due, keep []queueItem
	for _, it := range q.later {
		if now.Before(it.NotBefore) {
			keep = append(keep, it)
		} else {
			due = append(due, it)
		}
	}
	if len(due) == 0 {
		retryDirty()
		return 0, nil
	}
	slices.SortStableFunc(due, func(a, b queueItem) int { return a.NotBefore.Compare(b.NotBefore) })
	beforeItems := q.doc.Items
	beforeRetired := slices.Clone(q.doc.RetiredLater)
	beforeLater := q.later
	items := append([]queueItem{}, beforeItems...)
	added := 0
	retiredChanged := false
	hasDuePlain := false
	hasDueSession := false
	for _, it := range due {
		session := isSessionItem(it)
		if session {
			hasDueSession = true
		} else {
			hasDuePlain = true
		}
		suppressed := indexOf(items, it.ID) >= 0 ||
			slices.Contains(q.doc.Sent, it.ID) ||
			q.isHiddenID(it.ID) ||
			slices.Contains(q.doc.RetiredLater, it.ID)
		if !suppressed {
			items = append(items, it)
			added++
		}
		if !session {
			if q.retireLaterID(it.ID) {
				retiredChanged = true
			}
		}
	}
	q.later = keep
	if added > 0 || retiredChanged || hasDueSession {
		q.doc.Items = items
		if err := q.save(run); err != nil {
			q.doc.Items = beforeItems
			q.doc.RetiredLater = beforeRetired
			q.later = beforeLater
			return 0, err
		}
	}
	if hasDuePlain || q.laterDirty {
		if err := q.saveLater(run); err != nil {
			q.laterDirty = true
			log.Printf("queue %s: scheduled file: %v", run, err)
		} else {
			q.laterDirty = false
		}
	}
	return added, nil
}

// laterDue reports a scheduled message whose time has come; q is locked.
func (q *runQueue) laterDue(now time.Time) bool {
	if q.laterErr != "" {
		return false
	}
	for _, it := range q.later {
		if !now.Before(it.NotBefore) {
			return true
		}
	}
	return false
}
