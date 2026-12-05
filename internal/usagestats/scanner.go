package usagestats

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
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

	mu sync.RWMutex
	// loc and tz are the current day-cutting zone; tzGen counts changes so a
	// scan that ran in the previous zone is never published.
	loc           *time.Location
	tz            string
	tzGen         int
	files         map[string]*fileState
	loaded        bool
	scanning      bool
	lastScan      time.Time
	lastDuration  time.Duration
	warnings      []string
	coverage      Coverage
	homeSet       map[string]Home // by path, from the last scan
	dirty         bool
	lastCacheSave time.Time

	// Persistent deduplication tables reused across consecutive warm scans when
	// cutoffDay and tzGen match and no previously owned transcript was reset/deleted.
	cachedOwners      map[uint64]string
	cachedErrorOwners map[uint64]string
	ownersCutoff      uint32
	ownersTZGen       int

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
	s.cachedOwners, s.cachedErrorOwners = nil, nil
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
	prevOwners, prevErrOwners := s.cachedOwners, s.cachedErrorOwners
	prevCutoff, prevTZGen := s.ownersCutoff, s.ownersTZGen
	s.cachedOwners, s.cachedErrorOwners = nil, nil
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
	counts := make(map[string]int)
	var scanErr error
	for _, home := range homes {
		if err := ctx.Err(); err != nil {
			scanErr = err
			break
		}
		entries, werr := listTranscriptEntries(ctx, home.Engine, home.Path)
		if werr != nil {
			scanErr = werr
			break
		}
		for _, ent := range entries {
			if err := ctx.Err(); err != nil {
				scanErr = err
				break
			}
			path := ent.path
			counts[homeKey(home)]++
			info := ent.info
			var err error
			if info == nil {
				info, err = os.Stat(path)
				if err != nil {
					warnings = append(warnings, filepath.Base(path)+"："+err.Error())
					continue
				}
			}
			if info.IsDir() {
				continue
			}
			it := scanItem{home: home, path: path, info: info, prev: prev[path]}
			if action, ok := classifyFast(it.prev, info, startLocal); ok {
				it.action = action
			} else {
				needClassify = append(needClassify, len(items))
			}
			items = append(items, it)
		}
	}
	if scanErr != nil {
		return false, scanErr
	}

	workers := scanWorkerCount()
	if len(needClassify) > 0 {
		if len(needClassify) <= 1 || workers <= 1 {
			for _, idx := range needClassify {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				items[idx].action = classifySlow(items[idx].path, items[idx].prev, items[idx].info)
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
						items[idx].action = classifySlow(items[idx].path, items[idx].prev, items[idx].info)
					}
				}()
			}
			wg.Wait()
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
	}

	// Dedupe ownership maps are materialized lazily only when a read item
	// actually processes keyed/delta records, keyed errors, or a mid-read reset.
	// Reuse the previous scan's maps in O(1) when cutoffDay and tzGen match and
	// every previously owned transcript survived as keep/append.
	dedupe := scanDedupe{items: items, cutoffDay: cutoffDay, loc: loc}
	if fromCache && prevCutoff == cutoffDay && prevTZGen == gen && (prevOwners != nil || prevErrOwners != nil) {
		keptIDFiles, keptErrFiles := 0, 0
		resetID, resetErr := false, false
		for i := range items {
			it := &items[i]
			if it.prev == nil {
				continue
			}
			kept := it.action == actionKeep || it.action == actionAppend
			if len(it.prev.IDs) > 0 {
				if kept {
					keptIDFiles++
				} else {
					resetID = true
				}
			}
			if len(it.prev.Errors) > 0 {
				if kept {
					keptErrFiles++
				} else {
					resetErr = true
				}
			}
		}
		prevIDFiles, prevErrFiles := 0, 0
		for _, pst := range prev {
			if pst == nil {
				continue
			}
			if len(pst.IDs) > 0 {
				prevIDFiles++
			}
			if len(pst.Errors) > 0 {
				prevErrFiles++
			}
		}
		if !resetID && keptIDFiles == prevIDFiles && prevOwners != nil {
			dedupe.owners = prevOwners
		}
		if !resetErr && keptErrFiles == prevErrFiles && prevErrOwners != nil {
			dedupe.errorOwners = prevErrOwners
		}
	}

	var ioIndices []int
	for i := range items {
		if itemNeedsRead(items[i]) {
			ioIndices = append(ioIndices, i)
		}
	}

	next := make(map[string]*fileState, len(items))
	changedAny := !fromCache
	if len(ioIndices) <= 1 || workers <= 1 {
		for i := range items {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			var res scanReadResult
			if itemNeedsRead(items[i]) {
				res = readItem(items[i])
			}
			st, changed, err := mergeItem(items[i], res, &dedupe, cutoffDay, todayDay, loc)
			if err != nil {
				warnings = append(warnings, filepath.Base(items[i].path)+"："+err.Error())
			}
			next[items[i].path] = st
			changedAny = changedAny || changed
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
					done <- readDone{idx: idx, res: readItem(items[idx])}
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
				st, changed, err := mergeItem(it, res, &dedupe, cutoffDay, todayDay, loc)
				if err != nil {
					warnings = append(warnings, filepath.Base(it.path)+"："+err.Error())
				}
				next[it.path] = st
				changedAny = changedAny || changed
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
	if len(next) != len(prev) {
		changedAny = true
	}

	sources := make([]Source, 0, len(homes))
	for _, home := range homes {
		sources = append(sources, Source{Home: home.Path, Engine: home.Engine, Label: home.Label, Files: counts[homeKey(home)]})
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
	s.homeSet = make(map[string]Home, len(homes))
	for _, h := range homes {
		s.homeSet[h.Path] = h
	}
	s.lastScan = s.now()
	s.lastDuration = time.Since(begin)
	s.dirty = s.dirty || changedAny
	s.cachedOwners = dedupe.owners
	s.cachedErrorOwners = dedupe.errorOwners
	s.ownersCutoff = cutoffDay
	s.ownersTZGen = gen
	s.mu.Unlock()

	s.maybeSave()
	return true, nil
}

func scanWorkerCount() int {
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		return 1
	}
	if n > 8 {
		return 8
	}
	return n
}

type scanDedupe struct {
	items       []scanItem
	cutoffDay   uint32
	loc         *time.Location
	owners      map[uint64]string
	errorOwners map[uint64]string
}

func (d *scanDedupe) getOwners() map[uint64]string {
	if d.owners != nil {
		return d.owners
	}
	capHint := 0
	for i := range d.items {
		it := &d.items[i]
		if it.prev == nil || (it.action != actionKeep && it.action != actionAppend) {
			continue
		}
		for _, id := range it.prev.IDs {
			if id.Day >= d.cutoffDay {
				capHint++
			}
		}
	}
	owners := make(map[uint64]string, capHint)
	for i := range d.items {
		it := &d.items[i]
		if it.prev == nil || (it.action != actionKeep && it.action != actionAppend) {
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

func (d *scanDedupe) getErrorOwners() map[uint64]string {
	if d.errorOwners != nil {
		return d.errorOwners
	}
	capHint := 0
	for i := range d.items {
		it := &d.items[i]
		if it.prev == nil || (it.action != actionKeep && it.action != actionAppend) {
			continue
		}
		for _, e := range it.prev.Errors {
			if e.Key != "" && dayNumber(e.At, d.loc) >= d.cutoffDay {
				capHint++
			}
		}
	}
	errorOwners := make(map[uint64]string, capHint)
	for i := range d.items {
		it := &d.items[i]
		if it.prev == nil || (it.action != actionKeep && it.action != actionAppend) {
			continue
		}
		for _, e := range it.prev.Errors {
			if e.Key == "" || dayNumber(e.At, d.loc) < d.cutoffDay {
				continue
			}
			h := messageHash(e.Key)
			if _, ok := errorOwners[h]; !ok {
				errorOwners[h] = it.path
			}
		}
	}
	d.errorOwners = errorOwners
	return errorOwners
}

type scanReadResult struct {
	records        []providers.NativeUsage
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
}

func expiredKeepsHead(prev *fileState, info os.FileInfo) bool {
	return prev != nil &&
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
		p.Home == it.home.Path &&
		p.Label == it.home.Label &&
		(it.info.Size() > 0 || p.Head == "") &&
		p.Model == "" &&
		p.CWD == "" &&
		len(p.Buckets) == 0 &&
		len(p.IDs) == 0 &&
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

func readItem(it scanItem) scanReadResult {
	if it.action == actionExpired {
		head, _ := prefixHash(it.path, min64(it.info.Size(), headBytes))
		return scanReadResult{head: head, hasHead: true}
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
	records, readErr := scanner.Read()
	if errors.Is(readErr, providers.ErrNativeUsageReset) {
		reset = true
		scanner = providers.NewUsageScanner(it.home.Engine, it.path, 0, "", "")
		records, readErr = scanner.Read()
	}
	var res scanReadResult
	res.records = records
	res.upstreamErrors = scanner.UpstreamErrors()
	res.offset = scanner.Offset()
	res.model = scanner.Model()
	res.cwd = scanner.CWD()
	if total, ok := scanner.CodexTotal(); ok {
		t := total
		res.codex = &t
	}
	if m, ok := scanner.ClaudeMessage(); ok {
		cm := m
		res.claude = &cm
	}
	res.reset = reset
	res.readErr = readErr
	if !(it.action == actionAppend && !reset && prevHead != "" && prevOffset >= headBytes) {
		res.head, _ = prefixHash(it.path, min64(res.offset, headBytes))
		res.hasHead = true
	}
	return res
}

func mergeItem(it scanItem, res scanReadResult, dedupe *scanDedupe, cutoffDay, todayDay uint32, loc *time.Location) (*fileState, bool, error) {
	info := it.info
	if it.action == actionExpired {
		if canReuseExpired(it) {
			return it.prev, false, nil
		}
		st := &fileState{
			Path: it.path, Engine: it.home.Engine, Home: it.home.Path, Label: it.home.Label,
			Offset: info.Size(), Size: info.Size(), MTime: info.ModTime(),
		}
		if res.hasHead {
			st.Head = res.head
		} else if expiredKeepsHead(it.prev, info) && info.Size() > 0 {
			st.Head = it.prev.Head
		}
		changed := it.prev == nil || it.prev.Offset != info.Size() || len(it.prev.Buckets) > 0 || len(it.prev.IDs) > 0 || len(it.prev.Errors) > 0
		return st, changed, nil
	}
	if it.action == actionKeep {
		p := it.prev
		buckets, bChanged := pruneBuckets(p.Buckets, cutoffDay)
		ids, iChanged := pruneIDs(p.IDs, cutoffDay)
		errs, eChanged := pruneUpstreamErrors(p.Errors, cutoffDay, loc)
		changed := bChanged || iChanged || eChanged || !p.MTime.Equal(info.ModTime()) || p.Size != info.Size()
		if !changed && p.Path == it.path && p.Engine == it.home.Engine && p.Home == it.home.Path && p.Label == it.home.Label {
			return p, false, nil
		}
		st := &fileState{}
		*st = *p
		st.Path, st.Engine, st.Home, st.Label = it.path, it.home.Engine, it.home.Path, it.home.Label
		st.Buckets, st.IDs, st.Errors = buckets, ids, errs
		st.Size, st.MTime = info.Size(), info.ModTime()
		return st, changed, nil
	}

	st := &fileState{Path: it.path, Engine: it.home.Engine, Home: it.home.Path, Label: it.home.Label}
	changed := it.action == actionReset
	idsPruned := false
	errorsPruned := false
	if it.action == actionAppend && it.prev != nil {
		*st = *it.prev
		st.Path, st.Engine, st.Home, st.Label = it.path, it.home.Engine, it.home.Path, it.home.Label
		var c bool
		if st.Buckets, c = pruneBuckets(st.Buckets, cutoffDay); c {
			changed = true
		}
		if st.IDs, idsPruned = pruneIDs(st.IDs, cutoffDay); idsPruned {
			changed = true
		}
		if st.Errors, errorsPruned = pruneUpstreamErrors(st.Errors, cutoffDay, loc); errorsPruned {
			changed = true
		}
	}
	if res.reset {
		// A file replaced between stat and read: drop this file's old
		// ownership and rebuild its contribution from the beginning.
		if len(st.IDs) > 0 {
			owners := dedupe.getOwners()
			for _, id := range st.IDs {
				if owners[id.Hash] == it.path {
					delete(owners, id.Hash)
				}
			}
		}
		if len(st.Errors) > 0 {
			errorOwners := dedupe.getErrorOwners()
			for _, e := range st.Errors {
				if e.Key == "" {
					continue
				}
				h := messageHash(e.Key)
				if errorOwners[h] == it.path {
					delete(errorOwners, h)
				}
			}
		}
		st.Offset, st.Model, st.CWD, st.Head = 0, "", "", ""
		st.Buckets, st.IDs, st.Errors, st.Codex, st.Claude = nil, nil, nil, nil, nil
		changed = true
	}
	if len(res.records) > 0 || len(res.upstreamErrors) > 0 {
		changed = true
	}
	st.Offset, st.Model, st.CWD = res.offset, res.model, res.cwd
	st.Codex, st.Claude = res.codex, res.claude
	st.Size, st.MTime = info.Size(), info.ModTime()
	if res.hasHead {
		st.Head = res.head
	}

	if len(res.records) > 0 {
		buckets := bucketMap(st.Buckets)
		idsCloned := it.action == actionReset || res.reset || idsPruned
		for _, r := range res.records {
			at := r.At
			if at.IsZero() {
				at = info.ModTime()
			}
			day := dayNumber(at, loc)
			if day < cutoffDay || day > todayDay {
				continue
			}
			if r.Delta {
				// A later line of a message: only the transcript that counted
				// the message adds the increase, to the message's bucket and
				// without a new request.
				owners := dedupe.getOwners()
				if owners[messageHash(r.Key)] == it.path {
					addIncrease(buckets, day, r.Model, r.CWD, r)
				}
				continue
			}
			if r.Key != "" {
				owners := dedupe.getOwners()
				h := messageHash(r.Key)
				if _, ok := owners[h]; ok {
					// One native message is counted once, even when a fork or
					// resume copied it into another transcript.
					continue
				}
				owners[h] = it.path
				if !idsCloned {
					// st.IDs may share its backing array with the published previous
					// state; copy once before appending so a reader never sees a write.
					st.IDs = slices.Clone(st.IDs)
					idsCloned = true
				}
				st.IDs = append(st.IDs, fileID{Day: day, Hash: h})
			}
			addBucket(buckets, day, r.Model, r.CWD, r)
		}
		st.Buckets = bucketSlice(buckets)
	}
	if len(res.upstreamErrors) > 0 {
		errorsCloned := it.action == actionReset || res.reset || errorsPruned
		for _, e := range res.upstreamErrors {
			at := e.At
			if at.IsZero() {
				at = info.ModTime()
			}
			day := dayNumber(at, loc)
			if day < cutoffDay || day > todayDay {
				continue
			}
			if e.Key != "" {
				errorOwners := dedupe.getErrorOwners()
				h := messageHash(e.Key)
				if _, ok := errorOwners[h]; ok {
					continue
				}
				errorOwners[h] = it.path
			}
			if !errorsCloned {
				// Like IDs, the cached errors may share their backing array with the
				// published state; copy once before appending.
				st.Errors = slices.Clone(st.Errors)
				errorsCloned = true
			}
			st.Errors = append(st.Errors, UpstreamError{At: at, Kind: e.Kind, Model: e.Model, Key: e.Key})
		}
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
	if prev == nil {
		return actionReset, true
	}
	switch {
	case info.Size() < prev.Offset:
		return actionReset, true
	case info.Size() == prev.Offset:
		if info.ModTime().Equal(prev.MTime) {
			return actionKeep, true
		}
		if prev.Head == "" {
			return actionReset, true
		}
		return 0, false
	case prev.Offset < headBytes:
		// Small transcripts are cheap to reread; this also catches a
		// replacement that kept its length.
		return actionReset, true
	default:
		if prev.Head == "" {
			return actionAppend, true
		}
		return 0, false
	}
}

func classifySlow(path string, prev *fileState, info os.FileInfo) fileAction {
	if info.Size() == prev.Offset {
		if prefixMatches(path, prev) {
			return actionKeep
		}
		return actionReset
	}
	if head, err := prefixHash(path, headBytes); err == nil && prev.Head != "" && head != prev.Head {
		return actionReset
	}
	return actionAppend
}

func classify(path string, prev *fileState, info os.FileInfo, startLocal time.Time) fileAction {
	if action, ok := classifyFast(prev, info, startLocal); ok {
		return action
	}
	return classifySlow(path, prev, info)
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

func addBucket(m map[aggregateKey]aggregateValue, day uint32, model, cwd string, r providers.NativeUsage) {
	key := aggregateKey{day: day, model: model, cwd: cwd}
	v := m[key]
	v.input += r.Input
	v.output += r.Output
	v.cacheRead += r.CacheRead
	v.cacheWrite += r.CacheWrite
	v.requests++
	m[key] = v
}

// addIncrease adds a split message's later counters to its bucket; the
// message's request was counted with its first line.
func addIncrease(m map[aggregateKey]aggregateValue, day uint32, model, cwd string, r providers.NativeUsage) {
	key := aggregateKey{day: day, model: model, cwd: cwd}
	v := m[key]
	v.input += r.Input
	v.output += r.Output
	v.cacheRead += r.CacheRead
	v.cacheWrite += r.CacheWrite
	m[key] = v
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

func homeKey(h Home) string { return h.Engine + "\x00" + h.Path }

// loadCache reads the index cut in zone loc (named tz). An index cut in a
// zone with other offsets, or written by another scanner version, is dropped
// whole so the next scan rebuilds both accounting and upstream errors.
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
	if c.Version != cacheVersion {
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
	for path, st := range c.Files {
		if st == nil {
			delete(c.Files, path)
			continue
		}
		st.Path = path
	}
	return c.Files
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
	var buf [headBytes]byte
	var b []byte
	if n <= headBytes {
		b = buf[:n]
	} else {
		b = make([]byte, n)
	}
	readN := 0
	for readN < len(b) {
		m, rerr := f.Read(b[readN:])
		readN += m
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return "", rerr
		}
		if m == 0 {
			break
		}
	}
	sum := sha256.Sum256(b[:readN])
	return hex.EncodeToString(sum[:]), nil
}

func prefixMatches(path string, st *fileState) bool {
	if st.Head == "" {
		return false
	}
	head, err := prefixHash(path, min64(st.Offset, headBytes))
	return err == nil && head == st.Head
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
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
