package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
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
	"loom/internal/perfmode"
	"loom/internal/procid"
	"loom/internal/ptyd"
)

// defaultAskScreen lets teamWithEvent keep the package's askScreen test hook.
var defaultAskScreen = askScreen

// Agent views are rebuilt from providers.Load at most once per Timing.LoadEvery,
// and reused while the snapshot revision is unchanged (refreshed after
// viewMaxAge so "quiet for N minutes" wording stays current).
var viewMaxAge = 30 * time.Second

type agentRun struct {
	mu contextMutex
	// position caches the screen position of a several-question dialog by
	// the terminal's output and input times: views read it every poll, and a
	// screen is rebuilt from up to 1 MiB of output (BG158-01).
	position dialogCache
	manifest model.Manifest
	loader   *providers.Loader // replaced, under mu, when a rebuild finishes
	// A private member read or interruption may advance beyond a whole
	// scan. Catch it up at handoff before serving the complete snapshot.
	refreshAfterLoad bool
	memberHandoff    bool           // first scan finished: no new private readers
	memberReads      sync.WaitGroup // Add under mu, only before memberHandoff
	snap             model.Snapshot
	metadata         map[string]providers.TaskMeta // paired with snap, including during a rebuild
	loadedAt         time.Time

	// Native completions in the most recent snapshot observation, under mu.
	snapshotDone map[string]time.Time

	view                teamView
	viewRev             string
	viewAt              time.Time
	viewProcessDeferred bool
	// A run's first snapshot read parses its whole native transcript from
	// offset 0; a long-lived Codex rollout can be gigabytes and take seconds.
	// So can a later one, when the transcript was replaced or truncated or the
	// CLI switched to another session. Both run in a background goroutine that
	// does not hold mu (see readAll): views of the run, the other Agents and
	// every listing keep working. ready closes on the first snapshot of the
	// current launch. Listings can check it without waiting for mu.
	readyMu sync.Mutex // guards replacement of ready under mu
	ready   chan struct{}
	loading atomic.Pointer[agentRead]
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
	ptyOrder     uint64                    // newest terminal view, including pending confirmations
	// workingAt keeps, per ptyd pid, whether a working turn was seen. A
	// restart notification reads the old pid's entry; a reader that observed
	// the run through the new pid must not erase what the old daemon showed.
	workingAt map[int]bool
	termsAt   map[int]map[string]bool
	// A restore can beat the poll to a daemon restart. Only the restart
	// check may consult the previous launch, never a live terminal probe.
	priorWorkingAt map[int]bool
	// earlier is the answer layer's index of turns past the live windows.
	earlier earlierTurns
	// files is the run's change set for the other runs' same-file hints
	// (agent_overlap.go), replaced with each rebuilt view; read without mu.
	files atomic.Pointer[runFiles]
	// dialog caches the last screen check of a permission dialog
	// (permissionDialogOpen), under mu.
	dialog dialogCheck
	// overlaps caches the last computed fileOverlaps slice (immutable) tagged
	// with agentHub.filesGen, under mu.
	overlaps    []overlapView
	overlapsGen uint64
	// workingChild caches HasChildStartedAfter for silent-stuck detection, under mu.
	workingChild workingChildCheck
	// staleWorkflow caches managed Claude stale WorkflowRunning screen/proc probes, under mu.
	staleWorkflow staleWorkflowCheck
	// idlePrompt caches screen corroboration for Notification(idle_prompt) clearing stale asks, under mu.
	idlePrompt idlePromptCheck
	// closed marks a historical run retained in agentHub.runs after its
	// terminal left keep. Live-only state (follow, continues, active overlap
	// files, PTY observations, active writers) ignores closed runs.
	closed atomic.Bool
	// A PTY restart invalidates in-flight reads. Ordinary LRU eviction
	// still lets a historical read finish on its original entry.
	forgotten atomic.Bool
	// nativeTitleSync records the last Argo-written native title for this run
	// so a concurrent whole-transcript readAll applies it to its newly installed
	// frozen Loader without dropping the update. Guarded by mu.
	nativeTitleSync nativeTitleSyncState
	// lastAccess is a monotonic access sequence under agentHub.mu for LRU
	// eviction of closed runs.
	lastAccess uint64
}

type nativeTitleSyncState struct {
	gen       uint64
	engine    string
	sessionID string
	title     string
}

type staleWorkflowCheck struct {
	terminal        string
	pid             int
	outputAt        time.Time
	earliestStarted time.Time
	at              time.Time
	check           manualWorkflowCheck
}

type idlePromptCheck struct {
	terminal     string
	idlePromptAt time.Time
	at           time.Time
	clean        bool
}

type workingChildCheck struct {
	terminal string
	pid      int
	since    time.Time
	at       time.Time
	alive    bool
}

const workingChildCacheTTL = 2 * time.Second

type dialogCheck struct {
	terminal  string
	inputAt   time.Time
	outputAt  time.Time
	at        time.Time
	open      bool
	idleClean bool
}

// pendingRead returns the channel to wait on, or nil if already loaded.
func (e *agentRun) pendingRead() <-chan struct{} {
	e.readyMu.Lock()
	defer e.readyMu.Unlock()
	select {
	case <-e.ready:
		return nil
	default:
		return e.ready
	}
}

func (e *agentRun) loaded() bool { return e.pendingRead() == nil }

type ptyObservation struct {
	pid     int
	working bool
}

type ptyRunObservation struct {
	ws        string
	working   bool
	launch    string
	terminals map[string]bool
}

type agentHub struct {
	s         *Server
	mu        sync.Mutex
	runs      map[string]*agentRun
	accessSeq uint64 // monotonic counter under mu for closed-run LRU eviction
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

	// forkTitles caches resolved sidebar titles for closed fork-source runs so
	// active forks do not re-load and evict their closed parent's transcript on
	// every poll tick.
	forkTitleMu sync.Mutex
	forkTitles  map[string]cachedForkTitle

	// follow is the web UI's 「跟随」 per run (v1.22: openDiff previews).
	// It only lives in loomd's memory.
	follow map[string]bool

	snapshots snapshotSubscribers

	subMu sync.Mutex
	subs  map[*agentSub]struct{}
	stop  context.CancelFunc
	// Order of card observations, independent of revision hashes.
	eventOrder atomic.Uint64
	// Terminal listings for the poll, initial snapshots and resyncs.
	list           func(context.Context) ([]ptyd.Info, int, error)
	defaultListPtr uintptr
	listUnclaimed  func(context.Context) ([]ptyd.Info, int, int, error)
	// closed: Server.Close began; no poll starts after it.
	closed bool
	// wake asks the poll for an immediate pass: a whole-transcript read just
	// landed, and its run should reach the subscribers now, not a tick later.
	wake chan struct{}
	// filesGen advances whenever any run's file change set (path/time/start/title)
	// changes or a run with changes leaves the hub, letting team views reuse
	// cached overlaps in O(1).
	filesGen        atomic.Uint64
	overlapComputes atomic.Int64  // test instrumentation
	pollPasses      atomic.Uint64 // test instrumentation
}

func newAgentHub(s *Server) *agentHub {
	teams := providers.NewSharedTeams(func() time.Duration { return time.Duration(s.loadEvery.Load()) })
	h := &agentHub{s: s, runs: map[string]*agentRun{}, follow: map[string]bool{}, subs: map[*agentSub]struct{}{}, wake: make(chan struct{}, 1), searches: newSearchLedger(), teams: teams}
	defaultList := func(ctx context.Context) ([]ptyd.Info, int, error) {
		return s.PTY.ListWithPIDContext(ctx)
	}
	h.list = defaultList
	h.defaultListPtr = reflect.ValueOf(defaultList).Pointer()
	h.filesGen.Store(1)
	return h
}

// setFollow records whether an agent's changes open previews in Argo.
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
	return h.entryContext(context.Background(), run)
}

func (h *agentHub) entryContext(ctx context.Context, run string) (*agentRun, error) {
	h.mu.Lock()
	if e := h.runs[run]; e != nil {
		h.accessSeq++
		e.lastAccess = h.accessSeq
		h.mu.Unlock()
		return e, nil
	}
	h.mu.Unlock()
	// A new entry reads the manifest under the run's manifest lock, so it
	// cannot cache a file a rewrite in flight is about to replace (BG226-01).
	unlock, err := h.lockRunContext(ctx, run)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return h.entryWithRunLock(run)
}

// The caller holds the manifest lock, also used to serialize a cold load of
// attention.json with a mark being saved just as the previous entry expires.
func (h *agentHub) entryWithRunLock(run string) (*agentRun, error) {
	h.mu.Lock()
	if e := h.runs[run]; e != nil {
		h.accessSeq++
		e.lastAccess = h.accessSeq
		h.mu.Unlock()
		return e, nil
	}
	h.mu.Unlock()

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

	h.mu.Lock()
	defer h.mu.Unlock()
	if existing := h.runs[run]; existing != nil {
		h.accessSeq++
		existing.lastAccess = h.accessSeq
		return existing, nil
	}
	h.accessSeq++
	e.lastAccess = h.accessSeq
	h.runs[run] = e
	return e, nil
}

// reloadManifests rereads the manifest of every run in the hub after the
// purge of internal data rewrote their titles (BG123-01); a rename or a
// view would otherwise keep the old title. Each run is read and updated under
// lockRun -> entry.mu (matching withManifest) so a stale unlocked read cannot
// revert a concurrent restart/rename/switch mutation.
func (h *agentHub) reloadManifests() {
	h.mu.Lock()
	ids := make([]string, 0, len(h.runs))
	for id := range h.runs {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		func() {
			unlock := h.lockRun(id)
			defer unlock()
			h.mu.Lock()
			cur := h.runs[id]
			h.mu.Unlock()
			if cur == nil {
				return
			}
			cur.mu.Lock()
			defer cur.mu.Unlock()
			m, err := store.Manifest(id)
			if err != nil {
				return
			}
			h.setManifestLocked(cur, m)
		}()
	}
	if h.s != nil && h.s.queue != nil {
		h.s.queue.invalidateTeamsCache()
	}
	invalidateNewestRunsCache()
}

// lockRun takes the run's manifest lock. It does not depend on the run's
// hub entry, which comes and goes with the poll: every rewrite of a manifest
// in loomd (the purge, a rename, a resume's new launch id) holds it, so none
// of them writes back a manifest another one replaced (BG212-02, BG226-01).
func (h *agentHub) lockRun(run string) func() {
	unlock, _ := h.lockRunContext(context.Background(), run)
	return unlock
}

func (h *agentHub) lockRunContext(ctx context.Context, run string) (func(), error) {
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
	release := func() {
		h.manifestMu.Lock()
		if l.users--; l.users == 0 {
			delete(h.manifestLocks, run)
		}
		h.manifestMu.Unlock()
	}
	if err := l.mu.LockContext(ctx); err != nil {
		release()
		return nil, err
	}
	return func() {
		l.mu.Unlock()
		release()
	}, nil
}

type runLock struct {
	mu    contextMutex
	users int // holders and waiters; the lock is dropped at 0
}

func (h *agentHub) listWithUnclaimed(ctx context.Context) ([]ptyd.Info, int, int, error) {
	if h.listUnclaimed != nil {
		return h.listUnclaimed(ctx)
	}
	if h.list != nil && h.defaultListPtr != 0 && reflect.ValueOf(h.list).Pointer() == h.defaultListPtr && h.s != nil && h.s.PTY != nil {
		return h.s.PTY.ListWithPIDAndUnclaimedContext(ctx)
	}
	list, pid, err := h.list(ctx)
	return list, pid, 0, err
}

func (e *agentRun) recordTermAtLocked(pid int, termID string) {
	if pid <= 0 || termID == "" {
		return
	}
	if e.termsAt == nil {
		e.termsAt = map[int]map[string]bool{}
	}
	set := e.termsAt[pid]
	if set == nil {
		set = map[string]bool{}
		e.termsAt[pid] = set
	}
	set[termID] = true
}

func (e *agentRun) clearLaunchProbesLocked() {
	e.observations = nil
	e.termsAt = nil
	e.ptyOrder = 0
	e.dialog = dialogCheck{}
	e.position = dialogCache{}
	e.workingChild = workingChildCheck{}
	e.staleWorkflow = staleWorkflowCheck{}
	e.idlePrompt = idlePromptCheck{}
}

type agentLaunch struct{ id, engine string }

func launchOf(m model.Manifest) agentLaunch {
	return agentLaunch{m.LaunchID, m.Profile.Engine}
}

func (h *agentHub) setManifestLocked(e *agentRun, m model.Manifest) {
	if launchOf(e.manifest) != launchOf(m) {
		// A rebuild can keep serving the previous snapshot only within
		// one launch. Keep existing first-read waiters on the same channel.
		if e.loaded() {
			e.readyMu.Lock()
			e.ready = make(chan struct{})
			e.readyMu.Unlock()
			e.memberHandoff = false
		}
		e.loader, e.snap, e.metadata = h.teams.Loader(), model.Snapshot{}, nil
		e.loadedAt = time.Time{}
		e.snapshotDone = nil
		e.track = state.Tracker{SeenAt: e.track.SeenAt, ResetAt: e.track.ResetAt}
		e.waitingCurrent = nil
		e.priorWorkingAt, e.workingAt = e.workingAt, nil
		e.clearLaunchProbesLocked()
	}
	e.manifest, e.viewRev, e.viewAt = m, "", time.Time{}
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
		h.setManifestLocked(e, m)
	}
	if h.s != nil && h.s.queue != nil {
		h.s.queue.invalidateTeamsCache()
	}
	invalidateNewestRunsCache()
	return nil
}

// lockManifest is the hub's LockText for run manifests: the purge rewrites
// one inside withManifest.
func (h *agentHub) lockManifest(path string, fn func() error) error {
	return h.withManifest(filepath.Base(filepath.Dir(path)), fn)
}

const (
	defaultClosedCachedRuns = 64
	ecoClosedCachedRuns     = 0
)

// maxClosedCachedRuns bounds how many recently accessed closed/historical runs
// stay cached in agentHub.runs after their terminal leaves keep.
var maxClosedCachedRuns = defaultClosedCachedRuns

func effectiveClosedCachedRuns() int {
	if maxClosedCachedRuns == defaultClosedCachedRuns {
		return perfmode.Pick(defaultClosedCachedRuns, ecoClosedCachedRuns)
	}
	return maxClosedCachedRuns
}

func (h *agentHub) forget(keep map[string]bool) {
	h.mu.Lock()
	droppedFiles := false
	var evicted []string
	for run, e := range h.runs {
		if !keep[run] {
			e.forgotten.Store(true)
			e.closed.Store(true)
			if f := e.files.Swap(nil); f != nil && len(f.at) > 0 {
				droppedFiles = true
			}
			delete(h.runs, run)
			delete(h.follow, run)
			evicted = append(evicted, run)
			// The run left the hub: forget its automatic-continuation counters
			// and any deferred retry as well.
			if h.s != nil && h.s.continues != nil {
				h.s.continues.drop(run)
			}
		}
	}
	for run := range h.follow {
		if !keep[run] {
			delete(h.follow, run)
		}
	}
	if droppedFiles {
		h.filesGen.Add(1)
	}
	h.mu.Unlock()
	if len(evicted) > 0 && h.s != nil {
		if h.s.trust != nil {
			h.s.trust.dropRuns(evicted)
		}
		if h.s.nativeTitles != nil {
			h.s.nativeTitles.dropRuns(evicted)
		}
	}
}

// markActive clears the closed flag on runs currently present in keep so
// resumed runs immediately restore their active overlap change sets before
// the poll loop builds their views.
func (h *agentHub) markActive(keep map[string]bool) {
	h.mu.Lock()
	for run := range keep {
		if e := h.runs[run]; e != nil {
			e.closed.Store(false)
		}
	}
	h.mu.Unlock()
}

// prune keeps live-only state (follow, continues, active overlap files, PTY
// observations) scoped strictly to active terminal runs in keep, while
// retaining recently accessed closed/historical runs in a bounded LRU inside
// h.runs so browsing ended runs does not cold-reparse transcripts on every
// poll tick.
func (h *agentHub) prune(keep map[string]bool) {
	h.mu.Lock()
	droppedFiles := false
	closedCount := 0
	var newlyClosed []*agentRun
	for run, e := range h.runs {
		if keep[run] {
			e.closed.Store(false)
			continue
		}
		delete(h.follow, run)
		if h.s != nil && h.s.continues != nil {
			h.s.continues.drop(run)
		}
		if !e.closed.Swap(true) {
			newlyClosed = append(newlyClosed, e)
		}
		if prev := e.files.Swap(nil); prev != nil && len(prev.at) > 0 {
			droppedFiles = true
		}
		closedCount++
	}
	for run := range h.follow {
		if !keep[run] {
			delete(h.follow, run)
		}
	}
	limit := effectiveClosedCachedRuns()
	if limit < 0 {
		limit = 0
	}
	var evicted []string
	if closedCount > limit {
		type closedEntry struct {
			run        string
			lastAccess uint64
		}
		closed := make([]closedEntry, 0, closedCount)
		for run, e := range h.runs {
			if !keep[run] {
				closed = append(closed, closedEntry{run: run, lastAccess: e.lastAccess})
			}
		}
		slices.SortFunc(closed, func(a, b closedEntry) int {
			if c := cmp.Compare(a.lastAccess, b.lastAccess); c != 0 {
				return c
			}
			return cmp.Compare(a.run, b.run)
		})
		evicted = make([]string, 0, closedCount-limit)
		for _, c := range closed[:closedCount-limit] {
			delete(h.runs, c.run)
			evicted = append(evicted, c.run)
		}
	}
	if droppedFiles {
		h.filesGen.Add(1)
	}
	h.mu.Unlock()

	if len(evicted) > 0 && h.s != nil {
		if h.s.trust != nil {
			h.s.trust.dropRuns(evicted)
		}
		if h.s.nativeTitles != nil {
			h.s.nativeTitles.dropRuns(evicted)
		}
	}

	// Drop live PTY observation caches outside h.mu to preserve e.mu -> h.mu
	// lock order; recheck closed under e.mu in case markActive resumed the run.
	for _, e := range newlyClosed {
		e.mu.Lock()
		if e.closed.Load() {
			e.clearLaunchProbesLocked()
			e.priorWorkingAt, e.workingAt = nil, nil
		}
		e.mu.Unlock()
	}
}

// manifest is the run's manifest. It never waits for a transcript read, so a
// view can name what the manifest alone decides (session, Leader, fork, the
// created order key of OR-006) while the first read is still running.
func (h *agentHub) manifest(run string) (model.Manifest, error) {
	return h.manifestContext(context.Background(), run)
}

func (h *agentHub) manifestContext(ctx context.Context, run string) (model.Manifest, error) {
	e, err := h.entryContext(ctx, run)
	if err != nil {
		return model.Manifest{}, err
	}
	if err := e.mu.LockContext(ctx); err != nil {
		return model.Manifest{}, err
	}
	defer e.mu.Unlock()
	return e.manifest, nil
}

// load returns the run's manifest and current snapshot, locked; the caller
// unlocks. A run that has never been read waits for its first read (a caller
// that must not wait asks ensureLoadedBy first).
func (h *agentHub) load(run string) (*agentRun, error) {
	return h.loadContext(context.Background(), run)
}

func (h *agentHub) loadContext(ctx context.Context, run string) (*agentRun, error) {
	return h.lockEntry(ctx, run, true)
}

// Guarded writers refresh under the hook lock, so they only need the
// current launch's complete first read here.
func (h *agentHub) lockEntry(ctx context.Context, run string, refresh bool) (*agentRun, error) {
	for {
		e, err := h.entryContext(ctx, run)
		if err != nil {
			return nil, err
		}
		if err := h.lockLoaded(ctx, e, refresh); err != nil {
			return nil, err
		}
		if !e.forgotten.Load() {
			return e, nil
		}
		e.mu.Unlock()
	}
}

// Check readiness under the same lock as the snapshot. A relaunch can occur
// between a reader waking up and its acquisition of the run lock.
func (h *agentHub) lockLoaded(ctx context.Context, e *agentRun, refresh bool) error {
	for {
		if err := e.mu.LockContext(ctx); err != nil {
			return err
		}
		ready := e.pendingRead()
		if ready == nil {
			if refresh && h.s != nil && time.Since(e.loadedAt) >= time.Duration(h.s.loadEvery.Load()) {
				h.refresh(e)
			}
			return nil
		}
		h.readAll(e)
		e.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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
	h.installSnapshot(e, snap)
}

// installSnapshot runs under e.mu. The live loader sees new prompts before
// the history index does. Expire its TTL once per turn, never per tool event.
func (h *agentHub) installSnapshot(e *agentRun, snap model.Snapshot) {
	if h.s.sessions != nil && newHistoryTurn(e.snap, snap) {
		h.s.sessions.InvalidateVault()
	}
	e.snap, e.metadata = snap, e.loader.TaskMetadata()
}

func newHistoryTurn(prev, next model.Snapshot) bool {
	if !next.Observed || len(next.Agents) == 0 || next.Agents[0].Source == "" {
		return false
	}
	if !prev.Observed || len(prev.Agents) == 0 || prev.Agents[0].Source != next.Agents[0].Source {
		return true
	}
	a, b := prev.Agents[0].UserTurns, next.Agents[0].UserTurns
	return len(a) != len(b) || (len(b) > 0 && a[len(a)-1].NativeID != b[len(b)-1].NativeID)
}

// wholeLoad reads a run's whole native transcript with its Loader. Tests
// replace it to hold a read in flight; production reads the native records.
var defaultWholeLoad = func(l *providers.Loader, m model.Manifest) model.Snapshot { return l.Load(m) }

var wholeLoad atomic.Pointer[func(*providers.Loader, model.Manifest) model.Snapshot]

func init() { wholeLoad.Store(&defaultWholeLoad) }

// Readers that require fresh records can wait for a rebuild without
// holding the run or hook lock. Each read has its own completion channel.
type agentRead struct {
	started time.Time
	done    chan struct{}
}

// readAll starts the whole-transcript read of e unless one is running. The
// read uses its own Loader and holds no lock; only the install at the end takes
// e.mu. This is what keeps a multi-gigabyte rollout from stalling anyone who
// needs the run's lock (every view of it, the poll's PTY bookkeeping, a rename)
// or the serial poll itself.
func (h *agentHub) readAll(e *agentRun) *agentRead {
	var read *agentRead
	for {
		if active := e.loading.Load(); active != nil {
			return active
		}
		read = &agentRead{started: time.Now(), done: make(chan struct{})}
		if e.loading.CompareAndSwap(nil, read) {
			break
		}
	}
	// Not a goBG goroutine: Close must not wait seconds for a huge transcript.
	// The goroutine takes the manifest itself, so a caller that holds e.mu
	// (refresh) never waits for it.
	go func() {
		e.mu.Lock()
		defer e.mu.Unlock()
		defer close(read.done)
		defer e.loading.Store(nil)
		for {
			m := e.manifest
			titleGen := e.nativeTitleSync.gen
			previous := e.loadedAt
			e.mu.Unlock()
			// Keep the entry's incremental member parser independent until the
			// complete first snapshot replaces it below.
			l := h.teams.Loader()
			loadedAt := time.Now()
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
			if launchOf(m) != launchOf(e.manifest) {
				continue // a restored run needs its own parser and runtime
			}
			// A concurrent refresh may already have read past this scan.
			// Keep the invalidation until the new loader can read the tail.
			if e.refreshAfterLoad || e.loadedAt != previous {
				loadedAt = time.Time{}
				e.refreshAfterLoad = false
			}
			if e.nativeTitleSync.gen != titleGen {
				l.ApplyNativeTitle(e.nativeTitleSync.engine, e.nativeTitleSync.sessionID, e.nativeTitleSync.title)
				loadedAt = time.Time{}
				e.viewRev, e.viewAt = "", time.Time{}
			}
			e.loader, e.loadedAt = l, loadedAt
			h.installSnapshot(e, snap)
			if !e.loaded() {
				close(e.ready)
			}
			select {
			case h.wake <- struct{}{}:
			default:
			}
			return
		}
	}()
	return read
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
	return h.ensureLoadedByContext(context.Background(), run, deadline)
}

func (h *agentHub) ensureLoadedByContext(ctx context.Context, run string, deadline time.Time) bool {
	if ctx.Err() != nil {
		return false
	}
	e, err := h.entryContext(ctx, run)
	if err != nil {
		return ctx.Err() == nil
	}
	ready := e.pendingRead()
	if ready == nil {
		return true
	}
	read := h.readAll(e)
	// Waiting is only worth it while the read may still be an ordinary short
	// one; a request that arrives after firstLoadWait has passed gets the answer
	// at once instead of paying the wait again on every call (the poll's every
	// tick, a page that keeps refreshing its listing).
	if limit := read.started.Add(firstLoadWait); limit.Before(deadline) {
		deadline = limit
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-ready:
		return e.loaded()
	case <-ctx.Done():
		return false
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

// teamForDigest projects a run's teamView for digestAgents without inserting
// non-resident historical runs into h.runs or mutating e.files/h.filesGen/
// h.wake/h.searches.
func (h *agentHub) teamForDigest(m model.Manifest, now time.Time) (teamView, error) {
	if now.IsZero() {
		now = time.Now()
	}
	projectView := func(manifest model.Manifest, snap model.Snapshot, metadata map[string]providers.TaskMeta, track state.Tracker) teamView {
		project := ""
		if h.s != nil {
			project = h.s.projectName(manifest.WorkspaceID)
		}
		v := buildTeamView(manifest, "", snap, now, project, metadata, false)
		v.Revision = shortRevision(snap.Revision)
		raw := state.Of(snap, track.ResetAt, now)
		v.View, v.evidenceAt = track.Update(raw, now), raw.At
		v.View = handedView(v.View, v.HandedTo)
		v.observed = raw
		v.processExited = snap.ProcessExited
		applyWakeup(&v, now, track.ResetAt)
		v.Members = currentMembers(v.Members, snap, manifest.Profile.Engine, track.ResetAt, now)
		if stuckBeforeReset(v.Stuck, track.ResetAt) {
			v.Stuck = nil
		}
		if v.Stuck != nil && v.Stuck.Suspected && v.State == state.Working {
			v.Attention = state.AttentionStuck
		} else if v.Attention == state.AttentionStuck && (v.Stuck == nil || !v.Stuck.Suspected) {
			v.Attention = state.Attention(v.State, v.Unread, v.StateStartedAt, now)
		}
		v.UnreadReplies = unreadReplyCount(manifest, snap, v, track.SeenAt, track.ResetAt)
		return v
	}

	h.mu.Lock()
	e := h.runs[m.ID]
	h.mu.Unlock()

	var v teamView
	if e != nil {
		if err := h.lockLoaded(context.Background(), e, true); err != nil {
			return teamView{}, err
		}
		v = projectView(e.manifest, e.snap, e.metadata, e.track)
		e.mu.Unlock()
	} else {
		if _, err := store.Dir(m.ID); err != nil {
			return teamView{}, errNoAgent
		}
		l := h.teams.Loader()
		snap := (*wholeLoad.Load())(l, m)
		var track state.Tracker
		var marks agentMarks
		if err := store.Read(m.ID, marksFile, &marks); err == nil {
			track.SeenAt, track.ResetAt = marks.SeenAt, marks.ResetAt
		}
		v = projectView(m, snap, l.TaskMetadata(), track)
	}
	if h.s != nil {
		if h.s.PhoneWaits != nil {
			v = withPhoneWaits(v, m.ID, h.s.PhoneWaits(m.ID))
		}
		if h.s.BrowserAsks != nil {
			v = withBrowserAsks(v, m.ID, h.s.BrowserAsks(m.ID))
		}
	}
	return v, nil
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
	return h.teamDetailWithEvent(context.Background(), run, terminal, nil)
}

func (h *agentHub) teamDetailWithEvent(ctx context.Context, run, terminal string, ev *agentEvent) (teamView, error) {
	v, m, err := h.teamWithEvent(ctx, run, terminal, nil, 0, true, ev)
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
	return h.teamWithInfo(run, terminal, nil, 0, includeProcess)
}

// teamWithInfo builds run's teamView reusing a caller-supplied ptyd.Info and
// ptyd PID (from ListWithPID) whenever provided, and runs any blocking PTY/proc
// probes outside e.mu so concurrent readers and listings never stall on
// ptyd's serialized observation pipe.
func (h *agentHub) teamWithInfo(run, terminal string, info *ptyd.Info, pid int, includeProcess bool) (teamView, model.Manifest, error) {
	return h.teamWithInfoContext(context.Background(), run, terminal, info, pid, includeProcess)
}

func (h *agentHub) teamWithInfoContext(ctx context.Context, run, terminal string, info *ptyd.Info, pid int, includeProcess bool) (teamView, model.Manifest, error) {
	return h.teamWithEvent(ctx, run, terminal, info, pid, includeProcess, nil)
}

func (h *agentHub) teamWithEvent(ctx context.Context, run, terminal string, info *ptyd.Info, pid int, includeProcess bool, ev *agentEvent) (teamView, model.Manifest, error) {
	listed := info // Keep the original terminal identity across a probe retry.
	if info != nil && terminal == "" {
		terminal = info.ID
	}
retry:
	e, err := h.loadContext(ctx, run)
	if err != nil {
		return teamView{}, model.Manifest{}, err
	}
	if listed != nil && !matchesAgentTerminal(*listed, e.manifest) {
		e.mu.Unlock()
		return teamView{}, model.Manifest{}, errNoAgent
	}

	var resolvedForkTitle string
	refreshViewLocked := func() {
		revChanged := e.viewRev != e.snap.Revision || e.viewAt.IsZero()
		if revChanged || time.Since(e.viewAt) >= viewMaxAge {
			prevEnvNote := e.view.EnvNote
			// A failed incremental refresh keeps both the prior snapshot and its
			// metadata until the replacement whole-transcript read is installed.
			e.view = buildTeamView(e.manifest, terminal, e.snap, time.Now(), h.s.projectName(e.manifest.WorkspaceID), e.metadata, includeProcess)
			// Only summary polls project members. Capture this view's slice so
			// readers can share the result outside the lock, even during refresh.
			if members := e.view.Members; len(members) > 0 {
				e.view.summaryMembers = sync.OnceValue(func() []memberSummary {
					return summarizeMemberViews(members)
				})
			}
			if revChanged {
				e.view.EnvNote = envNote(e.manifest)
				h.searches.observe(e.manifest.Profile.Name, e.snap)
			} else {
				e.view.EnvNote = prevEnvNote
			}
			e.view.Revision = shortRevision(e.snap.Revision)
			if e.view.Fork != nil && resolvedForkTitle != "" && e.view.Fork.Run == e.manifest.ForkRunID {
				e.view.Fork.Title = resolvedForkTitle
			}
			e.viewRev, e.viewAt = e.snap.Revision, time.Now()
			e.viewProcessDeferred = !includeProcess
			if !e.closed.Load() {
				prevFiles := e.files.Load()
				if revChanged || prevFiles == nil {
					next := newRunFiles(e.manifest, e.view.Title, e.snap, h.s.runStart(e.manifest))
					prev := e.files.Swap(next)
					if e.closed.Load() {
						if dropped := e.files.Swap(nil); dropped != nil && len(dropped.at) > 0 {
							h.filesGen.Add(1)
						}
					} else if !sameRunFiles(prev, next) {
						h.filesGen.Add(1)
					}
				} else if prevFiles.agent.Title != e.view.Title {
					updated := *prevFiles
					updated.agent.Title = e.view.Title
					e.files.Store(&updated)
					if e.closed.Load() {
						if dropped := e.files.Swap(nil); dropped != nil && len(dropped.at) > 0 {
							h.filesGen.Add(1)
						}
					} else {
						h.filesGen.Add(1)
					}
				}
			}
		} else {
			if includeProcess && e.viewProcessDeferred {
				if len(e.snap.Agents) > 0 {
					e.view.Process = process(e.snap.Agents[0], "")
				}
				e.viewProcessDeferred = false
			}
			if !e.closed.Load() && e.files.Load() == nil {
				next := newRunFiles(e.manifest, e.view.Title, e.snap, h.s.runStart(e.manifest))
				e.files.Store(next)
				if e.closed.Load() {
					if dropped := e.files.Swap(nil); dropped != nil && len(dropped.at) > 0 {
						h.filesGen.Add(1)
					}
				} else if len(next.at) > 0 {
					h.filesGen.Add(1)
				}
			}
		}
	}

	refreshViewLocked()

	// Determine whether any blocking PTY IPC or /proc probe is needed so it
	// executes completely outside e.mu.
	snap := e.snap
	manifest := e.manifest
	probeNow := time.Now()
	needPerm := terminal != "" && hasPermissionAsk(snap)
	needOther := manifest.Profile.Engine == "other" && terminal != "" &&
		(!snap.ProcessExited || info == nil && h.s.completedSignals(terminal).final)
	needStuck := terminal != "" && e.view.Stuck != nil && e.view.Stuck.Suspected && e.view.Stuck.Reason == "silent" && e.view.Stuck.Agent == ""
	var stuckSince time.Time
	if needStuck {
		stuckSince = e.view.Stuck.Since
	}
	staleWFEarliest, hasStaleWF := managedStaleWorkflowCandidate(manifest, snap, probeNow)
	needStaleWFCandidate := terminal != "" && hasStaleWF
	needIdlePromptCandidate := manifest.Profile.Engine == "claude" && terminal != "" && hasWaitingAsk(snap) && hasStaleIdlePromptAsk(snap)
	type multiAskProbe struct {
		questionID string
		items      []model.AskItem
	}
	var multiAsks []multiAskProbe
	if terminal != "" {
		for _, ask := range currentAsks(e.view.Asks, snap, e.track.ResetAt) {
			if len(ask.items) > 1 {
				multiAsks = append(multiAsks, multiAskProbe{questionID: ask.QuestionID, items: ask.items})
			}
		}
	}

	needInfoFetch := info == nil && terminal != "" && h.s != nil && h.s.PTY != nil && (needPerm || len(multiAsks) > 0 || needStuck || needOther || needStaleWFCandidate || needIdlePromptCandidate)

	var needPermScreen bool
	var permAnsweredAt time.Time
	var missedAsks []multiAskProbe
	var needWorkingChild bool
	var needOtherScreen bool
	var otherKind string
	var needStaleWFProbe bool
	var needIdlePromptProbe bool

	if !needInfoFetch && info != nil {
		if needPerm {
			permAnsweredAt = h.permissionAnsweredAt(terminal, info.InputAt, false)
			if manifest.Profile.Engine == "claude" {
				if !permAnsweredAt.IsZero() && snapshotPermissionDialogAfter(snap, permAnsweredAt) {
					c := e.dialog
					if !(c.terminal == terminal && c.inputAt.Equal(permAnsweredAt) && time.Since(c.at) < dialogCheckAge) {
						needPermScreen = true
					}
				}
				if !needPermScreen && hasStaleIdlePermissionAsk(snap, info, permAnsweredAt, probeNow) {
					c := e.dialog
					if !(c.terminal == terminal && c.outputAt.Equal(info.OutputAt) && time.Since(c.at) < dialogCheckAge) {
						needPermScreen = true
					}
				}
			}
		}
		for _, ma := range multiAsks {
			c := e.position
			if c.terminal != terminal || c.ask != ma.questionID || !c.outputAt.Equal(info.OutputAt) || !c.inputAt.Equal(info.InputAt) {
				missedAsks = append(missedAsks, ma)
			}
		}
		if needStuck && info.Alive {
			wc := e.workingChild
			if !(wc.terminal == terminal && wc.pid == info.PID && wc.since.Equal(stuckSince) && time.Since(wc.at) < workingChildCacheTTL) {
				needWorkingChild = true
			}
		}
		if needStaleWFCandidate && info.Alive {
			sw := e.staleWorkflow
			if !(sw.terminal == terminal && sw.pid == info.PID && sw.outputAt.Equal(info.OutputAt) && sw.earliestStarted.Equal(staleWFEarliest) && time.Since(sw.at) < workingChildCacheTTL) {
				needStaleWFProbe = true
			}
		}
		if needOther && info.Alive && AgentRunOf(*info) == manifest.ID {
			seen := h.s.terminalSignals(terminal, "", false)
			gs := genericTerminalState(*info, seen, time.Now())
			if gs.State == state.Done && !seen.final {
				if kind := providers.ComposerKind(manifest.Profile); kind != "" {
					otherKind = kind
					if _, cached := h.s.peekManualScreen(*info); !cached {
						needOtherScreen = true
					}
				}
			}
		}
	}
	if !needInfoFetch && needIdlePromptCandidate {
		ip := e.idlePrompt
		if !(ip.terminal == terminal && ip.idlePromptAt.Equal(snap.IdlePromptAt) && time.Since(ip.at) < dialogCheckAge) {
			needIdlePromptProbe = true
		}
	}

	var forkRunID string
	needForkTitle := e.view.Fork != nil && e.view.Fork.Title == ""
	if needForkTitle {
		forkRunID = e.view.Fork.Run
	}

	var fetchedPos map[string]dialogCache
	var fetchedOtherScreen *ptyd.Screen
	if needForkTitle || needInfoFetch || needPermScreen || len(missedAsks) > 0 || needWorkingChild || needOtherScreen || needStaleWFProbe || needIdlePromptProbe {
		// Snapshot current cache headers before releasing e.mu when info had to
		// be fetched first so we still skip redundant screens/proc scans.
		curDialog := e.dialog
		curPos := e.position
		curWC := e.workingChild
		curSW := e.staleWorkflow
		curIP := e.idlePrompt
		e.mu.Unlock()

		if needForkTitle {
			ref := forkRef{Run: forkRunID}
			h.forkTitleForContext(ctx, &ref, manifest.ID)
			resolvedForkTitle = ref.Title
		}

		var localInfo ptyd.Info
		if needInfoFetch {
			got, gotPID, gerr := h.s.PTY.GetWithPIDContext(ctx, terminal)
			if err := ctx.Err(); err != nil {
				return teamView{}, model.Manifest{}, err
			}
			if gerr == nil && matchesAgentTerminal(got, manifest) {
				localInfo = got
				info = &localInfo
				pid = gotPID
			}
		}
		if info != nil {
			if needInfoFetch && needPerm {
				permAnsweredAt = h.permissionAnsweredAt(terminal, info.InputAt, false)
				if manifest.Profile.Engine == "claude" {
					if !permAnsweredAt.IsZero() && snapshotPermissionDialogAfter(snap, permAnsweredAt) {
						if !(curDialog.terminal == terminal && curDialog.inputAt.Equal(permAnsweredAt) && time.Since(curDialog.at) < dialogCheckAge) {
							needPermScreen = true
						}
					}
					if !needPermScreen && hasStaleIdlePermissionAsk(snap, info, permAnsweredAt, probeNow) {
						if !(curDialog.terminal == terminal && curDialog.outputAt.Equal(info.OutputAt) && time.Since(curDialog.at) < dialogCheckAge) {
							needPermScreen = true
						}
					}
				}
			}
			if needInfoFetch && len(multiAsks) > 0 {
				for _, ma := range multiAsks {
					if curPos.terminal != terminal || curPos.ask != ma.questionID || !curPos.outputAt.Equal(info.OutputAt) || !curPos.inputAt.Equal(info.InputAt) {
						missedAsks = append(missedAsks, ma)
					}
				}
			}
			if needInfoFetch && needStuck && info.Alive {
				if !(curWC.terminal == terminal && curWC.pid == info.PID && curWC.since.Equal(stuckSince) && time.Since(curWC.at) < workingChildCacheTTL) {
					needWorkingChild = true
				}
			}
			if needInfoFetch && needStaleWFCandidate && info.Alive {
				if !(curSW.terminal == terminal && curSW.pid == info.PID && curSW.outputAt.Equal(info.OutputAt) && curSW.earliestStarted.Equal(staleWFEarliest) && time.Since(curSW.at) < workingChildCacheTTL) {
					needStaleWFProbe = true
				}
			}
			if needInfoFetch && needOther && !snap.ProcessExited && info.Alive && AgentRunOf(*info) == manifest.ID {
				seen := h.s.terminalSignals(terminal, "", false)
				gs := genericTerminalState(*info, seen, time.Now())
				if gs.State == state.Done && !seen.final {
					if kind := providers.ComposerKind(manifest.Profile); kind != "" {
						otherKind = kind
						if sc, cached := h.s.peekManualScreen(*info); cached {
							fetchedOtherScreen = &sc
						} else {
							needOtherScreen = true
						}
					}
				}
			}
		}
		if needInfoFetch && needIdlePromptCandidate {
			if !(curIP.terminal == terminal && curIP.idlePromptAt.Equal(snap.IdlePromptAt) && time.Since(curIP.at) < dialogCheckAge) {
				needIdlePromptProbe = true
			}
		}

		// Share one read-only screen across this refresh's probes: permission,
		// multi-question dialogs and idle prompts all read the same view.
		var readScreenLoaded bool
		var readScreen ptyd.Screen
		var readScreenErr error
		getReadScreen := func() (ptyd.Screen, error) {
			if !readScreenLoaded {
				readScreenLoaded = true
				if err := ctx.Err(); err != nil {
					readScreenErr = err
				} else {
					readScreen, readScreenErr = h.s.screenContext(ctx, terminal)
				}
			}
			return readScreen, readScreenErr
		}
		// Dialog positions historically read askScreen (a test hook). When it
		// is replaced, read it once for every missed ask in this refresh.
		askScreenOverridden := reflect.ValueOf(askScreen).Pointer() != reflect.ValueOf(defaultAskScreen).Pointer()
		var askPosLoaded bool
		var askPosScreen ptyd.Screen
		var askPosErr error
		askPositionScreen := func() (ptyd.Screen, error) {
			if !askScreenOverridden {
				return getReadScreen()
			}
			if !askPosLoaded {
				askPosLoaded = true
				if err := ctx.Err(); err != nil {
					askPosErr = err
				} else {
					askPosScreen, askPosErr = askScreen(h.s.PTY, ctx, terminal)
				}
			}
			return askPosScreen, askPosErr
		}
		var childTree procid.TreeSnapshot
		var childTreeTaken bool
		hasChildStartedAfter := func(since time.Time) bool {
			if info == nil {
				return false
			}
			if !childTreeTaken {
				childTree = procid.TakeTreeSnapshot()
				childTreeTaken = true
			}
			return providers.HasChildStartedAfterInTree(info.PID, since, childTree)
		}

		var permResult *dialogCheck
		if needPermScreen {
			screen, serr := getReadScreen()
			var outAt time.Time
			if info != nil {
				outAt = info.OutputAt
			}
			permResult = &dialogCheck{
				terminal:  terminal,
				inputAt:   permAnsweredAt,
				outputAt:  outAt,
				at:        time.Now(),
				open:      serr != nil || providers.ClaudePermissionShown(screen.Lines),
				idleClean: serr == nil && claudeIdlePermissionScreenClean(screen),
			}
		}
		if len(missedAsks) > 0 && info != nil {
			fetchedPos = make(map[string]dialogCache, len(missedAsks))
			posScreen, posErr := askPositionScreen()
			for _, ma := range missedAsks {
				var pos providers.DialogPosition
				ok := false
				if posErr == nil {
					pos, ok = providers.QuestionOnScreen(manifest.Profile.Engine, posScreen.Lines, ma.items)
				}
				fetchedPos[ma.questionID] = dialogCache{
					terminal: terminal,
					ask:      ma.questionID,
					outputAt: info.OutputAt,
					inputAt:  info.InputAt,
					pos:      pos,
					ok:       ok,
				}
			}
		}
		var wcResult *workingChildCheck
		if needWorkingChild && info != nil {
			wcResult = &workingChildCheck{
				terminal: terminal,
				pid:      info.PID,
				since:    stuckSince,
				at:       time.Now(),
				alive:    hasChildStartedAfter(stuckSince),
			}
		}
		var swResult *staleWorkflowCheck
		if needStaleWFProbe && info != nil && info.Alive {
			var check manualWorkflowCheck
			var sc ptyd.Screen
			var serr error
			if readScreenLoaded && readScreenErr == nil {
				sc, serr = readScreen, nil
			} else {
				sc, serr = h.s.manualScreenContext(ctx, *info)
				if serr == nil {
					readScreen, readScreenErr, readScreenLoaded = sc, nil, true
				}
			}
			if serr == nil {
				check.ScreenChecked = true
				check.ScreenBanner = providers.ComposerWorkflowBanner("claude", sc.Lines, sc.CursorY) || providers.ComposerRunning("claude", sc.Lines, sc.CursorY)
				check.ScreenIdle = providers.ComposerIdle("claude", sc.Lines, sc.CursorX, sc.CursorY) || providers.ClaudeInputBoxEmptyWithDim(sc.Lines, sc.DimRows)
				// Only probe child processes when the stale workflow belongs to this PTY
				// launch; a resumed launch's own CLI/children started after an older
				// workflow's Started timestamp and cannot belong to that earlier run.
				sameLaunchWF := (info.Created.IsZero() || !staleWFEarliest.Before(info.Created)) &&
					(info.CLIStartedAt.IsZero() || !staleWFEarliest.Before(info.CLIStartedAt))
				if !check.ScreenBanner && check.ScreenIdle && !staleWFEarliest.IsZero() && info.PID > 0 && sameLaunchWF {
					check.HasLiveChild = hasChildStartedAfter(staleWFEarliest)
				}
			}
			swResult = &staleWorkflowCheck{
				terminal:        terminal,
				pid:             info.PID,
				outputAt:        info.OutputAt,
				earliestStarted: staleWFEarliest,
				at:              time.Now(),
				check:           check,
			}
		}
		var ipResult *idlePromptCheck
		if needIdlePromptProbe {
			clean := false
			if info == nil || info.Alive {
				sc, serr := getReadScreen()
				if serr == nil && screenNeedsRepaint("claude", sc) && info != nil && info.Alive {
					if fresh, ok := h.s.repaintAndRescreenContext(ctx, terminal, sc); ok {
						sc = fresh
						readScreen, readScreenErr = fresh, nil
					}
				}
				clean = serr == nil && idlePromptScreenClean(sc)
			}
			ipResult = &idlePromptCheck{
				terminal:     terminal,
				idlePromptAt: snap.IdlePromptAt,
				at:           time.Now(),
				clean:        clean,
			}
		}
		if needOtherScreen && info != nil && otherKind != "" {
			if readScreenLoaded && readScreenErr == nil {
				sc := readScreen
				fetchedOtherScreen = &sc
			} else if sc, serr := h.s.manualScreenContext(ctx, *info); serr == nil {
				readScreen, readScreenErr, readScreenLoaded = sc, nil, true
				fetchedOtherScreen = &sc
			}
		}

		if err := e.mu.LockContext(ctx); err != nil {
			return teamView{}, model.Manifest{}, err
		}
		if launchOf(manifest) != launchOf(e.manifest) || manifest.WorkspaceID != e.manifest.WorkspaceID || e.forgotten.Load() {
			// Never apply probes from the previous terminal to a new launch.
			e.mu.Unlock()
			info, pid = nil, 0
			goto retry
		}
		if permResult != nil {
			e.dialog = *permResult
		}
		for _, dc := range fetchedPos {
			e.position = dc
		}
		if wcResult != nil {
			e.workingChild = *wcResult
		}
		if swResult != nil {
			e.staleWorkflow = *swResult
		}
		if ipResult != nil {
			e.idlePrompt = *ipResult
		}
		refreshViewLocked()
		if needForkTitle && e.view.Fork != nil && e.view.Fork.Run == forkRunID && e.view.Fork.Title == "" {
			cp := *e.view.Fork
			cp.Title = resolvedForkTitle
			e.view.Fork = &cp
		}
		snap = e.snap
		needPerm = terminal != "" && hasPermissionAsk(snap) // the lock was released
		manifest = e.manifest
	}

	v := e.view
	// Another run's edits change this run's overlaps without changing its
	// revision: reuse the cached immutable slice in O(1) while filesGen is unchanged.
	gen := h.filesGen.Load()
	if e.overlapsGen != gen || e.overlaps == nil {
		h.overlapComputes.Add(1)
		if me := e.files.Load(); me == nil || len(me.at) == 0 {
			e.overlaps = []overlapView{}
		} else {
			e.overlaps = fileOverlaps(me, h.otherFiles(run))
		}
		e.overlapsGen = gen
	}
	v.Overlaps = e.overlaps
	// The budget's elapsed time (and a card re-read after a notice) moves
	// without a transcript revision; measured from the caller's clock each
	// time, never cached for the view's 30 s.
	v.Budget = h.s.budgetProgress(manifest.Budget, v.Usage, time.Now())
	h.s.priceTeamRollups(&v)
	v.Checkout = h.checkout.list(run)
	v.Terminal = terminal
	now := time.Now()
	if needPerm && info != nil {
		answeredAt := h.permissionAnsweredAt(terminal, info.InputAt, false) // under e.mu: never wait
		open := false
		if !answeredAt.IsZero() && manifest.Profile.Engine == "claude" {
			if snapshotPermissionDialogAfter(snap, answeredAt) {
				if e.dialog.terminal == terminal && e.dialog.inputAt.Equal(answeredAt) && time.Since(e.dialog.at) < dialogCheckAge {
					open = e.dialog.open
				} else {
					open = true // conservative fallback if snap changed mid-flight
				}
			}
		}
		snap = answeredPermissions(snap, answeredAt, open)
		if manifest.Profile.Engine == "claude" && hasStaleIdlePermissionAsk(snap, info, answeredAt, now) {
			if e.dialog.terminal == terminal && e.dialog.outputAt.Equal(info.OutputAt) && time.Since(e.dialog.at) < dialogCheckAge && e.dialog.idleClean {
				snap = clearStaleIdlePermissionAsks(snap, info.OutputAt, now)
			}
		}
	}
	if earliest, ok := managedStaleWorkflowCandidate(manifest, snap, now); ok && terminal != "" && info != nil && info.Alive {
		sw := e.staleWorkflow
		if sw.terminal == terminal && sw.pid == info.PID && sw.outputAt.Equal(info.OutputAt) && sw.earliestStarted.Equal(earliest) && time.Since(sw.at) < workingChildCacheTTL {
			snap = settleStaleManualWorkflows(snap, providers.ManualSession{Engine: "claude"}, sw.check, now)
		}
	}
	if manifest.Profile.Engine == "claude" && terminal != "" && hasWaitingAsk(snap) && hasStaleIdlePromptAsk(snap) {
		ip := e.idlePrompt
		if ip.terminal == terminal && ip.idlePromptAt.Equal(snap.IdlePromptAt) && time.Since(ip.at) < dialogCheckAge && ip.clean {
			snap = clearIdlePromptAsks(snap, snap.IdlePromptAt)
		}
	}
	if len(snap.Agents) > 0 {
		v.Status = snap.Agents[0].Status
	}
	raw := state.Of(snap, e.track.ResetAt, now)
	v.View, v.evidenceAt = e.track.Update(raw, now), raw.At
	v.View = handedView(v.View, v.HandedTo)
	v.ResetsClock = h.s.userClock(v.View.QuotaResetsAt, now)
	v.observed = raw
	v.processExited = snap.ProcessExited
	v.Asks = currentAsks(v.Asks, snap, e.track.ResetAt)
	v.Workflows = currentWorkflows(v.Workflows, snap, e.track.ResetAt)
	v.Members = currentMembers(v.Members, snap, manifest.Profile.Engine, e.track.ResetAt, now)
	// currentMembers clones on a permission, reset or expiry adjustment.
	if len(v.Members) > 0 && &v.Members[0] != &e.view.Members[0] {
		v.summaryMembers = nil
	}
	for i := range v.Asks {
		ask := &v.Asks[i]
		probe := &model.Ask{Multi: ask.Multi, Async: ask.async}
		// FT76-04/BG158-01: a request with several questions shows the one
		// its dialog is on screen. That position is part of the view's
		// identity, so when the user answers or moves in the terminal the
		// event push moves every entry with it.
		if n := len(ask.items); n > 1 {
			var pos providers.DialogPosition
			var ok bool
			if info != nil {
				if dc, found := fetchedPos[ask.QuestionID]; found {
					pos, ok = dc.pos, dc.ok
				} else if e.position.terminal == terminal && e.position.ask == ask.QuestionID && e.position.outputAt.Equal(info.OutputAt) && e.position.inputAt.Equal(info.InputAt) {
					pos, ok = e.position.pos, e.position.ok
				}
			}
			if ok && pos.Review {
				probe = &model.Ask{Items: ask.items, Async: ask.async}
				ask.QuestionID, ask.Index, ask.Count = itemID(ask.QuestionID, n), n-1, n
				ask.Text, ask.Options, ask.OptionNotes, ask.OptionPreviews, ask.Multi, ask.Preview = reviewConfirmText, []string{reviewConfirmOption}, nil, nil, false, false
				v.Revision += ".r"
			} else {
				k := pos.Index
				if err := positionRefusal(pos, ok, k); err != nil {
					ask.TerminalOnly = err.Error()
				}
				it := ask.items[k]
				probe = &model.Ask{Multi: it.Multi, Preview: it.Preview, Items: ask.items, Async: ask.async}
				ask.QuestionID, ask.Index, ask.Count = itemID(ask.QuestionID, k), k, n
				ask.Text, ask.Options, ask.OptionNotes, ask.OptionPreviews, ask.Multi, ask.Preview = model.Clean(it.Text), it.Options, it.OptionNotes, it.OptionPreviews, it.Multi, it.Preview
				if ask.Options == nil {
					ask.Options = []string{}
				}
				if !ok {
					v.Revision += ".?"
				} else {
					v.Revision += "." + strconv.Itoa(k)
				}
			}
		}
		// BG1-21: the same verdict /reply gives, from the native snapshot.
		if ask.TerminalOnly == "" {
			if err := remoteRefusal(manifest, e.snap, e.track.ResetAt, probe); err != nil {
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
	applyWakeup(&v, time.Now(), e.track.ResetAt)
	if v.Background > 0 {
		v.BackgroundNames = bgCommandNames(snap.Agents)
	}
	if v.State == state.Error {
		v.View.ErrorAt = raw.At.UTC() // the 「续跑」 claim identity
		v.ResumeText = h.s.errorResumeText(raw.At, v.Error, time.Now())
	}
	if stuckBeforeReset(v.Stuck, e.track.ResetAt) {
		// A reset ignores evidence before it (state.Of); an old stuck notice
		// must not survive it.
		v.Stuck = nil
	}
	if v.Stuck != nil && v.Stuck.Suspected && v.Stuck.Reason == "silent" && v.Stuck.Agent == "" && info != nil && info.Alive {
		if e.workingChild.terminal == terminal && e.workingChild.pid == info.PID && e.workingChild.since.Equal(v.Stuck.Since) && e.workingChild.alive {
			// The CLI is silent but a process it started since is still running.
			v.Stuck = nil
		}
	}
	if v.Stuck != nil && v.Stuck.Suspected && v.State == state.Working {
		v.Attention = state.AttentionStuck // v1.22: after error, before done-unread and working
	} else if v.Attention == state.AttentionStuck && (v.Stuck == nil || !v.Stuck.Suspected) {
		// A cleared reset/wakeup stuck notice must not leave an orphaned
		// AttentionStuck behind.
		v.Attention = state.Attention(v.State, v.Unread, v.StateStartedAt, now)
	}
	// A managed agent of another engine has no native hooks; the terminal's
	// generic signals are the only evidence (v1.21). claude/codex keep their
	// precise state above. After release, this PTY belongs to an ordinary
	// shell; its output and status reports must not change the ended run.
	var doneOffset int64
	var doneDaemon string
	if manifest.Profile.Engine == "other" && terminal != "" && info != nil && AgentRunOf(*info) == manifest.ID {
		var seen termSignals
		live := info.Alive && !v.processExited
		if live {
			seen = h.s.terminalSignals(terminal, "", false)
		} else {
			// Either the runtime or the PTY list can report exit first.
			seen = h.s.completedSignals(terminal)
		}
		var gs terminalState
		if seen.final {
			if st := seen.status; st.DoneOffset != 0 && st.At.After(v.resetAt) && !v.Interrupted && v.State != state.Error {
				gs, _ = programState(st)
			}
		} else if live {
			gs = genericTerminalState(*info, seen, time.Now())
		}
		if gs.State == state.Done && !seen.final {
			kind := providers.ComposerKind(manifest.Profile)
			if kind == "" {
				if gs.StateText == "空闲" {
					gs.StateText = "状态未知"
				}
			} else if fetchedOtherScreen != nil {
				gs = silentOtherFromScreen(kind, gs, *fetchedOtherScreen)
			} else if sc, ok := h.s.peekManualScreen(*info); ok {
				gs = silentOtherFromScreen(kind, gs, sc)
			}
		}
		if gs.State != "" {
			doneOffset = seen.status.DoneOffset
			doneDaemon = seen.daemon
			prev := v.View
			v.View = state.View{State: gs.State, Text: gs.StateText, StateStartedAt: gs.StateAt, Attention: gs.Attention}
			// Generic terminal signals replace the displayed state, but must not
			// clear the tracker's done-unread reminder or its stuck attention.
			if gs.State == state.Done {
				unread := prev.Unread
				if !unread && gs.StateText == "已完成" && !gs.StateAt.IsZero() && gs.StateAt.After(e.track.SeenAt) {
					unread = true
				}
				v.View.Unread = unread
				if unread {
					v.View.Attention = state.Attention(state.Done, true, gs.StateAt, now)
					if prev.State == state.Done && prev.Unread && prev.Attention > v.View.Attention {
						v.View.Attention = prev.Attention
					}
				} else {
					v.View.Attention = 0
				}
			} else if prev.State == gs.State {
				v.View.Unread = prev.Unread
				if prev.Attention > v.View.Attention {
					v.View.Attention = prev.Attention
				}
				if gs.State == state.Working {
					v.View.Unread = false
				}
			} else if gs.State == state.Working {
				v.View.Unread = false
			} else if gs.State == state.Error {
				v.View.Attention = state.Attention(state.Error, false, gs.StateAt, now)
			}
			v.View = handedView(v.View, v.HandedTo)
			v.observed = state.Result{State: gs.State, At: gs.StateAt}
		}
	}

	needGetWithPID := false
	wantWorking := !v.processExited && v.observed.State == state.Working
	if terminal != "" {
		if e.observations == nil {
			e.observations = map[string]ptyObservation{}
		}
		if e.workingAt == nil {
			e.workingAt = map[int]bool{}
		}
		ob, known := e.observations[terminal]
		if info != nil && pid > 0 {
			working := info.Alive && wantWorking
			clearingWorking := ((known && ob.pid == pid && ob.working) || e.workingAt[pid]) && !working
			if clearingWorking && h.s != nil && h.s.PTY != nil {
				// Confirm once via GetWithPID (outside e.mu) before clearing a
				// previously working observation so a vanished ptyd cannot lose
				// its working state to a late wrapper exit write.
				needGetWithPID = true
			} else if !known || ob.pid != pid || ob.working != working || e.workingAt[pid] != working {
				e.observations[terminal] = ptyObservation{pid: pid, working: working}
				e.workingAt[pid] = working
				e.recordTermAtLocked(pid, terminal)
			} else {
				e.recordTermAtLocked(pid, terminal)
			}
		} else if !known || ((ob.working || e.workingAt[ob.pid]) && !wantWorking) {
			if h.s != nil && h.s.PTY != nil {
				needGetWithPID = true
			}
		} else {
			ob.working = wantWorking
			e.observations[terminal] = ob
			e.workingAt[ob.pid] = ob.working
			e.recordTermAtLocked(ob.pid, terminal)
		}
	}
	if h.s.PhoneWaits != nil {
		v = withPhoneWaits(v, run, h.s.PhoneWaits(run))
	}
	if h.s.BrowserAsks != nil {
		v = withBrowserAsks(v, run, h.s.BrowserAsks(run))
	}
	res := e.waitingView(v)
	res.UnreadReplies = unreadReplyCount(manifest, snap, res, e.track.SeenAt, e.track.ResetAt)
	// A PTY confirmation, detail read or publication can finish out of
	// order. Stamp the event while the run lock still orders these views.
	order := h.observeSnapshot(nil, run, e, false)
	if terminal != "" {
		e.ptyOrder = order
	}
	if ev != nil {
		*ev = newAgentEvent(run, ev.WS, res)
		if res.State == state.Done && manifest.Profile.Engine == "other" {
			// Replay redates output. Its stream position identifies the turn.
			ev.notice.NativeAt = time.Time{}
			ev.notice.Terminal, ev.notice.DoneOffset = ptyStreamIdentity(terminal, doneDaemon, pid), doneOffset
		}
		ev.launch, ev.order = launchOf(manifest), order
	}
	e.mu.Unlock()

	// Automatic continuation and trust notice states are read outside e.mu so
	// cold loads or corrupt per-run files never stall other readers of run.
	if h.s.continues != nil {
		res.Continue, _ = h.s.continues.view(run)
	}
	if h.s.trust != nil {
		res.TrustNotice = h.s.trust.card(run)
	}

	if needGetWithPID {
		if gotInfo, gotPID, gerr := h.s.PTY.GetWithPIDContext(ctx, terminal); gerr == nil && (pid == 0 || pid == gotPID) {
			working := gotInfo.Alive && wantWorking
			if err := e.mu.LockContext(ctx); err != nil {
				return teamView{}, model.Manifest{}, err
			}
			// A later view or a launch change supersedes this confirmation.
			if !e.closed.Load() && e.ptyOrder == order && matchesAgentTerminal(gotInfo, e.manifest) {
				e.observations[terminal] = ptyObservation{pid: gotPID, working: working}
				e.workingAt[gotPID] = working
				e.recordTermAtLocked(gotPID, terminal)
			}
			e.mu.Unlock()
		}
	}
	if err := ctx.Err(); err != nil {
		return teamView{}, model.Manifest{}, err
	}
	return res, manifest, nil
}

// permissionDialogAfter reports whether at came after a permission dialog in
// a.Ask or the side a.Permission.
func permissionDialogAfter(a *model.Agent, at time.Time) bool {
	for _, p := range []*model.Ask{a.Ask, a.Permission} {
		if p != nil && p.Kind == "permission" && at.After(p.At) {
			return true
		}
	}
	return false
}

func snapshotPermissionDialogAfter(s model.Snapshot, at time.Time) bool {
	for i := range s.Agents {
		if permissionDialogAfter(&s.Agents[i], at) {
			return true
		}
	}
	return false
}

// stuckBeforeReset reports whether stuck evidence predates the last reset.
func stuckBeforeReset(stuck *stuckView, resetAt time.Time) bool {
	return !resetAt.IsZero() && stuck != nil && !stuck.Since.After(resetAt)
}

func hasPermissionAsk(s model.Snapshot) bool {
	for i := range s.Agents {
		a := &s.Agents[i]
		if a.Status.Ended() {
			continue
		}
		for _, p := range []*model.Ask{a.Ask, a.Permission} {
			if p != nil && p.Kind == "permission" {
				return true
			}
		}
	}
	return false
}

// stalePermissionIdleGrace prevents clearing a brand-new PermissionRequest while
// Claude Code's TUI is still rendering its permission dialog on screen.
const stalePermissionIdleGrace = 3 * time.Second

func hasStaleIdlePermissionCandidate(s model.Snapshot, answeredAt, now time.Time) bool {
	for i := range s.Agents {
		a := &s.Agents[i]
		if a.Status.Ended() {
			continue
		}
		for _, p := range []*model.Ask{a.Ask, a.Permission} {
			if p != nil && p.Kind == "permission" && !answeredAt.After(p.At) && now.Sub(p.At) >= stalePermissionIdleGrace {
				return true
			}
		}
	}
	return false
}

func hasStaleIdlePermissionAsk(s model.Snapshot, info *ptyd.Info, answeredAt, now time.Time) bool {
	if info == nil || !info.Alive || info.OutputAt.IsZero() {
		return false
	}
	for i := range s.Agents {
		a := &s.Agents[i]
		if a.Status.Ended() {
			continue
		}
		for _, p := range []*model.Ask{a.Ask, a.Permission} {
			if p != nil && p.Kind == "permission" && !answeredAt.After(p.At) && info.OutputAt.After(p.At) && now.Sub(p.At) >= stalePermissionIdleGrace {
				return true
			}
		}
	}
	return false
}

func claudeIdlePermissionScreenClean(sc ptyd.Screen) bool {
	if providers.ClaudePermissionShown(sc.Lines) || providers.DialogShown("claude", sc.Lines) {
		return false
	}
	if providers.ComposerIdle("claude", sc.Lines, sc.CursorX, sc.CursorY) {
		return true
	}
	return providers.ClaudeInputBoxEmptyWithDim(sc.Lines, sc.DimRows) &&
		!providers.ComposerBusy("claude", sc.Lines) &&
		!providers.ComposerRunning("claude", sc.Lines, sc.CursorY)
}

func clearStaleIdlePermissionAsks(s model.Snapshot, outputAt, now time.Time) model.Snapshot {
	if outputAt.IsZero() || len(s.Agents) == 0 {
		return s
	}
	var agents []model.Agent
	for i := range s.Agents {
		a := s.Agents[i]
		if a.Status.Ended() {
			continue
		}
		clearAsk := a.Ask != nil && a.Ask.Kind == "permission" && outputAt.After(a.Ask.At) && now.Sub(a.Ask.At) >= stalePermissionIdleGrace
		clearPerm := a.Permission != nil && a.Permission.Kind == "permission" && outputAt.After(a.Permission.At) && now.Sub(a.Permission.At) >= stalePermissionIdleGrace
		if !clearAsk && !clearPerm {
			continue
		}
		if agents == nil {
			agents = slices.Clone(s.Agents)
		}
		if clearAsk {
			agents[i].Ask = nil
		}
		if clearPerm {
			agents[i].Permission = nil
		}
		if clearAsk && len(agents[i].Open) == 0 {
			model.SetAgentStatus(&agents[i], model.Done, outputAt)
		}
	}
	if agents != nil {
		s.Agents = agents
	}
	return s
}

func hasWaitingAsk(s model.Snapshot) bool {
	for _, a := range s.Agents {
		if a.Ask != nil && !a.Status.Ended() {
			return true
		}
	}
	return false
}

func hasStaleIdlePromptAsk(s model.Snapshot) bool {
	if s.IdlePromptAt.IsZero() {
		return false
	}
	for _, a := range s.Agents {
		if a.Ask != nil && !a.Status.Ended() && s.IdlePromptAt.After(a.Ask.At) {
			return true
		}
	}
	return false
}

func idlePromptScreenClean(sc ptyd.Screen) bool {
	return !providers.DialogShown("claude", sc.Lines) &&
		!providers.ClaudePermissionShown(sc.Lines) &&
		(providers.ComposerAtPrompt("claude", sc.Lines, sc.CursorY) || providers.ClaudeInputBoxEmptyWithDim(sc.Lines, sc.DimRows))
}

func (h *agentHub) idlePromptCleanLocked(ctx context.Context, e *agentRun, terminal string, idleAt time.Time, maxAge time.Duration) bool {
	if terminal == "" || idleAt.IsZero() || e.manifest.Profile.Engine != "claude" {
		return false
	}
	c := e.idlePrompt
	if maxAge > 0 && c.terminal == terminal && c.idlePromptAt.Equal(idleAt) && time.Since(c.at) < maxAge {
		return c.clean
	}
	sc, err := h.s.screenContext(ctx, terminal)
	clean := err == nil && idlePromptScreenClean(sc)
	e.idlePrompt = idlePromptCheck{terminal: terminal, idlePromptAt: idleAt, at: time.Now(), clean: clean}
	return clean
}

func clearIdlePromptAsks(s model.Snapshot, idleAt time.Time) model.Snapshot {
	if idleAt.IsZero() || len(s.Agents) == 0 {
		return s
	}
	var agents []model.Agent
	for i := range s.Agents {
		a := s.Agents[i]
		if a.Status.Ended() {
			continue
		}
		clearAsk := a.Ask != nil && idleAt.After(a.Ask.At)
		clearPerm := a.Permission != nil && idleAt.After(a.Permission.At)
		if !clearAsk && !clearPerm {
			continue
		}
		if agents == nil {
			agents = slices.Clone(s.Agents)
		}
		if clearAsk {
			agents[i].Ask = nil
		}
		if clearPerm {
			agents[i].Permission = nil
		}
		if clearAsk && len(agents[i].Open) == 0 {
			model.SetAgentStatus(&agents[i], model.Done, idleAt)
		}
	}
	if agents != nil {
		s.Agents = agents
	}
	return s
}

func managedStaleWorkflowCandidate(manifest model.Manifest, snap model.Snapshot, now time.Time) (time.Time, bool) {
	if manifest.Profile.Engine != "claude" || snap.ProcessExited || len(snap.Agents) == 0 || len(snap.Workflows) == 0 {
		return time.Time{}, false
	}
	lead := snap.Agents[0]
	if (lead.Status != model.Done && lead.Status != model.Complete) || lead.StatusAt.IsZero() {
		return time.Time{}, false
	}
	var earliest time.Time
	has := false
	for _, w := range snap.Workflows {
		if w.Status != model.WorkflowRunning {
			continue
		}
		last := manualWorkflowLastActivity(snap, w)
		if last.IsZero() || now.Sub(last) <= manualWorkflowStale {
			continue
		}
		has = true
		since := w.Started
		if since.IsZero() {
			since = last
		}
		if earliest.IsZero() || since.Before(earliest) {
			earliest = since
		}
	}
	return earliest, has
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
	changed := false
	for i := range agents {
		a := &agents[i]
		clearedAsk := false
		if a.Ask != nil && a.Ask.Kind == "permission" && inputAt.After(a.Ask.At) {
			a.Ask = nil
			clearedAsk = true
			changed = true
		}
		clearedPermission := false
		if a.Permission != nil && a.Permission.Kind == "permission" && inputAt.After(a.Permission.At) {
			a.Permission = nil
			clearedPermission = true
			changed = true
		}
		// A side permission dialog may share the turn with a question; only
		// revive the agent when no question remains waiting.
		if !a.Status.Ended() && (clearedAsk || (clearedPermission && a.Ask == nil)) {
			model.SetAgentStatus(a, model.Active, inputAt)
		}
	}
	if !changed {
		return s
	}
	s.Agents = agents
	return s
}

// permissionAnsweredAt returns the newest timestamp evidencing that a modal
// permission dialog was answered: either Argo's PTY input time (info.InputAt)
// or a live OSC 7501 state=working report on the terminal stream (which
// catches approvals sent directly through Persona / herdr-core terminal.keys).
// A replay's timestamp can come from an unrelated redraw after the prompt.
// Callers holding e.mu must pass wait=false so the mutex is never held across
// signalReplayWait.
func (h *agentHub) permissionAnsweredAt(terminal string, inputAt time.Time, wait bool) time.Time {
	if terminal != "" && h.s != nil && h.s.PTY != nil {
		seen := h.s.terminalSignals(terminal, "", wait)
		if seen.ok && seen.status.State == "working" && !seen.status.Replayed {
			return later(seen.status.At, inputAt)
		}
	}
	return inputAt
}

// dialogCheckAge bounds how old a cached screen check may be for a view.
const dialogCheckAge = time.Second

// permissionDialogOpen reports that terminal may still show the run's
// permission dialog after the input at inputAt; e.mu is held. Only Claude's
// dialog is modelled (providers.ClaudePermissionShown); a screen loomd cannot
// read counts as still open, so input alone never answers it. The screen is
// read only when the input came after a waiting permission prompt.
func (h *agentHub) permissionDialogOpen(ctx context.Context, e *agentRun, terminal string, inputAt time.Time, maxAge time.Duration) bool {
	if inputAt.IsZero() || e.manifest.Profile.Engine != "claude" {
		return false
	}
	if !snapshotPermissionDialogAfter(e.snap, inputAt) {
		return false
	}
	c := e.dialog
	if c.terminal == terminal && c.inputAt.Equal(inputAt) && time.Since(c.at) < maxAge {
		return c.open
	}
	screen, err := h.s.screenContext(ctx, terminal)
	open := err != nil || providers.ClaudePermissionShown(screen.Lines)
	e.dialog = dialogCheck{terminal: terminal, inputAt: inputAt, at: time.Now(), open: open}
	return open
}

func (h *agentHub) member(ctx context.Context, run, id string) (memberDetail, bool, error) {
	// An explicit task read does not need every other task's transcript.
	// Keep the partial projection private to this call; only readAll closes
	// ready and installs a complete snapshot for team/list/poll consumers.
	taskID, isTask := strings.CutPrefix(id, "task:")
	if isTask {
		e, err := h.entryContext(ctx, run)
		if err != nil {
			return memberDetail{}, false, err
		}
		if err := e.mu.LockContext(ctx); err != nil {
			return memberDetail{}, false, err
		}
		m, l := e.manifest, e.loader
		resetAt := e.track.ResetAt
		private := !e.loaded() && !e.memberHandoff
		if private {
			e.refreshAfterLoad = true
			e.memberReads.Add(1)
		}
		e.mu.Unlock()
		if private {
			defer e.memberReads.Done()
			snap, metadata, err := l.LoadMember(ctx, m, id)
			if err != nil {
				return memberDetail{}, false, err
			}
			v, ok := buildMemberWithMetadata(m, snap, id, metadata, resetAt)
			if ok && v.SubtreeUsage != nil {
				v.SubtreeUsage = h.s.priceRollup(v.SubtreeUsage)
			}
			return v, ok, nil
		}
	}
	e, err := h.loadContext(ctx, run)
	if err != nil {
		return memberDetail{}, false, err
	}
	defer e.mu.Unlock()
	snap := e.snap
	i := 1
	for i < len(snap.Agents) && snap.Agents[i].ID != id {
		i++
	}
	if i < len(snap.Agents) {
		activeWfs := activeWorkflowSet(snap, e.track.ResetAt)
		if reconciled, changed := reconcileMember(snap, snap.Agents[i], activeWfs, e.track.ResetAt, time.Now()); changed {
			snap.Agents = slices.Clone(snap.Agents)
			snap.Agents[i] = reconciled
		}
	} else if isTask && snap.MemberRetention != nil {
		if meta, ok := e.metadata[taskID]; ok {
			if a, found := e.loader.CachedTaskMember(meta); found {
				snap.Agents = append(slices.Clip(snap.Agents), a)
			}
		}
	}
	v, ok := buildMemberWithMetadata(e.manifest, snap, id, e.metadata, e.track.ResetAt)
	if ok && v.SubtreeUsage != nil {
		v.SubtreeUsage = h.s.priceRollup(v.SubtreeUsage)
	}
	return v, ok, nil
}

// rename stores the user's manual title in the run manifest (v1.22) and returns
// the updated manifest, previous manual title, and native-title sync generation.
// The title goes into the file as it is now, not into the cached copy: a resume
// may just have written a new launch id.
func (h *agentHub) rename(run, title string, syncNative bool) (model.Manifest, string, uint64, error) {
	return h.renameFrom(run, title, syncNative, nil)
}

func (h *agentHub) renameFrom(run, title string, syncNative bool, terminal *ptyd.Info) (model.Manifest, string, uint64, error) {
	if _, err := h.entry(run); err != nil {
		return model.Manifest{}, "", 0, err
	}
	var m model.Manifest
	var oldTitle string
	var gen uint64
	err := h.withManifest(run, func() error {
		cur, err := store.Manifest(run)
		if err != nil {
			return err
		}
		// A terminal lookup can precede a relaunch. Check at the same point
		// that writes the title and advances the native sync generation.
		if terminal != nil && !agentOf(*terminal).matchesLaunch(terminal.WS, cur) {
			return errNoAgent
		}
		oldTitle = cur.Title
		cur.Title = title
		m = cur
		if err := store.Write(run, "manifest.json", cur); err != nil {
			return err
		}
		if h.s != nil && h.s.nativeTitles != nil {
			if syncNative && (cur.Profile.Engine == "claude" || cur.Profile.Engine == "codex") {
				gen = h.s.nativeTitles.advanceGen(run, oldTitle, title == "")
			} else {
				h.s.nativeTitles.cancel(run)
			}
		}
		return nil
	})
	if err != nil {
		return model.Manifest{}, "", 0, err
	}
	return m, oldTitle, gen, nil
}

// invalidateSnapshot forces the next load of run to refresh from disk instead
// of returning a snapshot cached within loadEvery (used right after Argo
// appends a native title record) and updates any frozen ended Loader.
func (h *agentHub) invalidateSnapshot(run, engine, sessionID, title string) {
	h.mu.Lock()
	e := h.runs[run]
	h.mu.Unlock()
	if e == nil {
		return
	}
	e.mu.Lock()
	e.nativeTitleSync.gen++
	e.nativeTitleSync.engine = engine
	e.nativeTitleSync.sessionID = sessionID
	e.nativeTitleSync.title = title
	if e.loader != nil {
		e.loader.ApplyNativeTitle(engine, sessionID, title)
	}
	e.loadedAt = time.Time{}
	e.viewRev, e.viewAt = "", time.Time{}
	e.mu.Unlock()
}

// renamedSource rebuilds the views of run's forks, which show its title
// (FT130-04). Called after rename released run's lock: a fork's view takes
// its own lock, then run's (forkTitle).
func (h *agentHub) renamedSource(run string) {
	h.forkTitleMu.Lock()
	delete(h.forkTitles, run)
	h.forkTitleMu.Unlock()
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
			e.viewRev, e.viewAt = "", time.Time{}
			if e.view.Fork != nil {
				cp := *e.view.Fork
				cp.Title = ""
				e.view.Fork = &cp
			}
			if !e.closed.Load() {
				events = append(events, agentEvent{Run: e.manifest.ID, WS: e.manifest.WorkspaceID}) // a bare signal: read the card again
			}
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
	if _, err := h.entry(run); err != nil {
		return err
	}
	var m model.Manifest
	err := h.withManifest(run, func() error {
		cur, err := store.Manifest(run)
		if err != nil {
			return err
		}
		cur.HandedTo = to
		m = cur
		return store.Write(run, "manifest.json", cur)
	})
	if err != nil {
		return err
	}
	h.publish(agentEvent{Run: run, WS: m.WorkspaceID}) // a bare signal: the page reads the card again
	return nil
}

// setNotify stores the run's notification level (FT18-01) the way rename
// stores the title.
func (h *agentHub) setNotify(run, level string) (model.Manifest, error) {
	if _, err := h.entry(run); err != nil {
		return model.Manifest{}, err
	}
	var m model.Manifest
	err := h.withManifest(run, func() error {
		cur, err := store.Manifest(run)
		if err != nil {
			return err
		}
		cur.Notify = level
		m = cur
		return store.Write(run, "manifest.json", cur)
	})
	if err != nil {
		return model.Manifest{}, err
	}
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
	return s.agentTerminalsContext(context.Background())
}

func (s *Server) agentTerminalsContext(ctx context.Context) (map[string]ptyd.Info, error) {
	list, _, unclaimed, err := s.PTY.ListWithPIDAndUnclaimedContext(ctx)
	if err == nil && unclaimed > 0 {
		err = ptyd.ErrUnavailable
	}
	if err != nil {
		return nil, err
	}
	out := latestAgentTerminals(list)
	for run, info := range out {
		if agentOf(info) == nil {
			delete(out, run)
		} else if !info.Alive {
			s.agents.ptyExitedContext(ctx, run, info)
		}
	}
	return out, ctx.Err()
}

func latestAgentTerminals(list []ptyd.Info) map[string]ptyd.Info {
	out := map[string]ptyd.Info{}
	for _, info := range list {
		m := listedAgent(info)
		if m != nil {
			if prev, ok := out[m.Run]; !ok || info.Created.After(prev.Created) {
				out[m.Run] = info
			}
		}
	}
	return out
}

func (s *Server) releasedShellHasUnmanagedCLI(info ptyd.Info) bool {
	return s.releasedShellHasUnmanagedCLIWith(info, nil)
}

func (s *Server) releasedShellHasUnmanagedCLIWith(info ptyd.Info, fg func(int) []providers.ForegroundProcess) bool {
	if agentOf(info) != nil || endedAgentOf(info) == nil || !info.Alive || info.PID <= 0 {
		return false
	}
	if fg == nil {
		fg = providers.ForegroundProcesses
	}
	engine, _ := providers.UnmanagedProcessEngine(s.terminalObservations.foreground(info, fg))
	return engine != ""
}

// agentCardTerminals includes released shells' read-only run history. Writes
// use agentTerminals above, which excludes them even though their PTY is alive.
func (s *Server) agentCardTerminals() (map[string]ptyd.Info, error) {
	terms, _, err := s.agentCardTerminalsWithPID(context.Background())
	return terms, err
}

func (s *Server) agentCardTerminalsWithPID(ctx context.Context) (map[string]ptyd.Info, int, error) {
	list, pid, unclaimed, err := s.agents.listWithUnclaimed(ctx)
	if err == nil && unclaimed > 0 {
		err = ptyd.ErrUnavailable
	}
	if err != nil {
		return nil, 0, err
	}
	out := latestAgentTerminals(list)
	// Historical shells must not mark a newer launch as exited.
	for run, info := range out {
		if s.agents.ptyExitedContext(ctx, run, info) == errNoAgent {
			delete(out, run)
		}
	}
	return out, pid, ctx.Err()
}

// activeAgentCardTerminals omits released shells currently running a live
// unmanaged CLI, so listings and event streams yield to the unmanaged CLI
// while direct read-by-run endpoints keep using agentCardTerminals.
func (s *Server) activeAgentCardTerminals() (map[string]ptyd.Info, error) {
	terms, _, err := s.activeAgentCardTerminalsWithPID(context.Background())
	return terms, err
}

func (s *Server) activeAgentCardTerminalsWithPID(ctx context.Context) (map[string]ptyd.Info, int, error) {
	list, pid, err := s.PTY.ListWithPIDContext(ctx)
	if err != nil {
		return nil, 0, err
	}
	return s.activeAgentsFromTerminals(ctx, list), pid, ctx.Err()
}

func (s *Server) activeAgentsFromTerminals(ctx context.Context, list []ptyd.Info) map[string]ptyd.Info {
	return s.filterAgentCards(ctx, list, nil)
}

func (s *Server) filterAgentCards(ctx context.Context, list []ptyd.Info, stale func(string)) map[string]ptyd.Info {
	out := latestAgentTerminals(list)
	var procScan manualRunTitles
	fg := procScan.foregroundReader()
	for run, info := range out {
		if ctx.Err() != nil {
			break
		}
		if s.releasedShellHasUnmanagedCLIWith(info, fg) {
			delete(out, run)
		} else if s.agents.ptyExitedContext(ctx, run, info) == errNoAgent {
			delete(out, run)
			if stale != nil {
				stale(run)
			}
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

func (v teamView) doneFromReset() bool {
	return v.State == state.Done && !v.resetAt.IsZero() && !v.StateStartedAt.After(v.resetAt)
}

// AgentNotice resolves one run for notification titles and bodies (v1.39).
// A recorded run keeps its display identity after its terminal disappears.
func (s *Server) AgentNotice(run string) (AgentNoticeInfo, bool) {
	terms, pid, _ := s.agentCardTerminalsWithPID(context.Background())
	info := terms[run]
	v, _, err := s.agents.teamWithInfo(run, info.ID, &info, pid, false)
	if err == errNoAgent && info.ID != "" {
		// The run is still readable after its old terminal was retired.
		info = ptyd.Info{}
		v, err = s.agents.team(run, "")
	}
	if err != nil {
		return AgentNoticeInfo{}, false
	}
	if info.WS == "" {
		info.WS = v.WS
	}
	out := AgentNoticeInfo{
		WS: info.WS, Run: run, Terminal: info.ID, Title: v.Title,
		Text: v.Text, Error: v.Error, Reply: v.Reply, Stuck: stuckNoticeText(v.Stuck, time.Now()),
		Interrupted: v.State == state.Done && (v.Interrupted || v.autoContinueHeld),
		Reset:       v.doneFromReset(),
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
	terms, pid, err := s.agentCardTerminalsWithPID(context.Background())
	if err != nil {
		return "", "", 0, "", false
	}
	info, found := terms[run]
	if !found {
		return "", "", 0, "", false
	}
	v, _, err := s.agents.teamWithInfo(run, info.ID, &info, pid, false)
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

// residentWorkspace returns the workspace id of a run already resident in the
// hub without inserting non-resident runs or waiting on transcript loads.
func (h *agentHub) residentWorkspace(run string) (string, bool) {
	if h == nil || run == "" {
		return "", false
	}
	h.mu.Lock()
	e := h.runs[run]
	h.mu.Unlock()
	if e == nil {
		return "", false
	}
	e.mu.Lock()
	ws := e.manifest.WorkspaceID
	e.mu.Unlock()
	return ws, true
}

// observedAtPTY includes a CLI the API saw working between two poll ticks.
// Snapshot pointers under the hub lock, then take run locks independently.
func (h *agentHub) observedAtPTY(pid int) map[string]ptyRunObservation {
	return h.observedAtPTYContext(context.Background(), pid)
}

func (h *agentHub) observedAtPTYContext(ctx context.Context, pid int) map[string]ptyRunObservation {
	h.mu.Lock()
	entries := make([]*agentRun, 0, len(h.runs))
	for _, e := range h.runs {
		if !e.closed.Load() {
			entries = append(entries, e)
		}
	}
	h.mu.Unlock()
	out := map[string]ptyRunObservation{}
	for _, e := range entries {
		if e.mu.LockContext(ctx) != nil {
			return nil
		}
		working, ok := e.workingAt[pid]
		fromCurrent := ok
		if !ok {
			working, ok = e.priorWorkingAt[pid]
		}
		if ok {
			obs := ptyRunObservation{ws: e.manifest.WorkspaceID, working: working}
			if fromCurrent {
				obs.launch = e.manifest.LaunchID
				for tID := range e.termsAt[pid] {
					if obs.terminals == nil {
						obs.terminals = map[string]bool{}
					}
					obs.terminals[tID] = true
				}
				for tID, ob := range e.observations {
					if ob.pid == pid {
						if obs.terminals == nil {
							obs.terminals = map[string]bool{}
						}
						obs.terminals[tID] = true
					}
				}
			}
			out[e.manifest.ID] = obs
		}
		e.mu.Unlock()
	}
	return out
}

func (h *agentHub) migrateWorkingAtPTYContext(ctx context.Context, oldPID, newPID int, survived map[string]bool) {
	if oldPID <= 0 || newPID <= 0 || oldPID == newPID || len(survived) == 0 {
		return
	}
	h.mu.Lock()
	entries := make([]*agentRun, 0, len(survived))
	for run := range survived {
		if e := h.runs[run]; e != nil && !e.closed.Load() {
			entries = append(entries, e)
		}
	}
	h.mu.Unlock()
	for _, e := range entries {
		if e.mu.LockContext(ctx) != nil {
			return
		}
		if working, ok := e.workingAt[oldPID]; ok {
			if _, exists := e.workingAt[newPID]; !exists {
				e.workingAt[newPID] = working
			}
			delete(e.workingAt, oldPID)
		}
		for tID := range e.termsAt[oldPID] {
			e.recordTermAtLocked(newPID, tID)
		}
		delete(e.termsAt, oldPID)
		for termID, ob := range e.observations {
			if ob.pid == oldPID {
				ob.pid = newPID
				e.observations[termID] = ob
			}
		}
		e.mu.Unlock()
	}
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
