// Package watch watches the roots that clients currently look at, with one
// fsnotify instance for the whole process (the dev machine allows only 128
// inotify instances per user, shared with every other tool).
//
// Context subscriptions retain the three most recently used closed scopes.
// Git HEAD/index/ref changes go to OnGit and to subscriptions naming the
// root. Debounced file batches go to OnFiles while the root is retained.
package watch

import (
	"context"
	"errors"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"loom/internal/gitx"
)

// Event is pushed to subscribers: {type: "git", root}. Context subscriptions
// also receive {type: "watch", root} when watch coverage changes; file
// subscriptions (SubscribeFiles) receive {type: "files", root} once per
// FileDebounce batch of working-tree changes. Every subscription receives
// {type: "worktrees", root: <git common dir>} when a repository given to
// WatchWorktrees gains or loses a linked worktree.
type Event struct {
	Type string `json:"type"`
	Root string `json:"root"`
}

// Debounce intervals: a batch is delivered this long after its first event.
var (
	FileDebounce = 100 * time.Millisecond
	GitDebounce  = 300 * time.Millisecond
)

// MaxWatches bounds the directories the hub watches over all roots.
var MaxWatches = 100000

// Hub owns the process's only fsnotify watcher.
type Hub struct {
	// OnFiles receives changed paths (absolute, under root as subscribed).
	// After an event overflow the batch includes the root itself for a full refresh.
	// OnGit is told that root's HEAD or index changed. Both run on their own
	// goroutine and may be nil. Set them before the first Subscribe.
	OnFiles func(root string, paths []string)
	OnGit   func(root string)
	// OnStatusGap invalidates stale Git reads before Subscribe returns.
	// It runs outside the hub lock, only for roots without continuous coverage.
	OnStatusGap func(roots []string)
	// IncludeIgnored selects Git-ignored directories still needed by the
	// index, using slash-separated paths relative to the checkout.
	IncludeIgnored func(string) bool
	// OnWorktrees is told that the linked worktree list of a git common
	// directory given to WatchWorktrees changed (own goroutine, may be nil).
	OnWorktrees func(common string)

	mu          sync.Mutex
	fsMu        sync.Mutex // serializes h.fs.Add/Remove outside h.mu (lock order: fsMu -> h.mu)
	fs          *fsnotify.Watcher
	roots       map[string]*root               // by path as subscribed
	dirs        map[string]map[*root]bool      // watched directory → roots owning it
	dirChildren map[string]map[string]struct{} // parent directory → watched child directories in dirs
	gitDirs     map[string]map[*root]bool      // watched git directory → roots
	wt          map[string]*wtWatch            // worktree list watches by common directory
	wtDirs      map[string]*wtWatch            // their watched directory → watch
	fileDirs    map[string]*fileDir            // target direct parent → watch entry
	fileWatched map[string]map[*fileDir]bool   // actually watched dir (target or ancestor) → entries using it
	fileTimers  map[*fileWatch]*time.Timer     // pending or running WatchFiles callbacks
	subs        map[*Sub]struct{}
	recent      []*Sub // closed context subscriptions, most recently used first
	sequence    uint64
	closed      bool
	ctx         context.Context
	cancel      context.CancelFunc
	workers     sync.WaitGroup

	// A slow Git check in one retained root must not block every other
	// checkout. Each root has at most one worker, only while it has work.
	dirSlots chan struct{}
}

type root struct {
	dirQ            map[string]bool // deduplicated directory jobs; nil while idle
	ctx             context.Context
	cancel          context.CancelFunc
	identity        rootIdentity
	boundaryChanged bool
	nested          map[string]bool // known .git entries → opaque to the parent checkout
	path            string          // as subscribed
	real            string          // symlinks resolved
	refs            int
	gitDir          string
	commonDir       string
	gitRefTargets   map[string]map[string]bool
	truncated       bool
	quotaExhausted  bool
	watchErr        string
	gitErr          string
	dirs            map[string]struct{}        // directories owned by this root in h.dirs
	ignored         map[string]map[string]bool // watched parent → skipped child → ignored by Git
	gitSkips        int                        // skipped directories still visible to Git
	ignoreRev       uint64                     // Git index or .gitignore changed
	ruleScopes      map[string]bool            // changed rule directories; "" denotes the Git index
	gitDirs         map[string]struct{}        // directories owned by this root in h.gitDirs
	ready           chan struct{}              // closed once the initial watches are in place

	files             map[string]struct{} // pending changed paths (resolved)
	fileSubs          int                 // live file subscriptions naming this root
	catchUp           sync.Once           // first context after full watch activation
	caughtUp          bool                // initial refresh has been scheduled
	invalidating      int                 // status invalidations running outside the lock
	fileTimer         *time.Timer
	gitTimer          *time.Timer
	gitTimerFiring    bool
	gitRefreshing     bool
	gitRefreshPending bool
	gitRefreshDone    chan struct{}
}

// Sub is one subscription. When C fills, pending refreshes coalesce by
// event type and root until the reader catches up.
type Sub struct {
	C     <-chan Event
	c     chan Event
	hub   *Hub
	roots map[string]*root
	// closed is guarded by hub.mu together with registration/removal. One
	// mutex owns the whole lifecycle: Sub.Close and Hub.Close can never hold
	// different primitives while waiting for each other.
	closed   bool
	released chan struct{} // ready waiters stop when even the retained scope is dropped
	// Only a full channel needs a sender. While it is blocked, keep one
	// outstanding refresh per (kind, root), including worktree commons.
	pending map[Event]struct{}
	stop    chan struct{}
	keep    bool
	files   bool // also receives {type:"files"} events
	// paths, when set, receives the changed paths of each file batch
	// (SubscribePaths).
	paths func(root string, paths []string)
	used  uint64
}

// NewHub returns a hub; the fsnotify instance is created on first use.
func NewHub() *Hub {
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{
		roots:       map[string]*root{},
		dirs:        map[string]map[*root]bool{},
		dirChildren: map[string]map[string]struct{}{},
		gitDirs:     map[string]map[*root]bool{},
		wt:          map[string]*wtWatch{},
		wtDirs:      map[string]*wtWatch{},
		fileDirs:    map[string]*fileDir{},
		fileWatched: map[string]map[*fileDir]bool{},
		fileTimers:  map[*fileWatch]*time.Timer{},
		subs:        map[*Sub]struct{}{},
		ctx:         ctx,
		cancel:      cancel,
		dirSlots:    make(chan struct{}, 2),
	}
}

var errClosed = errors.New("watch hub is closed")

// Subscribe starts watching roots (absolute directories) that are not
// watched yet. Setting up a new root's watches runs in the background.
func (h *Hub) Subscribe(roots []string) (*Sub, error) {
	return h.subscribe(roots, false, false, nil)
}

// SubscribeFiles is Subscribe that also delivers {type:"files", root} when
// files under a root change (the review view's refresh). It shares the
// hub's single fsnotify instance and the roots' existing watches.
func (h *Hub) SubscribeFiles(roots []string) (*Sub, error) {
	return h.subscribe(roots, false, true, nil)
}

// SubscribePaths is SubscribeFiles for a reader that needs to know which
// files changed (the live output rate tails the transcripts written): fn
// receives the changed paths, as subscribed, once per FileDebounce batch on
// the batch's goroutine. It shares the hub's single fsnotify instance. C
// still delivers the events and may be left unread.
func (h *Hub) SubscribePaths(roots []string, fn func(root string, paths []string)) (*Sub, error) {
	return h.subscribe(roots, false, true, fn)
}

func (h *Hub) subscribe(roots []string, keep, files bool, paths func(string, []string)) (*Sub, error) {
	// Probe outside the hub lock, without running Git.
	ids := make(map[string]rootIdentity, len(roots))
	for _, path := range roots {
		p := filepath.Clean(path)
		if _, seen := ids[p]; !seen {
			ids[p] = identify(p)
		}
	}
	var toRemove, gaps []string
	var invalidating []*root
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, errClosed
	}
	if err := h.ensureFSLocked(); err != nil {
		h.mu.Unlock()
		return nil, err
	}
	c := make(chan Event, 64)
	h.sequence++
	s := &Sub{C: c, c: c, hub: h, roots: map[string]*root{}, keep: keep, files: files, paths: paths, used: h.sequence}
	for p, id := range ids {
		r := h.bindLocked(p, id, &toRemove)
		r.refs++
		if files {
			r.fileSubs++
		}
		s.roots[p] = r
		// Check coverage while taking the reference. Activation can finish
		// before OnStatusGap, so keep the old cache off limits until then.
		if h.OnStatusGap != nil && !s.continuouslyCoveredLocked(r) {
			r.invalidating++
			invalidating = append(invalidating, r)
			gaps = append(gaps, p)
		}
	}
	h.subs[s] = struct{}{}
	// File-only readers share watches without taking ownership of a
	// context's place in the recent list.
	if keep {
		for other := range h.subs {
			if other.keep && sameScope(s, other) {
				other.used = s.used
			}
		}
		h.forgetRecentLocked(s, &toRemove)
	}
	h.mu.Unlock()
	if len(gaps) > 0 {
		h.OnStatusGap(gaps)
		h.mu.Lock()
		for _, r := range invalidating {
			r.invalidating--
		}
		h.mu.Unlock()
	}
	h.removeWatches(toRemove)
	return s, nil
}

// ContinuouslyCovered reports whether the subscription can keep previous
// status reads, including in-flight ones.
func (s *Sub) ContinuouslyCovered(path string) bool {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	r := s.roots[filepath.Clean(path)]
	return r != nil && s.hub.activeLocked(r) && s.continuouslyCoveredLocked(r)
}

func (s *Sub) continuouslyCoveredLocked(r *root) bool {
	// File readers can share Git coverage without an initial index refresh.
	if s.files {
		return r.coversGitStatusLocked()
	}
	return r.caughtUp && r.statusCurrentLocked()
}

// Git stamps miss unstaged edits and info/exclude changes. A visible
// directory without a watch can also change without triggering a batch.
func (r *root) statusCurrentLocked() bool {
	return r.gitSkips == 0 && r.fileTimer == nil && r.gitTimer == nil && !r.gitRefreshing && r.invalidating == 0 && r.coveredLocked()
}

// CatchUp schedules one refresh per fully watched root, shared by overlapping
// contexts in the order they become ready. Gaps require a refresh every time.
// It returns true for a warm root that only needs its idle index resumed.
// Wait for just this root. The callback runs outside the hub lock.
func (s *Sub) CatchUp(ctx context.Context, path string, refresh func()) bool {
	path = filepath.Clean(path)
	s.checkNested(ctx, path)
	r, covered := s.readyRoot(ctx, path)
	if r == nil {
		return false
	}
	if !covered {
		refresh()
		return false
	}
	warm := true
	r.catchUp.Do(func() {
		warm = false
		refresh()
		s.hub.mu.Lock()
		r.caughtUp = true
		s.hub.mu.Unlock()
	})
	return warm
}

// A rebind cancels the old activation. Follow the new generation while
// this subscription still owns the root, including its time in the LRU.
func (s *Sub) readyRoot(ctx context.Context, path string) (*root, bool) {
	h := s.hub
	h.mu.Lock()
	defer h.mu.Unlock()
	for ctx.Err() == nil {
		r := s.roots[path]
		if r == nil || !h.activeLocked(r) {
			break
		}
		select {
		case <-r.ready:
			return r, r.coveredLocked()
		default:
		}
		if s.released == nil {
			s.released = make(chan struct{})
		}
		h.mu.Unlock()
		select {
		case <-r.ready:
		case <-r.ctx.Done():
		case <-s.released:
		case <-ctx.Done():
		}
		h.mu.Lock()
	}
	return nil, false
}

func (r *root) coveredLocked() bool {
	if _, ownsRoot := r.dirs[r.real]; !ownsRoot || r.boundaryChanged || r.truncated || r.gitErr != "" {
		return false
	}
	select {
	case <-r.ready:
		return true
	default:
		return false
	}
}

// Ready waits until the initial watches of the subscription's roots are in
// place (tests, and callers that must not miss a change).
func (s *Sub) Ready(ctx context.Context) error {
	s.hub.mu.Lock()
	paths := slices.Collect(maps.Keys(s.roots))
	s.hub.mu.Unlock()
	for _, path := range paths {
		s.readyRoot(ctx, path)
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	return nil
}

// Close ends the subscription; roots no other subscription names are no
// longer watched. C is closed. A second Close, or a Close racing Hub.Close,
// is a no-op.
func (s *Sub) Close() {
	h := s.hub
	var toRemove []string
	h.mu.Lock()
	if s.closed {
		h.mu.Unlock()
		return
	}
	s.closeLocked()
	delete(h.subs, s)
	h.closeSubLocked(s, &toRemove)
	h.mu.Unlock()
	h.removeWatches(toRemove)
}

// All work is registered under mu before Close can start waiting.
func (h *Hub) goLocked(fn func()) {
	h.workers.Add(1)
	go func() {
		defer h.workers.Done()
		fn()
	}()
}

func (h *Hub) afterLocked(delay time.Duration, fn func()) *time.Timer {
	h.workers.Add(1)
	return time.AfterFunc(delay, func() {
		defer h.workers.Done()
		fn()
	})
}

func (h *Hub) stopTimerLocked(timer *time.Timer) {
	if timer != nil && timer.Stop() {
		h.workers.Done()
	}
}

// Close cancels the hub, stops the watcher and waits for outstanding work.
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.workers.Wait()
		return nil
	}
	h.closed = true
	for s := range h.subs {
		if s.closed {
			continue
		}
		s.closeLocked()
	}
	h.subs = map[*Sub]struct{}{}
	for _, r := range h.roots {
		h.stopRootLocked(r)
	}
	h.roots = map[string]*root{}
	for _, w := range h.wt {
		h.stopTimerLocked(w.timer)
	}
	for _, timer := range h.fileTimers {
		h.stopTimerLocked(timer)
	}
	h.fileDirs, h.fileWatched, h.fileTimers = nil, nil, nil
	h.dirs = map[string]map[*root]bool{}
	h.dirChildren = map[string]map[string]struct{}{}
	h.gitDirs = map[string]map[*root]bool{}
	h.wt = map[string]*wtWatch{}
	h.wtDirs = map[string]*wtWatch{}
	h.recent = nil
	w := h.fs
	h.mu.Unlock()
	h.cancel()
	var err error
	if w != nil {
		err = w.Close()
	}
	h.workers.Wait()
	return err
}

// Watched reports how many directories are watched (tests).
func (h *Hub) Watched() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.watchedLocked()
}

// Watching reports whether root has a live subscription and its git watches
// are in place. Recursive working-tree coverage may still be truncated.
func (h *Hub) Watching(root string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.roots[filepath.Clean(root)]
	if r == nil || r.gitDir == "" {
		return false
	}
	select {
	case <-r.ready:
		return true
	default:
		return false // activation still in progress: events may not be owned yet
	}
}

// CoversGitStatus checks both kinds of watches under the same lock. A Git
// metadata watch alone misses unstaged edits under unwatched directories.
func (h *Hub) CoversGitStatus(path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	r := h.roots[filepath.Clean(path)]
	return r != nil && r.coversGitStatusLocked()
}

func (r *root) coversGitStatusLocked() bool {
	_, ownsGit := r.gitDirs[r.gitDir]
	return ownsGit && r.statusCurrentLocked()
}

func (h *Hub) stopRootLocked(r *root) {
	if r.cancel != nil {
		r.cancel()
	}
	h.stopTimerLocked(r.fileTimer)
	h.stopTimerLocked(r.gitTimer)
	r.dirQ, r.ruleScopes, r.files = nil, nil, nil
}

// activeLocked reports whether r is still the watched root of its path.
func (h *Hub) activeLocked(r *root) bool {
	return !h.closed && h.roots[r.path] == r
}

func (h *Hub) releaseLocked(r *root, toRemove *[]string) {
	if h.roots[r.path] == r {
		delete(h.roots, r.path)
	}
	// The active checkout took over HEAD notifications from the registration
	// watch. Hand them back on both last close and checkout replacement.
	if w := h.wtDirs[r.gitDir]; r.gitTimer != nil && w != nil && w.admins[r.gitDir] {
		h.worktreesChangedLocked(w)
	}
	h.stopRootLocked(r)
	h.detachRootLocked(r, toRemove)
}

func (h *Hub) detachRootLocked(r *root, toRemove *[]string) {
	for dir := range r.dirs {
		h.unownLocked(false, dir, r, toRemove)
	}
	for dir := range r.gitDirs {
		h.unownLocked(true, dir, r, toRemove)
	}
	r.commonDir = ""
	r.gitRefTargets = nil
}

func (h *Hub) trackDirChildLocked(dir string) {
	parent := filepath.Dir(dir)
	if parent == dir {
		return
	}
	sub := h.dirChildren[parent]
	if sub == nil {
		sub = map[string]struct{}{}
		h.dirChildren[parent] = sub
	}
	sub[dir] = struct{}{}
}

func (h *Hub) untrackDirChildLocked(dir string) {
	parent := filepath.Dir(dir)
	if sub := h.dirChildren[parent]; sub != nil {
		delete(sub, dir)
		if len(sub) == 0 {
			delete(h.dirChildren, parent)
		}
	}
}

func (h *Hub) unownLocked(git bool, dir string, r *root, toRemove *[]string) {
	m := h.dirs
	if git {
		m = h.gitDirs
		delete(r.gitDirs, dir)
	} else {
		delete(r.dirs, dir)
		delete(r.nested, dir)
		r.dropSkipsLocked(dir)
	}
	owners := m[dir]
	delete(owners, r)
	if len(owners) == 0 {
		delete(m, dir)
		if h.dirs[dir] == nil {
			h.untrackDirChildLocked(dir)
		}
		if !h.sharedLocked(dir) && h.wtDirs[dir] == nil {
			*toRemove = append(*toRemove, dir)
		}
	}
}

func (r *root) dropSkipsLocked(dir string) {
	for _, ignored := range r.ignored[dir] {
		if !ignored {
			r.gitSkips--
		}
	}
	delete(r.ignored, dir)
}

// Keep the boundary watch, but relinquish the children of a new checkout.
func (h *Hub) markNestedLocked(r *root, dir string, remove *[]string) {
	r.nested[dir] = true
	r.dropSkipsLocked(dir)
	for child := range h.dirChildren[dir] {
		if h.dirs[child][r] {
			h.removeTreeLocked(child, r, remove)
		}
	}
}

// A removal on disk affects all owners. A Git rule change affects only
// the checkout whose rules changed, even when another root shares the path.
func (h *Hub) removeTreeLocked(dir string, owner *root, remove *[]string) {
	queue := []string{dir}
	for i := 0; i < len(queue); i++ {
		cur := queue[i]
		for child := range h.dirChildren[cur] {
			if owner == nil || h.dirs[child][owner] {
				queue = append(queue, child)
			}
		}
		for r := range h.dirs[cur] {
			if owner == nil || owner == r {
				h.unownLocked(false, cur, r, remove)
			}
		}
	}
}

// removeWatches releases unshared kernel watches and reattaches file readers
// whose parent was replaced. Recheck ownership under fsMu so delayed cleanup
// can't remove or invalidate a watch a concurrent subscription just installed.
func (h *Hub) removeWatches(dirs []string) {
	if len(dirs) == 0 {
		return
	}
	h.fsMu.Lock()
	defer h.fsMu.Unlock()
	for _, dir := range dirs {
		h.mu.Lock()
		if h.closed || h.fs == nil {
			h.mu.Unlock()
			return
		}
		if ds := h.fileWatched[dir]; len(ds) > 0 {
			var stale []*fileDir
			for d := range ds {
				if d.info == nil {
					stale = append(stale, d)
				}
			}
			if len(stale) > 0 {
				for _, d := range stale {
					if h.fileDirs[d.dir] != d {
						continue
					}
					if err := h.reattachFileDirLocked(d, ""); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
						log.Printf("watch: %v", err)
					}
				}
				shouldRemove := !h.sharedLocked(dir) && h.wtDirs[dir] == nil
				w := h.fs
				h.mu.Unlock()
				if shouldRemove {
					_ = w.Remove(dir)
				}
				continue
			}
		}
		shouldRemove := !h.sharedLocked(dir) && h.wtDirs[dir] == nil
		w := h.fs
		h.mu.Unlock()
		if shouldRemove {
			_ = w.Remove(dir) // fails harmlessly for directories already gone
		}
	}
}

func (h *Hub) attachOwnerLocked(git bool, dir string, r *root) {
	m := h.dirs
	if git {
		m = h.gitDirs
		if r.gitDirs == nil {
			r.gitDirs = map[string]struct{}{}
		}
		r.gitDirs[dir] = struct{}{}
	} else {
		if r.dirs == nil {
			r.dirs = map[string]struct{}{}
		}
		r.dirs[dir] = struct{}{}
	}
	if owners := m[dir]; owners != nil {
		owners[r] = true
		return
	}
	m[dir] = map[*root]bool{r: true}
	if !git {
		h.trackDirChildLocked(dir)
	}
}

func isWatchQuotaErr(err error) bool {
	return errors.Is(err, syscall.ENOSPC) ||
		errors.Is(err, syscall.EMFILE) ||
		errors.Is(err, syscall.ENFILE) ||
		errors.Is(err, syscall.ENOMEM)
}

func (r *root) canDescendLocked(parent string) bool {
	_, owned := r.dirs[parent]
	return owned && !r.nested[parent]
}

// own adds a watch on dir for r; false when the watch limit is reached or
// the hub stopped watching r. git selects h.gitDirs instead of h.dirs. Kernel
// fs.Add runs under fsMu outside h.mu so event handling and status reads never
// stall behind inotify syscalls.
func (h *Hub) own(git bool, dir string, r *root) bool {
	// A move or a new checkout can detach the parent while Add runs.
	var parent string
	if !git && dir != r.real {
		parent = filepath.Dir(dir)
	}
	eligible := func() bool {
		return h.activeLocked(r) && (parent == "" || r.canDescendLocked(parent))
	}
	h.mu.Lock()
	if !eligible() {
		h.mu.Unlock()
		return false
	}
	// A file-only watch may have followed an unwatched ancestor's move.
	// Verify its identity under fsMu before sharing it with a tree.
	shared := h.sharedLocked(dir) || h.wtDirs[dir] != nil
	if shared && h.fileWatched[dir] == nil {
		h.attachOwnerLocked(git, dir, r)
		h.mu.Unlock()
		return true
	}
	if !shared && h.atLimitLocked() {
		h.truncateQuotaLocked(r, "目录监听数量已达上限")
		h.mu.Unlock()
		return false
	}
	h.mu.Unlock()

	h.fsMu.Lock()
	defer h.fsMu.Unlock()

	h.mu.Lock()
	if !eligible() || h.fs == nil {
		h.mu.Unlock()
		return false
	}
	if h.fileWatched[dir] != nil {
		if err := h.verifyFileWatchLocked(dir); err != nil {
			h.mu.Unlock()
			if !errors.Is(err, os.ErrNotExist) {
				h.failRoot(r, err)
			}
			return false
		}
	}
	if h.sharedLocked(dir) || h.wtDirs[dir] != nil {
		h.attachOwnerLocked(git, dir, r)
		h.mu.Unlock()
		return true
	}
	if h.atLimitLocked() {
		h.truncateQuotaLocked(r, "目录监听数量已达上限")
		h.mu.Unlock()
		return false
	}
	w := h.fs
	h.mu.Unlock()

	if err := w.Add(dir); err != nil {
		if !errors.Is(err, fsnotify.ErrClosed) && !errors.Is(err, os.ErrNotExist) {
			log.Printf("watch %s: %v", dir, err)
			h.mu.Lock()
			if h.activeLocked(r) {
				if isWatchQuotaErr(err) {
					h.truncateQuotaLocked(r, err.Error())
				} else {
					h.truncateGapLocked(r, err.Error())
				}
			}
			h.mu.Unlock()
		}
		return false
	}

	h.mu.Lock()
	if !eligible() {
		shouldRemove := !h.closed && !h.sharedLocked(dir) && h.wtDirs[dir] == nil
		h.mu.Unlock()
		if shouldRemove {
			_ = w.Remove(dir)
		}
		return false
	}
	if !h.sharedLocked(dir) && h.wtDirs[dir] == nil && h.atLimitLocked() {
		h.truncateQuotaLocked(r, "目录监听数量已达上限")
		h.mu.Unlock()
		_ = w.Remove(dir)
		return false
	}
	h.attachOwnerLocked(git, dir, r)
	h.mu.Unlock()
	return true
}

// activate resolves the root, finds its git directory and watches its tree.
func (h *Hub) activate(r *root, rebound bool) {
	defer func() {
		close(r.ready)
		h.notify(r)
	}()
	real, err := filepath.EvalSymlinks(r.path)
	if err != nil {
		h.failRoot(r, err)
		return
	}
	var gitDir string
	var gitErr string
	if d, hasDotGit, err := gitx.RootGitDir(r.ctx, real); err != nil {
		if hasDotGit {
			gitErr = err.Error()
		}
	} else if hasDotGit {
		gitDir = gitx.RealPath(d)
	}
	h.mu.Lock()
	if !h.activeLocked(r) {
		h.mu.Unlock()
		return
	}
	r.real = real
	r.gitDir = gitDir
	if gitErr != "" {
		h.setGitErrLocked(r, gitErr)
	}
	h.mu.Unlock()
	if gitDir != "" {
		h.refreshGitWatches(r)
	}
	h.addTrees(r, []string{real}, false, false)
	if rebound && r.ctx.Err() == nil {
		if h.OnGit != nil {
			h.OnGit(r.path)
		}
		h.mu.Lock()
		if h.activeLocked(r) {
			h.broadcastLocked(r, "git")
		}
		h.mu.Unlock()
	}
}

func isCheckout(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

// Only these directories are always outside the index. In a checkout
// Git can legitimately list files inside a cache or virtual environment.
func skipName(name string) bool {
	return name == ".git" || name == "node_modules"
}

// Keep the existing plain-folder exclusions for large hidden caches.
// Other hidden directories may be used by path subscriptions.
func plainCache(name string) bool {
	switch name {
	case ".venv", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".tox", ".next", ".nuxt", ".turbo":
		return true
	}
	return false
}

// Install each parent watch before asking Git about its children. A rule
// change either finds a skipped directory in r.ignored or invalidates the
// in-flight query. The initial scan, moved subtrees and overflow use the
// same directory walk.
func (h *Hub) addTrees(r *root, dirs []string, reportExisting, recheck bool) {
	ctx := r.ctx
	h.mu.Lock()
	rev := r.ignoreRev
	if !reportExisting && !recheck && len(r.dirs) == 0 && len(r.ignored) == 0 {
		r.ruleScopes = nil
	}
	if recheck && r.ruleScopes[""] && len(r.nested) > 0 {
		// A directory can become a submodule. Drop its children before
		// check-ignore, which rejects any path inside a gitlink.
		boundaries := slices.Collect(maps.Keys(r.nested))
		h.mu.Unlock()
		scan, _ := h.checkBoundaries(r, boundaries, true, rev, reportExisting)
		dirs = append(dirs, scan...)
		h.mu.Lock()
		if rev != r.ignoreRev {
			h.enqueueDirsLocked(r, dirs...)
			h.mu.Unlock()
			return
		}
	}
	if reportExisting {
		dirs = slices.DeleteFunc(dirs, func(dir string) bool {
			return !r.canDescendLocked(filepath.Dir(dir))
		})
	}
	// Recheck existing watches in the same Git batch as new directories.
	// Only newly visible trees need a directory walk.
	fresh := len(dirs)
	if recheck {
		dirs = h.appendRuleDirsLocked(r, dirs)
	}
	h.mu.Unlock()
	if len(dirs) == 0 || ctx.Err() != nil {
		return
	}
	filterValidParents := func(dirs []string, fresh int) ([]string, int) {
		valid := gitx.NewWorktreeDirCheck(r.real)
		kept := dirs[:0]
		n := 0
		for i, dir := range dirs {
			rel, err := filepath.Rel(r.real, filepath.Dir(dir))
			if err == nil && valid(filepath.ToSlash(rel)) {
				kept = append(kept, dir)
				if i < fresh {
					n++
				}
			}
		}
		return kept, n
	}
	hasGit := r.gitDir != ""
	if hasGit && reportExisting {
		// A checkout can disappear while the subscription is retained.
		// Keep watching new directories as plain folders in that case.
		hasDotGit, _, _, err := gitx.InspectGitRoot(r.real)
		hasGit = hasDotGit && err == nil
		if hasGit {
			// A queued job below a replaced ancestor can make Git abort
			// check-ignore for the entire batch. Recheck again after Git.
			dirs, fresh = filterValidParents(dirs, fresh)
		}
	}
	var check *ignoreCheck
	var gitCtx context.Context
	if hasGit {
		var gitCancel context.CancelFunc
		gitCtx, gitCancel = context.WithTimeout(ctx, 20*time.Second)
		defer gitCancel()
	}
	resetCheck := func() bool {
		if check == nil {
			return true
		}
		err := check.close()
		check = nil
		if err != nil {
			h.failRoot(r, err)
			return false
		}
		return true
	}
	reconcileSync := func(pending []string, restoreAll bool) ([]string, int, bool) {
		if !resetCheck() {
			return nil, 0, false
		}
		for ctx.Err() == nil && (gitCtx == nil || gitCtx.Err() == nil) {
			h.mu.Lock()
			_, ownsRoot := r.dirs[r.real]
			if !h.activeLocked(r) || !ownsRoot {
				h.mu.Unlock()
				return nil, 0, false
			}
			if restoreAll {
				if r.ruleScopes == nil {
					r.ruleScopes = map[string]bool{}
				}
				r.ruleScopes[r.real] = true
				restoreAll = false
			}
			rev = r.ignoreRev
			var nested []string
			if hasGit && r.ruleScopes[""] && len(r.nested) > 0 {
				nested = slices.Collect(maps.Keys(r.nested))
			}
			h.mu.Unlock()

			var unnested []string
			if len(nested) > 0 {
				var stale bool
				unnested, stale = h.checkBoundaries(r, nested, true, rev, false)
				if stale {
					continue
				}
			}

			h.mu.Lock()
			_, ownsRoot = r.dirs[r.real]
			if !h.activeLocked(r) || !ownsRoot {
				h.mu.Unlock()
				return nil, 0, false
			}
			if rev != r.ignoreRev {
				pending = append(pending, unnested...)
				h.mu.Unlock()
				continue
			}
			nextDirs := make([]string, 0, len(pending)+len(unnested))
			seen := make(map[string]struct{}, len(pending)+len(unnested))
			for _, dir := range pending {
				if _, dup := seen[dir]; !dup && r.canDescendLocked(filepath.Dir(dir)) {
					seen[dir] = struct{}{}
					nextDirs = append(nextDirs, dir)
				}
			}
			for _, dir := range unnested {
				if _, dup := seen[dir]; !dup && r.canDescendLocked(filepath.Dir(dir)) {
					seen[dir] = struct{}{}
					nextDirs = append(nextDirs, dir)
				}
			}
			nextFresh := len(nextDirs)
			if len(r.ruleScopes) > 0 {
				for _, dir := range h.appendRuleDirsLocked(r, nil) {
					if _, dup := seen[dir]; !dup {
						seen[dir] = struct{}{}
						nextDirs = append(nextDirs, dir)
					}
				}
			}
			h.mu.Unlock()

			if hasGit && len(nextDirs) > 0 {
				nextDirs, nextFresh = filterValidParents(nextDirs, nextFresh)
			}
			return nextDirs, nextFresh, true
		}
		if ctx.Err() == nil && gitCtx != nil && gitCtx.Err() != nil {
			h.failRoot(r, gitCtx.Err())
		}
		return nil, 0, false
	}
	var existing []string
walk:
	for len(dirs) > 0 && ctx.Err() == nil {
		if hasGit && dirs[0] != r.real {
			if check == nil {
				var err error
				check, err = startIgnoreCheck(gitCtx, r)
				if err != nil {
					h.failRoot(r, err)
					break
				}
			}
			skipped, err := check.ignored(dirs)
			if err != nil {
				h.failRoot(r, err)
				break
			}
			visible, stale := h.filterIgnoredDirs(r, dirs, skipped, rev, fresh, reportExisting)
			if stale {
				if reportExisting {
					break walk
				}
				var ok bool
				dirs, fresh, ok = reconcileSync(dirs[:fresh:fresh], fresh < len(dirs))
				if !ok {
					break walk
				}
				continue walk
			}
			dirs = visible
		}
		// A directory or an ancestor can have become a symlink while
		// Git was answering. Recheck only the trees we're about to enter.
		valid := gitx.NewWorktreeDirCheck(r.real)
		var next, boundaries []string
		for _, dir := range dirs {
			if dir != r.real {
				rel, err := filepath.Rel(r.real, dir)
				name := filepath.Base(dir)
				if err != nil || skipName(name) || !hasGit && plainCache(name) || !valid(filepath.ToSlash(rel)) {
					continue
				}
			}
			if !h.own(false, dir, r) {
				h.mu.Lock()
				stop := !h.activeLocked(r) || r.quotaExhausted || h.atLimitLocked()
				h.mu.Unlock()
				if stop {
					break walk
				}
				continue
			}
			// Install the boundary watch before checking for .git so a
			// concurrent removal cannot leave this subtree invisible.
			if dir != r.real && isCheckout(dir) {
				h.mu.Lock()
				opaque, known := r.nested[dir]
				h.mu.Unlock()
				if !known {
					boundaries = append(boundaries, dir)
					continue
				}
				if opaque {
					continue
				}
			}
			if reportExisting {
				existing = append(existing, dir)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) {
					h.failRoot(r, err)
				}
				if isWatchQuotaErr(err) {
					break walk
				}
				continue
			}
			for _, e := range entries {
				if e.IsDir() {
					if e.Name() != ".git" {
						next = append(next, filepath.Join(dir, e.Name()))
					}
				} else if reportExisting && !skipName(e.Name()) {
					existing = append(existing, filepath.Join(dir, e.Name()))
				}
			}
		}
		if len(boundaries) > 0 {
			scan, stale := h.checkBoundaries(r, boundaries, hasGit, rev, reportExisting)
			if stale {
				if reportExisting {
					if len(next) > 0 {
						h.mu.Lock()
						h.enqueueDirsLocked(r, next...)
						h.mu.Unlock()
					}
					break walk
				}
				if !resetCheck() {
					break walk
				}
				for ctx.Err() == nil && (gitCtx == nil || gitCtx.Err() == nil) {
					h.mu.Lock()
					_, ownsRoot := r.dirs[r.real]
					if !h.activeLocked(r) || !ownsRoot {
						h.mu.Unlock()
						break walk
					}
					rev = r.ignoreRev
					kept := boundaries[:0]
					for _, dir := range boundaries {
						if h.dirs[dir][r] {
							kept = append(kept, dir)
						}
					}
					boundaries = kept
					h.mu.Unlock()
					if len(boundaries) == 0 {
						stale = false
						break
					}
					scan, stale = h.checkBoundaries(r, boundaries, hasGit, rev, false)
					if !stale {
						break
					}
				}
				if stale {
					if ctx.Err() == nil && gitCtx != nil && gitCtx.Err() != nil {
						h.failRoot(r, gitCtx.Err())
					}
					break walk
				}
				next = append(next, scan...)
				var ok bool
				dirs, fresh, ok = reconcileSync(next, false)
				if !ok {
					break walk
				}
				continue walk
			}
			next = append(next, scan...)
		}
		if len(next) == 0 && !reportExisting && hasGit {
			h.mu.Lock()
			_, ownsRoot := r.dirs[r.real]
			needReconcile := h.activeLocked(r) && ownsRoot && rev != r.ignoreRev && len(r.ruleScopes) > 0
			h.mu.Unlock()
			if needReconcile {
				var ok bool
				dirs, fresh, ok = reconcileSync(nil, false)
				if !ok {
					break walk
				}
				continue walk
			}
		}
		dirs, fresh = next, len(next)
	}
	_ = resetCheck()
	if len(existing) > 0 {
		h.mu.Lock()
		if h.activeLocked(r) {
			if h.OnFiles != nil || r.fileSubs > 0 {
				for _, p := range existing {
					h.fileChangedLocked(r, p)
				}
			}
			h.broadcastLocked(r, "watch")
		}
		h.mu.Unlock()
	}
}

func (h *Hub) enqueueDirsLocked(r *root, dirs ...string) {
	if len(dirs) == 0 || !h.activeLocked(r) {
		return
	}
	if r.dirQ == nil {
		r.dirQ = make(map[string]bool, len(dirs))
		h.goLocked(func() { h.dirWorker(r) })
	}
	for _, dir := range dirs {
		r.dirQ[dir] = true
	}
}

func (h *Hub) dirWorker(r *root) {
	// Wait for initial activation so dirWorker never races activate()'s
	// synchronous walk or steals r.ruleScopes while it is reconciling.
	if r.ready != nil {
		select {
		case <-r.ready:
		case <-r.ctx.Done():
			return
		}
	}
	for {
		select {
		case <-r.ctx.Done():
			return
		case h.dirSlots <- struct{}{}:
		}
		h.mu.Lock()
		batch := r.dirQ
		r.dirQ = map[string]bool{}
		h.mu.Unlock()
		if r.ctx.Err() == nil {
			h.processDirs(r, batch)
		}
		<-h.dirSlots
		h.mu.Lock()
		if len(r.dirQ) == 0 {
			r.dirQ = nil
			h.mu.Unlock()
			return
		}
		h.mu.Unlock()
	}
}

func (h *Hub) processDirs(r *root, batch map[string]bool) {
	if batch[r.real] {
		h.addTrees(r, []string{r.real}, false, false)
		h.mu.Lock()
		if h.activeLocked(r) {
			h.fileChangedLocked(r, r.real)
		}
		h.mu.Unlock()
		return
	}
	// Each walk covers the whole subtree, including child create events
	// from this batch. Sibling directories need no pairwise comparisons.
	top := make([]string, 0, len(batch))
nextDir:
	for dir := range batch {
		if dir == recheckRules {
			continue
		}
		for parent := filepath.Dir(dir); len(parent) > len(r.real); parent = filepath.Dir(parent) {
			if batch[parent] {
				continue nextDir
			}
		}
		top = append(top, dir)
	}
	h.addTrees(r, top, true, batch[recheckRules])
}

func (h *Hub) loop(w *fsnotify.Watcher) {
	for {
		select {
		case <-h.ctx.Done():
			return
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			h.watchError(err)
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			h.handle(ev)
		}
	}
}

func (h *Hub) watchError(err error) {
	log.Printf("watch: %v", err)
	quota := isWatchQuotaErr(err)
	overflow := errors.Is(err, fsnotify.ErrEventOverflow)
	var remove []string
	h.mu.Lock()
	for _, d := range h.fileDirs {
		if overflow {
			d.info = nil
			if d.watched != "" {
				remove = append(remove, d.watched)
			}
		} else {
			h.invalidateFilesLocked(d)
		}
	}
	for _, r := range h.roots {
		if quota {
			h.truncateQuotaLocked(r, err.Error())
		} else {
			h.truncateGapLocked(r, err.Error())
		}
		if overflow && r.real != "" {
			// A missed delete/recreate can leave the same path in our
			// maps after the kernel dropped the watch on its old inode.
			h.detachRootLocked(r, &remove)
			r.ruleScopes = nil
			r.ignoreRev++
			h.enqueueDirsLocked(r, r.real)
			if r.gitDir != "" {
				h.gitChangedLocked(r)
			}
		}
	}
	if overflow {
		for _, w := range h.wt {
			h.detachWtLocked(w, &remove)
			h.worktreesChangedLocked(w)
		}
	}
	h.mu.Unlock()
	h.removeWatches(remove)
}

func (h *Hub) handle(ev fsnotify.Event) {
	dir := filepath.Dir(ev.Name)
	base := filepath.Base(ev.Name)
	var toRemove []string
	var refreshGit []*root
	var reattachFiles []*fileDir
	h.mu.Lock()
	if d := h.fileDirs[dir]; d != nil && d.watched == dir && d.info != nil && ev.Has(fsnotify.Create|fsnotify.Write|fsnotify.Remove|fsnotify.Rename) {
		h.changedFilesLocked(d, ev.Name)
	}
	if ev.Has(fsnotify.Create) {
		for d := range h.fileWatched[dir] {
			if d.info != nil && d.next == ev.Name {
				reattachFiles = append(reattachFiles, d)
			}
		}
	}
	reattachWT := h.handleWorktreesLocked(ev, dir, base, &toRemove)
	if owners := h.gitDirs[dir]; owners != nil {
		for r := range owners {
			if r.matchesGitEventLocked(dir, base) {
				switch {
				case dir == r.gitDir && base == "index":
					// A force-add can expose an ignored ancestor without a file event.
					r.rulesChangedLocked("")
				case dir == r.commonDir && base == "info",
					base == "exclude" && dir == filepath.Join(r.commonDir, "info"):
					r.rulesChangedLocked(r.real)
				}
				h.gitChangedLocked(r)
			}
		}
	}
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		// Moving a subtree doesn't produce a self-rename for its descendants.
		for watched, ds := range h.fileWatched {
			if rest, ok := strings.CutPrefix(watched, ev.Name); ok && (rest == "" || rest[0] == filepath.Separator) {
				for d := range ds {
					d.info = nil
				}
				toRemove = append(toRemove, watched)
			}
		}
		if gitOwners := h.gitDirs[ev.Name]; gitOwners != nil {
			refreshGit = make([]*root, 0, len(gitOwners))
			for r := range gitOwners {
				refreshGit = append(refreshGit, r)
			}
			for _, r := range refreshGit {
				h.unownLocked(true, ev.Name, r, &toRemove)
			}
		}
		if h.dirs[ev.Name] != nil || len(h.dirChildren[ev.Name]) > 0 {
			h.removeTreeLocked(ev.Name, nil, &toRemove)
		}
	}
	var list []*root
	if owners := h.dirs[dir]; owners != nil && ev.Op != fsnotify.Chmod {
		for r := range owners {
			if base == ".git" {
				r.boundaryChanged = true
				h.fileChangedLocked(r, dir)
				if dir != r.real {
					if ev.Has(fsnotify.Remove | fsnotify.Rename) {
						r.ignoreRev++
						delete(r.nested, dir)
						h.enqueueDirsLocked(r, dir)
					} else if ev.Has(fsnotify.Create) {
						h.markNestedLocked(r, dir, &toRemove)
						if r.gitDir != "" {
							r.rulesChangedLocked("")
						}
					}
				}
				continue
			}
			if r.nested[dir] {
				continue
			}
			if ev.Has(fsnotify.Create) {
				list = append(list, r)
			}
			if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
				r.forgetSkipLocked(ev.Name)
			}
			if base == ".gitignore" && r.gitDir != "" {
				r.rulesChangedLocked(dir)
			}
			if h.OnFiles != nil || r.fileSubs > 0 || r.ruleScopes != nil {
				h.fileChangedLocked(r, ev.Name)
			}
		}
	}
	h.mu.Unlock()
	h.removeWatches(toRemove)
	h.reattachFileDirs(reattachFiles)
	h.reattachWorktrees(reattachWT)
	for _, r := range refreshGit {
		h.refreshGitWatches(r)
	}
	if len(list) > 0 {
		if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
			h.mu.Lock()
			for _, r := range list {
				h.enqueueDirsLocked(r, ev.Name)
			}
			h.mu.Unlock()
		}
	}
}

func (h *Hub) fileChangedLocked(r *root, path string) {
	r.files[path] = struct{}{}
	if r.fileTimer != nil {
		return
	}
	r.fileTimer = h.afterLocked(FileDebounce, func() { h.flushFiles(r) })
}

func (h *Hub) flushFiles(r *root) {
	h.mu.Lock()
	r.fileTimer = nil
	if !h.activeLocked(r) || len(r.files) == 0 {
		h.mu.Unlock()
		return
	}
	files := r.files
	r.files = map[string]struct{}{}
	r.invalidating++
	if r.ruleScopes != nil {
		h.enqueueDirsLocked(r, recheckRules)
	}
	notify := r.fileSubs > 0
	var readers []*Sub
	if notify {
		for s := range h.subs {
			if s.paths != nil && s.roots[r.path] == r {
				readers = append(readers, s)
			}
		}
	}
	h.mu.Unlock()
	var paths []string
	if h.OnFiles != nil || len(readers) > 0 {
		paths = make([]string, 0, len(files))
		for p := range files {
			paths = append(paths, r.path+strings.TrimPrefix(p, r.real))
		}
		sort.Strings(paths)
	}
	// As for Git events, invalidate cached answers before a consumer
	// can start a refresh in response to this notification.
	if h.OnFiles != nil {
		h.OnFiles(r.path, paths)
	}
	h.mu.Lock()
	r.invalidating--
	if !notify || !h.activeLocked(r) {
		h.mu.Unlock()
		return
	}
	h.broadcastLocked(r, "files")
	h.mu.Unlock()
	// OnFiles and earlier readers can close a subscription or rebind
	// its alias to another checkout. Never call a reader under h.mu.
	for _, s := range readers {
		h.mu.Lock()
		current := !s.closed && s.roots[r.path] == r
		h.mu.Unlock()
		if current {
			s.paths(r.path, paths)
		}
	}
}

func (h *Hub) gitChangedLocked(r *root) {
	if r.gitTimer != nil {
		if r.gitRefreshing || r.gitTimerFiring {
			r.gitRefreshPending = true
		}
		return
	}
	r.gitTimer = h.afterLocked(GitDebounce, func() { h.flushGit(r) })
}

func (h *Hub) flushGit(r *root) {
	h.mu.Lock()
	if !h.activeLocked(r) {
		r.gitTimer = nil
		h.mu.Unlock()
		return
	}
	r.gitTimerFiring = true
	if r.gitDir != "" {
		r.gitRefreshPending = true
	}
	for {
		if !h.activeLocked(r) {
			r.gitTimer = nil
			r.gitTimerFiring = false
			h.mu.Unlock()
			return
		}
		if r.gitRefreshing {
			wait := r.gitRefreshDone
			h.mu.Unlock()
			<-wait
			h.mu.Lock()
			continue
		}
		if r.gitRefreshPending && r.gitDir != "" {
			dir, doneCh := h.startGitRefreshLocked(r)
			h.mu.Unlock()
			h.runGitRefreshLoop(r, dir, doneCh)
			h.mu.Lock()
			continue
		}
		break
	}
	// Cover a newly created info directory before re-reading its rules.
	r.gitTimer = nil
	r.gitTimerFiring = false
	if r.ruleScopes != nil {
		h.enqueueDirsLocked(r, recheckRules)
	}
	r.invalidating++
	h.mu.Unlock()
	// Invalidate before telling anyone: the page refreshes on the event
	// below, and a cache still holding the pre-change answer would serve
	// that refresh stale.
	if h.OnGit != nil {
		h.OnGit(r.path)
	}
	h.mu.Lock()
	r.invalidating--
	if h.activeLocked(r) {
		h.broadcastLocked(r, "git")
	}
	h.mu.Unlock()
}

// The checkout owns HEAD, index and config.worktree; packed refs and the
// exclude rules belong to the common directory. Other targets are exact child
// names.
func (r *root) matchesGitEventLocked(dir, base string) bool {
	return dir == r.gitDir && (base == "HEAD" || base == "index" || base == "config.worktree" || slices.Contains(gitx.OperationFiles, base)) ||
		(dir == r.gitDir || dir == r.commonDir) && base == "packed-refs" || r.gitRefTargets[dir][base]
}
