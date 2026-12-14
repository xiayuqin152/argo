// Package watch watches the roots that clients currently look at, with one
// fsnotify instance for the whole process (the dev machine allows only 128
// inotify instances per user, shared with every other tool).
//
// Context subscriptions retain the three most recently used closed scopes.
// Git HEAD/index/ref changes go to OnGit and to subscriptions naming the
// root. The index uses git, editor saves and context activation; the optional
// OnFiles hook is independent of index freshness.
package watch

import (
	"context"
	"errors"
	"io/fs"
	"log"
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
	// OnFiles optionally receives changed paths (absolute, under root as subscribed);
	// OnGit is told that root's HEAD or index changed. Both run on their own
	// goroutine and may be nil. Set them before the first Subscribe.
	OnFiles func(root string, paths []string)
	OnGit   func(root string)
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
	subs        map[*Sub]struct{}
	recent      []*Sub // closed context subscriptions, most recently used first
	sequence    uint64
	closed      bool
	done        chan struct{}

	dirQMu     sync.Mutex
	dirQ       []dirCreateJob
	dirQSeen   map[dirCreateJob]struct{}
	dirQNotify chan struct{}
}

type dirCreateJob struct {
	r   *root
	dir string
}

type root struct {
	path          string // as subscribed
	real          string // symlinks resolved
	refs          int
	gitDir        string
	commonDir     string
	gitRefTargets  map[string]map[string]bool
	truncated      bool
	quotaExhausted bool
	watchErr       string
	gitErr         string
	ignored       map[string]bool     // resolved ignored directories (immutable after activate)
	dirs          map[string]struct{} // directories owned by this root in h.dirs
	gitDirs       map[string]struct{} // directories owned by this root in h.gitDirs
	ready         chan struct{}       // closed once the initial watches are in place

	files             map[string]struct{} // pending changed paths (resolved)
	fileSubs          int                 // live file subscriptions naming this root
	fileTimer         *time.Timer
	gitTimer          *time.Timer
	gitRefreshing     bool
	gitRefreshPending bool
}

// Sub is one subscription; C delivers git events of its roots.
type Sub struct {
	C     <-chan Event
	c     chan Event
	hub   *Hub
	roots map[string]*root
	// closed is guarded by hub.mu together with registration/removal. One
	// mutex owns the whole lifecycle: Sub.Close and Hub.Close can never hold
	// different primitives while waiting for each other.
	closed bool
	keep   bool
	files  bool // also receives {type:"files"} events
	// paths, when set, receives the changed paths of each file batch
	// (SubscribePaths).
	paths func(root string, paths []string)
	used  uint64
}

// NewHub returns a hub; the fsnotify instance is created on first use.
func NewHub() *Hub {
	return &Hub{
		roots:       map[string]*root{},
		dirs:        map[string]map[*root]bool{},
		dirChildren: map[string]map[string]struct{}{},
		gitDirs:     map[string]map[*root]bool{},
		wt:          map[string]*wtWatch{},
		wtDirs:      map[string]*wtWatch{},
		subs:        map[*Sub]struct{}{},
		done:        make(chan struct{}),
		dirQSeen:    map[dirCreateJob]struct{}{},
		dirQNotify:  make(chan struct{}, 1),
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
	var toRemove []string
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
	for _, p := range roots {
		p = filepath.Clean(p)
		if _, dup := s.roots[p]; dup {
			continue
		}
		r := h.roots[p]
		if r == nil {
			r = &root{
				path:    p,
				ignored: map[string]bool{},
				dirs:    map[string]struct{}{},
				gitDirs: map[string]struct{}{},
				ready:   make(chan struct{}),
				files:   map[string]struct{}{},
			}
			h.roots[p] = r
			go h.activate(r)
		}
		r.refs++
		if files {
			r.fileSubs++
		}
		s.roots[p] = r
	}
	h.subs[s] = struct{}{}
	for other := range h.subs {
		if sameScope(s, other) {
			other.used = s.used
		}
	}
	h.forgetRecentLocked(s, &toRemove)
	h.mu.Unlock()
	h.removeWatches(toRemove)
	return s, nil
}

// Ready waits until the initial watches of the subscription's roots are in
// place (tests, and callers that must not miss a change).
func (s *Sub) Ready(ctx context.Context) error {
	for _, r := range s.roots {
		select {
		case <-r.ready:
		case <-ctx.Done():
			return ctx.Err()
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
	s.closed = true
	delete(h.subs, s)
	close(s.c)
	h.closeSubLocked(s, &toRemove)
	h.mu.Unlock()
	h.removeWatches(toRemove)
}

// Close stops the hub and its watcher.
func (h *Hub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true
	for s := range h.subs {
		if s.closed {
			continue
		}
		s.closed = true
		close(s.c)
	}
	h.subs = map[*Sub]struct{}{}
	for _, r := range h.roots {
		stopTimers(r)
	}
	h.roots = map[string]*root{}
	for _, w := range h.wt {
		if w.timer != nil {
			w.timer.Stop()
		}
	}
	h.dirs = map[string]map[*root]bool{}
	h.dirChildren = map[string]map[string]struct{}{}
	h.gitDirs = map[string]map[*root]bool{}
	h.wt = map[string]*wtWatch{}
	h.wtDirs = map[string]*wtWatch{}
	h.recent = nil
	w := h.fs
	h.mu.Unlock()
	close(h.done)
	if w != nil {
		return w.Close()
	}
	return nil
}

// Watched reports how many directories are watched (tests).
func (h *Hub) Watched() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.watchedLocked()
}

// Watching reports whether root has a live subscription and its git watches
// are in place, so every change to its git metadata produces an event. It is
// the condition for trusting an event-invalidated cache: a root the hub is
// not watching has no event stream, and a root that is not a work tree root
// has no git metadata to watch.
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

func stopTimers(r *root) {
	if r.fileTimer != nil {
		r.fileTimer.Stop()
	}
	if r.gitTimer != nil {
		r.gitTimer.Stop()
	}
}

// activeLocked reports whether r is still the watched root of its path.
func (h *Hub) activeLocked(r *root) bool {
	return !h.closed && h.roots[r.path] == r
}

func (h *Hub) releaseLocked(r *root, toRemove *[]string) {
	if h.roots[r.path] == r {
		delete(h.roots, r.path)
	}
	stopTimers(r)
	for dir := range r.dirs {
		h.unownLocked(false, dir, r, toRemove)
	}
	for dir := range r.gitDirs {
		h.unownLocked(true, dir, r, toRemove)
	}
	clear(r.dirs)
	clear(r.gitDirs)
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

// removeWatches removes unshared kernel watches outside h.mu. fsMu serializes
// Add/Remove with own() so a delayed Remove can never drop a watch that a
// concurrent Subscribe/own just re-added.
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

// own adds a watch on dir for r; false when the watch limit is reached or
// the hub stopped watching r. git selects h.gitDirs instead of h.dirs. Kernel
// fs.Add runs under fsMu outside h.mu so event handling and status reads never
// stall behind inotify syscalls.
func (h *Hub) own(git bool, dir string, r *root) bool {
	h.mu.Lock()
	if !h.activeLocked(r) {
		h.mu.Unlock()
		return false
	}
	if h.sharedLocked(dir) || h.wtDirs[dir] != nil {
		h.attachOwnerLocked(git, dir, r)
		h.mu.Unlock()
		return true
	}
	if h.watchedLocked() >= MaxWatches {
		h.truncateQuotaLocked(r, "目录监听数量已达上限")
		h.mu.Unlock()
		return false
	}
	h.mu.Unlock()

	h.fsMu.Lock()
	defer h.fsMu.Unlock()

	h.mu.Lock()
	if !h.activeLocked(r) || h.fs == nil {
		h.mu.Unlock()
		return false
	}
	if h.sharedLocked(dir) || h.wtDirs[dir] != nil {
		h.attachOwnerLocked(git, dir, r)
		h.mu.Unlock()
		return true
	}
	if h.watchedLocked() >= MaxWatches {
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
	if !h.activeLocked(r) {
		shouldRemove := !h.closed && !h.sharedLocked(dir) && h.wtDirs[dir] == nil
		h.mu.Unlock()
		if shouldRemove {
			_ = w.Remove(dir)
		}
		return false
	}
	if !h.sharedLocked(dir) && h.wtDirs[dir] == nil && h.watchedLocked() >= MaxWatches {
		h.truncateQuotaLocked(r, "目录监听数量已达上限")
		h.mu.Unlock()
		_ = w.Remove(dir)
		return false
	}
	h.attachOwnerLocked(git, dir, r)
	h.mu.Unlock()
	return true
}

// activate resolves the root, finds its git directory and ignored
// directories, and watches its tree.
func (h *Hub) activate(r *root) {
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
	var ignored []string
	if d, hasDotGit, err := gitx.RootGitDir(context.Background(), real); err != nil {
		if hasDotGit {
			gitErr = err.Error()
		}
	} else if hasDotGit {
		gitDir = filepath.Clean(d)
		ignored = gitx.IgnoredDirs(context.Background(), real)
	}
	h.mu.Lock()
	if !h.activeLocked(r) {
		h.mu.Unlock()
		return
	}
	r.real = real
	for _, d := range ignored {
		r.ignored[d] = true
	}
	r.gitDir = gitDir
	if gitErr != "" {
		h.setGitErrLocked(r, gitErr)
	}
	h.mu.Unlock()
	if gitDir != "" {
		h.refreshGitWatches(r)
	}
	h.addTree(r, real, false)
}

func isCheckout(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

func skipName(name string) bool {
	switch name {
	case ".git", "node_modules", ".venv", "__pycache__", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".tox", ".next", ".nuxt", ".turbo":
		return true
	}
	return false
}

// addTree watches dir and its subdirectories for r, skipping .git,
// node_modules, ignored directories and nested git checkouts (roots of
// their own, like the code index does). When reportExisting is true (for a
// newly created directory handled asynchronously), any files already present
// inside the newly watched subtree are reported via fileChangedLocked so rapid
// mkdir+write sequences are never missed.
func (h *Hub) addTree(r *root, dir string, reportExisting bool) {
	// Snapshot immutable root fields once instead of locking h.mu per dir.
	h.mu.Lock()
	if !h.activeLocked(r) {
		h.mu.Unlock()
		return
	}
	realRoot := r.real
	ignored := r.ignored
	h.mu.Unlock()

	var existing []string
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				h.failRoot(r, err)
			}
			if isWatchQuotaErr(err) {
				return filepath.SkipAll
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			if reportExisting && !skipName(d.Name()) {
				existing = append(existing, path)
			}
			return nil
		}
		if path != realRoot && (skipName(d.Name()) || ignored[path] || isCheckout(path)) {
			return filepath.SkipDir
		}
		if !h.own(false, path, r) {
			h.mu.Lock()
			stop := !h.activeLocked(r) || r.quotaExhausted || h.watchedLocked() >= MaxWatches
			h.mu.Unlock()
			if stop {
				return filepath.SkipAll
			}
			return filepath.SkipDir
		}
		if reportExisting && path != dir {
			existing = append(existing, path)
		}
		return nil
	})
	if reportExisting && len(existing) > 0 {
		h.mu.Lock()
		if h.activeLocked(r) && (h.OnFiles != nil || r.fileSubs > 0) {
			for _, p := range existing {
				h.fileChangedLocked(r, p)
			}
		}
		h.mu.Unlock()
	}
}

func (h *Hub) enqueueDirCreates(roots []*root, dir string) {
	h.dirQMu.Lock()
	if h.dirQSeen == nil {
		h.dirQSeen = map[dirCreateJob]struct{}{}
	}
	for _, r := range roots {
		job := dirCreateJob{r: r, dir: dir}
		if _, dup := h.dirQSeen[job]; dup {
			continue
		}
		h.dirQSeen[job] = struct{}{}
		h.dirQ = append(h.dirQ, job)
	}
	h.dirQMu.Unlock()
	select {
	case h.dirQNotify <- struct{}{}:
	default:
	}
}

func (h *Hub) drainDirCreates() []dirCreateJob {
	h.dirQMu.Lock()
	defer h.dirQMu.Unlock()
	if len(h.dirQ) == 0 {
		return nil
	}
	batch := h.dirQ
	h.dirQ = nil
	clear(h.dirQSeen)
	return batch
}

// dirWorker handles newly created directories off the fsnotify event loop so
// git check-ignore subprocesses and WalkDir never stall w.Events draining.
// When idle it processes the first arriving directory immediately; during
// bursts (git checkout, npm install, tar extract) it drains and batches queued
// directories per root into a single `git check-ignore -z --stdin` call.
func (h *Hub) dirWorker() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-h.done
		cancel()
	}()
	for {
		select {
		case <-h.done:
			return
		case <-h.dirQNotify:
		}
		for {
			select {
			case <-h.done:
				return
			default:
			}
			batch := h.drainDirCreates()
			if len(batch) == 0 {
				break
			}
			h.processDirCreateBatch(ctx, batch)
		}
	}
}

func (h *Hub) processDirCreateBatch(ctx context.Context, batch []dirCreateJob) {
	byRoot := map[*root][]string{}
	rootOrder := make([]*root, 0, 4)
	for _, job := range batch {
		if _, exists := byRoot[job.r]; !exists {
			rootOrder = append(rootOrder, job.r)
		}
		byRoot[job.r] = append(byRoot[job.r], job.dir)
	}
	for _, r := range rootOrder {
		if ctx.Err() != nil {
			return
		}
		h.mu.Lock()
		active := h.activeLocked(r)
		realRoot := r.real
		hasGit := r.gitDir != ""
		h.mu.Unlock()
		if !active || realRoot == "" {
			continue
		}
		rawDirs := byRoot[r]
		sort.Slice(rawDirs, func(i, j int) bool {
			if len(rawDirs[i]) != len(rawDirs[j]) {
				return len(rawDirs[i]) < len(rawDirs[j])
			}
			return rawDirs[i] < rawDirs[j]
		})
		// Filter out directories that vanished, are no longer dirs, or are nested checkouts.
		dirs := make([]string, 0, len(rawDirs))
		for _, d := range rawDirs {
			if skipName(filepath.Base(d)) {
				continue
			}
			if info, err := os.Lstat(d); err != nil || !info.IsDir() || isCheckout(d) {
				continue
			}
			dirs = append(dirs, d)
		}
		if len(dirs) == 0 {
			continue
		}
		var ignoredSet map[string]bool
		if hasGit {
			relNames := make([]string, 0, len(dirs))
			relByDir := make(map[string]string, len(dirs))
			for _, d := range dirs {
				rel, err := filepath.Rel(realRoot, d)
				if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					continue
				}
				name := filepath.ToSlash(rel) + "/"
				relNames = append(relNames, name)
				relByDir[d] = name
			}
			if len(relNames) > 0 {
				res := gitx.RootIgnored(ctx, realRoot, relNames)
				if len(res) > 0 {
					ignoredSet = make(map[string]bool, len(res))
					for d, name := range relByDir {
						if res[name] {
							ignoredSet[d] = true
						}
					}
				}
			}
		}
		// Skip dirs already covered by an ancestor walked in this batch (sorted
		// shortest-first so parents are processed before children).
		walked := make([]string, 0, len(dirs))
		addedAny := false
		for _, d := range dirs {
			if ctx.Err() != nil {
				return
			}
			if ignoredSet[d] {
				continue
			}
			covered := false
			for _, anc := range walked {
				if d == anc || strings.HasPrefix(d, anc+string(filepath.Separator)) {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
			h.addTree(r, d, true)
			walked = append(walked, d)
			addedAny = true
		}
		if addedAny {
			h.notify(r)
		}
	}
}

func (h *Hub) loop(w *fsnotify.Watcher) {
	for {
		select {
		case <-h.done:
			return
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			log.Printf("watch: %v", err)
			quota := isWatchQuotaErr(err)
			msg := err.Error()
			h.mu.Lock()
			for _, r := range h.roots {
				if quota {
					h.truncateQuotaLocked(r, msg)
				} else {
					h.truncateGapLocked(r, msg)
				}
			}
			h.mu.Unlock()
		case ev, ok := <-w.Events:
			if !ok {
				return
			}
			h.handle(ev)
		}
	}
}

func (h *Hub) handle(ev fsnotify.Event) {
	dir := filepath.Dir(ev.Name)
	base := filepath.Base(ev.Name)
	var toRemove []string
	var refreshGit []*root
	h.mu.Lock()
	reattachWT := h.handleWorktreesLocked(ev, dir, base, &toRemove)
	if owners := h.gitDirs[dir]; owners != nil {
		for r := range owners {
			if r.matchesGitEventLocked(dir, base) {
				h.gitChangedLocked(r)
			}
		}
	}
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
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
			// BFS only the removed directory's watched subtree instead of
			// scanning all watched directories on every file delete/rename.
			queue := []string{ev.Name}
			for head := 0; head < len(queue); head++ {
				cur := queue[head]
				for child := range h.dirChildren[cur] {
					queue = append(queue, child)
				}
			}
			for _, d := range queue {
				if o := h.dirs[d]; o != nil {
					for r := range o {
						h.unownLocked(false, d, r, &toRemove)
					}
				}
			}
		}
	}
	var list []*root
	if owners := h.dirs[dir]; owners != nil && base != ".git" {
		list = make([]*root, 0, len(owners))
		for r := range owners {
			list = append(list, r)
		}
		if ev.Op != fsnotify.Chmod {
			for _, r := range list {
				if h.OnFiles != nil || r.fileSubs > 0 {
					h.fileChangedLocked(r, ev.Name)
				}
			}
		}
	}
	h.mu.Unlock()
	h.removeWatches(toRemove)
	h.reattachWorktrees(reattachWT)
	for _, r := range refreshGit {
		h.refreshGitWatches(r)
	}
	if len(list) > 0 && ev.Has(fsnotify.Create) && !skipName(base) {
		if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() {
			h.enqueueDirCreates(list, ev.Name)
		}
	}
}

func (h *Hub) fileChangedLocked(r *root, path string) {
	r.files[path] = struct{}{}
	if r.fileTimer != nil {
		return
	}
	r.fileTimer = time.AfterFunc(FileDebounce, func() {
		h.mu.Lock()
		r.fileTimer = nil
		files := r.files
		r.files = map[string]struct{}{}
		ok := h.activeLocked(r)
		var readers []func(string, []string)
		if ok && len(files) > 0 {
			h.broadcastLocked(r, "files")
			for s := range h.subs {
				if s.paths != nil && s.roots[r.path] == r {
					readers = append(readers, s.paths)
				}
			}
		}
		h.mu.Unlock()
		if !ok || h.OnFiles == nil && len(readers) == 0 || len(files) == 0 {
			return
		}
		paths := make([]string, 0, len(files))
		for p := range files {
			paths = append(paths, r.path+strings.TrimPrefix(p, r.real))
		}
		sort.Strings(paths)
		if h.OnFiles != nil {
			h.OnFiles(r.path, paths)
		}
		for _, fn := range readers {
			fn(r.path, paths)
		}
	})
}

func (h *Hub) gitChangedLocked(r *root) {
	if r.gitTimer != nil {
		return
	}
	r.gitTimer = time.AfterFunc(GitDebounce, func() {
		h.mu.Lock()
		r.gitTimer = nil
		active := h.activeLocked(r)
		h.mu.Unlock()
		if !active {
			return
		}
		// Invalidate before telling anyone: the page refreshes on the event
		// below, and a cache still holding the pre-change answer would serve
		// that refresh stale.
		if h.OnGit != nil {
			h.OnGit(r.path)
		}
		h.mu.Lock()
		if h.activeLocked(r) {
			h.broadcastLocked(r, "git")
		}
		h.mu.Unlock()
		h.refreshGitWatches(r)
	})
}

// matchesGitEventLocked reports whether a change to dir/base affects r.
// dir == r.gitDir matches HEAD, index, packed-refs, in-progress operation markers,
// and any ref target rooted there; dir == r.commonDir matches only packed-refs and
// targets; loose-ref directories match only r.gitRefTargets[dir][base].
func (r *root) matchesGitEventLocked(dir, base string) bool {
	if dir == r.gitDir {
		if base == "HEAD" || base == "index" || base == "packed-refs" || slices.Contains(gitx.OperationFiles, base) {
			return true
		}
		return r.gitRefTargets[dir][base]
	}
	if dir == r.commonDir {
		if base == "packed-refs" {
			return true
		}
		return r.gitRefTargets[dir][base]
	}
	return r.gitRefTargets[dir][base]
}
