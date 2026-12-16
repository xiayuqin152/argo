package server

// Identity-constrained and uncertain messages share runQueue and its rules.
// They must not live in the unversioned queue.json: a released loomd would
// ignore the new identity/unknown field and deliver the instruction again.
// Older binaries ignore this separate file and preserve it through a downgrade.
import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/statefile"
)

const sessionQueueFile = "queue-session.json"

var sessionQueueState = statefile.Register(statefile.Kind{
	Text: statefile.UserText, Name: "agent-session-queue", Class: "agent-session-queue", Label: "绑定原会话的排队消息",
	Root: statefile.StateRoot, Glob: "sessions/*/queue-session.json", Current: 5,
	Steps: []statefile.Step{{From: 1, Up: statefile.SameShape}, {From: 2, Up: statefile.SameShape}, {From: 3, Up: upgradeQueueAttempts}, {From: 4, Up: statefile.SameShape}},
})

type sessionQueueItem struct {
	Position    int                   `json:"position"`
	Item        queueItem             `json:"item"`
	NativeHome  string                `json:"native_home,omitempty"`
	NativeInput *queueInput           `json:"native_input,omitempty"`
	Terminal    string                `json:"terminal,omitempty"`
	HiddenAt    time.Time             `json:"hidden_at,omitzero"`
	Attempt     *queueAttemptMetadata `json:"attempt,omitempty"`
	Delivered   bool                  `json:"delivered,omitempty"`
	Steered     bool                  `json:"steered,omitempty"`
	Note        string                `json:"note,omitempty"`
}
type sessionQueueDoc struct {
	Version int                `json:"version"`
	Items   []sessionQueueItem `json:"items"`
	Later   []sessionQueueItem `json:"later,omitempty"`
	// Hidden is the sole expiring outcome collection for both transports.
	// It is never part of the visible queue view.
	Hidden []sessionQueueItem `json:"hidden,omitempty"`
	Inputs []queueInput       `json:"inputs,omitempty"`
}

// A hidden HTTP receipt expires independently of its native echo. Keep
// only the transcript boundary, resolving legacy aliases before the saved
// home is discarded. Future alias changes cannot move the receipt.
func (d *sessionQueueDoc) expireHidden(now time.Time) {
	d.Hidden = slices.DeleteFunc(d.Hidden, func(row sessionQueueItem) bool {
		if !queueHiddenExpired(row, now) {
			return false
		}
		if row.NativeInput != nil {
			in := *row.NativeInput
			in.Path = providers.SessionDir(in.Path)
			if in.Path != "" && codexHomeMatches(row.NativeHome, in.Path) {
				d.Inputs = append(d.Inputs, in)
			}
		}
		return true
	})
}

// v4 keeps scheduled attempt bindings on the same sessionQueueItem shape.
func upgradeQueueAttempts(raw []byte) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if value := doc["later"]; len(value) > 0 {
		var old []queueItem
		if err := json.Unmarshal(value, &old); err != nil {
			return nil, err
		}
		rows := make([]sessionQueueItem, 0, len(old))
		for _, it := range old {
			rows = append(rows, queueSessionItem(it))
		}
		value, err := json.Marshal(rows)
		if err != nil {
			return nil, err
		}
		doc["later"] = value
	}
	return json.Marshal(doc)
}

func sessionQueuePath(run string) (string, error) {
	dir, err := store.Dir(run)
	return filepath.Join(dir, sessionQueueFile), err
}

// loadSession merges constrained entries at their saved positions. Ordinary
// queue edits and delivery continue using the same slice and queue mutex.
func (q *runQueue) loadSession(run string) error {
	path, err := sessionQueuePath(run)
	if err != nil {
		return err
	}
	d, err := sessionQueueState.Load(path)
	if err != nil {
		return err
	}
	if d.ReadOnly {
		return &statefile.ReadOnlyError{Kind: sessionQueueState, Path: path, Version: d.From}
	}
	if d.Data == nil {
		return nil
	}
	var f sessionQueueDoc
	if err := json.Unmarshal(d.Data, &f); err != nil {
		return err
	}
	slices.SortStableFunc(f.Items, func(a, b sessionQueueItem) int { return a.Position - b.Position })
	// A hidden outcome is newer than any interrupted ordinary/session copy of
	// the same ID. Even an expired outcome suppresses those stale sendable
	// copies; its HTTP replay protection itself follows the normal attempt TTL.
	hidden := make(map[string]bool, len(f.Hidden))
	for _, row := range f.Hidden {
		hidden[row.Item.ID] = true
	}
	if len(hidden) > 0 {
		q.doc.Items = slices.DeleteFunc(q.doc.Items, func(it queueItem) bool { return hidden[it.ID] })
		q.later = slices.DeleteFunc(q.later, func(it queueItem) bool { return hidden[it.ID] })
	}
	q.sessionPending = len(f.Items)+len(f.Later)+len(f.Hidden)+len(f.Inputs) > 0
	f.expireHidden(time.Now())
	q.hidden, q.doc.inputs = f.Hidden, f.Inputs
	for _, row := range f.Items {
		if hidden[row.Item.ID] {
			continue
		}
		// Legacy receipts suppress a stale session copy. An attempt binding
		// must retain its conservative outcome after an interrupted receipt
		// write: a Sent ID alone cannot reconstruct that HTTP result.
		if row.Attempt == nil && row.Item.Native == nil && slices.Contains(q.doc.Sent, row.Item.ID) {
			continue
		}
		if row.Attempt == nil && row.Item.Target == nil && row.Item.DeliveryUnknown == "" && len(row.Item.Images) == 0 {
			row.Item.Target = &terminalAgentIdentity{}
		} // absent identity is never current-session permission
		row.Item = row.restoreItem()
		q.doc.Items = slices.DeleteFunc(q.doc.Items, func(it queueItem) bool { return it.ID == row.Item.ID })
		pos := min(max(0, row.Position), len(q.doc.Items))
		q.doc.Items = slices.Insert(q.doc.Items, pos, row.Item)
	}
	for _, row := range f.Later {
		it := row.restoreItem()
		if hidden[it.ID] || slices.Contains(q.doc.Sent, it.ID) {
			continue
		}
		if it.Target == nil && it.attempt == nil && len(it.Images) == 0 {
			it.Target = &terminalAgentIdentity{}
		}
		if indexOf(q.doc.Items, it.ID) < 0 {
			q.later = append(q.later, it)
		}
	}
	return nil
}

func (q *runQueue) saveSession(run string, saveOrdinary func() error) error {
	f := sessionQueueDoc{Version: sessionQueueState.Current, Hidden: slices.Clone(q.hidden), Inputs: q.doc.inputs}
	f.expireHidden(time.Now())
	for i, it := range q.doc.Items {
		if isSessionItem(it) {
			row := queueSessionItem(it)
			row.Position = i
			f.Items = append(f.Items, row)
		}
	}
	for _, it := range q.later {
		if isSessionItem(it) {
			f.Later = append(f.Later, queueSessionItem(it))
		}
	}
	hasSession := len(f.Items)+len(f.Later)+len(f.Hidden)+len(f.Inputs) > 0
	if !hasSession && !q.sessionPending {
		return saveOrdinary()
	}
	path, err := sessionQueuePath(run)
	if err != nil {
		return err
	}
	// Refuse future formats before either file is touched. Normally ordinary
	// metadata (including sent IDs) is committed first: a failed ordinary write
	// cannot leave new constrained input on disk after its caller rolled back.
	if err := sessionQueueState.Writable(path); err != nil {
		return err
	}
	protection, err := queueMigrationProtection(run, f)
	if err != nil {
		return err
	}
	if protection != nil {
		// Preserve the committed session snapshot and replace only migrating
		// IDs. Unrelated candidate input stays behind the ordinary save barrier.
		if err := sessionQueueState.Write(path, protection); err != nil {
			return err
		}
		q.sessionPending = true
	}
	if err := saveOrdinary(); err != nil {
		return err
	}
	if err := sessionQueueState.Write(path, f); err != nil {
		return err
	}
	q.sessionPending = hasSession
	q.hidden, q.doc.inputs = f.Hidden, f.Inputs
	return nil
}

// queueMigrationProtection preserves committed session content and overlays
// only non-replayable outcomes whose ordinary bodies are about to be removed.
// Loading applies the registered migrations in memory without writing a file.
func queueMigrationProtection(run string, f sessionQueueDoc) (*sessionQueueDoc, error) {
	ids := map[string]bool{}
	for _, row := range f.Items {
		if row.Item.Native != nil || row.Item.DeliveryUnknown != "" || row.Attempt != nil {
			ids[row.Item.ID] = true
		}
	}
	for _, row := range f.Hidden {
		if row.Item.Native != nil || row.Item.DeliveryUnknown != "" || row.Attempt != nil {
			ids[row.Item.ID] = true
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	var ordinary queueDoc
	if err := store.Read(run, queueFileName, &ordinary); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	migrating := map[string]bool{}
	for _, it := range ordinary.Items {
		if ids[it.ID] {
			migrating[it.ID] = true
		}
	}
	if len(migrating) == 0 {
		return nil, nil
	}
	path, err := sessionQueuePath(run)
	if err != nil {
		return nil, err
	}
	d, err := sessionQueueState.Load(path)
	if err != nil {
		return nil, err
	}
	if d.ReadOnly {
		return nil, &statefile.ReadOnlyError{Kind: sessionQueueState, Path: path, Version: d.From}
	}
	var protection sessionQueueDoc
	if d.Data != nil {
		if err := json.Unmarshal(d.Data, &protection); err != nil {
			return nil, err
		}
	}
	protection.Version = sessionQueueState.Current
	protection.Items = slices.DeleteFunc(protection.Items, func(row sessionQueueItem) bool { return migrating[row.Item.ID] })
	protection.Later = slices.DeleteFunc(protection.Later, func(row sessionQueueItem) bool { return migrating[row.Item.ID] })
	protection.Hidden = slices.DeleteFunc(protection.Hidden, func(row sessionQueueItem) bool { return migrating[row.Item.ID] })
	for _, row := range f.Items {
		if migrating[row.Item.ID] {
			protection.Items = append(protection.Items, row)
		}
	}
	for _, row := range f.Hidden {
		if migrating[row.Item.ID] {
			protection.Hidden = append(protection.Hidden, row)
		}
	}
	return &protection, nil
}

func isSessionItem(it queueItem) bool {
	return it.Target != nil || it.DeliveryUnknown != "" || it.Native != nil || it.attempt != nil || len(it.Images) > 0
}

func withoutSession(items []queueItem) []queueItem {
	return slices.DeleteFunc(slices.Clone(items), isSessionItem)
}

func onlySession(items []queueItem) []queueItem {
	return slices.DeleteFunc(slices.Clone(items), func(it queueItem) bool { return !isSessionItem(it) })
}

// Old session queues stored just the managed identity. New drafts also
// pin the native home, since two profiles can contain the same session ID.
func (it queueItem) matchesTarget(origin terminalAgentIdentity, home string) bool {
	return it.Target.Matches(origin) && (it.targetHome == "" || providers.SameSessionDir(it.targetHome, home))
}

// checkIdentity is called while the terminal submit lock is held, at each
// side effect. Debate bootstrap has its own explicit first-task permission;
// once bound it returns the same identity used by the native reader.
func (h *queueHub) checkIdentity(q *runQueue, t target, it queueItem) error {
	if it.Source == debateSource {
		_, err := h.s.debate().queueIdentity(t.run, it.ID, true)
		return err
	}
	if it.Target == nil {
		return nil
	}
	// Read the persisted manifest without acquiring the agent run mutex
	// inside the queue/submit critical section. managedBinding resolves the
	// current native binding at each write.
	man, err := store.Manifest(t.run)
	if err != nil {
		return err
	}
	origin, binding := managedBinding(man)
	if man.Profile.Engine == "codex" {
		clearing, err := q.codexClearing(man, binding)
		if err != nil {
			return err
		}
		if clearing {
			return errWakeOrigin
		}
	}
	if !it.matchesTarget(origin, providers.RunSessionHomeFor(man, binding)) {
		return errWakeOrigin
	}
	return nil
}

func (it queueItem) sessionFeedback() bool {
	switch it.Source {
	case "approval", "automation", "wake", debateSource, conditionSource, terminalContinueSource:
		return true
	}
	return false
}

// Hold messages bound to an old conversation with their full body. Obsolete
// automatic feedback still uses its withdrawal and approval audit.
func (h *queueHub) discardSession(run string, q *runQueue, it queueItem, reason error) error {
	i := indexOf(q.doc.Items, it.ID)
	feedback := it.sessionFeedback()
	if i < 0 || (q.doc.Items[i].Parked && !feedback) {
		return nil
	}
	before, hidden := q.doc, q.hidden
	q.doc.Items = slices.Clone(before.Items)
	if feedback {
		q.retainQueueAttempt(it, false, "原 Agent 会话已变化或无法确认，没有发送")
		q.doc.Items = slices.Delete(q.doc.Items, i, i+1)
		q.doc.Notice = "原 Agent 会话已变化或无法确认，结果不自动回传：" + reason.Error()
	} else {
		q.doc.Items[i].Parked = true
	}
	if err := q.save(run); err != nil {
		q.doc, q.hidden = before, hidden
		return err
	}
	if it.Origin != nil && it.Origin.Kind == "approval" {
		h.s.approvals.stopFeedback(it.Origin.Ref, reason)
	}
	return nil
}

// Text purging takes the very same lock as every queue writer and invalidates
// the cache before unlocking. Neither a later save nor a delivery can restore
// or send the text that was removed from disk.
func (h *queueHub) lockSessionText(path string, fn func() error) error {
	run := filepath.Base(filepath.Dir(path))
	expected, err := sessionQueuePath(run)
	if err != nil || expected != path {
		return fn()
	}
	q, err := h.get(run)
	if err != nil {
		return fn()
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := fn(); err != nil {
		return err
	}
	q.loaded = false
	h.invalidateSummary(run)
	h.invalidateTeamsCache()
	return q.load(run)
}

func (h *queueHub) reloadSessionQueues() {
	h.invalidateAllSummaries()
	h.invalidateTeamsCache()
	h.mu.Lock()
	runs := make(map[string]*runQueue, len(h.runs))
	for run, q := range h.runs {
		runs[run] = q
	}
	h.mu.Unlock()
	for run, q := range runs {
		q.mu.Lock()
		if q.sessionPending {
			q.loaded = false
			if err := q.load(run); err != nil {
				log.Printf("queue %s: reload rewritten session messages: %v", run, err)
			}
		}
		q.mu.Unlock()
	}
}

// Future file versions stop all queue operations for this run. In particular
// a failed load must be retried from a fresh ordinary snapshot, not merged twice.
func (q *runQueue) load(run string) error {
	q.doc = queueDoc{}
	q.later = nil
	q.hidden = nil
	q.laterErr = ""
	q.laterDirty = false
	if err := store.Read(run, queueFileName, &q.doc); err != nil {
		// Missing queue.json is normal for a run with only constrained messages.
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	q.loadLater(run)
	plainLoaded := slices.Clone(q.later)
	if err := q.loadSession(run); err != nil {
		return err
	}
	// Older queues saved only the last submission. A native handoff also
	// has its own entry in the restored history. Count that Enter just once.
	if last := q.doc.SubmittedInput; last != nil && last.File == (transcriptID{}) {
		if slices.Equal(q.submissionInput("", last).Previous, last.Previous) {
			in := *last
			in.Previous = nil
			// Old cursors kept only the caption, even for image pastes.
			in.Image = true
			// Expired native receipts may already have added boundaries.
			q.doc.inputs = append(q.doc.inputs, in)
		}
	}
	if q.laterErr == "" {
		scrubbed := false
		retiredChanged := false
		// Plain items dropped by loadSession (matched by f.Hidden, including
		// expired hidden rows) still sit in queue-later.json on disk.
		for _, it := range plainLoaded {
			if !isSessionItem(it) && indexOf(q.later, it.ID) < 0 {
				scrubbed = true
				if q.retireLaterID(it.ID) {
					retiredChanged = true
				}
			}
		}
		if len(q.later) > 0 {
			kept := make([]queueItem, 0, len(q.later))
			seen := make(map[string]bool, len(q.later))
			for _, it := range q.later {
				if seen[it.ID] || q.isLaterSuppressed(it.ID) {
					scrubbed = true
					if !isSessionItem(it) && q.retireLaterID(it.ID) {
						retiredChanged = true
					}
					continue
				}
				seen[it.ID] = true
				kept = append(kept, it)
			}
			q.later = kept
		}
		if retiredChanged {
			if err := q.save(run); err != nil {
				q.laterDirty = true
				log.Printf("queue %s: retire scrubbed scheduled messages: %v", run, err)
			}
		}
		if scrubbed {
			if err := q.saveLater(run); err != nil {
				q.laterDirty = true
				log.Printf("queue %s: scrub scheduled file: %v", run, err)
			}
		}
	}
	// Legacy automatic messages did not capture a native identity. Commit
	// their withdrawal now, including the explanation, so a later downgrade
	// cannot revive them from the old ordinary queue file.
	unbound := func(it queueItem) bool {
		return it.Target == nil && (it.Source == "approval" || it.Source == debateSource || it.Source == "wake")
	}
	before := len(q.doc.Items)
	q.doc.Items = slices.DeleteFunc(q.doc.Items, unbound)
	removed := before != len(q.doc.Items)
	if q.laterErr == "" {
		before = len(q.later)
		q.later = slices.DeleteFunc(q.later, unbound)
		if before != len(q.later) {
			removed = true
			q.doc.Notice = "旧版自动消息缺少原会话身份，结果不自动回传"
			if err := q.saveLater(run); err != nil {
				return err
			}
		}
	}
	if removed {
		q.doc.Notice = "旧版自动消息缺少原会话身份，结果不自动回传"
		if err := q.save(run); err != nil {
			return err
		}
	}
	// After a server restart, an unsent opening prompt still needs live CLI
	// readiness. A pasted or claimed prompt already passed startup.
	if i := indexOf(q.doc.Items, openingPromptID(run)); !q.starting && i >= 0 {
		it := q.doc.Items[i]
		if it.Pasted == nil && it.Native == nil && it.DeliveryUnknown == "" {
			q.starting, q.startWaitDone = true, true
		}
	}
	q.loaded = true
	return nil
}
