package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/events"
	"loom/internal/notify"
	"loom/internal/ptyd"
)

type agentEvent struct {
	Wakes bool `json:"wakes,omitempty"` // pending terminal messages changed; no working state

	Run      string `json:"run"`
	WS       string `json:"ws"`
	Revision string `json:"revision,omitempty"`
	State    string `json:"state,omitempty"`
	Unread   bool   `json:"unread,omitempty"`
	// UnreadReplies is the done-unread card's confirmed unread final reply
	// count; omitted when read or unconfirmed.
	UnreadReplies int       `json:"unreadReplies,omitempty"`
	Attention     int       `json:"attention,omitempty"`
	Stuck         bool      `json:"stuck,omitempty"`
	Compacting    bool      `json:"compacting,omitempty"`
	CompactingAt  time.Time `json:"compactingAt,omitzero"`
	Removed       bool      `json:"removed,omitempty"`
	Snapshot      bool      `json:"snapshot,omitempty"`
	// Title also carries the managed card's resolved title, so title-only
	// changes publish even when the transcript revision is unchanged.
	// Terminal/Title/Pinned carry a user rename of a terminal that is not a
	// managed Agent (a CLI started by hand). TerminalState instead reports the
	// one-way Agent→shell transition; both have Run empty and use the event
	// socket already open in every window.
	Terminal      string `json:"terminal,omitempty"`
	TerminalState bool   `json:"terminalState,omitempty"`
	Title         string `json:"title,omitempty"`
	Pinned        *bool  `json:"pinned,omitempty"`
	ptyRestarted  bool   // internal cause, delivered before Removed
	// BrowserAsk is the identity of the run's pending browser ask-user
	// question (B-01). It changes when the reminder starts while the state
	// stays waiting, so the Mac shell refreshes its snapshot then too.
	BrowserAsk string `json:"browserAsk,omitempty"`
	// PhoneWait is the stable identity of a pending phone hand-back wait.
	PhoneWait string `json:"phoneWait,omitempty"`
	// at is the displayed state clock (StateStartedAt). A previous wait can
	// hold it ahead of the native completion or failure carried by notice.
	// It is data, not identity (see sameAs): a generic engine=other Agent's
	// working state starts at its latest terminal output, which moves with
	// every burst of output while nothing a subscriber shows has changed.
	at time.Time
	// The notifier can consume this event after the view has advanced.
	notice *notify.AgentStateEvidence
	// stuckAt is when a stuck run started looking stuck (EX1-09); data, not
	// identity, like at.
	stuckAt time.Time
	// PlanDone/PlanTotal are the lead's plan progress (api.md v1.40). They are
	// part of the event identity, so an unchanged plan adds no event. The
	// zero done count is still meaningful when a plan exists; MarshalJSON
	// emits both fields whenever PlanTotal is non-zero.
	PlanDone  int `json:"planDone,omitempty"`
	PlanTotal int `json:"planTotal,omitempty"`
	// Launch says the workspace's pending Agent launches changed (FT72-02);
	// Run stays empty and the page re-reads GET /api/launches.
	Launch bool `json:"launch,omitempty"`
	// External invalidates the native attention snapshot; it never changes a
	// managed Agent's state or starts external-session observation.
	External bool `json:"external,omitempty"`
	// overlap changes when another run starts or stops sharing a file with
	// this one (FT10-03); the page re-reads the listing on the event.
	overlap string
	// notices: the run's checkout notices changed (FT33-03/04).
	notices string
	// waitingIDs identifies the unread questions even when Unread stays true.
	waitingIDs string
	// A relaunch can reuse the last revision and displayed state.
	launch agentLaunch
	// rawJSON caches pre-marshaled JSON when fanned out to multiple subscribers.
	rawJSON string
	// A listing establishes membership before the per-run views are read.
	// Neither position is part of the wire event or its identity.
	listed, order uint64
}

func (e agentEvent) card() bool { return e.Revision != "" || e.State != "" }

func (e agentEvent) runEvent() bool {
	return e.Run != "" && (e.card() || e.Removed || e.ptyRestarted)
}

// agentEventSent remembers the state events already written to one events
// socket. A connection sends its initial snapshot, while the hub's poll starts
// at subscribe and can publish the very same event right after the snapshot.
type agentEventSent map[string]agentEvent

func (s agentEventSent) duplicate(ev agentEvent) bool {
	if ev.Revision == "" || ev.Removed || ev.ptyRestarted || ev.Terminal != "" {
		return false // a bare signal, a removal, a PTY restart or a rename is never identical
	}
	prev, ok := s[ev.Run]
	return ok && prev.sameAs(ev)
}

// sameAs compares the state sent to the events socket.
func (e agentEvent) sameAs(o agentEvent) bool {
	if !e.CompactingAt.Equal(o.CompactingAt) {
		return false
	}
	e.CompactingAt, o.CompactingAt = time.Time{}, time.Time{}
	e.at, o.at = time.Time{}, time.Time{}
	e.stuckAt, o.stuckAt = time.Time{}, time.Time{}
	e.notice, o.notice = nil, nil
	e.rawJSON, o.rawJSON = "", ""
	e.Snapshot, o.Snapshot = false, false
	e.listed, o.listed, e.order, o.order = 0, 0, 0, 0
	return e == o
}

// The notifier also distinguishes a new question and a short turn that
// completed between two polls. Working output time alone is still noise.
func (e agentEvent) sameObservation(o agentEvent) bool {
	return e.sameAs(o) && e.sameNotice(o)
}

// Compare notification evidence independently of title and revision changes.
// The caller has already matched the state.
func (e agentEvent) sameNotice(o agentEvent) bool {
	switch e.State {
	case string(state.Done):
		a, b := e.notification(), o.notification()
		if a.DoneOffset != 0 || b.DoneOffset != 0 {
			return a.Terminal == b.Terminal && a.DoneOffset == b.DoneOffset && a.SuppressDone == b.SuppressDone
		}
		return e.at.Equal(o.at) && a.NativeAt.Equal(b.NativeAt) && a.SuppressDone == b.SuppressDone
	case string(state.Error):
		return e.notification().NativeAt.Equal(o.notification().NativeAt)
	case string(state.Waiting):
		return slices.EqualFunc(e.notification().Questions, o.notification().Questions, func(a, b notify.AgentQuestion) bool {
			return a.ID == b.ID && a.At.Equal(b.At)
		})
	}
	return true
}

func (e agentEvent) notification() notify.AgentStateEvidence {
	if e.notice != nil {
		return *e.notice
	}
	return notify.AgentStateEvidence{}
}

func (e agentEvent) marshalBytes() ([]byte, error) {
	if e.rawJSON != "" {
		return []byte(e.rawJSON), nil
	}
	return json.Marshal(e)
}

func (s agentEventSent) record(ev agentEvent) {
	switch {
	case ev.Removed:
		delete(s, ev.Run)
	case ev.Terminal != "":
		// Title events are one-shot and must not erase a run's revision.
	case ev.card() && !ev.ptyRestarted:
		ev.notice, ev.rawJSON = nil, "" // not needed to compare future cards
		s[ev.Run] = ev
	}
}

// A snapshot and the live queue overlap. Keep the newest observation of each
// live run, plus a bounded history of removals for the same overlap. A bare
// invalidation is neither a new card nor evidence that a run came back.
type agentEventCursor struct {
	live    agentEventSent
	removed map[string]uint64
	recent  []string
}

func (c *agentEventCursor) known() map[string]string {
	known := make(map[string]string, len(c.live))
	for run, ev := range c.live {
		known[run] = ev.WS
	}
	return known
}

func (c *agentEventCursor) accept(ev agentEvent, socket bool) bool {
	if !ev.runEvent() {
		return true
	}
	goneAt, gone := c.removed[ev.Run]
	prev := c.live[ev.Run]
	covered := prev.order
	if ev.Removed {
		if !sameChatLaunch(prev.launch.id, ev.launch.id) || prev.WS != "" && ev.WS != "" && prev.WS != ev.WS {
			return false
		}
		covered = cmp.Or(prev.listed, prev.order) // a view cannot supersede a removal after List
	}
	if !ev.ptyRestarted && ev.order != 0 && ev.order <= max(covered, goneAt) {
		return false
	}
	if ev.Removed {
		if !c.remove(ev) {
			return false
		}
	} else if gone {
		// A restart also proves that the old PTY saw this run working,
		// even if the restored card was compressed away.
		c.revive(ev.Run)
	}
	if c.live == nil {
		c.live = agentEventSent{}
	}
	// Advance the watermark even when the rendered card did not change.
	duplicate := socket && c.live.duplicate(ev)
	c.live.record(ev)
	return !duplicate
}

func (c *agentEventCursor) remove(ev agentEvent) bool {
	if at, gone := c.removed[ev.Run]; gone {
		// A second removal can overtake a slow card publication too.
		c.removed[ev.Run] = max(at, ev.order)
		return false
	}
	if c.removed == nil {
		c.removed = make(map[string]uint64)
	}
	if len(c.recent) == agentsQueue {
		delete(c.removed, c.recent[0])
		c.recent = c.recent[1:]
	}
	c.removed[ev.Run] = ev.order
	c.recent = append(c.recent, ev.Run)
	return true
}

func (c *agentEventCursor) revive(run string) {
	delete(c.removed, run)
	i := slices.Index(c.recent, run)
	c.recent = slices.Delete(c.recent, i, i+1)
}

// MarshalJSON keeps planDone when it is 0 but a plan exists. Plain omitempty
// would drop the field and make "0 of 3" look like "no plan".
func (e agentEvent) MarshalJSON() ([]byte, error) {
	type plain agentEvent
	if e.PlanTotal <= 0 {
		return json.Marshal(plain(e))
	}
	return json.Marshal(struct {
		plain
		PlanDone  int `json:"planDone"`
		PlanTotal int `json:"planTotal"`
	}{plain: plain(e), PlanDone: e.PlanDone, PlanTotal: e.PlanTotal})
}

func newAgentEvent(run, ws string, v teamView) agentEvent {
	ev := agentEvent{Run: run, WS: ws, Revision: v.Revision, Title: v.Title, State: string(v.State), Unread: v.Unread, UnreadReplies: v.UnreadReplies, Attention: v.Attention, Stuck: v.Stuck != nil && v.Stuck.Suspected, Compacting: v.Compacting, CompactingAt: compactingTime(v.Compacting, v.CompactingAt), at: v.StateStartedAt, overlap: overlapKey(v.Overlaps), notices: noticeKey(v.Checkout)}
	ev.waitingIDs = strings.Join(v.WaitingIDs, "\x00")
	if ev.Stuck {
		ev.stuckAt = v.Stuck.Since
	}
	if v.Plan != nil {
		ev.PlanDone, ev.PlanTotal = v.Plan.Done, v.Plan.Total
	}
	if len(v.Asks) > 0 {
		ask := v.Asks[0]
		switch ask.Kind {
		case "browser":
			ev.BrowserAsk = ask.QuestionID
		case "phone":
			ev.PhoneWait = ask.QuestionID
		}
		if v.State == state.Waiting {
			questions := make([]notify.AgentQuestion, 0, len(v.Asks))
			for _, q := range v.Asks {
				if q.ownsRunner {
					continue
				}
				at := q.At
				if at.IsZero() && len(v.Asks) == 1 {
					at = v.StateStartedAt
				}
				questions = append(questions, notify.AgentQuestion{
					ID: q.QuestionID, At: at, Text: q.Text, Browser: q.Kind == "browser", Async: q.Async,
				})
			}
			ev.notice = &notify.AgentStateEvidence{Questions: questions}
		}
	}
	switch v.State {
	case state.Error:
		ev.notice = &notify.AgentStateEvidence{NativeAt: v.ErrorAt, Error: v.Error, Text: v.Text}
	case state.Done:
		// The displayed state clock can be held ahead by a member's wait.
		ev.notice = &notify.AgentStateEvidence{
			NativeAt: v.observed.At, Reply: v.Reply, SuppressDone: v.Interrupted || v.autoContinueHeld || v.doneFromReset(),
		}
	}
	return ev
}

// close stops the poll and pending resyncs; Server.Close joins the poll.
func (h *agentHub) close() {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	h.closed = true
	clear(h.subs)
	if h.stop != nil {
		h.stop()
		h.stop = nil
	}
}

type agentStreamKind uint8

const (
	agentFeedEvents agentStreamKind = iota
	agentWatchState
	agentWatchStuck
	agentWatchSnapshots
)

// On overflow the subscriber rebuilds cards from List. Keep invalidations
// that List cannot reproduce separately until the consumer takes the batch.
type agentSub struct {
	C      chan agentEvent
	Resync chan struct{}
	flush  chan struct{} // deliver signals while List waits for a retry tick
	ws     string
	kind   agentStreamKind
	since  uint64 // the initial listing supersedes earlier cards

	// Guarded by agentHub.subMu.
	retry   bool
	pending map[agentSignal]agentEvent
	full    bool
	// A run may disappear after this reader saw it but before the next poll.
	unpolled map[string]agentMembership
	// A slow snapshot reader must not fetch a restored run through an
	// earlier card. Keep the last queued removal until it is consumed.
	removals map[string]agentMembership

	// Owned by the single consumer.
	cursor       agentEventCursor
	afterRemoval map[uint64][]AgentSnapshot // live Stops first seen by a concurrent List
	overflowed   bool                       // even the coalesced signals exceeded agentsQueue
}

type agentMembership struct {
	ws, launch string
	order      uint64
}

func (sub *agentSub) noteRunLocked(run, ws, launch string, order uint64) {
	if sub.unpolled == nil {
		sub.unpolled = make(map[string]agentMembership)
	}
	if sub.unpolled[run].order < order {
		sub.unpolled[run] = agentMembership{ws, launch, order}
	}
}

type agentSignal struct {
	ws, run, terminal                               string
	launch, wakes, terminalState, external, removed bool
	// Restart and removal are ordered transitions, including when the
	// same run is restored and interrupted again within one batch.
	transition uint64
}

func (sub *agentSub) remember(ev agentEvent) {
	key := agentSignal{ws: ev.WS, run: ev.Run, terminal: ev.Terminal,
		launch: ev.Launch, wakes: ev.Wakes, terminalState: ev.TerminalState, external: ev.External, removed: ev.Removed}
	if sub.kind == agentWatchSnapshots {
		switch {
		case ev.Removed:
			key.transition = ev.order
		case ev.Run != "" && ev.Revision == "":
			key = agentSignal{run: ev.Run} // force a fresh read even at the same revision
		default:
			return // List recovers progress, the Stop queue retains completions.
		}
	} else if sub.kind == agentWatchState {
		if ev.State == "" && !ev.Removed && !ev.ptyRestarted {
			return
		}
		// Only the last interval for this run is replaceable. A return to
		// work rearms the next wait, even if List misses that transition.
		key = agentSignal{run: ev.Run}
		if prev, ok := sub.pending[key]; ok {
			if prev.order >= ev.order {
				return
			}
			replace := prev.Removed && ev.Removed ||
				prev.State == string(state.Working) && (ev.State == prev.State || ev.Removed || ev.ptyRestarted)
			if prev.State != "" && prev.State == ev.State && prev.launch == ev.launch && prev.at.Equal(ev.at) && prev.sameNotice(ev) {
				ev.notice = prev.notice // first evidence, latest order
			} else if !replace {
				delete(sub.pending, key)
				sub.pending[agentSignal{run: ev.Run, transition: prev.order}] = prev
			}
		}
	} else if sub.kind == agentWatchStuck {
		// List cannot reconstruct a recovery followed by another stuck
		// interval. Keep the first sight and each change, including removal.
		if ev.ptyRestarted {
			return // the following removal resets this listener's baseline
		}
		key.removed = false
		if prev, ok := sub.pending[key]; ok {
			if prev.order >= ev.order {
				return
			}
			if prev.Stuck != ev.Stuck || prev.Removed != ev.Removed {
				delete(sub.pending, key)
				sub.pending[agentSignal{run: ev.Run, transition: prev.order}] = prev
			} else {
				ev.stuckAt = prev.stuckAt
			}
		}
	} else if ev.card() || ev.ptyRestarted {
		gone := agentSignal{ws: ev.WS, run: ev.Run, removed: true}
		if prev, ok := sub.pending[gone]; ok && prev.order < ev.order {
			// A restored card supersedes a pending socket removal.
			delete(sub.pending, gone)
			if ev.ptyRestarted {
				gone.transition = prev.order
				sub.pending[gone] = prev
			}
		}
		if !ev.ptyRestarted {
			return // socket cards are recoverable from List
		}
		key.transition = ev.order
	}
	if _, exists := sub.pending[key]; !exists && len(sub.pending) == agentsQueue {
		sub.full = true
		return
	}
	if sub.kind == agentWatchSnapshots && ev.Removed {
		sub.removals[ev.Run] = agentMembership{ev.WS, ev.launch.id, ev.order}
	}
	sub.pending[key] = ev // latest title (including unpin) per terminal
}

func (h *agentHub) subscribe() (*agentSub, func()) {
	return h.subscribeFor("", agentFeedEvents)
}

func (h *agentHub) subscribeFor(ws string, kind agentStreamKind) (*agentSub, func()) {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	sub := &agentSub{C: make(chan agentEvent, 64), Resync: make(chan struct{}, 1),
		flush: make(chan struct{}, 1), ws: ws, kind: kind}
	if kind == agentFeedEvents || kind == agentWatchSnapshots {
		sub.since = h.eventOrder.Load()
	}
	if kind == agentWatchSnapshots {
		sub.removals = make(map[string]agentMembership)
	}
	h.subs[sub] = struct{}{}
	if h.stop == nil && !h.closed {
		ctx, stop := context.WithCancel(h.s.ctx)
		if h.s.goBG(func() { h.poll(ctx) }) {
			h.stop = stop
		} else {
			stop()
		}
	}
	return sub, func() {
		h.subMu.Lock()
		defer h.subMu.Unlock()
		delete(h.subs, sub)
		if len(h.subs) == 0 && h.stop != nil {
			h.stop()
			h.stop = nil
		}
	}
}

// Closing a feed retires the last poll before the next Open, even when
// its reader is still returning from List or a slow callback.
func (h *agentHub) subscribeContext(kind agentStreamKind) (context.Context, *agentSub, func()) {
	ctx, cancel := context.WithCancel(h.s.ctx)
	sub, unsubscribe := h.subscribeFor("", kind)
	return ctx, sub, sync.OnceFunc(func() {
		cancel()
		unsubscribe()
	})
}

// polling reports whether the poll runs (someone listens to the events).
func (h *agentHub) polling() bool {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	return h.stop != nil
}

func (h *agentHub) publish(ev agentEvent) {
	h.publishFrom(nil, ev)
}

// The last unsubscribe cancels the poll under subMu. Check its own Done
// channel under the same lock as the enqueue, even after a new poll starts.
// Publications independent of a poll use a nil channel.
func (h *agentHub) publishFrom(done <-chan struct{}, ev agentEvent) {
	h.subMu.Lock()
	n := len(h.subs)
	h.subMu.Unlock()
	if n > 1 && !ev.External && ev.rawJSON == "" {
		if b, err := json.Marshal(ev); err == nil {
			ev.rawJSON = string(b)
		}
	}
	h.subMu.Lock()
	defer h.subMu.Unlock()
	select {
	case <-done:
		return
	default:
	}
	if ev.order == 0 {
		ev.order = h.eventOrder.Add(1)
	}
	for sub := range h.subs {
		if sub.ws != "" && ev.WS != sub.ws || ev.card() && ev.order <= sub.since {
			continue
		}
		switch sub.kind {
		case agentWatchState, agentWatchStuck:
			if !ev.runEvent() {
				continue
			}
		case agentWatchSnapshots:
			if ev.ptyRestarted {
				continue // the cause is followed by a removal, not a new snapshot
			}
		}
		if ev.Removed {
			if seen := sub.unpolled[ev.Run]; seen.order <= ev.order && sameChatLaunch(seen.launch, ev.launch.id) {
				delete(sub.unpolled, ev.Run)
			}
		} else if done == nil && ev.card() {
			sub.noteRunLocked(ev.Run, ev.WS, ev.launch.id, ev.order)
		}
		sub.enqueueLocked(ev)
	}
}

func (sub *agentSub) enqueueLocked(ev agentEvent) {
	if sub.pending == nil {
		select {
		case sub.C <- ev:
			if sub.kind == agentWatchSnapshots && ev.Removed {
				sub.removals[ev.Run] = agentMembership{ev.WS, ev.launch.id, ev.order}
			}
			return
		default:
		}
		// Fold the queued prefix before the new event. Subsequent
		// publications join this batch, never overtaking an older signal.
		sub.pending = make(map[agentSignal]agentEvent)
		sub.drain(func(queued agentEvent) bool {
			sub.remember(queued)
			return true
		})
		sub.requestResyncLocked()
	}
	sub.remember(ev)
}

// Only a successful List started after a reader's observation can take
// over the run or confirm its absence. Other subscribers never saw it.
func (h *agentHub) reconcileListings(ctx context.Context, cut uint64, last map[string]agentEvent, retired map[string]model.Manifest) {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	for sub := range h.subs {
		for run, seen := range sub.unpolled {
			if seen.order >= cut {
				continue
			}
			if m, ok := retired[run]; ok && matchesAgentObservation(seen.ws, seen.launch, m) {
				continue // obsolete terminal, replacement still pending
			}
			if cur, ok := last[run]; !ok || cur.WS != seen.ws {
				sub.enqueueLocked(agentEvent{Run: run, WS: seen.ws, launch: agentLaunch{id: seen.launch},
					Removed: true, order: h.eventOrder.Add(1)})
			}
			delete(sub.unpolled, run)
		}
	}
}

func (sub *agentSub) requestResyncLocked() {
	wake := sub.Resync
	if sub.retry {
		wake = sub.flush
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// Consume at most the current prefix. An overflow may concurrently move
// the rest of it into pending.
func (sub *agentSub) drain(emit func(agentEvent) bool) bool {
	for range len(sub.C) {
		select {
		case ev := <-sub.C:
			if !emit(ev) {
				return false
			}
		default:
			return true
		}
	}
	return true
}

// A dropped removal can be a run's last event. Use the existing poll clock
// even on a quiet hub. Unsubscribing removes the retry with the subscriber.
func (h *agentHub) retryResyncsFrom(done <-chan struct{}) {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	select {
	case <-done:
		return
	default:
	}
	for sub := range h.subs {
		if sub.retry {
			sub.retry = false
			sub.requestResyncLocked()
		}
	}
}

// listFor shares retry scheduling between card and native snapshot streams.
// An initial, synchronous read (sub == nil) reports the error to its caller.
func (h *agentHub) listFor(ctx context.Context, sub *agentSub) ([]ptyd.Info, int, int, error) {
	list, pid, unclaimed, err := h.listWithUnclaimed(ctx)
	if ctx.Err() != nil {
		return nil, 0, 0, ctx.Err()
	}
	if err == nil && unclaimed > 0 && len(list) == 0 {
		err = ptyd.ErrUnavailable
	}
	if err == nil {
		if unclaimed > 0 && sub != nil {
			h.subMu.Lock()
			sub.retry = true
			h.subMu.Unlock()
		}
		return list, pid, unclaimed, nil
	}
	if sub == nil {
		return list, pid, unclaimed, err
	}
	// Fold any overflow during the failed List into the delayed retry.
	h.subMu.Lock()
	sub.retry = true
	select {
	case <-sub.Resync:
	default:
	}
	if sub.pending != nil {
		sub.requestResyncLocked()
	}
	h.subMu.Unlock()
	return nil, 0, 0, err
}

func (h *agentHub) takeSignals(sub *agentSub, ws string, refresh bool) []agentEvent {
	h.subMu.Lock()
	pending, full := sub.pending, sub.full
	sub.pending, sub.full = nil, false
	if refresh {
		// The upcoming List also covers overflow while the prefix drained.
		select {
		case <-sub.Resync:
		default:
		}
	}
	select {
	case <-sub.flush:
	default:
	}
	h.subMu.Unlock()
	if full {
		sub.overflowed = true
		log.Printf("agent event subscriber exceeded %d pending signals", agentsQueue)
	}
	out := make([]agentEvent, 0, len(pending))
	for _, ev := range pending {
		if ws == "" || ev.WS == ws {
			out = append(out, ev)
		}
	}
	slices.SortFunc(out, func(a, b agentEvent) int { return cmp.Compare(a.order, b.order) })
	return out
}

func (h *agentHub) sendCards(ctx context.Context, sub *agentSub, ws string, known map[string]string, pending []agentEvent, initialSnapshot bool, emit func(agentEvent) bool) bool {
	if ctx.Err() != nil {
		return true
	}
	cut := h.eventOrder.Add(1)
	list, pid, unclaimed, err := h.listFor(ctx, sub)
	for _, ev := range pending {
		// Confirm a dropped removal of a known card on a successful
		// retry. A restart and its removal are already definitive.
		if _, seen := known[ev.Run]; err != nil && ev.Removed && seen {
			continue
		}
		if ev.Removed || ev.ptyRestarted {
			delete(known, ev.Run)
		}
		if !emit(ev) {
			return false
		}
	}
	if err != nil {
		return true
	}
	// A delayed List may still name the previous terminal. Retire the
	// reader's card only when it too belongs to the old launch.
	stale := func(run string) {
		if prev, ok := sub.cursor.live[run]; ok {
			if m, err := h.manifestContext(ctx, run); err == nil && matchesAgentObservation(prev.WS, prev.launch.id, m) {
				delete(known, run)
			}
		}
	}
	terms := h.s.filterAgentCards(ctx, list, stale)
	wait := time.Now().Add(firstLoadWait)
	for run, info := range terms {
		if ws != "" && info.WS != ws {
			continue
		}
		if !h.ensureLoadedByContext(ctx, run, wait) {
			continue // its first read is running; the poll publishes it
		}
		ev := agentEvent{WS: info.WS}
		if _, _, err := h.teamWithEvent(ctx, run, info.ID, &info, pid, false, &ev); err != nil {
			if err == errNoAgent {
				delete(terms, run)
				stale(run)
			}
			continue
		}
		if sub.kind != agentFeedEvents {
			// Observers must see the old PTY's restart and removal before
			// the restored run. Live events since List already cover it.
			if !sub.drain(emit) {
				return false
			}
			if len(sub.Resync) != 0 {
				return true // another overflow, deliver its causes first
			}
			if sub.cursor.live[run].order >= cut || sub.cursor.removed[run] >= cut {
				continue
			}
		}
		ev.listed = cut
		if initialSnapshot {
			ev.Snapshot = true
			ev.rawJSON = ""
		}
		h.subMu.Lock()
		sub.noteRunLocked(run, ev.WS, ev.launch.id, ev.order)
		h.subMu.Unlock()
		if !emit(ev) {
			return false
		}
	}
	// A real removal may have arrived during List, preceded by a restart
	// reason. Never synthesize a removal ahead of that pair.
	for run := range terms {
		delete(known, run)
	}
	if unclaimed > 0 {
		clear(known)
	}
	if len(known) == 0 && len(sub.C) == 0 {
		return true
	}
	h.subMu.Lock()
	tail := make([]agentEvent, 0, len(sub.C))
	for range len(sub.C) {
		ev := <-sub.C
		if ws == "" || ev.WS == ws {
			tail = append(tail, ev)
			if ev.Removed || ev.ptyRestarted {
				delete(known, ev.Run)
			}
		}
	}
	for _, ev := range sub.pending {
		if ev.Removed || ev.ptyRestarted {
			delete(known, ev.Run)
		}
	}
	h.subMu.Unlock()
	// A queued card covered by the snapshot proves the run came back
	// after any preceding removal. A removal after that card still wins.
	for _, ev := range tail {
		prev := sub.cursor.live[ev.Run]
		if ev.card() && prev.listed >= cut && prev.listed < ev.order && ev.order <= prev.order {
			prev.listed = ev.order
			sub.cursor.live[ev.Run] = prev
		}
	}
	for run, w := range known {
		if !emit(agentEvent{Run: run, WS: w, Removed: true, order: cut}) {
			return false
		}
	}
	for _, ev := range tail {
		if !emit(ev) {
			return false
		}
	}
	return true
}

// OnAgentState subscribes to the existing Agent state event stream (the same
// events /api/agents/events and the sidebar use) and returns its stop
// function. Registering a listener starts the hub's existing poll; no new
// process scanner is added. Automatic workspace checkpoints use this.
func (s *Server) OnAgentState(fn func(ws, run, state string, at time.Time)) func() {
	return s.OnAgentNotification(func(ws, run, state string, at time.Time, _ notify.AgentStateEvidence) {
		if fn != nil {
			fn(ws, run, state, at)
		}
	})
}

// OnAgentNotification delivers the state and its evidence from the same hub event.
func (s *Server) OnAgentNotification(fn func(ws, run, state string, at time.Time, evidence notify.AgentStateEvidence)) func() {
	return s.watchAgentEvents(agentWatchState, func(ev agentEvent) {
		if fn == nil {
			return
		}
		switch {
		case ev.ptyRestarted:
			fn(ev.WS, ev.Run, "ptyd-restarted", ev.at, ev.notification())
		case ev.Removed:
			fn(ev.WS, ev.Run, "", time.Time{}, ev.notification())
		case ev.State != "":
			fn(ev.WS, ev.Run, ev.State, ev.at, ev.notification())
		}
	})
}

// OnAgentStuck reports a run turning suspected stuck or looping (EX1-09), on
// the same event stream as OnAgentState: the event's stuck flag going from
// off to on, with when the run started looking stuck (for the text only).
// What the subscriber finds when it starts (a snapshot of every run) or on
// a run's first sight is the baseline: a run already stuck then never fires
// for that suspicion, however old or new its start (BG368-01).
func (s *Server) OnAgentStuck(fn func(ws, run string, since time.Time)) func() {
	stuck := map[string]bool{}
	return s.watchAgentEvents(agentWatchStuck, func(ev agentEvent) {
		if ev.Removed {
			delete(stuck, ev.Run)
			return
		}
		if ev.State == "" && ev.Revision == "" {
			return // not a state event
		}
		was, seen := stuck[ev.Run]
		stuck[ev.Run] = ev.Stuck
		if seen && ev.Stuck && !was && fn != nil {
			fn(ev.WS, ev.Run, ev.stuckAt)
		}
	})
}

// watchAgentEvents keeps the same subscription lifetime for state and stuck
// listeners. The latter needs a baseline even when the poll is already running.
func (s *Server) watchAgentEvents(kind agentStreamKind, fn func(agentEvent)) func() {
	ctx, sub, stop := s.agents.subscribeContext(kind)
	if !s.goBG(func() {
		defer stop()
		s.consumeAgentEvents(ctx, sub, "", kind == agentWatchStuck, func(ev agentEvent) bool {
			fn(ev)
			return true
		}, nil)
	}) {
		stop()
	}
	return stop
}

// stuckNoticeText is agent.stuck's body, the sidebar's words (usage.js
// stuckText) without its live clock.
func stuckNoticeText(v *stuckView, now time.Time) string {
	if v == nil || !v.Suspected {
		return ""
	}
	if v.Reason == "loop" {
		action := v.Action
		if action == "" {
			action = "同一操作"
		}
		return fmt.Sprintf("疑似原地打转 · %s 失败 %d 次", action, v.Failures)
	}
	minutes := int(now.Sub(v.Since).Minutes())
	if v.Since.IsZero() {
		minutes = v.Seconds / 60
	}
	if minutes < 1 {
		minutes = 1
	}
	if v.Reason == "silent" {
		return fmt.Sprintf("疑似卡住 · %d 分钟没有 hook 也没有输出", minutes)
	}
	return fmt.Sprintf("疑似卡住 · 已用 %d 分钟", minutes)
}

type unmanagedFingerprint struct {
	ws                 string
	engine             string
	sessionKey         string
	ownerPID           int
	ownerStart         string
	cwd                string
	title              string
	state              string
	unread             bool
	waitingIDs         string
	hasAsk             bool
	askQuestionID      string
	askPlainText       bool
	backgroundCommands int
	backgroundNames    string
	workflows          string
	activeMembers      int
	waitingMembers     int
	endedMembers       int
	memberSummary      string
	userTurns          int
	lastUserTurnID     string
	messageOrder       uint64
	model              string
	compacting         bool
	compactingAt       time.Time
	effort             string
}

func normalizedCompactingAt(compacting bool, at time.Time) time.Time {
	if !compacting || at.IsZero() {
		return time.Time{}
	}
	return at.UTC().Round(0)
}

func fingerprintUnmanaged(ws string, u *terminalUnmanaged) unmanagedFingerprint {
	fp := unmanagedFingerprint{
		ws:                 ws,
		engine:             u.Engine,
		sessionKey:         u.Session.key(),
		ownerPID:           u.ownerPID,
		ownerStart:         u.ownerStart,
		cwd:                u.CWD,
		title:              u.Title,
		state:              u.State,
		unread:             u.Unread,
		waitingIDs:         strings.Join(u.WaitingIDs, "\x00"),
		hasAsk:             u.Ask != nil,
		backgroundCommands: u.BackgroundCommands,
		backgroundNames:    strings.Join(u.BackgroundNames, "\x00"),
		userTurns:          u.userTurns,
		lastUserTurnID:     u.lastUserTurnID,
		messageOrder:       u.messageOrder,
		compacting:         u.Compacting,
		compactingAt:       normalizedCompactingAt(u.Compacting, u.CompactingAt),
		effort:             u.Effort,
	}
	if u.Usage != nil {
		fp.model = u.Usage.Model
	}
	if u.Ask != nil {
		fp.askQuestionID = u.Ask.QuestionID
		fp.askPlainText = u.Ask.PlainText
	}
	if u.identity.PID != 0 {
		fp.ownerPID = u.identity.PID
		fp.ownerStart = u.identity.Start
	}
	if len(u.Workflows) > 0 {
		var wb strings.Builder
		for _, w := range u.Workflows {
			fmt.Fprintf(&wb, "%s:%s:%d/%d/%d/%d;", w.ID, w.Status, w.Phase, w.Done, w.Failed, w.Agents)
		}
		fp.workflows = wb.String()
	}
	if len(u.Members) > 0 {
		var mb strings.Builder
		for _, m := range u.Members {
			switch {
			case m.Status == model.Active:
				fp.activeMembers++
				fmt.Fprintf(&mb, "%s:%s:%v:%s:%s;", m.ID, m.Status, m.Ask, m.Workflow, m.Phase)
			case m.Status == model.Waiting || (!m.Status.Ended() && m.Ask):
				fp.waitingMembers++
				fmt.Fprintf(&mb, "%s:%s:%v:%s:%s;", m.ID, m.Status, m.Ask, m.Workflow, m.Phase)
			default:
				fp.endedMembers++
			}
		}
		fp.memberSummary = mb.String()
	}
	return fp
}

type unmanagedTracker struct {
	pollDone <-chan struct{}
	seeded   bool
	lastScan time.Time
	last     map[string]unmanagedFingerprint
	lastEmit map[string]time.Time
	pending  map[string]string
}

func (tr *unmanagedTracker) observe(h *agentHub, list []ptyd.Info, now time.Time) {
	tr.observeWith(context.Background(), h, list, now, nil, nil)
}

func (tr *unmanagedTracker) observeWith(ctx context.Context, h *agentHub, list []ptyd.Info, now time.Time, polled map[string]*terminalUnmanaged, procScan *manualRunTitles) {
	throttle := min(time.Second, h.s.timing.PollEvery)
	if throttle <= 0 {
		throttle = time.Second
	}
	if tr.seeded && !tr.lastScan.IsZero() && now.Sub(tr.lastScan) < throttle {
		tr.flushPending(h, now, throttle)
		return
	}
	tr.lastScan = now
	if tr.last == nil {
		tr.last = map[string]unmanagedFingerprint{}
	}
	if tr.lastEmit == nil {
		tr.lastEmit = map[string]time.Time{}
	}
	if tr.pending == nil {
		tr.pending = map[string]string{}
	}
	var matcher *externalWorkspaceMatcher
	var localProcScan manualRunTitles
	if procScan == nil {
		procScan = &localProcScan
	}
	seen := map[string]bool{}
	changed := map[string]string{}
	markWorkspaces := func(wsKey, termID string) {
		for _, ws := range strings.Split(wsKey, "\x00") {
			changed[ws] = termID
		}
	}
	for _, info := range list {
		if !info.Alive || info.PID <= 0 || agentOf(info) != nil {
			continue
		}
		var wsIDs []string
		if info.External && info.WS == "" {
			if matcher == nil {
				m := h.s.newExternalWorkspaceMatcher()
				matcher = &m
			}
			wsIDs = matcher.resolveWorkspaces(info)
			if len(wsIDs) > 0 {
				info.WS = wsIDs[0]
			}
		} else if info.WS != "" {
			wsIDs = []string{info.WS}
		}
		wsKey := strings.Join(wsIDs, "\x00")
		var u *terminalUnmanaged
		var snap *model.Snapshot
		if cached, ok := polled[info.ID]; ok {
			u = cached
		} else {
			procs := h.s.terminalObservations.foreground(info, procScan.foregroundReader())
			var proven *unmanagedNative
			u, proven = h.s.unmanagedPollRead(ctx, info, procs)
			if ctx.Err() != nil {
				return
			}
			if proven != nil {
				snap = proven.Snap
			}
		}
		if u == nil {
			continue
		}
		if u.State == string(state.Waiting) && u.WaitingIDs == nil && u.waitingCurrent == nil && (u.Ask == nil || u.Ask.QuestionID == "") && h.s != nil {
			if snap == nil && u.Session != nil && h.s.ctx != nil {
				if o := h.s.terminalObservations.lookup(info.ID); o != nil {
					o.mu.Lock()
					ms, msOK := o.session, o.sessionOK && o.sessionPID == info.PID
					o.mu.Unlock()
					if msOK {
						if s0, ok := h.s.manualTails.SnapshotContext(ctx, ms); ok {
							snap = &s0
						}
					}
				}
			}
			if !h.s.observeManualWaiting(ctx, info, u, snap, now) {
				return
			}
		}
		seen[info.ID] = true
		fp := fingerprintUnmanaged(wsKey, u)
		if snap != nil && len(snap.Agents) > 0 {
			lead := snap.Agents[0]
			turns := lead.UserTurns
			fp.userTurns = len(turns)
			if n := len(turns); n > 0 {
				fp.lastUserTurnID = turns[n-1].NativeID
			}
			if fp.model == "" {
				fp.model = lead.Usage.Model
			}
			if !fp.compacting {
				fp.compacting = lead.Compacting
			}
			if fp.compacting && fp.compactingAt.IsZero() {
				fp.compactingAt = normalizedCompactingAt(lead.Compacting, lead.CompactingAt)
			}
			if fp.effort == "" {
				fp.effort = lead.Effort
			}
		}
		if fp.cwd == "" {
			fp.cwd = info.CwdNow
		}
		if prev, ok := tr.last[info.ID]; !ok || prev != fp {
			tr.last[info.ID] = fp
			if tr.seeded {
				markWorkspaces(fp.ws, info.ID)
				if ok && prev.ws != fp.ws {
					markWorkspaces(prev.ws, info.ID)
				}
			}
		}
	}
	for id, prev := range tr.last {
		if !seen[id] {
			delete(tr.last, id)
			if tr.seeded {
				markWorkspaces(prev.ws, id)
			}
		}
	}
	tr.seeded = true
	for ws, termID := range changed {
		tr.pending[ws] = termID
	}
	tr.flushPending(h, now, throttle)
}

func (tr *unmanagedTracker) flushPending(h *agentHub, now time.Time, throttle time.Duration) {
	for ws, termID := range tr.pending {
		if last := tr.lastEmit[ws]; !last.IsZero() && now.Sub(last) < throttle {
			continue
		}
		delete(tr.pending, ws)
		tr.lastEmit[ws] = now
		if ws == "" {
			h.publishFrom(tr.pollDone, agentEvent{External: true})
		} else {
			h.publishFrom(tr.pollDone, agentEvent{WS: ws, Terminal: termID, TerminalState: true})
		}
	}
}

// poll watches every agent terminal's team while someone listens, and
// publishes a run when its revision changes or it goes away.
func (h *agentHub) poll(ctx context.Context) {
	type shellRecord struct{ termID, launch string }
	last := map[string]agentEvent{}
	lastTermID := map[string]string{}
	shells := map[string]shellRecord{}
	var pendingPID int
	var pendingSurvived map[string]bool
	var pendingSurvivedAlive map[string]string
	unmanaged := unmanagedTracker{pollDone: ctx.Done()}
	publish := func(ev agentEvent) { h.publishFrom(ctx.Done(), ev) }
	ptyPID := 0
	var nextPoll <-chan time.Time
	for ctx.Err() == nil {
		cut := h.eventOrder.Add(1)
		list, pid, unclaimed, err := h.listWithUnclaimed(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil && unclaimed > 0 && len(list) == 0 {
			// A replacement ptyd is still retrying unclaimed entries from its
			// prior manifest; treat the listing as transiently unavailable.
			err = ptyd.ErrUnavailable
		}
		if err == nil {
			listed := make(map[string]bool, len(list))
			for _, info := range list {
				listed[info.ID] = info.Alive
			}
			if unclaimed == 0 {
				h.s.remotes.keep(listed)
				h.s.terminalObservations.keep(listed)
				h.s.keepSubmitLocks(listed)
			}
			var procScan manualRunTitles
			fg := procScan.foregroundReader()
			var polled map[string]*terminalUnmanaged
			if h.s.continues != nil {
				polled = h.s.continues.observeLocalTerminalErrorsWith(ctx, list, fg)
				if ctx.Err() != nil {
					return
				}
			}
			allTerms := latestAgentTerminals(list)
			var survived map[string]bool
			settledPIDChange := false
			if ptyPID != 0 && pid != ptyPID {
				if pid != pendingPID {
					pendingPID = pid
					pendingSurvived = map[string]bool{}
					pendingSurvivedAlive = map[string]string{}
				}
				// Take the final state from the old PTY's last successful
				// observation before lost runs are forgotten or restored.
				observed := h.observedAtPTYContext(ctx, ptyPID)
				if ctx.Err() != nil {
					return
				}
				survived = map[string]bool{}
				for run, info := range allTerms {
					if !info.Alive {
						continue
					}
					la := listedAgent(info)
					if la == nil {
						continue
					}
					if prevTermID := lastTermID[run]; prevTermID != "" && info.ID == prevTermID {
						prevLaunch := last[run].launch.id
						if sh, ok := shells[run]; ok && sh.termID == info.ID && sh.launch != "" {
							prevLaunch = sh.launch
						}
						if sameChatLaunch(la.Launch, prevLaunch) {
							survived[run] = true
						}
					}
					if !survived[run] {
						if sh, ok := shells[run]; ok && sh.termID == info.ID && endedAgentOf(info) != nil && sameChatLaunch(la.Launch, sh.launch) {
							survived[run] = true
						}
					}
					if !survived[run] {
						if obs, ok := observed[run]; ok && obs.terminals[info.ID] && sameChatLaunch(la.Launch, obs.launch) {
							survived[run] = true
						}
					}
					if survived[run] {
						pendingSurvived[run] = true
						if endedAgentOf(info) == nil && la.Launch != "" {
							pendingSurvivedAlive[run] = la.Launch
						}
					}
				}
				h.migrateWorkingAtPTYContext(ctx, ptyPID, pid, survived)
				if unclaimed == 0 {
					for run := range pendingSurvived {
						survived[run] = true
					}
					for run, ev := range last {
						if _, ok := observed[run]; !ok {
							observed[run] = ptyRunObservation{ws: ev.WS}
						}
					}
					for run, ev := range observed {
						if survived[run] {
							continue
						}
						if ev.working {
							publish(agentEvent{Run: run, WS: ev.ws, ptyRestarted: true, at: time.Now()})
						}
						publish(agentEvent{Run: run, WS: ev.ws, Removed: true, launch: last[run].launch})
						delete(last, run)
						delete(lastTermID, run)
						delete(shells, run)
					}
					for run := range last {
						if !survived[run] {
							delete(last, run)
							delete(lastTermID, run)
						}
					}
					for run := range shells {
						if !survived[run] {
							delete(shells, run)
						}
					}
					if ctx.Err() != nil {
						return
					}
					h.forget(survived)
					ptyPID = pid
					settledPIDChange = true
				}
			} else if ptyPID == 0 && unclaimed == 0 {
				ptyPID = pid
			}
			// A stale terminal retires only its own card. Preserve a
			// replacement the reader or a previous poll already observed.
			retired := map[string]model.Manifest{}
			reject := func(run string) {
				if m, err := h.manifestContext(ctx, run); err == nil {
					retired[run] = m
				}
			}
			if unclaimed == 0 {
				for run := range shells {
					if _, ok := allTerms[run]; !ok {
						delete(shells, run)
					}
				}
			}
			terms := make(map[string]ptyd.Info, len(allTerms))
			for run, info := range allTerms {
				if ctx.Err() != nil {
					return
				}
				if ended := endedAgentOf(info); ended != nil {
					if sh, seen := shells[run]; !seen || sh.termID != info.ID || sh.launch != ended.Launch {
						if h.ptyExitedContext(ctx, run, info) == errNoAgent {
							reject(run)
							continue
						}
						shells[run] = shellRecord{termID: info.ID, launch: ended.Launch}
						lastTermID[run] = info.ID
						if _, ok := last[run]; !ok {
							last[run] = agentEvent{WS: info.WS, launch: agentLaunch{id: ended.Launch}}
						}
						// A state revision alone does not make the page re-read
						// terminals. This lifecycle event turns the existing pane
						// into a shell while the exited Agent card stays readable.
						publish(agentEvent{WS: info.WS, Terminal: info.ID, TerminalState: true})
						if ctx.Err() != nil {
							return
						}
						h.s.agentTerminalEnded(info, false)
					}
					if h.s.releasedShellHasUnmanagedCLIWith(info, fg) {
						continue
					}
				} else {
					delete(shells, run)
					if !info.Alive && h.ptyExitedContext(ctx, run, info) == errNoAgent {
						reject(run)
						continue
					}
				}
				terms[run] = info
				lastTermID[run] = info.ID
			}
			keep := make(map[string]bool, len(terms))
			for run := range terms {
				keep[run] = true
			}
			if unclaimed > 0 {
				for run := range last {
					keep[run] = true
				}
				for run := range shells {
					keep[run] = true
				}
			}
			if ctx.Err() != nil {
				return
			}
			h.markActive(keep)
			alive := map[string]string{} // run → launch alive in this ptyd (UD-02)
			if settledPIDChange {
				for run, launch := range pendingSurvivedAlive {
					alive[run] = launch
				}
				pendingPID = 0
				pendingSurvived = nil
				pendingSurvivedAlive = nil
			}
			stale := false // the listing's ptyd is gone already
			wait := time.Now().Add(firstLoadWait)
			commitRun := func(run, launch string, info ptyd.Info, v teamView, ev agentEvent) {
				if ctx.Err() != nil {
					return
				}
				if info.Alive && !v.processExited && launch != "" {
					alive[run] = launch
				}
				if !last[run].sameObservation(ev) {
					last[run] = ev
					// A turn that settled or made progress clears the
					// consecutive automatic 「继续」 counter; error keeps it.
					h.settleAutoResume(run, v.State)
					publish(ev)
					if ctx.Err() != nil {
						return
					}
					// The run changed state: a queued message may be deliverable.
					h.s.queue.kick(run)
				}
				// A threshold crossed in this tick is announced before the
				// next one; the view's live usage is already in hand. A run
				// that already stopped is evaluated too: a crossing nobody
				// was listening for is recorded once, never lost with it.
				h.evaluateBudget(run, v, time.Now())
			}
			type pendingConfirm struct {
				run, launch string
				info        ptyd.Info
				v           teamView
				ev          agentEvent
			}
			var needConfirm []pendingConfirm
			for run, info := range terms {
				// A first read of a huge rollout runs in the background; the
				// poll keeps serving every other run meanwhile.
				if !h.ensureLoadedByContext(ctx, run, wait) {
					la := listedAgent(info)
					launchID := ""
					if la != nil {
						launchID = la.Launch
					}
					if info.Alive && endedAgentOf(info) == nil && launchID != "" {
						alive[run] = launchID
					}
					if _, ok := last[run]; !ok {
						last[run] = agentEvent{WS: info.WS, launch: agentLaunch{id: launchID}}
					}
					continue
				}
				ev := agentEvent{WS: info.WS}
				v, m, err := h.teamWithEvent(ctx, run, info.ID, &info, pid, false, &ev)
				if err != nil {
					if err == errNoAgent {
						reject(run)
						delete(keep, run)
					}
					continue
				}
				// The listing can have completed just before Close while the
				// wrapper's exit write arrives during team(). Confirm that a
				// process exit belongs to a still-running PTY generation before
				// replacing the old working observation with an exit error.
				// Buffer runs needing confirmation and Ping once after the loop
				// so a ptyd restart occurring mid-loop is still caught.
				if (!info.Alive || v.processExited || v.observed.Interrupted) && !last[run].sameObservation(ev) {
					needConfirm = append(needConfirm, pendingConfirm{run: run, launch: m.LaunchID, info: info, v: v, ev: ev})
					continue
				}
				commitRun(run, m.LaunchID, info, v, ev)
			}
			// An interrupted first read leaves alive incomplete. Keep the
			// previous observation for the next PTY restart.
			if ctx.Err() != nil {
				return
			}
			if len(needConfirm) > 0 {
				current, err := h.s.PTY.PingContext(ctx)
				if ctx.Err() != nil {
					return
				}
				if err != nil || current != pid {
					stale = true
				} else {
					for _, item := range needConfirm {
						commitRun(item.run, item.launch, item.info, item.v, item.ev)
					}
				}
			}
			for run, ev := range last {
				if m, ok := retired[run]; ok && matchesAgentObservation(ev.WS, ev.launch.id, m) {
					keep[run] = true
				}
				if !keep[run] {
					if unclaimed > 0 {
						continue
					}
					delete(last, run)
					delete(lastTermID, run)
					publish(agentEvent{Run: run, WS: ev.WS, Removed: true, launch: ev.launch})
				}
			}
			if unclaimed == 0 {
				h.reconcileListings(ctx, cut, last, retired)
				if ctx.Err() != nil {
					return
				}
				h.prune(keep)
				h.watchCheckouts(keep)
			}
			if ctx.Err() != nil {
				return
			}
			if !stale && unclaimed == 0 {
				// A stale or unclaimed-pending pass would misattribute live Agents.
				h.s.ends.observePTYD(pid, alive, time.Now())
			}
			unmanaged.observeWith(ctx, h, list, time.Now(), polled, &procScan)
			if ctx.Err() == nil {
				h.pollPasses.Add(1)
			}
		}
		// LoadEvery and the unmanaged scan throttle can both equal PollEvery.
		// A fixed ticker can land just before they expire and lose a whole
		// interval. Start the wait after the pass, keeping it across wakes.
		if nextPoll == nil {
			nextPoll = time.After(h.s.timing.PollEvery)
		}
		select {
		case <-ctx.Done():
			return
		case <-nextPoll:
			nextPoll = nil
			h.retryResyncsFrom(ctx.Done())
		case <-h.wake:
		}
	}
}

// agentEvents pushes {run, ws, revision} when a team of the workspace
// changes, {run, ws, removed: true} when its terminal goes away. On connect
// it sends the current revision of every run. The page reads the same stream
// as the "agents" feed of its window socket (agentsFeed); this endpoint
// remains for the Mac shell's menu bar (AttentionHost), one per host.
func (s *Server) agentEvents(w http.ResponseWriter, r *http.Request) {
	ws := r.URL.Query().Get("ws")
	sub, cancel := s.agents.subscribeFor(ws, agentFeedEvents)
	defer cancel()
	conn, err := accept(w, r)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.CloseRead(r.Context())
	// The HTTP server no longer owns an upgraded connection. Closing it
	// also cancels an outstanding List or screen read through CloseRead.
	stop := context.AfterFunc(s.ctx, func() { conn.CloseNow() })
	defer stop()
	var signal func(string) bool
	if ws == "" {
		signal = func(name string) bool { return sendJSON(ctx, conn, map[string]bool{name: true}) == nil }
	}
	if s.streamAgentEvents(ctx, sub, ws, func(ev agentEvent) bool {
		b, err := ev.marshalBytes()
		return err == nil && sendRawJSON(ctx, conn, b) == nil
	}, signal) {
		conn.Close(websocket.StatusNormalClosure, "")
	} else if sub.overflowed {
		conn.Close(websocket.StatusTryAgainLater, events.CodeOverflow)
	}
}

// streamAgentEvents sends the current event of every run of ws (all
// workspaces when ws is empty), then every change, until ctx ends (true) or
// a send fails (false). sub must be subscribed before the snapshot is read,
// so no change between the two is lost.
//
// signal is the Mac shell's (its unscoped socket is its /api/attention
// invalidation): non-nil, the stream also observes the host's Claude
// background jobs (FT149-02) and same-task comparisons (FT56-03), and calls
// signal("background") or signal("race") on a change. A page's stream
// (agentsFeed, or a ws-scoped socket) passes nil and starts neither observer.
func (s *Server) streamAgentEvents(ctx context.Context, sub *agentSub, ws string, send func(agentEvent) bool, signal func(string) bool) bool {
	return s.consumeAgentEvents(ctx, sub, ws, true, send, signal)
}

func (s *Server) consumeAgentEvents(ctx context.Context, sub *agentSub, ws string, initial bool, send func(agentEvent) bool, signal func(string) bool) bool {
	h := s.agents
	emit := func(ev agentEvent) bool {
		if ctx.Err() != nil {
			return true
		}
		if ev.External {
			return signal == nil || signal("external")
		}
		if ws != "" && ev.WS != ws || !sub.cursor.accept(ev, sub.kind == agentFeedEvents) {
			return true
		}
		ev.listed, ev.order = 0, 0
		return send(ev)
	}
	flush := func(refresh bool) bool {
		// A retry can win select against a live signal.
		if !sub.drain(emit) {
			return false
		}
		batch := h.takeSignals(sub, ws, refresh)
		if sub.overflowed && sub.kind == agentFeedEvents {
			return false
		}
		// Deliver signals and restart causes before a potentially slow
		// List. Only a dropped socket removal of a known card needs
		// confirmation. Keep anything following it in order.
		for len(batch) > 0 {
			ev := batch[0]
			if _, seen := sub.cursor.live[ev.Run]; refresh && sub.kind == agentFeedEvents && ev.Removed && seen {
				break
			}
			if !emit(ev) {
				return false
			}
			batch = batch[1:]
		}
		return !refresh || h.sendCards(ctx, sub, ws, sub.cursor.known(), batch, false, emit)
	}
	var raceWake, background <-chan struct{}
	if signal != nil {
		ch, stop := s.races.subscribe()
		defer stop()
		raceWake = ch
	}
	if initial && !h.sendCards(ctx, sub, ws, nil, nil, true, emit) {
		return false
	}
	if signal != nil {
		ch, stop := s.bgWatch.subscribe()
		defer stop()
		background = ch
	}
	for {
		select {
		case <-ctx.Done():
			return true
		case <-background:
			if !signal("background") {
				return false
			}
		case <-sub.Resync:
			if !flush(true) {
				return false
			}
		case <-sub.flush:
			if !flush(false) {
				return false
			}
		case ev := <-sub.C:
			if !emit(ev) {
				return false
			}
		case <-raceWake:
			if !signal("race") {
				return false
			}
		}
	}
}

// agentsQueue bounds the Agent events waiting for one page. The first batch
// is one event per run of every workspace (about 120 B each), so it is sized
// for a few hundred runs; a page that still falls behind gets "overflow" and
// subscribes again for a fresh snapshot.
const agentsQueue = 512

// agentsFeed is the "agents" feed of the window socket: the events of
// /api/agents/events for every workspace, one subscription per window (each
// event names its ws). The snapshot is read by the feed's goroutine after it
// subscribed to the hub, and that goroutine is the only sender, so no live
// event overtakes the snapshot.
type agentsFeed struct{ s *Server }

func (f agentsFeed) Open(req events.Request, sink events.Sink) (events.Subscription, error) {
	s := f.s
	ctx, sub, stop := s.agents.subscribeContext(agentFeedEvents)
	if !s.goBG(func() {
		defer stop()
		s.streamAgentEvents(ctx, sub, "", func(ev agentEvent) bool {
			data, err := ev.marshalBytes()
			return err == nil && sink.Send(data)
		}, nil)
		if sub.overflowed {
			sink.End(events.CodeOverflow, "页面没有及时读取，请重新订阅")
		}
	}) {
		stop()
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	return agentsSub{stop}, nil
}

type agentsSub struct{ cancel context.CancelFunc }

func (a agentsSub) Close() { a.cancel() }

// Inbound: the page sends nothing on this feed.
func (agentsSub) Inbound(json.RawMessage) {}
