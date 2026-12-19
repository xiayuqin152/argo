package server

// Agent message queue (docs/api.md v1.22 #6): everything the UI sends to an
// Agent (references, review notes, dropped files, fork instructions, the
// composer) goes through one delivery path. While the Agent is working the
// message waits in a per-run queue kept in the run's state directory
// (queue.json, 0600) and loomd delivers it — as one bracketed paste — once
// the Agent is done, even when no page is open.
//
//	GET    /api/agents/{run}/queue                → queueView
//	POST   /api/agents/{run}/queue                {text, submit?, source?, when?: auto|queue|now|steer|interrupt, notBefore?}
//	                                              → {delivered, item?, queue} (notBefore: queue_later.go)
//	PUT    /api/agents/{run}/queue                {order: [id]} (reorder; must list every item) → queueView
//	DELETE /api/agents/{run}/queue                {ids} withdraw these (the confirmed clear) → queueView
//	PUT    /api/agents/{run}/queue/{id}           {text?, submit?} → queueView
//	DELETE /api/agents/{run}/queue/{id}           withdraw → queueView
//	POST   /api/agents/{run}/queue/{id}/send      send this one now → {delivered, queue}
//	POST   /api/agents/{run}/queue/flush          send all now, in order → {delivered, queue}
//
// Safety: text is cleaned (no ESC or other control characters, so nothing
// can end the paste early or be typed as a key), and nothing is written once
// the Agent no longer runs in the terminal (its CLI or PTY exited). Queued messages are
// held while the Agent waits on a question or permission prompt, so a paste
// (or its Enter) can never answer one; the user answers it, the Agent goes
// on, and the queue follows once it is done. The explicit overrides (when
// "now", 「立即发送」, 「全部立即发送」) are refused with 409 while it waits
// (AG-03): in Claude Code's permission menu a paste plus Enter picks the
// highlighted default, usually "Yes".
//
// v1.26 #11: when a submitted message's target is Codex and the installed CLI
// supports `codex queue`, the Agent's own queue takes it instead of a paste —
// even while the Agent is working, without interrupting the current turn.
// Everything else (another engine, no bound thread, an older Codex, a paste
// without Enter) keeps the PTY rules above.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
	"loom/internal/statefile"
)

const (
	queueFileName = "queue.json"
	queueMaxItems = 100
	queueMaxText  = 256 << 10 // a 64 KiB editor selection or a fork handoff (36k runes) fits
	queueMaxBody  = 1 << 20   // JSON escaping can grow the text
)

var (
	// queueSettle bounds the wait for a submitted message to start work: the
	// next message goes out once the run worked and finished after it, or
	// after queueSettle without any sign of work.
	queueSettle = 60 * time.Second
)

// queueItem is one queued message.
type queueItem struct {
	ID      string    `json:"id"`
	Text    string    `json:"text"`
	Images  []string  `json:"images,omitempty"`
	Submit  bool      `json:"submit"`           // press Enter after the paste
	Source  string    `json:"source,omitempty"` // reference | note | drop | fork | composer | …
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated,omitzero"`
	// Parked messages never send automatically. An unbound message held
	// across /clear needs explicit submission. A bound draft stays with its
	// original conversation and is excluded from bulk submission.
	Parked bool `json:"parked,omitempty"`
	// NotBefore is when a scheduled message (queue_later.go) may go.
	NotBefore time.Time `json:"not_before,omitzero"`
	// Origin: which Argo switch sent a Source "automation" message and why
	// (FT126-04). Set only in-process, never from a request body.
	Origin *QueueOrigin `json:"origin,omitempty"`
	// Pasted: the text is in the CLI's input box without its Enter
	// (errPasted, BG129-01). The message stays first.
	Pasted *pastedMark `json:"pasted,omitempty"`
	// Target is server-owned; constrained items persist only in queue-session.json.
	Target     *terminalAgentIdentity `json:"target,omitempty"`
	targetHome string                 // captured with Target, stored privately in sessionQueueItem
	// DeliveryUnknown survives reloads and queue reordering. The native CLI
	// or PTY may already have accepted this text, so neither path may resend it.
	DeliveryUnknown string `json:"deliveryUnknown,omitempty"`
	// Native is a read-only handoff record, never another sendable task.
	Native  *nativeHandoff        `json:"native,omitempty"`
	attempt *queueAttemptMetadata // private; persisted by sessionQueueItem only
}

// QueueOrigin is automation.Origin as the queue keeps it (FT126-04).
type QueueOrigin struct {
	Switch string `json:"switch"`
	Label  string `json:"label"`
	Why    string `json:"why"`
	Kind   string `json:"kind"`
	Ref    string `json:"ref,omitempty"`
}

// pastedMark is where a pasted message's transcript ended when it went in,
// so a look can tell that the user sent it in the terminal.
type pastedMark struct {
	At      time.Time `json:"at"`
	Engine  string    `json:"engine,omitempty"`
	Path    string    `json:"path,omitempty"`
	Offset  int64     `json:"offset,omitempty"`
	Launch  string    `json:"launch,omitempty"`
	Session string    `json:"session,omitempty"`
	// The transcript can be created after the first paste.
	File   transcriptID `json:"file,omitzero"`
	Anchor queueAnchor  `json:"anchor,omitzero"`
	// Placeholder is the "[Pasted text #N +M lines]" Claude Code folded this
	// paste into, read the first time the box showed it (the dialog that held
	// the Enter covers it at paste time): another paste of as many lines gets
	// another number (BG244-02).
	Placeholder string `json:"placeholder,omitempty"`
	// Preserve the first paste's identity across a held Enter and reload.
	Keyboard   ptyd.KeyboardState `json:"keyboard,omitzero"`
	ImageChips string             `json:"imageChips,omitempty"`

	progress *pasteObservation // in-memory transcript progress
}

type queueDoc struct {
	Items []queueItem `json:"items"`
	// SubmittedAt is the start of the last successful submit, before its ACK.
	SubmittedAt    time.Time   `json:"submitted_at,omitzero"`
	SubmittedInput *queueInput `json:"submitted_input,omitempty"`
	// PTY submissions and expired handoffs can still echo in the transcript.
	// Stored with the session queue so expiry transfers a boundary atomically.
	inputs []queueInput
	// CodexClear fences the old native thread after a PTY /new or /clear.
	// loomd can restart while the same CLI still has the old rollout open.
	CodexClear *codexClear `json:"codex_clear,omitempty"`
	// HeldAt is when 「打断」 (POST …/interrupt) stopped the Agent with
	// messages queued: they, and automatic ones that join later (SCM/CI
	// failure reports), wait until the user sends a message through Argo,
	// sends a prompt in the terminal itself (a native user turn after
	// HeldAt; keys, slash commands and pastes alone are not) or presses
	// 「立即发送」, so nothing but the user restarts the stopped Agent (BG22-02,
	// BG38-01, BG68-01). HeldSession is the native conversation then: when
	// it changed (/clear), the held messages are parked instead of sent.
	HeldAt      time.Time `json:"held_at,omitzero"`
	HeldSession string    `json:"held_session,omitempty"`
	// Native is the last failed hand-off of the head message to the Agent's
	// own queue (BG4-01): its error, how often it failed and when the loop
	// tries again. DeliveryUnknown on the item forbids a further attempt.
	Native *nativeFailure `json:"native_failure,omitempty"`
	// Moved says where the user's messages went when the run's session was
	// resumed in a new run (FT16-02).
	Moved *queueMove `json:"moved,omitempty"`
	// Steers are the latest 「插话」 written into a working Claude Code and
	// whether its transcript shows them reaching the model (queue_steer.go).
	Steers []steerMark `json:"steers,omitempty"`
	// Sent are the ids of the latest queued messages that went out, so a
	// withdraw that comes too late can say so (BG76-01).
	Sent []string `json:"sent,omitempty"`
	// SentOffsets records the pre-write transcript byte EOF for recently sent
	// items (bounded to the same sentKeep window as Sent), letting Chat UI
	// reconcile echoed messages against the exact delivery-time boundary.
	SentOffsets map[string]int64 `json:"sent_offsets,omitempty"`
	// A pending launch can retry with the same run ID and original prompt.
	OpeningWithdrawn bool `json:"opening_withdrawn,omitempty"`
	// PastedOut: a pasted message the user sent from the terminal (BG200-02).
	PastedOut *pastedOut `json:"pasted_out,omitempty"`
	// Notice is an actionable delivery refusal or a paste Loom did not submit
	// (BG14-01: a dialog of a CLI without hooks took the screen before its
	// Enter); cleared by the next complete write.
	Notice string `json:"notice,omitempty"`
	// RetiredLater records the ids of plain scheduled messages that have
	// already been promoted, withdrawn, or hidden from queue-later.json.
	// Bounded separately from Sent so ordinary send turnover cannot resurrect
	// a stale queue-later.json copy.
	RetiredLater []string `json:"retired_later,omitempty"`
}

type codexClear struct {
	Session string `json:"session"`
	Launch  string `json:"launch"`
	Home    string `json:"home,omitempty"`
}

// A copied thread ID in a different home is a new conversation. An
// unbound gap or a legacy fence without a home is not evidence of a move.
func (c *codexClear) covers(launch, session, home string) bool {
	if c == nil || launch != "" && launch != c.Launch {
		return false
	}
	return session == "" || session == c.Session && (home == "" || c.Home == "" || providers.SameSessionDir(c.Home, home))
}

func (c *codexClear) blocks(m model.Manifest, b providers.Binding) bool {
	return c.covers(m.LaunchID, b.SessionID, providers.TranscriptHome("codex", b.Transcript))
}

const (
	sentKeep         = 32
	laterRetiredKeep = 512
)

// retireLaterID records a plain scheduled message id as retired so a stale
// queue-later.json copy can never be re-promoted. It reports whether id was
// newly added. While q.laterDirty is true, no ids are dropped so a pending
// queue-later.json rewrite stays fully suppressed. q is locked.
func (q *runQueue) retireLaterID(id string) bool {
	if id == "" || slices.Contains(q.doc.RetiredLater, id) {
		return false
	}
	retired := append(slices.Clone(q.doc.RetiredLater), id)
	if !q.laterDirty && len(retired) > laterRetiredKeep {
		retired = retired[len(retired)-laterRetiredKeep:]
	}
	q.doc.RetiredLater = retired
	return true
}

func (q *runQueue) isHiddenID(id string) bool {
	return slices.ContainsFunc(q.hidden, func(row sessionQueueItem) bool { return row.Item.ID == id })
}

func (q *runQueue) isLaterSuppressed(id string) bool {
	return indexOf(q.doc.Items, id) >= 0 ||
		slices.Contains(q.doc.Sent, id) ||
		q.isHiddenID(id) ||
		slices.Contains(q.doc.RetiredLater, id)
}

// pastedOut is the last pasted message the user sent from the terminal.
type pastedOut struct {
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Edited bool      `json:"edited,omitempty"` // changed in the box first
}

// markSent records that the queued message id went out; q is locked.
func (q *runQueue) markSent(id string) {
	q.markSentWithOffset(id, 0, false)
}

func (q *runQueue) markSentWithOffset(id string, offset int64, hasOffset bool) {
	sent := append(slices.Clone(q.doc.Sent), id)
	var offsets map[string]int64
	if len(q.doc.SentOffsets) > 0 || (hasOffset && offset >= 0) {
		offsets = maps.Clone(q.doc.SentOffsets)
		if offsets == nil {
			offsets = map[string]int64{}
		}
		if hasOffset && offset >= 0 {
			offsets[id] = offset
		}
	}
	if n := len(sent); n > sentKeep {
		sent = sent[n-sentKeep:]
	}
	if len(offsets) > 0 {
		keep := make(map[string]bool, len(sent))
		for _, sid := range sent {
			keep[sid] = true
		}
		for k := range offsets {
			if !keep[k] {
				delete(offsets, k)
			}
		}
		if len(offsets) == 0 {
			offsets = nil
		}
	}
	q.doc.Sent = sent
	q.doc.SentOffsets = offsets
}

func manifestTranscriptPath(m model.Manifest) string {
	_, path := managedChatSource(m)
	return path
}

func (t *target) preWriteTranscriptEOF() (int64, bool) {
	if !t.transcriptResolved {
		t.transcriptResolved = true
		m := t.manifest
		if m.ID == "" && t.run != "" {
			if loaded, err := store.ManifestReadOnly(t.run); err == nil {
				m = loaded
			}
		}
		if m.ID != "" {
			t.transcriptPath = manifestTranscriptPath(m)
		}
	}
	return transcriptEOF(t.transcriptPath)
}

func transcriptEOF(path string) (int64, bool) {
	st, ok := transcriptBoundary(path)
	return st.size, ok
}

// Capture the byte offset and file identity together. The first prompt
// can precede creation of the transcript.
func transcriptBoundary(path string) (fileStamp, bool) {
	if path == "" {
		return fileStamp{}, false
	}
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, errors.Is(err, os.ErrNotExist)
	}
	st := stampFromInfo(info)
	return st, st.ok
}

type queueMove struct {
	Run   string    `json:"run"`
	Count int       `json:"count"`
	At    time.Time `json:"at"`
}

type nativeFailure struct {
	Item    string    `json:"item"`
	Error   string    `json:"error"`
	Count   int       `json:"count"`
	RetryAt time.Time `json:"retry_at"`
}

// nativeBackoffMax caps the wait between retries of a failed native hand-off.
var nativeBackoffMax = time.Minute

// nativeBackoff is the wait before the next try after the n-th failure:
// 1 s, 2 s, 4 s … up to nativeBackoffMax. One retry used to run every
// QueueEvery, starting a codex process each second.
func nativeBackoff(n int) time.Duration {
	d := time.Second
	for i := 1; i < n && d < nativeBackoffMax; i++ {
		d *= 2
	}
	return min(d, nativeBackoffMax)
}

// headFailure is the native failure of the first queued message (parked
// ones aside), or nil.
func (d queueDoc) headFailure() *nativeFailure {
	if i := nextLive(d.Items); d.Native != nil && i >= 0 && d.Items[i].ID == d.Native.Item {
		return d.Native
	}
	return nil
}

// Only pre-handoff errors may schedule another attempt. Once started,
// nativeDeliverMode owns a durable native receipt, including lost ACKs.
func (q *runQueue) nativeFailed(run, id string, err error, now time.Time) {
	n := 1
	if f := q.doc.Native; f != nil && f.Item == id {
		n = f.Count + 1
	}
	q.doc.Native = &nativeFailure{Item: id, Error: err.Error(), Count: n, RetryAt: now.Add(nativeBackoff(n))}
	log.Printf("queue %s: native delivery failed (%d): %v", run, n, err)
}

func (q *runQueue) markUnknown(it queueItem, err error) queueItem {
	it.Pasted = nil // Even Enter alone may duplicate an unacknowledged submit.
	it.DeliveryUnknown = err.Error()
	if i := indexOf(q.doc.Items, it.ID); i >= 0 {
		q.doc.Items[i] = it
	}
	return it
}

func unknownDeliveryHold(it queueItem) string {
	note := it.DeliveryUnknown
	if it.Native != nil {
		note = it.Native.Note
	}
	return "这条消息的投递结果未知，已停止自动重试和再次发送；请在原终端或会话记录中核对，移除此记录不会撤销可能已送达的消息：" + note
}

// queueView is GET /api/agents/{run}/queue. Hold says why queued messages
// are not going out right now ("" when they will at the next look).
type queueView struct {
	Run                string                `json:"run"`
	State              state.State           `json:"state,omitempty"`
	Hold               string                `json:"hold"`
	Items              []queueItem           `json:"items"`
	Pending            int                   `json:"pending"`
	NativeHistory      int                   `json:"nativeHistory"`
	NativeSources      []nativeHistorySource `json:"nativeSources,omitempty"`
	NativeSourcesError string                `json:"nativeSourcesError,omitempty"`
	// Ended: the run's terminal is gone or exited, so only resuming its
	// session (which takes these messages along) delivers them (FT16-02).
	Ended bool       `json:"ended,omitempty"`
	Moved *queueMove `json:"moved,omitempty"`
	// Later lists the scheduled messages (FT23-02), soonest first;
	// LaterError says why their file is left alone.
	Later      []queueItem `json:"later"`
	LaterError string      `json:"laterError,omitempty"`
	Steers     []steerView `json:"steers,omitempty"`
	// PastedOut: the last pasted message the user sent from the terminal
	// (BG200-02), edited there or not.
	PastedOut *pastedOut `json:"pastedOut,omitempty"`
	// Notice is queueDoc.Notice.
	Notice string `json:"notice,omitempty"`
	// Sent and SentOffsets expose the bounded recent delivery IDs and their
	// pre-write transcript EOF offsets for Chat receipt reconciliation.
	Sent        []string         `json:"sent,omitempty"`
	SentOffsets map[string]int64 `json:"sentOffsets,omitempty"`
}

type runQueue struct {
	hub    *queueHub    // back-reference for summary/teams cache invalidation on writes
	mu     contextMutex // serializes changes and deliveries of the run
	users  int          // protected by queueHub.mu, includes callers waiting on mu
	gen    uint64       // protected by queueHub.mu; bumped on acquire/release to prevent stale-snapshot eviction
	loaded bool
	doc    queueDoc
	// interrupting is set (under mu) while an 「打断并发送」 waits for the
	// Agent to stop: nothing else may be written into that gap.
	interrupting bool
	// starting holds automatic delivery while a new or resumed CLI comes up.
	// startWaitDone marks a failed readiness wait so the delivery loop can
	// recover the queue on live readiness or release it when the run exits.
	// startGen / startLaunch / startReady / startCancel bind each readiness
	// watcher to a single launch so stale or duplicate watchers cannot clear
	// a newer launch's hold.
	starting      bool
	startWaitDone bool
	startGen      uint64
	startLaunch   string
	startReady    bool
	startCancel   context.CancelFunc
	// switchingModel claims an idle restart without holding mu across restore,
	// which itself initializes this queue for protected viewer startup.
	switchingModel bool
	// later are the scheduled messages (queue_later.go); laterErr is set when
	// their file cannot be used. laterDirty tracks a failed queue-later.json
	// rewrite after durable retirement so subsequent ticks retry saveLater.
	later          []queueItem
	laterErr       string
	laterDirty     bool
	hidden         []sessionQueueItem // bounded native anti-replay outcomes, never visible history
	sessionPending bool               // persisted constrained entries need updating/clearing
}

type queueSummaryEntry struct {
	empty    bool
	dir      string
	dirStamp fileStamp
	qStamp   fileStamp
	lStamp   fileStamp
	sStamp   fileStamp
	pending  int
	history  int
	unknown  int
	sched    *wakeSummary
}

const maxQueueSummaryCache = 2048

type queueHub struct {
	s      *Server
	mu     sync.Mutex
	runs   map[string]*runQueue
	gen    uint64 // monotonic touch sequence for runs, protected by mu
	kickCh chan string
	stop   chan struct{}
	untext func()

	summaryMu   sync.Mutex
	summaries   map[string]queueSummaryEntry
	summaryHits atomic.Int64 // test instrumentation

	teamsMu        sync.Mutex
	teamsCache     map[readOnlyTeamsKey]*cachedReadOnlyTeams
	teamsCacheHits atomic.Int64 // test instrumentation
}

func newQueueHub(s *Server) *queueHub {
	h := &queueHub{
		s:          s,
		runs:       map[string]*runQueue{},
		summaries:  map[string]queueSummaryEntry{},
		teamsCache: map[readOnlyTeamsKey]*cachedReadOnlyTeams{},
		kickCh:     make(chan string, 64),
		stop:       make(chan struct{}),
	}
	unlock := statefile.LockText(sessionQueueState.Name, h.lockSessionText)
	unreload := statefile.OnTextRewritten(h.reloadSessionQueues)
	h.untext = func() { unreload(); unlock() }
	return h
}

func (h *queueHub) invalidateSummary(run string) {
	if h == nil {
		return
	}
	h.summaryMu.Lock()
	delete(h.summaries, run)
	h.summaryMu.Unlock()
}

func (h *queueHub) invalidateAllSummaries() {
	if h == nil {
		return
	}
	h.summaryMu.Lock()
	clear(h.summaries)
	h.summaryMu.Unlock()
}

func (q *runQueue) invalidateSummary(run string) {
	if q != nil && q.hub != nil {
		q.hub.invalidateSummary(run)
	}
}

// held reports that 「打断」 holds run's queue: Argo's own automatic
// 「继续」 (plan continuation, error auto-resume) is not typed into it then,
// which would also end the hold as a user turn (BG79-01). A queue that
// cannot be read returns its error: callers write nothing (BG87-02).
func (h *queueHub) held(run string) (bool, error) {
	q, err := h.get(run)
	if err != nil {
		return false, err
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	return !q.doc.HeldAt.IsZero(), nil
}

// heldUnknown is why an automatic 「继续」 was not typed when the queue
// could not be read (BG87-02).
func heldUnknown(err error) string {
	return "读不到排队消息，无法确认 Agent 是否被打断后在等你，没有自动续跑：" + err.Error()
}

// kick asks the delivery loop to look at run now (state transitions happen on
// the agent poll; without this a ready queue waits up to Timing.QueueEvery).
func (h *queueHub) kick(run string) {
	if run == "" {
		return
	}
	select {
	case h.kickCh <- run:
	default: // one pending look is enough; the loop re-checks the state
	}
}

// start recovers the queues left on disk and runs the delivery loop until
// close.
func (h *queueHub) start() {
	h.s.goBG(func() {
		h.recover()
		tick := time.NewTicker(h.s.timing.QueueEvery)
		defer tick.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-tick.C:
				h.deliverAll()
				h.s.wakes.deliverDue(time.Now())
			case run := <-h.kickCh:
				// A run just changed state (it finished a turn, a hook answered
				// a question, the user reset it). Deliver its queue now instead
				// of waiting for the next tick. deliverReady re-checks the state.
				if !h.hasLiveOrDiskQueue(run) {
					continue
				}
				terms, err := h.s.agentTerminals()
				if err != nil {
					continue
				}
				if n, _ := h.deliverReady(run, terms); n > 0 {
					h.changed(run, terms)
				}
			}
		}
	})
}

// close ends the delivery loop; Server.Close joins it.
func (h *queueHub) close() {
	if h.untext != nil {
		h.untext()
	}
	select {
	case <-h.stop:
	default:
		close(h.stop)
	}
}

func (h *queueHub) hasLiveOrDiskQueue(run string) bool {
	if run == "" {
		return false
	}
	h.mu.Lock()
	loaded := h.runs[run] != nil
	h.mu.Unlock()
	if loaded {
		return true
	}
	dir, err := store.Dir(run)
	if err != nil {
		return false
	}
	for _, name := range []string{queueFileName, laterFileName, sessionQueueFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			return true
		}
	}
	return false
}

// recover loads every run that has a queue file, so a loomd restart keeps
// delivering.
func (h *queueHub) recover() {
	root, err := store.Root()
	if err != nil {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		for _, name := range []string{queueFileName, laterFileName, sessionQueueFile} {
			if _, err := os.Stat(filepath.Join(root, e.Name(), name)); err == nil {
				if q, err := h.get(e.Name()); err == nil {
					h.release(e.Name(), q)
				}
				break
			}
		}
	}
}

// get returns the run's queue, loading it on first use; unknown or invalid
// runs are errNoAgent.
func (h *queueHub) get(run string) (*runQueue, error) {
	return h.getContext(context.Background(), run)
}

// A canceled reader must not wait for a delivery or load a cold queue.
func (h *queueHub) getContext(ctx context.Context, run string) (*runQueue, error) {
	return h.getContextChecked(ctx, run, false)
}

func (h *queueHub) getContextChecked(ctx context.Context, run string, manifestKnown bool) (*runQueue, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !manifestKnown {
		if _, err := store.ManifestReadOnly(run); err != nil {
			return nil, errNoAgent
		}
	}
	h.mu.Lock()
	q := h.runs[run]
	if q == nil {
		q = &runQueue{hub: h}
		h.runs[run] = q
	}
	h.gen++
	q.gen = h.gen
	q.users++
	h.mu.Unlock()
	if err := q.mu.LockContext(ctx); err != nil {
		h.releaseContext(ctx, run, q)
		return nil, err
	}
	if !q.loaded {
		if err := q.load(run); err != nil {
			q.mu.Unlock()
			h.releaseContext(ctx, run, q)
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		h.releaseContext(ctx, run, q)
		return nil, err
	}
	q.mu.Unlock()
	return q, nil
}

// release returns a caller's reference. Empty, unused queues need no cache;
// a submitted turn's cooldown stays cached until the terminal is removed.
func (h *queueHub) release(run string, q *runQueue) {
	h.releaseContext(context.Background(), run, q)
}

func (h *queueHub) releaseContext(ctx context.Context, run string, q *runQueue) {
	// An abandoned waiter can drop its reference without waiting for the
	// current writer. Leave the emptiness check to that writer on release.
	var evictedCancel context.CancelFunc
	locked := q.mu.TryLock() || q.mu.LockContext(ctx) == nil
	if locked {
		defer func() {
			q.mu.Unlock()
			if evictedCancel != nil {
				evictedCancel()
			}
		}()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	q.users--
	if locked && q.users == 0 && len(q.doc.Items) == 0 && len(q.later) == 0 && q.doc.SubmittedAt.IsZero() && !q.starting && q.doc.CodexClear == nil && !q.laterDirty {
		delete(h.runs, run)
		evictedCancel = q.startCancel
		q.startCancel = nil
		q.startGen++
		return
	}
	h.gen++
	q.gen = h.gen
}

// cancelStartIfPresent supersedes any in-flight startup readiness watcher on
// an already-cached queue for run without allocating a cache entry or reading
// from disk. Used by non-opening, non-viewer relaunches so a prior launch's
// watcher cannot outlive its terminal or mutate the queue after relaunch.
func (h *queueHub) cancelStartIfPresent(run string) {
	if h == nil || run == "" {
		return
	}
	h.mu.Lock()
	q := h.runs[run]
	if q != nil {
		q.users++
	}
	h.mu.Unlock()
	if q == nil {
		return
	}
	defer h.release(run, q)
	q.mu.Lock()
	prevCancel := q.startCancel
	q.startCancel = nil
	q.startGen++
	q.startLaunch = ""
	q.startReady = false
	if q.starting {
		q.startWaitDone = true
	}
	q.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
}

func (it queueItem) clearsSession(engine string) bool {
	if !it.Submit || len(it.Images) != 0 {
		return false
	}
	cmd := providers.SlashCommandOf(engine, it.Text)
	return cmd != nil && (cmd.Name == "new" || cmd.Name == "clear")
}

// codexSessionCleared reports whether run's managed Codex recently received
// /new or /clear on session (during launch) and has not yet bound a
// replacement rollout or relaunched.
func (s *Server) codexSessionCleared(run, session, launch string) bool {
	if s == nil || s.queue == nil || run == "" || session == "" {
		return false
	}
	return s.queue.isCodexCleared(run, session, launch)
}

func (h *queueHub) isCodexCleared(run, session, launch string) bool {
	q, err := h.get(run)
	if err != nil {
		return false
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.doc.CodexClear == nil {
		return false
	}
	m, err := store.Manifest(run)
	if err != nil {
		return false
	}
	b := providers.LiveCodexBinding(m)
	cleared, err := q.codexClearing(m, b)
	if err != nil {
		log.Printf("queue %s: save Codex rebind: %v", run, err)
	}
	return cleared && session == q.doc.CodexClear.Session && (launch == "" || launch == m.LaunchID)
}

// Keep the fence during an unbound rollout gap. A confirmed session or CLI
// launch change consumes it durably, including when the old thread is resumed.
func (q *runQueue) codexClearing(m model.Manifest, b providers.Binding) (bool, error) {
	return q.codexClearingIn(m, b.SessionID, providers.TranscriptHome("codex", b.Transcript))
}

func (q *runQueue) codexClearingIn(m model.Manifest, session, home string) (bool, error) {
	mark := q.doc.CodexClear
	if mark == nil {
		return false, nil
	}
	if mark.covers(m.LaunchID, session, home) {
		return true, nil
	}
	q.doc.CodexClear = nil
	if err := q.writeOrdinaryDoc(m.ID); err != nil {
		q.doc.CodexClear = mark
		return false, err
	}
	return false, nil
}

// count is the number of queued and scheduled messages of run (0 when it
// has none).
func (h *queueHub) count(run string) int {
	pending, _ := h.counts(run)
	return pending
}

func (h *queueHub) scheduled(run string) *wakeSummary {
	q, err := h.get(run)
	if err != nil {
		return nil
	}
	defer h.release(run, q)
	q.mu.Lock()
	defer q.mu.Unlock()
	v := &wakeSummary{}
	for _, it := range q.later {
		v.add(it.NotBefore)
	}
	for _, it := range q.doc.Items {
		if !it.NotBefore.IsZero() {
			v.add(it.NotBefore)
		}
	}
	if v.Count == 0 {
		return nil
	}
	return v
}

// writeOrdinaryDoc writes queue.json without re-running saveSession; q is locked.
func (q *runQueue) writeOrdinaryDoc(run string) error {
	if q.doc.Items == nil {
		q.doc.Items = []queueItem{}
	}
	doc := q.doc
	doc.Items = withoutSession(doc.Items)
	return store.Write(run, queueFileName, doc)
}

// save persists q; q is locked.
func (q *runQueue) save(run string) error {
	// Only an outstanding draft needs a durable transcript boundary.
	if it := q.pastedHead(); it != nil && it.Pasted.Path != "" && it.Pasted.Anchor.At == 0 && it.Pasted.Offset > 0 {
		it.Pasted.Anchor = queueAnchorAt(it.Pasted.Path, it.Pasted.Offset)
	}
	err := q.saveSession(run, func() error { return q.writeOrdinaryDoc(run) })
	q.invalidateSummary(run)
	return err
}

// Terminal escape sequences in pasted logs (FT59-05), removed whole so no
// "[31m" is left behind: string sequences (OSC/DCS/SOS/PM/APC) ended by BEL
// or ST, CSI (7- and 8-bit), then any other ESC + intermediates + final.
var (
	escString = regexp.MustCompile(`(?:\x1b[\]PX^_]|[\x{90}\x{98}\x{9d}-\x{9f}])[^\x07\x1b\x{9c}]*(?:\x07|\x1b\\|\x{9c})`)
	escCSI    = regexp.MustCompile(`(?:\x1b\[|\x{9b})[0-?]*[ -/]*[@-~]`)
	escOther  = regexp.MustCompile(`\x1b[ -/]*[0-~]`)
)

// cleanQueueText makes text safe to paste, with the same rules and cases as
// the page's cleanText (testdata/clean-text.json): escape sequences go whole;
// CRLF becomes LF; within a line a lone CR overwrites, so only the last
// non-empty part is kept (a progress bar ends at its final state); every
// other C0/C1 control character and DEL is dropped (so "\x1b[201~" cannot end
// the paste); invalid UTF-8 is replaced.
func cleanQueueText(text string) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	text = escString.ReplaceAllString(text, "")
	text = escCSI.ReplaceAllString(text, "")
	text = escOther.ReplaceAllString(text, "")
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for i, line := range lines {
		if !strings.Contains(line, "\r") {
			continue
		}
		parts := strings.Split(line, "\r")
		lines[i] = ""
		for j := len(parts) - 1; j >= 0; j-- {
			if parts[j] != "" {
				lines[i] = parts[j]
				break
			}
		}
	}
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return -1
		}
		return r
	}, strings.Join(lines, "\n"))
}

func checkQueueText(text string) (string, error) {
	return checkQueueTextFor(text, false)
}

func checkQueueTextFor(text string, hasImages bool) (string, error) {
	text = cleanQueueText(text)
	if len(text) > queueMaxText {
		return "", invalid("消息超过 256 KiB")
	}
	if strings.TrimSpace(text) == "" {
		if hasImages {
			return "", nil
		}
		return "", invalid("消息内容为空")
	}
	return text, nil
}

const queueMaxImagePath = 4096

func checkQueueImages(images []string) ([]string, error) {
	if len(images) == 0 {
		return nil, nil
	}
	if len(images) > uploadMaxFiles {
		return nil, invalid("一次最多附带 %d 张图片", uploadMaxFiles)
	}
	out := make([]string, len(images))
	for i, p := range images {
		if !utf8.ValidString(p) || p == "" || strings.TrimSpace(p) == "" {
			return nil, invalid("图片路径为空或不是有效 UTF-8")
		}
		if len(p) > queueMaxImagePath {
			return nil, invalid("图片路径超过 %d 字节", queueMaxImagePath)
		}
		if strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) }) ||
			strings.Contains(p, pasteStart) || strings.Contains(p, pasteEnd) {
			return nil, invalid("图片路径包含非法控制字符")
		}
		out[i] = p
	}
	return out, nil
}

// checkSource keeps the label short and printable.
func checkSource(s string) error {
	if len(s) > 32 || !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return invalid("source 无效")
	}
	return nil
}

func queueID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func indexOf(items []queueItem, id string) int {
	for i, it := range items {
		if it.ID == id {
			return i
		}
	}
	return -1
}

// Tests may substitute a synthetic terminal listing for queue operations.
var queueAgentTerminals func(*Server) (map[string]ptyd.Info, error)

func (s *Server) queueTerminals(ctx context.Context) (map[string]ptyd.Info, error) {
	if queueAgentTerminals != nil {
		return queueAgentTerminals(s)
	}
	return s.agentTerminalsContext(ctx)
}

// deliverAll is one pass of the delivery loop.
func (h *queueHub) deliverAll() {
	// Not under h.mu: a run's lock is held across a paste and its Enter.
	h.mu.Lock()
	empty := len(h.runs) == 0
	snapGen := h.gen
	h.mu.Unlock()
	if empty {
		return
	}
	terms, err := h.s.queueTerminals(context.Background())
	if err != nil {
		return
	}
	h.mu.Lock()
	all := make(map[string]*runQueue, len(h.runs))
	type offlineRun struct {
		run string
		q   *runQueue
	}
	var offline []offlineRun
	for run, q := range h.runs {
		if _, ok := terms[run]; !ok {
			if q.users == 0 && q.gen <= snapGen {
				// Pin briefly so we can check/retry q.laterDirty without
				// violating the q.mu -> h.mu lock order.
				q.users++
				offline = append(offline, offlineRun{run: run, q: q})
			}
			continue
		}
		all[run] = q
	}
	h.mu.Unlock()
	for _, item := range offline {
		var evictedCancel context.CancelFunc
		item.q.mu.Lock()
		if item.q.laterDirty && item.q.laterErr == "" {
			if err := item.q.saveLater(item.run); err != nil {
				log.Printf("queue %s: scheduled file: %v", item.run, err)
			} else {
				item.q.laterDirty = false
			}
		}
		keepDirty := item.q.laterDirty
		h.mu.Lock()
		item.q.users--
		if !keepDirty && item.q.users == 0 && item.q.gen <= snapGen {
			// The disk remains the source of truth for historical queues. An
			// active caller pins its lock until it has saved its changes, and
			// any run touched after snapGen may belong to a terminal created
			// concurrently with agentTerminals().
			delete(h.runs, item.run)
			evictedCancel = item.q.startCancel
			item.q.startCancel = nil
			item.q.startGen++
		}
		h.mu.Unlock()
		item.q.mu.Unlock()
		if evictedCancel != nil {
			evictedCancel()
		}
	}
	var runs, steering []string
	for run, q := range all {
		q.mu.Lock()
		if pendingCount(q.doc.Items) > 0 || !q.doc.HeldAt.IsZero() || q.laterDue(time.Now()) || q.laterDirty || (q.starting && q.startWaitDone) {
			runs = append(runs, run)
		}
		if q.steerPending(time.Now()) {
			steering = append(steering, run)
		}
		q.mu.Unlock()
	}
	for _, run := range steering {
		h.seeSteers(run, terms)
	}
	if len(runs) == 0 {
		return
	}
	for _, run := range runs {
		if n, _ := h.deliverReady(run, terms); n > 0 {
			h.changed(run, terms)
		}
	}
}

// maybeClearTimedOutStarting clears a failed startup wait when the run exits
// or live readiness checks can take over. q.mu must be held.
func (h *queueHub) maybeClearTimedOutStarting(q *runQueue, t target) bool {
	return h.maybeClearTimedOutStartingContext(context.Background(), q, t)
}

func (q *runQueue) clearStartHoldLocked(liveReady bool) {
	if q.startCancel != nil {
		q.startCancel()
		q.startCancel = nil
	}
	q.starting = false
	q.startWaitDone = false
	q.startReady = liveReady && q.startLaunch != ""
}

func (h *queueHub) maybeClearTimedOutStartingContext(ctx context.Context, q *runQueue, t target) bool {
	if !q.starting || !q.startWaitDone {
		return false
	}
	if !t.info.Alive || t.exited() {
		q.clearStartHoldLocked(false)
		return true
	}
	if t.info.AwaitingViewer {
		return false
	}
	// For a CLI without hooks, the normal queue rules already require its
	// recognised input box before typing and report why it is held otherwise.
	ready := noHooks(t.engine) || !t.info.CLIStartedAt.IsZero() && t.view.State != state.Error && t.view.StateStartedAt.After(t.info.CLIStartedAt)
	if !ready && t.info.ID != "" {
		if screen, err := h.s.screenContext(ctx, t.info.ID); err == nil {
			ready = providers.ComposerAtPrompt(t.engine, screen.Lines, screen.CursorY) ||
				(t.engine == "codex" && providers.CodexInputBoxOpen(screen.Lines)) ||
				(t.engine == "claude" && providers.ClaudeInputBoxOpen(screen.Lines))
		}
	}
	if !ready {
		return false
	}
	q.clearStartHoldLocked(true)
	return true
}

// deliverReady sends queued messages of run while it is ready for them: every
// submitted message the Agent's own queue can take, then pasted messages up to
// and including the first one with Enter. It returns how many went out.
func (h *queueHub) deliverReady(run string, terms map[string]ptyd.Info) (int, error) {
	return h.deliverReadyContext(context.Background(), run, terms)
}

// The view and the delivery loop use the same ordering. Feedback can
// yield to chat until it is pasted. An uncertain native handoff blocks
// either transport, including when "now" put it behind a pending item.
func (h *queueHub) nextAutomatic(q *runQueue, t target) (int, string) {
	if why := q.nativeUnknownHold(); why != "" {
		return -1, why
	}
	var hold string
	for i, it := range q.doc.Items {
		if it.Parked || it.nativeAccepted() {
			continue
		}
		if it.DeliveryUnknown != "" {
			return -1, unknownDeliveryHold(it)
		}
		if it.Pasted != nil {
			return i, ""
		}
		why := firstText(h.debateHold(t, it), h.automaticPageHold(t, it))
		if why == "" {
			return i, ""
		}
		if hold == "" {
			hold = why
		}
	}
	return -1, hold
}

// A POST may opportunistically drain an already persisted queue. Cancellation
// stops this pass; the normal delivery loop still owns every remaining item.
func (h *queueHub) deliverReadyContext(ctx context.Context, run string, terms map[string]ptyd.Info) (int, error) {
	q, err := h.getContext(ctx, run)
	if err != nil {
		return 0, err
	}
	defer h.releaseContext(ctx, run, q)
	t, err := h.targetOfContext(ctx, run, terms)
	if err != nil {
		return 0, err
	}
	notify := false
	defer func() {
		if notify {
			h.changed(run, terms)
		}
	}()
	if err := q.mu.LockContext(ctx); err != nil {
		return 0, err
	}
	locked := true
	defer func() {
		if locked {
			q.mu.Unlock()
		}
	}()
	if h.maybeClearTimedOutStartingContext(ctx, q, t) {
		notify = true
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if resumed, err := q.resumedByUser(t); err != nil {
		return 0, err
	} else if resumed {
		// The user carried on in the terminal: a prompt reached the CLI.
		before := q.doc
		t.releaseHoldAt = q.doc.HeldAt
		q.releaseHold(t, false)
		if err := q.save(run); err != nil {
			q.doc = before
			return 0, err
		}
		notify = true
	}
	if _, err := h.promoteDue(run, q, time.Now()); err != nil {
		log.Printf("queue %s: scheduled messages: %v", run, err)
	}
	if parked, err := q.syncPastedOwner(&t); err != nil {
		return 0, err
	} else if parked {
		notify = true
	}
	for _, it := range slices.Clone(q.doc.Items) {
		if it.Native == nil && it.DeliveryUnknown == "" && (!it.Parked || it.sessionFeedback()) {
			var err error
			switch {
			case it.Source == debateSource:
				if dh := h.s.debate(); dh != nil {
					err = dh.inactiveQueueIdentity(run, it.ID)
				}
			case it.Target != nil:
				err = h.checkIdentity(q, t, it)
			}
			if errors.Is(err, errWakeOrigin) {
				if err := h.discardSession(run, q, it, err); err != nil {
					return 0, err
				}
				notify = true
			}
		}
	}
	n := 0
	for !q.interrupting && !q.starting && !q.switchingModel {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		if q.heldNow() {
			return n, nil
		}
		i, _ := h.nextAutomatic(q, t)
		if i < 0 {
			break
		}
		it := q.doc.Items[i]
		if it.Pasted != nil {
			// Its text waits in the input box: nothing goes in behind it
			// until the transcript shows the user sent it.
			var scan pastedCheck
			scan, locked = q.pastedSent(ctx, t)
			if !locked {
				return n, ctx.Err()
			}
			if q.interrupting || q.starting || q.switchingModel || !q.doc.HeldAt.IsZero() {
				return n, nil
			}
			// Withdrawal during the unlocked scan invalidates this pass.
			cur := q.observablePaste()
			if cur == nil || cur.ID != it.ID || cur.Pasted != it.Pasted {
				return n, nil
			}
			if scan.sent {
				if err := q.pastedOut(t, *cur, scan.edited, scan.needsSubmission(t)); err != nil {
					return n, err
				}
				n++
				break
			}
			beforePlaceholder := cur.Pasted.Placeholder
			h.notePlaceholder(ctx, t, cur)
			if scan.changed || cur.Pasted.Placeholder != beforePlaceholder {
				if err := q.save(run); err != nil {
					return n, err
				}
			}
			return n, nil
		}
		// Debate relays wait for a completed turn, even if the CLI has a
		// native queue that ordinarily takes input while working.
		if it.Source == debateSource && (autoHold(t, q.doc, time.Now()) != "" || h.draftHoldWithRepaint(ctx, t, true) != "") {
			return n, nil
		}
		// A failed native hand-off waits out its backoff; the messages behind
		// it keep their order.
		if f := q.doc.headFailure(); f != nil && time.Now().Before(f.RetryAt) {
			return n, nil
		}
		// The native queue is offered first, before autoHold: while the Agent
		// is working, autoHold would keep the paste back, but Codex's own
		// queue takes the message without interrupting the current turn.
		handled, changed, err := h.nativeDeliverMode(ctx, run, q, t, it, false)
		if changed {
			notify = true
		}
		if errors.Is(err, errWakeOrigin) {
			return n, h.discardSession(run, q, it, err)
		}
		if errors.Is(err, errQueueLaunchChanged) {
			return n, nil
		}
		if err != nil {
			if errors.Is(err, ctx.Err()) {
				return n, err
			}
			if i := indexOf(q.doc.Items, it.ID); i >= 0 && q.doc.Items[i].Native == nil {
				q.nativeFailed(run, it.ID, err, time.Now())
			}
			if serr := q.save(run); serr != nil {
				return n, serr
			}
			return n, err
		}
		if q.doc.Native != nil && q.doc.Native.Item == it.ID {
			q.doc.Native = nil // handed over, or certainly not: the failure is over
		}
		if handled {
			if !q.doc.Items[indexOf(q.doc.Items, it.ID)].nativeAccepted() {
				return n, nil // the durable unknown handoff owns the head
			}
			n++
			continue // retained native records cannot be handed over again
		}
		if autoHold(t, q.doc, time.Now()) != "" || (!pasteAppendsDraft(it) && h.draftHoldWithRepaint(ctx, t, true) != "") {
			return n, nil
		}
		notice := q.doc.Notice
		preOffset, hasPreOffset := t.preWriteTranscriptEOF()
		if err := h.writePTYWith(ctx, q, t, it, true, !pasteAppendsDraft(it), DeliverOptions{}); err != nil {
			if errors.Is(err, errWakeOrigin) {
				return n, h.discardSession(run, q, it, err)
			}
			if errors.Is(err, errAgentInputUnknown) {
				q.markUnknown(it, err)
				return n, errors.Join(err, q.save(run))
			}
			if q.doc.Notice != notice {
				notify = true
				if saveErr := q.save(run); saveErr != nil {
					return n, errors.Join(err, saveErr)
				}
			}
			if errors.Is(err, errPasted) {
				notify = true
				return n, err
			}
			var notAt errNotAtPrompt
			if errors.As(err, &notAt) {
				return n, nil // nothing written: it waits for the input box
			}
			var noEnter errNoEnter
			if !errors.As(err, &noEnter) {
				return n, err
			}
			// Pasted without its Enter: the item is used up (sending it again
			// would paste it twice); the queue says what the user has to do.
			notify = true
			return n, q.completePTY(run, it, false, noEnter.msg)
		}
		n++
		if err := q.completePTYWithOffset(t, it, true, "", preOffset, hasPreOffset); err != nil {
			return n, err
		}
		if it.Submit {
			break
		}
	}
	return n, nil
}

// changed tells the pages that run's card (its queued count) changed.
func (h *queueHub) changed(run string, terms map[string]ptyd.Info) {
	h.invalidateSummary(run)
	// Bare queue signals must not be deduplicated by an unchanged native
	// transcript revision: handoffs change before that transcript does.
	if info, ok := terms[run]; ok {
		h.s.agents.publish(agentEvent{Run: run, WS: info.WS})
	}
	hasOther := false
	for id := range terms {
		if id != run {
			hasOther = true
			break
		}
	}
	if !hasOther {
		return
	}
	src, err := store.ManifestReadOnly(run)
	if err != nil {
		return
	}
	candidate := false
	for id := range terms {
		if id == run {
			continue
		}
		other, err := store.ManifestReadOnly(id)
		if err != nil {
			continue
		}
		if other.Resume && other.WorkspaceID == src.WorkspaceID && other.Profile.Engine == src.Profile.Engine && src.Created.Before(other.Created) {
			candidate = true
			break
		}
	}
	if !candidate {
		return
	}
	// A closed source has no card, but hiding its history changes a resumed
	// terminal's read-only references. Notify those existing team readers too.
	runs, err := providers.TeamRuns(run)
	if err != nil {
		log.Printf("queue %s: notify resumed history readers: %v", run, err)
		return
	}
	for id, info := range terms {
		if id != run && runs[id] {
			h.s.agents.publish(agentEvent{Run: id, WS: info.WS})
		}
	}
}

func (it queueItem) detached() bool {
	return it.Parked && (it.Target != nil || it.Pasted != nil)
}

// view is the queue of run for the API; q is locked.
func (h *queueHub) view(run string, q *runQueue, t target) queueView {
	return h.viewContext(context.Background(), run, q, t)
}

func (h *queueHub) viewContext(ctx context.Context, run string, q *runQueue, t target) queueView {
	items := append([]queueItem{}, q.doc.Items...)
	later := append([]queueItem{}, q.later...)
	slices.SortStableFunc(later, func(a, b queueItem) int { return a.NotBefore.Compare(b.NotBefore) })
	v := queueView{Run: run, State: t.view.State, Items: items, Pending: pendingCount(items) + len(later), NativeHistory: nativeCount(items), Moved: q.doc.Moved, Later: later, LaterError: q.laterErr, Steers: steerViews(q.doc.Steers), PastedOut: q.doc.PastedOut, Notice: q.doc.Notice, Sent: slices.Clone(q.doc.Sent), SentOffsets: maps.Clone(q.doc.SentOffsets)}
	v.Ended = t.ended()
	i, hold := h.nextAutomatic(q, t)
	switch {
	case i < 0 && hold == "" && pendingCount(items) == 0:
	case i < 0 && hold == "":
		v.Hold = parkedHold
		if u := slices.IndexFunc(items, func(it queueItem) bool { return it.DeliveryUnknown != "" }); u >= 0 {
			v.Hold = unknownDeliveryHold(items[u])
		} else if slices.ContainsFunc(items, queueItem.detached) {
			v.Hold = detachedQueueHold
		}
	case q.switchingModel:
		v.Hold = modelSwitchHold
	case t.hold != "":
		v.Hold = t.hold
	case q.starting:
		v.Hold = startingHold
	case q.heldNow():
		v.Hold = heldAfterInterrupt
	case hold != "":
		v.Hold = hold
	default:
		v.Hold = autoHold(t, q.doc, time.Now())
		if v.Hold == "" && t.info.ID != "" && !noHooks(t.engine) && h.s.dialogOnScreenContext(ctx, t.info.ID, t.engine) {
			v.Hold = "Agent 在等你确认（画面上有对话框），处理后送达"
		}
		if v.Hold == "" && !q.interrupting && !pasteAppendsDraft(items[i]) {
			v.Hold = h.draftHoldWithRepaint(ctx, t, false)
		}
		if v.Hold == "" {
			v.Hold = v.Notice
		}
	}
	return cloneQueueView(v)
}

// pasteAppendsDraft reports whether a paste-only queue item is meant to append
// into an active terminal draft (paste-image, dropped files, or target-bound
// paste-only items) rather than waiting for the user's draft to clear.
func pasteAppendsDraft(it queueItem) bool {
	return !it.Submit && (it.Target != nil || it.Source == "paste-image" || it.Source == "drop")
}

// hasLivePaste reports whether a non-accepted paste-only item is currently
// queued ahead of a new attachment paste, keeping multiple pastes FIFO.
func hasLivePaste(items []queueItem) bool {
	return slices.ContainsFunc(items, func(it queueItem) bool {
		return !it.Submit && (!it.Parked || it.Native != nil) && !it.nativeAccepted()
	})
}

// nextLive is the index of the first queued message that may be sent on its
// own (not parked), -1 for none.
func nextLive(items []queueItem) int {
	return slices.IndexFunc(items, func(it queueItem) bool { return (!it.Parked || it.Native != nil) && !it.nativeAccepted() })
}

// releaseHold ends a 「打断」 hold for the user's own next step. When the
// conversation has changed since (/clear, another session resumed in the
// CLI), the messages held then are parked: they were meant for the old one
// (BG68-01). q is locked.
func (q *runQueue) releaseHold(t target, clearing bool) {
	if !q.heldNow() || q.doc.HeldAt != t.releaseHoldAt {
		return
	}
	if clearing || (q.doc.HeldSession != "" && t.session != "" && t.session != q.doc.HeldSession) {
		items := slices.Clone(q.doc.Items)
		for i := range items {
			if items[i].Native == nil && items[i].Pasted == nil && !items[i].Created.After(q.doc.HeldAt) {
				items[i].Parked = true
			}
		}
		q.doc.Items = items
	}
	q.doc.HeldAt, q.doc.HeldSession = time.Time{}, ""
}

// DeliverOptions are the options of Server.Deliver.
type DeliverOptions struct {
	// ID is a stable in-process delivery identity. Retrying returns the same
	// queued or already-sent item under the queue lock. HTTP binds it durably
	// to the validated attempt header; a request body never chooses this ID.
	ID              string
	attempt         *queueAttemptMetadata
	legacyAttemptID string
	// MaxPending bounds Agent-originated additions under the queue lock.
	MaxPending int
	Images     []string // native image paths pasted separately before Text
	Submit     bool     // press Enter after the paste (a complete instruction)
	Source     string   // label shown in the queue: reference, note, drop, fork, composer…
	// When is "auto" (default: deliver now unless the Agent is working or
	// messages are already queued, else queue), "queue" (always queue),
	// "now" (write at once, even while it works), "steer" (Claude Code and
	// Codex: write while it works, else queue — 「插话」, queue_steer.go) or
	// "interrupt" (stop the running turn with the CLI's interrupt key, then
	// write as "now" — 「打断并发送」).
	When string
	// User marks a message the user sent (the HTTP queue API: the page and
	// its composer, references, notes). Only such a message releases a queue
	// held by 「打断」; in-process automatic deliveries (SCM/CI failure
	// reports, fork handoffs) leave User false and just join the queue.
	User bool
	// NotBefore schedules the message (「稍后发送」, FT23-02): it waits
	// until then and joins the queue; When does not apply.
	NotBefore time.Time
	// Readonly (「只讨论」, FT172-01) puts handoff.DiscussPrefix in front:
	// the Agent is asked to answer only. Words, not a permission.
	Readonly bool
	// Origin is kept on an automation message (FT126-04).
	Origin *QueueOrigin
	// Target binds deferred automatic input to its creating conversation.
	Target      *terminalAgentIdentity
	bindCurrent bool // bind HTTP input at enqueue, validating an explicit target
	// UserFirst (loomd's own 「续跑」) writes nothing while the user's own
	// messages go first (AG-04, userFirst): the check runs under the run's
	// queue lock right before the write and fails with errUserFirst.
	UserFirst bool
	// RefuseWorking is for synchronous /model. It checks activity before
	// writing and keeps a confirmed paste as a draft if Enter is canceled.
	RefuseWorking bool
	// CheckDraft runs draftHold under lockSubmit even when When:"now" so
	// immediate slash commands like /model never append onto an unsent draft.
	CheckDraft bool
	// KeepHold prevents User:true from releasing a HeldAt interrupt hold so
	// out-of-band commands like /model do not unblock held queued messages.
	KeepHold    bool
	modelSwitch *modelSwitchTarget // source of the synchronous /model command
}

// DeliverResult says what Deliver did.
type DeliverResult struct {
	submittedAt time.Time  // PTY Enter receipt for a synchronous CLI command
	Delivered   bool       `json:"delivered"`
	Item        *queueItem `json:"item,omitempty"`
	Queue       queueView  `json:"queue"`
	// Steered: a 「插话」 went into the working CLI; Note says why one was
	// queued instead. Pasted: the text is in the CLI's input box without its
	// Enter (errPasted).
	Steered bool   `json:"steered,omitempty"`
	Pasted  bool   `json:"pasted,omitempty"`
	Note    string `json:"note,omitempty"`
	// Bind /model confirmation to the terminal that received the command.
	terminalID string
}

// isInteractiveChatSource reports whether source is an interactive chat UI
// client ("chat" on desktop/web or "ios" on mobile, consistent with
// automaticPageHold in queue_pty.go).
func isInteractiveChatSource(source string) bool {
	return source == "chat" || source == "ios"
}

// Deduplicate before any input or hold change. q is locked.
func (h *queueHub) checkDeliverLocked(ctx context.Context, run string, q *runQueue, t target, opt DeliverOptions) (DeliverResult, bool, error) {
	if res, found, err := q.lookupDelivery(opt); found || err != nil {
		if found {
			res.Queue = h.viewContext(ctx, run, q, t)
		}
		return res, found, err
	}
	if q.switchingModel {
		return DeliverResult{}, false, markNotSent(errHeld{modelSwitchHold})
	}
	if !opt.NotBefore.IsZero() {
		if err := checkNotBefore(opt.NotBefore, time.Now()); err != nil {
			return DeliverResult{}, false, markNotSent(err)
		}
	}
	if err := q.queueAttemptRoom(opt.attempt); err != nil {
		return DeliverResult{}, false, err
	}
	if opt.MaxPending > 0 && pendingCount(q.doc.Items)+len(q.later)+h.s.wakes.conditionCount(run) >= opt.MaxPending {
		return DeliverResult{}, false, markNotSent(invalid("Agent 待发消息最多 %d 条，请先取消或等待送达", opt.MaxPending))
	}
	return DeliverResult{}, false, nil
}

// Deliver is the one entry point for writing a message into an Agent's
// terminal (also for in-process callers such as the fork feature). text is
// cleaned and pasted as one bracketed paste.
func (s *Server) Deliver(run, text string, opt DeliverOptions) (DeliverResult, error) {
	return s.deliverContext(context.Background(), run, text, opt)
}

// The request owns pre-delivery waits. Queued items never retain its context.
func (s *Server) deliverContext(ctx context.Context, run, text string, opt DeliverOptions) (DeliverResult, error) {
	h := s.queue
	images, err := checkQueueImages(opt.Images)
	if err != nil {
		return DeliverResult{}, markNotSent(err)
	}
	if opt.Readonly {
		text = handoff.DiscussPrefix + text
	}
	text, err = checkQueueTextFor(text, len(images) > 0)
	if err != nil {
		return DeliverResult{}, markNotSent(err)
	}
	if err := checkSource(opt.Source); err != nil {
		return DeliverResult{}, markNotSent(err)
	}
	switch opt.When {
	case "":
		opt.When = "auto"
	case "auto", "queue", "now", "interrupt":
	case "steer":
		if err := steerable(run); err != nil {
			return DeliverResult{}, markNotSent(err)
		}
	default:
		return DeliverResult{}, markNotSent(invalid("when 只能是 auto、queue、now、steer 或 interrupt"))
	}

	q, err := h.getContext(ctx, run)
	if err != nil {
		return DeliverResult{}, markNotSent(err)
	}
	defer h.releaseContext(ctx, run, q)

	it := queueItem{ID: opt.ID, Text: text, Images: images, Submit: opt.Submit, Source: opt.Source, Origin: opt.Origin, Target: opt.Target, attempt: opt.attempt, Created: time.Now().UTC(), NotBefore: opt.NotBefore.UTC()}
	if it.ID == "" {
		it.ID = queueID()
	}
	if opt.bindCurrent || it.Target != nil && it.Source != debateSource {
		m, err := s.agents.manifestContext(ctx, run)
		if err != nil {
			return DeliverResult{}, markNotSent(err)
		}
		origin, binding := managedBinding(m)
		if it.Target == nil || it.Target.Matches(origin) {
			// A scheduled self-wake for an ended run may have no native
			// identity. Keep that constraint so no later session inherits it.
			it.Target = &origin
			it.targetHome = providers.SessionDir(providers.RunSessionHomeFor(m, binding))
		} else if opt.bindCurrent {
			return DeliverResult{}, markNotSent(errWakeOrigin)
		}
	}

	terms, err := s.queueTerminals(ctx)
	if err != nil {
		return DeliverResult{}, markNotSent(err)
	}
	if opt.RefuseWorking && s.agents != nil {
		s.agents.refreshRevContext(ctx, run)
	}
	t, err := h.targetOfContext(ctx, run, terms)
	if err != nil && opt.NotBefore.IsZero() {
		if errors.Is(err, errNoAgent) {
			if _, merr := s.agents.manifestContext(ctx, run); merr == nil {
				return DeliverResult{}, markNotSent(withCode(err, "terminal_exited"))
			}
		}
		return DeliverResult{}, markNotSent(err)
	}
	if err := q.mu.LockContext(ctx); err != nil {
		return DeliverResult{}, markNotSent(err)
	}
	if res, found, err := h.checkDeliverLocked(ctx, run, q, t, opt); found || err != nil {
		q.mu.Unlock()
		return res, err
	}
	if !opt.NotBefore.IsZero() {
		// Scheduled items survive terminal closure and move on resume.
		if err := q.schedule(run, it); err != nil {
			q.mu.Unlock()
			return DeliverResult{}, err
		}
		res := DeliverResult{Item: &it, Queue: h.viewContext(ctx, run, q, t)}
		q.mu.Unlock()
		h.changed(run, terms)
		return res, nil
	}
	h.maybeClearTimedOutStartingContext(ctx, q, t)
	interrupt := opt.When == "interrupt"
	if interrupt {
		opt.When = "now"
	}
	interrupted, queueChanged := false, false
	if opt.User && !opt.KeepHold {
		t.releaseHoldAt = q.doc.HeldAt
	}
	res, err := func() (DeliverResult, error) {
		if err := ctx.Err(); err != nil {
			return DeliverResult{}, markNotSent(err)
		}
		// An idle Agent gets the message at once. Anything autoHold guards
		// (working, waiting on a question, error, a just-sent message the CLI
		// has not picked up yet) goes to the queue instead; writing a paste
		// plus Enter into a question prompt could answer it. "now" is the
		// user's explicit override of the working checks, never of t.hold
		// or of a question waiting on the user (nowHold).
		// loomd's own 「续跑」 never goes into a run 「打断」 stopped, however
		// late the 「打断」 came (BG411-01): checked here, under the lock the
		// write holds.
		if opt.UserFirst {
			if q.heldNow() {
				return DeliverResult{}, markNotSent(errInterruptHeld{})
			}
			if why := userFirst(q, t, time.Now()); why != "" {
				return DeliverResult{}, markNotSent(errUserFirst{why})
			}
		}
		if opt.When == "now" || opt.When == "steer" {
			if why := q.nativeUnknownHold(); why != "" {
				return DeliverResult{}, markNotSent(errHeld{why})
			}
		}
		if opt.When == "now" {
			if err := nowHoldErr(t); err != nil {
				return DeliverResult{}, markNotSent(err)
			}
			if q.starting {
				return DeliverResult{}, markNotSent(errHeld{startingHold})
			}
			if q.pastedHead() != nil {
				return DeliverResult{}, markNotSent(errHeld{pastedHold})
			}
			if q.interrupting {
				return DeliverResult{}, markNotSent(errHeld{"「打断并发送」还在进行，稍后再试"})
			}
			if opt.RefuseWorking {
				// An unacknowledged /model may already be in the input box.
				for _, pending := range q.doc.Items {
					if pending.Source == opt.Source && pending.DeliveryUnknown != "" {
						return DeliverResult{}, markNotSent(errHeld{unknownDeliveryHold(pending)})
					}
				}
				if t.view.State == state.Working || justSubmitted(q.doc, t, time.Now()) {
					return DeliverResult{}, markNotSent(errHeld{"Agent 正在运行，等这一轮结束后再切换模型"})
				}
			}
			if interrupt {
				t, interrupted, err = h.interrupt(ctx, q, terms, t, it)
				if err != nil {
					return DeliverResult{}, err
				}
				if interrupted {
					// Esc started the transaction. Only this claim may finish it.
					i := indexOf(q.doc.Items, it.ID)
					if i < 0 || q.doc.Items[i].DeliveryUnknown == "" {
						return DeliverResult{}, errQueueChanged
					}
					ctx = context.Background()
				}
			}
		}
		// An unanswered native async Codex question has no dialog, but that fact
		// alone never authorises a terminal write. Only the user's ordinary Chat
		// auto-send enters this scoped path, with no pending or due scheduled
		// delivery to jump (a future scheduled message waits for its own time
		// and does not block immediate Chat). It goes to Codex's native queue so
		// the CLI owns delivery timing; if native queueing is unavailable it
		// remains in Argo's queue.
		asyncChat := false
		if opt.When == "auto" && opt.User && isInteractiveChatSource(opt.Source) && opt.Submit && len(it.Images) == 0 &&
			!providers.CodexSlashCommand(it.Text) && t.engine == "codex" && t.view.State == state.Waiting &&
			t.asyncAskOnly && t.hold == "" && !q.starting && !q.interrupting && !q.switchingModel &&
			pendingCount(q.doc.Items) == 0 && q.nativeUnknownHold() == "" {
			now := time.Now()
			if q.laterDue(now) {
				if promoted, perr := h.promoteDue(run, q, now); perr != nil {
					log.Printf("queue %s: scheduled messages: %v", run, perr)
				} else if promoted > 0 {
					queueChanged = true
				}
			}
			asyncChat = pendingCount(q.doc.Items) == 0 && !q.laterDue(now)
		}
		note := ""
		if opt.When == "steer" {
			if t.hold != "" {
				return DeliverResult{}, markNotSent(holdErr(t, t.hold+"，没有写入"))
			}
			hold := steerHold(run, q, t, time.Now())
			if hold == "" {
				hold = h.waitSteerDraft(ctx, t)
			}
			if hold == "" {
				return h.deliverPTY(ctx, q, t, it, opt)
			}
			// Not into a question, an error or a user draft: the message waits like any other.
			note = "没有插话：" + hold + "，已排队"
			opt.When = "queue"
		}
		// AG-11: a paste without Enter (a reference copied from the editor, a
		// dropped file) goes in at once while the Agent works: the CLI's input
		// box takes it without submitting, so it is there before the question
		// the user types next instead of arriving after that turn. A waiting
		// question or an error still queues it (autoHold), and so do messages
		// already queued: the paste then keeps its place behind them.
		// For a recognised no-hook CLI (Gemini CLI), paste-only can also append
		// directly into an open input box holding a user draft (while dialogs
		// and running turns still hold it via ComposerInputOpen).
		now := time.Now()
		pasteWhileWorking := opt.When == "auto" && !opt.Submit && !q.starting && !q.interrupting && t.hold == "" && t.view.State == state.Working && nextLive(q.doc.Items) < 0 && dialogsVisible(run)
		pasteNoHookReady := opt.When == "auto" && !opt.Submit && !q.starting && !q.interrupting && noHooks(t.engine) && t.prompt != "" && t.hold == "" && q.doc.HeldAt.IsZero() && (t.view.State == state.Done || t.view.State == state.Working) && nextLive(q.doc.Items) < 0 && !justSubmitted(q.doc, t, now) && h.promptWaitFor(ctx, t, false, true) == ""
		pasteAttachment := false
		if opt.When == "auto" && !opt.Submit && opt.User && (opt.Source == "paste-image" || opt.Source == "drop") && t.hold == "" && !q.starting && !q.interrupting && q.doc.HeldAt.IsZero() && q.pastedHead() == nil && q.nativeUnknownHold() == "" && !hasLivePaste(q.doc.Items) {
			if noHooks(t.engine) {
				pasteAttachment = t.prompt != "" && t.view.State != state.Waiting && !justSubmitted(q.doc, t, now) && h.promptWaitFor(ctx, t, false, true) == ""
			} else {
				switch t.view.State {
				case state.Done, state.Error:
					pasteAttachment = true
				case state.Working:
					pasteAttachment = dialogsVisible(run) || h.codexInputBoxOpen(ctx, t)
				}
			}
		}
		deadHold := t.hold != "" && !(t.awaitingViewer && t.info.Alive)
		resumeFromError := opt.When == "auto" && opt.User && isInteractiveChatSource(opt.Source) && opt.Submit &&
			nextLive(q.doc.Items) < 0 && !q.starting && !q.interrupting && q.doc.HeldAt.IsZero() &&
			q.pastedHead() == nil && q.nativeUnknownHold() == "" && t.hold == "" && t.wait == "" &&
			!justSubmitted(q.doc, t, now) && t.view.State == state.Error && h.errorChatPromptIdle(ctx, t)
		direct := opt.When == "now" || pasteWhileWorking || pasteNoHookReady || pasteAttachment || resumeFromError ||
			(opt.When == "auto" && opt.User && isInteractiveChatSource(opt.Source) && deadHold) ||
			(opt.When == "auto" && nextLive(q.doc.Items) < 0 && (deadHold || (!q.starting && !q.interrupting && autoHold(t, q.doc, now) == "")))
		if !opt.User && opt.When != "now" && h.automaticPageHold(t, it) != "" {
			direct = false
		}
		if opt.UserFirst {
			if why := s.pageDraftHold(t.info.ID); why != "" {
				return DeliverResult{}, markNotSent(errHeld{managedAutomaticInputUnavailable})
			}
		}
		if direct || asyncChat {
			if t.hold != "" {
				return DeliverResult{}, markNotSent(holdErr(t, t.hold+"，没有写入"))
			}
			handled, changed, nativeErr := h.nativeDeliverMode(ctx, run, q, t, it, asyncChat)
			queueChanged = queueChanged || changed
			if nativeErr != nil {
				return DeliverResult{}, nativeErr
			}
			if handled {
				row := queueSessionItem(q.doc.Items[indexOf(q.doc.Items, it.ID)])
				return row.attemptResult(h.viewContext(ctx, run, q, t), ""), nil
			}
			if !asyncChat { // a pending question rules out PTY fallback
				return h.deliverPTY(ctx, q, t, it, opt)
			}
		}
		if note == "" && opt.When == "auto" && t.awaitingViewer && t.info.Alive {
			note = t.hold
		}
		return h.enqueue(ctx, run, q, t, it, note)
	}()
	if interrupted && err != nil {
		err = markMaybeSent(err)
	}
	changed := queueChanged || !t.releaseHoldAt.IsZero() && !q.heldNow() || indexOf(q.doc.Items, it.ID) >= 0
	q.mu.Unlock()
	if changed {
		defer h.changed(run, terms)
	}
	if err != nil || res.Delivered || ctx.Err() != nil {
		return res, err
	}
	// An explicit queue or idle steer may drain before this call returns.
	_, _ = h.deliverReadyContext(ctx, run, terms)
	if q.mu.LockContext(ctx) != nil {
		return res, nil
	}
	defer q.mu.Unlock()
	opt.ID = it.ID
	if current, found, err := q.lookupDelivery(opt); err != nil {
		return res, err
	} else if found {
		// Native acceptance still queues the prompt. Preserve why a
		// requested steer was deferred, unless the handoff is uncertain.
		if current.Note == "" && !current.Delivered && current.Item != nil && !current.Item.Parked &&
			(current.Item.Native == nil || current.Item.nativeAccepted()) {
			current.Note = res.Note
		}
		res = current
	}
	res.Queue = h.viewContext(ctx, run, q, t)
	return res, nil
}

// enqueue appends it to run's queue; q is locked. note says why it was not
// written now ("" for an ordinary queued message).
func (h *queueHub) enqueue(ctx context.Context, run string, q *runQueue, t target, it queueItem, note string) (DeliverResult, error) {
	if err := ctx.Err(); err != nil {
		return DeliverResult{}, markNotSent(err)
	}
	before := q.doc
	q.releaseHold(t, it.clearsSession(t.engine))
	if err := q.appendItem(run, it); err != nil {
		q.doc = before
		return DeliverResult{}, err
	}
	return DeliverResult{Item: &it, Queue: h.viewContext(ctx, run, q, t), Note: note}, nil
}

var errQueueFull = invalid("排队消息已满（%d 条），先发送或撤回一些", queueMaxItems)

// appendItem persists the tail of a locked queue, including before a target exists.
func (q *runQueue) appendItem(run string, it queueItem) error {
	beforeItems := slices.Clone(q.doc.Items)
	beforeHidden := slices.Clone(q.hidden)
	q.makeRoomFromNativeAccepted(queueMaxItems - 1)
	if len(q.doc.Items) >= queueMaxItems {
		q.doc.Items = beforeItems
		q.hidden = beforeHidden
		return markNotSent(errQueueFull)
	}
	q.doc.Items = append(q.doc.Items, it)
	if err := q.save(run); err != nil {
		q.doc.Items = beforeItems
		q.hidden = beforeHidden
		return err
	}
	return nil
}

// interruptWait bounds how long 「打断并发送」 waits for the CLI to stop.
var interruptWait = 5 * time.Second

// interruptKey is the key that stops a running turn of engine (AG-06).
// Measured on the installed CLIs in a private PTY against a loopback model
// that holds its reply open (composer report, AG-06): Esc stops the turn of
// Claude Code 2.1.289 (its request is dropped within ~0.1 s) and of Codex
// 0.163 (~1 s, 「Conversation interrupted」); both keep running and take the
// next pasted message as a new turn. Ctrl+C stops both too, but on an idle
// prompt it arms (Claude) or performs (Codex) quitting, so it is not used.
// Other CLIs were not measured: no key.
func interruptKey(engine string) string {
	switch engine {
	case "claude", "codex":
		return "\x1b"
	}
	return ""
}

// Esc starts the interrupt-and-send request. Record its ID before the
// key can reach the CLI, then let readers observe the claim while we wait.
// The caller holds q.mu on entry and return.
func (h *queueHub) interrupt(ctx context.Context, q *runQueue, terms map[string]ptyd.Info, t target, it queueItem) (target, bool, error) {
	key := interruptKey(t.engine)
	if key == "" {
		return t, false, markNotSent(invalid("这个 CLI 不支持「打断并发送」，可以用「插话」或排队"))
	}
	if t.view.State != state.Working {
		return t, false, nil
	}
	mark := pastedMarkOf(t)
	unlock, err := h.s.lockSubmitContext(ctx, t.info.ID)
	if err != nil {
		return t, false, markNotSent(err)
	}
	if h.s.composerIdleContext(ctx, t.info.ID, t.manifest.Profile) {
		unlock()
		return t, false, nil
	}
	queued, err := q.claimPTY(t.run, it)
	if err != nil {
		unlock()
		return t, false, markNotSent(err)
	}
	err = queueWriteAgentInput(h.s, ctx, t.info, []byte(key), true, func() error {
		if h.s.composerIdleContext(ctx, t.info.ID, t.manifest.Profile) {
			return errHeld{"Agent 已回到空的输入框，没有发送打断键"}
		}
		if perm, dialog := h.screenDialogBlockContext(ctx, t, true, false); perm || dialog {
			return errDialog
		}
		if err := h.checkPTYOrigin(q, t, it, mark, false); err != nil {
			return err
		}
		return h.s.writeUnlessWaiting(ctx, t.run, t.info.ID, t.info.InputAt, errHeld{waitingRefusal}, mark.checkInterruptTurn)
	})
	unlock()
	if err != nil {
		if uncertainInput(err) {
			return t, true, err
		}
		if undo := q.refusePTY(t.run, it, queued); undo != nil {
			return t, false, markMaybeSent(errors.Join(err, undo))
		}
		return t, false, markNotSent(err)
	}
	q.interrupting = true
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		q.interrupting = false
	}()
	deadline := time.Now().Add(interruptWait)
	for !h.s.composerIdle(t.info.ID, t.manifest.Profile) {
		if time.Now().After(deadline) {
			return t, true, errHeld{"已发送打断键，但 Agent 没有回到空的输入框（Claude Code 会把还没开始回答的提示放回输入框），消息没有发送，请看一下终端"}
		}
		time.Sleep(50 * time.Millisecond)
	}
	fresh, err := h.targetOf(t.run, terms)
	if err != nil {
		return t, true, err
	}
	fresh.interruptOrigin, fresh.releaseHoldAt = mark, t.releaseHoldAt
	return fresh, true, nowHoldErr(fresh)
}
