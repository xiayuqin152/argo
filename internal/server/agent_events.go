package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/model"
	"loom/internal/agent/state"
	"loom/internal/events"
	"loom/internal/ptyd"
)

type agentEvent struct {
	Wakes bool `json:"wakes,omitempty"` // pending terminal messages changed; no working state

	Run       string `json:"run"`
	WS        string `json:"ws"`
	Revision  string `json:"revision,omitempty"`
	State     string `json:"state,omitempty"`
	Unread    bool   `json:"unread,omitempty"`
	Attention int    `json:"attention,omitempty"`
	Stuck        bool      `json:"stuck,omitempty"`
	Compacting   bool      `json:"compacting,omitempty"`
	CompactingAt time.Time `json:"compactingAt,omitzero"`
	Removed      bool      `json:"removed,omitempty"`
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
	// at is the evidence time of the shown state (StateStartedAt): a waiting
	// run's question time, an error's failure time. Subscribers use it to tell
	// a startup snapshot from a transition that happened after they started.
	// It is data, not identity (see sameAs): a generic engine=other Agent's
	// working state starts at its latest terminal output, which moves with
	// every burst of output while nothing a subscriber shows has changed.
	at time.Time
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
	// rawJSON caches pre-marshaled JSON when fanned out to multiple subscribers.
	rawJSON string
}

// agentEventSent remembers the state events already written to one events
// socket. A connection sends its initial snapshot, while the hub's poll starts
// at subscribe and does not know what that snapshot carried; under load the
// poll can publish the very same revision right after the snapshot. An
// unchanged revision must not make the page render again.
type agentEventSent map[string]agentEvent

func (s agentEventSent) duplicate(ev agentEvent) bool {
	if ev.Revision == "" || ev.Removed || ev.ptyRestarted || ev.Terminal != "" {
		return false // a bare signal, a removal, a PTY restart or a rename is never identical
	}
	prev, ok := s[ev.Run]
	return ok && prev.sameAs(ev)
}

// sameAs reports that two events tell a subscriber the same thing: every field
// but the evidence time at, which travels with an event but never makes one.
func (e agentEvent) sameAs(o agentEvent) bool {
	if !e.CompactingAt.Equal(o.CompactingAt) {
		return false
	}
	e.CompactingAt, o.CompactingAt = time.Time{}, time.Time{}
	e.at, o.at = time.Time{}, time.Time{}
	e.stuckAt, o.stuckAt = time.Time{}, time.Time{}
	e.rawJSON, o.rawJSON = "", ""
	return e == o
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
	case ev.Revision != "" && !ev.ptyRestarted:
		s[ev.Run] = ev
	}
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
	ev := agentEvent{Run: run, WS: ws, Revision: v.Revision, Title: v.Title, State: string(v.State), Unread: v.Unread, Attention: v.Attention, Stuck: v.Stuck != nil && v.Stuck.Suspected, Compacting: v.Compacting, CompactingAt: compactingTime(v.Compacting, v.CompactingAt), at: v.StateStartedAt, overlap: overlapKey(v.Overlaps), notices: noticeKey(v.Checkout)}
	if ev.Stuck {
		ev.stuckAt = v.Stuck.Since
	}
	if v.Plan != nil {
		ev.PlanDone, ev.PlanTotal = v.Plan.Done, v.Plan.Total
	}
	if len(v.Asks) > 0 && v.Asks[0].Kind == "browser" {
		ev.BrowserAsk = v.Asks[0].QuestionID
	}
	if len(v.Asks) > 0 && v.Asks[0].Kind == "phone" {
		ev.PhoneWait = v.Asks[0].QuestionID
	}
	return ev
}

// close stops the poll; Server.Close joins it.
func (h *agentHub) close() {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	h.closed = true
	if h.stop != nil {
		close(h.stop)
		h.stop = nil
	}
}

// agentSub is one subscriber of the hub. C is bounded; when it is full the
// event is dropped and Resync is signalled instead, so the subscriber can
// rebuild its view from current state (resync) rather than keep a stale one.
type agentSub struct {
	C      chan agentEvent
	Resync chan struct{}
}

func (h *agentHub) subscribe() (*agentSub, func()) {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	sub := &agentSub{C: make(chan agentEvent, 64), Resync: make(chan struct{}, 1)}
	h.subs[sub] = struct{}{}
	if h.stop == nil && !h.closed {
		stop := make(chan struct{})
		if h.s.goBG(func() { h.poll(stop) }) {
			h.stop = stop
		}
	}
	return sub, func() {
		h.subMu.Lock()
		defer h.subMu.Unlock()
		delete(h.subs, sub)
		if len(h.subs) == 0 && h.stop != nil {
			close(h.stop)
			h.stop = nil
		}
	}
}

// polling reports whether the poll runs (someone listens to the events).
func (h *agentHub) polling() bool {
	h.subMu.Lock()
	defer h.subMu.Unlock()
	return h.stop != nil
}

func (h *agentHub) publish(ev agentEvent) {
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
	for sub := range h.subs {
		select {
		case sub.C <- ev:
		default:
			select {
			case sub.Resync <- struct{}{}:
			default:
			}
		}
	}
}

// resync drops the events queued for the subscriber and returns the current
// event of every run (filtered by ws when set), plus a Removed event for each
// run in known that no longer exists. known maps run → workspace and is
// updated. The snapshot is read after the drain, so nothing older than it is
// delivered afterwards.
func (h *agentHub) resync(sub *agentSub, ws string, known map[string]string) []agentEvent {
	for {
		select {
		case <-sub.C:
			continue
		default:
		}
		break
	}
	var out []agentEvent
	terms, pid, err := h.s.activeAgentCardTerminalsWithPID()
	if err != nil {
		return nil
	}
	wait := time.Now().Add(firstLoadWait)
	for run, info := range terms {
		if ws != "" && info.WS != ws {
			continue
		}
		if !h.ensureLoadedBy(run, wait) {
			continue // its first read is running; the poll publishes it
		}
		v, _, err := h.teamWithInfo(run, info.ID, &info, pid, false)
		if err != nil {
			continue
		}
		known[run] = info.WS
		out = append(out, newAgentEvent(run, info.WS, v))
	}
	for run, w := range known {
		if _, ok := terms[run]; !ok {
			delete(known, run)
			out = append(out, agentEvent{Run: run, WS: w, Removed: true})
		}
	}
	return out
}

// OnAgentState subscribes to the existing Agent state event stream (the same
// events /api/agents/events and the sidebar use) and returns its stop
// function. Registering a listener starts the hub's existing poll; no new
// process scanner is added. Automatic workspace checkpoints use this.
func (s *Server) OnAgentState(fn func(ws, run, state string, at time.Time)) func() {
	sub, cancel := s.agents.subscribe()
	done := make(chan struct{})
	var once sync.Once
	known := map[string]string{}
	deliver := func(ev agentEvent) {
		if fn == nil || ev.Run == "" { // a terminal rename or a launch-list signal
			return
		}
		if ev.ptyRestarted {
			fn(ev.WS, ev.Run, "ptyd-restarted", ev.at)
			return
		}
		if ev.Removed {
			delete(known, ev.Run)
			fn(ev.WS, ev.Run, "", time.Time{})
			return
		}
		known[ev.Run] = ev.WS
		if ev.State != "" {
			fn(ev.WS, ev.Run, ev.State, ev.at)
		}
	}
	s.goBG(func() {
		for {
			select {
			case <-done:
				return
			case <-s.ctx.Done():
				return
			case ev := <-sub.C:
				deliver(ev)
			case <-sub.Resync:
				for _, ev := range s.agents.resync(sub, "", known) {
					deliver(ev)
				}
			}
		}
	})
	return func() {
		once.Do(func() {
			close(done)
			cancel()
		})
	}
}

// OnAgentStuck reports a run turning suspected stuck or looping (EX1-09), on
// the same event stream as OnAgentState: the event's stuck flag going from
// off to on, with when the run started looking stuck (for the text only).
// What the subscriber finds when it starts (a snapshot of every run) or on
// a run's first sight is the baseline: a run already stuck then never fires
// for that suspicion, however old or new its start (BG368-01).
func (s *Server) OnAgentStuck(fn func(ws, run string, since time.Time)) func() {
	sub, cancel := s.agents.subscribe()
	done := make(chan struct{})
	var once sync.Once
	known := map[string]string{}
	stuck := map[string]bool{}
	deliver := func(ev agentEvent) {
		if ev.Run == "" {
			return
		}
		if ev.Removed {
			delete(known, ev.Run)
			delete(stuck, ev.Run)
			return
		}
		known[ev.Run] = ev.WS
		if ev.State == "" && ev.Revision == "" {
			return // not a state event
		}
		was, seen := stuck[ev.Run]
		stuck[ev.Run] = ev.Stuck
		if seen && ev.Stuck && !was && fn != nil {
			fn(ev.WS, ev.Run, ev.stuckAt)
		}
	}
	s.goBG(func() {
		for _, ev := range s.agents.resync(sub, "", known) {
			deliver(ev) // the baseline
		}
		for {
			select {
			case <-done:
				return
			case <-s.ctx.Done():
				return
			case ev := <-sub.C:
				deliver(ev)
			case <-sub.Resync:
				for _, ev := range s.agents.resync(sub, "", known) {
					deliver(ev)
				}
			}
		}
	})
	return func() {
		once.Do(func() {
			close(done)
			cancel()
		})
	}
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
	sessionID          string
	ownerPID           int
	ownerStart         string
	cwd                string
	title              string
	state              string
	unread             bool
	waitingIDs         string
	hasAsk             bool
	askQuestionID      string
	backgroundCommands int
	backgroundNames    string
	workflows          string
	activeMembers      int
	waitingMembers     int
	endedMembers       int
	memberSummary      string
	userTurns          int
	lastUserTurnID     string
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
		compacting:         u.Compacting,
		compactingAt:       normalizedCompactingAt(u.Compacting, u.CompactingAt),
		effort:             u.Effort,
	}
	if u.Usage != nil {
		fp.model = u.Usage.Model
	}
	if u.Ask != nil {
		fp.askQuestionID = u.Ask.QuestionID
	}
	if u.Session != nil {
		fp.sessionID = u.Session.ID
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
	seeded   bool
	lastScan time.Time
	last     map[string]unmanagedFingerprint
	lastEmit map[string]time.Time
	pending  map[string]string
}

func (tr *unmanagedTracker) observe(h *agentHub, list []ptyd.Info, now time.Time) {
	tr.observeWith(h, list, now, nil, nil)
}

func (tr *unmanagedTracker) observeWith(h *agentHub, list []ptyd.Info, now time.Time, polled map[string]*terminalUnmanaged, procScan *manualRunTitles) {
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
	for _, info := range list {
		if !info.Alive || info.PID <= 0 || agentOf(info) != nil {
			continue
		}
		if info.External && info.WS == "" {
			if matcher == nil {
				m := h.s.newExternalWorkspaceMatcher()
				matcher = &m
			}
			info = matcher.resolve(info, "")
		}
		var u *terminalUnmanaged
		var snap *model.Snapshot
		if cached, ok := polled[info.ID]; ok {
			u = cached
		} else {
			procs := h.s.terminalObservations.foreground(info, procScan.foregroundReader())
			var proven *unmanagedNative
			u, proven = h.s.unmanagedReadWith(info, procs, true)
			if proven != nil {
				snap = proven.Snap
			}
		}
		if u == nil {
			continue
		}
		if u.State == string(state.Waiting) && u.WaitingIDs == nil && u.waitingCurrent == nil && (u.Ask == nil || u.Ask.QuestionID == "") && h.s != nil {
			if snap == nil && u.Session != nil && h.s.ctx != nil {
				if o := h.s.terminalObservations.entry(info.ID); o != nil {
					o.mu.Lock()
					ms, msOK := o.session, o.sessionOK && o.sessionPID == info.PID
					o.mu.Unlock()
					if msOK {
						if s0, ok := h.s.manualTails.SnapshotContext(h.s.ctx, ms); ok {
							snap = &s0
						}
					}
				}
			}
			u.waitingCurrent = h.s.manualWaitingIDs(info, u, signalOwner(u.ownerPID, u.ownerStart), snap)
			u.WaitingIDs = h.s.terminalObservations.waiting(info.ID, u.waitingCurrent, nil)
			u.Unread = len(u.WaitingIDs) > 0
		}
		seen[info.ID] = true
		fp := fingerprintUnmanaged(info.WS, u)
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
				changed[fp.ws] = info.ID
				if ok && prev.ws != fp.ws {
					changed[prev.ws] = info.ID
				}
			}
		}
	}
	for id, prev := range tr.last {
		if !seen[id] {
			delete(tr.last, id)
			if tr.seeded {
				changed[prev.ws] = id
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
			h.publish(agentEvent{External: true})
		} else {
			h.publish(agentEvent{WS: ws, Terminal: termID, TerminalState: true})
		}
	}
}

// poll watches every agent terminal's team while someone listens, and
// publishes a run when its revision changes or it goes away.
func (h *agentHub) poll(stop chan struct{}) {
	last := map[string]agentEvent{}
	knownWS := map[string]string{}
	shells := map[string]bool{}
	var unmanaged unmanagedTracker
	ptyPID := 0
	tick := time.NewTicker(h.s.timing.PollEvery)
	defer tick.Stop()
	for {
		list, pid, err := h.s.PTY.ListWithPID()
		if err == nil {
			var procScan manualRunTitles
			fg := procScan.foregroundReader()
			var polled map[string]*terminalUnmanaged
			if h.s.continues != nil {
				polled = h.s.continues.observeLocalTerminalErrorsWith(list, fg)
			}
			if ptyPID != 0 && pid != ptyPID {
				// Take the final state from the old PTY's last successful
				// observation, before its runs are forgotten or restored. Runtime
				// exit writes may arrive before or after this listing.
				observed := h.observedAtPTY(ptyPID)
				for run, ev := range last {
					if _, ok := observed[run]; !ok {
						observed[run] = ptyRunObservation{ws: ev.WS}
					}
				}
				for run, ws := range knownWS {
					if _, ok := observed[run]; !ok {
						observed[run] = ptyRunObservation{ws: ws}
					}
				}
				for run, ev := range observed {
					if ev.working {
						h.publish(agentEvent{Run: run, WS: ev.ws, ptyRestarted: true, at: time.Now()})
					}
					h.publish(agentEvent{Run: run, WS: ev.ws, Removed: true})
				}
				last = map[string]agentEvent{}
				knownWS = map[string]string{}
				shells = map[string]bool{}
				// A page can restore a run before this poll sees an empty list.
				// Its new CLI must reload the manifest/launch id and native parser.
				h.forget(map[string]bool{})
			}
			ptyPID = pid
			allTerms := latestAgentTerminals(list)
			for run := range shells {
				if _, ok := allTerms[run]; !ok {
					delete(shells, run)
				}
			}
			terms := make(map[string]ptyd.Info, len(allTerms))
			for run, info := range allTerms {
				if endedAgentOf(info) != nil {
					if !shells[run] {
						shells[run] = true
						knownWS[run] = info.WS
						h.ptyExited(run)
						// A state revision alone does not make the page re-read
						// terminals. This lifecycle event turns the existing pane
						// into a shell while the exited Agent card stays readable.
						h.publish(agentEvent{WS: info.WS, Terminal: info.ID, TerminalState: true})
						h.s.agentTerminalEnded(info, false)
					}
					if h.s.releasedShellHasUnmanagedCLIWith(info, fg) {
						continue
					}
				} else {
					delete(shells, run)
					if !info.Alive {
						h.ptyExited(run)
					}
				}
				terms[run] = info
			}
			keep := make(map[string]bool, len(terms))
			for run := range terms {
				keep[run] = true
			}
			h.markActive(keep)
			alive := map[string]string{} // run → launch alive in this ptyd (UD-02)
			stale := false               // the listing's ptyd is gone already
			wait := time.Now().Add(firstLoadWait)
			commitRun := func(run string, info ptyd.Info, v teamView) {
				if info.Alive && !v.processExited {
					if launch := h.launchOf(run); launch != "" {
						alive[run] = launch
					}
				}
				ev := newAgentEvent(run, info.WS, v)
				if !last[run].sameAs(ev) {
					last[run] = ev
					// A turn that settled or made progress clears the
					// consecutive automatic 「继续」 counter; error keeps it.
					h.settleAutoResume(run, v.State)
					h.publish(ev)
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
				run  string
				info ptyd.Info
				v    teamView
			}
			var needConfirm []pendingConfirm
			for run, info := range terms {
				keep[run] = true
				knownWS[run] = info.WS
				// A first read of a huge rollout runs in the background; the
				// poll keeps serving every other run meanwhile.
				if !h.ensureLoadedBy(run, wait) {
					continue
				}
				v, _, err := h.teamWithInfo(run, info.ID, &info, pid, false)
				if err != nil {
					continue
				}
				// The listing can have completed just before Close while the
				// wrapper's exit write arrives during team(). Confirm that a
				// process exit belongs to a still-running PTY generation before
				// replacing the old working observation with an exit error.
				// Buffer runs needing confirmation and Ping once after the loop
				// so a ptyd restart occurring mid-loop is still caught.
				ev := newAgentEvent(run, info.WS, v)
				if (!info.Alive || v.processExited || v.observed.Interrupted) && !last[run].sameAs(ev) {
					needConfirm = append(needConfirm, pendingConfirm{run: run, info: info, v: v})
					continue
				}
				commitRun(run, info, v)
			}
			if len(needConfirm) > 0 {
				current, err := h.s.PTY.Ping()
				if err != nil || current != pid {
					stale = true
				} else {
					for _, item := range needConfirm {
						commitRun(item.run, item.info, item.v)
					}
				}
			}
			for run, ev := range last {
				if !keep[run] {
					delete(last, run)
					delete(knownWS, run)
					h.publish(agentEvent{Run: run, WS: ev.WS, Removed: true})
				}
			}
			for run, ws := range knownWS {
				if !keep[run] {
					delete(knownWS, run)
					h.publish(agentEvent{Run: run, WS: ws, Removed: true})
				}
			}
			h.prune(keep)
			h.watchCheckouts(keep)
			if !stale {
				// A stale pass would forget the Agents the gone ptyd ended.
				h.s.ends.observePTYD(pid, alive, time.Now())
			}
			unmanaged.observeWith(h, list, time.Now(), polled, &procScan)
		}
		select {
		case <-stop:
			return
		case <-tick.C:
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
	sub, cancel := s.agents.subscribe()
	defer cancel()
	conn, err := accept(w, r)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := conn.CloseRead(r.Context())
	var signal func(string) bool
	if ws == "" {
		signal = func(name string) bool { return sendJSON(ctx, conn, map[string]bool{name: true}) == nil }
	}
	if s.streamAgentEvents(ctx, sub, ws, func(ev agentEvent) bool {
		b, err := ev.marshalBytes()
		return err == nil && sendRawJSON(ctx, conn, b) == nil
	}, signal) {
		conn.Close(websocket.StatusNormalClosure, "")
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
	known := map[string]string{}
	sent := agentEventSent{}
	emit := func(ev agentEvent) bool {
		if sent.duplicate(ev) {
			return true
		}
		// Resync must also remove runs first seen in live traffic if their
		// removal was dropped. Keep the consumer's known set current.
		if ev.Removed {
			delete(known, ev.Run)
		} else if ev.Run != "" && ev.WS != "" {
			// Unscoped invalidations must not erase the known workspace.
			known[ev.Run] = ev.WS
		}
		sent.record(ev)
		return send(ev)
	}
	var raceWake, background <-chan struct{}
	if signal != nil {
		ch, stop := s.races.subscribe()
		defer stop()
		raceWake = ch
	}
	if terms, pid, err := s.activeAgentCardTerminalsWithPID(); err == nil {
		wait := time.Now().Add(firstLoadWait)
		for run, info := range terms {
			if ws != "" && info.WS != ws {
				continue
			}
			if !s.agents.ensureLoadedBy(run, wait) {
				continue // the first read is in flight; the poll publishes it
			}
			if v, _, err := s.agents.teamWithInfo(run, info.ID, &info, pid, false); err == nil {
				if !emit(newAgentEvent(run, info.WS, v)) {
					return false
				}
			}
		}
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
			for _, ev := range s.agents.resync(sub, ws, known) {
				if !emit(ev) {
					return false
				}
			}
		case ev := <-sub.C:
			if ev.External {
				if signal != nil && !signal("external") {
					return false
				}
				continue
			}
			if ws != "" && ev.WS != ws {
				continue
			}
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
	sub, unsubscribe := s.agents.subscribe()
	ctx, cancel := context.WithCancel(s.ctx)
	if !s.goBG(func() {
		defer unsubscribe()
		s.streamAgentEvents(ctx, sub, "", func(ev agentEvent) bool {
			data, err := ev.marshalBytes()
			return err == nil && sink.Send(data)
		}, nil)
	}) {
		cancel()
		unsubscribe()
		return nil, events.Errorf(events.CodeUnavailable, "Argo 正在停止")
	}
	return agentsSub{cancel}, nil
}

type agentsSub struct{ cancel context.CancelFunc }

func (a agentsSub) Close() { a.cancel() }

// Inbound: the page sends nothing on this feed.
func (agentsSub) Inbound(json.RawMessage) {}
