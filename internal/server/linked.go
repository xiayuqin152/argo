package server

import (
	"context"
	"log"
	"os"
	"path/filepath"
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
//   - a repository's <common>/worktrees changes (the watch hub's one
//     non-recursive watch per repository, GitDebounce),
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
	rev           atomic.Uint64 // lock-free generation bumped on linked/external root changes
	ctx           context.Context
	cancel        context.CancelFunc
	wg            sync.WaitGroup

	mu        sync.Mutex
	closed    bool
	repos     map[string]*linkedRepo     // by git common directory
	projects  map[string][]linkedSource  // Project ID → its repositories
	saved     map[string]map[string]bool // Project ID → canonical saved root paths
	external  map[string]map[string]bool // Project ID → canonical external worktree paths
	byPath    map[string]string          // checkout path (canonical and saved spelling) → common
	canonical map[string]canonicalEntry  // raw path → canonical path resolution cache
	// fullSeq tracks non-file-only worktree refreshes per common directory so
	// watchFeed can tag working-tree-only notifications with scope="files"
	// without ever downgrading a real worktree list or git metadata refresh.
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
	ok        bool
	checkedAt time.Time
}

type inspectEntry struct {
	root      workspace.Root
	gitFile   fileStamp
	ok        bool
	checkedAt time.Time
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
	checkouts []linkedCheckout // `git worktree list` order, main first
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
	for common, p := range l.activity {
		delete(l.activity, common)
		if p.timer != nil && p.timer.Stop() {
			l.wg.Done()
		}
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

func (l *linkedWorktrees) snapshotFullSeq() map[string]uint64 {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make(map[string]uint64, len(l.fullSeq))
	for k, v := range l.fullSeq {
		out[k] = v
	}
	return out
}

func (l *linkedWorktrees) fullSignalSeq(common string) uint64 {
	if l == nil || common == "" {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.fullSeq[common]
}

func (l *linkedWorktrees) markFullSignalLocked(common string) {
	if common == "" {
		return
	}
	if l.fullSeq == nil {
		l.fullSeq = map[string]uint64{}
	}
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

func (l *linkedWorktrees) inspectRoot(path string) (workspace.Root, bool) {
	c, err := l.inspectFn(path)
	if err != nil {
		return workspace.Root{}, false
	}
	d := c.Root()
	return workspace.Root{Path: path, Name: d.Name, Repo: d.Repo, Kind: d.Kind, Worktree: d.Worktree}, true
}

func (l *linkedWorktrees) hasCanonicalLocked(raw string, now time.Time) (canonicalEntry, bool) {
	ent, ok := l.canonical[raw]
	if !ok {
		return canonicalEntry{}, false
	}
	if !ent.ok && now.Sub(ent.checkedAt) >= inspectMissTTL {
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
	defer l.mu.Unlock()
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
			delete(l.canonical, k)
		}
	}
	ext := l.external[projectID]
	for p := range targets {
		delete(l.inspect, p)
		if ext != nil {
			delete(ext, p)
		}
	}
	if ext != nil && len(ext) == 0 {
		delete(l.external, projectID)
	}
	l.rev.Add(1)
}

func (l *linkedWorktrees) evictDroppedCheckoutsLocked(prev, next *linkedRepo) {
	if prev == nil {
		return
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
		return
	}
	for k, ent := range l.canonical {
		if dropped[k] || (ent.path != "" && dropped[ent.path]) {
			delete(l.canonical, k)
		}
	}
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
			real, ok := l.resolveCanonical(r.Path)
			canonical[r.Path] = canonicalEntry{path: real, ok: ok, checkedAt: l.now()}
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
				real, ok := l.resolveCanonical(ext.Path)
				canonical[ext.Path] = canonicalEntry{path: real, ok: ok, checkedAt: l.now()}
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
		r, ok := l.inspectRoot(path)
		extInspected[path] = inspectEntry{root: r, ok: ok, checkedAt: l.now()}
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
	changed := map[string]bool{}
	for c, repo := range listed {
		if !sameCheckouts(l.repos[c], repo, l.now()) {
			changed[c] = true
		}
	}
	for c := range l.repos {
		if listed[c] == nil {
			changed[c] = true
		}
	}
	l.repos = listed
	l.projects = byProject
	l.saved = saved
	l.external = external
	for k, ent := range l.canonical {
		if _, keep := canonical[k]; !keep && ent.checkedAt.Before(syncStart) {
			delete(l.canonical, k)
		}
	}
	for k, ent := range canonical {
		l.canonical[k] = ent
	}
	for path, ent := range extInspected {
		l.inspect[path] = ent
	}
	l.reindexLocked()
	l.rev.Add(1)
	for c := range changed {
		l.markFullSignalLocked(c)
	}
	watched := make([]string, 0, len(listed))
	for c := range listed {
		watched = append(watched, c)
	}
	l.mu.Unlock()
	if l.onRefresh != nil {
		l.onRefresh()
	}
	if err := l.hub.WatchWorktrees(watched); err != nil {
		log.Printf("linked worktrees: %v", err)
	}
	for c := range changed {
		l.hub.NotifyWorktrees(c)
	}
}

// refresh is the hub's OnWorktrees: re-list one repository. The hub pushes
// the frame itself afterwards.
func (l *linkedWorktrees) refresh(common string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.closed || l.repos[common] == nil {
		l.mu.Unlock()
		return
	}
	l.wg.Add(1)
	ctx := l.ctx
	l.mu.Unlock()
	defer l.wg.Done()

	if ctx.Err() != nil {
		return
	}
	repo, err := l.list(ctx, common)
	if err != nil || ctx.Err() != nil {
		if err != nil && ctx.Err() == nil {
			log.Printf("linked worktrees: %s: %v", common, err)
		}
		return
	}
	l.mu.Lock()
	refreshed := false
	if !l.closed {
		if prev := l.repos[common]; prev != nil {
			l.evictDroppedCheckoutsLocked(prev, repo)
			l.repos[common] = repo
			l.reindexLocked()
			l.rev.Add(1)
			l.markFullSignalLocked(common)
			refreshed = true
		}
	}
	l.mu.Unlock()
	if refreshed && l.onRefresh != nil {
		l.onRefresh()
	}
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
			delete(l.canonical, k)
		}
	}
	l.rev.Add(1)
	l.mu.Unlock()
	if common == "" {
		if l.onRefresh != nil {
			l.onRefresh()
		}
		return
	}
	l.refresh(common)
	if l.known(common) {
		l.hub.NotifyWorktrees(common)
	}
}

// touch is told that git metadata of a watched root changed (a commit,
// checkout or reset there). The repository is re-read once the burst is over
// and a worktrees frame is pushed afterwards, whether or not the linked
// checkout list itself changed: the merge precheck answer also moves on a
// commit.
func (l *linkedWorktrees) touch(root string) {
	if l == nil {
		return
	}
	common := l.commonOf(root)
	if common == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.scheduleLocked(common, true, true)
}

// scheduleLocked merges one more request into the repository's pending
// activity, (re)arming its single timer. relist re-reads the linked checkout
// list; signal pushes a {type:"worktrees"} frame afterwards. The frame is
// always sent after the re-read, so the owner's state is current before any
// page is told to read it.
func (l *linkedWorktrees) scheduleLocked(common string, relist, signal bool) {
	if l.closed {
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
	l.wg.Add(1)
	p.timer = time.AfterFunc(delay, func() {
		defer l.wg.Done()
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return
		}
		if l.activity[common] == p {
			delete(l.activity, common)
		}
		pending := *p
		l.mu.Unlock()
		if pending.relist {
			l.relist(common)
			l.mu.Lock()
			if !l.closed && l.repos[common] != nil {
				l.markFullSignalLocked(common)
			}
			l.mu.Unlock()
		}
		if pending.signal && l.known(common) {
			l.hub.NotifyWorktrees(common)
		}
	})
}

// relist re-reads one repository and keeps the result only when nothing else
// superseded it meanwhile.
func (l *linkedWorktrees) relist(common string) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	before := l.repos[common]
	ctx := l.ctx
	l.mu.Unlock()
	if before == nil || ctx.Err() != nil {
		return
	}
	repo, err := l.list(ctx, common)
	if err != nil || ctx.Err() != nil {
		return
	}
	l.mu.Lock()
	if l.closed || l.repos[common] != before {
		l.mu.Unlock()
		return
	}
	l.evictDroppedCheckoutsLocked(before, repo)
	l.repos[common] = repo
	l.reindexLocked()
	l.rev.Add(1)
	l.mu.Unlock()
	if l.onRefresh != nil {
		l.onRefresh()
	}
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
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ""
	}
	if common := l.byPath[root]; common != "" {
		l.mu.Unlock()
		return common
	}
	if ent, ok := l.hasCanonicalLocked(root, now); ok {
		common := l.byPath[ent.path]
		l.mu.Unlock()
		return common
	}
	l.mu.Unlock()
	real, ok := l.resolveCanonical(root)
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ""
	}
	l.canonical[root] = canonicalEntry{path: real, ok: ok, checkedAt: now}
	common := l.byPath[real]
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

// inProject reports whether common is one of the Project's repositories.
func (l *linkedWorktrees) inProject(common, projectID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, src := range l.projects[projectID] {
		if src.common == common {
			return true
		}
	}
	return false
}

// list reads one repository: `git worktree list`, the base and the branches
// merged into it (three or four git processes in the common directory, which
// works even when the checkout that named the repository is gone), and each
// checkout's reflog time.
func (l *linkedWorktrees) list(ctx context.Context, common string) (*linkedRepo, error) {
	if l.listFn != nil {
		return l.listFn(ctx, common)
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
		if out, err := gitx.Run(ctx, common, nil, "for-each-ref", "--merged="+baseCommit, "--format=%(refname:short)", "refs/heads/"); err == nil {
			for _, b := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if b != "" {
					merged[b] = true
				}
			}
		}
	}
	repo := &linkedRepo{}
	for _, raw := range raws {
		if raw.Bare || raw.Prunable {
			continue
		}
		path, _ := l.resolveCanonical(raw.Path)
		root, ok := l.label(path)
		if !ok {
			continue
		}
		admin := common
		if !raw.Main {
			admin = adminDir(path)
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
	stamp := statStamp(filepath.Join(path, ".git"))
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

// adminDir is a linked worktree's administrative directory, from its .git file.
func adminDir(path string) string {
	raw, ok := gitx.ReadGitFile(filepath.Join(path, ".git"))
	if !ok {
		return ""
	}
	dir, _ := gitx.ParseGitFile(path, raw)
	return dir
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
	l.mu.Lock()
	// Phase 1: canonical paths for saved roots and external worktrees.
	var missCanon []string
	var missCanonSeen map[string]bool
	canonFor := make(map[string]string, len(p.Roots)+len(p.ExternalWorktrees))
	for _, r := range p.Roots {
		if ent, ok := l.hasCanonicalLocked(r.Path, now); ok {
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
		if ent, ok := l.hasCanonicalLocked(ext.Path, now); ok {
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
			real, ok := l.resolveCanonical(raw)
			resolved[raw] = canonicalEntry{path: real, ok: ok, checkedAt: now}
		}
		l.mu.Lock()
		for raw, ent := range resolved {
			l.canonical[raw] = ent
			canonFor[raw] = ent.path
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
		if _, ok := l.external[p.ID]; ok {
			delete(l.external, p.ID)
			l.rev.Add(1)
		}
		l.mu.Unlock()
		return out
	}

	// Phase 2: external worktrees the user showed or adopted (2026-11-10):
	// view-only roots selected one by one on the worktree page. Showing one
	// never enables its repository's other worktrees — they stay hidden until
	// selected themselves. A vanished checkout is not shown; its record stays
	// on the page so it can be released there.
	var missInspect []string
	var missInspectSeen map[string]bool
	for _, ext := range p.ExternalWorktrees {
		path := canonFor[ext.Path]
		if have[path] {
			continue
		}
		if _, ok := l.hasInspectLocked(path, now); !ok {
			if missInspectSeen == nil {
				missInspectSeen = map[string]bool{}
			}
			if !missInspectSeen[path] {
				missInspectSeen[path] = true
				missInspect = append(missInspect, path)
			}
		}
	}
	var probed map[string]inspectEntry
	if len(missInspect) > 0 {
		probed = make(map[string]inspectEntry, len(p.ExternalWorktrees))
		for _, ext := range p.ExternalWorktrees {
			path := canonFor[ext.Path]
			if have[path] {
				continue
			}
			if ent, ok := l.hasInspectLocked(path, now); ok {
				probed[path] = ent
			}
		}
		l.mu.Unlock()
		for _, path := range missInspect {
			r, ok := l.inspectRoot(path)
			probed[path] = inspectEntry{root: r, ok: ok, checkedAt: now}
		}
		l.mu.Lock()
		changedInspect := false
		for _, path := range missInspect {
			prev, had := l.inspect[path]
			next := probed[path]
			if !had || prev.ok != next.ok || prev.root.Path != next.root.Path {
				changedInspect = true
			}
			l.inspect[path] = next
		}
		if changedInspect {
			l.rev.Add(1)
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
		l.external[p.ID] = next
		l.rev.Add(1)
	}

	for _, ext := range p.ExternalWorktrees {
		path := canonFor[ext.Path]
		if have[path] {
			continue
		}
		ent, ok := l.hasInspectLocked(path, now)
		if !ok && probed != nil {
			ent, ok = probed[path]
		}
		if !ok || !ent.ok {
			continue
		}
		have[path] = true
		r := ent.root
		r.External = true
		out = append(out, r)
	}
	l.mu.Unlock()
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
