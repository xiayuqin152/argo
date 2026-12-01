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
	fs          *fsnotify.Watcher
	roots       map[string]*root               // by path as subscribed
	dirs        map[string]map[*root]bool      // watched directory → roots owning it
	dirChildren map[string]map[string]struct{} // parent directory → watched child directories in dirs
	gitDirs     map[string]map[*root]bool      // watched git directory → roots
	wt       map[string]*wtWatch       // worktree list watches by common directory
	wtDirs   map[string]*wtWatch       // their watched directory → watch
	subs     map[*Sub]struct{}
	recent   []*Sub // closed context subscriptions, most recently used first
	sequence uint64
	closed   bool
	done     chan struct{}
}

type root struct {
	path      string // as subscribed
	real      string // symlinks resolved
	refs      int
	gitDir    string
	truncated bool
	watchErr  string
	ignored   map[string]bool // resolved ignored directories
	ready     chan struct{}   // closed once the initial watches are in place

	files     map[string]struct{} // pending changed paths (resolved)
	fileSubs  int                 // live file subscriptions naming this root
	fileTimer *time.Timer
	gitTimer  *time.Timer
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
	return &Hub{roots: map[string]*root{}, dirs: map[string]map[*root]bool{}, dirChildren: map[string]map[string]struct{}{}, gitDirs: map[string]map[*root]bool{}, wt: map[string]*wtWatch{}, wtDirs: map[string]*wtWatch{}, subs: map[*Sub]struct{}{}, done: make(chan struct{})}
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
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errClosed
	}
	if err := h.ensureFSLocked(); err != nil {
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
			r = &root{path: p, ignored: map[string]bool{}, ready: make(chan struct{}), files: map[string]struct{}{}}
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
	h.forgetRecentLocked(s)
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
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	delete(h.subs, s)
	close(s.c)
	h.closeSubLocked(s)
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

func (h *Hub) releaseLocked(r *root) {
	if h.roots[r.path] == r {
		delete(h.roots, r.path)
	}
	stopTimers(r)
	for dir, owners := range h.dirs {
		if owners[r] {
			h.unownLocked(h.dirs, dir, r)
		}
	}
	for dir, owners := range h.gitDirs {
		if owners[r] {
			h.unownLocked(h.gitDirs, dir, r)
		}
	}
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

func (h *Hub) unownLocked(m map[string]map[*root]bool, dir string, r *root) {
	owners := m[dir]
	delete(owners, r)
	if len(owners) == 0 {
		delete(m, dir)
		if h.dirs[dir] == nil {
			h.untrackDirChildLocked(dir)
		}
		if !h.sharedLocked(dir) && h.wtDirs[dir] == nil {
			h.fs.Remove(dir) // fails harmlessly for directories already gone
		}
	}
}

// own adds a watch on dir for r; false when the watch limit is reached or
// the hub stopped watching r. git selects h.gitDirs instead of h.dirs. The
// map is resolved under h.mu: Close replaces both maps, and a caller that
// passed the field value in would read it without the lock.
func (h *Hub) own(git bool, dir string, r *root) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.activeLocked(r) {
		return false
	}
	m := h.dirs
	if git {
		m = h.gitDirs
	}
	if owners := m[dir]; owners != nil {
		owners[r] = true
		return true
	}
	if !h.sharedLocked(dir) && h.wtDirs[dir] == nil {
		if h.watchedLocked() >= MaxWatches {
			h.truncateLocked(r, "目录监听数量已达上限")
			return false
		}
		if err := h.fs.Add(dir); err != nil {
			if !errors.Is(err, fsnotify.ErrClosed) && !errors.Is(err, os.ErrNotExist) {
				log.Printf("watch %s: %v", dir, err)
				h.truncateLocked(r, err.Error())
			}
			return false
		}
	}
	m[dir] = map[*root]bool{r: true}
	if !git {
		h.trackDirChildLocked(dir)
	}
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
	var ignored []string
	if isCheckout(real) {
		if d, err := gitx.GitDir(real); err == nil {
			gitDir = filepath.Clean(d)
		} else {
			h.failRoot(r, err)
		}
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
	h.mu.Unlock()
	if gitDir != "" {
		h.refreshGitWatches(r)
	}
	h.addTree(r, real)
}

func isCheckout(dir string) bool {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil
}

func skipName(name string) bool { return name == ".git" || name == "node_modules" }

// addTree watches dir and its subdirectories for r, skipping .git,
// node_modules, ignored directories and nested git checkouts (roots of
// their own, like the code index does).
func (h *Hub) addTree(r *root, dir string) {
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				h.failRoot(r, err)
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if path != r.real && (skipName(d.Name()) || h.isIgnored(r, path) || isCheckout(path)) {
			return filepath.SkipDir
		}
		if !h.own(false, path, r) {
			h.mu.Lock()
			stop := !h.activeLocked(r) || h.watchedLocked() >= MaxWatches
			h.mu.Unlock()
			if stop {
				return filepath.SkipAll
			}
			return filepath.SkipDir
		}
		return nil
	})
}

func (h *Hub) isIgnored(r *root, path string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return r.ignored[path]
}

// newDirIgnored asks git whether a directory created after the start is
// ignored in r.
func newDirIgnored(r *root, path string) bool {
	if !isCheckout(r.real) {
		return false
	}
	return len(gitx.Ignored(context.Background(), filepath.Dir(path), []string{filepath.Base(path) + "/"})) > 0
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
			h.mu.Lock()
			for _, r := range h.roots {
				h.truncateLocked(r, err.Error())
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
	h.mu.Lock()
	h.handleWorktreesLocked(ev, dir, base)
	if owners := h.gitDirs[dir]; owners != nil {
		for r := range owners {
			// An operation's MERGE_HEAD or rebase-merge appearing or going
			// (merge --quit, rebase --quit) changes the status' operation.
			if base == "HEAD" || base == "index" || base == "packed-refs" || slices.Contains(gitx.OperationFiles, base) || dir != r.gitDir && !strings.HasSuffix(base, ".lock") {
				h.gitChangedLocked(r)
			}
		}
	}
	owners := h.dirs[dir]
	if owners == nil || base == ".git" {
		h.mu.Unlock()
		return
	}
	list := make([]*root, 0, len(owners))
	for r := range owners {
		list = append(list, r)
	}
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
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
						h.unownLocked(h.dirs, d, r)
					}
				}
			}
		}
	}
	if ev.Op != fsnotify.Chmod {
		for _, r := range list {
			if h.OnFiles != nil || r.fileSubs > 0 {
				h.fileChangedLocked(r, ev.Name)
			}
		}
	}
	h.mu.Unlock()
	if ev.Has(fsnotify.Create) && !skipName(base) {
		if info, err := os.Lstat(ev.Name); err == nil && info.IsDir() && !isCheckout(ev.Name) {
			for _, r := range list {
				if !newDirIgnored(r, ev.Name) {
					h.addTree(r, ev.Name)
					h.notify(r)
				}
			}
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
