package server

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/watch"
	"loom/internal/workspace"
	"loom/internal/worktrees"
)

// Linked worktrees (D65). The user adds repositories; a repository's linked
// worktrees (`git worktree list`) are part of it, so every workspace view of
// the Project shows them under it and groups them into tasks by name — the
// user never adds them one by one. Nothing is saved: the views read this
// cache (Store.SetLinked), which is refreshed when
//   - the Projects' repositories change (loomd start, new project, added
//     directories: Kick),
//   - a repository's <common>/worktrees or a checkout's registration
//     changes (non-recursive watches, GitDebounce),
//   - git metadata of a watched root changes (activity, debounced),
//
// and every change is pushed as {type:"worktrees"} on the "watch" feed so pages
// re-read their workspaces. A view read never runs git.
type linkedWorktrees struct {
	store         *workspace.Store
	hub           *watch.Hub
	now           func() time.Time
	inspectFn     func(string) (discover.Checkout, error)
	evalSymlinks  func(string) (string, error)
	listFn        func(context.Context, string) (*linkedRepo, error)
	activityDelay time.Duration
	startOnce     sync.Once
	kick          chan struct{}
	onRefresh     func()
	onEvict       func([]string)
	rev           atomic.Uint64 // lock-free generation bumped on linked/external root changes
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup

	mu        sync.Mutex
	closed    bool
	nextRead  uint64
	repos     map[string]*linkedRepo     // by git common directory
	projects  map[string][]linkedSource  // Project ID → its repositories
	saved     map[string]map[string]bool // Project ID → canonical saved root paths
	external  map[string]map[string]bool // Project ID → canonical external worktree paths
	byPath    map[string]string          // checkout path (canonical and saved spelling) → common
	canonical map[string]canonicalEntry  // raw path → canonical path resolution cache
	// A full (checkout or git metadata) signal takes precedence over files
	// when a page needs to catch up after the hub queue filled.
	fullSeq map[string]uint64
	// activity is one debounced timer per repository: relist asks for a
	// re-read of the linked checkout list (a commit, checkout or reset), and
	// signal asks for a {type:"worktrees"} frame afterwards (the merge
	// precheck and same-file warnings also change on those and on plain
	// working-tree edits). One timer keeps the invariant that a frame is sent
	// only after the owner's own state is current.
	activity map[string]*pendingActivity
	inspect  map[string]inspectEntry // labels by canonical path; checkouts keep their kind
}

type canonicalEntry struct {
	path      string
	stamp     fileStamp
	ok        bool
	checkedAt time.Time
}

type inspectEntry struct {
	root        workspace.Root
	gitFile     fileStamp
	adminPaths  [3]string
	adminStamps [3]fileStamp
	indirect    bool
	ok          bool
	checkedAt   time.Time
}

// pendingActivity is one repository's coalesced refresh.
type pendingActivity struct {
	timer  *time.Timer
	relist bool
	signal bool
}

// linkedSource is one repository of a Project: its common directory and the
// saved root the user added for it.
type linkedSource struct {
	common string
	root   string
}

type linkedRepo struct {
	read        uint64           // latest list requested for this registration, guarded by l.mu
	pendingFull bool             // a metadata change must be signalled by the winning read
	checkouts   []linkedCheckout // `git worktree list` order, main first
	incomplete  map[string]bool  // linked entries whose metadata isn't usable yet
}

type linkedCheckout struct {
	root     workspace.Root // canonical path, labels from its own git metadata
	activity time.Time      // last reflog write (commit, checkout, reset) in that checkout
	merged   bool           // branch reachable from the base and not at the base itself
}

// Folding rules for 「更早」 (D65).
const (
	idleAfter       = 14 * 24 * time.Hour // no activity: inactive
	mergedIdleAfter = 24 * time.Hour      // merged, and not touched for a day
	activityDelay   = 2 * time.Second     // coalesces activity refreshes of one repository
	canonicalTTL    = 2 * time.Second     // positive-cache TTL for canonical path resolution
	inspectMissTTL  = 5 * time.Second     // negative-cache TTL for vanished external worktrees / broken paths
	gitListTimeout  = 10 * time.Second
	syncWorkers     = 4
)

func newLinkedWorktrees(store *workspace.Store, hub *watch.Hub) *linkedWorktrees {
	ctx, cancel := context.WithCancel(context.Background())
	return &linkedWorktrees{
		store:         store,
		hub:           hub,
		now:           time.Now,
		inspectFn:     discover.Inspect,
		evalSymlinks:  filepath.EvalSymlinks,
		activityDelay: activityDelay,
		kick:          make(chan struct{}, 1),
		ctx:           ctx,
		cancel:        cancel,
		repos:         map[string]*linkedRepo{},
		projects:      map[string][]linkedSource{},
		saved:         map[string]map[string]bool{},
		external:      map[string]map[string]bool{},
		byPath:        map[string]string{},
		canonical:     map[string]canonicalEntry{},
		fullSeq:       map[string]uint64{},
		activity:      map[string]*pendingActivity{},
		inspect:       map[string]inspectEntry{},
	}
}

// close stops all pending activity timers, cancels any in-flight git
// subprocesses, prevents future timers/refreshes from arming, and waits for
// all active timer callbacks and refresh calls to finish. Safe to call
// repeatedly or on a nil receiver.
func (l *linkedWorktrees) close() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.closed = true
	for common := range l.activity {
		l.stopActivityLocked(common)
	}
	cancel := l.cancel
	l.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	l.wg.Wait()
}

// Revision returns a lock-free monotonic generation that advances whenever
// linked or external worktree roots change. Callers snapshotting it before
// Store.ListReadOnlyWithRevision can detect concurrent refreshes without
// inverting lock ordering between workspace.Store and linkedWorktrees.
func (l *linkedWorktrees) Revision() uint64 {
	if l == nil {
		return 0
	}
	return l.rev.Load()
}

func (l *linkedWorktrees) projectSignals(projectID string) map[string]uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]uint64, len(l.projects[projectID]))
	for _, src := range l.projects[projectID] {
		out[src.common] = l.fullSeq[src.common]
	}
	return out
}

// The empty key represents scan roots and external checkout visibility.
// Only a named repository is subject to the project filter.
func (l *linkedWorktrees) projectSignal(projectID, common string) (uint64, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if common == "" {
		return 0, true
	}
	for _, src := range l.projects[projectID] {
		if src.common == common {
			return l.fullSeq[common], true
		}
	}
	return 0, false
}

func (l *linkedWorktrees) markFullSignalLocked(common string) {
	l.fullSeq[common]++
}

// Kick asks for a resync of the repositories (a Project's directories
// changed). Coalesced; never blocks.
func (l *linkedWorktrees) Kick() {
	if l == nil {
		return
	}
	select {
	case l.kick <- struct{}{}:
	default:
	}
}

// run resyncs once at start and after every Kick until ctx or l.ctx ends.
func (l *linkedWorktrees) run(ctx context.Context) {
	defer l.close()
	l.sync(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.ctx.Done():
			return
		case <-l.kick:
			l.sync(ctx)
		}
	}
}

func (l *linkedWorktrees) resolveCanonical(p string) (string, bool) {
	clean := filepath.Clean(p)
	if real, err := l.evalSymlinks(clean); err == nil {
		return real, true
	}
	return clean, false
}

func (l *linkedWorktrees) resolveCanonicalStamped(raw string, now time.Time) canonicalEntry {
	clean := filepath.Clean(raw)
	pre := lstatAnyStamp(clean)
	real, ok := l.resolveCanonical(clean)
	ent := canonicalEntry{path: real, ok: ok, checkedAt: now}
	if lstatAnyStamp(clean) == pre {
		ent.stamp = pre
	} else {
		ent.checkedAt = time.Time{}
	}
	return ent
}

func (l *linkedWorktrees) inspectRoot(path string) (workspace.Root, bool) {
	c, err := l.inspectFn(path)
	if err != nil {
		return workspace.Root{}, false
	}
	return rootFromCheckout(c), true
}

func (ent inspectEntry) adminStampsUnchanged() bool {
	if ent.adminPaths[0] == "" {
		return true
	}
	for i, p := range ent.adminPaths {
		if !ent.adminStamps[i].ok || statAnyStamp(p) != ent.adminStamps[i] {
			return false
		}
	}
	return true
}

func (ent inspectEntry) externalValid(path string) bool {
	if !ent.ok || ent.indirect || ent.root.Kind != discover.KindWorktree {
		return false
	}
	if lstatAnyStamp(filepath.Join(path, ".git")) != ent.gitFile {
		return false
	}
	return ent.adminStampsUnchanged()
}

func (l *linkedWorktrees) inspectExternal(path string, now time.Time) inspectEntry {
	dotGit := filepath.Join(path, ".git")
	preGit := lstatAnyStamp(dotGit)
	c, err := l.inspectFn(path)
	if err != nil || !c.Linked {
		return inspectEntry{ok: false, checkedAt: now}
	}
	ent := inspectEntry{
		root:      rootFromCheckout(c),
		gitFile:   preGit,
		indirect:  c.Indirect,
		ok:        true,
		checkedAt: now,
	}
	if !c.Indirect && c.GitDir != "" {
		for i, name := range [...]string{"HEAD", "commondir", "gitdir"} {
			p := filepath.Join(c.GitDir, name)
			ent.adminPaths[i] = p
			ent.adminStamps[i] = statAnyStamp(p)
		}
		confirmed, checkErr := l.inspectFn(path)
		if checkErr != nil || !confirmed.Linked {
			return inspectEntry{ok: false, checkedAt: now}
		}
		if confirmed != c || confirmed.Indirect || !ent.adminStampsUnchanged() {
			ent.root = rootFromCheckout(confirmed)
			ent.indirect = true
		}
	}
	if lstatAnyStamp(dotGit) != preGit {
		ent.indirect = true
	}
	return ent
}

func rootFromCheckout(c discover.Checkout) workspace.Root {
	d := c.Root()
	return workspace.Root{Path: d.Path, Name: d.Name, Repo: d.Repo, Kind: d.Kind, Worktree: d.Worktree}
}

func (l *linkedWorktrees) hasCanonicalLocked(raw string, curStamp fileStamp, now time.Time) (canonicalEntry, bool) {
	ent, ok := l.canonical[raw]
	if !ok {
		return canonicalEntry{}, false
	}
	if ent.stamp != curStamp {
		return canonicalEntry{}, false
	}
	ttl := canonicalTTL
	if !ent.ok {
		ttl = inspectMissTTL
	}
	if ent.checkedAt.IsZero() || now.Sub(ent.checkedAt) >= ttl {
		return canonicalEntry{}, false
	}
	return ent, true
}

func (l *linkedWorktrees) hasInspectLocked(path string, now time.Time) (inspectEntry, bool) {
	ent, ok := l.inspect[path]
	if !ok {
		return inspectEntry{}, false
	}
	if !ent.ok && now.Sub(ent.checkedAt) >= inspectMissTTL {
		return inspectEntry{}, false
	}
	return ent, true
}

func (l *linkedWorktrees) invalidateExternal(projectID, rawPath string) {
	if l == nil || rawPath == "" {
		return
	}
	clean := filepath.Clean(rawPath)
	resolved, _ := l.resolveCanonical(clean)
	l.mu.Lock()
	targets := map[string]bool{
		rawPath: true,
		clean:   true,
	}
	if resolved != "" {
		targets[resolved] = true
	}
	if ent, ok := l.canonical[rawPath]; ok && ent.path != "" {
		targets[ent.path] = true
	}
	if ent, ok := l.canonical[clean]; ok && ent.path != "" {
		targets[ent.path] = true
	}
	for k, ent := range l.canonical {
		if targets[k] || (ent.path != "" && targets[ent.path]) {
			targets[k] = true
			delete(l.canonical, k)
		}
	}
	ext := l.external[projectID]
	evicted := make([]string, 0, len(targets))
	for p := range targets {
		evicted = append(evicted, p)
		delete(l.inspect, p)
		if ext != nil {
			delete(ext, p)
		}
	}
	if ext != nil && len(ext) == 0 {
		delete(l.external, projectID)
	}
	l.rev.Add(1)
	l.mu.Unlock()
	if len(evicted) > 0 && l.onEvict != nil {
		l.onEvict(evicted)
	}
}

func (l *linkedWorktrees) evictDroppedCheckoutsLocked(prev, next *linkedRepo) []string {
	if prev == nil {
		return nil
	}
	kept := make(map[string]bool, len(next.checkouts))
	for _, co := range next.checkouts {
		kept[co.root.Path] = true
	}
	dropped := map[string]bool{}
	for _, co := range prev.checkouts {
		if !kept[co.root.Path] {
			dropped[co.root.Path] = true
			delete(l.inspect, co.root.Path)
		}
	}
	if len(dropped) == 0 {
		return nil
	}
	for k, ent := range l.canonical {
		if dropped[k] || (ent.path != "" && dropped[ent.path]) {
			dropped[k] = true
			delete(l.canonical, k)
		}
	}
	evicted := make([]string, 0, len(dropped))
	for p := range dropped {
		evicted = append(evicted, p)
	}
	return evicted
}

// sync derives the repositories from the Projects' saved directories (each
// saved root's own git metadata names its common directory; no directory is
// scanned), lists every repository and points the hub's worktree list
// watches at exactly this set.
func (l *linkedWorktrees) sync(ctx context.Context) {
	syncCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if l.ctx != nil {
		stop := context.AfterFunc(l.ctx, cancel)
		defer stop()
	}
	if syncCtx.Err() != nil {
		return
	}
	syncStart := l.now()
	projects, err := l.store.Projects()
	if err != nil {
		log.Printf("linked worktrees: %v", err)
		return
	}
	byProject := map[string][]linkedSource{}
	saved := map[string]map[string]bool{}
	canonical := map[string]canonicalEntry{}
	external := map[string]map[string]bool{}
	extToInspect := map[string]bool{}
	commons := map[string]bool{}
	for _, p := range projects {
		saved[p.ID] = map[string]bool{}
		seen := map[string]bool{}
		for _, r := range p.Roots {
			ent := l.resolveCanonicalStamped(r.Path, l.now())
			canonical[r.Path] = ent
			real := ent.path
			saved[p.ID][real] = true
			if r.Kind == workspace.KindFolder {
				continue
			}
			c, err := l.inspectFn(real)
			if err != nil || c.Common == "" || seen[c.Common] {
				continue
			}
			seen[c.Common] = true
			commons[c.Common] = true
			byProject[p.ID] = append(byProject[p.ID], linkedSource{common: c.Common, root: r.Path})
		}
		if len(p.ExternalWorktrees) > 0 {
			extSet := map[string]bool{}
			for _, ext := range p.ExternalWorktrees {
				ent := l.resolveCanonicalStamped(ext.Path, l.now())
				canonical[ext.Path] = ent
				real := ent.path
				extSet[real] = true
				extToInspect[real] = true
			}
			external[p.ID] = extSet
		}
	}
	extInspected := map[string]inspectEntry{}
	for path := range extToInspect {
		if syncCtx.Err() != nil {
			return
		}
		extInspected[path] = l.inspectExternal(path, l.now())
	}
	// Register each common before installing the watch. A callback can then
	// refresh even a brand new repository while its first list is in flight.
	l.mu.Lock()
	if l.closed || syncCtx.Err() != nil {
		l.mu.Unlock()
		return
	}
	l.nextRead++
	read := l.nextRead
	watched := make([]string, 0, len(commons))
	var removedSet map[string]bool
	for c, prev := range l.repos {
		if !commons[c] {
			l.stopActivityLocked(c)
			if prev != nil {
				for _, co := range prev.checkouts {
					if removedSet == nil {
						removedSet = map[string]bool{}
					}
					removedSet[co.root.Path] = true
				}
			}
			delete(l.repos, c)
		}
	}
	for c := range commons {
		if l.repos[c] == nil {
			l.repos[c] = &linkedRepo{}
		}
		l.repos[c].read = read
		watched = append(watched, c)
	}
	for _, prevExt := range l.external {
		for path := range prevExt {
			if extToInspect[path] {
				continue
			}
			stillSaved := false
			for _, set := range saved {
				if set[path] {
					stillSaved = true
					break
				}
			}
			if !stillSaved {
				if removedSet == nil {
					removedSet = map[string]bool{}
				}
				removedSet[path] = true
			}
		}
	}
	l.projects = byProject
	l.saved = saved
	l.external = external
	for k, ent := range l.canonical {
		if removedSet != nil && (removedSet[k] || (ent.path != "" && removedSet[ent.path])) {
			removedSet[k] = true
			delete(l.canonical, k)
			continue
		}
		if _, keep := canonical[k]; !keep && ent.checkedAt.Before(syncStart) {
			delete(l.canonical, k)
		}
	}
	for k, ent := range canonical {
		if prev, had := l.canonical[k]; had && prev.path != "" && prev.path != ent.path {
			if removedSet == nil {
				removedSet = map[string]bool{}
			}
			removedSet[k] = true
			removedSet[prev.path] = true
		}
		l.canonical[k] = ent
	}
	for path, ent := range extInspected {
		if prev, had := l.inspect[path]; had && prev.ok && !ent.ok {
			if removedSet == nil {
				removedSet = map[string]bool{}
			}
			removedSet[path] = true
		}
		l.inspect[path] = ent
	}
	l.reindexLocked()
	l.rev.Add(1)
	var removedRoots []string
	if len(removedSet) > 0 {
		removedRoots = make([]string, 0, len(removedSet))
		for p := range removedSet {
			removedRoots = append(removedRoots, p)
		}
	}
	l.mu.Unlock()
	if len(removedRoots) > 0 && l.onEvict != nil {
		l.onEvict(removedRoots)
	}
	if l.hub != nil {
		if err := l.hub.WatchWorktrees(watched); err != nil {
			log.Printf("linked worktrees: %v", err)
		}
	}

	// A few repositories at a time: each is three or four short git processes.
	listed := map[string]*linkedRepo{}
	var listMu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, syncWorkers)
	for c := range commons {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if syncCtx.Err() != nil {
				return
			}
			repo, err := l.list(syncCtx, c)
			if err != nil {
				if syncCtx.Err() == nil {
					log.Printf("linked worktrees: %s: %v", c, err)
				}
				return
			}
			listMu.Lock()
			listed[c] = repo
			listMu.Unlock()
		}()
	}
	wg.Wait()
	if syncCtx.Err() != nil {
		return
	}
	l.mu.Lock()
	if l.closed || syncCtx.Err() != nil {
		l.mu.Unlock()
		return
	}
	var changed []string
	var dropped []string
	published := false
	for c, repo := range listed {
		prev := l.repos[c]
		if prev == nil || prev.read != read {
			continue
		}
		notify, ev := l.publishLocked(c, repo)
		if notify {
			changed = append(changed, c)
		}
		dropped = append(dropped, ev...)
		published = true
	}
	if published {
		l.reindexLocked()
		l.rev.Add(1)
	}
	l.mu.Unlock()
	if len(dropped) > 0 && l.onEvict != nil {
		l.onEvict(dropped)
	}
	// A registration-only sync can remove roots. A batch of entirely
	// superseded reads, however, must leave the newer view alone.
	if l.onRefresh != nil && (published || len(listed) == 0) {
		l.onRefresh()
	}
	for _, c := range changed {
		if l.finishFullSignal(c, read) && l.hub != nil {
			l.hub.NotifyWorktrees(c)
		}
	}
}

// publishLocked installs a successful list. The checkout's .git file can
// appear after the last write under worktrees/<id>. Recheck a newly
// incomplete list once, without polling permanently prunable entries.
func (l *linkedWorktrees) publishLocked(common string, repo *linkedRepo) (bool, []string) {
	prev := l.repos[common]
	for path := range repo.incomplete {
		if !prev.incomplete[path] {
			l.scheduleLocked(common, true, false)
			break
		}
	}
	dropped := l.evictDroppedCheckoutsLocked(prev, repo)
	repo.read = prev.read
	repo.pendingFull = prev.pendingFull || !sameCheckouts(prev, repo, l.now())
	l.repos[common] = repo
	return repo.pendingFull, dropped
}

// Queue recovery can observe a signal even before the hub broadcasts it.
// Expose it only after onRefresh has invalidated the cached HEADs. If another
// read took over in the meantime it inherits the pending full notification.
func (l *linkedWorktrees) finishFullSignal(common string, read uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	repo := l.repos[common]
	if l.closed || repo == nil || repo.read != read {
		return false
	}
	repo.pendingFull = false
	l.markFullSignalLocked(common)
	return true
}

// refresh is the hub's OnWorktrees: re-list one repository. The hub pushes
// the frame itself afterwards.
func (l *linkedWorktrees) refresh(common string) {
	l.relist(common, true)
}

// Global sync, worktree events and git activity can all list the same
// repository. Only the newest request may publish or advance the full signal.
func (l *linkedWorktrees) relist(common string, signal bool) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	prev := l.repos[common]
	if l.closed || prev == nil {
		l.mu.Unlock()
		return false
	}
	l.nextRead++
	read := l.nextRead
	prev.read = read
	prev.pendingFull = prev.pendingFull || signal
	l.wg.Add(1)
	l.mu.Unlock()
	defer l.wg.Done()

	repo, err := l.list(l.ctx, common)
	if err != nil {
		if l.ctx.Err() == nil {
			log.Printf("linked worktrees: %s: %v", common, err)
		}
		return false
	}
	l.mu.Lock()
	if l.closed || l.repos[common] != prev || prev.read != read {
		l.mu.Unlock()
		return false
	}
	notify, dropped := l.publishLocked(common, repo)
	l.reindexLocked()
	l.rev.Add(1)
	l.mu.Unlock()
	if len(dropped) > 0 && l.onEvict != nil {
		l.onEvict(dropped)
	}
	if l.onRefresh != nil {
		l.onRefresh()
	}
	return notify && l.finishFullSignal(common, read)
}

// removed is told that this server just removed the checkout at path (the
// worktree service's AfterRemove: single, batch and prune). It re-lists the
// repository before the removal answers, so the next workspace read (the
// page's, right after its delete) no longer lists it, and pushes
// {type:"worktrees"}. Waiting for the hub's watch instead leaves a window in
// which the page still offers the deleted root and its reads of that root
// (MR badges, git status) are refused as outside the workspace.
func (l *linkedWorktrees) removed(path string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.mu.Unlock()
	common := l.commonOf(path)
	clean := filepath.Clean(path)
	var real string
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	if ent, ok := l.canonical[path]; ok && ent.path != "" {
		real = ent.path
	} else if ent, ok := l.canonical[clean]; ok && ent.path != "" {
		real = ent.path
	}
	l.mu.Unlock()
	if real == "" {
		real, _ = l.resolveCanonical(clean)
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	targets := map[string]bool{path: true, clean: true}
	if real != "" {
		targets[real] = true
	}
	for p := range targets {
		delete(l.inspect, p)
	}
	for k, ent := range l.canonical {
		if targets[k] || (ent.path != "" && targets[ent.path]) {
			targets[k] = true
			delete(l.canonical, k)
		}
	}
	evicted := make([]string, 0, len(targets))
	for p := range targets {
		evicted = append(evicted, p)
	}
	l.rev.Add(1)
	l.mu.Unlock()
	if len(evicted) > 0 && l.onEvict != nil {
		l.onEvict(evicted)
	}
	if common == "" {
		if l.onRefresh != nil {
			l.onRefresh()
		}
		return
	}
	if l.relist(common, true) {
		l.hub.NotifyWorktrees(common)
	}
}

// touch is told that git metadata of a watched root changed (a commit,
// checkout or reset there). The repository is re-read once the burst is over
// and a worktrees frame is pushed afterwards, whether or not the linked
// checkout list itself changed: the merge precheck answer also moves on a
// commit.
func (l *linkedWorktrees) touch(root string) {
	if l == nil || l.ctx.Err() != nil {
		return
	}
	common := l.commonOf(root)
	if common == "" {
		// A broken HEAD removes the checkout from byPath. Its active Git
		// watch still delivers the repair, so recover the registration from
		// the checkout. scheduleLocked only refreshes known repositories.
		c, err := l.inspectFn(root)
		if err != nil || !c.Linked {
			return
		}
		common = c.Common
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.scheduleLocked(common, true, true)
}

func (l *linkedWorktrees) stopActivityLocked(common string) {
	if p := l.activity[common]; p != nil {
		delete(l.activity, common)
		if p.timer.Stop() {
			l.wg.Done()
		}
	}
}

// scheduleLocked merges one more request into the repository's pending
// activity, (re)arming its single timer. relist re-reads the linked checkout
// list; signal pushes a frame even if the list is unchanged. The frame is
// always sent after the re-read, so the owner's state is current before any
// page is told to read it.
func (l *linkedWorktrees) scheduleLocked(common string, relist, signal bool) {
	if l.closed || l.repos[common] == nil {
		return
	}
	p := l.activity[common]
	if p == nil {
		p = &pendingActivity{}
		l.activity[common] = p
	}
	p.relist = p.relist || relist
	p.signal = p.signal || signal
	if p.timer != nil {
		return
	}
	delay := l.activityDelay
	if delay <= 0 {
		delay = activityDelay
	}
	if !signal {
		delay = watch.GitDebounce
	}
	l.wg.Add(1)
	p.timer = time.AfterFunc(delay, func() {
		defer l.wg.Done()
		l.mu.Lock()
		if l.activity[common] != p {
			l.mu.Unlock()
			return
		}
		delete(l.activity, common)
		l.mu.Unlock()
		notify := p.signal
		if p.relist {
			notify = l.relist(common, p.signal)
		}
		if notify && l.hub != nil && l.known(common) {
			l.hub.NotifyWorktrees(common)
		}
	})
}

func (l *linkedWorktrees) known(common string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.closed && l.repos[common] != nil
}

func (l *linkedWorktrees) commonOf(root string) string {
	if l == nil {
		return ""
	}
	now := l.now()
	curStamp := lstatAnyStamp(filepath.Clean(root))
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ""
	}
	if common := l.byPath[root]; common != "" {
		l.mu.Unlock()
		return common
	}
	if ent, ok := l.hasCanonicalLocked(root, curStamp, now); ok {
		common := l.byPath[ent.path]
		l.mu.Unlock()
		return common
	}
	l.mu.Unlock()
	ent := l.resolveCanonicalStamped(root, now)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ""
	}
	l.canonical[root] = ent
	common := l.byPath[ent.path]
	l.mu.Unlock()
	return common
}

// filesChanged is told that working-tree files of a watched root changed
// (the hub's OnFiles). The linked checkout list ignores uncommitted edits,
// but the same-file warnings and, after the next commit, the merge precheck
// depend on them; push a debounced worktrees frame so open worktree views
// re-read without polling. No re-read of the checkout list is needed.
func (l *linkedWorktrees) filesChanged(root string) {
	if l == nil {
		return
	}
	common := l.commonOf(root)
	if common == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.scheduleLocked(common, false, true)
}

func (l *linkedWorktrees) reindexLocked() {
	l.byPath = map[string]string{}
	for c, repo := range l.repos {
		for _, co := range repo.checkouts {
			l.byPath[co.root.Path] = c
		}
	}
	for _, list := range l.projects {
		for _, src := range list {
			l.byPath[src.root] = src.common
		}
	}
	extActive := map[string]bool{}
	for _, set := range l.external {
		for path := range set {
			extActive[path] = true
		}
	}
	for path := range l.inspect {
		if l.byPath[path] == "" && !extActive[path] {
			delete(l.inspect, path)
		}
	}
}

// list reads one repository: `git worktree list`, the base and the branches
// merged into it (three or four git processes in the common directory, which
// works even when the checkout that named the repository is gone), and each
// checkout's reflog time.
func (l *linkedWorktrees) list(ctx context.Context, common string) (*linkedRepo, error) {
	if l.listFn != nil {
		return l.listFn(ctx, common)
	}
	if l.hub != nil {
		l.hub.WatchWorktreeMetadata(common)
	}
	ctx, cancel := context.WithTimeout(ctx, gitListTimeout)
	defer cancel()
	raws, err := worktrees.ListLinked(ctx, common)
	if err != nil {
		return nil, err
	}
	merged := map[string]bool{}
	baseName, baseCommit, err := worktrees.RepoBase(ctx, common)
	if err == nil && baseCommit != "" {
		if out, err := gitx.Run(ctx, common, nil, "for-each-ref", "--merged="+baseCommit, "--format=%(refname)", "refs/heads/"); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if b, ok := strings.CutPrefix(strings.TrimSuffix(line, "\r"), "refs/heads/"); ok && b != "" {
					merged[b] = true
				}
			}
		}
	}
	repo := &linkedRepo{checkouts: make([]linkedCheckout, 0, len(raws))}
	admins := filepath.Join(common, "worktrees")
	incomplete := func(path string) {
		if repo.incomplete == nil {
			repo.incomplete = make(map[string]bool)
		}
		repo.incomplete[path] = true
	}
	for _, raw := range raws {
		if raw.Bare {
			continue
		}
		if raw.Prunable {
			incomplete(raw.Path)
			continue
		}
		path, _ := l.resolveCanonical(raw.Path)
		admin := common
		var root workspace.Root
		if raw.Main {
			var ok bool
			root, ok = l.label(path)
			if !ok {
				continue
			}
		} else {
			// The workspace cache checks HEAD, commondir and the backlink
			// even when the checkout's own .git file has not changed.
			c, err := workspace.InspectCheckout(path)
			if err != nil || !c.Linked || c.Common != common || filepath.Dir(c.GitDir) != admins {
				incomplete(raw.Path)
				continue
			}
			admin = c.GitDir
			root = rootFromCheckout(c)
			root.Branch = groupBranch(raw, baseName)
		}
		repo.checkouts = append(repo.checkouts, linkedCheckout{
			root:     root,
			activity: reflogTime(admin),
			merged:   !raw.Main && raw.Branch != "" && merged[raw.Branch] && raw.Head != baseCommit,
		})
	}
	return repo, nil
}

// A different repository can reuse a worktree's path between two lists.
func (l *linkedWorktrees) label(path string) (workspace.Root, bool) {
	stamp := statAnyStamp(filepath.Join(path, ".git"))
	l.mu.Lock()
	if ent, ok := l.inspect[path]; ok && ent.ok && ent.gitFile == stamp {
		l.mu.Unlock()
		return ent.root, true
	}
	l.mu.Unlock()
	r, ok := l.inspectRoot(path)
	if !ok {
		return workspace.Root{}, false
	}
	now := l.now()
	l.mu.Lock()
	l.inspect[path] = inspectEntry{root: r, gitFile: stamp, ok: true, checkedAt: now}
	l.mu.Unlock()
	return r, true
}

// reflogTime is when HEAD's reflog was last written: every commit, checkout,
// reset or worktree creation there. HEAD's own time when there is no reflog.
func reflogTime(admin string) time.Time {
	if admin == "" {
		return time.Time{}
	}
	for _, name := range []string{"logs/HEAD", "HEAD"} {
		if info, err := os.Stat(filepath.Join(admin, name)); err == nil {
			return info.ModTime()
		}
	}
	return time.Time{}
}

func idleOf(c linkedCheckout, now time.Time) string {
	if c.root.Kind != discover.KindWorktree || c.activity.IsZero() {
		return ""
	}
	age := now.Sub(c.activity)
	switch {
	case age > idleAfter:
		return "inactive"
	case c.merged && age > mergedIdleAfter:
		return "merged"
	}
	return ""
}

// sameCheckouts reports whether a page would show the same thing.
func sameCheckouts(a, b *linkedRepo, now time.Time) bool {
	if a == nil || b == nil || len(a.checkouts) != len(b.checkouts) {
		return a == nil && b == nil
	}
	for i := range a.checkouts {
		x, y := a.checkouts[i], b.checkouts[i]
		if x.root != y.root || idleOf(x, now) != idleOf(y, now) {
			return false
		}
	}
	return true
}

// roots is the Store's LinkedFunc: saved directories (with Idle when they are
// worktrees the cache knows), then every other checkout of their
// repositories. No git and no directory reads on steady state; idleness is
// computed from the cached reflog times now, so it changes with time without
// polling.
func (l *linkedWorktrees) roots(p workspace.Project) []workspace.Root {
	now := l.now()
	// Phase 1: stat saved roots and external worktrees outside l.mu so leaf
	// deletions, replacements and symlink repoints invalidate cached canonical
	// paths immediately.
	stamps := make(map[string]fileStamp, len(p.Roots)+len(p.ExternalWorktrees))
	for _, r := range p.Roots {
		if _, ok := stamps[r.Path]; !ok {
			stamps[r.Path] = lstatAnyStamp(filepath.Clean(r.Path))
		}
	}
	for _, ext := range p.ExternalWorktrees {
		if _, ok := stamps[ext.Path]; !ok {
			stamps[ext.Path] = lstatAnyStamp(filepath.Clean(ext.Path))
		}
	}

	var evictPaths []string
	addEvict := func(path string) {
		if path != "" && !slices.Contains(evictPaths, path) {
			evictPaths = append(evictPaths, path)
		}
	}

	l.mu.Lock()
	var missCanon []string
	var missCanonSeen map[string]bool
	canonFor := make(map[string]string, len(p.Roots)+len(p.ExternalWorktrees))
	for _, r := range p.Roots {
		if ent, ok := l.hasCanonicalLocked(r.Path, stamps[r.Path], now); ok {
			canonFor[r.Path] = ent.path
		} else {
			if missCanonSeen == nil {
				missCanonSeen = map[string]bool{}
			}
			if !missCanonSeen[r.Path] {
				missCanonSeen[r.Path] = true
				missCanon = append(missCanon, r.Path)
			}
		}
	}
	for _, ext := range p.ExternalWorktrees {
		if _, ok := canonFor[ext.Path]; ok {
			continue
		}
		if ent, ok := l.hasCanonicalLocked(ext.Path, stamps[ext.Path], now); ok {
			canonFor[ext.Path] = ent.path
		} else {
			if missCanonSeen == nil {
				missCanonSeen = map[string]bool{}
			}
			if !missCanonSeen[ext.Path] {
				missCanonSeen[ext.Path] = true
				missCanon = append(missCanon, ext.Path)
			}
		}
	}
	if len(missCanon) > 0 {
		l.mu.Unlock()
		resolved := make(map[string]canonicalEntry, len(missCanon))
		for _, raw := range missCanon {
			resolved[raw] = l.resolveCanonicalStamped(raw, now)
		}
		l.mu.Lock()
		changedCanon := false
		for raw, ent := range resolved {
			if prev, had := l.canonical[raw]; had && prev.path != "" && prev.path != ent.path {
				changedCanon = true
				addEvict(raw)
				addEvict(prev.path)
			}
			l.canonical[raw] = ent
			canonFor[raw] = ent.path
		}
		if changedCanon {
			l.rev.Add(1)
		}
	}

	idle, branch := map[string]string{}, map[string]string{}
	activity := map[string]time.Time{}
	for _, src := range l.projects[p.ID] {
		if repo := l.repos[src.common]; repo != nil {
			for _, c := range repo.checkouts {
				activity[c.root.Path] = c.activity
				if v := idleOf(c, now); v != "" {
					idle[c.root.Path] = v
				}
				branch[c.root.Path] = c.root.Branch
			}
		}
	}
	out := make([]workspace.Root, 0, len(p.Roots))
	have := make(map[string]bool, len(p.Roots)*2)
	for _, r := range p.Roots {
		canon := canonFor[r.Path]
		have[r.Path] = true
		if canon != "" {
			have[canon] = true
		}
		key := r.Path
		if canon != "" {
			if _, ok := activity[canon]; ok {
				key = canon
			}
		}
		if r.Kind == discover.KindWorktree {
			if v, ok := idle[key]; ok {
				r.Idle = v
			}
			r.Branch = branch[key]
		}
		r.Activity = activity[key]
		out = append(out, r)
	}
	saved := l.saved[p.ID]
	for _, src := range l.projects[p.ID] {
		repo := l.repos[src.common]
		if repo == nil {
			continue
		}
		for _, c := range repo.checkouts {
			if have[c.root.Path] || saved[c.root.Path] {
				continue
			}
			have[c.root.Path] = true
			r := c.root
			r.Linked = src.root
			r.Idle = idle[r.Path]
			r.Activity = activity[r.Path]
			out = append(out, r)
		}
	}
	if len(p.ExternalWorktrees) == 0 {
		if prev, ok := l.external[p.ID]; ok {
			for path := range prev {
				addEvict(path)
			}
			delete(l.external, p.ID)
			l.rev.Add(1)
		}
		l.mu.Unlock()
		if len(evictPaths) > 0 && l.onEvict != nil {
			l.onEvict(evictPaths)
		}
		return out
	}

	// Phase 2: external worktrees the user showed or adopted (2026-11-10):
	// view-only roots selected one by one on the worktree page. Showing one
	// never enables its repository's other worktrees — they stay hidden until
	// selected themselves. A vanished checkout is not shown; its record stays
	// on the page so it can be released there.
	type validateInspect struct {
		path string
		ent  inspectEntry
	}
	var missInspect []string
	var toValidate []validateInspect
	var seenInspect map[string]bool
	for _, ext := range p.ExternalWorktrees {
		path := canonFor[ext.Path]
		if have[path] {
			continue
		}
		if len(p.ExternalWorktrees) > 1 {
			if seenInspect[path] {
				continue
			}
			if seenInspect == nil {
				seenInspect = make(map[string]bool, len(p.ExternalWorktrees))
			}
			seenInspect[path] = true
		}
		ent, ok := l.hasInspectLocked(path, now)
		if !ok {
			missInspect = append(missInspect, path)
		} else if ent.ok {
			toValidate = append(toValidate, validateInspect{path: path, ent: ent})
		}
	}
	if len(toValidate) > 0 || len(missInspect) > 0 {
		l.mu.Unlock()
		for _, v := range toValidate {
			if !v.ent.externalValid(v.path) {
				missInspect = append(missInspect, v.path)
			}
		}
		var probed map[string]inspectEntry
		if len(missInspect) > 0 {
			probed = make(map[string]inspectEntry, len(missInspect))
			for _, path := range missInspect {
				probed[path] = l.inspectExternal(path, now)
			}
		}
		l.mu.Lock()
		if len(missInspect) > 0 {
			changedInspect := false
			for _, path := range missInspect {
				prev, had := l.inspect[path]
				next := probed[path]
				if !had || prev.ok != next.ok || prev.root != next.root {
					changedInspect = true
				}
				if had && prev.ok && (!next.ok || prev.root.Path != next.root.Path) {
					addEvict(path)
					if prev.root.Path != "" && prev.root.Path != path {
						addEvict(prev.root.Path)
					}
					for _, ext := range p.ExternalWorktrees {
						if canonFor[ext.Path] == path && ext.Path != path {
							addEvict(ext.Path)
						}
					}
				}
				l.inspect[path] = next
			}
			if changedInspect {
				l.rev.Add(1)
			}
		}
	}

	// Reconcile l.external[p.ID] with zero allocation when unchanged.
	cur := l.external[p.ID]
	same := cur != nil && len(cur) <= len(p.ExternalWorktrees)
	if same {
		unique := 0
		for i, ext := range p.ExternalWorktrees {
			path := canonFor[ext.Path]
			if !cur[path] {
				same = false
				break
			}
			dup := false
			for j := 0; j < i; j++ {
				if canonFor[p.ExternalWorktrees[j].Path] == path {
					dup = true
					break
				}
			}
			if !dup {
				unique++
			}
		}
		if unique != len(cur) {
			same = false
		}
	}
	if !same {
		next := make(map[string]bool, len(p.ExternalWorktrees))
		for _, ext := range p.ExternalWorktrees {
			next[canonFor[ext.Path]] = true
		}
		for old := range cur {
			if !next[old] {
				addEvict(old)
			}
		}
		l.external[p.ID] = next
		l.rev.Add(1)
	}

	for _, ext := range p.ExternalWorktrees {
		path := canonFor[ext.Path]
		if have[path] {
			continue
		}
		ent, ok := l.hasInspectLocked(path, now)
		if !ok || !ent.ok {
			continue
		}
		have[path] = true
		r := ent.root
		r.External = true
		out = append(out, r)
	}
	l.mu.Unlock()
	if len(evictPaths) > 0 && l.onEvict != nil {
		l.onEvict(evictPaths)
	}
	return out
}

// StartLinkedWorktrees starts showing the Projects' repositories with their
// linked worktrees (D65). Like StartAutoContinue it is wired by the daemon,
// so plain HTTP unit tests do not run git in the background.
func (s *Server) StartLinkedWorktrees() {
	// A single loop owns full syncs. Two loops can publish an older
	// project snapshot after a newer Kick has already been handled.
	s.linked.startOnce.Do(func() {
		s.WS.SetLinked(s.linked.roots)
		s.goBG(func() { s.linked.run(s.ctx) })
	})
}

// groupBranch is the branch that may link a worktree to the same task in other
// repositories (FT105-01): none for a detached HEAD or for main, master and
// the repository's default branch (base is RepoBase's name, e.g.
// "origin/develop").
func groupBranch(raw worktrees.Linked, base string) string {
	b := raw.Branch // "" for a detached HEAD
	if b == "" || b == "main" || b == "master" || b == strings.TrimPrefix(base, "origin/") {
		return ""
	}
	return b
}
