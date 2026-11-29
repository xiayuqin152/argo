package server

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	store *workspace.Store
	hub   *watch.Hub
	now   func() time.Time
	kick  chan struct{}

	mu       sync.Mutex
	repos    map[string]*linkedRepo     // by git common directory
	projects map[string][]linkedSource  // Project ID → its repositories
	saved    map[string]map[string]bool // Project ID → canonical saved root paths
	byPath   map[string]string          // checkout path (canonical and saved spelling) → common
	// activity is one debounced timer per repository: relist asks for a
	// re-read of the linked checkout list (a commit, checkout or reset), and
	// signal asks for a {type:"worktrees"} frame afterwards (the merge
	// precheck and same-file warnings also change on those and on plain
	// working-tree edits). One timer keeps the invariant that a frame is sent
	// only after the owner's own state is current.
	activity map[string]*pendingActivity
	inspect  map[string]workspace.Root // labels by canonical path; checkouts keep their kind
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
	gitListTimeout  = 10 * time.Second
	syncWorkers     = 4
)

func newLinkedWorktrees(store *workspace.Store, hub *watch.Hub) *linkedWorktrees {
	return &linkedWorktrees{store: store, hub: hub, now: time.Now, kick: make(chan struct{}, 1),
		repos: map[string]*linkedRepo{}, projects: map[string][]linkedSource{}, saved: map[string]map[string]bool{},
		byPath: map[string]string{}, activity: map[string]*pendingActivity{}, inspect: map[string]workspace.Root{}}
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

// run resyncs once at start and after every Kick until ctx ends.
func (l *linkedWorktrees) run(ctx context.Context) {
	l.sync(ctx)
	for {
		select {
		case <-ctx.Done():
			l.mu.Lock()
			for _, p := range l.activity {
				p.timer.Stop()
			}
			l.mu.Unlock()
			return
		case <-l.kick:
			l.sync(ctx)
		}
	}
}

func canonicalPath(p string) string {
	p = filepath.Clean(p)
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// sync derives the repositories from the Projects' saved directories (each
// saved root's own git metadata names its common directory; no directory is
// scanned), lists every repository and points the hub's worktree list
// watches at exactly this set.
func (l *linkedWorktrees) sync(ctx context.Context) {
	projects, err := l.store.Projects()
	if err != nil {
		log.Printf("linked worktrees: %v", err)
		return
	}
	byProject := map[string][]linkedSource{}
	saved := map[string]map[string]bool{}
	commons := map[string]bool{}
	for _, p := range projects {
		saved[p.ID] = map[string]bool{}
		seen := map[string]bool{}
		for _, r := range p.Roots {
			real := canonicalPath(r.Path)
			saved[p.ID][real] = true
			if r.Kind == workspace.KindFolder {
				continue
			}
			c, err := discover.Inspect(real)
			if err != nil || c.Common == "" || seen[c.Common] {
				continue
			}
			seen[c.Common] = true
			commons[c.Common] = true
			byProject[p.ID] = append(byProject[p.ID], linkedSource{common: c.Common, root: r.Path})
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
			if ctx.Err() != nil {
				return
			}
			repo, err := l.list(ctx, c)
			if err != nil {
				log.Printf("linked worktrees: %s: %v", c, err)
				return
			}
			listMu.Lock()
			listed[c] = repo
			listMu.Unlock()
		}()
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	l.mu.Lock()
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
	l.reindexLocked()
	watched := make([]string, 0, len(listed))
	for c := range listed {
		watched = append(watched, c)
	}
	l.mu.Unlock()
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
	l.mu.Lock()
	known := l.repos[common] != nil
	l.mu.Unlock()
	if !known {
		return
	}
	repo, err := l.list(context.Background(), common)
	if err != nil {
		log.Printf("linked worktrees: %s: %v", common, err)
		return
	}
	l.mu.Lock()
	if l.repos[common] != nil {
		l.repos[common] = repo
		l.reindexLocked()
	}
	l.mu.Unlock()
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
	common := l.byPath[path]
	if common == "" {
		common = l.byPath[canonicalPath(path)]
	}
	l.mu.Unlock()
	if common == "" {
		return
	}
	l.refresh(common)
	l.hub.NotifyWorktrees(common)
}

// touch is told that git metadata of a watched root changed (a commit,
// checkout or reset there). The repository is re-read once the burst is over
// and a worktrees frame is pushed afterwards, whether or not the linked
// checkout list itself changed: the merge precheck answer also moves on a
// commit.
func (l *linkedWorktrees) touch(root string) {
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
	p.timer = time.AfterFunc(activityDelay, func() {
		l.mu.Lock()
		delete(l.activity, common)
		pending := *p
		l.mu.Unlock()
		if pending.relist {
			l.relist(common)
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
	before := l.repos[common]
	l.mu.Unlock()
	if before == nil {
		return
	}
	repo, err := l.list(context.Background(), common)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.repos[common] != before {
		return
	}
	l.repos[common] = repo
	l.reindexLocked()
}

func (l *linkedWorktrees) known(common string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.repos[common] != nil
}

func (l *linkedWorktrees) commonOf(root string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if common := l.byPath[root]; common != "" {
		return common
	}
	return l.byPath[canonicalPath(root)]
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
	for path := range l.inspect {
		if l.byPath[path] == "" {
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
		path := canonicalPath(raw.Path)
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

// label returns the checkout's root from its own git metadata, once per path.
func (l *linkedWorktrees) label(path string) (workspace.Root, bool) {
	l.mu.Lock()
	r, ok := l.labelLocked(path)
	l.mu.Unlock()
	return r, ok
}

// labelLocked is label for a caller that already holds l.mu.
func (l *linkedWorktrees) labelLocked(path string) (workspace.Root, bool) {
	if r, ok := l.inspect[path]; ok {
		return r, true
	}
	c, err := discover.Inspect(path)
	if err != nil {
		return workspace.Root{}, false
	}
	d := c.Root()
	r := workspace.Root{Path: path, Name: d.Name, Repo: d.Repo, Kind: d.Kind, Worktree: d.Worktree}
	l.inspect[path] = r
	return r, true
}

// adminDir is a linked worktree's administrative directory, from its .git file.
func adminDir(path string) string {
	b, err := os.ReadFile(filepath.Join(path, ".git"))
	if err != nil {
		return ""
	}
	dir, ok := strings.CutPrefix(strings.TrimSpace(string(b)), "gitdir:")
	if !ok {
		return ""
	}
	dir = strings.TrimSpace(dir)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(path, dir)
	}
	return filepath.Clean(dir)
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
// repositories. No git and no directory reads; idleness is computed from the
// cached reflog times now, so it changes with time without polling.
func (l *linkedWorktrees) roots(p workspace.Project) []workspace.Root {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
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
	have := map[string]bool{}
	for _, r := range p.Roots {
		have[r.Path] = true
		have[canonicalPath(r.Path)] = true
		if r.Kind == discover.KindWorktree {
			if v, ok := idle[r.Path]; ok {
				r.Idle = v
			}
			r.Branch = branch[r.Path]
		}
		r.Activity = activity[r.Path]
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
	// External worktrees the user showed or adopted (2026-11-10): view-only
	// roots selected one by one on the worktree page. Showing one never
	// enables its repository's other worktrees — they stay hidden until
	// selected themselves. A vanished checkout is not shown; its record stays
	// on the page so it can be released there.
	for _, ext := range p.ExternalWorktrees {
		path := canonicalPath(ext.Path)
		if have[path] {
			continue
		}
		r, ok := l.labelLocked(path)
		if !ok {
			continue
		}
		have[path] = true
		r.External = true
		out = append(out, r)
	}
	return out
}

// StartLinkedWorktrees starts showing the Projects' repositories with their
// linked worktrees (D65). Like StartAutoContinue it is wired by the daemon,
// so plain HTTP unit tests do not run git in the background.
func (s *Server) StartLinkedWorktrees() {
	s.WS.SetLinked(s.linked.roots)
	s.goBG(func() { s.linked.run(s.ctx) })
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
