package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	agentusage "loom/internal/agent/usage"
	"loom/internal/events"
	"loom/internal/fetch"
	"loom/internal/hostenv"
	"loom/internal/install"
	"loom/internal/loginenv"
	"loom/internal/ptyd"
	"loom/internal/review"
)

// Agent views are rebuilt from providers.Load at most once per Timing.LoadEvery,
// and reused while the snapshot revision is unchanged (refreshed after
// viewMaxAge so "quiet for N minutes" wording stays current).
var viewMaxAge = 30 * time.Second

type agentRun struct {
	mu sync.Mutex
	// position caches the screen position of a several-question dialog by
	// the terminal's output and input times: views read it every poll, and a
	// screen is rebuilt from up to 1 MiB of output (BG158-01).
	position dialogCache
	manifest model.Manifest
	loader   *providers.Loader // replaced, under mu, when a rebuild finishes
	// A private member read may advance beyond the first complete scan.
	// Catch that scan up at handoff before serving its complete snapshot.
	memberRead    bool
	memberHandoff bool           // first scan finished: no new private readers
	memberReads   sync.WaitGroup // Add under mu, only before memberHandoff
	snap          model.Snapshot
	metadata      map[string]providers.TaskMeta // paired with snap, including during a rebuild
	loadedAt      time.Time
	view          teamView
	viewRev       string
	viewAt        time.Time
	// A run's first snapshot read parses its whole native transcript from
	// offset 0; a long-lived Codex rollout can be gigabytes and take seconds.
	// So can a later one, when the transcript was replaced or truncated or the
	// CLI switched to another session. Both run in a background goroutine that
	// does not hold mu (see readAll): views of the run, the other Agents and
	// every listing keep working. ready is closed when the first snapshot
	// exists; loading says a whole-transcript read is in flight.
	ready       chan struct{}
	loading     atomic.Bool
	readStarted atomic.Int64 // UnixNano when the running whole-transcript read began
	// track debounces the v1.10 state; marks persists its seen/reset times.
	track          state.Tracker
	marks          agentMarks
	waitingCurrent []string // exact current questions, including already viewed ones
	// marksErr is a non-absent attention.json read error. Automatic
	// continuation stays paused for this run until loomd restarts.
	marksErr error
	// resuming: a 「续跑」 claim is writing through Deliver, which needs mu,
	// so claimResume releases it; another claim meanwhile is a duplicate.
	resuming     bool
	observations map[string]ptyObservation // terminal id → last live CLI state
	// workingAt keeps, per ptyd pid, whether a working turn was seen. A
	// restart notification reads the old pid's entry; a reader that observed
	// the run through the new pid must not erase what the old daemon showed.
	workingAt map[int]bool
	// earlier is the answer layer's index of turns past the live windows.
	earlier earlierTurns
	// files is the run's change set for the other runs' same-file hints
	// (agent_overlap.go), replaced with each rebuilt view; read without mu.
	files atomic.Pointer[runFiles]
	// dialog caches the last screen check of a permission dialog
	// (permissionDialogOpen), under mu.
	dialog dialogCheck
}

type dialogCheck struct {
	terminal string
	inputAt  time.Time
	at       time.Time
	open     bool
}

// loaded reports that the run has a snapshot, without waiting for one.
func (e *agentRun) loaded() bool {
	select {
	case <-e.ready:
		return true
	default:
		return false
	}
}

type ptyObservation struct {
	pid     int
	working bool
}

type ptyRunObservation struct {
	ws      string
	working bool
}

type agentEvent struct {
	Wakes bool `json:"wakes,omitempty"` // pending terminal messages changed; no working state

	Run       string `json:"run"`
	WS        string `json:"ws"`
	Revision  string `json:"revision,omitempty"`
	State     string `json:"state,omitempty"`
	Unread    bool   `json:"unread,omitempty"`
	Attention int    `json:"attention,omitempty"`
	Stuck     bool   `json:"stuck,omitempty"`
	Removed   bool   `json:"removed,omitempty"`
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
	e.at, o.at = time.Time{}, time.Time{}
	e.stuckAt, o.stuckAt = time.Time{}, time.Time{}
	return e == o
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
	ev := agentEvent{Run: run, WS: ws, Revision: v.Revision, Title: v.Title, State: string(v.State), Unread: v.Unread, Attention: v.Attention, Stuck: v.Stuck != nil && v.Stuck.Suspected, at: v.StateStartedAt, overlap: overlapKey(v.Overlaps), notices: noticeKey(v.Checkout)}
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

type agentHub struct {
	s    *Server
	mu   sync.Mutex
	runs map[string]*agentRun
	// searches are the WebSearch outcomes per profile (FT101-01, websearch.go).
	searches *searchLedger
	// checkout follows the reflogs of the live Agents' checkouts (FT33-03/04).
	checkout checkoutWatch
	// teams is the runs' team relation for their background tasks, read once
	// per LoadEvery for every run's load rather than by each.
	teams *providers.SharedTeams

	// manifestLocks: one lock per run for rewrites of its manifest (lockRun).
	manifestMu    sync.Mutex
	manifestLocks map[string]*runLock

	// follow is the web UI's 「跟随」 per run (v1.22: openDiff previews).
	// It only lives in loomd's memory.
	follow map[string]bool

	subMu sync.Mutex
	subs  map[*agentSub]struct{}
	stop  chan struct{}
	// closed: Server.Close began; no poll starts after it.
	closed bool
	// wake asks the poll for an immediate pass: a whole-transcript read just
	// landed, and its run should reach the subscribers now, not a tick later.
	wake chan struct{}
}

func newAgentHub(s *Server) *agentHub {
	teams := providers.NewSharedTeams(func() time.Duration { return time.Duration(s.loadEvery.Load()) })
	return &agentHub{s: s, runs: map[string]*agentRun{}, follow: map[string]bool{}, subs: map[*agentSub]struct{}{}, wake: make(chan struct{}, 1), searches: newSearchLedger(), teams: teams}
}

// setFollow records whether an agent's changes open previews in VS Code.
func (h *agentHub) setFollow(run string, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if on {
		h.follow[run] = true
	} else {
		delete(h.follow, run)
	}
}

func (h *agentHub) followed(run string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.follow[run]
}

var errNoAgent = errors.New("没有这个 Agent")

func (h *agentHub) entry(run string) (*agentRun, error) {
	h.mu.Lock()
	if e := h.runs[run]; e != nil {
		h.mu.Unlock()
		return e, nil
	}
	h.mu.Unlock()
	// A new entry reads the manifest under the run's manifest lock, so it
	// cannot cache a file a rewrite in flight is about to replace (BG226-01).
	unlock := h.lockRun(run)
	defer unlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.runs[run]; e != nil {
		return e, nil
	}
	if _, err := store.Dir(run); err != nil {
		return nil, errNoAgent
	}
	m, err := store.Manifest(run)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// A run exists once its manifest does; the directory alone is a
			// launch still in progress.
			return nil, errNoAgent
		}
		return nil, err
	}
	e := &agentRun{manifest: m, loader: h.teams.Loader(), ready: make(chan struct{})}
	_ = e.loadMarks() // logged and kept on the run for automatic continuation
	h.runs[run] = e
	return e, nil
}

// reloadManifests rereads the manifest of every run in the hub after the
// purge of internal data rewrote their titles (BG123-01); a rename or a
// view would otherwise keep the old title.
func (h *agentHub) reloadManifests() {
	h.mu.Lock()
	runs := make(map[string]*agentRun, len(h.runs))
	for id, e := range h.runs {
		runs[id] = e
	}
	h.mu.Unlock()
	for id, e := range runs {
		m, err := store.Manifest(id)
		if err != nil {
			continue
		}
		e.mu.Lock()
		e.manifest, e.viewRev = m, ""
		e.mu.Unlock()
	}
}

// lockRun takes the run's manifest lock. It does not depend on the run's
// hub entry, which comes and goes with the poll: every rewrite of a manifest
// in loomd (the purge, a rename, a resume's new launch id) holds it, so none
// of them writes back a manifest another one replaced (BG212-02, BG226-01).
func (h *agentHub) lockRun(run string) func() {
	h.manifestMu.Lock()
	if h.manifestLocks == nil {
		h.manifestLocks = map[string]*runLock{}
	}
	l := h.manifestLocks[run]
	if l == nil {
		l = &runLock{}
		h.manifestLocks[run] = l
	}
	l.users++
	h.manifestMu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		h.manifestMu.Lock()
		if l.users--; l.users == 0 {
			delete(h.manifestLocks, run)
		}
		h.manifestMu.Unlock()
	}
}

type runLock struct {
	mu    sync.Mutex
	users int // holders and waiters; the lock is dropped at 0
}

// withManifest runs fn, which rewrites the run's manifest on disk, inside the
// run's manifest lock and, when the hub has the run, its entry lock; the
// entry takes the new manifest before either is released.
func (h *agentHub) withManifest(run string, fn func() error) error {
	unlock := h.lockRun(run)
	defer unlock()
	h.mu.Lock()
	e := h.runs[run]
	h.mu.Unlock()
	if e == nil {
		return fn()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := fn(); err != nil {
		return err
	}
	if m, err := store.Manifest(run); err == nil {
		e.manifest, e.viewRev = m, ""
	}
	return nil
}

// lockManifest is the hub's LockText for run manifests: the purge rewrites
// one inside withManifest.
func (h *agentHub) lockManifest(path string, fn func() error) error {
	return h.withManifest(filepath.Base(filepath.Dir(path)), fn)
}

func (h *agentHub) forget(keep map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for run := range h.runs {
		if !keep[run] {
			delete(h.runs, run)
			delete(h.follow, run)
			// The run left the hub: forget its automatic-continuation counters
			// and any deferred retry as well.
			h.s.continues.drop(run)
		}
	}
}

// manifest is the run's manifest. It never waits for a transcript read, so a
// view can name what the manifest alone decides (session, Leader, fork, the
// created order key of OR-006) while the first read is still running.
func (h *agentHub) manifest(run string) (model.Manifest, error) {
	e, err := h.entry(run)
	if err != nil {
		return model.Manifest{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.manifest, nil
}

// load returns the run's manifest and current snapshot, locked; the caller
// unlocks. A run that has never been read waits for its first read (a caller
// that must not wait asks ensureLoadedBy first).
func (h *agentHub) load(run string) (*agentRun, error) {
	e, err := h.entry(run)
	if err != nil {
		return nil, err
	}
	if !e.loaded() {
		h.readAll(e)
		<-e.ready
	}
	e.mu.Lock()
	if time.Since(e.loadedAt) >= time.Duration(h.s.loadEvery.Load()) {
		h.refresh(e)
	}
	return e, nil
}

// refresh reads the records appended since the last read; e is locked. When
// the transcript has to be read again from its start (replaced, truncated, or
// the CLI moved to another session) that runs in the background and the last
// snapshot stays until it lands.
func (h *agentHub) refresh(e *agentRun) {
	e.loadedAt = time.Now()
	snap, ok := e.loader.Refresh(e.manifest)
	if !ok {
		h.readAll(e)
		return
	}
	e.snap, e.metadata = snap, e.loader.TaskMetadata()
}

// wholeLoad reads a run's whole native transcript with its Loader. Tests
// replace it to hold a read in flight; production reads the native records.
var defaultWholeLoad = func(l *providers.Loader, m model.Manifest) model.Snapshot { return l.Load(m) }

var wholeLoad atomic.Pointer[func(*providers.Loader, model.Manifest) model.Snapshot]

func init() { wholeLoad.Store(&defaultWholeLoad) }

// readAll starts the whole-transcript read of e unless one is running. The
// read uses its own Loader and holds no lock; only the install at the end takes
// e.mu. This is what keeps a multi-gigabyte rollout from stalling anyone who
// needs the run's lock (every view of it, the poll's PTY bookkeeping, a rename)
// or the serial poll itself.
func (h *agentHub) readAll(e *agentRun) {
	if !e.loading.CompareAndSwap(false, true) {
		return
	}
	e.readStarted.Store(time.Now().UnixNano())
	// Not a goBG goroutine: Close must not wait seconds for a huge transcript.
	// The goroutine takes the manifest itself, so a caller that holds e.mu
	// (refresh) never waits for it.
	go func() {
		defer e.loading.Store(false)
		e.mu.Lock()
		m := e.manifest
		e.mu.Unlock()
		// Keep the entry's incremental member parser independent until the
		// complete first snapshot replaces it below.
		l := h.teams.Loader()
		snap := (*wholeLoad.Load())(l, m)
		e.mu.Lock()
		if !e.loaded() {
			// Seal the old Loader before waiting: a request that already
			// captured it may still observe newer contents. Drain all such
			// requests before the one handoff refresh can start. New member
			// requests use ready; listings keep their bounded first-load wait.
			e.memberHandoff = true
			e.mu.Unlock()
			e.memberReads.Wait()
			e.mu.Lock()
		}
		defer e.mu.Unlock()
		e.loader, e.snap, e.metadata, e.loadedAt = l, snap, l.TaskMetadata(), time.Now()
		if !e.loaded() {
			if e.memberRead {
				e.loadedAt = time.Time{}
				e.memberRead = false
			}
			close(e.ready)
		}
		select {
		case h.wake <- struct{}{}:
		default:
		}
	}()
}

// firstLoadWait is how long the poll, the event snapshots and /api/agents wait
// for a first read. A normal transcript finishes in this window and is served
// in the same poll tick / initial snapshot; a multi-gigabyte rollout does not,
// and the caller skips it while the read continues in the background.
const firstLoadWait = 100 * time.Millisecond

// listLoadWait is the same for the listings a page or the menu bar fetches
// (/api/terminals, /api/attention): all runs of one request share it, and it
// stays well under the 100 ms a request may spend on a huge transcript.
const listLoadWait = 40 * time.Millisecond

// ensureLoadedBy starts a run's first snapshot read in the background and
// reports whether team() can answer now without waiting for it, waiting for the
// read until deadline. The first read parses the whole native transcript from
// offset 0; a long-lived Codex rollout can be gigabytes and take many seconds.
// Waiting for it in the serial poll (or the initial view snapshots) would freeze
// every other Agent's state for that time, so the read runs in its own
// goroutine and the caller skips this run until it is done. Callers pass one
// deadline for everything they visit, so a request spends at most one wait in
// total. A run whose record cannot be read is "ready" too: team() returns that
// error, which the caller reports (a placeholder card, an error count) instead
// of silently dropping the run.
func (h *agentHub) ensureLoadedBy(run string, deadline time.Time) bool {
	e, err := h.entry(run)
	if err != nil {
		return true
	}
	if e.loaded() {
		return true
	}
	h.readAll(e)
	// Waiting is only worth it while the read may still be an ordinary short
	// one; a request that arrives after firstLoadWait has passed gets the answer
	// at once instead of paying the wait again on every call (the poll's every
	// tick, a page that keeps refreshing its listing).
	if limit := time.Unix(0, e.readStarted.Load()).Add(firstLoadWait); limit.Before(deadline) {
		deadline = limit
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-e.ready:
		return true
	case <-timer.C:
		return e.loaded()
	}
}

// RunUsage is the lead's usage in loomd's snapshot of run, for the cost
// 「全部续接」 lists (FT149-03); it waits for a first read until by at most
// and is false while that read runs or for an unknown run.
func (s *Server) RunUsage(run string, by time.Time) (model.Usage, bool) {
	if !s.agents.ensureLoadedBy(run, by) {
		return model.Usage{}, false
	}
	e, err := s.agents.entry(run)
	if err != nil {
		return model.Usage{}, false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.loaded() || len(e.snap.Agents) == 0 {
		return model.Usage{}, false
	}
	return e.snap.Agents[0].Usage, true
}

// team is the run's team view.
func (h *agentHub) team(run, terminal string) (teamView, error) {
	e, err := h.load(run)
	if err != nil {
		return teamView{}, err
	}
	defer e.mu.Unlock()
	if e.viewRev != e.snap.Revision || time.Since(e.viewAt) >= viewMaxAge || e.viewAt.IsZero() {
		// A failed incremental refresh keeps both the prior snapshot and its
		// metadata until the replacement whole-transcript read is installed.
		e.view = buildTeamWithMetadata(e.manifest, terminal, e.snap, time.Now(), h.s.projectName(e.manifest.WorkspaceID), e.metadata)
		e.view.EnvNote = envNote(e.manifest)
		e.view.Revision = shortRevision(e.snap.Revision)
		h.searches.observe(e.manifest.Profile.Name, e.snap)
		h.forkTitle(e.view.Fork)
		e.viewRev, e.viewAt = e.snap.Revision, time.Now()
		e.files.Store(newRunFiles(e.manifest, e.view.Title, e.snap, h.s.runStart(e.manifest)))
	}
	v := e.view
	// Another run's edits change this run's overlaps without changing its
	// revision: computed on every view from the cached change sets.
	v.Overlaps = fileOverlaps(e.files.Load(), h.otherFiles(run))
	// The budget's elapsed time (and a card re-read after a notice) moves
	// without a transcript revision; measured from the caller's clock each
	// time, never cached for the view's 30 s.
	v.Budget = h.s.budgetProgress(e.manifest.Budget, v.Usage, time.Now())
	v.Checkout = h.checkout.list(run)
	v.Terminal = terminal
	// Outside the view cache: the snapshot it compares with refreshes on
	// its own, and the comparison is a small file read.
	v.Env = h.s.envDiff(e.manifest)
	snap := e.snap
	if terminal != "" && hasPermissionAsk(snap) {
		if info, err := h.s.PTY.Get(terminal); err == nil {
			answeredAt := h.permissionAnsweredAt(terminal, info.InputAt)
			snap = answeredPermissions(snap, answeredAt, h.permissionDialogOpen(e, terminal, answeredAt, dialogCheckAge))
		}
	}
	now := time.Now()
	raw := state.Of(snap, e.track.ResetAt, now)
	v.View, v.evidenceAt = e.track.Update(raw, now), raw.At
	v.View = handedView(v.View, v.HandedTo)
	v.ResetsClock = h.s.userClock(v.View.QuotaResetsAt, now)
	v.observed = raw
	v.processExited = e.snap.ProcessExited
	v.Asks = currentAsks(v.Asks, snap, e.track.ResetAt)
	v.Members = currentMembers(v.Members, snap, e.manifest.Profile.Engine, e.track.ResetAt, now)
	for i := range v.Asks {
		ask := &v.Asks[i]
		probe := &model.Ask{Multi: ask.Multi, Async: ask.async}
		// FT76-04/BG158-01: a request with several questions shows the one
		// its dialog is on screen. That position is part of the view's
		// identity, so when the user answers or moves in the terminal the
		// event push moves every entry with it.
		if n := len(ask.items); n > 1 {
			pos, ok := h.dialogPosition(e, terminal, ask.QuestionID, ask.items)
			k := pos.Index
			if err := positionRefusal(pos, ok, k); err != nil {
				ask.TerminalOnly = err.Error()
			}
			if pos.Review {
				k = n - 1
			}
			it := ask.items[k]
			probe = &model.Ask{Multi: it.Multi, Preview: it.Preview, Items: ask.items, Async: ask.async}
			ask.QuestionID, ask.Index, ask.Count = itemID(ask.QuestionID, k), k, n
			ask.Text, ask.Options, ask.OptionNotes, ask.Multi, ask.Preview = model.Clean(it.Text), it.Options, it.OptionNotes, it.Multi, it.Preview
			if ask.Options == nil {
				ask.Options = []string{}
			}
			switch {
			case !ok:
				v.Revision += ".?"
			case pos.Review:
				v.Revision += ".r"
			default:
				v.Revision += "." + strconv.Itoa(k)
			}
		}
		// BG1-21: the same verdict /reply gives, from the native snapshot.
		if ask.TerminalOnly == "" {
			if err := remoteRefusal(e.manifest, e.snap, e.track.ResetAt, probe); err != nil {
				ask.TerminalOnly = err.Error()
			}
		}
	}
	if v.State == state.Done && !v.Interrupted && v.Unread {
		// Seeing the run or a new turn clears it (FT79-01).
		v.EndsAsking = v.lastAsk
	}
	v.seenAt, v.resetAt = e.track.SeenAt, e.track.ResetAt
	v.endUnseen = !v.endedAt.IsZero() && v.endedAt.After(v.seenAt)
	applyWakeup(&v, time.Now())
	if v.Background > 0 {
		v.BackgroundNames = bgCommandNames(snap.Agents)
	}
	if v.State == state.Error {
		v.View.ErrorAt = raw.At.UTC() // the 「续跑」 claim identity
		v.ResumeText = h.s.errorResumeText(raw.At, v.Error, time.Now())
	}
	if v.Stuck != nil && v.Stuck.Suspected && v.Stuck.Reason == "silent" && v.Stuck.Agent == "" && h.s.workingChild(terminal, v.Stuck.Since) {
		// The CLI is silent but a process it started since is still running.
		v.Stuck = nil
	}
	if v.Stuck != nil && v.Stuck.Suspected && v.State == state.Working {
		v.Attention = state.AttentionStuck // v1.22: after error, before done-unread and working
	}
	// A managed agent of another engine has no native hooks; the terminal's
	// generic signals are the only evidence (v1.21). claude/codex keep their
	// precise state above. After release, this PTY belongs to an ordinary
	// shell; its output and status reports must not change the ended run.
	if e.manifest.Profile.Engine == "other" && terminal != "" && !v.processExited {
		if info, err := h.s.PTY.Get(terminal); err == nil && info.Alive && AgentRunOf(info) == e.manifest.ID {
			seen := h.s.terminalSignals(terminal, "", false) // under e.mu: never wait
			if gs := h.s.silentOther(info, e.manifest.Profile, genericTerminalState(info, seen, time.Now())); gs.State != "" {
				v.View = state.View{State: gs.State, Text: gs.StateText, StateStartedAt: gs.StateAt, Attention: gs.Attention}
				v.observed = state.Result{State: gs.State, At: gs.StateAt}
			}
		}
	}
	if terminal != "" {
		if e.observations == nil {
			e.observations = map[string]ptyObservation{}
		}
		if e.workingAt == nil {
			e.workingAt = map[int]bool{}
		}
		ob, known := e.observations[terminal]
		if !known || ob.working && v.observed.State != state.Working || v.processExited || v.observed.Interrupted {
			// All readers (HTTP, queue and poll) share this observation. A
			// terminal that vanished with ptyd cannot overwrite its last live
			// turn with a wrapper-exit error or a restoration snapshot.
			if info, pid, err := h.s.PTY.GetWithPID(terminal); err == nil {
				working := info.Alive && !v.processExited && v.observed.State == state.Working
				e.observations[terminal] = ptyObservation{pid: pid, working: working}
				e.workingAt[pid] = working
			}
		} else {
			ob.working = v.observed.State == state.Working
			e.observations[terminal] = ob
			e.workingAt[ob.pid] = ob.working
		}
	}
	// The ledger is re-read after the cached team view so a status edit made
	// from the card is visible on the next poll.
	if e.manifest.Leader {
		if l, err := ledger.Load(e.manifest.ID); err == nil {
			lv := toLedgerView(l)
			v.Ledger = &lv
		}
	}
	// FT150-02: a Leader that started with another lead prompt keeps it
	// (resume replays the first system prompt); say so.
	v.LeadPrompt = leadPromptNotice(e.manifest)
	// Re-read like the ledger: a conclusion marked from the answer layer shows
	// on the next load of the session pane.
	l, notice, err := viewConclusions(e.manifest.ID) // e.mu, then the run lock
	if err != nil {
		notice = err.Error()
	}
	v.Conclusions, v.ConclusionsNotice, v.ConclusionsReadOnly = l.Items, notice, l.ReadOnly
	if len(l.Items) == 0 {
		v.Conclusions = nil
	}
	// Automatic continuation state is read after the cached team view so a
	// schedule armed or fired since the last revision is visible at once.
	v.Continue, _ = h.s.continues.view(run)
	v.TrustNotice = h.s.trust.card(run)
	if h.s.PhoneWaits != nil {
		v = withPhoneWaits(v, run, h.s.PhoneWaits(run))
	}
	if h.s.BrowserAsks != nil {
		v = withBrowserAsks(v, run, h.s.BrowserAsks(run))
	}
	return e.waitingView(v), nil
}

func hasPermissionAsk(s model.Snapshot) bool {
	for _, a := range s.Agents {
		if a.Ask != nil && a.Ask.Kind == "permission" && !a.Status.Ended() {
			return true
		}
	}
	return false
}

// PTY input after a permission prompt answers that modal prompt — once the
// dialog is gone from the screen (BG86-01, BG1-03): moving its highlight
// with the arrow keys, or a paste it swallowed, is input that answered
// nothing, and Claude reports the approval only with the tool's result.
// open says the terminal still shows the dialog. Ordinary questions remain
// governed by native question/result records.
func answeredPermissions(s model.Snapshot, inputAt time.Time, open bool) model.Snapshot {
	if inputAt.IsZero() || open {
		return s
	}
	agents := append([]model.Agent(nil), s.Agents...)
	for i := range agents {
		a := &agents[i]
		if a.Ask != nil && a.Ask.Kind == "permission" && inputAt.After(a.Ask.At) {
			a.Ask = nil
			model.SetAgentStatus(a, model.Active, inputAt)
		}
	}
	s.Agents = agents
	return s
}

// permissionAnsweredAt returns the newest timestamp evidencing that a modal
// permission dialog was answered: either Argo's PTY input time (info.InputAt)
// or an OSC 7501 state=working report observed on the terminal stream (which
// catches approvals sent directly through Persona / herdr-core terminal.keys).
func (h *agentHub) permissionAnsweredAt(terminal string, inputAt time.Time) time.Time {
	answeredAt := inputAt
	if terminal != "" && h.s != nil && h.s.PTY != nil {
		if seen := h.s.terminalSignals(terminal, "", true); seen.ok && seen.status.State == "working" && seen.status.At.After(answeredAt) {
			answeredAt = seen.status.At
		}
	}
	return answeredAt
}

// dialogCheckAge bounds how old a cached screen check may be for a view.
const dialogCheckAge = time.Second

// permissionDialogOpen reports that terminal may still show the run's
// permission dialog after the input at inputAt; e.mu is held. Only Claude's
// dialog is modelled (providers.ClaudePermissionShown); a screen loomd cannot
// read counts as still open, so input alone never answers it. The screen is
// read only when the input came after a waiting permission prompt.
func (h *agentHub) permissionDialogOpen(e *agentRun, terminal string, inputAt time.Time, maxAge time.Duration) bool {
	if inputAt.IsZero() || e.manifest.Profile.Engine != "claude" {
		return false
	}
	after := false
	for _, a := range e.snap.Agents {
		if a.Ask != nil && a.Ask.Kind == "permission" && inputAt.After(a.Ask.At) {
			after = true
		}
	}
	if !after {
		return false
	}
	c := e.dialog
	if c.terminal == terminal && c.inputAt.Equal(inputAt) && time.Since(c.at) < maxAge {
		return c.open
	}
	screen, err := resumeScreen(h.s, terminal)
	open := err != nil || providers.ClaudePermissionShown(screen.Lines)
	e.dialog = dialogCheck{terminal: terminal, inputAt: inputAt, at: time.Now(), open: open}
	return open
}

func (h *agentHub) member(ctx context.Context, run, id string) (memberDetail, bool, error) {
	// An explicit task read does not need every other task's transcript.
	// Keep the partial projection private to this call; only readAll closes
	// ready and installs a complete snapshot for team/list/poll consumers.
	if strings.HasPrefix(id, "task:") {
		e, err := h.entry(run)
		if err != nil {
			return memberDetail{}, false, err
		}
		e.mu.Lock()
		m, l := e.manifest, e.loader
		private := !e.loaded() && !e.memberHandoff
		if private {
			e.memberRead = true
			e.memberReads.Add(1)
		}
		e.mu.Unlock()
		if private {
			defer e.memberReads.Done()
			snap, metadata, err := l.LoadMember(ctx, m, id)
			if err != nil {
				return memberDetail{}, false, err
			}
			v, ok := buildMemberWithMetadata(m, snap, id, metadata)
			return v, ok, nil
		}
	}
	e, err := h.load(run)
	if err != nil {
		return memberDetail{}, false, err
	}
	defer e.mu.Unlock()
	v, ok := buildMemberWithMetadata(e.manifest, e.snap, id, e.metadata)
	return v, ok, nil
}

// rename stores the user's manual title in the run manifest (v1.22). The
// native records are not touched. The title goes into the file as it is now,
// not into the cached copy: a resume may just have written a new launch id.
func (h *agentHub) rename(run, title string) (model.Manifest, error) {
	if _, err := h.entry(run); err != nil {
		return model.Manifest{}, err
	}
	var m model.Manifest
	err := h.withManifest(run, func() error {
		cur, err := store.Manifest(run)
		if err != nil {
			return err
		}
		cur.Title = title
		m = cur
		return store.Write(run, "manifest.json", cur)
	})
	if err != nil {
		return model.Manifest{}, err
	}
	return m, nil
}

// renamedSource rebuilds the views of run's forks, which show its title
// (FT130-04). Called after rename released run's lock: a fork's view takes
// its own lock, then run's (forkTitle).
func (h *agentHub) renamedSource(run string) {
	h.mu.Lock()
	var forks []*agentRun
	for _, e := range h.runs {
		forks = append(forks, e)
	}
	h.mu.Unlock()
	var events []agentEvent
	for _, e := range forks {
		e.mu.Lock()
		if e.manifest.ForkRunID == run {
			e.viewRev = ""
			events = append(events, agentEvent{Run: e.manifest.ID, WS: e.manifest.WorkspaceID}) // a bare signal: read the card again
		}
		e.mu.Unlock()
	}
	for _, ev := range events {
		h.publish(ev)
	}
}

// handOff records (or, with nil, clears) the fork the run's work went to
// (FT34-04), like rename: the file and the cached manifest change together.
func (h *agentHub) handOff(run string, to *model.HandOff) error {
	e, err := h.entry(run)
	if err != nil {
		return err
	}
	e.mu.Lock()
	m := e.manifest
	m.HandedTo = to
	if err := store.Write(run, "manifest.json", m); err != nil {
		e.mu.Unlock()
		return err
	}
	e.manifest = m
	e.viewRev = ""
	e.mu.Unlock()
	h.publish(agentEvent{Run: run, WS: m.WorkspaceID}) // a bare signal: the page reads the card again
	return nil
}

// setNotify stores the run's notification level (FT18-01) the way rename
// stores the title.
func (h *agentHub) setNotify(run, level string) (model.Manifest, error) {
	e, err := h.entry(run)
	if err != nil {
		return model.Manifest{}, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.manifest
	m.Notify = level
	if err := store.Write(run, "manifest.json", m); err != nil {
		return model.Manifest{}, err
	}
	e.manifest = m
	e.viewRev = ""
	return m, nil
}

// notifyLevel is a run's effective level: its own, else its workspace's,
// else "" (the global switches). Every channel resolves through it.
func (s *Server) notifyLevel(own, ws string) string {
	if own != "" || s.WS == nil || ws == "" {
		return own
	}
	if w, err := s.WS.Get(ws); err == nil {
		return w.Notify
	}
	return ""
}

func shortRevision(rev string) string {
	sum := sha256.Sum256([]byte(rev))
	return hex.EncodeToString(sum[:8])
}

// projectName returns the run workspace's explicit project name. It is used
// only to clean automatic titles; a missing project or workspace yields ""
// and no name is guessed from the directory.
func (s *Server) projectName(wsID string) string {
	if s.WS == nil || wsID == "" {
		return ""
	}
	ws, err := s.WS.Get(wsID)
	if err != nil || ws.ProjectID == "" {
		return ""
	}
	p, err := s.WS.GetProject(ws.ProjectID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(p.Name)
}

func (s *Server) workspaceName(wsID string) string {
	if s.WS == nil || wsID == "" {
		return ""
	}
	ws, err := s.WS.Get(wsID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(ws.Name)
}

// WorkspaceName returns the human workspace name for wsID ("" when unknown).
func (s *Server) WorkspaceName(wsID string) string {
	return s.workspaceName(wsID)
}

// agentTerminals lists the agent terminals, by run.
// workingChild reports a live process the terminal's agent started after
// since, so a silent CLI is running a long command and is not stuck.
func (s *Server) workingChild(terminal string, since time.Time) bool {
	if terminal == "" {
		return false
	}
	info, err := s.PTY.Get(terminal)
	return err == nil && info.Alive && providers.HasChildStartedAfter(info.PID, since)
}

func (s *Server) agentTerminals() (map[string]ptyd.Info, error) {
	list, err := s.PTY.List()
	if err != nil {
		return nil, err
	}
	out := map[string]ptyd.Info{}
	for _, info := range list {
		if m := agentOf(info); m != nil {
			out[m.Run] = info
			if !info.Alive {
				s.agents.ptyExited(m.Run)
			}
		}
	}
	return out, nil
}

// agentCardTerminals includes released shells' read-only run history. Writes
// use agentTerminals above, which excludes them even though their PTY is alive.
func (s *Server) agentCardTerminals() (map[string]ptyd.Info, error) {
	list, err := s.PTY.List()
	if err != nil {
		return nil, err
	}
	return s.agentsFromTerminals(list), nil
}

func (s *Server) agentsFromTerminals(list []ptyd.Info) map[string]ptyd.Info {
	out := map[string]ptyd.Info{}
	for _, info := range list {
		m := agentOf(info)
		if m == nil {
			m = endedAgentOf(info)
		}
		if m != nil {
			if prev, ok := out[m.Run]; !ok || info.Created.After(prev.Created) {
				out[m.Run] = info
			}
		}
	}
	// Historical shells must not mark a newer launch as exited.
	for run, info := range out {
		if endedAgentOf(info) != nil || !info.Alive {
			s.agents.ptyExited(run)
		}
	}
	return out
}

// AgentNoticeInfo is the display identity a notification needs for one run.
// It is a snapshot of the same team view the UI shows; the caller never
// re-derives state from native records.
type AgentNoticeInfo struct {
	WS       string
	WSName   string
	Run      string
	Title    string
	Terminal string
	Question string
	Text     string
	Error    string
	// Notify is the effective level (run, else workspace), FT18-01.
	Notify string
	// Browser: the first question is a browser ask-user (FT132-01).
	Browser bool
	// Async: the first question was asked without stopping and the Agent is
	// still working (FT104-03).
	Async bool
	// Reply is the finished turn's answer gist (FT61-01); Stuck says why the
	// run looks stuck (EX1-09). Both empty otherwise.
	Reply string
	Stuck string
	// Interrupted: the run shows done because a turn was broken off; Reset:
	// it shows done since the card's 「重置状态」 (BG376-01).
	Interrupted bool
	Reset       bool
}

// AgentNotice resolves one run for notification titles and bodies (v1.39).
// A recorded run keeps its display identity after its terminal disappears.
func (s *Server) AgentNotice(run string) (AgentNoticeInfo, bool) {
	terms, _ := s.agentCardTerminals()
	info := terms[run]
	v, err := s.agents.team(run, info.ID)
	if err != nil {
		return AgentNoticeInfo{}, false
	}
	if info.WS == "" {
		info.WS = v.WS
	}
	out := AgentNoticeInfo{
		WS: info.WS, Run: run, Terminal: info.ID, Title: v.Title,
		Text: v.Text, Error: v.Error, Reply: v.Reply, Stuck: stuckNoticeText(v.Stuck, time.Now()),
		Interrupted: v.State == state.Done && v.Interrupted,
		Reset:       v.State == state.Done && !v.resetAt.IsZero() && !v.StateStartedAt.After(v.resetAt),
	}
	if s.WS != nil {
		if ws, err := s.WS.Get(info.WS); err == nil {
			out.WSName = ws.Name
		}
	}
	if out.Title == "" {
		out.Title = v.Profile
	}
	if out.Title == "" {
		out.Title = info.Title
	}
	if len(v.Asks) > 0 {
		out.Question = v.Asks[0].Text
		out.Browser = v.Asks[0].Kind == "browser"
		out.Async = v.Asks[0].Async
	}
	out.Notify = s.notifyLevel(v.Notify, info.WS)
	return out, true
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
	terms, err := h.s.agentCardTerminals()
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
		v, err := h.team(run, info.ID)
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

// WorkingAgent is a managed Agent whose derived state is working.
type WorkingAgent struct {
	WorkspaceID   string
	WorkspaceName string
	Run           string
	Title         string
	Cwd           string
}

// WorkingAgents lists managed Agents that are working right now, with the
// same team state the UI shows (docs/api.md「Agent 状态」). A list that
// cannot be read is an error and a live Agent whose record cannot be read
// counts as working: callers (a restore confirmation, an idle restart) must
// never take "unknown" for "none" (BG60-01).
func (s *Server) WorkingAgents() ([]WorkingAgent, error) {
	workspaces, err := s.WS.List()
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, w := range workspaces {
		names[w.ID] = w.Name
	}
	terms, err := s.agentTerminals()
	if err != nil {
		return nil, err
	}
	var out []WorkingAgent
	for run, info := range terms {
		name, ok := names[info.WS]
		if !ok {
			continue
		}
		v, err := s.agents.team(run, info.ID)
		if err == nil && v.State != state.Working {
			continue
		}
		cwd := v.CWD
		if cwd == "" {
			cwd = info.CwdNow
		}
		if cwd == "" {
			cwd = info.CWD
		}
		title := v.Title
		if title == "" {
			title = info.Title
		}
		out = append(out, WorkingAgent{WorkspaceID: info.WS, WorkspaceName: name, Run: run, Title: title, Cwd: cwd})
	}
	return out, nil
}

// AgentSCMBuilds is one run's own SCM builds (FT108-01) with the run's
// title and directory, read from the snapshot its latest state event came
// from. Nothing is queried; scm.Discover decides what is new.
type AgentSCMBuilds struct {
	WS, Run, Title, Cwd string
	Builds              []model.SCMBuild
}

// AgentSCMBuilds is false when the run is unknown or submitted no build.
func (s *Server) AgentSCMBuilds(run string) (AgentSCMBuilds, bool) {
	e, err := s.agents.load(run)
	if err != nil {
		return AgentSCMBuilds{}, false
	}
	defer e.mu.Unlock()
	out := AgentSCMBuilds{WS: e.manifest.WorkspaceID, Run: run, Title: e.view.Title, Cwd: e.view.CWD}
	if out.Title == "" {
		out.Title = e.manifest.Profile.Name
	}
	for _, a := range e.snap.Agents {
		out.Builds = append(out.Builds, a.SCMBuilds...)
	}
	return out, len(out.Builds) > 0
}

// AgentSummary describes one managed Agent run for an automatic checkpoint
// record: its title, CLI, how many real user turns its transcript has and
// the latest one's text. false when the run has no Agent terminal now.
func (s *Server) AgentSummary(run string) (title, cli string, turns int, prompt string, ok bool) {
	terms, err := s.agentCardTerminals()
	if err != nil {
		return "", "", 0, "", false
	}
	info, found := terms[run]
	if !found {
		return "", "", 0, "", false
	}
	v, err := s.agents.team(run, info.ID)
	if err != nil {
		return "", "", 0, "", false
	}
	title = v.Title
	if title == "" {
		title = info.Title
	}
	if n := len(v.UserTurns); n > 0 {
		prompt = v.UserTurns[n-1].Text
	}
	return title, v.CLI, len(v.UserTurns), prompt, true
}

// poll watches every agent terminal's team while someone listens, and
// publishes a run when its revision changes or it goes away.
func (h *agentHub) poll(stop chan struct{}) {
	last := map[string]agentEvent{}
	shells := map[string]bool{}
	ptyPID := 0
	tick := time.NewTicker(h.s.timing.PollEvery)
	defer tick.Stop()
	for {
		list, pid, err := h.s.PTY.ListWithPID()
		if err == nil {
			if h.s.continues != nil {
				h.s.continues.observeTerminalErrors(list)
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
				for run, ev := range observed {
					if ev.working {
						h.publish(agentEvent{Run: run, WS: ev.ws, ptyRestarted: true, at: time.Now()})
					}
					h.publish(agentEvent{Run: run, WS: ev.ws, Removed: true})
				}
				last = map[string]agentEvent{}
				shells = map[string]bool{}
				// A page can restore a run before this poll sees an empty list.
				// Its new CLI must reload the manifest/launch id and native parser.
				h.forget(map[string]bool{})
			}
			ptyPID = pid
			terms := h.s.agentsFromTerminals(list)
			keep := map[string]bool{}
			alive := map[string]string{} // run → launch alive in this ptyd (UD-02)
			stale := false               // the listing's ptyd is gone already
			wait := time.Now().Add(firstLoadWait)
			for run, info := range terms {
				keep[run] = true
				if endedAgentOf(info) != nil {
					if !shells[run] {
						shells[run] = true
						// A state revision alone does not make the page re-read
						// terminals. This lifecycle event turns the existing pane
						// into a shell while the exited Agent card stays readable.
						h.publish(agentEvent{WS: info.WS, Terminal: info.ID, TerminalState: true})
						h.s.agentTerminalEnded(info, false)
					}
				} else {
					delete(shells, run)
				}
				// A first read of a huge rollout runs in the background; the
				// poll keeps serving every other run meanwhile.
				if !h.ensureLoadedBy(run, wait) {
					continue
				}
				v, err := h.team(run, info.ID)
				if err != nil {
					continue
				}
				// The listing can have completed just before Close while the
				// wrapper's exit write arrives during team(). Confirm that a
				// process exit belongs to a still-running PTY generation before
				// replacing the old working observation with an exit error.
				if !info.Alive || v.processExited || v.observed.Interrupted {
					current, err := h.s.PTY.Ping()
					if err != nil || current != pid {
						stale = true
						continue
					}
				}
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
			for run, ev := range last {
				if !keep[run] {
					delete(last, run)
					delete(shells, run)
					h.publish(agentEvent{Run: run, WS: ev.WS, Removed: true})
				}
			}
			h.forget(keep)
			h.watchCheckouts(keep)
			if !stale {
				// A stale pass would forget the Agents the gone ptyd ended.
				h.s.ends.observePTYD(pid, alive, time.Now())
			}
		}
		select {
		case <-stop:
			return
		case <-tick.C:
		case <-h.wake:
		}
	}
}

// launchOf is the launch id of the run's loaded manifest, "" when the hub
// has not read it.
func (h *agentHub) launchOf(run string) string {
	h.mu.Lock()
	e := h.runs[run]
	h.mu.Unlock()
	if e == nil {
		return ""
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.manifest.LaunchID
}

// observedAtPTY includes a CLI the API saw working between two poll ticks.
// Snapshot pointers under the hub lock, then take run locks independently.
func (h *agentHub) observedAtPTY(pid int) map[string]ptyRunObservation {
	h.mu.Lock()
	entries := make([]*agentRun, 0, len(h.runs))
	for _, e := range h.runs {
		entries = append(entries, e)
	}
	h.mu.Unlock()
	out := map[string]ptyRunObservation{}
	for _, e := range entries {
		e.mu.Lock()
		if working, ok := e.workingAt[pid]; ok {
			out[e.manifest.ID] = ptyRunObservation{ws: e.manifest.WorkspaceID, working: working}
		}
		e.mu.Unlock()
	}
	return out
}

// profileView is one agent CLI of GET /api/agents/profiles (api.md v1.21).
type profileView struct {
	Name      string `json:"name"`
	Engine    string `json:"engine"` // claude, codex or other
	Command   string `json:"command"`
	Path      string `json:"path"`
	Version   string `json:"version"`
	Available bool   `json:"available"`
	// Source: path, wrapper, alias, usage or config.
	Source     string   `json:"source"`
	Hidden     bool     `json:"hidden"`
	Args       []string `json:"args,omitempty"`
	NativeHome string   `json:"native_home,omitempty"`
	// SessionHome is the directory used by resume/fork/switch and skill
	// visibility; SessionHomeSource is default, declared, or empty for an
	// engine without a default home.
	SessionHome       string               `json:"sessionHome"`
	SessionHomeSource providers.HomeSource `json:"sessionHomeSource"`
	Models            []string             `json:"models,omitempty"`
	// Alias entries are launched through the login shell.
	Alias bool `json:"alias,omitempty"`
	// WebSearch is the profile's recent WebSearch record (FT101-01); absent
	// when Argo saw none.
	WebSearch *webSearchView `json:"webSearch,omitempty"`
	// FallbackModels: --fallback-model of a Claude-engine CLI (FT150-01).
	FallbackModels []string `json:"fallbackModels,omitempty"`
	// FixedPermission says why a lower permission level cannot be chosen for
	// this CLI (FT8-03); empty when it can, or for engines without levels.
	FixedPermission string `json:"fixedPermission,omitempty"`
}

func (s *Server) agentProfiles(w http.ResponseWriter, r *http.Request) {
	// ?rescan=1 (「重新检测」, FT8-02) waits for a detection pass that starts
	// now; otherwise the last pass answers and a stale one refreshes behind.
	if r.URL.Query().Get("rescan") == "1" {
		providers.RescanCLIs()
	}
	profiles, err := providers.Catalog()
	if err != nil {
		fail(w, err)
		return
	}
	out := make([]profileView, 0, len(profiles))
	now := time.Now()
	for _, p := range profiles {
		v := profileView{Name: p.Name, Engine: p.Engine, Command: p.Command, Path: p.Path, Version: p.Version, Available: p.Available, Source: p.Source, Hidden: p.Hidden, Alias: p.Alias, FallbackModels: p.FallbackModels}
		v.Args, v.NativeHome, v.Models = p.Args, p.NativeHome, p.Models
		v.SessionHome, v.SessionHomeSource = providers.EffectiveHome(p.Profile)
		if p.Available && !p.Hidden && (p.Engine == "claude" || p.Engine == "codex") {
			if _, err := providers.LaunchAutonomy(p.Profile, "", providers.AutonomyWorkspace); err != nil {
				v.FixedPermission = err.Error()
			}
		}
		v.WebSearch = s.agents.searches.view(p.Name, now)
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, out)
}

// editAgentProfile is POST /api/agents/profiles: hide, show or manually add a
// profile in ~/.config/loom/config.json (the existing profile mechanism), set
// a Claude-engine CLI's fallback models (action "fallback", FT150-01), or set
// the model attribution shared with usage statistics (action "models").
// It returns the refreshed catalog so the caller renders one consistent list.
func (s *Server) editAgentProfile(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Action  string `json:"action"`
		Command string `json:"command"`
		providers.ProfileEdit
		// FallbackModels of action "fallback"; empty removes them.
		FallbackModels []string `json:"fallbackModels"`
		// Models of action "models"; empty removes the attribution rules.
		Models []string `json:"models"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	var err error
	switch body.Action {
	case "fallback":
		err = providers.SetFallbackModels(body.Command, body.FallbackModels)
	case "models":
		err = providers.SetModels(body.Command, body.Models)
	default:
		err = providers.EditProfile(body.Action, body.Command, body.ProfileEdit)
	}
	if err != nil {
		fail(w, err)
		return
	}
	if body.Action == "models" && s.UsageProfilesChanged != nil {
		s.UsageProfilesChanged()
	}
	s.agentProfiles(w, r)
}

func findProfile(name string) (model.Profile, error) {
	profiles, err := providers.Profiles()
	if err != nil {
		return model.Profile{}, err
	}
	return findProfileIn(profiles, name)
}

func findProfileIn(profiles []model.Profile, name string) (model.Profile, error) {
	for _, p := range profiles {
		if strings.EqualFold(p.Name, name) || strings.EqualFold(p.Command, name) {
			return p, nil
		}
	}
	return model.Profile{}, invalid("没有名为 %q 的 Agent 配置", name)
}

// agentRequest is one Agent launch of POST /api/agents. A launch that waits
// for its worktree's initialisation keeps it in its pending record (FT72-02).
type agentRequest struct {
	AwaitViewer bool   `json:"awaitViewer,omitempty"` // explicit page launch intent; pending setup keeps it
	WS          string `json:"ws"`
	CWD         string `json:"cwd"`
	Profile     string `json:"profile"`
	Cols        int    `json:"cols,omitempty"`
	Rows        int    `json:"rows,omitempty"`
	Context     string `json:"context"`
	// Leader starts the team-orchestration mode. Ordinary agents are the
	// default; the choice is stored on the run and kept by resume/fork.
	Leader       bool                     `json:"leader,omitempty"`
	CodexContext model.CodexContextUpdate `json:"codexContext,omitzero"`
	// Autonomy is a lower permission level for this launch (FT8-03:
	// workspace-shell, workspace, readonly); empty or full keeps the
	// ordinary full-permission default. A pending launch keeps it too.
	Autonomy string `json:"autonomy,omitempty"`
	// Prompt is an optional opening message typed in once the new CLI is
	// ready (v1.29 launch presets). It uses the one delivery path
	// (Deliver, v1.22 #6), never a separate PTY injection.
	Prompt string `json:"prompt,omitempty"`
	// Budget sets the run's soft guardrail at launch (BG budget). Zero or an
	// absent budget starts with no guardrail; the card menu can add one
	// later.
	Budget *budgetRequest `json:"budget,omitempty"`
}

func (s *Server) createAgent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		agentRequest
		// SkipSetup starts the Agent despite a failed worktree initialisation.
		// A setup still running is never skipped (v1.43).
		SkipSetup bool `json:"skipSetup"`
		// AfterSetup: when the worktree's initialisation has not succeeded,
		// record the launch and start it once it does (FT72-02) instead of
		// refusing with 409.
		AfterSetup bool `json:"afterSetup"`
	}
	// The body also carries a stored launch preset's prompt (≤64 KiB before
	// JSON escaping), so the limit is larger than the other launch fields.
	if err := decode(r, 1<<20, &body); err != nil {
		fail(w, err)
		return
	}
	req := body.agentRequest
	p, cli, err := s.resolveAgent(&req)
	if err != nil {
		fail(w, err)
		return
	}
	if req.Budget != nil {
		if err := model.ValidBudget(req.Budget.budget()); err != nil {
			fail(w, invalid("%s", err.Error()))
			return
		}
	}
	// An Agent in an Argo worktree waits for its initialisation; a failure is
	// explicit and the caller may retry, or skip once.
	if st, msg, blocked := setupBlock(req.CWD, body.SkipSetup); blocked {
		if body.AfterSetup {
			s.launches.add(w, req, p, st)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": msg, "setup": st})
		return
	}
	info, err := s.startAgent(store.NewID(), false, req, p, cli)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.terminalView(info))
}

// launchAutonomy checks against the same environment used for an interactive
// CLI, including a refreshed login PATH and terminal overrides.
func (s *Server) launchAutonomy(p model.Profile, cwd, level string) (string, error) {
	var env []string
	if level != "" && level != providers.AutonomyFull {
		env, _ = s.agentEnv(cwd)
	}
	return providers.LaunchAutonomy(p, cwd, level, env)
}

// resolveAgent checks and resolves everything a launch needs except the
// worktree initialisation: a launch that waits for it fails now, not minutes
// later. req.CWD and req.Prompt are replaced by their checked forms.
func (s *Server) resolveAgent(req *agentRequest) (model.Profile, string, error) {
	if req.Prompt != "" {
		cleaned, err := checkQueueText(req.Prompt)
		if err != nil {
			return model.Profile{}, "", err
		}
		req.Prompt = cleaned
	}
	if err := checkContext(req.Context); err != nil {
		return model.Profile{}, "", err
	}
	cwd, err := s.terminalCWD(req.WS, req.CWD)
	if err != nil {
		return model.Profile{}, "", err
	}
	req.CWD = cwd
	p, err := findProfile(req.Profile)
	if err != nil {
		return model.Profile{}, "", err
	}
	if req.Leader && p.Engine != "claude" && p.Engine != "codex" {
		return model.Profile{}, "", invalid("%s 不支持团队 Leader（仅 Claude Code 与 Codex）", p.Name)
	}
	if err := req.CodexContext.Apply(&model.Manifest{Profile: p, Leader: req.Leader}); err != nil {
		return model.Profile{}, "", invalid("%s", err)
	}
	if req.Autonomy, err = s.launchAutonomy(p, cwd, req.Autonomy); err != nil {
		return model.Profile{}, "", invalid("%s", err.Error())
	}
	// A Leader dispatches its team with Bash and roles of their own level;
	// a lower level would either block that or hand out more than it has.
	if req.Leader && req.Autonomy != "" {
		return model.Profile{}, "", invalid("团队 Leader 只能以「完全自主」启动")
	}
	// Resolved here: ptyd may have been started with another PATH. An alias or
	// function has no file; it is launched through the login shell below.
	cli, err := profileExecutable(p)
	if err != nil {
		return model.Profile{}, "", invalid("%s 未安装或不在 PATH 中", p.Command)
	}
	return p, cli, nil
}

// startAgent creates run id and starts its CLI. pending: the run directory
// already exists (a pending launch's record, CreatePending).
func (s *Server) startAgent(id string, pending bool, req agentRequest, p model.Profile, cli string) (ptyd.Info, error) {
	awaitViewer := req.AwaitViewer && p.Engine == "codex"
	if awaitViewer {
		if err := s.PTY.RequireViewer(); err != nil {
			return ptyd.Info{}, err
		}
	}
	now := time.Now().UTC()
	m := model.Manifest{Version: 1, ID: id, Created: now, CWD: req.CWD, Profile: p, WorkspaceID: req.WS, LaunchID: store.UUID(), Leader: req.Leader, Autonomy: req.Autonomy}
	if err := req.CodexContext.Apply(&m); err != nil {
		return ptyd.Info{}, invalid("%s", err)
	}
	if req.Budget != nil {
		b := req.Budget.budget()
		if !b.Empty() {
			b.Since = now
			m.Budget = &b
		}
	}
	if err := providers.CaptureLeadPrompt(&m); err != nil {
		return ptyd.Info{}, err
	}
	m.NativeHome, _ = providers.EffectiveHome(p)
	if p.Engine == "claude" || p.Engine == "codex" {
		if m.NativeHome == "" {
			return ptyd.Info{}, providers.EffectiveHomeError(p)
		}
	}
	if p.Engine == "claude" {
		m.RootSessionID = store.UUID()
	}
	// Every CLI runs as an Agent with a manifest (cli_more 缺口 6); a pending
	// launch's run directory already exists (CreatePending).
	create := store.Create
	if pending {
		create = store.Promote
	}
	if err := create(m); err != nil {
		return ptyd.Info{}, err
	}
	info, err := s.launchAgent(m, cli, req.WS, req.CWD, req.Context, req.Cols, req.Rows, awaitViewer)
	if err != nil {
		return ptyd.Info{}, err
	}
	if err := s.launchFirst(info.ID, "quick-command", m, req.Prompt, true, awaitViewer); err != nil {
		return ptyd.Info{}, err
	}
	return info, nil
}

// profileExecutable resolves the file to start for a profile. An alias or
// shell function has no file; its command is handed to the login shell by
// launchAgent, so the command name itself is the answer here.
func profileExecutable(p model.Profile) (string, error) {
	if p.Alias {
		return p.Command, nil
	}
	return providers.Executable(p)
}

// WithManifest runs fn, a rewrite of the run's manifest outside the hub (the
// restore's new launch id), under the lock every manifest rewrite in loomd
// holds; the hub's cached manifest takes the result (BG226-01).
func (s *Server) WithManifest(run string, fn func() error) error {
	return s.agents.withManifest(run, fn)
}

// launchAgent starts the CLI at path cli for manifest m in a new terminal of
// workspace ws: the one launch path of createAgent, sessions and fork. Claude
// gets observer hooks (Codex registers none: its state comes from its rollout
// and process, providers/codex.go); the lead prompt only in an explicit Leader
// launch. A CLI of another engine runs with its own arguments only, as an
// Agent run with the generic terminal state (cli_more 缺口 6): drawer, Agent
// review, fork source and restore work as for the other runs.
func (s *Server) LaunchAgent(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
	return s.launchAgent(m, cli, ws, cwd, context, cols, rows, viewer...)
}

func (s *Server) launchAgent(m model.Manifest, cli, ws, cwd, context string, cols, rows int, viewer ...bool) (ptyd.Info, error) {
	awaitViewer := len(viewer) > 0 && viewer[0] && m.Profile.Engine == "codex"
	p := m.Profile
	env, envNote := s.agentEnv(cwd)
	// The wrapper and the Agent outlive this serve and its version directory;
	// pruning after an upgrade must not delete the binary they call back into.
	exe := install.StablePath(s.Exe)
	args := append([]string(nil), p.Args...)
	if p.Engine == "claude" || p.Engine == "codex" {
		var err error
		if args, err = providers.LaunchArgs(m, exe, env); err != nil {
			return ptyd.Info{}, err
		}
		// Record the pane's permission against the environment of this launch.
		providers.LaunchPermission(m, env)
	}
	dir, err := store.Dir(m.ID)
	if err != nil {
		return ptyd.Info{}, err
	}
	if memEnv, err := providers.ToolMemoryEnv(p.Engine); err != nil {
		envNote = strings.TrimPrefix(envNote+"；单条命令内存上限这次没有设置（"+model.OneLine(err.Error())+"）", "；")
	} else {
		env = append(env, memEnv...)
	}
	if err := store.WriteCache(m.ID, launchEnvFile, launchEnvNote{Launch: m.LaunchID, Note: envNote}); err != nil {
		log.Printf("agent %s: launch environment note: %v", m.ID, err)
	}
	env = append(env, "LOOM_RUN_ID="+m.ID, "LOOM_RUN_DIR="+dir, "LOOM_LAUNCH_ID="+m.LaunchID)
	if p.Engine == "claude" {
		env = append(env, "CLAUDE_CODE_TASK_LIST_ID="+m.ID)
		// A wrapper that renders its own --settings merges Loom's statusLine
		// from this file (docs/api.md 「包装器的 statusLine 约定」).
		if path, err := agentusage.SettingsPath(m.ID); err == nil {
			env = append(env, agentusage.SettingsEnv+"="+path)
		}
		if s.AgentIDE != nil {
			ideEnv, err := s.AgentIDE(m.ID, p.Engine, ws, context, cwd)
			if err != nil {
				log.Printf("agent %s: IDE integration: %v", m.ID, err)
			} else {
				env = append(env, ideEnv...)
			}
		}
	}
	if s.AgentEnv != nil {
		agentEnv, err := s.AgentEnv(m)
		if err != nil {
			return ptyd.Info{}, err
		}
		env = append(env, agentEnv...)
	}
	meta, _ := json.Marshal(agentMeta{Run: m.ID, Launch: m.LaunchID, Profile: p.Name, Engine: p.Engine, Fork: m.ForkRunID, Leader: m.Leader})
	command := append([]string{exe, "_agent", m.ID, "--", cli}, args...)
	if p.Alias {
		// The alias/function must expand inside the user's login shell; the
		// shell becomes the process _agent supervises.
		inner := providers.LoginShellCommand(append([]string{p.Command}, args...))
		command = append([]string{exe, "_agent", m.ID, "--"}, inner...)
	}
	// Older wrappers reject this argument before starting any child. The
	// stable callback link can point at another installed version.
	if awaitViewer {
		command = append([]string{exe, "_agent", m.ID, "--await-viewer"}, command[3:]...)
	}
	var trust *ptyd.TrustSpec
	var watch *trustWatch
	if p.Engine == "claude" {
		trust = claudeStartupTrust(m)
		if trust != nil {
			// Before the CLI starts: the trust entries it may write are compared
			// with these (FT50-03).
			watch = prepareTrustWatch(m, ws)
		}
	}
	if s.OnAgentLaunch != nil {
		// Before the CLI starts: the snapshot is taken while it boots.
		run := m.ID
		s.goBG(func() { s.OnAgentLaunch(run, cwd) })
	}
	// A pending end reason of the run's previous launch is written under the
	// same lock, never onto this launch's record (end_reason.go).
	defer s.ends.lockRun(m.ID)()
	// 终端 Title 是 ptyd 的用户固定名。AutoTitle 标识被包装的真实 CLI，
	// 不阻止 OSC 回写；managed 名称仍使用 Agent 的 resolved title。
	info, err := s.PTY.Create(ptyd.CreateSpec{AwaitViewer: awaitViewer, WS: ws, WSName: s.workspaceName(ws), CWD: cwd, Command: command, Env: env, ShellEnv: s.terminalEnvFor(cwd), Cols: cols, Rows: rows, AutoTitle: p.Name, Agent: meta, Context: context, Trust: trust})
	if err == nil && awaitViewer {
		err = s.holdViewerStart(info.ID, m, "")
	}
	if err == nil && watch != nil {
		s.goBG(func() { s.watchTrust(watch, info.ID) })
	}
	return info, err
}

// launchEnvFile records, per launch, why a run did not get the login shell's
// environment; the session info shows it (FT64-03).
const launchEnvFile = "launch-env.json"

type launchEnvNote struct {
	Launch string `json:"launch"`
	Note   string `json:"note,omitempty"`
}

// envNote is the session-info line of run's current launch, "" when the
// launch had the login shell's environment.
func envNote(m model.Manifest) string {
	var le launchEnvNote
	if store.Read(m.ID, launchEnvFile, &le) != nil || le.Launch != m.LaunchID {
		return ""
	}
	return le.Note
}

type envView struct {
	Summary string `json:"summary"`
	loginenv.Diff
}

// envDiff compares what run's current launch gave its CLI (`_agent`'s
// record) with the latest login-shell snapshot; nil when they match or
// either is missing. It never runs the shell itself.
func (s *Server) envDiff(m model.Manifest) *envView {
	if s.LoginEnvLast == nil {
		return nil
	}
	var rec loginenv.AgentRecord
	if store.Read(m.ID, loginenv.AgentFile, &rec) != nil || rec.Launch != m.LaunchID {
		return nil
	}
	login, ok := s.LoginEnvLast()
	if !ok {
		return nil
	}
	d := loginenv.Compare(rec.Digest, loginenv.DigestOf(login))
	if d.Empty() {
		return nil
	}
	return &envView{Summary: d.Summary(), Diff: d}
}

// agentEnv is what a new Agent gets on top of ptyd's environment: a fresh
// login shell's exports (FT64-03), so a changed ~/.bashrc applies without a
// ptyd restart, then the daemon-wide terminal entries, which win; the adb
// directory stays in front of the login shell's PATH. note is the reason
// the login shell was not used, "" when it was.
func (s *Server) agentEnv(cwd string) (env []string, note string) {
	env, note = s.agentEnvFrom(cwd)
	// U175: whatever PATH the Agent gets keeps the user's tool directories.
	return hostenv.ToolPathEnv(env), note
}

func (s *Server) agentEnvFrom(cwd string) (env []string, note string) {
	term := slices.Clone(s.terminalEnvFor(cwd))
	if s.LoginEnv == nil {
		return term, ""
	}
	login, err := s.LoginEnv()
	if err != nil {
		return term, "没有读到登录 shell 的环境（" + model.OneLine(err.Error()) + "），这次用的是终端守护进程启动时的环境，rc 文件里的改动没有带上"
	}
	env = append([]string(nil), login...)
	path, hasPath := "", false
	for _, e := range login {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			path, hasPath = v, true
		}
	}
	for _, e := range term {
		key, _, _ := strings.Cut(e, "=")
		// The rc's own proxy wins over Argo's (FT158-01), as it does in a
		// shell, where the rc runs after these entries.
		if key == "PATH" && hasPath || fetch.IsProxyKey(key) && hasKeyFold(login, key) {
			continue
		}
		env = append(env, e)
	}
	if prefix := s.pathPrefix(); hasPath && prefix != "" {
		env = append(env, "PATH="+prefix+":"+path)
	}
	return env, ""
}

// hasKeyFold reports whether env sets key in either case (https_proxy and
// HTTPS_PROXY are one setting to the tools).
func hasKeyFold(env []string, key string) bool {
	for _, e := range env {
		if k, _, _ := strings.Cut(e, "="); strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

func (s *Server) pathPrefix() string {
	if s.PathPrefix == nil {
		return ""
	}
	return s.PathPrefix()
}

// claudeStartupTrust scopes the daemon's native trust observer to this launch
// and selected cwd. Home and / are deliberately left to the native UI.
func claudeStartupTrust(m model.Manifest) *ptyd.TrustSpec {
	clean := filepath.Clean(m.CWD)
	if clean == "/" {
		return nil
	}
	if home, err := os.UserHomeDir(); err == nil && clean == filepath.Clean(home) {
		return nil
	}
	return &ptyd.TrustSpec{Kind: "claude-trust", Run: m.ID, Engine: "claude", Path: clean}
}

func (s *Server) listAgents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if ctx.Err() != nil {
		return
	}
	ws := r.URL.Query().Get("ws")
	terms, err := s.agentCardTerminals()
	if err != nil {
		fail(w, err)
		return
	}
	out := []agentCard{}
	files := map[string][]fileView{} // workspace → its Agents' changed files
	wait := time.Now().Add(firstLoadWait)
	for run, info := range terms {
		if ctx.Err() != nil {
			return
		}
		if ws != "" && info.WS != ws {
			continue
		}
		if !s.agents.ensureLoadedBy(run, wait) {
			continue // the first read is in flight; an event follows it
		}
		v, err := s.agents.team(run, info.ID)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errNoAgent) {
				continue
			}
			out = append(out, unreadableAgentCard(run, info, err))
			continue
		}
		card := summarize(v)
		card.Context = info.Context
		card.Queued, card.NativeHistory, err = s.queue.countsContext(ctx, run)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			queueFail(w, err)
			return
		}
		sources, err := s.queue.nativeHistorySources(ctx, run)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !errors.Is(err, errNativeSourcesUnreadable) {
			queueFail(w, err)
			return
		}
		if err != nil {
			card.NativeSourcesError = errNativeSourcesUnreadable.Error()
		}
		for _, source := range sources {
			card.NativeHistory += source.NativeHistory
		}
		card.Scheduled = s.queue.scheduled(run)
		if c := s.wakes.summary(info.ID); c != nil && c.Conditions > 0 {
			if card.Scheduled == nil {
				card.Scheduled = c
			} else {
				card.Scheduled.Count += c.Conditions
				card.Scheduled.Conditions = c.Conditions
			}
		}
		out = append(out, card)
		files[card.WS] = append(files[card.WS], v.Changes...)
	}
	if ctx.Err() != nil {
		return
	}
	for i := range out {
		if ask := out[i].Ask; ask != nil {
			ask.ChangedSince = changedSince(ask.At, files[out[i].WS])
		}
	}
	sortSummaries(out)
	// Both representations validate the complete encoded body, like
	// listTasks and writeAgentDetailJSON: a page refreshing the listing every
	// 200 ms under a busy team gets a 304 and no re-encode while nothing
	// changed, and a changed card (including its seen mark) changes the ETag.
	var body bytes.Buffer
	if r.URL.Query().Get("members") == "summary" {
		summaries := make([]agentSummaryCard, len(out))
		for i, card := range out {
			summaries[i] = summarizeMembers(card)
		}
		if err := json.NewEncoder(&body).Encode(summaries); err != nil {
			fail(w, err)
			return
		}
	} else {
		if err := json.NewEncoder(&body).Encode(out); err != nil {
			fail(w, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Add("Vary", "Authorization, Cookie")
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256(body.Bytes())))
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body.Bytes()))
}

// unreadableAgentCard keeps a run whose record cannot be read visible instead
// of silently dropping it: the page shows the message and the user can repair
// or delete the run directory.
func unreadableAgentCard(run string, info ptyd.Info, err error) agentCard {
	card := agentCard{Run: run, WS: info.WS, Context: info.Context, Terminal: info.ID, Title: info.Title}
	meta := agentOf(info)
	if meta == nil {
		meta = endedAgentOf(info)
	}
	if meta != nil {
		card.Profile, card.Engine = meta.Profile, meta.Engine
	}
	msg := err.Error()
	card.State = state.Error
	card.Text = msg
	card.Activity = msg
	card.Error = msg
	// The manifest is what failed to read; the terminal's own creation time is
	// the only stable timestamp left, so the row still has an order key.
	card.Created = info.Created
	card.Updated = info.Created
	return card
}

func sortSummaries(list []agentCard) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].Run > list[j-1].Run; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}

// agentTerminal finds the live terminal of a run; runs without one are not
// served.
func (s *Server) agentTerminal(run string) (ptyd.Info, error) {
	terms, err := s.agentTerminals()
	if err != nil {
		return ptyd.Info{}, err
	}
	info, ok := terms[run]
	if !ok {
		return ptyd.Info{}, errNoAgent
	}
	return info, nil
}

// agentViewTerminal finds a run's current terminal or released shell for
// reads and read marks. While 「重启」 has ended the old terminal and not
// started the new one, the old one still names the run, so pages see no 404
// gap. Writes use agentTerminal and never select a released shell.
func (s *Server) agentViewTerminal(run string) (ptyd.Info, error) {
	terms, err := s.agentCardTerminals()
	if err != nil {
		return ptyd.Info{}, err
	}
	info, ok := terms[run]
	if !ok {
		if old, ok := s.restartingTerminal(run); ok {
			return old, nil
		}
		return ptyd.Info{}, errNoAgent
	}
	return info, nil
}

func (s *Server) agentTeam(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	info, err := s.agentViewTerminal(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	v, err := s.agents.team(run, info.ID)
	if err != nil {
		agentFail(w, err)
		return
	}
	if r.URL.Query().Get("kit") == "1" {
		k, err := s.agents.kit(run)
		if err != nil {
			agentFail(w, err)
			return
		}
		v.Kit = &k
	}
	v = withScopes(r.Context(), v)
	if since, ok := s.savesSince(run); ok {
		for i := range v.Changes {
			if at, ok := review.SavedSince(v.Changes[i].Path, since); ok {
				v.Changes[i].SavedAt = &at
			}
		}
	}
	v.Commits = s.teamCommits(r.Context(), run, v.CWD)
	m, err := store.Manifest(run)
	if err != nil {
		agentFail(w, err)
		return
	}
	writeAgentDetailJSON(w, r, struct {
		teamView
		CodexContext *model.CodexContext `json:"codexContext"`
	}{v, m.CodexContext})
}

func (s *Server) agentMember(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	v, ok, err := s.agents.member(r.Context(), run, r.PathValue("id"))
	if err != nil {
		agentFail(w, err)
		return
	}
	if !ok {
		writeError(w, http.StatusNotFound, errors.New("该成员不在团队中"))
		return
	}
	v = memberWithScopes(r.Context(), v)
	if since, ok := s.savesSince(run); ok {
		for i := range v.Changes {
			if at, ok := review.SavedSince(v.Changes[i].Path, since); ok {
				v.Changes[i].SavedAt = &at
			}
		}
	}
	writeAgentDetailJSON(w, r, v)
}

// Validate the complete final detail, including per-request decorations.
// A transcript revision alone cannot identify scopes, saves, kit or clocks.
func writeAgentDetailJSON(w http.ResponseWriter, r *http.Request, v any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(v); err != nil {
		fail(w, err)
		return
	}
	if err := r.Context().Err(); err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Add("Vary", "Authorization, Cookie")
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, sha256.Sum256(body.Bytes())))
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body.Bytes()))
}

// savesSince is when run started (FT50-02: the user's later saves in
// Argo's editor are marked on its changes).
func (s *Server) savesSince(run string) (time.Time, bool) {
	m, err := store.Manifest(run)
	if err != nil {
		return time.Time{}, false
	}
	return s.runStart(m), true
}

func agentFail(w http.ResponseWriter, err error) {
	if errors.Is(err, errNoAgent) {
		writeError(w, http.StatusNotFound, err)
		return
	}
	fail(w, err)
}

// LiveAgents lists the runs whose agent process is still running (the
// Claude Code IDE sessions end with it). An error means ptyd could not be
// asked, not that the agents are gone.
func (s *Server) LiveAgents() (map[string]bool, error) {
	terms, err := s.agentTerminals()
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(terms))
	for run, info := range terms {
		if info.Alive {
			out[run] = true
		}
	}
	return out, nil
}

// AgentFollowed reports the web UI's 「跟随」 switch for run.
func (s *Server) AgentFollowed(run string) bool { return s.agents.followed(run) }

// agentFollow serves PUT /api/agents/{run}/follow {on}.
func (s *Server) agentFollow(w http.ResponseWriter, r *http.Request) {
	run := r.PathValue("run")
	if _, err := s.agentViewTerminal(run); err != nil {
		agentFail(w, err)
		return
	}
	var body struct {
		On *bool `json:"on"`
	}
	if err := decode(r, 1<<12, &body); err != nil || body.On == nil {
		writeError(w, http.StatusBadRequest, invalid("需要 on"))
		return
	}
	s.agents.setFollow(run, *body.On)
	writeJSON(w, http.StatusOK, map[string]bool{"on": *body.On})
}

// renameAgent is PUT /api/agents/{run} {title} (v1.22): store the manual
// title in the manifest. An empty title clears the rename and restores the
// native/first-prompt/directory priority.
//
// FT130-03: native asks the CLI to keep the title too, for its own resume
// list: "/rename <title>" goes through the queue (at once while idle, after
// the turn while working). Measured (composer report r13): Claude Code
// 2.1.289 writes a custom-title record, Codex 0.163 a thread_name in its
// session index. Other CLIs have no such command: refused before anything
// changes. The native records are never written by loomd.
func (s *Server) renameAgent(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Title  string `json:"title"`
		Native bool   `json:"native"`
	}
	if err := decode(r, 1<<16, &body); err != nil {
		fail(w, err)
		return
	}
	run := r.PathValue("run")
	title := strings.TrimSpace(body.Title)
	if title != "" && (model.OneLine(title) != title || len([]rune(title)) > 200) {
		fail(w, invalid("标题不能包含换行或控制字符，且不超过 200 字"))
		return
	}
	native := body.Native && title != ""
	if native {
		m, err := store.Manifest(run)
		if err != nil {
			agentFail(w, err)
			return
		}
		if !nativeRename(m.Profile.Engine) {
			fail(w, invalid("这个 CLI 没有改会话名的命令，只改了 Argo 里的名字"))
			return
		}
	}
	m, err := s.agents.rename(run, title)
	if err != nil {
		agentFail(w, err)
		return
	}
	s.agents.renamedSource(m.ID)
	if info, terr := s.agentTerminal(m.ID); terr == nil && info.Alive {
		syncTitle := m.Title
		if syncTitle == "" {
			if team, err := s.agents.team(m.ID, info.ID); err == nil {
				syncTitle = team.Title
			}
		}
		if syncTitle != "" {
			_ = s.PTY.SyncTitle(info.ID, syncTitle)
		}
	}
	res := map[string]any{"run": m.ID, "title": m.Title}
	if native {
		// The rename itself stands; the CLI's copy is reported, not fatal.
		d, err := s.Deliver(run, "/rename "+title, DeliverOptions{When: "auto", Submit: true, Source: "rename"})
		switch {
		case err != nil:
			res["native"] = "没有发给 CLI：" + err.Error()
		case d.Delivered:
			res["native"] = "已发给 CLI"
		default:
			res["native"] = "已排队，Agent 空闲后发给 CLI"
		}
	}
	writeJSON(w, http.StatusOK, res)
}

// nativeRename reports a CLI with a /rename command (FT130-03).
func nativeRename(engine string) bool {
	return providers.SlashCommandOf(engine, "/rename x") != nil
}

// setAgentNotify is PUT /api/agents/{run}/notify {level} (FT18-01): "all",
// "needs", or "" to follow the workspace and the global switches.
func (s *Server) setAgentNotify(w http.ResponseWriter, r *http.Request) {
	level, ok := decodeNotifyLevel(w, r)
	if !ok {
		return
	}
	m, err := s.agents.setNotify(r.PathValue("run"), level)
	if err != nil {
		agentFail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"run": m.ID, "notify": m.Notify})
}

func decodeNotifyLevel(w http.ResponseWriter, r *http.Request) (string, bool) {
	var body struct {
		Level *string `json:"level"`
	}
	if err := decode(r, 1<<12, &body); err != nil || body.Level == nil || !model.ValidNotify(*body.Level) {
		writeError(w, http.StatusBadRequest, invalid("level 只能是 all、needs 或空字符串"))
		return "", false
	}
	return *body.Level, true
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
	if s.streamAgentEvents(ctx, sub, ws, func(ev agentEvent) bool { return sendJSON(ctx, conn, ev) == nil }, signal) {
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
	if terms, err := s.agentCardTerminals(); err == nil {
		wait := time.Now().Add(firstLoadWait)
		for run, info := range terms {
			if ws != "" && info.WS != ws {
				continue
			}
			if !s.agents.ensureLoadedBy(run, wait) {
				continue // the first read is in flight; the poll publishes it
			}
			if v, err := s.agents.team(run, info.ID); err == nil {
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
			data, err := json.Marshal(ev)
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
