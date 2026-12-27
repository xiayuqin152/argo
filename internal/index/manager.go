package index

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"time"
	"unsafe"

	"loom/internal/perfmode"
)

// Options configures a Manager. Zero values select the defaults.
type Options struct {
	// CacheDir holds one subdirectory per root. Default:
	// $XDG_CACHE_HOME/loom/index, or ~/.cache/loom/index.
	CacheDir string
	// Workers bounds the files examined concurrently across all roots.
	// Default: max(2, NumCPU/4).
	Workers int
	// MaxFiles bounds the files indexed per root. Default: 200000.
	MaxFiles int
	// MaxFileSize skips larger files. Default: 1 MiB.
	MaxFileSize int64
	// SaveDelay batches persistence after incremental updates. Default: 15s.
	SaveDelay time.Duration
	// HeadCheckInterval throttles the git HEAD check done by Ensure.
	// Default: 2s.
	HeadCheckInterval time.Duration
	// IdleTimeout releases unused roots while keeping their disk caches.
	// Default: 24 hours. Status and background git events do not extend it.
	IdleTimeout time.Duration
	// Include names git-ignored directories whose files are indexed anyway
	// (WF-12, generated code such as kitex_gen): see LoadInclude. Default
	// none.
	Include []string
	// MaxGenerated bounds the files indexed from Include per root.
	// Default: 20000.
	MaxGenerated int
}

// DefaultCacheDir returns $XDG_CACHE_HOME/loom/index (or ~/.cache/loom/index).
func DefaultCacheDir() (string, error) {
	base := os.Getenv("XDG_CACHE_HOME")
	if base == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(h, ".cache")
	}
	if !filepath.IsAbs(base) {
		return "", errors.New("XDG_CACHE_HOME must be an absolute path")
	}
	return filepath.Join(base, "loom", "index"), nil
}

// Manager owns the indexes of many roots. All methods are safe for
// concurrent use. Roots are absolute, cleaned directory paths; the caller
// is responsible for checking that a root belongs to the workspace.
type Manager struct {
	cfg       *config
	saveDelay time.Duration
	headEvery time.Duration
	idleAfter time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	roots  map[string]*rootRunner
	closed bool
}

// rootRunner serialises the work of one root on its own goroutine.
type rootRunner struct {
	idx    *rootIndex
	cancel context.CancelFunc
	wake   chan struct{}
	exited chan struct{}
	// Guarded by Manager.mu; retirement includes the final disk save.
	lastUsed   time.Time
	retired    chan struct{}
	releaseErr error

	mu        sync.Mutex
	loaded    bool // cache load attempted
	refresh   bool // full re-listing pending
	headCheck bool // background git HEAD fingerprint check pending
	paths     map[string]struct{}
	running   bool
	waiters   chan struct{} // all Wait calls for this busy period
	saveTimer *time.Timer
	saves     sync.WaitGroup
	head      string // git HEAD fingerprint at the last full sync
	headAt    time.Time
}

// NewManager creates a Manager. It starts no work until Ensure.
func NewManager(opts Options) (*Manager, error) {
	if opts.CacheDir == "" {
		d, err := DefaultCacheDir()
		if err != nil {
			return nil, err
		}
		opts.CacheDir = d
	}
	if !filepath.IsAbs(opts.CacheDir) {
		return nil, errors.New("index cache dir must be absolute")
	}
	if opts.Workers <= 0 {
		opts.Workers = max(2, runtime.NumCPU()/4)
	}
	if opts.MaxFiles <= 0 {
		opts.MaxFiles = 200000
	}
	if opts.MaxFileSize <= 0 {
		opts.MaxFileSize = 1 << 20
	}
	if opts.SaveDelay <= 0 {
		opts.SaveDelay = 15 * time.Second
	}
	if opts.HeadCheckInterval <= 0 {
		opts.HeadCheckInterval = 2 * time.Second
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = perfmode.Pick(24*time.Hour, 30*time.Minute)
	}
	if opts.MaxGenerated <= 0 {
		opts.MaxGenerated = 20000
	}
	if err := checkInclude(opts.Include); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg: &config{
			cacheDir:    filepath.Clean(opts.CacheDir),
			maxFiles:    opts.MaxFiles,
			maxFileSize: opts.MaxFileSize,
			workers:     opts.Workers,
			tokens:      make(chan struct{}, opts.Workers),
			include:     slices.Clone(opts.Include),
			maxGen:      opts.MaxGenerated,
		},
		saveDelay: opts.SaveDelay,
		headEvery: opts.HeadCheckInterval,
		idleAfter: opts.IdleTimeout,
		ctx:       ctx,
		cancel:    cancel,
		roots:     map[string]*rootRunner{},
	}
	m.cfg.reuse = m.mainSnapshot
	m.wg.Add(1)
	go m.sweepIdle()
	return m, nil
}

var errClosed = errors.New("index manager is closed")

func checkRoot(root string) error {
	if !filepath.IsAbs(root) || filepath.Clean(root) != root {
		return fmt.Errorf("index root %q must be an absolute clean path", root)
	}
	return nil
}

// Ensure starts indexing root in the background if it is not indexed yet:
// the cached index is loaded (queries can use it at once) and then compared
// with the current file list. For a root already known it schedules a
// background check of git HEAD (branch switch) at most every
// HeadCheckInterval. If a Release is in progress, Ensure waits for its save.
func (m *Manager) Ensure(root string) error {
	return m.EnsureContext(context.Background(), root)
}

// EnsureContext lets callers stop waiting for retirement without canceling
// work shared with other users of this root.
func (m *Manager) EnsureContext(ctx context.Context, root string) error {
	_, err := m.ensure(ctx, root)
	return err
}

func (m *Manager) ensure(ctx context.Context, root string) (*snapshot, error) {
	r, started, err := m.runnerContext(ctx, root, true)
	if err != nil {
		return nil, err
	}
	snap, refresh := r.idx.currentSnapshot()
	if refresh {
		r.enqueue(nil)
	}
	if started || refresh {
		return snap, nil
	}
	r.mu.Lock()
	check := r.loaded && !r.running && !r.refresh && !r.headCheck && time.Since(r.headAt) >= m.headEvery
	if check {
		r.headAt = time.Now()
		r.headCheck = true
	}
	r.mu.Unlock()
	if check {
		r.signal()
	}
	return snap, nil
}

func (m *Manager) runner(root string, create bool) (*rootRunner, error) {
	r, _, err := m.runnerContext(context.Background(), root, create)
	return r, err
}

// The bool reports a newly started runner. Its first full sync already
// includes this request, even if it has taken the work before we return.
func (m *Manager) runnerContext(ctx context.Context, root string, create bool) (*rootRunner, bool, error) {
	if err := checkRoot(root); err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	for r := m.roots[root]; r != nil && r.retired != nil && !m.closed; r = m.roots[root] {
		done := r.retired
		m.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
		m.mu.Lock()
	}
	defer m.mu.Unlock()
	if m.closed {
		return nil, false, errClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if r := m.roots[root]; r != nil || !create {
		if r != nil && create {
			r.lastUsed = time.Now()
		}
		return r, false, nil
	}
	runnerCtx, cancel := context.WithCancel(m.ctx)
	r := &rootRunner{
		idx:      newRootIndex(root, m.cfg),
		cancel:   cancel,
		wake:     make(chan struct{}, 1),
		exited:   make(chan struct{}),
		refresh:  true,
		lastUsed: time.Now(),
	}
	m.roots[root] = r
	m.wg.Add(1)
	go m.loop(runnerCtx, r)
	r.signal()
	return r, true, nil
}

func (r *rootRunner) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Update re-examines the given paths (files or directories, absolute or
// root-relative) of root in the background: changed files are re-extracted,
// deleted ones dropped, new ones added when the listing rules accept them.
// Calls are coalesced. It starts the root's index if needed.
func (m *Manager) Update(root string, paths []string) error {
	r, started, err := m.runnerContext(context.Background(), root, true)
	if err != nil || started || len(paths) == 0 {
		return err
	}
	r.enqueue(paths)
	return nil
}

// Small roots can absorb a typical burst. For large roots, keep the
// incremental plan until the backlog exceeds the size of a full listing.
const minPendingPaths = 4096

func (r *rootRunner) enqueue(paths []string) {
	r.mu.Lock()
	if len(paths) == 0 {
		r.refresh = true
	} else if !r.refresh {
		limit := max(minPendingPaths, len(r.idx.snap.Load().files))
		if r.paths == nil {
			r.paths = make(map[string]struct{}, min(len(paths), limit))
		}
		for _, p := range paths {
			r.paths[p] = struct{}{}
			if len(r.paths) > limit {
				r.refresh = true
				break
			}
		}
	}
	if r.refresh {
		r.paths = nil
	}
	r.mu.Unlock()
	r.signal()
}

// Refresh re-lists all files of root in the background (after a branch
// switch, or to pick up changes made while nothing was watching).
func (m *Manager) Refresh(root string) error {
	r, started, err := m.runnerContext(context.Background(), root, true)
	if err != nil || started {
		return err
	}
	r.enqueue(nil)
	return nil
}

func (m *Manager) loop(ctx context.Context, r *rootRunner) {
	defer m.wg.Done()
	defer close(r.exited)
	// Reconcile a failed batch on the next request. A stale wake alone
	// must leave the runner idle and the previous snapshot in StateError.
	failed := false
	for {
		select {
		case <-ctx.Done():
			r.setIdle()
			return
		case <-r.wake:
		}
		checkedHead := false
		for ctx.Err() == nil {
			r.mu.Lock()
			if checkedHead {
				r.headAt = time.Now()
				checkedHead = false
			}
			needLoad := !r.loaded
			refresh, headCheck, prevHead, paths := r.refresh, r.headCheck, r.head, r.paths
			r.refresh, r.headCheck, r.paths = false, false, nil
			if !needLoad && !refresh && !headCheck && len(paths) == 0 {
				r.running = false
				r.notifyLocked()
				r.mu.Unlock()
				break
			}
			r.running = true
			r.mu.Unlock()

			if needLoad {
				_, err := r.idx.load()
				r.mu.Lock()
				r.loaded = true
				r.mu.Unlock()
				if err != nil {
					r.idx.setState(StateError, err)
				}
				refresh = true
			}
			refresh = refresh || failed
			var head string
			if refresh || headCheck {
				head = gitHeadFingerprint(r.idx.root)
				refresh = refresh || head != prevHead
				checkedHead = !refresh
			}
			var list []string
			if !refresh {
				if len(paths) == 0 {
					continue
				}
				list = make([]string, 0, len(paths))
				for p := range paths {
					list = append(list, p)
				}
			}
			if err := r.idx.sync(ctx, list); err != nil {
				if !failed {
					// Let the next Ensure retry immediately. Further checks
					// respect HeadCheckInterval while the error persists.
					r.mu.Lock()
					r.headAt = time.Time{}
					r.mu.Unlock()
					checkedHead = false
				}
				failed = true
				continue
			}
			failed = false
			if refresh {
				r.mu.Lock()
				r.head, r.headAt = head, time.Now()
				r.mu.Unlock()
				_ = r.idx.save(false) // a failed save only costs a rebuild later
			} else {
				m.scheduleSave(r)
			}
		}
	}
}

func (m *Manager) scheduleSave(r *rootRunner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.saveTimer != nil {
		return
	}
	r.saves.Add(1)
	r.saveTimer = time.AfterFunc(m.saveDelay, func() {
		defer r.saves.Done()
		r.mu.Lock()
		r.saveTimer = nil
		r.mu.Unlock()
		_ = r.idx.save(false)
	})
}

func (r *rootRunner) setIdle() {
	r.mu.Lock()
	r.running = false
	r.notifyLocked()
	r.mu.Unlock()
}

func (r *rootRunner) notifyLocked() {
	if r.waiters != nil {
		close(r.waiters)
		r.waiters = nil
	}
}

// Wait blocks until the given roots have no queued or running work, or ctx
// ends. Unknown roots are ignored.
func (m *Manager) Wait(ctx context.Context, roots ...string) error {
	for _, root := range roots {
		r, _, err := m.runnerContext(ctx, root, false)
		if err != nil {
			return err
		}
		if r == nil {
			continue
		}
		for {
			r.mu.Lock()
			if !r.running && r.loaded && !r.refresh && !r.headCheck && len(r.paths) == 0 {
				r.mu.Unlock()
				break
			}
			if r.waiters == nil {
				r.waiters = make(chan struct{})
			}
			w := r.waiters
			r.mu.Unlock()
			select {
			case <-w:
			case <-r.exited:
				return errClosed
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	return nil
}

// Release stops indexing root and drops it from memory after saving it; the
// cache stays on disk for the next Ensure.
func (m *Manager) Release(root string) error {
	if err := checkRoot(root); err != nil {
		return err
	}
	return m.release(root, time.Time{})
}

func (m *Manager) stop(r *rootRunner) error {
	r.cancel()
	<-r.exited
	r.mu.Lock()
	if r.saveTimer != nil {
		if r.saveTimer.Stop() {
			r.saves.Done()
		}
		r.saveTimer = nil
	}
	r.mu.Unlock()
	r.saves.Wait()
	return r.idx.save(true)
}

// Close cancels all indexing, saves unsaved indexes and releases all roots.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	roots := make([]string, 0, len(m.roots))
	for root := range m.roots {
		roots = append(roots, root)
	}
	m.mu.Unlock()
	m.cancel()
	var errs []error
	if len(roots) == 1 {
		if err := m.release(roots[0], time.Time{}); err != nil {
			errs = []error{err}
		}
	} else if len(roots) > 1 {
		errs = make([]error, len(roots))
		sem := make(chan struct{}, min(len(roots), max(4, m.cfg.workers)))
		var wg sync.WaitGroup
		for i, root := range roots {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, root string) {
				defer wg.Done()
				defer func() { <-sem }()
				errs[i] = m.release(root, time.Time{})
			}(i, root)
		}
		wg.Wait()
	}
	m.wg.Wait()
	return errors.Join(errs...)
}

// Status reports the given roots; unknown roots are reported as idle.
func (m *Manager) Status(roots []string) []Status {
	out := make([]Status, 0, len(roots))
	for _, root := range roots {
		r, err := m.runner(root, false)
		if err != nil || r == nil {
			out = append(out, Status{Root: root, State: StateIdle})
			continue
		}
		st := r.idx.status()
		r.mu.Lock()
		if !r.loaded || r.refresh || len(r.paths) > 0 {
			st.State = StateIndexing
		}
		r.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// Stats is the aggregate size of every index this Manager currently has in
// memory. Roots, Files and Symbols are exact counts. EstimatedBytes is a
// formula estimate over the index entries; it does not deduplicate symbol
// slices that main and a worktree can share, and it does not count Go
// allocator, map/slice growth or string-header overhead. It is neither a
// real memory reading nor a bound, and the index shares loomd's heap, so
// /proc cannot attribute an RSS to it either.
type Stats struct {
	Roots          int    `json:"roots"`
	Files          int    `json:"files"`
	Symbols        int    `json:"symbols"`
	EstimatedBytes uint64 `json:"estimatedBytes"`
}

// Count file records and symbol slots, plus path and symbol text.
// Shared symbol slices are counted once per root.
const (
	fileEstimateBytes   = uint64(unsafe.Sizeof(fileData{}))
	symbolEstimateBytes = 64 // entry + its slice slot
)

// Stats sums the precomputed metadata of each immutable root snapshot in
// O(Roots), never walking per-file or per-symbol slices and never blocking
// indexing.
func (m *Manager) Stats() Stats {
	m.mu.Lock()
	runners := make([]*rootRunner, 0, len(m.roots))
	for _, r := range m.roots {
		runners = append(runners, r)
	}
	m.mu.Unlock()
	var st Stats
	for _, r := range runners {
		snap := r.idx.snap.Load()
		if snap == nil {
			continue
		}
		st.Roots++
		st.Files += len(snap.files)
		st.Symbols += snap.symbols
		st.EstimatedBytes += snap.estBytes
	}
	return st
}

// snapshots ensures every root and returns their current snapshots.
func (m *Manager) snapshots(ctx context.Context, roots []string) ([]rootSnap, error) {
	snaps := make([]rootSnap, 0, len(roots))
	for _, root := range roots {
		snap, err := m.ensure(ctx, root)
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, rootSnap{root: root, snap: snap})
	}
	return snaps, nil
}

// Symbols fuzzy-searches the symbols of roots (Cmd+T) and returns at most
// limit matches, best first. Roots not indexed yet start indexing and
// contribute what they already have (possibly nothing).
func (m *Manager) Symbols(ctx context.Context, query string, roots []string, limit int) ([]Match, error) {
	return m.SymbolsResolved(ctx, query, roots, limit, nil)
}

// ResolvePath returns the physical path of an eligible indexed file, or
// "" to skip it. Symbol search may call it concurrently across files.
type ResolvePath func(root, path string) string

type resolveFile func(root string, f *fileData) string

// A save can arrive before its watch event. Validate the version that
// supplied these locations and queue just the changed file for reindexing.
func (m *Manager) checkedFiles(resolve ResolvePath) resolveFile {
	if resolve == nil {
		return nil
	}
	return func(root string, f *fileData) string {
		path := filepath.Join(root, filepath.FromSlash(f.path))
		real := resolve(root, path)
		if real == "" {
			return ""
		}
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			return ""
		}
		if versionOf(st) != f.fileVersion {
			m.Invalidate(root, f.path)
			return ""
		}
		return real
	}
}

// SymbolsResolved counts only distinct, eligible matches toward limit.
func (m *Manager) SymbolsResolved(ctx context.Context, query string, roots []string, limit int, resolve ResolvePath) ([]Match, error) {
	snaps, err := m.snapshots(ctx, roots)
	if err != nil {
		return nil, err
	}
	return searchSymbols(ctx, snaps, query, limit, m.checkedFiles(resolve))
}

// Definition returns definition candidates for the identifier at the
// 1-based line and UTF-16 column of the file at path, whose current
// (possibly unsaved) text is content. A matching Go import, receiver type
// or C++ qualifier takes precedence over proximity. Otherwise prefer the
// same file, directory, then root, breaking ties by language family and
// definitions before declarations. The cursor's own declaration is dropped
// when other candidates exist. The caller reads the preview line itself.
func (m *Manager) Definition(ctx context.Context, path string, content []byte, line, column int, roots []string) ([]Match, error) {
	return m.DefinitionResolved(ctx, path, content, line, column, roots, MaxDefinitions, nil)
}

// DefinitionResolved considers only eligible alternatives before dropping
// the cursor's declaration. The current buffer need not exist on disk.
func (m *Manager) DefinitionResolved(ctx context.Context, path string, content []byte, line, column int, roots []string, limit int, resolve ResolvePath) ([]Match, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("path %q must be absolute", path)
	}
	snaps, err := m.snapshots(ctx, roots)
	if err != nil {
		return nil, err
	}
	return findDefinitions(ctx, snaps, filepath.Clean(path), content, line, column, limit, m.checkedFiles(resolve))
}

// Outline returns the symbols of one file from its current content, in
// source order, without using any index.
func Outline(path string, content []byte) []Symbol {
	return Extract(path, content)
}
