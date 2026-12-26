package usagestats

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/usertz"
)

// Project is one Argo Project and the directories it owns. Usage is attributed
// to a Project when the transcript's cwd is inside one of its roots, or is
// in a linked worktree of a repository owned by that Project.
type Project struct {
	Name  string
	Roots []string
}

// Options configures the usage service. Everything is injectable so tests can
// use a fixed clock, timezone, transcript set and cache file.
type Options struct {
	StateFile  string
	ConfigFile string
	// Location cuts local days (the user's zone, US-07); Timezone is its
	// IANA name, stored with the index so a zone change rebuilds it.
	// SetLocation switches both later.
	Location *time.Location
	Timezone string
	// ObserveTZ receives the page's tz=<IANA> from each summary read; the
	// daemon's user-zone store decides whether it becomes the zone.
	ObserveTZ func(string)
	// Runs lists the Argo runs and their native sessions; a transcript of
	// one of those sessions is that run's usage, under the run's CLI
	// (US-04/US-08). AgentTitle names a run for the per-Agent ranking; it is
	// asked only for runs with usage in the range.
	Runs       func() ([]Run, error)
	AgentTitle func(run string) string
	// ScrubTitle cleans each 按 Agent name before it is shown or saved
	// (ext.ScrubWhenOff: no internal links after the purge).
	ScrubTitle func(string) string
	// UserHome groups usage outside every Project by its first directory
	// below home (UD-10); empty means os.UserHomeDir.
	UserHome string
	Now      func() time.Time
	Projects func() ([]Project, error)
	// Homes overrides profile/default discovery. A nil slice means discover;
	// an empty non-nil slice means "scan nothing" (tests).
	Homes              []Home
	CacheWriteInterval time.Duration
}

// Service owns the incremental usage index and its background scanner.
type Service struct {
	opts       Options
	statePath  string
	configPath string
	now        func() time.Time
	writeEvery time.Duration

	// scanRun is the active owner, protected by mu. Claiming ownership and
	// installing its generation are one operation; finishing clears the owner
	// and closes that same generation under mu. UI scanning is separate: it
	// can also mean that Start/SetLocation has requested a rebuild.
	scanRun *scanGeneration
	// scanObserve coordinates lifecycle boundaries in tests; nil in production.
	scanObserve func(context.Context, scanPhase, *scanGeneration)

	profileMu sync.Mutex // serializes profile reloads before publishing under mu
	mu        sync.RWMutex
	// loc and tz are the current day-cutting zone; tzGen counts changes so a
	// scan that ran in the previous zone is never published.
	loc          *time.Location
	tz           string
	tzGen        int
	files        map[string]*fileState
	loaded       bool
	scanning     bool
	lastScan     time.Time
	lastDuration time.Duration
	warnings     []string
	coverage     Coverage
	homeSet      map[homeKey]Home // from the last scan
	dirty        bool
	// dataGen advances whenever a scan publishes a changed file snapshot,
	// so Summary/UpstreamStatus can reuse their read-only aggregate.
	dataGen       uint64
	lastCacheSave time.Time

	// Persistent deduplication tables reused across consecutive warm scans when
	// cutoffDay and tzGen match and no previously owned transcript was reset/deleted.
	cachedOwners map[uint64]string
	ownersCutoff uint32
	ownersTZGen  int

	started    bool
	closed     bool
	baseCtx    context.Context
	baseCancel context.CancelFunc
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	wake       chan struct{}
	scanWG     sync.WaitGroup
	// Cache persistence: saveMu serializes disk writes (lock order: saveMu -> mu).
	// When started, maybeSave dispatches to the background single-flight saveLoop
	// so HTTP and scan threads never block on cache serialization; Flush/Close
	// drain any in-flight save and persist synchronously.
	saveMu        sync.Mutex
	saveWake      chan struct{}
	saveDone      chan struct{}
	saveActive    bool
	saveCacheHook func() // test hook: runs inside saveCache before writing; nil in production
	// presentUntil is the last time a consumer (the usage page, or the daily
	// digest) asked for data plus presentTTL. The periodic scan runs only
	// while someone is reading, so an idle daemon does not walk every
	// transcript tree every 30 s (S4).
	presentUntil time.Time
	// titles names the 按 Agent rows in the background (BG101-01).
	titles *titleCache
	// sessions is the per-session read of SessionUsage (FT56-04).
	sessions sessionCache
	// pricesMu/priceCache keep the last read of the optional price table
	// (Budget guard reads it on live usage changes).
	pricesMu   sync.Mutex
	priceCache priceCache
	// repos maps a transcript cwd to its git work tree and main repository,
	// for the 其他 ranking; the usage index itself is unchanged.
	repos repoCache
	// Passive upstream state is in-memory only: a daemon restart starts open
	// until native errors prove a new burst.
	lastUpstreamBurst   *UpstreamBurst
	lastUpstreamGateKey string
	upstreamGateMode    string
	upstreamGateEvents  []UpstreamGateEvent

	// Read-only derived aggregates keyed by the published snapshot generation
	// and its external metadata fingerprints.
	aggMu         sync.Mutex
	summaryCache  map[string]cachedSummary
	upstreamCache map[string]cachedUpstreamAggregate
}

// presentTTL keeps the scanner running across a missed poll: the usage page
// asks every 60 s while visible, and a hidden page stops asking.
const presentTTL = 2 * time.Minute

// New returns a service. The first scan is deliberately not run here; Start
// launches it in the background so serve is never blocked by a large
// transcript tree.
func New(opts Options) (*Service, error) {
	if opts.StateFile == "" {
		path, err := paths.State("usage-stats.json")
		if err != nil {
			return nil, err
		}
		opts.StateFile = path
	}
	if opts.ConfigFile == "" {
		path, err := providers.ConfigPath()
		if err != nil {
			return nil, err
		}
		opts.ConfigFile = path
	}
	if opts.Location == nil {
		opts.Location = time.Local
	}
	if opts.UserHome == "" {
		opts.UserHome, _ = os.UserHomeDir()
	}
	if opts.Timezone == "" {
		opts.Timezone = opts.Location.String()
		if opts.Location == time.Local {
			opts.Timezone = usertz.HostName()
		}
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.CacheWriteInterval <= 0 {
		opts.CacheWriteInterval = cacheWriteInterval
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	svc := &Service{
		opts:       opts,
		statePath:  opts.StateFile,
		configPath: opts.ConfigFile,
		loc:        opts.Location,
		tz:         opts.Timezone,
		now:        opts.Now,
		writeEvery: opts.CacheWriteInterval,
		files:      map[string]*fileState{},
		baseCtx:    baseCtx,
		baseCancel: baseCancel,
		wake:       make(chan struct{}, 1),
		saveWake:   make(chan struct{}, 1),
		titles:     newTitleCache(opts.StateFile, opts.AgentTitle, opts.ScrubTitle),
	}
	return svc, nil
}

// scanGeneration binds one scan pass's completion signal to its own result.
type scanGeneration struct {
	done  chan struct{}
	err   error
	tzGen int
	// Model declarations saved while this scan was reading transcripts.
	declared map[string][]string
}

type scanPhase string

const (
	scanClaimed scanPhase = "claimed"
	scanWaiting scanPhase = "waiting"
	scanWaited  scanPhase = "waited"
)

func (s *Service) observeScan(ctx context.Context, phase scanPhase, gen *scanGeneration) {
	if s.scanObserve != nil {
		s.scanObserve(ctx, phase, gen)
	}
}

type scanRequest uint8

const (
	scanExplicit scanRequest = iota
	scanUI
	scanAdmission
)

// beginScanRun atomically chooses the existing owner or claims a new one.
// No caller can observe ownership without its generation, and closed
// generations are never retained as the active owner.
func (s *Service) beginScanRun(request scanRequest) (*scanGeneration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if request != scanExplicit && s.publishedFreshLocked() {
		return nil, false
	}
	if s.scanRun != nil {
		return s.scanRun, false
	}
	if request == scanUI && s.scanning {
		// Start/SetLocation already requested a background rebuild. Preserve
		// the UI's non-blocking contract while it reports scanning.
		return nil, false
	}
	gen := &scanGeneration{done: make(chan struct{}), tzGen: s.tzGen}
	s.scanRun, s.scanning = gen, true
	return gen, true
}

// beginDetachedScanRun claims a shared singleton scan on behalf of an HTTP
// handler, registering it with scanWG under mu so Close() joins it cleanly.
func (s *Service) beginDetachedScanRun() (*scanGeneration, context.Context, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.publishedFreshLocked() || s.scanRun != nil || s.scanning {
		return nil, nil, false
	}
	gen := &scanGeneration{done: make(chan struct{}), tzGen: s.tzGen}
	s.scanRun, s.scanning = gen, true
	s.scanWG.Add(1)
	ctx := s.ctx
	if ctx == nil {
		ctx = s.baseCtx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return gen, ctx, true
}

func (s *Service) finishScanRun(gen *scanGeneration, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gen.err = err
	s.scanRun = nil
	if err != nil {
		// Preserve SetLocation's scanning=true flag when a newer zone change
		// queued a rebuild on a still-live background loop; otherwise clear it
		// so cancelled startup or standalone scans never leave UI scanning=true.
		keepScanning := s.started && !s.closed && s.ctx != nil && s.ctx.Err() == nil && gen.tzGen != s.tzGen
		if !keepScanning {
			s.scanning = false
		}
	}
	close(gen.done)
}

// waitScan binds completion and error to the captured owner. Observers run
// outside mu, as does the cancellable wait itself.
func (s *Service) waitScan(ctx context.Context, gen *scanGeneration) error {
	s.observeScan(ctx, scanWaiting, gen)
	select {
	case <-gen.done:
		s.observeScan(ctx, scanWaited, gen)
		return gen.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Start launches the first scan and the periodic incremental scan. It returns
// immediately; the transcript tree is read on its own goroutine.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	if s.started || s.closed {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.scanning = true
	ctx, s.cancel = context.WithCancel(ctx)
	s.ctx = ctx
	s.done = make(chan struct{})
	s.saveDone = make(chan struct{})
	s.saveActive = true
	done, saveDone := s.done, s.saveDone
	s.mu.Unlock()
	go s.loop(ctx, done)
	go s.saveLoop(ctx, saveDone)
}

// Close stops the background scanner, waits for any in-flight scan and
// background cache save, and flushes the cache synchronously.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.saveActive = false
	cancel, baseCancel, done, saveDone := s.cancel, s.baseCancel, s.done, s.saveDone
	s.mu.Unlock()
	if baseCancel != nil {
		baseCancel()
	}
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	s.scanWG.Wait()
	if saveDone != nil {
		<-saveDone
	}
	_ = s.Flush()
}

func (s *Service) serviceContext() context.Context {
	s.mu.RLock()
	ctx := s.ctx
	if ctx == nil {
		ctx = s.baseCtx
	}
	s.mu.RUnlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (s *Service) saveLoop(ctx context.Context, done chan struct{}) {
	defer close(done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.saveWake:
			_ = s.persistCache(false)
		}
	}
}

func (s *Service) loop(ctx context.Context, done chan struct{}) {
	defer func() {
		s.mu.Lock()
		if s.scanRun == nil {
			s.scanning = false
		}
		s.mu.Unlock()
		close(done)
	}()
	// The first scan also loads the cache a first request would need; it runs
	// once at start even when nobody is reading yet.
	_ = s.Scan(ctx)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// A count of 0 files is still cheap, but walking a large native
			// transcript tree is not; the periodic scan follows demand (S4).
			if !s.interested() {
				continue
			}
			_ = s.Scan(ctx)
		case <-s.wake:
			// An explicit Refresh (the page's refresh=1, a test) is demand.
			_ = s.Scan(ctx)
		}
	}
}

// Present records that a consumer is reading the usage data now, and asks for
// one scan soon. It never blocks.
func (s *Service) Present() {
	s.markPresent()
	s.Refresh()
}

func (s *Service) markPresent() {
	s.mu.Lock()
	until := s.now().Add(presentTTL)
	if until.After(s.presentUntil) {
		s.presentUntil = until
	}
	s.mu.Unlock()
}

// scanFreshWindow is how old the last scan may be before a reader waits for a
// new one. It matches the old background cadence; a scan over a week-sized
// tree with a warm cache measured 6 ms (no changes) to 32 ms (6.4 MB appended),
// so waiting is invisible to the reader (F10).
const scanFreshWindow = 30 * time.Second

// EnsureFresh serves one reader's demand. After an idle period no background
// scan ran (S4), so the first summary would otherwise show the cache until the
// page's next 60 s poll. When the last scan is older than scanFreshWindow it
// runs one incremental scan before the caller reads, so the response carries
// current data. If a scan is already running (daemon start, a previous
// request) it returns immediately: Summary reports scanning and the page
// re-reads in about a second, with no new loading state.
func (s *Service) EnsureFresh(ctx context.Context) {
	s.markPresent()
	s.ensureFreshOnDemand(ctx)
}

// ensureFreshOnDemand refreshes a stale index without extending presentUntil,
// so periodic menu-bar attention polls do not keep the 30 s periodic scanner
// pinned awake when no usage page is open.
func (s *Service) ensureFreshOnDemand(ctx context.Context) {
	if gen, owner := s.beginScanRun(scanUI); owner {
		_ = s.runScan(ctx, gen)
	}
}

// ensureFreshHTTP serves one HTTP reader's demand while running the shared
// singleton scan under the service lifecycle context rather than the HTTP
// request context. If the client disconnects mid-scan, the handler returns
// false promptly while the shared scan continues for concurrent Gate() waiters.
func (s *Service) ensureFreshHTTP(reqCtx context.Context) bool {
	if reqCtx.Err() != nil {
		return false
	}
	s.markPresent()
	gen, scanCtx, owner := s.beginDetachedScanRun()
	if !owner {
		return reqCtx.Err() == nil
	}
	go func() {
		defer s.scanWG.Done()
		_ = s.runScan(scanCtx, gen)
	}()
	select {
	case <-gen.done:
		return reqCtx.Err() == nil
	case <-reqCtx.Done():
		return false
	}
}

// publishedFreshLocked is evaluated in the same critical section as the
// ownership decision, including the double-check after a previous owner ends.
func (s *Service) publishedFreshLocked() bool {
	return s.loaded && !s.lastScan.IsZero() && s.now().Sub(s.lastScan) < scanFreshWindow
}

func (s *Service) scanInFlight() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.scanning
}

// ensureFreshForAdmission reuses a fresh published snapshot, otherwise runs or
// waits for a registered owner. A successful wait rechecks freshness because
// SetLocation may have invalidated the just-published snapshot. Each retry
// follows actual scan completion, never polling a previous closed signal.
func (s *Service) ensureFreshForAdmission(ctx context.Context) error {
	s.markPresent()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		gen, owner := s.beginScanRun(scanAdmission)
		if gen == nil {
			return nil
		}
		var err error
		if owner {
			err = s.runScan(ctx, gen)
		} else {
			err = s.waitScan(ctx, gen)
		}
		if err != nil {
			return err
		}
	}
}

// runScan is the only actual scanner. Its owner and generation were already
// published atomically before entering this boundary, including UI scans.
func (s *Service) runScan(ctx context.Context, gen *scanGeneration) error {
	s.observeScan(ctx, scanClaimed, gen)
	err := ctx.Err()
	if err == nil {
		err = s.scan(ctx)
	}
	s.finishScanRun(gen, err)
	return err
}

func (s *Service) interested() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.now().Before(s.presentUntil)
}

// SetLocation switches the zone that cuts local days. The per-day buckets
// are cut at scan time, so a different zone drops the published index and
// rebuilds it in the background; readers see scanning meanwhile, never a
// fabricated 0. The same zone again is a no-op.
func (s *Service) SetLocation(name string, loc *time.Location) {
	if loc == nil || name == "" {
		return
	}
	s.mu.Lock()
	if name == s.tz {
		s.mu.Unlock()
		return
	}
	if sameCut(loc, s.loc, s.now()) {
		// An alias of the same rules (PRC and Asia/Shanghai): the stored
		// days stay valid; only the name changes.
		s.loc, s.tz, s.dirty = loc, name, true
		s.mu.Unlock()
		return
	}
	s.loc, s.tz = loc, name
	s.tzGen++
	s.files, s.loaded, s.scanning, s.dirty = map[string]*fileState{}, false, true, false
	s.cachedOwners = nil
	s.mu.Unlock()
	s.Refresh()
}

// zone is the current zone, its name and generation.
func (s *Service) zone() (*time.Location, string, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loc, s.tz, s.tzGen
}

// Refresh asks the background scanner to run soon. It never blocks.
func (s *Service) Refresh() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Flush writes the cache now when it has changes, regardless of the throttle.
// Close calls it; tests use it to assert persistence without waiting.
func (s *Service) Flush() error {
	return s.persistCache(true)
}

func (s *Service) persistCache(force bool) error {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()

	s.mu.Lock()
	if !s.dirty || !s.loaded {
		s.mu.Unlock()
		return nil
	}
	if !force && !s.lastCacheSave.IsZero() && time.Since(s.lastCacheSave) < s.writeEvery {
		s.mu.Unlock()
		return nil
	}
	files, tz := s.files, s.tz
	s.dirty = false
	s.lastCacheSave = time.Now()
	s.mu.Unlock()

	if err := s.saveCache(files, tz); err != nil {
		s.mu.Lock()
		s.dirty = true
		s.warnings = dedupeStrings(append(s.warnings, "保存用量缓存失败："+err.Error()))
		s.mu.Unlock()
		return err
	}
	return nil
}

// maybeSave schedules a dirty cache write at most once per interval. When the
// background persistence worker is active (Start has been called), it triggers
// the single-flight worker asynchronously instead of blocking HTTP or scan
// callers; unstarted test instances save synchronously.
func (s *Service) maybeSave() {
	s.mu.RLock()
	if !s.dirty || !s.loaded {
		s.mu.RUnlock()
		return
	}
	if !s.lastCacheSave.IsZero() && time.Since(s.lastCacheSave) < s.writeEvery {
		s.mu.RUnlock()
		return
	}
	async := s.saveActive && s.ctx != nil && s.ctx.Err() == nil
	s.mu.RUnlock()
	if async {
		select {
		case s.saveWake <- struct{}{}:
		default:
		}
		return
	}
	_ = s.persistCache(false)
}

type fileAction int

const (
	actionKeep fileAction = iota
	actionAppend
	actionReset
	actionExpired
)

type scanItem struct {
	home   Home
	path   string
	info   os.FileInfo
	prev   *fileState
	action fileAction
}

// Scan performs one incremental pass. It is safe to call concurrently; the
// registered owner serializes passes. The published file map is replaced atomically
// at the end, so readers never wait for a large first scan.
func (s *Service) Scan(ctx context.Context) error {
	for {
		gen, owner := s.beginScanRun(scanExplicit)
		if owner {
			return s.runScan(ctx, gen)
		}
		// An explicit Scan still performs its own pass after the previous
		// owner finishes, even if that owner's context was cancelled.
		_ = s.waitScan(ctx, gen)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// scan runs for the registered owner. A zone change while it reads
// restarts it in the new zone without changing that owner's generation.
func (s *Service) scan(ctx context.Context) error {
	for {
		published, err := s.scanOnce(ctx)
		if published || err != nil {
			return err
		}
	}
}

// scanOnce is one pass in the zone current at its start. It reports false,
// without publishing, when the zone changed meanwhile.
func (s *Service) scanOnce(ctx context.Context) (bool, error) {
	begin := time.Now()
	s.mu.Lock()
	s.scanning = true
	prev, loaded := s.files, s.loaded
	loc, tz, gen := s.loc, s.tz, s.tzGen
	prevOwners := s.cachedOwners
	prevCutoff, prevTZGen := s.ownersCutoff, s.ownersTZGen
	s.cachedOwners = nil
	s.mu.Unlock()
	fromCache := loaded
	if !loaded {
		prev = s.loadCache(loc, tz)
		fromCache = len(prev) > 0
	}

	homes, uncovered, warnings := s.homes()
	now := s.now().In(loc)
	todayDay := dayNumber(now, loc)
	cutoffDay := todayDay - (historyDays - 1)
	startLocal := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -(historyDays - 1))

	items := make([]scanItem, 0, len(prev))
	var needClassify []int
	var incomplete []Home
	trees := ListHomeTranscripts(ctx, homes)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	sources := make([]Source, 0, len(homes))
	for _, tree := range trees {
		home := tree.Home
		sources = append(sources, Source{Home: home.Path, Engine: home.Engine, Label: home.Label, Files: len(tree.Files)})
		if tree.Err != nil {
			warnings = append(warnings, tree.Err.Error())
			incomplete = append(incomplete, home)
		}
		for _, ent := range tree.Files {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			it := scanItem{home: home, path: ent.Path, info: ent.Info, prev: prev[ent.Path]}
			if action, ok := classifyFast(it.prev, ent.Info, startLocal); ok {
				it.action = action
			} else {
				needClassify = append(needClassify, len(items))
			}
			items = append(items, it)
		}
	}

	// A failed directory walk says nothing about deletion. Retain the
	// last good contribution unless the file is gone or already covered
	// by a readable alias. The next scan retries discovery normally.
	var seen map[transcriptID]bool
	if len(incomplete) > 0 {
		seen = make(map[transcriptID]bool, len(items))
		for _, it := range items {
			seen[identifyTranscript(it.home.Engine, it.info)] = true
		}
	}
	for _, home := range incomplete {
		root := TranscriptRoot(home.Engine, home.Path)
		for path, st := range prev {
			id := transcriptID{st.Engine, st.Identity}
			if st.Engine != home.Engine || seen[id] || !IsTranscript(root, path) {
				continue
			}
			info, err := os.Stat(path)
			if os.IsNotExist(err) || err == nil && (!info.Mode().IsRegular() || seen[identifyTranscript(home.Engine, info)]) {
				continue
			}
			seen[id] = true
			items = append(items, scanItem{home: home, path: path, prev: st, action: actionKeep})
		}
	}

	workers := scanWorkerCount()
	if len(needClassify) > 0 {
		if len(needClassify) <= 1 || workers <= 1 {
			for _, idx := range needClassify {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				items[idx].action = classifySlow(items[idx].path, items[idx].prev)
			}
		} else {
			nWorkers := min(len(needClassify), workers)
			var cursor atomic.Int64
			var wg sync.WaitGroup
			wg.Add(nWorkers)
			for range nWorkers {
				go func() {
					defer wg.Done()
					for {
						if ctx.Err() != nil {
							return
						}
						pos := int(cursor.Add(1) - 1)
						if pos >= len(needClassify) {
							return
						}
						idx := needClassify[pos]
						items[idx].action = classifySlow(items[idx].path, items[idx].prev)
					}
				}()
			}
			wg.Wait()
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
	}

	// The published snapshot already excludes expired records. Within the
	// same day there is no need to walk every message ID just to prune it.
	sameDay := loaded && prevCutoff == cutoffDay && prevTZGen == gen
	dedupe := scanDedupe{items: items, cutoffDay: cutoffDay, sameDay: sameDay}
	kept := 0
	var ioIndices []int
	for i, it := range items {
		if it.prev != nil && (it.action == actionKeep || it.action == actionAppend || len(it.prev.IDs) == 0) {
			kept++
		}
		if itemNeedsRead(it) {
			ioIndices = append(ioIndices, i)
		}
	}
	if sameDay && kept == len(prev) {
		dedupe.owners = prevOwners
	}

	next := make(map[string]*fileState, len(items))
	changedAny := !fromCache || len(items) != len(prev)
	snapshotChanged := changedAny
	// Reusing the ownership map means no owner was removed or reset by
	// classification. A replacement discovered during a read can still change it.
	checkForks := dedupe.owners == nil
	merge := func(it scanItem, res scanReadResult) {
		// A native ID can refer to a call older than the saved cursor.
		if it.action == actionAppend && !res.reset && !res.interrupted && dedupe.replayed(it, res) {
			it.action = actionReset
			res = readItem(ctx, it)
			res.reset = true
		}
		st, changed, err := mergeItem(it, res, &dedupe, cutoffDay, todayDay, loc)
		if err != nil {
			warnings = append(warnings, filepath.Base(it.path)+"："+err.Error())
		}
		next[it.path] = st
		changedAny = changedAny || changed
		snapshotChanged = snapshotChanged || changed || st != it.prev
		checkForks = checkForks || res.reset
	}
	if len(ioIndices) <= 1 || workers <= 1 {
		for i := range items {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			var res scanReadResult
			if itemNeedsRead(items[i]) {
				res = readItem(ctx, items[i])
			}
			merge(items[i], res)
		}
	} else {
		nWorkers := min(len(ioIndices), workers)
		window := nWorkers * 2
		type readDone struct {
			idx     int
			res     scanReadResult
			skipped bool
		}
		sem := make(chan struct{}, window)
		jobs := make(chan int, nWorkers)
		done := make(chan readDone, window)

		go func() {
			defer close(jobs)
			for _, idx := range ioIndices {
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				if ctx.Err() != nil {
					return
				}
				jobs <- idx
			}
		}()

		var wg sync.WaitGroup
		wg.Add(nWorkers)
		for range nWorkers {
			go func() {
				defer wg.Done()
				for idx := range jobs {
					if ctx.Err() != nil {
						done <- readDone{idx: idx, skipped: true}
						continue
					}
					done <- readDone{idx: idx, res: readItem(ctx, items[idx])}
				}
			}()
		}
		go func() {
			wg.Wait()
			close(done)
		}()

		nextPos := 0
		ready := make(map[int]scanReadResult, window)
		mergeReady := func() {
			for nextPos < len(items) {
				it := items[nextPos]
				var res scanReadResult
				if itemNeedsRead(it) {
					var ok bool
					res, ok = ready[nextPos]
					if !ok {
						return
					}
					delete(ready, nextPos)
					<-sem
				}
				merge(it, res)
				nextPos++
			}
		}

		mergeReady()
		aborted := false
		for msg := range done {
			if aborted || msg.skipped {
				aborted = true
				continue
			}
			ready[msg.idx] = msg.res
			mergeReady()
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		mergeReady()
	}
	// An unchanged fork may now be the only copy of a message. Re-read
	// just the affected transcripts, in normal merge order, so their split
	// lines, buckets and warnings follow the same rules as a cold scan.
	retryForks := false
	if checkForks && len(prev) > 0 {
		for _, it := range items {
			st := next[it.path]
			if !slices.ContainsFunc(st.Duplicates, func(id fileID) bool {
				owner := dedupe.getOwners()[id.Hash]
				// An append may have reclaimed the key with just a later line.
				return owner == "" || owner == it.path
			}) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if it.info == nil {
				retryForks = true
				continue
			}
			it.action = actionReset
			res := readItem(ctx, it)
			if res.interrupted {
				// Preserve the fork's own calls until it can be replayed.
				warnings = append(warnings, filepath.Base(it.path)+"："+res.readErr.Error())
				retryForks = true
				continue
			}
			it.prev = st
			merge(it, res)
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}

	coverage := Coverage{Sources: sources, Uncovered: uncovered}
	if len(uncovered) > 0 {
		coverage.Note = "以下包装 CLI 未声明 native_home；它们写入其他目录的 transcript 不计入本统计。"
	}
	s.mu.Lock()
	if gen != s.tzGen {
		// Cut in the previous zone: SetLocation already dropped the index.
		s.mu.Unlock()
		return false, nil
	}
	s.files, s.loaded, s.scanning = next, true, false
	s.coverage, s.warnings = coverage, dedupeStrings(warnings)
	s.homeSet = make(map[homeKey]Home, len(homes))
	for _, h := range homes {
		if declared := s.scanRun.declared; declared != nil {
			h = withDeclaredModels(h, declared)
		}
		s.homeSet[h.key()] = h
	}
	s.lastScan = s.now()
	s.lastDuration = time.Since(begin)
	s.dirty = s.dirty || changedAny
	if snapshotChanged || !loaded {
		s.dataGen++
	}
	s.cachedOwners = dedupe.owners
	if retryForks {
		s.cachedOwners = nil
	}
	s.ownersCutoff = cutoffDay
	s.ownersTZGen = gen
	s.mu.Unlock()

	s.maybeSave()
	return true, nil
}

func scanWorkerCount() int {
	return min(runtime.GOMAXPROCS(0), 8)
}

type scanDedupe struct {
	items     []scanItem
	cutoffDay uint32
	sameDay   bool
	owners    map[uint64]string
}

func (d *scanDedupe) replayed(it scanItem, res scanReadResult) bool {
	if len(it.prev.IDs)+len(it.prev.Duplicates) == 0 {
		return false
	}
	var copies map[uint64]bool
	seen := func(hash uint64) bool {
		owner := d.getOwners()[hash]
		if owner == it.path {
			return true
		}
		if owner == "" || it.home.Engine != "codex" || len(it.prev.Duplicates) == 0 {
			return false
		}
		// Build once for a batch of copied responses, not once per ID.
		if copies == nil {
			copies = make(map[uint64]bool, len(it.prev.Duplicates))
			for _, id := range it.prev.Duplicates {
				copies[id.Hash] = true
			}
		}
		return copies[hash]
	}
	return slices.ContainsFunc(res.unpaired, seen) || slices.ContainsFunc(res.records, func(r providers.NativeUsage) bool {
		return r.ClaimsKey() && seen(r.KeyHash())
	})
}

// release drops a transcript's ownership before rebuilding it during a scan.
func (d *scanDedupe) release(path string, st *fileState) {
	for _, id := range st.IDs {
		if owners := d.getOwners(); owners[id.Hash] == path {
			delete(owners, id.Hash)
		}
	}
}

func (d *scanDedupe) getOwners() map[uint64]string {
	if d.owners != nil {
		return d.owners
	}
	capHint := 0
	for i := range d.items {
		it := &d.items[i]
		if it.prev == nil || it.action == actionExpired {
			continue
		}
		capHint += len(it.prev.IDs)
	}
	owners := make(map[uint64]string, capHint)
	for i := range d.items {
		it := &d.items[i]
		if it.prev == nil || it.action == actionExpired {
			continue
		}
		for _, id := range it.prev.IDs {
			if id.Day < d.cutoffDay {
				continue
			}
			if _, ok := owners[id.Hash]; !ok {
				owners[id.Hash] = it.path
			}
		}
	}
	d.owners = owners
	return owners
}

type scanReadResult struct {
	info           os.FileInfo
	records        []providers.NativeUsage
	unpaired       []uint64
	upstreamErrors []providers.NativeUpstreamError
	offset         int64
	model          string
	cwd            string
	codex          *providers.CodexTotal
	claude         *providers.ClaudeMessage
	head           string
	hasHead        bool
	reset          bool
	readErr        error
	interrupted    bool
}

func expiredKeepsHead(prev *fileState, info os.FileInfo) bool {
	return prev != nil &&
		prev.Identity == identityOf(info) &&
		prev.Size == info.Size() &&
		prev.Offset == info.Size() &&
		prev.MTime.Equal(info.ModTime()) &&
		(prev.Head != "" || info.Size() == 0)
}

func canReuseExpired(it scanItem) bool {
	p := it.prev
	if !expiredKeepsHead(p, it.info) {
		return false
	}
	return p.Path == it.path &&
		p.Engine == it.home.Engine &&
		(p.Home == "" || p.Home == it.home.Path) &&
		p.Label == it.home.Label &&
		(it.info.Size() > 0 || p.Head == "") &&
		p.Model == "" &&
		p.CWD == "" &&
		len(p.Buckets) == 0 &&
		len(p.IDs) == 0 &&
		len(p.Duplicates) == 0 &&
		len(p.Errors) == 0 &&
		p.Codex == nil &&
		p.Claude == nil
}

func itemNeedsRead(it scanItem) bool {
	switch it.action {
	case actionKeep:
		return false
	case actionExpired:
		return !expiredKeepsHead(it.prev, it.info) && it.info.Size() > 0
	default:
		return true
	}
}

func readItem(ctx context.Context, it scanItem) scanReadResult {
	if it.action == actionExpired {
		head, err := prefixHash(it.path, checkpointOffset(it.home.Engine, it.info.Size()))
		return scanReadResult{head: head, hasHead: true, readErr: err}
	}
	var offset int64
	var model, cwd, prevHead string
	var codex *providers.CodexTotal
	var claude *providers.ClaudeMessage
	if it.action == actionAppend && it.prev != nil {
		offset = it.prev.Offset
		model = it.prev.Model
		cwd = it.prev.CWD
		prevHead = it.prev.Head
		codex = it.prev.Codex
		claude = it.prev.Claude
	}
	prevOffset := offset
	reset := false
	scanner := providers.NewUsageScanner(it.home.Engine, it.path, offset, model, cwd)
	if codex != nil {
		scanner.ResumeCodexTotal(*codex, true)
	}
	if claude != nil {
		scanner.ResumeClaudeMessage(*claude)
	}
	records, readErr := scanner.ReadContext(ctx)
	// A scanner restored from the index has no open-file identity yet.
	// Do not use its old offset if the name changed after discovery.
	opened := scanner.FileInfo()
	if errors.Is(readErr, providers.ErrNativeUsageReset) || it.action == actionAppend && opened != nil && !os.SameFile(it.info, opened) {
		reset = true
		scanner = providers.NewUsageScanner(it.home.Engine, it.path, 0, "", "")
		records, readErr = scanner.ReadContext(ctx)
	}
	var res scanReadResult
	res.info = scanner.FileInfo()
	res.records = records
	res.unpaired = scanner.UnpairedCodexIDs()
	res.upstreamErrors = scanner.UpstreamErrors()
	res.offset = scanner.Offset()
	res.model = scanner.Model()
	res.cwd = scanner.CWD()
	if it.home.Engine == "codex" {
		// Preserve a scanned zero balance too. An append after just the
		// header has a known prefix, unlike a tail read at an arbitrary offset.
		total, ok := scanner.CodexTotal()
		// Match mergeItem's fallback now. A later append changes the mtime
		// and must not move a signed adjustment to a different day.
		if ok && res.info != nil {
			if total.At.IsZero() {
				total.At = res.info.ModTime()
			}
			if c := total.Charged; c != nil && c.At.IsZero() {
				charge := *c
				charge.At = res.info.ModTime()
				total.Charged = &charge
			}
		}
		res.codex = &total
	}
	if m, ok := scanner.ClaudeMessage(); ok {
		if m.At.IsZero() && res.info != nil {
			m.At = res.info.ModTime()
		}
		res.claude = &m
	}
	res.reset = reset
	res.readErr = readErr
	res.interrupted = !scanner.Complete()
	if res.interrupted {
		return res
	}
	if hash := scanner.Checkpoint(); hash != "" {
		res.head, res.hasHead = hash, true
	} else if !(it.action == actionAppend && !reset && prevHead != "" && prevOffset >= headBytes) {
		var err error
		res.head, err = prefixHash(it.path, checkpointOffset(it.home.Engine, res.offset))
		res.readErr = errors.Join(readErr, err)
		res.hasHead = true
	}
	return res
}

func mergeItem(it scanItem, res scanReadResult, dedupe *scanDedupe, cutoffDay, todayDay uint32, loc *time.Location) (*fileState, bool, error) {
	info := it.info
	if res.info != nil {
		info = res.info
	}
	if res.interrupted && it.prev != nil {
		// No finished replacement yet. Keep both the old cursor and its
		// ownership so an earlier-sorting fork cannot double-count it.
		it.action = actionKeep
	} else if res.reset || it.action == actionReset {
		it.action = actionReset
		if it.prev != nil {
			dedupe.release(it.path, it.prev)
		}
	}
	if it.action == actionExpired {
		if canReuseExpired(it) {
			if it.prev.Home == "" {
				it.prev.Home = it.home.Path
			}
			return it.prev, false, nil
		}
		st := &fileState{
			Path: it.path, Engine: it.home.Engine, Home: it.home.Path, Label: it.home.Label,
			Identity: identityOf(info), Offset: info.Size(), Size: info.Size(), MTime: info.ModTime(),
		}
		if res.hasHead {
			st.Head = res.head
		} else if expiredKeepsHead(it.prev, info) && info.Size() > 0 {
			st.Head = it.prev.Head
		}
		return st, true, res.readErr
	}
	// Model changes and skipped records also advance the durable cursor.
	changed := it.action != actionKeep
	p := it.prev
	sameHome := p != nil && (p.Home == "" || p.Home == it.home.Path)
	sameFile := it.action == actionKeep && p != nil && p.Path == it.path && p.Engine == it.home.Engine && sameHome && p.Label == it.home.Label
	if sameFile && dedupe.sameDay {
		if p.Home == "" {
			p.Home = it.home.Path
		}
		return p, false, res.readErr
	}
	st := &fileState{Path: it.path, Engine: it.home.Engine, Home: it.home.Path, Label: it.home.Label}
	if it.action == actionKeep || it.action == actionAppend {
		*st = *p
		if st.CTime == 0 && info != nil {
			st.CTime = providers.StampTranscript(info).CTime
		}
		st.Path, st.Engine, st.Home, st.Label = it.path, it.home.Engine, it.home.Path, it.home.Label
		if !dedupe.sameDay {
			var b, i, d, e bool
			st.Buckets, b = pruneBuckets(st.Buckets, cutoffDay)
			st.IDs, i = pruneIDs(st.IDs, cutoffDay)
			st.Duplicates, d = pruneIDs(st.Duplicates, cutoffDay)
			st.Errors, e = pruneUpstreamErrors(st.Errors, cutoffDay, loc)
			changed = changed || b || i || d || e
		}
		if it.action == actionKeep {
			if !changed && sameFile {
				if p.Home == "" {
					p.Home = it.home.Path
				}
				return p, false, res.readErr
			}
			return st, changed || p.Label != st.Label, res.readErr
		}
		// Appends must not write through the previous published snapshot.
		st.IDs = slices.Clip(st.IDs)
		st.Duplicates = slices.Clip(st.Duplicates)
		st.Errors = slices.Clip(st.Errors)
	}
	st.Offset, st.Model, st.CWD = res.offset, res.model, res.cwd
	st.Codex, st.Claude = res.codex, res.claude
	st.Identity, st.Size, st.MTime = identityOf(info), info.Size(), info.ModTime()
	st.CTime = providers.StampTranscript(info).CTime
	if res.interrupted {
		// Only a completed read may skip an unchanged partial tail.
		st.Size = res.offset
	}
	if res.hasHead {
		st.Head = res.head
	}

	// Messages and keyed errors have the same lifetime and owner transfer
	// rules. Only allocate a local copy set for files that share records.
	var copies map[fileID]bool
	claim := func(id fileID) bool {
		owners := dedupe.getOwners()
		owner := owners[id.Hash]
		if owner == "" {
			owners[id.Hash] = it.path
			st.IDs = append(st.IDs, id)
			return true
		}
		if owner != it.path {
			if copies == nil {
				copies = make(map[fileID]bool, len(st.Duplicates))
				for _, prev := range st.Duplicates {
					copies[prev] = true
				}
			}
			if !copies[id] {
				copies[id] = true
				st.Duplicates = append(st.Duplicates, id)
			}
		}
		return false
	}
	if len(res.records) > 0 {
		buckets := bucketMap(st.Buckets)
		for _, r := range res.records {
			at := r.At
			if at.IsZero() {
				at = info.ModTime()
			}
			day := dayNumber(at, loc)
			if day < cutoffDay || day > todayDay {
				continue
			}
			if r.ClaimsKey() {
				if !claim(fileID{Day: day, Hash: r.KeyHash()}) {
					// A late response ID can reveal a previously anonymous copy.
					if p := r.Previous; p != nil {
						deductCall(buckets, aggregateKey{day: day, model: r.Model, cwd: r.CWD}, p.Input, p.Output, p.CacheRead, p.CacheWrite)
					}
					continue
				}
			} else if hash := r.KeyHash(); hash != 0 && dedupe.getOwners()[hash] != it.path {
				continue
			}
			addBucket(buckets, day, r)
		}
		st.Buckets = bucketSlice(buckets)
	}
	for _, e := range res.upstreamErrors {
		at := e.At
		if at.IsZero() {
			at = info.ModTime()
		}
		day := dayNumber(at, loc)
		if day < cutoffDay || day > todayDay {
			continue
		}
		if e.Key != "" && !claim(fileID{Day: day, Hash: e.KeyHash()}) {
			continue
		}
		st.Errors = append(st.Errors, UpstreamError{At: at, Kind: e.Kind, Model: e.Model})
	}
	return st, changed, res.readErr
}

func classifyFast(prev *fileState, info os.FileInfo, startLocal time.Time) (fileAction, bool) {
	if info.ModTime().Before(startLocal) {
		// The file's last write predates the retention window, so it cannot
		// hold a current event. Record stat only; never read 18 GB of old
		// transcripts on every start.
		return actionExpired, true
	}
	if prev == nil || prev.Identity != identityOf(info) || info.Size() < prev.Offset {
		return actionReset, true
	}
	if info.Size() == prev.Size && info.ModTime().Equal(prev.MTime) &&
		(prev.CTime == 0 || prev.CTime == providers.StampTranscript(info).CTime) {
		return actionKeep, true
	}
	// A same-size rewrite can change the last record without changing
	// the prefix. Only a growing file can safely resume at its cursor.
	if info.Size() <= prev.Size || info.Size() == prev.Offset || prev.Head == "" {
		return actionReset, true
	}
	return 0, false
}

func checkpointOffset(engine string, offset int64) int64 {
	if engine == "codex" {
		return offset
	}
	return min(offset, headBytes)
}

func classifySlow(path string, prev *fileState) fileAction {
	// For short transcripts the digest covers only the consumed bytes.
	// Replaying a genuine append could change who owns a forked message.
	if head, err := prefixHash(path, checkpointOffset(prev.Engine, prev.Offset)); err != nil || head != prev.Head {
		return actionReset
	}
	return actionAppend
}

func classify(path string, prev *fileState, info os.FileInfo, startLocal time.Time) fileAction {
	if action, ok := classifyFast(prev, info, startLocal); ok {
		return action
	}
	return classifySlow(path, prev)
}

type aggregateKey struct {
	day        uint32
	model, cwd string
}

type aggregateValue struct {
	input, output, cacheRead, cacheWrite, requests int64
}

func bucketMap(list []aggregate) map[aggregateKey]aggregateValue {
	m := make(map[aggregateKey]aggregateValue, len(list))
	for _, a := range list {
		key := aggregateKey{day: a.Day, model: a.Model, cwd: a.CWD}
		v := m[key]
		v.input += a.Input
		v.output += a.Output
		v.cacheRead += a.CacheRead
		v.cacheWrite += a.CacheWrite
		v.requests += a.Requests
		m[key] = v
	}
	return m
}

func addBucket(m map[aggregateKey]aggregateValue, day uint32, r providers.NativeUsage) {
	key := aggregateKey{day: day, model: r.Model, cwd: r.CWD}
	v := m[key]
	v.addUsage(r)
	m[key] = v
}

func (v *aggregateValue) addUsage(r providers.NativeUsage) {
	v.input += r.Input
	v.output += r.Output
	v.cacheRead += r.CacheRead
	v.cacheWrite += r.CacheWrite
	if !r.Delta {
		v.requests++
	}
}

func bucketSlice(m map[aggregateKey]aggregateValue) []aggregate {
	out := make([]aggregate, 0, len(m))
	for key, v := range m {
		out = append(out, aggregate{Day: key.day, Model: key.model, CWD: key.cwd,
			Input: v.input, Output: v.output, CacheRead: v.cacheRead, CacheWrite: v.cacheWrite, Requests: v.requests})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Day != out[j].Day {
			return out[i].Day < out[j].Day
		}
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].CWD < out[j].CWD
	})
	return out
}

func pruneBuckets(old []aggregate, cutoffDay uint32) ([]aggregate, bool) {
	first := -1
	for i, b := range old {
		if b.Day < cutoffDay {
			first = i
			break
		}
	}
	if first < 0 {
		return old, false
	}
	kept := make([]aggregate, 0, len(old)-1)
	kept = append(kept, old[:first]...)
	for _, b := range old[first+1:] {
		if b.Day >= cutoffDay {
			kept = append(kept, b)
		}
	}
	return kept, true
}

func pruneIDs(old []fileID, cutoffDay uint32) ([]fileID, bool) {
	first := -1
	for i, id := range old {
		if id.Day < cutoffDay {
			first = i
			break
		}
	}
	if first < 0 {
		return old, false
	}
	kept := make([]fileID, 0, len(old)-1)
	kept = append(kept, old[:first]...)
	for _, id := range old[first+1:] {
		if id.Day >= cutoffDay {
			kept = append(kept, id)
		}
	}
	return kept, true
}

func pruneUpstreamErrors(old []UpstreamError, cutoffDay uint32, loc *time.Location) ([]UpstreamError, bool) {
	first := -1
	for i, e := range old {
		if dayNumber(e.At, loc) < cutoffDay {
			first = i
			break
		}
	}
	if first < 0 {
		return old, false
	}
	kept := make([]UpstreamError, 0, len(old)-1)
	kept = append(kept, old[:first]...)
	for _, e := range old[first+1:] {
		if dayNumber(e.At, loc) >= cutoffDay {
			kept = append(kept, e)
		}
	}
	return kept, true
}

func (s *Service) homes() ([]Home, []UncoveredProfile, []string) {
	if s.opts.Homes != nil {
		return append([]Home(nil), s.opts.Homes...), nil, nil
	}
	return discoverHomes()
}

// loadCache reads the index cut in zone loc (named tz). Incompatible day
// boundaries or scanner versions require a rebuild.
func (s *Service) loadCache(loc *time.Location, tz string) map[string]*fileState {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	// A killed saveCache leaves a .usage-* temp next to the cache. Holding
	// saveMu ensures we never unlink a temp file owned by an active saveLoop.
	if entries, err := os.ReadDir(filepath.Dir(s.statePath)); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".usage-") {
				_ = os.Remove(filepath.Join(filepath.Dir(s.statePath), e.Name()))
			}
		}
	}
	b, err := os.ReadFile(s.statePath)
	if err != nil {
		return map[string]*fileState{}
	}
	var c cacheFile
	if json.Unmarshal(b, &c) != nil || c.Files == nil {
		return map[string]*fileState{}
	}
	if c.Version < 7 || c.Version > cacheVersion {
		return map[string]*fileState{}
	}
	if c.TZ != tz {
		built := time.Local
		if c.TZ != "" {
			var err error
			if built, err = time.LoadLocation(c.TZ); err != nil {
				return map[string]*fileState{}
			}
		}
		if !sameCut(built, loc, s.now()) {
			return map[string]*fileState{}
		}
	}
	dirty := c.Version != cacheVersion
	for path, st := range c.Files {
		// Older aggregates cannot identify which Codex calls were affected,
		// and previously poisoned Claude "<synthetic>" entries must rescan.
		if st == nil || c.Version != cacheVersion && st.Engine == "codex" || hasSyntheticClaudeModel(st) {
			delete(c.Files, path)
			dirty = true
			continue
		}
		st.Path = path
	}
	if dirty {
		// The header or evicted entries need rewriting even if remaining cursors are reusable.
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
	return c.Files
}

func hasSyntheticClaudeModel(st *fileState) bool {
	if st == nil || st.Engine != "claude" {
		return false
	}
	if st.Model == "<synthetic>" || st.Claude != nil && st.Claude.Model == "<synthetic>" {
		return true
	}
	for _, b := range st.Buckets {
		if b.Model == "<synthetic>" {
			return true
		}
	}
	for _, e := range st.Errors {
		if e.Model == "<synthetic>" {
			return true
		}
	}
	return false
}

func (s *Service) saveCache(files map[string]*fileState, tz string) error {
	if s.saveCacheHook != nil {
		s.saveCacheHook()
	}
	dir := filepath.Dir(s.statePath)
	if err := paths.PrivateDir(dir); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if err := writeCacheFile(f, tz, files); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), s.statePath)
}

// sameCut reports whether two zones cut the same local days over the index's
// retention window (plus a day either side): equal UTC offsets at every
// quarter hour. Aliases such as PRC and Asia/Shanghai, or UTC and Etc/UTC,
// are the same cut; a zone change only rebuilds when days really move.
func sameCut(a, b *time.Location, now time.Time) bool {
	if a == b {
		return true
	}
	end := now.Add(48 * time.Hour)
	for t := now.AddDate(0, 0, -(historyDays + 1)).Truncate(15 * time.Minute); t.Before(end); t = t.Add(15 * time.Minute) {
		_, oa := t.In(a).Zone()
		_, ob := t.In(b).Zone()
		if oa != ob {
			return false
		}
	}
	return true
}

func prefixHash(path string, n int64) (string, error) {
	if n <= 0 {
		return "", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return providers.TranscriptCheckpoint(f, n)
}

func dedupeStrings(list []string) []string {
	seen := map[string]bool{}
	out := list[:0]
	for _, s := range list {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
