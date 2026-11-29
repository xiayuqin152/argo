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
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"loom/internal/agent/handoff"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/codexqueue"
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
	Submit  bool      `json:"submit"`           // press Enter after the paste
	Source  string    `json:"source,omitempty"` // reference | note | drop | fork | composer | …
	Created time.Time `json:"created"`
	Updated time.Time `json:"updated,omitzero"`
	// Parked: queued before 「打断」 for a conversation that has been
	// cleared since (/clear): it is never sent on its own, only by 「立即发送」
	// (BG68-01).
	Parked bool `json:"parked,omitempty"`
	// NotBefore is when a scheduled message (queue_later.go) may go.
	NotBefore time.Time `json:"not_before,omitzero"`
	// Origin: which Argo switch sent a Source "automation" message and why
	// (FT126-04). Set only in-process, never from a request body.
	Origin *QueueOrigin `json:"origin,omitempty"`
	// Pasted: the text is in the CLI's input box but a permission dialog
	// held its Enter back (errPasted, BG129-01); the message stays first.
	Pasted *pastedMark `json:"pasted,omitempty"`
	// Target is server-owned; constrained items persist only in queue-session.json.
	Target *terminalAgentIdentity `json:"target,omitempty"`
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
	At     time.Time `json:"at"`
	Engine string    `json:"engine,omitempty"`
	Path   string    `json:"path,omitempty"`
	Offset int64     `json:"offset,omitempty"`
	// Placeholder is the "[Pasted text #N +M lines]" Claude Code folded this
	// paste into, read the first time the box showed it (the dialog that held
	// the Enter covers it at paste time): another paste of as many lines gets
	// another number (BG244-02).
	Placeholder string `json:"placeholder,omitempty"`
}

type queueDoc struct {
	Items []queueItem `json:"items"`
	// SubmittedAt is when the last message with Enter went in, SubmittedRev
	// the run's revision just before it.
	SubmittedAt  time.Time `json:"submitted_at,omitzero"`
	SubmittedRev string    `json:"submitted_rev,omitempty"`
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
	// PastedOut: a pasted message the user sent from the terminal (BG200-02).
	PastedOut *pastedOut `json:"pasted_out,omitempty"`
	// Notice is an actionable delivery refusal or a paste Loom did not submit
	// (BG14-01: a dialog of a CLI without hooks took the screen before its
	// Enter); cleared by the next complete write.
	Notice string `json:"notice,omitempty"`
}

const sentKeep = 32

// pastedHold is why nothing goes in behind a pasted message: the next paste
// would join the text waiting in the CLI's input box (BG129-01).
const pastedHold = "第一条已粘进 Agent 的输入框，但终端里弹出了权限框，没有按回车：回答权限框后点「发送（回车）」，或在终端里清掉输入框后撤回它；在这之前后面的消息不送达"

// keepPasted puts a message whose text is now in the CLI's input box
// (errPasted) first in the queue, marked pasted: it is not sent, and nothing
// is written behind it until the user sends or withdraws it; q is locked.
func (q *runQueue) keepPasted(run string, it queueItem, mark *pastedMark) error {
	if i := indexOf(q.doc.Items, it.ID); i >= 0 {
		q.doc.Items = append(append([]queueItem{}, q.doc.Items[:i]...), q.doc.Items[i+1:]...)
	}
	it.Pasted = mark
	q.doc.Items = append([]queueItem{it}, q.doc.Items...)
	if err := q.save(run); err != nil {
		q.markUnknown(it, err)
		return errors.Join(errAgentInputUnknown, err)
	}
	log.Printf("queue %s: %s", run, errPasted.msg)
	return nil
}

// pastedHead is the first message (parked ones aside) when its text waits in the CLI's input
// box (nil otherwise); q is locked.
func (q *runQueue) pastedHead() *queueItem {
	if i := nextLive(q.doc.Items); i >= 0 && q.doc.Items[i].Pasted != nil {
		return &q.doc.Items[i]
	}
	return nil
}

// pastedSent reports that the pasted head left the input box for the model:
// the user pressed Enter in the terminal, and the transcript shows the text —
// or, edited there first (BG200-02), any message the user typed after the
// paste: whatever went out took the box's content with it. edited says it
// was not the text as queued. The mark reads on from where it last looked;
// q is locked.
func (q *runQueue) pastedSent(run string) (sent, edited bool) {
	it := q.pastedHead()
	if it == nil || it.Pasted.Path == "" {
		return false, false
	}
	m := it.Pasted
	seen, next, err := providers.SawPrompt(m.Engine, m.Path, m.Offset, it.Text)
	if err == nil && !seen {
		seen, _, err = providers.SawAnyPrompt(m.Engine, m.Path, m.Offset)
		edited = seen
	}
	if err != nil {
		log.Printf("queue %s: pasted message transcript: %v", run, err)
		return false, false
	}
	m.Offset = next
	return seen, edited
}

// pastedOut records that the pasted head went out from the terminal, for
// the queue view; q is locked.
func (q *runQueue) pastedOut(run string, it queueItem, edited bool) error {
	q.doc.PastedOut = &pastedOut{ID: it.ID, Text: it.Text, At: time.Now().UTC(), Edited: edited}
	return q.completePTY(run, it, true, "")
}

// pastedOut is the last pasted message the user sent from the terminal.
type pastedOut struct {
	ID     string    `json:"id"`
	Text   string    `json:"text"`
	At     time.Time `json:"at"`
	Edited bool      `json:"edited,omitempty"` // changed in the box first
}

// pastedMarkOf is where t's transcript ends now, for a message about to be
// pasted.
func pastedMarkOf(t target) *pastedMark {
	mark := &pastedMark{At: time.Now().UTC(), Engine: t.engine}
	if m, err := store.Manifest(t.run); err == nil {
		mark.Path = providers.RunTranscript(m)
		if st, err := os.Stat(mark.Path); err == nil {
			mark.Offset = st.Size()
		}
	}
	return mark
}

// markSent records that the queued message id went out; q is locked.
func (q *runQueue) markSent(id string) {
	q.doc.Sent = append(q.doc.Sent, id)
	if n := len(q.doc.Sent); n > sentKeep {
		q.doc.Sent = q.doc.Sent[n-sentKeep:]
	}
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

// nativeFailed records a failed hand-off of it (which `codex queue` ran for:
// it may have queued the text, so the item stays and is not pasted).
func (q *runQueue) nativeFailed(run string, it queueItem, err error, now time.Time) queueItem {
	if errors.Is(err, codexqueue.ErrOutcomeUnknown) {
		it = q.markUnknown(it, err)
	}
	n := 1
	if f := q.doc.Native; f != nil && f.Item == it.ID {
		n = f.Count + 1
	}
	q.doc.Native = &nativeFailure{Item: it.ID, Error: err.Error(), Count: n, RetryAt: now.Add(nativeBackoff(n))}
	log.Printf("queue %s: native delivery failed (%d): %v", run, n, err)
	return it
}

func (q *runQueue) markUnknown(it queueItem, err error) queueItem {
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
}

type runQueue struct {
	mu     sync.Mutex // serializes changes and deliveries of the run
	users  int        // protected by queueHub.mu, includes callers waiting on mu
	loaded bool
	doc    queueDoc
	// interrupting is set (under mu) while an 「打断并发送」 waits for the
	// Agent to stop: nothing else may be written into that gap.
	interrupting bool
	// starting is set (in memory) while a resumed run that took over another
	// run's messages waits for its CLI to come up (FT16-02).
	starting bool
	// switchingModel claims an idle restart without holding mu across restore,
	// which itself initializes this queue for protected viewer startup.
	switchingModel bool
	// later are the scheduled messages (queue_later.go); laterErr is set when
	// their file cannot be used.
	later          []queueItem
	laterErr       string
	hidden         []sessionQueueItem // bounded native anti-replay outcomes, never visible history
	sessionPending bool               // persisted constrained entries need updating/clearing
}

type queueHub struct {
	s      *Server
	mu     sync.Mutex
	runs   map[string]*runQueue
	kickCh chan string
	stop   chan struct{}
	untext func()
}

func newQueueHub(s *Server) *queueHub {
	h := &queueHub{s: s, runs: map[string]*runQueue{}, kickCh: make(chan string, 64), stop: make(chan struct{})}
	unlock := statefile.LockText(sessionQueueState.Name, h.lockSessionText)
	unreload := statefile.OnTextRewritten(h.reloadSessionQueues)
	h.untext = func() { unreload(); unlock() }
	return h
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

// Mutex waits remain synchronous. Check again after acquiring the lock so a
// canceled history read does not load a cold queue or continue to other runs.
func (h *queueHub) getContext(ctx context.Context, run string) (*runQueue, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, err := store.Manifest(run); err != nil {
		return nil, errNoAgent
	}
	h.mu.Lock()
	q := h.runs[run]
	if q == nil {
		q = &runQueue{}
		h.runs[run] = q
	}
	q.users++
	h.mu.Unlock()
	q.mu.Lock()
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		h.release(run, q)
		return nil, err
	}
	if !q.loaded {
		if err := q.load(run); err != nil {
			q.mu.Unlock()
			h.release(run, q)
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		h.release(run, q)
		return nil, err
	}
	q.mu.Unlock()
	return q, nil
}

// release returns a caller's reference. Empty, unused queues need no cache;
// a submitted turn's cooldown stays cached until the terminal is removed.
func (h *queueHub) release(run string, q *runQueue) {
	q.mu.Lock()
	defer q.mu.Unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	q.users--
	if q.users == 0 && len(q.doc.Items) == 0 && len(q.later) == 0 && q.doc.SubmittedAt.IsZero() && !q.starting {
		delete(h.runs, run)
	}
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

// save persists q; q is locked.
func (q *runQueue) save(run string) error {
	if q.doc.Items == nil {
		q.doc.Items = []queueItem{}
	}
	doc := q.doc
	doc.Items = withoutSession(doc.Items)
	return q.saveSession(run, func() error { return store.Write(run, queueFileName, doc) })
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
	text = cleanQueueText(text)
	if strings.TrimSpace(text) == "" {
		return "", invalid("消息内容为空")
	}
	if len(text) > queueMaxText {
		return "", invalid("消息超过 256 KiB")
	}
	return text, nil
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

// target is where run's messages go right now.
type target struct {
	run  string
	info ptyd.Info
	view state.View
	rev  string // the run's revision (changes with every native record)
	// engine is the run's CLI engine; it picks the paste-to-Enter wait.
	engine string
	// hold is why nothing may be written at all ("" when writing is safe).
	hold string
	// session is the run's current native conversation and userAt its
	// latest genuine user prompt (native user turns, harness envelopes
	// such as slash commands excluded).
	session string
	userAt  time.Time
	// prompt is the recogniser of the CLI's input box (providers.ComposerKind)
	// for a CLI without hooks; "" for claude/codex, whose state is exact.
	prompt string
	// name is the CLI's display name, for the hints below.
	name string
	// wait is why a CLI without hooks may not be typed into right now: its
	// empty input box is not on screen (an approval dialog may be, and an
	// Enter there would answer it, BG14-01), or Loom cannot recognise it at
	// all. Messages keep waiting; an explicit 「立即发送」 is refused by write,
	// which looks again right before it types.
	wait string
}

// noHooks reports a CLI whose state comes from terminal signals only.
func noHooks(engine string) bool { return engine != "claude" && engine != "codex" }

// errNotAtPrompt is a write refused right before the paste: a CLI without
// hooks left its input box, or Claude Code / Codex shows a dialog. Nothing
// was written.
type errNotAtPrompt struct{ msg string }

func (e errNotAtPrompt) Error() string { return e.msg }

// errNoEnter is a paste whose Enter was not sent: the draft of a CLI without
// hooks was no longer in its input box, or a dialog took the screen of
// Claude Code / Codex.
type errNoEnter struct{ msg string }

func (e errNoEnter) Error() string { return e.msg }

// A dialog on the screen of Claude Code / Codex (D69, BG196-01): before the
// paste nothing is written (errNotAtPrompt), after it only the Enter is held
// back (errNoEnter).
const (
	dialogWait    = "Agent 正在等你确认或回答（画面上有对话框）"
	dialogNoEnter = "粘贴之后 Agent 弹出了对话框，回车没有发送；请在终端里查看"
)

// promptWait is why t's CLI (without hooks) may not be typed into now;
// settle as noHookWait's.
func (h *queueHub) promptWait(t target, settle bool) string {
	return h.s.noHookWait(t.prompt, t.name, t.info.ID, settle)
}

// targetOf finds run's live terminal and its state; terms is the
// agentTerminals listing.
func (h *queueHub) targetOf(run string, terms map[string]ptyd.Info) (target, error) {
	info, ok := terms[run]
	if !ok {
		return target{hold: "Agent 的终端已关闭"}, errNoAgent
	}
	t := target{run: run, info: info}
	if !info.Alive {
		t.hold = "Agent 的终端已退出"
		return t, nil
	}
	if info.AwaitingViewer {
		t.hold = "终端页面或 CLI 启动尚未确认，消息保留"
		return t, nil
	}
	v, err := h.s.agents.team(run, info.ID)
	if err != nil {
		return t, err
	}
	t.view, t.rev, t.engine, t.session = v.View, v.Revision, v.Engine, v.Session
	if n := len(v.UserTurns); n > 0 {
		t.userAt = v.UserTurns[n-1].At
	}
	if noHooks(t.engine) {
		e, err := h.s.agents.entry(run)
		if err != nil {
			return t, err
		}
		e.mu.Lock()
		p := e.manifest.Profile
		e.mu.Unlock()
		t.prompt, t.name = providers.ComposerKind(p), p.Name
		if t.name == "" {
			t.name = p.Command
		}
		t.wait = h.promptWait(t, false)
	}
	// The CLI exited (loomd _agent recorded it) while the PTY still lives for
	// a moment: nothing reads the input as a prompt any more. Not the
	// done(interrupted) mark, which a turn the user aborted (Esc in Codex)
	// also sets while the CLI keeps running and takes messages.
	var rt model.Runtime
	if err := store.Read(run, "runtime.json", &rt); err != nil && !errors.Is(err, os.ErrNotExist) {
		return t, err
	}
	if rt.Exited != nil {
		t.hold = "Agent 已退出"
	}
	return t, nil
}

// autoHold is why queued messages wait for this target ("" to deliver).
func autoHold(t target, doc queueDoc, now time.Time) string {
	if t.hold != "" {
		return t.hold
	}
	if !doc.HeldAt.IsZero() {
		return heldAfterInterrupt
	}
	if i := nextLive(doc.Items); i >= 0 && (doc.Items[i].Native != nil || doc.Items[i].DeliveryUnknown != "") {
		return unknownDeliveryHold(doc.Items[i])
	}
	if i := nextLive(doc.Items); i >= 0 && doc.Items[i].Pasted != nil {
		return pastedHold
	}
	if f := doc.headFailure(); f != nil {
		wait := "稍后"
		if d := f.RetryAt.Sub(now); d > 0 {
			wait = fmt.Sprintf("%d 秒后", int(d.Round(time.Second)/time.Second))
		}
		return fmt.Sprintf("交给 Codex 自带队列失败（%d 次）：%s；%s自动重试，可撤回，或「立即发送」改为粘贴进终端", f.Count, f.Error, wait)
	}
	switch t.view.State {
	case state.Working:
		return "Agent 正在工作，完成后按顺序送达"
	case state.Waiting:
		return "Agent 在等你回答，回答后它继续工作，完成后再送达"
	case state.Error:
		// A scheduled message (「额度重置后」 and the like) is the user's
		// decision made for exactly this moment: it goes out like 「续跑」.
		if i := nextLive(doc.Items); i < 0 || doc.Items[i].NotBefore.IsZero() {
			return "Agent 出错停下了，点「立即发送」或「续跑」"
		}
	}
	if t.wait != "" {
		return t.wait
	}
	if justSubmitted(doc, t, now) {
		return "上一条刚发出，等 Agent 处理完"
	}
	return ""
}

// justSubmitted reports that the last message with Enter has not been worked
// on yet: no state change after it, and no native record either (a turn
// shorter than the delivery loop's look goes done → done without a visible
// working).
func justSubmitted(doc queueDoc, t target, now time.Time) bool {
	return !doc.SubmittedAt.IsZero() && !t.view.StateStartedAt.After(doc.SubmittedAt) && t.rev == doc.SubmittedRev && now.Sub(doc.SubmittedAt) < queueSettle
}

// userFirst is why an automatic 「继续」 gives way to the user's own messages
// (AG-04): some are queued, one is being written right now (an 「打断并发送」
// in flight), or the last one with Enter went in and the Agent has not picked
// it up yet. "" lets the caller write. q is locked; the caller keeps it
// locked across its own write, so the queue cannot slip a message in between.
func userFirst(q *runQueue, t target, now time.Time) string {
	switch {
	case nextLive(q.doc.Items) >= 0:
		return "有排队消息，先送排队"
	case pendingCount(q.doc.Items) > 0:
		return parkedContinue
	case q.interrupting, justSubmitted(q.doc, t, now):
		return "刚送出你的消息，等 Agent 处理"
	}
	return ""
}

// dialogsVisible reports that every dialog the run's CLI can put in front of
// its input box reaches Loom as a waiting state, so "working" really means
// the input box takes a paste (AG-11). Claude Code reports its permission
// prompts through hooks; Codex only when it runs without approval dialogs
// (its approvals never reach Loom, and a paste on one is lost: BG29-01);
// other CLIs are not modelled and keep queueing.
func dialogsVisible(run string) bool {
	m, err := store.Manifest(run)
	if err != nil {
		return false
	}
	switch m.Profile.Engine {
	case "claude":
		return true
	case "codex":
		return providers.ApprovalsBypassed(m)
	}
	return false
}

// draftHold is why an automatic paste must wait although the Agent is idle
// (CMP-Q): the CLI's own input box holds text the user typed and has not
// sent, and a paste plus Enter would submit it together with the message.
// Only positive evidence holds (providers.ComposerDraft knows Claude Code's
// and Codex's prompt): another CLI, a screen loomd cannot read (an older
// ptyd) or one without a recognised prompt keeps the old behaviour rather
// than holding the queue forever. The loop looks again every QueueEvery, so
// the message goes out once the draft is sent or cleared.
func (h *queueHub) draftHold(t target) string {
	if t.engine != "claude" && t.engine != "codex" {
		return ""
	}
	screen, err := resumeScreen(h.s, t.info.ID)
	if err != nil || !providers.ComposerDraft(t.engine, screen.Lines, screen.CursorX, screen.CursorY) {
		return ""
	}
	return "终端输入框里有你还没发出的内容；发出或清空后再自动送达"
}

// nativeHold is why a submitted message may not be handed to the Agent's own
// queue right now ("" when it may). Working is allowed — native Codex queueing
// exists for exactly that case — but a question the user has to answer and an
// errored turn are not: a message delivered there could answer the prompt.
func nativeHold(t target) string {
	if t.hold != "" {
		return t.hold
	}
	switch t.view.State {
	case state.Waiting:
		return "Agent 在等你回答，回答后它继续工作，完成后再送达"
	case state.Error:
		return "Agent 出错停下了，点「立即发送」或「续跑」"
	}
	return ""
}

// submitted records that a complete instruction went out, so a following
// paste-only message waits until the Agent has worked on this one.
func (q *runQueue) submitted(t target) {
	q.doc.SubmittedAt, q.doc.SubmittedRev = time.Now(), t.rev
	q.doc.Notice = ""
}

// errDialog refuses a write while Claude shows a permission dialog
// (BG86-01): an Enter there picks the highlighted option (often "Yes").
var errDialog = errHeld{"终端里有权限框还没回答（画面上有对话框）：请先在终端里批准或拒绝，消息没有发送"}

// errPasted is a write whose paste went in before a permission dialog came
// up: the text waits in the CLI's input box, which keeps it after the dialog
// (measured, report r9), and no Enter was pressed. The message stays first
// in the queue, marked pasted (keepPasted, BG129-01); it is never pasted
// again — a second paste would double it (BG103-04).
var errPasted = errHeld{"已写进 Agent 的输入框，但终端里弹出了权限框，没有按回车：回答权限框后在排队消息里点「发送（回车）」，或在终端里按回车；在这之前后面的消息不送达"}

// permissionShown reports that t's Claude terminal shows a permission dialog
// now, whatever loomd's state says: the hook may still be on its way, or the
// user's keys made the state look answered. Only positive evidence counts (a
// screen loomd cannot read keeps the old behaviour, like draftHold).
func (h *queueHub) permissionShown(t target) bool {
	if t.engine != "claude" {
		return false
	}
	screen, err := resumeScreen(h.s, t.info.ID)
	return err == nil && providers.ClaudePermissionShown(screen.Lines)
}

// write pastes one message into t's terminal; q is locked. A CLI without
// hooks is looked at again right before the paste (errNotAtPrompt: nothing
// written) and before the Enter (errNoEnter: the draft stays in its input
// box, or wherever the dialog put it, and no key answers a dialog). Nothing
// is written onto a Claude permission dialog (errDialog: the caller keeps the
// message; the dialog swallows a paste, report r7), and the Enter is held
// back when one came up after the paste (errPasted: the text is in the
// input box; the message is kept first, marked pasted).
func (h *queueHub) write(q *runQueue, t target, it queueItem) (err error) {
	return h.writePTY(q, t, it, it.attempt != nil || indexOf(q.doc.Items, it.ID) >= 0, false)
}

// persist also protects an immediate user message that has not joined the
// queue yet. Fresh internal when:now calls retain their existing claim contract.
func (h *queueHub) writePTY(q *runQueue, t target, it queueItem, persist, checkDraft bool) (err error) {
	if it.Native != nil {
		return errHeld{nativeReadOnly}
	}
	if why := q.nativeUnknownHold(); why != "" {
		return errHeld{why}
	}
	if it.DeliveryUnknown != "" {
		return errHeld{unknownDeliveryHold(it)}
	}
	if q.switchingModel {
		return errHeld{modelSwitchHold}
	}
	defer func() {
		// Keep the refusal in the existing notice contract for every writer.
		// Ordinary write errors still propagate without becoming this refusal.
		if errors.Is(err, ptyd.ErrAgentInputUnsupported) {
			q.doc.Notice = err.Error()
		}
	}()
	if why := h.debateHold(t, it); why != "" {
		return errHeld{why}
	}
	termID := t.info.ID
	if termID != "" {
		defer h.s.lockSubmit(termID)() // one writer from paste to Enter
	}
	if it.Target != nil {
		if err := h.checkIdentity(t, it); err != nil {
			return err
		}
	}
	if it.Target != nil || checkDraft {
		// A message must not submit a draft left in the terminal. Check under
		// the same submit lock as the paste, including the direct auto path.
		if hold := h.draftHold(t); hold != "" {
			return errNotAtPrompt{hold}
		}
	}
	if noHooks(t.engine) {
		if wait := h.promptWait(t, true); wait != "" {
			return errNotAtPrompt{wait}
		}
	}
	hooked := !noHooks(t.engine)
	if h.permissionShown(t) {
		return errDialog
	}
	// A dialog on screen keeps the message back (D69, BG196-01): for Claude
	// Code / Codex the state rules miss the ones without a native record
	// (Codex approvals). A CLI without hooks is only typed into at its
	// recognised empty box, checked above and before the Enter.
	if hooked && h.s.dialogOnScreen(termID, t.engine) {
		return errNotAtPrompt{dialogWait}
	}
	var mark *pastedMark
	if it.Submit {
		mark = pastedMarkOf(t)
	}
	pasted := false
	if persist {
		queued, claimErr := q.claimPTY(t.run, it)
		if claimErr != nil {
			return claimErr
		}
		defer func() {
			var noEnter errNoEnter
			if err == nil || err == errPasted || errors.As(err, &noEnter) {
				return // a caller records the successful paste/Enter by this ID
			}
			if errors.Is(err, errWakeOrigin) {
				if !pasted {
					err = errors.Join(err, q.refusePTY(t.run, it, queued))
				}
				return
			}
			if pasted || errors.Is(err, errAgentInputUnknown) {
				if !errors.Is(err, errAgentInputUnknown) {
					err = errors.Join(errAgentInputUnknown, err)
				}
				q.markUnknown(it, err)
				return
			}
			err = errors.Join(err, q.refusePTY(t.run, it, queued))
		}()
	}
	if it.Target != nil {
		if err := h.checkIdentity(t, it); err != nil {
			return err
		}
	}
	if err = h.s.writeAgentInput(t.info, bracketedPaste(it.Text), true); err != nil {
		return err
	}
	// A later identity or Enter refusal must not replay this successful paste.
	pasted = true
	if it.Submit {
		time.Sleep(h.s.timing.enterDelay(t.engine))
		if noHooks(t.engine) {
			if wait := h.s.noHookEnterWait(t.prompt, t.name, termID, it.Text); wait != "" {
				return errNoEnter{wait + "；在终端里处理后自己按回车"}
			}
		}
		if h.permissionShown(t) {
			if err := q.keepPasted(t.run, it, mark); err != nil {
				return err
			}
			return errPasted
		}
		if hooked && h.s.dialogOnScreen(termID, t.engine) {
			return errNoEnter{dialogNoEnter}
		}
		if it.Target != nil {
			if err := h.checkIdentity(t, it); err != nil {
				return err
			}
		}
		if err := h.s.writeAgentInput(t.info, []byte("\r"), true); err != nil {
			return err
		}
		q.doc.SubmittedAt, q.doc.SubmittedRev = time.Now(), t.rev
	}
	q.doc.Notice = ""
	return nil
}

// notePlaceholder records the placeholder a folded paste got, at the first
// look that sees the box holding only it.
func (h *queueHub) notePlaceholder(t target, it *queueItem) {
	if it.Pasted.Placeholder != "" || t.engine != "claude" || !strings.Contains(it.Text, "\n") || t.info.ID == "" {
		return
	}
	if h.permissionShown(t) || h.s.dialogOnScreen(t.info.ID, t.engine) {
		return
	}
	if screen, err := resumeScreen(h.s, t.info.ID); err == nil {
		it.Pasted.Placeholder = providers.PastePlaceholder(t.engine, screen.Lines, it.Text)
	}
}

// enterPasted is 「发送（回车）」 of the pasted head it: only the Enter its
// paste is missing, once the dialog is gone and the input box holds exactly
// this message (never a second paste, never the user's own draft: BG200-01);
// q is locked. sent says the user sent it in the terminal meanwhile.
func (h *queueHub) enterPasted(q *runQueue, t target, it queueItem) (sent bool, err error) {
	if t.info.ID != "" {
		defer h.s.lockSubmit(t.info.ID)()
	}
	if it.Target != nil {
		if err := h.checkIdentity(t, it); err != nil {
			return false, err
		}
	}
	if why := h.debateHold(t, it); why != "" {
		return false, errHeld{why}
	}
	if out, edited := q.pastedSent(t.run); out {
		return true, q.pastedOut(t.run, it, edited)
	}
	if h.permissionShown(t) || h.s.dialogOnScreen(t.info.ID, t.engine) {
		return false, errDialog
	}
	screen, err := resumeScreen(h.s, t.info.ID)
	state := providers.PasteUnknown
	if err == nil {
		state = providers.PastedInBox(t.engine, screen.Lines, it.Text, it.Pasted.Placeholder)
	}
	switch state {
	case providers.PasteExact:
	case providers.PasteEdited:
		return false, errHeld{"输入框里的内容和这条不一样（在终端里改过），没有按回车：在终端里自己按回车，或清掉后撤回这条"}
	case providers.PasteGone:
		return false, errHeld{"输入框里已经没有这段文字（可能已在终端里清掉或改写），没有按回车：请撤回这条，需要的话重新发送"}
	case providers.PasteUnverified:
		return false, errHeld{"输入框里是折叠的长粘贴，确认不了是不是这条，没有按回车：请在终端里自己按回车"}
	default:
		return false, errHeld{"终端里看不到 Agent 的输入框，没有按回车：回到输入框后再试"}
	}
	queued, err := q.claimPTY(t.run, it)
	if err != nil {
		return false, err
	}
	if it.Target != nil {
		if err := h.checkIdentity(t, it); err != nil {
			return false, errors.Join(err, q.refusePTY(t.run, it, queued))
		}
	}
	if err := h.s.writeAgentInput(t.info, []byte("\r"), true); err != nil {
		if !errors.Is(err, errAgentInputUnknown) {
			err = errors.Join(err, q.refusePTY(t.run, it, queued))
		}
		return false, err
	}
	q.submitted(t)
	return false, nil
}

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// bracketedPaste is the one way text goes between the paste markers. Both
// markers are removed from the text first (until none is left: removing one
// can join the pieces around it into another), so the text cannot end the
// paste early and have the rest typed as keys. Callers that also clean control
// characters keep doing so; this is the last line.
func bracketedPaste(text string) []byte {
	for {
		clean := strings.ReplaceAll(strings.ReplaceAll(text, pasteStart, ""), pasteEnd, "")
		if clean == text {
			return []byte(pasteStart + text + pasteEnd)
		}
		text = clean
	}
}

// deliverAll is one pass of the delivery loop.
func (h *queueHub) deliverAll() {
	// Not under h.mu: a run's lock is held across a paste and its Enter.
	h.mu.Lock()
	empty := len(h.runs) == 0
	h.mu.Unlock()
	if empty {
		return
	}
	terms, err := h.s.agentTerminals()
	if err != nil {
		return
	}
	h.mu.Lock()
	all := make(map[string]*runQueue, len(h.runs))
	for run, q := range h.runs {
		if _, ok := terms[run]; !ok && q.users == 0 {
			// The disk remains the source of truth for historical queues. An
			// active caller pins its lock until it has saved its changes.
			delete(h.runs, run)
			continue
		}
		all[run] = q
	}
	h.mu.Unlock()
	var runs, steering []string
	for run, q := range all {
		q.mu.Lock()
		if len(q.doc.Items) > 0 || q.laterDue(time.Now()) {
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

// deliverReady sends queued messages of run while it is ready for them: every
// submitted message the Agent's own queue can take, then pasted messages up to
// and including the first one with Enter. It returns how many went out.
func (h *queueHub) deliverReady(run string, terms map[string]ptyd.Info) (int, error) {
	q, err := h.get(run)
	if err != nil {
		return 0, err
	}
	defer h.release(run, q)
	t, err := h.targetOf(run, terms)
	if err != nil {
		return 0, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range slices.Clone(q.doc.Items) {
		if it.Native == nil && it.DeliveryUnknown == "" && it.Target != nil && it.Source != debateSource {
			if err := h.checkIdentity(t, it); errors.Is(err, errWakeOrigin) {
				if err := h.discardSession(run, q, it, err); err != nil {
					return 0, err
				}
			}
		}
	}
	if !q.doc.HeldAt.IsZero() && t.userAt.After(q.doc.HeldAt) {
		// The user carried on in the terminal: a prompt reached the CLI.
		q.releaseHold(t)
		if err := q.save(run); err != nil {
			return 0, err
		}
	}
	if _, err := h.promoteDue(run, q, time.Now()); err != nil {
		log.Printf("queue %s: scheduled messages: %v", run, err)
	}
	n := 0
	for !q.interrupting && !q.starting && !q.switchingModel {
		if !q.doc.HeldAt.IsZero() {
			return n, nil // the user stopped the Agent; not even Codex's own queue
		}
		// The first message that may go on its own: parked ones (BG68-01)
		// wait for the user, the messages behind them do not.
		i := -1
		for k, item := range q.doc.Items {
			if (!item.Parked || item.Native != nil) && !item.nativeAccepted() && h.debateHold(t, item) == "" && h.automaticPageHold(t, item) == "" {
				i = k
				break
			}
		}
		if i < 0 {
			break
		}
		it := q.doc.Items[i]
		if it.Native != nil || it.DeliveryUnknown != "" {
			return n, nil
		}
		if why := h.debateHold(t, it); why != "" {
			return n, nil
		}
		// Debate relays wait for a completed turn, even if the CLI has a
		// native queue that ordinarily takes input while working.
		if it.Source == debateSource && (autoHold(t, q.doc, time.Now()) != "" || h.draftHold(t) != "") {
			return n, nil
		}
		if it.Pasted != nil {
			// Its text waits in the input box: nothing goes in behind it
			// until the transcript shows the user sent it.
			sent, edited := q.pastedSent(run)
			if sent {
				if err := q.pastedOut(run, it, edited); err != nil {
					return n, err
				}
				n++
			} else {
				h.notePlaceholder(t, &q.doc.Items[i])
			}
			if err := q.save(run); err != nil || !sent {
				return n, err
			}
			continue
		}
		// A failed native hand-off waits out its backoff; the messages behind
		// it keep their order.
		if f := q.doc.headFailure(); f != nil && time.Now().Before(f.RetryAt) {
			return n, nil
		}
		// The native queue is offered first, before autoHold: while the Agent
		// is working, autoHold would keep the paste back, but Codex's own
		// queue takes the message without interrupting the current turn.
		handled, err := h.native(run, q, t, it)
		if errors.Is(err, errWakeOrigin) {
			return n, h.discardSession(run, q, it, err)
		}
		if err != nil {
			if i := indexOf(q.doc.Items, it.ID); i < 0 || q.doc.Items[i].Native == nil {
				q.nativeFailed(run, it, err, time.Now())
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
			n++
			continue // retained native records cannot be handed over again
		}
		if autoHold(t, q.doc, time.Now()) != "" || h.draftHold(t) != "" {
			return n, nil
		}
		notice := q.doc.Notice
		if err := h.write(q, t, it); err != nil {
			if errors.Is(err, errWakeOrigin) {
				return n, h.discardSession(run, q, it, err)
			}
			if errors.Is(err, errAgentInputUnknown) {
				q.markUnknown(it, err)
				return n, errors.Join(err, q.save(run))
			}
			if q.doc.Notice != notice {
				h.changed(run, terms)
				if saveErr := q.save(run); saveErr != nil {
					return n, errors.Join(err, saveErr)
				}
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
			return n + 1, q.completePTY(run, it, false, noEnter.msg)
		}
		n++
		if err := q.completePTY(run, it, true, ""); err != nil {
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
	// Bare queue signals must not be deduplicated by an unchanged native
	// transcript revision: handoffs change before that transcript does.
	if info, ok := terms[run]; ok {
		h.s.agents.publish(agentEvent{Run: run, WS: info.WS})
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

// view is the queue of run for the API; q is locked.
func (h *queueHub) view(run string, q *runQueue, t target) queueView {
	items := append([]queueItem{}, q.doc.Items...)
	later := append([]queueItem{}, q.later...)
	slices.SortStableFunc(later, func(a, b queueItem) int { return a.NotBefore.Compare(b.NotBefore) })
	v := queueView{Run: run, State: t.view.State, Items: items, Pending: pendingCount(items) + len(later), NativeHistory: nativeCount(items), Moved: q.doc.Moved, Later: later, LaterError: q.laterErr, Steers: steerViews(q.doc.Steers), PastedOut: q.doc.PastedOut, Notice: q.doc.Notice}
	v.Ended = t.info.ID == "" || !t.info.Alive
	switch {
	case len(items) == 0 || pendingCount(items) == 0 && nextLive(items) < 0:
	case nextLive(items) < 0:
		v.Hold = parkedHold
	default:
		v.Hold = autoHold(t, q.doc, time.Now())
		if q.switchingModel {
			v.Hold = modelSwitchHold
		} else if q.starting && t.hold == "" {
			v.Hold = startingHold
		}
		if v.Hold == "" && t.info.ID != "" && !noHooks(t.engine) && h.s.dialogOnScreen(t.info.ID, t.engine) {
			v.Hold = "Agent 在等你确认（画面上有对话框），处理后送达"
		}
		if v.Hold == "" && !q.interrupting && !q.starting {
			v.Hold = h.draftHold(t)
			if v.Hold == "" {
				v.Hold = h.automaticPageHold(t, items[nextLive(items)])
			}
		}
		if why := h.debateHold(t, items[nextLive(items)]); why != "" {
			v.Hold = why
		}
		if v.Hold == "" {
			v.Hold = v.Notice
		}
	}
	return cloneQueueView(v)
}

func (h *queueHub) debateHold(t target, it queueItem) string {
	if it.Source != debateSource || h.s.debates == nil {
		return ""
	}
	return h.s.debates.queueHold(t, it.ID)
}

// Automatic feedback waits for page drafts, even before native delivery.
// Skip held feedback during selection so the user's own messages can go first.
// Debate messages keep their own hold, including their participant checks.
func (h *queueHub) automaticPageHold(t target, it queueItem) string {
	if it.Source != debateSource && (it.Target != nil || it.Source == "automation") {
		return h.s.pageDraftHold(t.info.ID)
	}
	return ""
}

// parkedHold explains messages parked by BG68-01 when nothing else waits.
// parkedContinue is why an automatic 「继续」 gives way to parked messages:
// the user decides what goes into the cleared conversation.
const parkedContinue = "打断前排队的消息在等你决定（会话已清空），没有自动续跑"

const parkedHold = "会话已清空（/clear）：打断前排队的消息不会自动送进新会话，点「立即发送」确认送出，或撤回"

// nextLive is the index of the first queued message that may be sent on its
// own (not parked), -1 for none.
func nextLive(items []queueItem) int {
	return slices.IndexFunc(items, func(it queueItem) bool { return (!it.Parked || it.Native != nil) && !it.nativeAccepted() })
}

// releaseHold ends a 「打断」 hold for the user's own next step. When the
// conversation has changed since (/clear, another session resumed in the
// CLI), the messages held then are parked: they were meant for the old one
// (BG68-01). q is locked.
func (q *runQueue) releaseHold(t target) {
	if q.doc.HeldAt.IsZero() {
		return
	}
	if q.doc.HeldSession != "" && t.session != "" && t.session != q.doc.HeldSession {
		items := slices.Clone(q.doc.Items)
		for i := range items {
			if items[i].Native == nil && !items[i].Created.After(q.doc.HeldAt) {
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
	Submit     bool   // press Enter after the paste (a complete instruction)
	Source     string // label shown in the queue: reference, note, drop, fork, composer…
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
	Target *terminalAgentIdentity
	// UserFirst (loomd's own 「续跑」) writes nothing while the user's own
	// messages go first (AG-04, userFirst): the check runs under the run's
	// queue lock right before the write and fails with errUserFirst.
	UserFirst bool
}

// errUserFirst is a UserFirst delivery that gave way to the user's messages.
type errUserFirst struct{ msg string }

func (e errUserFirst) Error() string { return e.msg }

// DeliverResult says what Deliver did.
type DeliverResult struct {
	Delivered bool       `json:"delivered"`
	Item      *queueItem `json:"item,omitempty"`
	Queue     queueView  `json:"queue"`
	// Steered: a 「插话」 went into the working CLI; Note says why one was
	// queued instead. Pasted: the text is in the CLI's input box without its
	// Enter (a permission dialog came up, errPasted).
	Steered bool   `json:"steered,omitempty"`
	Pasted  bool   `json:"pasted,omitempty"`
	Note    string `json:"note,omitempty"`
}

// errHeld is a refused write: the terminal is not running the Agent, or a
// dialog on its screen waits for the user.
type errHeld struct{ msg string }

// waitingRefusal is the 409 of an explicit immediate write while the Agent
// waits on a question or permission prompt (AG-03).
const waitingRefusal = "Agent 正在等你回答，请先回答或改为排队"

// nowHold is why an explicit immediate write is refused ("" to write): the
// terminal no longer runs the Agent, or the Agent waits on the user.
func nowHold(t target) string {
	if t.hold != "" {
		return t.hold + "，没有写入"
	}
	if t.view.State == state.Waiting {
		return waitingRefusal
	}
	return ""
}

func (e errHeld) Error() string { return e.msg }

// Deliver is the one entry point for writing a message into an Agent's
// terminal (also for in-process callers such as the fork feature). text is
// cleaned and pasted as one bracketed paste.
func (s *Server) Deliver(run, text string, opt DeliverOptions) (DeliverResult, error) {
	h := s.queue
	if opt.Readonly {
		text = handoff.DiscussPrefix + text
	}
	text, err := checkQueueText(text)
	if err != nil {
		return DeliverResult{}, err
	}
	if err := checkSource(opt.Source); err != nil {
		return DeliverResult{}, err
	}
	switch opt.When {
	case "":
		opt.When = "auto"
	case "auto", "queue", "now", "interrupt":
	case "steer":
		if err := steerable(run); err != nil {
			return DeliverResult{}, err
		}
	default:
		return DeliverResult{}, invalid("when 只能是 auto、queue、now、steer 或 interrupt")
	}

	q, err := h.get(run)
	if err != nil {
		return DeliverResult{}, err
	}
	defer h.release(run, q)
	if opt.attempt != nil {
		q.mu.Lock()
		row, found, lookupErr := q.lookupQueueAttempt(opt.attempt, opt.legacyAttemptID, time.Now())
		roomErr := q.queueAttemptRoom(opt.attempt)
		q.mu.Unlock()
		if lookupErr != nil {
			return DeliverResult{}, lookupErr
		}
		if found {
			terms, termErr := s.agentTerminals()
			if termErr != nil {
				return DeliverResult{}, termErr
			}
			t, targetErr := h.targetOf(run, terms)
			if targetErr != nil && !errors.Is(targetErr, errNoAgent) {
				return DeliverResult{}, targetErr
			}
			q.mu.Lock()
			res := row.attemptResult(h.view(run, q, t))
			q.mu.Unlock()
			return res, nil
		}
		if roomErr != nil {
			return DeliverResult{}, roomErr
		}
	}
	if !opt.NotBefore.IsZero() {
		if err := checkNotBefore(opt.NotBefore, time.Now()); err != nil {
			return DeliverResult{}, err
		}
	}

	terms, err := s.agentTerminals()
	if err != nil {
		return DeliverResult{}, err
	}
	t, err := h.targetOf(run, terms)
	if !opt.NotBefore.IsZero() {
		// Scheduled: kept whatever the terminal does now; at its time the
		// queue rules decide (a closed run's messages move on resume).
		id := opt.ID
		if id == "" {
			id = queueID()
		}
		it := queueItem{ID: id, Text: text, Submit: opt.Submit, Source: opt.Source, Origin: opt.Origin, Target: opt.Target, attempt: opt.attempt, Created: time.Now().UTC(), NotBefore: opt.NotBefore.UTC()}
		q.mu.Lock()
		defer q.mu.Unlock()
		if q.switchingModel {
			return DeliverResult{}, errHeld{modelSwitchHold}
		}
		if opt.attempt != nil {
			row, found, err := q.lookupQueueAttempt(opt.attempt, opt.legacyAttemptID, time.Now())
			if err != nil {
				return DeliverResult{}, err
			}
			if found {
				return row.attemptResult(h.view(run, q, t)), nil
			}
			if err := q.queueAttemptRoom(opt.attempt); err != nil {
				return DeliverResult{}, err
			}
		}
		if opt.ID != "" {
			for _, items := range [][]queueItem{q.doc.Items, q.later} {
				if i := indexOf(items, opt.ID); i >= 0 {
					item := items[i]
					return DeliverResult{Item: &item, Queue: h.view(run, q, t)}, nil
				}
			}
			if slices.Contains(q.doc.Sent, opt.ID) {
				return DeliverResult{Delivered: true, Queue: h.view(run, q, t)}, nil
			}
		}
		if opt.MaxPending > 0 && len(q.doc.Items)+len(q.later)+s.wakes.conditionCount(run) >= opt.MaxPending {
			return DeliverResult{}, invalid("Agent 待发消息最多 %d 条，请先取消或等待送达", opt.MaxPending)
		}
		if err := q.schedule(run, it); err != nil {
			return DeliverResult{}, err
		}
		h.changed(run, terms)
		return DeliverResult{Item: &it, Queue: h.view(run, q, t)}, nil
	}
	if err != nil {
		return DeliverResult{}, err
	}
	interrupted := false
	if opt.When == "interrupt" {
		// Not even the interrupt key while a pasted message waits.
		q.mu.Lock()
		pasted := q.pastedHead() != nil
		unknown := q.nativeUnknownHold()
		q.mu.Unlock()
		if unknown != "" {
			return DeliverResult{}, errHeld{unknown}
		}
		if pasted {
			return DeliverResult{}, errHeld{pastedHold}
		}
		// On success the run's queue stays marked interrupting until the
		// write below, so nothing else goes into the stopped turn's gap.
		if t, interrupted, err = h.interrupt(run, q, terms, t); err != nil {
			return DeliverResult{}, err
		}
		opt.When = "now"
	}
	id := opt.ID
	if id == "" {
		id = queueID()
	}
	it := queueItem{ID: id, Text: text, Submit: opt.Submit, Source: opt.Source, Origin: opt.Origin, Target: opt.Target, attempt: opt.attempt, Created: time.Now().UTC()}
	q.mu.Lock()
	if q.switchingModel {
		q.mu.Unlock()
		return DeliverResult{}, errHeld{modelSwitchHold}
	}
	// The user's own message after 「打断」 is the user talking again: the
	// held messages go first, in order, under the usual rules.
	held := q.doc
	if opt.User {
		q.releaseHold(t)
	}
	if interrupted {
		q.interrupting = false
	}
	res, err := func() (DeliverResult, error) {
		if opt.attempt != nil {
			row, found, err := q.lookupQueueAttempt(opt.attempt, opt.legacyAttemptID, time.Now())
			if err != nil {
				return DeliverResult{}, err
			}
			if found {
				return row.attemptResult(h.view(run, q, t)), nil
			}
			if err := q.queueAttemptRoom(opt.attempt); err != nil {
				return DeliverResult{}, err
			}
		}
		if opt.ID != "" {
			for _, pending := range q.doc.Items {
				if pending.ID == opt.ID {
					return DeliverResult{Item: &pending, Queue: h.view(run, q, t)}, nil
				}
			}
			if slices.Contains(q.doc.Sent, opt.ID) {
				return DeliverResult{Delivered: true, Queue: h.view(run, q, t)}, nil
			}
		}
		if opt.MaxPending > 0 && len(q.doc.Items)+len(q.later)+s.wakes.conditionCount(run) >= opt.MaxPending {
			return DeliverResult{}, invalid("Agent 待发消息最多 %d 条，请先取消或等待送达", opt.MaxPending)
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
		if opt.UserFirst && q.heldNow() {
			return DeliverResult{}, errInterruptHeld{}
		}
		if opt.When == "now" || opt.When == "steer" {
			if why := q.nativeUnknownHold(); why != "" {
				return DeliverResult{}, errHeld{why}
			}
		}
		if opt.When == "now" {
			if hold := nowHold(t); hold != "" {
				return DeliverResult{}, errHeld{hold}
			}
			if q.pastedHead() != nil {
				return DeliverResult{}, errHeld{pastedHold}
			}
		}
		if opt.UserFirst {
			if why := userFirst(q, t, time.Now()); why != "" {
				return DeliverResult{}, errUserFirst{why}
			}
		}
		note := ""
		if opt.When == "steer" {
			if t.hold != "" {
				return DeliverResult{}, errHeld{t.hold + "，没有写入"}
			}
			hold := steerHold(run, q, t, time.Now())
			if hold == "" {
				hold = h.draftHold(t)
			}
			if hold == "" && h.permissionShown(t) {
				hold = "终端里有权限框还没回答"
			}
			if hold == "" {
				return h.steer(run, q, t, it)
			}
			// Not into a question, an error or a message the CLI has not
			// taken yet: the message waits like any other.
			note = "没有插话：" + hold + "，已排队"
			opt.When = "queue"
		}
		// AG-11: a paste without Enter (a reference copied from the editor, a
		// dropped file) goes in at once while the Agent works: the CLI's input
		// box takes it without submitting, so it is there before the question
		// the user types next instead of arriving after that turn. A waiting
		// question or an error still queues it (autoHold), and so do messages
		// already queued: the paste then keeps its place behind them.
		pasteWhileWorking := opt.When == "auto" && !opt.Submit && t.hold == "" && t.view.State == state.Working && nextLive(q.doc.Items) < 0 && dialogsVisible(run)
		direct := opt.When == "now" || pasteWhileWorking || (opt.When == "auto" && nextLive(q.doc.Items) < 0 && (t.hold != "" || autoHold(t, q.doc, time.Now()) == ""))
		if !opt.User && opt.When != "now" && h.automaticPageHold(t, it) != "" {
			direct = false
		}
		if opt.UserFirst {
			if why := s.pageDraftHold(t.info.ID); why != "" {
				return DeliverResult{}, errHeld{managedAutomaticInputUnavailable}
			}
		}
		if direct {
			if t.hold != "" {
				return DeliverResult{}, errHeld{t.hold + "，没有写入"}
			}
			handled, nativeErr := h.native(run, q, t, it)
			if nativeErr != nil {
				return DeliverResult{}, nativeErr
			}
			if handled {
				item := q.doc.Items[indexOf(q.doc.Items, it.ID)]
				return DeliverResult{Item: &item, Queue: h.view(run, q, t)}, nil
			}
			persistPTY := opt.When != "now" || opt.User
			if err := h.writePTY(q, t, it, persistPTY, opt.When != "now" && opt.Submit); err != nil {
				if err == errPasted {
					return DeliverResult{Pasted: true, Item: q.pastedHead(), Note: errPasted.msg, Queue: h.view(run, q, t)}, nil
				}
				var notAt errNotAtPrompt
				var noEnter errNoEnter
				switch {
				case errors.Is(err, errAgentInputUnknown) && persistPTY:
					it = q.markUnknown(it, err)
					if err := q.save(run); err != nil {
						return DeliverResult{}, err
					}
					return DeliverResult{Item: &it, Queue: h.view(run, q, t), Note: unknownDeliveryHold(it)}, nil
				case errors.As(err, &notAt) && opt.When != "now" && len(q.doc.Items) < queueMaxItems:
					// The input box went away since the look: wait for it.
					q.doc.Items = append(q.doc.Items, it)
					if err := q.save(run); err != nil {
						q.doc.Items = q.doc.Items[:len(q.doc.Items)-1]
						return DeliverResult{}, err
					}
					return DeliverResult{Item: &it, Queue: h.view(run, q, t)}, nil
				case errors.As(err, &notAt):
					return DeliverResult{}, errHeld{notAt.msg + "，没有写入"}
				case errors.As(err, &noEnter):
					q.doc.Notice = noEnter.msg
					var saveErr error
					if persistPTY {
						saveErr = q.completePTY(run, it, false, noEnter.msg)
					} else {
						saveErr = q.save(run)
					}
					if err := saveErr; err != nil {
						return DeliverResult{}, err
					}
					return DeliverResult{}, errHeld{noEnter.msg}
				case err == errDialog && opt.When != "now":
					// An automatic delivery waits behind the dialog instead.
					return h.enqueue(run, q, t, it, "终端里有权限框，没有写入，已排队")
				}
				return DeliverResult{}, err
			}
			if persistPTY {
				if err := q.completePTY(run, it, true, ""); err != nil {
					return DeliverResult{}, err
				}
			} else if it.Submit {
				if err := q.save(run); err != nil {
					return DeliverResult{}, err
				}
			}
			return DeliverResult{Delivered: true, Queue: h.view(run, q, t)}, nil
		}
		return h.enqueue(run, q, t, it, note)
	}()
	if err != nil {
		// A native handoff, an input claim or a successful write must survive
		// a failed receipt save. Restoring any of them would permit replay.
		claimed := indexOf(q.doc.Items, it.ID)
		if !slices.Contains(q.doc.Sent, it.ID) && (claimed < 0 || q.doc.Items[claimed].DeliveryUnknown == "" && q.doc.Items[claimed].Native == nil) {
			q.doc.HeldAt, q.doc.HeldSession, q.doc.Items = held.HeldAt, held.HeldSession, held.Items
		}
	} else if !held.HeldAt.IsZero() && q.doc.HeldAt.IsZero() {
		err = q.save(run) // a direct paste without Enter does not save
	}
	q.mu.Unlock()
	if err != nil {
		return res, err
	}
	if !res.Delivered {
		// The queue may be deliverable already (e.g. queued explicitly while
		// idle): no need to wait for the next tick. deliverReady re-checks
		// autoHold under the run's lock.
		_, _ = h.deliverReady(run, terms)
		q.mu.Lock()
		if opt.attempt != nil {
			row, found, lookupErr := q.lookupQueueAttempt(opt.attempt, opt.legacyAttemptID, time.Now())
			if lookupErr != nil {
				q.mu.Unlock()
				return res, lookupErr
			}
			if found {
				res = row.attemptResult(h.view(run, q, t))
			}
		} else if res.Item != nil {
			if i := indexOf(q.doc.Items, res.Item.ID); i >= 0 {
				item := q.doc.Items[i]
				res.Item = &item
			} else if slices.Contains(q.doc.Sent, res.Item.ID) {
				res.Delivered = true
				res.Item = nil
			}
		}
		res.Queue = h.view(run, q, t)
		q.mu.Unlock()
		h.changed(run, terms)
	}
	return res, nil
}

// heldNow reports the interrupt hold; q is locked. Deliver reads it for
// loomd's own 「续跑」 (UserFirst) under the lock its write holds
// (BG411-01).
func (q *runQueue) heldNow() bool { return !q.doc.HeldAt.IsZero() }

// errInterruptHeld is a UserFirst delivery refused because 「打断」 stopped
// the run.
type errInterruptHeld struct{}

func (errInterruptHeld) Error() string { return heldContinue }

// heldAfterInterrupt is the queue's hold after 「打断」 (queueDoc.HeldAt).
const heldAfterInterrupt = "已打断：排队的消息（含自动回传）暂停送达，你发新消息、在终端里回车或点「立即发送」后继续"

// enqueue appends it to run's queue; q is locked. note says why it was not
// written now ("" for an ordinary queued message).
func (h *queueHub) enqueue(run string, q *runQueue, t target, it queueItem, note string) (DeliverResult, error) {
	if len(q.doc.Items) >= queueMaxItems {
		return DeliverResult{}, invalid("排队消息已满（%d 条），先发送或撤回一些", queueMaxItems)
	}
	q.doc.Items = append(q.doc.Items, it)
	if err := q.save(run); err != nil {
		q.doc.Items = q.doc.Items[:len(q.doc.Items)-1]
		return DeliverResult{}, err
	}
	return DeliverResult{Item: &it, Queue: h.view(run, q, t), Note: note}, nil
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

// interrupt stops t's running turn for 「打断并发送」: it writes the CLI's
// interrupt key and waits until the CLI shows an empty prompt again. With no
// turn running (not working, or the screen already idle) it does nothing and
// the message goes as "now". On success with a key sent, q is left marked
// interrupting (the caller clears it under q.mu together with its write) and
// the fresh target is returned.
func (h *queueHub) interrupt(run string, q *runQueue, terms map[string]ptyd.Info, t target) (target, bool, error) {
	m, err := store.Manifest(run)
	if err != nil {
		return t, false, errNoAgent
	}
	engine := m.Profile.Engine
	key := interruptKey(engine)
	if key == "" {
		return t, false, invalid("这个 CLI 不支持「打断并发送」，可以用「插话」或排队")
	}
	q.mu.Lock()
	if q.switchingModel {
		q.mu.Unlock()
		return t, false, errHeld{modelSwitchHold}
	}
	if hold := nowHold(t); hold != "" {
		q.mu.Unlock()
		return t, false, errHeld{hold}
	}
	if q.interrupting {
		q.mu.Unlock()
		return t, false, errHeld{"上一条「打断并发送」还在进行，稍后再试"}
	}
	if t.view.State != state.Working || h.s.composerIdle(t.info.ID, m.Profile) {
		q.mu.Unlock()
		return t, false, nil
	}
	// Esc on a permission dialog declines the tool call (BG86-01).
	if h.permissionShown(t) {
		q.mu.Unlock()
		return t, false, errDialog
	}
	q.interrupting = true
	err = h.s.writeAgentInput(t.info, []byte(key), true)
	q.mu.Unlock()
	fail := func(err error) (target, bool, error) {
		q.mu.Lock()
		q.interrupting = false
		q.mu.Unlock()
		h.kick(run) // queued messages held back by the mark may go now
		return t, false, err
	}
	if err != nil {
		return fail(err)
	}
	deadline := time.Now().Add(interruptWait)
	for {
		if h.s.composerIdle(t.info.ID, m.Profile) {
			break
		}
		if time.Now().After(deadline) {
			return fail(errHeld{"已发送打断键，但 Agent 没有回到空的输入框（Claude Code 会把还没开始回答的提示放回输入框），消息没有发送，请看一下终端"})
		}
		time.Sleep(50 * time.Millisecond)
	}
	fresh, err := h.targetOf(run, terms)
	if err != nil {
		return fail(err)
	}
	if hold := nowHold(fresh); hold != "" {
		return fail(errHeld{hold})
	}
	return fresh, true, nil
}

// ---------- HTTP ----------

func queueFail(w http.ResponseWriter, err error) {
	var held errHeld
	if errors.As(err, &held) {
		writeError(w, http.StatusConflict, err)
		return
	}
	agentFail(w, err)
}

// queueOf loads run's queue and its current target for a handler.
func (s *Server) queueOf(run string) (*runQueue, target, map[string]ptyd.Info, error) {
	q, err := s.queue.get(run)
	if err != nil {
		return nil, target{}, nil, err
	}
	terms, err := s.agentTerminals()
	if err != nil {
		s.queue.release(run, q)
		return nil, target{}, nil, err
	}
	t, err := s.queue.targetOf(run, terms)
	if err != nil && !errors.Is(err, errNoAgent) {
		s.queue.release(run, q)
		return nil, target{}, nil, err
	}
	return q, t, terms, nil
}

func (s *Server) getQueue(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	q, t, _, err := s.queueOf(run)
	if err != nil {
		queueFail(w, err)
		return
	}
	defer s.queue.release(run, q)
	q.mu.Lock()
	v := s.queue.view(run, q, t)
	q.mu.Unlock()
	s.writeQueueResponse(w, r, run, v)
}

func (s *Server) postQueue(w http.ResponseWriter, r *http.Request) {
	req := queueRequest(r)
	body := req.Body
	// A waiter in the short cache may arrive here after the first request
	// failed after input. Recheck durable state before target validation.
	if s.replayQueueAttempt(w, r) {
		return
	}

	caller := cliCallerFrom(r.Context())
	limit := 0
	if caller.Agent {
		limit = agentPendingMax
	}
	requestID := ""
	if req.Metadata != nil {
		requestID = req.Metadata.ItemID
	}

	var target *terminalAgentIdentity
	if body.Target != nil {
		m, err := s.agents.manifest(r.PathValue("run"))
		if err != nil {
			queueFail(w, err)
			return
		}
		if !body.Target.Matches(managedOrigin(m)) {
			writeError(w, http.StatusConflict, errWakeOrigin)
			return
		}
		origin := managedOrigin(m)
		target = &origin
	}
	if caller.Agent && !body.NotBefore.IsZero() {
		// Enqueue is allowed for an ended run, including one whose native
		// session is not known. Preserve that missing identity as a constraint;
		// delivery must reject it, never bind it to a later conversation.
		man, err := s.agents.manifest(r.PathValue("run"))
		if err != nil {
			queueFail(w, err)
			return
		}
		origin := managedOrigin(man)
		target = &origin
	}
	res, err := s.Deliver(r.PathValue("run"), *body.Text, DeliverOptions{ID: requestID, attempt: req.Metadata, legacyAttemptID: req.LegacyID, Submit: body.Submit, Source: body.Source, When: body.When, NotBefore: body.NotBefore, Readonly: body.Readonly, User: !caller.Agent, MaxPending: limit, Target: target})
	if err != nil {
		queueFail(w, err)
		return
	}
	s.writeQueueResponse(w, r, r.PathValue("run"), res)
}

// editQueue runs change on run's locked queue, saves it and answers with the
// queue view; change returns a client error to refuse.
func (s *Server) editQueue(w http.ResponseWriter, r *http.Request, change func(q *runQueue) error) {
	run := r.PathValue("run")
	q, t, terms, err := s.queueOf(run)
	if err != nil {
		queueFail(w, err)
		return
	}
	defer s.queue.release(run, q)
	q.mu.Lock()
	before := append([]queueItem{}, q.doc.Items...)
	beforeHidden := slices.Clone(q.hidden)
	if err := change(q); err != nil {
		q.doc.Items = before
		q.hidden = beforeHidden
		q.mu.Unlock()
		var held errHeld
		switch {
		case errors.Is(err, errDelivered):
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error(), "delivered": true})
		case errors.Is(err, errNoItem):
			writeError(w, http.StatusNotFound, err)
		case errors.Is(err, errQueueChanged), errors.As(err, &held):
			writeError(w, http.StatusConflict, err)
		default:
			fail(w, err)
		}
		return
	}
	if err := q.save(run); err != nil {
		q.doc.Items = before
		q.hidden = beforeHidden
		q.mu.Unlock()
		fail(w, err)
		return
	}
	v := s.queue.view(run, q, t)
	q.mu.Unlock()
	s.queue.changed(run, terms)
	s.writeQueueResponse(w, r, run, v)
}

func indexOf(items []queueItem, id string) int {
	for i, it := range items {
		if it.ID == id {
			return i
		}
	}
	return -1
}

var (
	errNoItem    = errors.New("这条排队消息不存在")
	errDelivered = errors.New("这条消息已经送达")
)

func (s *Server) putQueueItem(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Text   *string `json:"text"`
		Submit *bool   `json:"submit"`
	}
	if err := decode(r, queueMaxBody, &body); err != nil {
		fail(w, err)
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
			text, err := checkQueueText(*body.Text)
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
	run := r.PathValue("run")
	s.editQueue(w, r, func(q *runQueue) error {
		if i := indexOf(q.doc.Items, id); i >= 0 {
			if q.doc.Items[i].Native != nil {
				return errHeld{nativeReadOnly}
			}
			q.retainQueueAttempt(q.doc.Items[i], false, "此消息的 Argo 记录已移除；没有重新发送")
			q.doc.Items = append(append([]queueItem{}, q.doc.Items[:i]...), q.doc.Items[i+1:]...)
			return nil
		}
		if q.laterErr != "" {
			// It may be one of the scheduled messages loomd cannot read.
			return errHeld{q.laterErr + "；没有撤回"}
		}
		i := indexOf(q.later, id)
		if i < 0 {
			if slices.Contains(q.doc.Sent, id) {
				return errDelivered
			}
			return errNoItem
		}
		old := q.later
		q.retainQueueAttempt(old[i], false, "此定时消息已撤回，没有发送")
		q.later = append(append([]queueItem{}, old[:i]...), old[i+1:]...)
		if err := q.saveLater(run); err != nil {
			q.later = old
			return err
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
			fail(w, err)
			return
		}
	}
	if body.IDs == nil {
		fail(w, invalid("缺少 ids：清空只撤回列出的消息"))
		return
	}
	gone := func(it queueItem) bool { return slices.Contains(*body.IDs, it.ID) }
	run := r.PathValue("run")
	s.editQueue(w, r, func(q *runQueue) error {
		for _, it := range q.doc.Items {
			if it.Native != nil && gone(it) {
				return errHeld{nativeReadOnly}
			}
		}

		for _, items := range [][]queueItem{q.doc.Items, q.later} {
			for _, it := range items {
				if gone(it) {
					q.retainQueueAttempt(it, false, "此消息的 Argo 记录已移除；没有重新发送")
				}
			}
		}
		if q.laterErr == "" {
			old := q.later
			q.later = slices.DeleteFunc(slices.Clone(old), gone)
			if len(q.later) != len(old) {
				if err := q.saveLater(run); err != nil {
					q.later = old
					return err
				}
			}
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
		fail(w, err)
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

var errQueueChanged = errors.New("排队消息已经变了，请刷新后再排序")

// sendQueue is 「立即发送」: one item (id) or all of them, in order, while
// the Agent works or is idle — but never into a terminal that no longer runs
// it, nor into a question waiting on the user (nowHold).
func (s *Server) sendQueue(w http.ResponseWriter, r *http.Request, id string) {
	run := r.PathValue("run")
	q, t, terms, err := s.queueOf(run)
	if err != nil {
		queueFail(w, err)
		return
	}
	defer s.queue.release(run, q)
	if hold := nowHold(t); hold != "" {
		writeError(w, http.StatusConflict, errors.New(hold))
		return
	}
	q.mu.Lock()
	if q.interrupting {
		q.mu.Unlock()
		writeError(w, http.StatusConflict, errors.New("「打断并发送」还在进行，稍后再试"))
		return
	}
	if q.switchingModel {
		q.mu.Unlock()
		writeError(w, http.StatusConflict, errors.New(modelSwitchHold))
		return
	}
	n, err := func() (int, error) {
		if !q.doc.HeldAt.IsZero() {
			// 「立即发送」 is the user's go-ahead after 「打断」.
			q.releaseHold(t)
			if err := q.save(run); err != nil {
				return 0, err
			}
		}
		n := 0
		for {
			i := 0
			if id != "" {
				if i = indexOf(q.doc.Items, id); i < 0 {
					return n, errNoItem
				}
			} else {
				i = slices.IndexFunc(q.doc.Items, func(it queueItem) bool { return !it.nativeAccepted() })
				if i < 0 {
					return n, nil
				}
			}
			it := q.doc.Items[i]
			if it.Native != nil {
				return n, errHeld{nativeReadOnly + ": " + it.Native.Note}
			}
			if why := q.nativeUnknownHold(); why != "" {
				return n, errHeld{why}
			}
			if it.DeliveryUnknown != "" {
				return n, errHeld{unknownDeliveryHold(it)}
			}
			if it.Target != nil {
				if err := s.queue.checkIdentity(t, it); errors.Is(err, errWakeOrigin) {
					if err := s.queue.discardSession(run, q, it, err); err != nil {
						return n, err
					}
					return n, errWakeOrigin
				}
			}
			if p := q.pastedHead(); p != nil && p.ID != it.ID {
				return n, errHeld{pastedHold} // it would join the pasted text
			}
			// After a failed native hand-off, 「立即发送」 is the user's way out:
			// it pastes, as the hold says. A pasted message gets its Enter.
			var handled bool
			var nativeErr error
			if it.Pasted != nil {
				out, err := s.queue.enterPasted(q, t, it)
				if err != nil {
					if errors.Is(err, errAgentInputUnknown) {
						q.markUnknown(it, err)
						return n, errors.Join(err, q.save(run))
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
				handled, nativeErr = s.queue.native(run, q, t, it)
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
			if handled && q.doc.Items[i].Native != nil {
				if id != "" {
					return n, nil
				}
				continue
			}
			if handled {
				q.submitted(t)
			} else if err := s.queue.write(q, t, it); err != nil {
				if errors.Is(err, errWakeOrigin) {
					if serr := s.queue.discardSession(run, q, it, err); serr != nil {
						return n, serr
					}
					return n, err
				}
				if errors.Is(err, errAgentInputUnknown) {
					q.markUnknown(it, err)
					return n, errors.Join(err, q.save(run))
				}
				var noEnter errNoEnter
				if errors.As(err, &noEnter) {
					// Pasted without its Enter: used up, not sent again.
					if err := q.completePTY(run, it, false, noEnter.msg); err != nil {
						return n + 1, err
					}
					return n + 1, errHeld{noEnter.msg}
				}
				var notAt errNotAtPrompt
				if errors.As(err, &notAt) {
					return n, errHeld{notAt.msg + "，没有写入"}
				}
				return n, err
			}
			n++
			if err := q.completePTY(run, it, true, ""); err != nil {
				return n, err
			}
			if id != "" {
				return n, nil
			}
		}
	}()
	v := s.queue.view(run, q, t)
	var item *queueItem
	if i := indexOf(q.doc.Items, id); id != "" && i >= 0 && q.doc.Items[i].Native != nil {
		row := q.doc.Items[i]
		item = &row
	}
	q.mu.Unlock()
	s.queue.changed(run, terms)
	if err != nil {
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
