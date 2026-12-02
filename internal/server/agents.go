package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/ledger"
	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/state"
	"loom/internal/agent/store"
	"loom/internal/ptyd"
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
	view                teamView
	viewRev             string
	viewAt              time.Time
	viewProcessDeferred bool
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

// team is the run's team view (summary / event / attention path without
// detail-only disk reads or lead Process building).
func (h *agentHub) team(run, terminal string) (teamView, error) {
	v, _, err := h.teamWithManifest(run, terminal, false)
	return v, err
}

// teamWithProcess is the run's team view with lead Process populated, without
// detail-only disk reads.
func (h *agentHub) teamWithProcess(run, terminal string) (teamView, error) {
	v, _, err := h.teamWithManifest(run, terminal, true)
	return v, err
}

// teamDetail is the full detail view for HTTP responses, populating detail-only
// disk reads outside e.mu.
func (h *agentHub) teamDetail(run, terminal string) (teamView, error) {
	v, m, err := h.teamWithManifest(run, terminal, true)
	if err != nil {
		return teamView{}, err
	}
	// Outside the view cache and e.mu: the snapshot it compares with refreshes
	// on its own, and the comparison is a small file read.
	v.Env = h.s.envDiff(m)
	// The ledger is re-read after the cached team view so a status edit made
	// from the card is visible on the next poll.
	if m.Leader {
		if l, err := ledger.Load(m.ID); err == nil {
			lv := toLedgerView(l)
			v.Ledger = &lv
		}
	}
	// FT150-02: a Leader that started with another lead prompt keeps it
	// (resume replays the first system prompt); say so.
	v.LeadPrompt = leadPromptNotice(m)
	// Re-read like the ledger: a conclusion marked from the answer layer shows
	// on the next load of the session pane.
	l, notice, err := viewConclusions(m.ID)
	if err != nil {
		notice = err.Error()
	}
	v.Conclusions, v.ConclusionsNotice, v.ConclusionsReadOnly = l.Items, notice, l.ReadOnly
	if len(l.Items) == 0 {
		v.Conclusions = nil
	}
	return v, nil
}

func (h *agentHub) teamWithManifest(run, terminal string, includeProcess bool) (teamView, model.Manifest, error) {
	e, err := h.load(run)
	if err != nil {
		return teamView{}, model.Manifest{}, err
	}
	defer e.mu.Unlock()
	if e.viewRev != e.snap.Revision || time.Since(e.viewAt) >= viewMaxAge || e.viewAt.IsZero() {
		// A failed incremental refresh keeps both the prior snapshot and its
		// metadata until the replacement whole-transcript read is installed.
		e.view = buildTeamView(e.manifest, terminal, e.snap, time.Now(), h.s.projectName(e.manifest.WorkspaceID), e.metadata, includeProcess)
		e.view.EnvNote = envNote(e.manifest)
		e.view.Revision = shortRevision(e.snap.Revision)
		h.searches.observe(e.manifest.Profile.Name, e.snap)
		h.forkTitle(e.view.Fork)
		e.viewRev, e.viewAt = e.snap.Revision, time.Now()
		e.viewProcessDeferred = !includeProcess
		e.files.Store(newRunFiles(e.manifest, e.view.Title, e.snap, h.s.runStart(e.manifest)))
	} else if includeProcess && e.viewProcessDeferred {
		if len(e.snap.Agents) > 0 {
			e.view.Process = process(e.snap.Agents[0], "")
		}
		e.viewProcessDeferred = false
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
	snap := e.snap
	if terminal != "" && hasPermissionAsk(snap) {
		if info, err := h.s.PTY.Get(terminal); err == nil {
			answeredAt := h.permissionAnsweredAt(terminal, info.InputAt, false) // under e.mu: never wait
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
	v.Workflows = currentWorkflows(v.Workflows, snap, e.track.ResetAt)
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
	return e.waitingView(v), e.manifest, nil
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
// Callers holding e.mu must pass wait=false so the mutex is never held across
// signalReplayWait.
func (h *agentHub) permissionAnsweredAt(terminal string, inputAt time.Time, wait bool) time.Time {
	answeredAt := inputAt
	if terminal != "" && h.s != nil && h.s.PTY != nil {
		if seen := h.s.terminalSignals(terminal, "", wait); seen.ok && seen.status.State == "working" && seen.status.At.After(answeredAt) {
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
	snap := e.snap
	if len(snap.Agents) > 1 {
		now := time.Now()
		activeWfs := activeWorkflowSet(snap, e.track.ResetAt)
		for i := 1; i < len(snap.Agents); i++ {
			if snap.Agents[i].ID == id {
				if reconciled, changed := reconcileMember(snap, snap.Agents[i], activeWfs, e.track.ResetAt, now); changed {
					agents := slices.Clone(snap.Agents)
					agents[i] = reconciled
					snap.Agents = agents
				}
				break
			}
		}
	}
	v, ok := buildMemberWithMetadata(e.manifest, snap, id, e.metadata)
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
	return s.WS.ProjectName(wsID)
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

// workingChild reports a live process the terminal's agent started after
// since, so a silent CLI is running a long command and is not stuck.
func (s *Server) workingChild(terminal string, since time.Time) bool {
	if terminal == "" {
		return false
	}
	info, err := s.PTY.Get(terminal)
	return err == nil && info.Alive && providers.HasChildStartedAfter(info.PID, since)
}

// agentTerminals lists the agent terminals, by run.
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

func latestAgentTerminals(list []ptyd.Info) map[string]ptyd.Info {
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
	return out
}

func (s *Server) releasedShellHasUnmanagedCLI(info ptyd.Info) bool {
	if agentOf(info) != nil || endedAgentOf(info) == nil || !info.Alive || info.PID <= 0 {
		return false
	}
	engine, _ := providers.UnmanagedProcessEngine(s.terminalObservations.foreground(info, providers.ForegroundProcesses))
	return engine != ""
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
	out := latestAgentTerminals(list)
	// Historical shells must not mark a newer launch as exited.
	for run, info := range out {
		if endedAgentOf(info) != nil || !info.Alive {
			s.agents.ptyExited(run)
		}
	}
	return out
}

// activeAgentCardTerminals omits released shells currently running a live
// unmanaged CLI, so listings and event streams yield to the unmanaged CLI
// while direct read-by-run endpoints keep using agentCardTerminals.
func (s *Server) activeAgentCardTerminals() (map[string]ptyd.Info, error) {
	list, err := s.PTY.List()
	if err != nil {
		return nil, err
	}
	return s.activeAgentsFromTerminals(list), nil
}

func (s *Server) activeAgentsFromTerminals(list []ptyd.Info) map[string]ptyd.Info {
	out := latestAgentTerminals(list)
	for run, info := range out {
		if s.releasedShellHasUnmanagedCLI(info) {
			delete(out, run)
			continue
		}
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

// WithManifest runs fn, a rewrite of the run's manifest outside the hub (the
// restore's new launch id), under the lock every manifest rewrite in loomd
// holds; the hub's cached manifest takes the result (BG226-01).
func (s *Server) WithManifest(run string, fn func() error) error {
	return s.agents.withManifest(run, fn)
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
