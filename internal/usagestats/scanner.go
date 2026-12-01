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
	"slices"
	"sort"
	"strings"
	"sync"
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

	started bool
	cancel  context.CancelFunc
	done    chan struct{}
	wake    chan struct{}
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
	svc := &Service{
		opts:       opts,
		statePath:  opts.StateFile,
		configPath: opts.ConfigFile,
		loc:        opts.Location,
		tz:         opts.Timezone,
		now:        opts.Now,
		writeEvery: opts.CacheWriteInterval,
		files:      map[string]*fileState{},
		wake:       make(chan struct{}, 1),
		titles:     newTitleCache(opts.StateFile, opts.AgentTitle, opts.ScrubTitle),
	}
	return svc, nil
}

// scanGeneration binds one scan pass's completion signal to its own result.
type scanGeneration struct {
	done chan struct{}
	err  error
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
	gen := &scanGeneration{done: make(chan struct{})}
	s.scanRun, s.scanning = gen, true
	return gen, true
}

func (s *Service) finishScanRun(gen *scanGeneration, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	gen.err = err
	s.scanRun = nil
	if err != nil {
		s.scanning = false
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
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.scanning = true
	ctx, s.cancel = context.WithCancel(ctx)
	s.done = make(chan struct{})
	done := s.done
	s.mu.Unlock()
	go s.loop(ctx, done)
}

// Close stops the background scanner, waits for a scan in progress and flushes
// the cache once.
func (s *Service) Close() {
	s.mu.Lock()
	cancel, done := s.cancel, s.done
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	_ = s.Flush()
}

func (s *Service) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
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
	if gen, owner := s.beginScanRun(scanUI); owner {
		_ = s.runScan(ctx, gen)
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
	s.mu.Lock()
	if !s.dirty || !s.loaded {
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

// maybeSave writes a dirty cache at most once per interval.
func (s *Service) maybeSave() {
	s.mu.Lock()
	if !s.dirty || !s.loaded {
		s.mu.Unlock()
		return
	}
	if !s.lastCacheSave.IsZero() && time.Since(s.lastCacheSave) < s.writeEvery {
		s.mu.Unlock()
		return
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
	}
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
	counts := make(map[string]int)
	var scanErr error
	for _, home := range homes {
		if err := ctx.Err(); err != nil {
			scanErr = err
			break
		}
		for _, path := range listTranscripts(home.Engine, home.Path) {
			if err := ctx.Err(); err != nil {
				scanErr = err
				break
			}
			counts[homeKey(home)]++
			info, err := os.Stat(path)
			if err != nil {
				warnings = append(warnings, filepath.Base(path)+"："+err.Error())
				continue
			}
			if info.IsDir() {
				continue
			}
			it := scanItem{home: home, path: path, info: info, prev: prev[path]}
			it.action = classify(path, it.prev, info, startLocal)
			items = append(items, it)
		}
	}
	if scanErr != nil {
		return false, scanErr
	}

	// Owners are rebuilt from files whose stored contribution is still valid,
	// in the same deterministic order the old event-level aggregation used.
	// A new/reset file never steals an identity already owned by an existing
	// file, so an incremental fork cannot silently double count.
	owners := make(map[uint64]string)
	errorOwners := make(map[uint64]string)
	for _, it := range items {
		if it.prev == nil || (it.action != actionKeep && it.action != actionAppend) {
			continue
		}
		for _, id := range it.prev.IDs {
			if id.Day < cutoffDay {
				continue
			}
			if _, ok := owners[id.Hash]; !ok {
				owners[id.Hash] = it.path
			}
		}
		for _, e := range it.prev.Errors {
			if e.Key == "" || dayNumber(e.At, loc) < cutoffDay {
				continue
			}
			h := messageHash(e.Key)
			if _, ok := errorOwners[h]; !ok {
				errorOwners[h] = it.path
			}
		}
	}

	next := make(map[string]*fileState, len(items))
	changedAny := !fromCache
	for _, it := range items {
		st, changed, err := s.applyItem(it, owners, errorOwners, cutoffDay, todayDay, loc)
		if err != nil {
			warnings = append(warnings, filepath.Base(it.path)+"："+err.Error())
		}
		next[it.path] = st
		changedAny = changedAny || changed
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
	s.mu.Unlock()

	s.maybeSave()
	return true, nil
}

func (s *Service) applyItem(it scanItem, owners, errorOwners map[uint64]string, cutoffDay, todayDay uint32, loc *time.Location) (*fileState, bool, error) {
	info := it.info
	if it.action == actionExpired {
		st := &fileState{Path: it.path, Engine: it.home.Engine, Home: it.home.Path, Label: it.home.Label,
			Offset: info.Size(), Size: info.Size(), MTime: info.ModTime()}
		// Keep a small prefix hash so a later metadata-only touch does not
		// force a full read of an expired multi-gigabyte transcript. An
		// expired file with the same size and mtime keeps the stored hash:
		// rehashing ~1000 untouched old transcripts on every scan was most of
		// a warm scan's reads (US-14).
		if p := it.prev; p != nil && p.Head != "" && p.Size == info.Size() && p.Offset == info.Size() && p.MTime.Equal(info.ModTime()) {
			st.Head = p.Head
		} else {
			st.Head, _ = prefixHash(it.path, min64(info.Size(), headBytes))
		}
		changed := it.prev == nil || it.prev.Offset != info.Size() || len(it.prev.Buckets) > 0 || len(it.prev.IDs) > 0 || len(it.prev.Errors) > 0
		return st, changed, nil
	}
	st := &fileState{Path: it.path, Engine: it.home.Engine, Home: it.home.Path, Label: it.home.Label}
	if it.prev != nil {
		*st = *it.prev
		st.Path, st.Engine, st.Home, st.Label = it.path, it.home.Engine, it.home.Path, it.home.Label
	}
	changed := it.action == actionReset

	if it.action == actionReset {
		st.Offset, st.Size, st.MTime, st.Head = 0, 0, time.Time{}, ""
		st.Model, st.CWD, st.Buckets, st.IDs = "", "", nil, nil
		st.Errors = nil
		st.Codex, st.Claude = nil, nil
	} else {
		if pruneBuckets(st, cutoffDay) {
			changed = true
		}
		if pruneIDs(st, cutoffDay) {
			changed = true
		}
		if pruneUpstreamErrors(st, cutoffDay, loc) {
			changed = true
		}
	}
	if it.action == actionKeep {
		if !st.MTime.Equal(info.ModTime()) || st.Size != info.Size() {
			changed = true
		}
		st.Size, st.MTime = info.Size(), info.ModTime()
		return st, changed, nil
	}

	prevOffset := st.Offset
	reset := false
	scanner := providers.NewUsageScanner(st.Engine, it.path, st.Offset, st.Model, st.CWD)
	if st.Codex != nil {
		scanner.ResumeCodexTotal(*st.Codex, true)
	}
	if st.Claude != nil {
		scanner.ResumeClaudeMessage(*st.Claude)
	}
	records, readErr := scanner.Read()
	if errors.Is(readErr, providers.ErrNativeUsageReset) {
		reset = true
		// A file replaced between stat and read: drop this file's old
		// ownership and rebuild its contribution from the beginning.
		for _, id := range st.IDs {
			if owners[id.Hash] == it.path {
				delete(owners, id.Hash)
			}
		}
		for _, e := range st.Errors {
			h := messageHash(e.Key)
			if errorOwners[h] == it.path {
				delete(errorOwners, h)
			}
		}
		st.Offset, st.Model, st.CWD, st.Head = 0, "", "", ""
		st.Buckets, st.IDs, st.Errors, st.Codex, st.Claude = nil, nil, nil, nil, nil
		scanner = providers.NewUsageScanner(st.Engine, it.path, 0, "", "")
		records, readErr = scanner.Read()
		changed = true
	}
	upstreamErrors := scanner.UpstreamErrors()
	if len(records) > 0 || len(upstreamErrors) > 0 {
		changed = true
	}
	st.Offset, st.Model, st.CWD = scanner.Offset(), scanner.Model(), scanner.CWD()
	if total, ok := scanner.CodexTotal(); ok {
		t := total
		st.Codex = &t
	} else {
		st.Codex = nil
	}
	if m, ok := scanner.ClaudeMessage(); ok {
		st.Claude = &m
	} else {
		st.Claude = nil
	}
	st.Size, st.MTime = info.Size(), info.ModTime()
	if !(it.action == actionAppend && !reset && st.Head != "" && prevOffset >= headBytes) {
		st.Head, _ = prefixHash(it.path, min64(st.Offset, headBytes))
	}

	if len(records) > 0 {
		buckets := bucketMap(st.Buckets)
		// st.IDs may share its backing array with the published previous
		// state; copy before appending so a reader never sees a write.
		st.IDs = slices.Clone(st.IDs)
		for _, r := range records {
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
				if owners[messageHash(r.Key)] == it.path {
					addIncrease(buckets, day, r.Model, r.CWD, r)
				}
				continue
			}
			if r.Key != "" {
				h := messageHash(r.Key)
				if _, ok := owners[h]; ok {
					// One native message is counted once, even when a fork or
					// resume copied it into another transcript.
					continue
				}
				owners[h] = it.path
				st.IDs = append(st.IDs, fileID{Day: day, Hash: h})
			}
			addBucket(buckets, day, r.Model, r.CWD, r)
		}
		st.Buckets = bucketSlice(buckets)
	}
	if len(upstreamErrors) > 0 {
		// Like IDs, the cached errors may share their backing array with the
		// published state; copy before appending.
		st.Errors = slices.Clone(st.Errors)
		for _, e := range upstreamErrors {
			at := e.At
			if at.IsZero() {
				at = info.ModTime()
			}
			day := dayNumber(at, loc)
			if day < cutoffDay || day > todayDay {
				continue
			}
			if e.Key != "" {
				h := messageHash(e.Key)
				if _, ok := errorOwners[h]; ok {
					continue
				}
				errorOwners[h] = it.path
			}
			st.Errors = append(st.Errors, UpstreamError{At: at, Kind: e.Kind, Model: e.Model, Key: e.Key})
		}
	}
	return st, changed, readErr
}

func classify(path string, prev *fileState, info os.FileInfo, startLocal time.Time) fileAction {
	if info.ModTime().Before(startLocal) {
		// The file's last write predates the retention window, so it cannot
		// hold a current event. Record stat only; never read 18 GB of old
		// transcripts on every start.
		return actionExpired
	}
	if prev == nil {
		return actionReset
	}
	switch {
	case info.Size() < prev.Offset:
		return actionReset
	case info.Size() == prev.Offset:
		if info.ModTime().Equal(prev.MTime) || prefixMatches(path, prev) {
			return actionKeep
		}
		return actionReset
	case prev.Offset < headBytes:
		// Small transcripts are cheap to reread; this also catches a
		// replacement that kept its length.
		return actionReset
	default:
		if head, err := prefixHash(path, headBytes); err == nil && prev.Head != "" && head != prev.Head {
			return actionReset
		}
		return actionAppend
	}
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

func pruneBuckets(st *fileState, cutoffDay uint32) bool {
	old := st.Buckets
	first := -1
	for i, b := range old {
		if b.Day < cutoffDay {
			first = i
			break
		}
	}
	if first < 0 {
		return false
	}
	kept := make([]aggregate, 0, len(old)-1)
	kept = append(kept, old[:first]...)
	for _, b := range old[first:] {
		if b.Day >= cutoffDay {
			kept = append(kept, b)
		}
	}
	st.Buckets = kept
	return true
}

func pruneIDs(st *fileState, cutoffDay uint32) bool {
	old := st.IDs
	first := -1
	for i, id := range old {
		if id.Day < cutoffDay {
			first = i
			break
		}
	}
	if first < 0 {
		return false
	}
	kept := make([]fileID, 0, len(old)-1)
	kept = append(kept, old[:first]...)
	for _, id := range old[first:] {
		if id.Day >= cutoffDay {
			kept = append(kept, id)
		}
	}
	st.IDs = kept
	return true
}

func pruneUpstreamErrors(st *fileState, cutoffDay uint32, loc *time.Location) bool {
	kept := make([]UpstreamError, 0, len(st.Errors))
	for _, e := range st.Errors {
		if dayNumber(e.At, loc) >= cutoffDay {
			kept = append(kept, e)
		}
	}
	changed := len(kept) != len(st.Errors)
	st.Errors = kept
	return changed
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
	// A killed saveCache leaves a .usage-* temp next to the cache. No other
	// process writes it, so remove leftovers before reading.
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
	dir := filepath.Dir(s.statePath)
	if err := paths.PrivateDir(dir); err != nil {
		return err
	}
	b, err := json.Marshal(cacheFile{Version: cacheVersion, TZ: tz, Files: files})
	if err != nil {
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
	if _, err := f.Write(append(b, '\n')); err != nil {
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
	b := make([]byte, n)
	readN, err := io.ReadFull(f, b)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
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
