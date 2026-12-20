package notify

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"loom/internal/statefile"
)

// The outbox is the durability layer under off-machine notifications
// (feat/notify-outbox). Every event decided for a target is written here
// before the first HTTP attempt; one worker per target delivers its records
// in order, retries with exponential backoff until the record's expiry, and
// records the outcome. A loomd restart resumes the unexpired records that
// were already decided and never re-derives events from the sources: the
// event sources are baselined at boot so downtime is never backfilled.
//
// Semantics are at-least-once: a crash between the receiver accepting a
// message and the sent status reaching disk repeats that delivery. Generic
// webhooks carry the deterministic eventID so a receiver can deduplicate;
// a Feishu bot has no such field, which is documented as a duplicate risk.
// The target URL, its query string, the Feishu bot token in its path and
// the signing secret are never copied here: a record names its target by ID
// and resolves the address from notify.json at send time. A removed target
// loses its records rather than replaying them elsewhere.

const (
	outboxVersion = 1

	outboxPending = "pending" // waiting for its turn or its next retry
	outboxSent    = "sent"
	outboxFailed  = "failed"  // retries reached the record's expiry
	outboxExpired = "expired" // expiry passed before a send was possible

	// defaultOutboxTTL bounds how long a queued message may wait for the
	// target to recover. A waiting question older than this is no longer
	// useful; it stays in the history as expired.
	defaultOutboxTTL = 24 * time.Hour
	// defaultOutboxPerTarget and defaultOutboxTotal bound the file and the
	// history. The oldest records are dropped first, finished or not.
	defaultOutboxPerTarget = 100
	defaultOutboxTotal     = 500
	// defaultOutboxPoll is the idle wait for a target worker. A record's
	// nextAttempt wakes it earlier.
	defaultOutboxPoll = time.Second
	// defaultMaxRetryDelay caps the exponential backoff between attempts.
	defaultMaxRetryDelay = time.Minute

	maxHistoryLimit = 500
)

// outboxKind is notify-outbox.json (D68), the durable per-target delivery
// records. It holds message titles and summaries taken from Agent/task
// text, so it is UserText: the internal-data purge rewrites it and the
// service reloads the file (LockText).
var outboxKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "notify-outbox", Class: "notify", Label: "通知外发投递记录",
	Root: statefile.StateRoot, Glob: "notify-outbox.json", Current: outboxVersion, Legacy: 1,
})

// OutboxPayload is everything the receiver will see except the signature
// and the per-target rendering choices (includeBody), which stay in the
// target configuration. Exactly the fields of Message that payload() reads.
type OutboxPayload struct {
	Event    string `json:"event"`
	Title    string `json:"title"`
	Short    string `json:"short,omitempty"`
	Body     string `json:"body,omitempty"`
	WS       string `json:"ws,omitempty"`
	Run      string `json:"run,omitempty"`
	TaskID   string `json:"taskId,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	URL      string `json:"url,omitempty"`
}

// OutboxRecord is one decided notification for one target.
type OutboxRecord struct {
	// ID identifies the record in the history and the retry route; it is
	// stable across restarts (target id + a persisted sequence).
	ID string `json:"id"`
	// EventID is the deterministic identity of this delivery, prefixed with
	// this host's persisted id and containing the persisted record
	// sequence. Every retry of the record carries exactly the same value,
	// including across restarts, so a generic webhook can deduplicate the
	// at-least-once repeat. Two distinct events never share it, even when
	// their evidence time is the same.
	EventID    string        `json:"eventID"`
	Target     string        `json:"target"`
	TargetName string        `json:"targetName,omitempty"`
	Payload    OutboxPayload `json:"payload"`
	// Created is when the event was decided; Expires bounds sending and
	// retrying. attempts is incremented and persisted before each HTTP
	// attempt. nextAttempt is when the worker may try again.
	Created     time.Time `json:"created"`
	Expires     time.Time `json:"expires"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"nextAttempt,omitempty"`
	// Status is pending, sent, failed or expired. StatusAt/StatusCode/Error
	// describe the last attempt.
	Status     string    `json:"status"`
	StatusAt   time.Time `json:"statusAt,omitempty"`
	StatusCode int       `json:"statusCode,omitempty"`
	Error      string    `json:"error,omitempty"`
}

// message reconstructs the in-memory notification for payload rendering.
func (r OutboxRecord) message() Message {
	return Message{
		Event: r.Payload.Event, Title: r.Payload.Title, Short: r.Payload.Short, Body: r.Payload.Body,
		WS: r.Payload.WS, Run: r.Payload.Run, TaskID: r.Payload.TaskID, Terminal: r.Payload.Terminal,
		URL: r.Payload.URL, At: r.Created, EventID: r.EventID,
	}
}

// outboxTarget is the last delivery result of one target, persisted so the
// settings page's 「最近一次」 and the health board survive a restart. No
// URL or secret: FailKey is an irreversible hash of the sending settings.
type outboxTarget struct {
	LastAt     *time.Time `json:"lastAt,omitempty"`
	LastOK     bool       `json:"lastOk"`
	LastStatus int        `json:"lastStatus,omitempty"`
	LastError  string     `json:"lastError,omitempty"`
	Attempts   int        `json:"attempts,omitempty"`
	Fails      int        `json:"fails,omitempty"`
	FailKey    string     `json:"failKey,omitempty"`
}

// outboxFile is notify-outbox.json.
type outboxFile struct {
	Version int    `json:"version"`
	HostID  string `json:"hostID"`
	// Seq is the newest record id handed out; it only grows, also when its
	// record was dropped, so ids are never reused.
	Seq     int64                   `json:"seq"`
	Records []*OutboxRecord         `json:"records"`
	Targets map[string]outboxTarget `json:"targets,omitempty"`
}

func newOutboxFile() outboxFile {
	return outboxFile{Version: outboxVersion, Records: []*OutboxRecord{}, Targets: map[string]outboxTarget{}}
}

// HistoryView is GET /api/notify/history: the newest records first.
type HistoryView struct {
	HostID  string         `json:"hostID"`
	Records []OutboxRecord `json:"records"`
	Total   int            `json:"total"`
}

var (
	errHistoryNotFound = errors.New("没有这条通知投递记录")
	errHistorySent     = errors.New("这条通知已经发送成功")
)

// loadOutbox reads notify-outbox.json. A missing file is empty. An
// unreadable document is set aside and the service starts empty (the
// targets keep sending; only the history is lost). One invalid record is
// quarantined without taking the others. Records of targets this host no
// longer configures are dropped: they must never be replayed to a target
// that merely occupies the same id. Pending records whose expiry passed
// become expired and are never sent.
func (s *Service) loadOutbox() error {
	st, warn, readOnly, loaded, quarantined := readOutbox(s.opts.OutboxFile)
	if warn != nil {
		statefile.Report(*warn)
	}
	changed := quarantined
	hostID := eventIdentity("notify-outbox-installation", s.opts.InstallationKey)
	if st.HostID != hostID {
		// The access token is installation state, outside statefile backups.
		// A copied outbox cannot attest to the machine now running it. Keep
		// the imported bytes in the backup; start this installation empty.
		st = newOutboxFile()
		st.HostID = hostID
		if loaded {
			changed = true
		}
	}
	now := s.now()
	known := s.cfg.foreignIDs()
	if known == nil {
		known = map[string]bool{}
	}
	for _, t := range s.cfg.Targets {
		known[t.ID] = true
	}
	kept := st.Records[:0]
	for _, r := range st.Records {
		if !known[r.Target] {
			changed = true
			continue
		}
		if r.Status == outboxPending && !r.Expires.After(now) {
			expireRecord(r)
			changed = true
		}
		kept = append(kept, r)
	}
	st.Records = kept
	for id, saved := range st.Targets {
		if !known[id] {
			delete(st.Targets, id)
			changed = true
			continue
		}
		for _, t := range s.cfg.Targets {
			if t.ID == id && (!t.Enabled || saved.FailKey != deliveryKey(t)) {
				if saved.Fails != 0 || saved.FailKey != "" {
					saved.Fails, saved.FailKey = 0, ""
					st.Targets[id] = saved
					changed = true
				}
			}
		}
	}
	beforeTrim := len(st.Records)
	trimOutbox(&st, s.opts.OutboxPerTarget, s.opts.OutboxTotal)
	if len(st.Records) != beforeTrim {
		changed = true
	}
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	s.outbox = st
	s.outboxReadOnly = readOnly
	if readOnly || !changed {
		return nil
	}
	// Startup persistence failure already reported a warning; do not abort boot.
	_ = s.persistOutboxLocked()
	return nil
}

// readOutbox loads the document and quarantines what cannot be used. It
// never returns an error: an unreadable history is a warning, not a reason
// to stop notifications.
func readOutbox(path string) (st outboxFile, warn *statefile.Warning, readOnly bool, loaded bool, quarantined bool) {
	st = newOutboxFile()
	doc, err := outboxKind.Load(path)
	if err != nil {
		return st, &statefile.Warning{Component: outboxKind.Name, Reason: "unreadable", Message: err.Error()}, false, false, false
	}
	if doc.Data == nil {
		return st, doc.Warning, doc.ReadOnly, false, false
	}
	var head struct {
		Version int                     `json:"version"`
		HostID  string                  `json:"hostID"`
		Seq     int64                   `json:"seq"`
		Records []json.RawMessage       `json:"records"`
		Targets map[string]outboxTarget `json:"targets"`
	}
	if err := json.Unmarshal(doc.Data, &head); err != nil || (!doc.ReadOnly && head.Version != outboxVersion) {
		if err == nil {
			err = fmt.Errorf("投递记录版本是 %d，应为 %d", head.Version, outboxVersion)
		}
		w, qerr := outboxKind.Reject(path, doc, err)
		if qerr != nil {
			return st, &statefile.Warning{Component: outboxKind.Name, Reason: "unreadable", Message: qerr.Error()}, doc.ReadOnly, false, false
		}
		return st, w, doc.ReadOnly, false, false
	}
	st.HostID, st.Seq = head.HostID, head.Seq
	if head.Targets != nil {
		st.Targets = head.Targets
	}
	seen := map[string]bool{}
	var bad []json.RawMessage
	for _, raw := range head.Records {
		var r OutboxRecord
		if err := json.Unmarshal(raw, &r); err != nil || !validOutboxRecord(r) {
			if err == nil {
				err = fmt.Errorf("投递记录缺少字段或状态无效")
			}
			bad = append(bad, raw)
			continue
		}
		if seen[r.ID] {
			bad = append(bad, raw)
			continue
		}
		seen[r.ID] = true
		st.Records = append(st.Records, &r)
	}
	warn = doc.Warning
	quarantined = len(bad) > 0 && !doc.ReadOnly
	if quarantined {
		if w, err := outboxKind.QuarantineItems(path, bad, "投递记录无法读取"); err == nil {
			warn = w
		}
	}
	return st, warn, doc.ReadOnly, true, quarantined
}

func validOutboxRecord(r OutboxRecord) bool {
	if r.ID == "" || r.EventID == "" || r.Target == "" || r.Payload.Event == "" {
		return false
	}
	switch r.Status {
	case outboxPending, outboxSent, outboxFailed, outboxExpired:
	default:
		return false
	}
	return !r.Created.IsZero() && !r.Expires.IsZero()
}

func outboxRecordBefore(a, b *OutboxRecord) bool {
	if !a.Created.Equal(b.Created) {
		return a.Created.Before(b.Created)
	}
	if x, y := recordSeq(a.ID), recordSeq(b.ID); x != y {
		return x < y
	}
	return a.ID < b.ID
}

// trimOutbox enforces the per-target and total caps, dropping the oldest
// records first. A pending record dropped by the cap is reported by its
// absence from the history and by the target's queue count; it is not sent.
func trimOutbox(st *outboxFile, perTarget, total int) {
	n := len(st.Records)
	if n == 0 {
		if st.Records == nil {
			st.Records = []*OutboxRecord{}
		}
		return
	}
	sorted := true
	for i := 1; i < n; i++ {
		if outboxRecordBefore(st.Records[i], st.Records[i-1]) {
			sorted = false
			break
		}
	}
	if !sorted {
		sort.SliceStable(st.Records, func(i, j int) bool {
			return outboxRecordBefore(st.Records[i], st.Records[j])
		})
	}
	needPerTarget := perTarget > 0 && n > perTarget
	needTotal := total > 0 && n > total
	if !needPerTarget && !needTotal {
		return
	}
	var drop []bool
	dropped := 0
	if needPerTarget {
		count := make(map[string]int)
		for i := n - 1; i >= 0; i-- {
			r := st.Records[i]
			count[r.Target]++
			if count[r.Target] > perTarget {
				if drop == nil {
					drop = make([]bool, n)
				}
				drop[i] = true
				dropped++
			}
		}
	}
	if dropped == 0 {
		if needTotal {
			trimmed := make([]*OutboxRecord, total)
			copy(trimmed, st.Records[n-total:])
			st.Records = trimmed
		}
		return
	}
	keptLen := n - dropped
	skip := 0
	outLen := keptLen
	if total > 0 && keptLen > total {
		skip = keptLen - total
		outLen = total
	}
	kept := make([]*OutboxRecord, 0, outLen)
	for i, r := range st.Records {
		if drop[i] {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		kept = append(kept, r)
	}
	st.Records = kept
}

// recordSeq is the persisted sequence number at the end of a record id
// (target id + "-" + seq). A record whose id does not end in a number sorts
// first; the cap only ever needs a deterministic order within one timestamp.
func recordSeq(id string) int64 {
	if i := strings.LastIndexByte(id, '-'); i >= 0 {
		if n, err := strconv.ParseInt(id[i+1:], 10, 64); err == nil {
			return n
		}
	}
	return 0
}

// persistOutboxLocked writes the whole document. The caller holds
// outboxMu. Failed writes keep bounded decisions/results in memory and block
// new delivery attempts until a worker poll flushes them successfully.
func (s *Service) persistOutboxLocked() error {
	s.outbox.Version = outboxVersion
	b, err := json.Marshal(s.outbox)
	if err == nil {
		err = outboxKind.WriteRaw(s.opts.OutboxFile, b)
	}
	if err != nil && statefile.Report(statefile.Warning{Component: outboxKind.Name, Reason: "persist-failed", Message: err.Error()}) {
		log.Printf("notify: 保存通知投递记录失败：%v", err)
	}
	var ro *statefile.ReadOnlyError
	if errors.As(err, &ro) {
		s.outboxReadOnly = true
		s.outboxDirty = false
	} else {
		s.outboxDirty = err != nil
		if err == nil {
			s.outboxReadOnly = false
		}
	}
	if err != nil {
		return fmt.Errorf("保存通知投递记录失败：%w", err)
	}
	return nil
}

// flushOutbox completes an earlier failed write before another configuration
// can reuse a removed target ID. The durable queue must forget the old target
// before notify.json may point that ID at a new destination.
func (s *Service) flushOutbox() error {
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	if !s.outboxDirty {
		return nil
	}
	return s.persistOutboxLocked()
}

// reloadOutbox replaces the in-memory copy after the internal-data purge
// rewrote the file behind the service's back.
func (s *Service) reloadOutbox() {
	s.outboxMu.Lock()
	s.reloadOutboxLocked()
	s.outboxMu.Unlock()
	s.wakeAllTargets()
}

func (s *Service) reloadOutboxLocked() {
	st, _, readOnly, _, _ := readOutbox(s.opts.OutboxFile)
	if st.HostID != s.outbox.HostID {
		st = newOutboxFile()
		st.HostID = s.outbox.HostID
	}
	if st.Seq < s.outbox.Seq {
		st.Seq = s.outbox.Seq
	}
	s.outbox = st
	s.outboxReadOnly = readOnly
	s.outboxDirty = !readOnly
}

// lockOutboxText runs the purge's rewrite inside outboxMu and reloads the
// result, so the next save cannot write the old text back.
func (s *Service) lockOutboxText(path string, fn func() error) error {
	if filepath.Clean(path) != filepath.Clean(s.opts.OutboxFile) {
		return fn()
	}
	s.outboxMu.Lock()
	err := fn()
	if err == nil {
		s.reloadOutboxLocked()
	}
	s.outboxMu.Unlock()
	if err != nil {
		return err
	}
	s.wakeAllTargets()
	return nil
}

// expireRecord ends a pending record whose expiry passed. One that already
// failed an attempt is a delivery failure (its last reason is kept);
// one that never got a turn is merely expired.
func expireRecord(r *OutboxRecord) {
	if r.Attempts > 0 {
		r.Status = outboxFailed
		if r.Error != "" {
			r.Error = clipClean(r.Error+"（已到保留时间上限）", MaxBodyRunes)
		} else {
			r.Error = "已到保留时间上限，最后一次发送失败"
		}
	} else {
		r.Status = outboxExpired
		r.Error = "超过保留时间，未发送"
	}
	r.NextAttempt = time.Time{}
}

// enqueueTargets appends decided records for all matched targets in one batch,
// trimming and persisting the outbox once. Push payload fields are constructed
// locally so webhook targets in the same batch keep m's original text.
func (s *Service) enqueueTargets(targets []Target, m Message, now time.Time) error {
	if len(targets) == 0 {
		return nil
	}
	if m.At.IsZero() {
		m.At = now
	}
	if m.ID == "" {
		m.ID = eventIdentity(m.Event, strconv.FormatInt(m.At.UnixNano(), 10))
	}
	created := now.UTC()
	expires := created.Add(s.opts.OutboxTTL)
	s.outboxMu.Lock()
	for _, t := range targets {
		title, short, body, rawURL := m.Title, m.Short, m.Body, m.URL
		if isPush(t) {
			title, short, body, rawURL = "Argo", pushBody(m.Event), "", ""
		}
		s.outbox.Seq++
		seq := strconv.FormatInt(s.outbox.Seq, 10)
		rec := &OutboxRecord{
			ID:         t.ID + "-" + seq,
			EventID:    s.outbox.HostID + "/" + seq + "-" + m.ID,
			Target:     t.ID,
			TargetName: t.Name,
			Payload: OutboxPayload{
				Event: m.Event, Title: title, Short: short, Body: body,
				WS: m.WS, Run: m.Run, TaskID: m.TaskID, Terminal: m.Terminal, URL: rawURL,
			},
			Created:     created,
			Expires:     expires,
			NextAttempt: created,
			Status:      outboxPending,
		}
		s.outbox.Records = append(s.outbox.Records, rec)
	}
	trimOutbox(&s.outbox, s.opts.OutboxPerTarget, s.opts.OutboxTotal)
	err := s.persistOutboxLocked()
	s.outboxMu.Unlock()
	return err
}

// enqueue persists one event for one target before any delivery attempt.
// The eventID contains the persisted record sequence: it is stable for every
// retry of this record (also across a restart) and unique for every decided
// event, so a receiver can deduplicate repeats without two real events ever
// colliding.
func (s *Service) enqueue(t Target, m Message) error {
	if !t.Enabled || !t.HasEvent(m.Event) {
		return nil
	}
	if isPush(t) {
		// The phone's current Agent directory cannot open the external-session
		// library's external:* identities. Webhooks keep their existing events.
		if m.WS == "" || m.Run == "" || strings.HasPrefix(m.Run, "external:") {
			return nil
		}
		// A dispatch snapshot must not recreate records after unregister/rotate.
		s.mu.RLock()
		current := false
		for _, v := range s.cfg.Targets {
			if v.ID == t.ID && samePush(v, t) {
				current = true
				break
			}
		}
		if !current {
			s.mu.RUnlock()
			return nil
		}
		err := s.enqueueTargets([]Target{t}, m, s.now())
		s.mu.RUnlock()
		if err != nil {
			s.wakeAllTargets()
			return err
		}
		s.wakeTarget(t.ID)
		return nil
	}
	err := s.enqueueTargets([]Target{t}, m, s.now())
	if err != nil {
		s.wakeAllTargets()
		return err
	}
	s.wakeTarget(t.ID)
	return nil
}

func (s *Service) wakeTarget(id string) {
	s.mu.RLock()
	rt := s.runtime[id]
	if rt == nil {
		s.mu.RUnlock()
		return
	}
	wake := rt.wake
	s.mu.RUnlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (s *Service) wakeAllTargets() {
	s.mu.RLock()
	s.wakeAllTargetsLocked()
	s.mu.RUnlock()
}

// wakeAllTargetsLocked signals every active target worker without taking any
// further lock. The caller holds s.mu (read or write).
func (s *Service) wakeAllTargetsLocked() {
	for _, rt := range s.runtime {
		if rt != nil && rt.wake != nil {
			select {
			case rt.wake <- struct{}{}:
			default:
			}
		}
	}
}

// startWorkerLocked starts the target's single delivery worker. The caller
// holds s.mu. One worker per target keeps its messages ordered; there is
// never one goroutine per message. Each worker instance gets fresh
// stop/wake/done channels so a stopping worker cannot race with a replacement
// worker started for the same target ID.
func (s *Service) startWorkerLocked(id string) {
	rt := s.runtime[id]
	if rt == nil || rt.stop != nil || s.ctx.Err() != nil {
		return
	}
	stop := make(chan struct{})
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	rt.stop, rt.wake, rt.done = stop, wake, done
	s.workers.Add(1)
	go func() {
		defer close(done)
		defer s.workers.Done()
		s.runTarget(id, rt, stop, wake)
	}()
}

// stopWorkerLocked signals the target's active delivery worker to stop and
// clears its channels so a replacement worker starts with fresh stop/wake/done
// handles. It returns a channel that closes when that worker exits (or nil if
// no worker was running). Callers must release s.mu before waiting on the
// returned channel because the worker acquires s.mu in nextDelivery,
// deliverRecord, and forgetInvalidPush.
func (s *Service) stopWorkerLocked(id string) <-chan struct{} {
	rt := s.runtime[id]
	if rt == nil || rt.stop == nil {
		return nil
	}
	stop, done := rt.stop, rt.done
	rt.stop, rt.wake, rt.done = nil, nil, nil
	close(stop)
	return done
}

func waitWorkers(dones []<-chan struct{}) {
	for _, done := range dones {
		if done != nil {
			<-done
		}
	}
}

func (s *Service) runTarget(id string, rt *targetRuntime, stop <-chan struct{}, wake <-chan struct{}) {
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-stop:
			return
		default:
		}
		rec, wait, _ := s.nextDeliveryForWorker(id, rt, stop)
		if rec == "" {
			if wait <= 0 {
				select {
				case <-s.ctx.Done():
					return
				case <-stop:
					return
				case <-wake:
				}
				continue
			}
			// Re-evaluate at least once per OutboxPoll: a fake clock in a
			// test can move past nextAttempt or expiry without a new record arriving.
			if wait > s.opts.OutboxPoll {
				wait = s.opts.OutboxPoll
			}
			timer.Reset(wait)
			select {
			case <-s.ctx.Done():
				return
			case <-stop:
				return
			case <-wake:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
			case <-timer.C:
			}
			continue
		}
		if err := s.deliverRecordForWorker(id, rec, rt, stop); err != nil {
			select {
			case <-s.ctx.Done():
				return
			case <-stop:
				return
			default:
			}
			// A failed pre-attempt write leaves the record due. Avoid a busy
			// loop while storage is unavailable; the next poll flushes it.
			timer.Reset(s.opts.OutboxPoll)
			select {
			case <-s.ctx.Done():
				return
			case <-stop:
				return
			case <-timer.C:
			}
		}
	}
}

// nextDelivery reports the record that should be attempted now for target
// id. An empty id with wait == 0 parks the worker with no timer until woken.
// An empty id with positive wait sleeps up to OutboxPoll (for a delayed retry,
// an unexpired pending record on a disabled target, or a failed dirty flush).
func (s *Service) nextDelivery(id string) (rec string, wait time.Duration, active bool) {
	return s.nextDeliveryForWorker(id, nil, nil)
}

func (s *Service) nextDeliveryForWorker(id string, expectedRT *targetRuntime, stop <-chan struct{}) (rec string, wait time.Duration, active bool) {
	s.mu.RLock()
	if stop != nil {
		select {
		case <-stop:
			s.mu.RUnlock()
			return "", 0, false
		default:
		}
		if rt := s.runtime[id]; rt == nil || rt != expectedRT || rt.stop != stop {
			s.mu.RUnlock()
			return "", 0, false
		}
	}
	var t Target
	found := false
	for _, candidate := range s.cfg.Targets {
		if candidate.ID == id {
			t, found = candidate, true
			break
		}
	}
	s.mu.RUnlock()
	if !found {
		return "", 0, false
	}
	now := s.now()
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	if stop != nil {
		select {
		case <-stop:
			return "", 0, false
		default:
		}
	}
	if s.outboxReadOnly {
		return "", 0, t.Enabled
	}
	if s.outboxDirty {
		if err := s.persistOutboxLocked(); err != nil {
			if s.outboxReadOnly {
				return "", 0, t.Enabled
			}
			return "", s.opts.OutboxPoll, t.Enabled
		}
	}
	var head *OutboxRecord
	expired := false
	for _, r := range s.outbox.Records {
		if r.Target != id || r.Status != outboxPending {
			continue
		}
		if !r.Expires.After(now) {
			expireRecord(r)
			expired = true
			continue
		}
		if head == nil || r.Created.Before(head.Created) {
			head = r
		}
	}
	if expired {
		if err := s.persistOutboxLocked(); err != nil {
			if s.outboxReadOnly {
				return "", 0, t.Enabled
			}
			return "", s.opts.OutboxPoll, t.Enabled
		}
	}
	if head == nil {
		return "", 0, t.Enabled
	}
	if !t.Enabled {
		return "", s.opts.OutboxPoll, false
	}
	if wait := head.NextAttempt.Sub(now); wait > 0 {
		// The head of this target's queue is not due yet: sleep instead of
		// spinning in deliverRecord's not-due check.
		return "", wait, true
	}
	return head.ID, 0, true
}

// findRecordLocked returns the record with id for target. The caller holds
// outboxMu.
func (s *Service) findRecordLocked(target, id string) *OutboxRecord {
	for _, r := range s.outbox.Records {
		if r.ID == id && r.Target == target {
			return r
		}
	}
	return nil
}

// deliverRecord performs one attempt (and only one: retries are scheduled
// through nextAttempt). It holds the target mutex for the whole attempt so
// messages of one target stay ordered and the rate budget is exact, then
// outboxMu for the record updates.
func (s *Service) deliverRecord(id, recID string) error {
	return s.deliverRecordForWorker(id, recID, nil, nil)
}

func (s *Service) deliverRecordForWorker(id, recID string, expectedRT *targetRuntime, stop <-chan struct{}) (resultErr error) {
	s.mu.RLock()
	if stop != nil {
		select {
		case <-stop:
			s.mu.RUnlock()
			return nil
		default:
		}
	}
	var target Target
	found := false
	for _, t := range s.cfg.Targets {
		if t.ID == id {
			target, found = t, true
			break
		}
	}
	rt := s.runtime[id]
	if !found || !target.Enabled || rt == nil || (stop != nil && (rt != expectedRT || rt.stop != stop)) {
		s.mu.RUnlock()
		return nil
	}
	// Config edits use the same mu -> rt.mu order, so an in-flight result
	// is recorded before the edit clears its failure episode.
	rt.mu.Lock()
	s.mu.RUnlock()
	invalidPush := false
	defer func() {
		rt.mu.Unlock()
		if invalidPush {
			resultErr = errors.Join(resultErr, s.forgetInvalidPush(target))
		}
	}()
	now := s.now()
	rt.prune(now, s.opts.RateWindow)
	s.outboxMu.Lock()
	if stop != nil {
		select {
		case <-stop:
			s.outboxMu.Unlock()
			return nil
		default:
		}
	}
	rec := s.findRecordLocked(id, recID)
	if rec == nil || rec.Status != outboxPending {
		s.outboxMu.Unlock()
		return nil
	}
	if now.Before(rec.NextAttempt) {
		s.outboxMu.Unlock()
		return nil
	}
	if !rec.Expires.After(now) {
		expireRecord(rec)
		err := s.persistOutboxLocked()
		s.outboxMu.Unlock()
		return err
	}
	if len(rt.sent) >= s.opts.RateLimit {
		// The target's rolling budget is spent. Defer instead of dropping:
		// the record keeps its place at the head of this target's queue.
		rec.NextAttempt = rt.sent[0].Add(s.opts.RateWindow).UTC()
		err := s.persistOutboxLocked()
		s.outboxMu.Unlock()
		return err
	}
	before := *rec
	rec.Attempts++
	attempts := rec.Attempts
	rec.NextAttempt = time.Time{}
	if err := s.persistOutboxLocked(); err != nil {
		*rec = before
		s.outboxMu.Unlock()
		return err
	}
	msg := rec.message()
	s.outboxMu.Unlock()

	status, code, err := s.post(target, msg)
	now = s.now()
	s.outboxMu.Lock()
	rec = s.findRecordLocked(id, recID)
	if rec == nil {
		s.outboxMu.Unlock()
		return nil
	}
	if err == nil {
		rec.Status = outboxSent
		rec.StatusAt = now.UTC()
		rec.StatusCode = status
		rec.Error = ""
		rec.NextAttempt = time.Time{}
		rt.sent = append(rt.sent, now)
	} else {
		rec.StatusCode = status
		rec.StatusAt = now.UTC()
		rec.Error = clipClean(err.Error(), MaxBodyRunes)
		var terminal *terminalDeliveryError
		delay := s.retryDelay(attempts)
		if errors.As(err, &terminal) {
			rec.Status = outboxFailed
			rec.NextAttempt = time.Time{}
			invalidPush = terminal.unregister
		} else if next := now.Add(delay); next.Before(rec.Expires) {
			rec.NextAttempt = next.UTC()
		} else {
			rec.Status = outboxFailed
			rec.Error = clipClean(rec.Error+"（已到保留时间上限）", MaxBodyRunes)
			rec.NextAttempt = time.Time{}
		}
	}
	changed := rt.record(target, now, status, code, attempts, err)
	s.noteTargetLocked(target, rt, attempts)
	persistErr := s.persistOutboxLocked()
	s.outboxMu.Unlock()
	s.healthChanged(changed)
	// After HTTP success the in-memory record stays sent. A worker poll only
	// flushes that result; a crash before the flush replays the durable pending
	// record with the SAME eventID, which is the at-least-once boundary.
	return persistErr
}

// noteTargetLocked copies a target's last result into the persisted
// document. The caller holds outboxMu and rt.mu.
func (s *Service) noteTargetLocked(t Target, rt *targetRuntime, attempts int) {
	if s.outbox.Targets == nil {
		s.outbox.Targets = map[string]outboxTarget{}
	}
	var last *time.Time
	if rt.lastAt != nil {
		v := rt.lastAt.UTC()
		last = &v
	}
	s.outbox.Targets[t.ID] = outboxTarget{
		LastAt: last, LastOK: rt.lastOK, LastStatus: rt.lastStatus, LastError: rt.lastError, Attempts: attempts,
		Fails: rt.fails, FailKey: rt.failKey,
	}
}

// persistTarget writes one target's last result for the paths that do not
// already hold outboxMu (the synchronous test and digest sends).
func (s *Service) persistTarget(t Target, rt *targetRuntime, attempts int) error {
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	s.noteTargetLocked(t, rt, attempts)
	return s.persistOutboxLocked()
}

// retryDelay is the wait after failed attempt n (1-based). The configured
// delays are used first, then doubled up to MaxRetryDelay.
func (s *Service) retryDelay(attempt int) time.Duration {
	delays := s.opts.RetryDelays
	if len(delays) == 0 {
		return 0
	}
	if attempt <= len(delays) {
		return delays[attempt-1]
	}
	d := delays[len(delays)-1]
	for i := len(delays); i < attempt; i++ {
		d *= 2
		if d >= s.opts.MaxRetryDelay {
			return s.opts.MaxRetryDelay
		}
	}
	return d
}

// History returns the newest records first, optionally filtered by target,
// status and creation time (strictly older than before).
func (s *Service) History(target, status string, limit int, before time.Time) HistoryView {
	if limit <= 0 {
		limit = 100
	}
	if limit > maxHistoryLimit {
		limit = maxHistoryLimit
	}
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	out := HistoryView{HostID: s.outbox.HostID, Records: []OutboxRecord{}}
	for i := len(s.outbox.Records) - 1; i >= 0; i-- {
		r := s.outbox.Records[i]
		if target != "" && r.Target != target {
			continue
		}
		if status != "" && r.Status != status {
			continue
		}
		if !before.IsZero() && !r.Created.Before(before) {
			continue
		}
		out.Total++
		if len(out.Records) < limit {
			out.Records = append(out.Records, *r)
		}
	}
	return out
}

// HistoryWindow is the persisted delivery records decided in a time window,
// oldest first, plus the host namespace their eventIDs carry.
type HistoryWindow struct {
	HostID  string
	Records []OutboxRecord
}

// HistoryInWindow returns the records decided in [from, to], oldest first.
// The activity timeline uses it; it is a read of the same file.
func (s *Service) HistoryInWindow(from, to time.Time) HistoryWindow {
	s.outboxMu.Lock()
	defer s.outboxMu.Unlock()
	out := HistoryWindow{HostID: s.outbox.HostID}
	for _, r := range s.outbox.Records {
		if r.Created.Before(from) || r.Created.After(to) {
			continue
		}
		out.Records = append(out.Records, *r)
	}
	return out
}

// Retry puts one finished (or deferred) record back in the queue without
// waiting for its original expiry. It is an external effect when an Agent
// calls it (write-global, approved); a page user asks for it directly. A
// sent record is not re-sent by accident: the retry is only for a delivery
// that did not succeed.
func (s *Service) Retry(id string) (OutboxRecord, error) {
	s.mu.RLock()
	targets := make(map[string]bool, len(s.cfg.Targets))
	for _, t := range s.cfg.Targets {
		targets[t.ID] = true
	}
	s.mu.RUnlock()
	s.outboxMu.Lock()
	var rec *OutboxRecord
	for _, r := range s.outbox.Records {
		if r.ID == id {
			rec = r
			break
		}
	}
	if rec == nil {
		s.outboxMu.Unlock()
		return OutboxRecord{}, errHistoryNotFound
	}
	if _, ok := targets[rec.Target]; !ok {
		s.outboxMu.Unlock()
		return OutboxRecord{}, errHistoryNotFound
	}
	now := s.now()
	if rec.Status == outboxSent {
		s.outboxMu.Unlock()
		return OutboxRecord{}, errHistorySent
	}
	before := *rec
	rec.Status = outboxPending
	rec.NextAttempt = now
	rec.Expires = now.Add(s.opts.OutboxTTL)
	rec.Error = ""
	copy := *rec
	if err := s.persistOutboxLocked(); err != nil {
		*rec = before
		s.outboxMu.Unlock()
		s.wakeAllTargets()
		return OutboxRecord{}, err
	}
	s.outboxMu.Unlock()
	s.wakeTarget(copy.Target)
	return copy, nil
}
