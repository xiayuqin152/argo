package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/agent/store"
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

// GET /api/tasks?ws=<id> lists workspace tasks, optionally restricted to a
// Lead's team (teamRun) and direct delegating execution (parentTaskId). It only
// reads task records and never reconciles, drains or signals anything.

// taskRow is one task of GET /api/tasks.
type taskRow struct {
	ID            string            `json:"id"`
	TaskID        string            `json:"taskID"`
	Name          string            `json:"name"`
	Team          string            `json:"team,omitempty"`
	Priority      string            `json:"priority,omitempty"` // FT109-01: "high" or normal
	Run           string            `json:"run,omitempty"`      // the leader run it belongs to, if any
	ParentTaskID  *string           `json:"parentTaskId"`       // delegating execution; empty: Lead, null: unrecorded
	Depth         *int              `json:"depth"`
	CLI           string            `json:"cli"`
	Model         string            `json:"model,omitempty"`
	Role          string            `json:"role,omitempty"`
	Autonomy      string            `json:"autonomy"`
	State         string            `json:"state"`
	Outcome       string            `json:"outcome"`
	QueueReason   string            `json:"queueReason,omitempty"`
	QueueMessage  string            `json:"queueMessage,omitempty"`
	BlockedReason string            `json:"blockedReason,omitempty"`
	Error         string            `json:"error,omitempty"`
	ErrorSummary  string            `json:"errorSummary,omitempty"` // Error for people (apierr); "" when Error is one
	ErrorCode     string            `json:"errorCode,omitempty"`
	Gateway       bool              `json:"gateway,omitempty"`
	Progress      string            `json:"progress,omitempty"`
	Summary       string            `json:"summary,omitempty"` // the worker report's summary
	Ask           string            `json:"ask,omitempty"`     // FT20-05: the question or blockers it waits on
	Workdir       string            `json:"workdir"`
	Worktree      *taskWorktreeView `json:"worktree,omitempty"` // FT30-03: its base distance
	Prev          string            `json:"prev,omitempty"`
	AutoLimit     int               `json:"autoLimit,omitempty"`
	AutoRound     int               `json:"autoRound,omitempty"`
	AutoPending   bool              `json:"autoPending,omitempty"`
	AutoNext      string            `json:"autoNext,omitempty"`
	AutoError     string            `json:"autoError,omitempty"`
	ScopeError    string            `json:"scopeError,omitempty"` // D75: runs without its own scope
	Created       time.Time         `json:"created"`
	Started       *time.Time        `json:"started,omitempty"`
	Finished      *time.Time        `json:"finished,omitempty"`
	// Check is Argo's check of the task in the team card's terms (FT136-03,
	// 任务进度); absent when the task has none.
	Check *taskRowCheck `json:"check,omitempty"`
}

type taskRowCheck struct {
	State    string `json:"state"`
	ExitCode *int   `json:"exitCode,omitempty"`
}

// taskIndex caches recent metadata by file stamp. Old records keep just
// round identity and stamps. Confirmable checks are probed on each list,
// other old records periodically or for an outstanding continuation.
type taskIndex struct {
	mu      sync.Mutex
	nextGen uint64
	taskRecords
	where map[string]fileStamp // non-symlink entries keyed by real path and validated by parent

	historyOnce sync.Once
	historyID   string // per-server cursor namespace

	listCacheMu   sync.Mutex
	listCache     map[taskListCacheKey]taskListCacheEntry
	listCacheKeys []taskListCacheKey
}

// Once published, a scan's maps are immutable. Overlapping requests can
// share them while reading and projecting their own results without locks.
type taskRecords struct {
	generation   uint64
	dir          string
	dirStamp     taskDirStamp
	dirValid     bool
	known        map[string]*taskEntry // active / recent (!old) readable tasks
	oldIDs       map[string]oldTask    // ended tasks older than recentTasks (full TaskMeta evicted)
	oldIDsHash   [sha256.Size]byte     // precomputed digest of oldIDs so 10s polls skip 5k-key sort+hash
	oldIDsHashed bool
	oldCheckIDs  map[string]bool       // oldIDs whose default check can be confirmed or retried
	oldRefreshAt time.Time
	pendingIDs   map[string]struct{} // mid-creation or broken task IDs to re-stat even without ReadDir
}

type taskDirStamp struct {
	ino  uint64
	size int64
	mod  int64
	mode os.FileMode
}

type taskEntry struct {
	stamp fileStamp
	meta  providers.TaskMeta
}

type oldTask struct {
	stamp    fileStamp
	family   string
	created  time.Time
	autoPrev string // only automatic successors can be needed outside the window
}

type taskWindow struct {
	tasks        []providers.TaskMeta
	broken       map[string]error
	oldIDs       map[string]oldTask
	oldIDsHash   [sha256.Size]byte
	oldIDsHashed bool
	successors   []providers.TaskMeta // includes ended successors outside the window
	entries      []*taskEntry         // parallel to tasks, for the response cache fingerprint
}

// recentTasks is how long an ended task stays in GET /api/tasks (the
// sidebar's window, web/js/bgtasks-model.js RECENT_MS).
const recentTasks = 24 * time.Hour

// taskListDirMtimeGuard prevents skipping os.ReadDir while TasksDir's mtime
// could still sit inside the same filesystem timestamp granularity tick.
const taskListDirMtimeGuard = 2 * time.Second

// Metadata can change without changing TasksDir's stamp. Revisit settled
// history less often than regular polls to pick up those changes as well.
const taskListOldRefreshInterval = 30 * time.Second

// old reports a task that ended longer than recentTasks ago.
func old(t providers.TaskMeta, now time.Time) bool {
	if !t.Ended() || t.AutoPending {
		return false
	}
	end := t.Created
	if t.Finished != nil {
		end = *t.Finished
	}
	return now.Sub(end) > recentTasks
}

func taskDirStampOf(info os.FileInfo) taskDirStamp {
	st := taskDirStamp{size: info.Size(), mod: info.ModTime().UnixNano(), mode: info.Mode()}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok && sys != nil {
		st.ino = uint64(sys.Ino)
	}
	return st
}

// list returns the readable task records that are active, recent or waiting
// on the user, and the ones that could not be read.
func (x *taskIndex) list() ([]providers.TaskMeta, []string, error) {
	window, err := x.scan(context.Background())
	return window.tasks, slices.Collect(maps.Keys(window.broken)), err
}

func (x *taskIndex) scan(ctx context.Context) (taskWindow, error) {
	dir, err := providers.TasksDir()
	if err != nil {
		return taskWindow{}, err
	}
	x.mu.Lock()
	x.nextGen++
	next := taskRecords{dir: dir, generation: x.nextGen}
	prev := x.taskRecords
	x.mu.Unlock()
	if prev.dir != dir {
		prev = taskRecords{}
	}

	// Publish the entire scan, including the refresh deadline, only on
	// success. A slow read cannot demote a newly requeued task to old.
	publish := func(window taskWindow) (taskWindow, error) {
		x.mu.Lock()
		defer x.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return taskWindow{}, err
		}
		if next.generation > x.generation {
			x.taskRecords = next
		}
		return window, nil
	}
	dirInfo, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return publish(taskWindow{})
	}
	if err != nil {
		return taskWindow{}, err
	}
	now := time.Now()
	stamp := taskDirStampOf(dirInfo)
	settled := now.Sub(dirInfo.ModTime()) >= taskListDirMtimeGuard
	refresh := !now.Before(prev.oldRefreshAt)
	toCheck := make([]string, 0, len(prev.known)+len(prev.pendingIDs))
	reuseOld := prev.dirValid && prev.dirStamp == stamp && settled
	if !reuseOld {
		entries, err := readTaskDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			return publish(taskWindow{})
		}
		if err != nil {
			return taskWindow{}, err
		}
		next.oldIDs = make(map[string]oldTask, len(prev.oldIDs))
		next.oldCheckIDs = make(map[string]bool, len(prev.oldCheckIDs))
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			id := e.Name()
			if past, ok := prev.oldIDs[id]; ok {
				next.oldIDs[id] = past
				if prev.oldCheckIDs[id] {
					next.oldCheckIDs[id] = true
				} else if !refresh {
					continue
				}
			}
			toCheck = append(toCheck, id)
		}
	} else {
		next.oldIDs, next.oldCheckIDs = prev.oldIDs, prev.oldCheckIDs
		next.oldIDsHash, next.oldIDsHashed = prev.oldIDsHash, prev.oldIDsHashed
		toCheck = slices.AppendSeq(toCheck, maps.Keys(prev.known))
		toCheck = slices.AppendSeq(toCheck, maps.Keys(prev.pendingIDs))
		if refresh {
			toCheck = slices.AppendSeq(toCheck, maps.Keys(prev.oldIDs))
		} else {
			toCheck = slices.AppendSeq(toCheck, maps.Keys(prev.oldCheckIDs))
		}
	}
	next.dirStamp, next.dirValid = stamp, settled
	next.oldRefreshAt = prev.oldRefreshAt
	if refresh {
		next.oldRefreshAt = now.Add(taskListOldRefreshInterval)
	}
	next.known = make(map[string]*taskEntry, len(prev.known))
	next.pendingIDs = make(map[string]struct{})
	// A regular poll can share the evicted records until one changes.
	editOld := func() {
		next.oldIDsHashed = false
		if reuseOld {
			next.oldIDs, next.oldCheckIDs = maps.Clone(prev.oldIDs), maps.Clone(prev.oldCheckIDs)
			reuseOld = false
		}
	}

	window := taskWindow{
		tasks:   make([]providers.TaskMeta, 0, len(prev.known)),
		entries: make([]*taskEntry, 0, len(prev.known)),
	}
	pendingAuto := false
	check := func(id string, needSuccessor bool) {
		// IDs come from directory entries in this exact TasksDir, not a request.
		info, err := statTaskMeta(filepath.Join(dir, id, "meta.json"))
		stamp := stampFromInfo(info)
		past, wasOld := prev.oldIDs[id]
		if wasOld && err == nil && past.stamp == stamp && !needSuccessor {
			return
		}
		if wasOld {
			editOld()
			delete(next.oldIDs, id)
			delete(next.oldCheckIDs, id)
		}
		if err != nil {
			next.pendingIDs[id] = struct{}{}
			return // being created or temporarily unreadable
		}
		entry := prev.known[id]
		if entry == nil || entry.stamp != stamp {
			meta, err := providers.ReadTaskReadOnly(id)
			if err != nil {
				if window.broken == nil {
					window.broken = make(map[string]error)
				}
				window.broken[id] = err
				next.pendingIDs[id] = struct{}{}
				return
			}
			entry = &taskEntry{stamp: stamp, meta: meta}
		}
		t := &entry.meta
		var autoPrev string
		if t.Prev != "" && t.Resume && t.AutoReason != "" {
			autoPrev = t.Prev
			window.successors = append(window.successors, *t)
		}
		// Confirming a check starts a runner with the task's original end time.
		if old(*t, now) && !providers.TaskWaitsOnUser(*t) && !providers.CheckInProgress(*t) {
			editOld()
			next.oldIDs[id] = oldTask{stamp: stamp, family: providers.FamilyID(*t), created: t.Created, autoPrev: autoPrev}
			if t.Outcome == providers.OutcomeReportedDone && providers.CheckAwaitsConfirm(*t) {
				next.oldCheckIDs[id] = true
			}
			return
		}
		pendingAuto = pendingAuto || t.AutoPending
		next.known[id] = entry
		window.tasks = append(window.tasks, *t)
		window.entries = append(window.entries, entry)
	}
	for _, id := range toCheck {
		if err := ctx.Err(); err != nil {
			return taskWindow{}, err
		}
		check(id, false)
	}
	// An ended successor may have aged out. Complete only those pairs,
	// never re-read a round already collected for the response.
	if pendingAuto {
		for id, past := range prev.oldIDs {
			if past.autoPrev == "" || next.oldIDs[id].stamp != past.stamp {
				continue
			}
			if parent := next.known[past.autoPrev]; parent != nil && parent.meta.AutoPending {
				check(id, true)
			}
		}
	}
	if !next.oldIDsHashed {
		next.oldIDsHash = hashOldTaskIDs(next.oldIDs)
		next.oldIDsHashed = true
	}
	window.oldIDs = next.oldIDs
	window.oldIDsHash = next.oldIDsHash
	window.oldIDsHashed = true
	return publish(window)
}

func hashOldTaskIDs(oldIDs map[string]oldTask) [sha256.Size]byte {
	f := taskListFingerprint{buf: make([]byte, 0, 64+len(oldIDs)*96)}
	keys := slices.Sorted(maps.Keys(oldIDs))
	f.u64(uint64(len(keys)))
	for _, id := range keys {
		past := oldIDs[id]
		f.str(id)
		f.stamp(past.stamp)
		f.str(past.family)
		f.i64(past.created.UnixNano())
		f.str(past.autoPrev)
	}
	return sha256.Sum256(f.buf)
}

// statTaskMeta is os.Lstat of a task's meta.json; a variable so a test can
// count the reads.
var statTaskMeta = os.Lstat

// readTaskDir is os.ReadDir of TasksDir; a variable so a test can verify
// unchanged directories skip ReadDir.
var readTaskDir = os.ReadDir

// taskLocation is os.Lstat of a task directory entry; a variable so a test
// can count the checks that miss the cache.
var taskLocation = os.Lstat

const maxTaskLocations = 8192

// A list resolves the workspace roots and each shared parent once. Only
// ordinary entries in settled parents survive the request. Symlinks and
// missing entries are checked afresh.
type taskLocations struct {
	index     *taskIndex
	now       time.Time
	roots     []resolvedRoot
	parents   map[string]taskLocationParent
	seen      map[string]bool
	last      string
	lastMatch bool

	wsID            string
	siblings        map[string]bool
	parent          *string         // nil: any parent, "": explicitly delegated by the Lead
	teamRuns        map[string]bool // nil for a workspace-wide query
	owners          map[string]taskRunOwner
	scopeIncomplete bool
}

type taskRunOwner struct {
	local bool
	cwd   string
}

type taskLocationParent struct {
	real   string
	stamp  fileStamp
	inside bool
}

func (x *taskIndex) locations(ws workspace.Workspace) taskLocations {
	return taskLocations{
		index: x, now: time.Now(), wsID: ws.ID, roots: resolveWorkspaceRoots(ws, nil),
		owners:  make(map[string]taskRunOwner),
		parents: make(map[string]taskLocationParent),
	}
}

func (l *taskLocations) includes(t *providers.TaskMeta) bool {
	if l.parent != nil && (t.ParentTaskID == nil || *l.parent != *t.ParentTaskID) {
		return false
	}
	if l.teamRuns != nil && !l.teamRuns[t.Run] {
		return false
	}
	inside, _ := matchTaskWorkspace(t, l.wsID, func(path string) (bool, error) {
		return l.contains(path), nil
	})
	if !inside || l.teamRuns != nil || t.Run == "" {
		return inside
	}
	// A shared working directory alone cannot override a recorded owner.
	// Legacy runs with no manifest or workspace still use directory scope.
	owner, seen := l.owners[t.Run]
	if !seen {
		m, err := store.ManifestReadOnly(t.Run)
		switch {
		case err != nil && !errors.Is(err, os.ErrNotExist):
			l.scopeIncomplete = true
		case m.WorkspaceID == "" || m.WorkspaceID == l.wsID:
			owner.local = true
		case !l.siblings[m.WorkspaceID]:
			owner.cwd = m.CWD
		}
		l.owners[t.Run] = owner
	}
	// A run launched in a separate checkout leaves history at the source
	// even after removal. Sharing the source alone does not grant ownership.
	w := t.Worktree
	return owner.local || w != nil && filepath.IsAbs(w.Path) && workspace.Within(owner.cwd, w.Path) && l.contains(w.Repo)
}

func (l *taskLocations) scoped() bool { return l.teamRuns != nil || l.parent != nil }

func matchTaskWorkspace(t *providers.TaskMeta, wsID string, contains func(string) (bool, error)) (bool, error) {
	if t.WorkspaceID != "" && t.WorkspaceID != wsID {
		return false, nil
	}
	w := t.Worktree
	if w == nil {
		return contains(t.Workdir)
	}
	// The source retains the task's history after its checkout is removed.
	inside, err := contains(w.Repo)
	if inside || err != nil || w.RemovedAt != nil {
		return inside, err
	}
	inside, err = contains(w.Path)
	if !inside || err != nil {
		return false, err
	}
	checkout, err := filepath.EvalSymlinks(filepath.Clean(w.Path))
	if err != nil {
		return false, nil
	}
	if checkout != w.Path {
		inside, err = contains(checkout)
	}
	return inside && err == nil && taskCheckoutMatches(w, checkout), err
}

// A reused path only places the task if it still holds its recorded checkout.
func taskCheckoutMatches(w *providers.TaskWorktree, checkout string) bool {
	if !filepath.IsAbs(w.Repo) || w.Branch == "" {
		return false
	}
	admin, common, ok := gitx.Dirs(checkout)
	if !ok || admin == common || !w.MatchesCheckoutPath(checkout, admin) || !gitx.IsGitDir(admin, common) {
		return false
	}
	if w.CheckoutID != "" {
		id, err := gitx.WorktreeIDFromDirs(checkout, admin, common)
		if err != nil || id != w.CheckoutID {
			return false
		}
	}
	head, ok := gitx.ReadGitFile(filepath.Join(admin, "HEAD"))
	ref, symbolic := strings.CutPrefix(string(head), "ref:")
	if !ok || !symbolic || strings.TrimSpace(ref) != "refs/heads/"+w.Branch {
		return false
	}
	// A copied .git file can point to the right branch from an unrelated directory.
	backlink, ok := gitx.ReadGitFile(filepath.Join(admin, "gitdir"))
	if !ok {
		return false
	}
	target, _, ok := gitx.ParseGitPath(admin, backlink, "")
	if !ok {
		return false
	}
	if real, err := filepath.EvalSymlinks(target); err != nil || real != filepath.Join(checkout, ".git") {
		return false
	}
	_, repoCommon, ok := gitx.Dirs(w.Repo)
	if !ok {
		repoCommon = w.Repo // bare primary
	}
	return sameGitDir(common, repoCommon)
}

func (l *taskLocations) contains(cwd string) bool {
	if len(l.roots) == 0 || !filepath.IsAbs(cwd) {
		return false
	}
	if cwd == l.last {
		return l.lastMatch
	}
	if in, ok := l.seen[cwd]; ok {
		return in
	}
	in, settled := l.match(filepath.Clean(cwd))
	l.last, l.lastMatch = cwd, in
	if !settled && len(l.seen) < maxTaskLocations {
		if l.seen == nil {
			l.seen = make(map[string]bool)
		}
		l.seen[cwd] = in
	}
	return in
}

func (l *taskLocations) inRoots(real string) bool {
	if real == "" {
		return false
	}
	for _, root := range l.roots {
		if root.real == string(filepath.Separator) || workspace.Within(real, root.real) {
			return true
		}
	}
	return false
}

func (l *taskLocations) match(cwd string) (inside, settled bool) {
	dir := filepath.Dir(cwd)
	parent, ok := l.parents[dir]
	if !ok {
		if real, ok := resolveBackgroundCWD(context.Background(), dir); ok {
			parent.real = real
			parent.inside = l.inRoots(real)
			stamp := statAnyStamp(real)
			// A directory can become a symlink within the same parent
			// timestamp tick. Save entries only after that tick has passed.
			if l.now.Sub(time.Unix(0, stamp.mod)) >= taskListDirMtimeGuard &&
				l.now.Sub(time.Unix(stamp.ctimeSec, stamp.ctimeNsec)) >= taskListDirMtimeGuard {
				parent.stamp = stamp
			}
		}
		if len(l.parents) < maxTaskLocations {
			l.parents[dir] = parent
		}
	}
	if parent.real == "" {
		return false, false
	}
	real := cwd
	if parent.real != dir {
		real = filepath.Join(parent.real, filepath.Base(cwd))
	}
	settled = parent.stamp.ino != 0
	if settled {
		l.index.mu.Lock()
		stamp, cached := l.index.where[real]
		l.index.mu.Unlock()
		if cached && stamp == parent.stamp {
			return parent.inside || l.inRoots(real), true
		}
	}
	info, err := taskLocation(real)
	if err != nil {
		return false, false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		real, _ = resolveBackgroundCWD(context.Background(), cwd)
		return l.inRoots(real), false
	}
	if settled {
		l.index.rememberLocation(real, parent.stamp)
	}
	return parent.inside || l.inRoots(real), settled
}

func (x *taskIndex) rememberLocation(path string, stamp fileStamp) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.where == nil {
		x.where = make(map[string]fileStamp)
	}
	if _, exists := x.where[path]; !exists && len(x.where) >= maxTaskLocations {
		for key := range x.where {
			delete(x.where, key)
			break
		}
	}
	x.where[path] = stamp
}

// maxTaskRows bounds GET /api/tasks.
const maxTaskRows = 200

func taskInWorkspace(ws workspace.Workspace, t providers.TaskMeta) bool {
	inside, _ := taskInWorkspaceContext(context.Background(), ws, t)
	return inside
}

// An answer or restart can age out while the original question is still
// pinned. Consult only the cached round keys, never reopen old records.
func (w taskWindow) latestVisibleRounds() map[string]*providers.TaskMeta {
	latest := providers.LatestTaskRounds(w.tasks)
	for id, past := range w.oldIDs {
		if t := latest[past.family]; t != nil && providers.CompareTaskRounds(past.created, id, t.Created, t.ID) > 0 {
			delete(latest, past.family)
		}
	}
	return latest
}

// GET /api/tasks responses are cached per query scope. A hit still runs the
// scan and re-verifies every input the previous response depended on: task
// file stamps, workspace roots, included-location representatives, worktree
// ref distances, liveness-sensitive row facts and capacity. When all of them
// are unchanged the exact encoded body and ETag are served without projecting
// rows, encoding JSON or hashing again.
const (
	maxTaskListCacheEntries = 32
	maxTaskListCacheBody    = 8 << 20
)

type taskListCacheKey struct {
	wsID       string
	parentSet  bool
	parent     string
	teamRunSet bool
	teamRun    string
}

// taskListIncludeKey is every task field locations.includes reads. Tasks
// sharing one key always share its workspace-visibility answer.
type taskListIncludeKey struct {
	hasParent    bool
	parent       string
	run          string
	workspaceID  string
	workdir      string
	hasWorktree  bool
	wtRepo       string
	wtBranch     string
	wtPath       string
	wtGitDir     string
	wtCheckoutID string
	wtAdopted    bool
	wtRemoved    bool
}

func taskListIncludeKeyOf(t *providers.TaskMeta) taskListIncludeKey {
	k := taskListIncludeKey{run: t.Run, workspaceID: t.WorkspaceID, workdir: t.Workdir}
	if t.ParentTaskID != nil {
		k.hasParent, k.parent = true, *t.ParentTaskID
	}
	if w := t.Worktree; w != nil {
		k.hasWorktree = true
		k.wtRepo, k.wtBranch, k.wtPath = w.Repo, w.Branch, w.Path
		k.wtGitDir, k.wtCheckoutID, k.wtAdopted = w.GitDir, w.CheckoutID, w.Adopted
		k.wtRemoved = w.RemovedAt != nil
	}
	return k
}

func (k taskListIncludeKey) task() providers.TaskMeta {
	m := providers.TaskMeta{Run: k.run, WorkspaceID: k.workspaceID, Workdir: k.workdir}
	if k.hasParent {
		parent := k.parent
		m.ParentTaskID = &parent
	}
	if k.hasWorktree {
		w := &providers.TaskWorktree{
			Repo: k.wtRepo, Branch: k.wtBranch, Path: k.wtPath,
			GitDir: k.wtGitDir, CheckoutID: k.wtCheckoutID, Adopted: k.wtAdopted,
		}
		if k.wtRemoved {
			removed := time.Unix(0, 0).UTC()
			w.RemovedAt = &removed
		}
		m.Worktree = w
	}
	return m
}

type taskListIncludeRep struct {
	key      taskListIncludeKey
	included bool
}

type taskListRefKey struct {
	repo, base, branch string
}

type taskListRefCheck struct {
	key  taskListRefKey
	dist taskDistance
}

// taskListAutoCheck re-runs AutoStateLookup on a cached hit: a pending
// automatic continuation depends on its runner still being alive.
type taskListAutoCheck struct {
	meta    providers.TaskMeta
	pending bool
	autoErr string
}

// taskListCheckCheck re-runs TaskCheckSnapshot on a cached hit: a running or
// unstarted check depends on its runner still being alive.
type taskListCheckCheck struct {
	meta        providers.TaskMeta
	state       string
	hasExitCode bool
	exitCode    int
}

type taskListCacheEntry struct {
	fingerprint     [sha256.Size]byte
	body            []byte
	etag            string
	reps            []taskListIncludeRep
	refs            []taskListRefCheck
	autoChecks      []taskListAutoCheck
	checkChecks     []taskListCheckCheck
	scopeIncomplete bool
}

func (x *taskIndex) cachedTaskList(key taskListCacheKey, fp [sha256.Size]byte) (taskListCacheEntry, bool) {
	x.listCacheMu.Lock()
	defer x.listCacheMu.Unlock()
	entry, ok := x.listCache[key]
	if !ok || entry.fingerprint != fp {
		return taskListCacheEntry{}, false
	}
	return entry, true
}

func (x *taskIndex) storeTaskList(key taskListCacheKey, entry taskListCacheEntry) {
	if len(entry.body) > maxTaskListCacheBody {
		return
	}
	x.listCacheMu.Lock()
	defer x.listCacheMu.Unlock()
	if x.listCache == nil {
		x.listCache = make(map[taskListCacheKey]taskListCacheEntry)
	}
	if _, exists := x.listCache[key]; !exists {
		if len(x.listCacheKeys) >= maxTaskListCacheEntries {
			delete(x.listCache, x.listCacheKeys[0])
			x.listCacheKeys = x.listCacheKeys[1:]
		}
		x.listCacheKeys = append(x.listCacheKeys, key)
	}
	x.listCache[key] = entry
}

type taskListFingerprint struct {
	buf []byte
}

func (f *taskListFingerprint) u64(v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	f.buf = append(f.buf, b[:]...)
}

func (f *taskListFingerprint) i64(v int64) { f.u64(uint64(v)) }

func (f *taskListFingerprint) bool(v bool) {
	if v {
		f.u64(1)
	} else {
		f.u64(0)
	}
}

func (f *taskListFingerprint) str(s string) {
	f.u64(uint64(len(s)))
	f.buf = append(f.buf, s...)
}

func (f *taskListFingerprint) raw(p []byte) {
	f.u64(uint64(len(p)))
	f.buf = append(f.buf, p...)
}

func (f *taskListFingerprint) stamp(s fileStamp) {
	f.bool(s.ok)
	f.i64(s.mod)
	f.i64(s.size)
	f.u64(s.dev)
	f.u64(s.ino)
	f.i64(s.ctimeSec)
	f.i64(s.ctimeNsec)
	f.u64(uint64(s.mode))
	f.u64(uint64(s.uid))
	f.u64(uint64(s.gid))
}

func taskListFingerprintOf(key taskListCacheKey, ws workspace.Workspace, locations *taskLocations, window taskWindow, capValue providers.TaskCapacity, capErr error, now time.Time) [sha256.Size]byte {
	f := taskListFingerprint{buf: make([]byte, 0, 4096+len(window.tasks)*128)}
	f.str("argo-tasklist-v1")
	f.str(key.wsID)
	f.bool(key.parentSet)
	f.str(key.parent)
	f.bool(key.teamRunSet)
	f.str(key.teamRun)
	f.str(ws.ID)
	f.str(ws.ProjectID)
	f.u64(uint64(len(locations.roots)))
	for _, root := range locations.roots {
		f.str(root.path)
		f.str(root.real)
	}
	siblings := slices.Sorted(maps.Keys(locations.siblings))
	f.u64(uint64(len(siblings)))
	for _, id := range siblings {
		f.str(id)
	}
	if locations.teamRuns == nil {
		f.bool(false)
	} else {
		f.bool(true)
		runs := slices.Sorted(maps.Keys(locations.teamRuns))
		f.u64(uint64(len(runs)))
		for _, run := range runs {
			f.str(run)
			f.bool(locations.teamRuns[run])
		}
	}
	f.bool(locations.scopeIncomplete)

	order := make([]int, len(window.tasks))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int {
		return strings.Compare(window.tasks[a].ID, window.tasks[b].ID)
	})
	f.u64(uint64(len(order)))
	for _, idx := range order {
		f.str(window.tasks[idx].ID)
		var stamp fileStamp
		if idx < len(window.entries) && window.entries[idx] != nil {
			stamp = window.entries[idx].stamp
		}
		f.stamp(stamp)
	}
	oldHash := window.oldIDsHash
	if !window.oldIDsHashed {
		oldHash = hashOldTaskIDs(window.oldIDs)
	}
	f.buf = append(f.buf, oldHash[:]...)
	broken := slices.Sorted(maps.Keys(window.broken))
	f.u64(uint64(len(broken)))
	for _, id := range broken {
		f.str(id)
		f.str(window.broken[id].Error())
	}
	// A superseded waiting-on-user round leaves the list once it crosses the
	// 24h window; record that state so a crossing invalidates the cache.
	type waitingExpiry struct {
		id      string
		expired bool
	}
	var waiting []waitingExpiry
	for i := range window.tasks {
		t := &window.tasks[i]
		if providers.TaskWaitsOnUser(*t) {
			waiting = append(waiting, waitingExpiry{id: t.ID, expired: old(*t, now)})
		}
	}
	slices.SortFunc(waiting, func(a, b waitingExpiry) int { return strings.Compare(a.id, b.id) })
	f.u64(uint64(len(waiting)))
	for _, w := range waiting {
		f.str(w.id)
		f.bool(w.expired)
	}
	if capErr != nil {
		f.bool(true)
		f.str(model.OneLine(capErr.Error()))
	} else {
		f.bool(false)
		b, _ := json.Marshal(capValue)
		f.raw(b)
	}
	return sha256.Sum256(f.buf)
}

func verifyTaskListCache(ctx context.Context, locations *taskLocations, entry *taskListCacheEntry, window taskWindow) bool {
	if ctx.Err() != nil {
		return false
	}
	var distances gitx.BaseDistances
	for _, ref := range entry.refs {
		if ctx.Err() != nil {
			return false
		}
		d, err := distances.Compare(ctx, ref.key.repo, ref.key.base, ref.key.branch)
		var got taskDistance
		if err != nil {
			got.Error = err.Error()
		} else {
			got.Distance = d
		}
		if got != ref.dist {
			return false
		}
	}
	for i := range entry.reps {
		rep := &entry.reps[i]
		meta := rep.key.task()
		if locations.includes(&meta) != rep.included {
			return false
		}
	}
	if locations.scopeIncomplete != entry.scopeIncomplete {
		return false
	}
	if len(entry.autoChecks) != 0 {
		auto := providers.AutoStateLookup{Snapshot: slices.Values(window.successors)}
		for i := range entry.autoChecks {
			c := &entry.autoChecks[i]
			pending, autoErr := auto.State(c.meta)
			if pending != c.pending || autoErr != c.autoErr {
				return false
			}
		}
	}
	for i := range entry.checkChecks {
		c := &entry.checkChecks[i]
		got := providers.TaskCheckSnapshot(c.meta)
		if got.State != c.state {
			return false
		}
		if (got.ExitCode != nil) != c.hasExitCode || c.hasExitCode && *got.ExitCode != c.exitCode {
			return false
		}
	}
	return true
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if ctx.Err() != nil {
		return
	}
	// URL.Query silently drops malformed values, widening a scoped request.
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(params["teamRun"]) > 1 || len(params["parentTaskId"]) > 1 {
		fail(w, invalid("无效的任务查询参数"))
		return
	}
	wsID := params.Get("ws")
	if wsID == "" {
		fail(w, invalid("缺少 ws 参数"))
		return
	}
	ws, siblings, err := s.WS.TaskRootsReadOnly(wsID)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	locations := s.tasks.locations(ws)
	locations.siblings = siblings
	if params.Has("parentTaskId") {
		parent := params.Get("parentTaskId")
		locations.parent = &parent
	}
	if params.Has("teamRun") {
		run := params.Get("teamRun")
		if _, err := store.Dir(run); err != nil {
			fail(w, invalid("无效的 teamRun"))
			return
		}
		locations.teamRuns, locations.scopeIncomplete, err = providers.WorkspaceTeamRuns(ctx, run, ws.ID)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
	}
	if params.Get("history") == "1" {
		s.tasks.historyOnce.Do(func() { s.tasks.historyID = store.UUID() })
		taskHistory(ctx, w, params, &locations)
		return
	}
	window, err := s.tasks.scan(ctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		fail(w, err)
		return
	}
	tasks := window.tasks
	capValue, capErr := taskCapacity(tasks)
	now := time.Now()
	cacheKey := taskListCacheKey{
		wsID: wsID, parentSet: params.Has("parentTaskId"), parent: params.Get("parentTaskId"),
		teamRunSet: params.Has("teamRun"), teamRun: params.Get("teamRun"),
	}
	fp := taskListFingerprintOf(cacheKey, ws, &locations, window, capValue, capErr, now)
	if entry, ok := s.tasks.cachedTaskList(cacheKey, fp); ok {
		if verifyTaskListCache(ctx, &locations, &entry, window) {
			if ctx.Err() == nil {
				writeConditionalJSONBytes(w, r, entry.body, entry.etag)
			}
			return
		}
	}
	broken := []string{}
	if !locations.scoped() && len(window.broken) != 0 {
		broken = slices.Sorted(maps.Keys(window.broken))
	}
	// The cap keeps unfinished tasks and those waiting on the user before
	// ended ones (BG64-01); rows are then newest first.
	// Filter before ordering. A task can hold thousands of bytes of protocol
	// state. Sort pointers, and compute the priority just once per record.
	type candidate struct {
		task *providers.TaskMeta
		keep bool
	}
	candidates := make([]candidate, 0, len(tasks))
	repIncluded := make(map[taskListIncludeKey]bool)
	var repOrder []taskListIncludeKey
	var latest map[string]*providers.TaskMeta
	isLatest := func(t *providers.TaskMeta) bool {
		if latest == nil {
			latest = window.latestVisibleRounds()
		}
		return latest[providers.FamilyID(*t)] == t
	}
	for i := range tasks {
		if ctx.Err() != nil {
			return
		}
		t := &tasks[i]
		repKey := taskListIncludeKeyOf(t)
		included := locations.includes(t)
		if _, seen := repIncluded[repKey]; !seen {
			repOrder = append(repOrder, repKey)
		}
		repIncluded[repKey] = included
		if !included {
			continue
		}
		c := candidate{task: t, keep: !t.Ended()}
		if providers.TaskWaitsOnUser(*t) {
			c.keep = isLatest(t)
			if !c.keep && old(*t, now) {
				continue
			}
		}
		candidates = append(candidates, c)
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if a.keep != b.keep {
			if a.keep {
				return -1
			}
			return 1
		}
		return providers.CompareTaskRounds(b.task.Created, b.task.ID, a.task.Created, a.task.ID)
	})
	n := min(maxTaskRows, len(candidates))
	more := len(candidates) - n
	rows := make([]taskRow, 0, n)
	var distances gitx.BaseDistances
	auto := providers.AutoStateLookup{Snapshot: slices.Values(window.successors)}
	var refsMap map[taskListRefKey]taskDistance
	var autoChecks []taskListAutoCheck
	var checkChecks []taskListCheckCheck
	for _, selected := range candidates[:n] {
		if ctx.Err() != nil {
			return
		}
		t := *selected.task
		pending, autoErr := auto.State(t)
		if t.AutoPending && t.Ended() {
			autoChecks = append(autoChecks, taskListAutoCheck{meta: t, pending: pending, autoErr: autoErr})
		}
		// Stored and computed errors can name tasks outside this scope.
		if autoErr != "" && locations.scoped() {
			autoErr = "自动续跑异常"
		} else if autoErr != "" && t.AutoPending && t.AutoError == "" && len(broken) != 0 {
			// A broken record can conceal a successor. Retain the original
			// read error instead of declaring that no successor exists.
			autoErr = fmt.Sprintf("读取自动续跑失败：read task %s: %v", broken[0], window.broken[broken[0]])
		}
		row := taskRow{
			ID: t.ID, TaskID: providers.FamilyID(t), Name: t.Name, Team: t.Team, Priority: t.Priority, Run: t.Run,
			CLI: t.CLI, Model: t.Model, Role: t.Role, Autonomy: t.Autonomy,
			ParentTaskID: t.ParentTaskID, Depth: t.Level,
			State: t.Status, Outcome: t.Outcome, QueueReason: t.QueueReason, QueueMessage: model.Clean(t.QueueMessage),
			BlockedReason: model.Clean(t.BlockedReason), Error: model.Clean(t.Error), ErrorSummary: t.ErrorSummary, ErrorCode: t.ErrorCode, Gateway: t.Gateway, Workdir: t.Workdir, Prev: t.Prev,
			AutoLimit: t.AutoLimit, AutoRound: t.AutoRound, AutoPending: pending, AutoNext: t.AutoNext, AutoError: model.Clean(autoErr), ScopeError: model.Clean(t.ScopeError),
			Created: t.Created, Started: t.Started, Finished: t.Finished,
		}
		if t.Report != nil {
			row.Summary = model.Clean(t.Report.Summary)
		}
		// Keep each execution's state, but only the latest round can ask
		// for input or supply the family's current progress.
		ask := providers.TaskAsk(t)
		progress := t.Status == providers.TaskRunning && ask == "" && t.Coordination != nil && t.Coordination.Progress != nil
		if (ask != "" || progress) && isLatest(selected.task) {
			row.Ask = ask
			if progress {
				row.Progress = model.OneLineBounded(t.Coordination.Progress.Summary, maxMemberSummaryActivity)
			}
		}
		row.Worktree = taskWorktreeOf(ctx, &distances, t.Worktree)
		if wt := t.Worktree; wt != nil && wt.Base != "" && wt.Base != wt.Branch && wt.RemovedAt == nil &&
			row.Worktree != nil && row.Worktree.Distance != nil {
			if refsMap == nil {
				refsMap = make(map[taskListRefKey]taskDistance)
			}
			refsMap[taskListRefKey{repo: wt.Repo, base: wt.Base, branch: wt.Branch}] = *row.Worktree.Distance
		}
		c := providers.TaskCheckSnapshot(t)
		if c.State != "none" {
			row.Check = &taskRowCheck{State: c.State, ExitCode: c.ExitCode}
		}
		if t.CheckSpec != nil || t.Race != nil {
			chk := taskListCheckCheck{meta: t, state: c.State}
			if c.ExitCode != nil {
				chk.hasExitCode, chk.exitCode = true, *c.ExitCode
			}
			checkChecks = append(checkChecks, chk)
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := &rows[i], &rows[j]
		return providers.CompareTaskRounds(a.Created, a.ID, b.Created, b.ID) > 0
	})
	out := map[string]any{"tasks": rows, "more": more, "unreadable": broken}
	if locations.scopeIncomplete {
		out["scopeIncomplete"] = true
	}
	if capErr != nil {
		out["capacityError"] = model.OneLine(capErr.Error())
	} else {
		out["capacity"] = capValue
	}
	if ctx.Err() != nil {
		return
	}
	// Validate and encode the complete representation once; later requests
	// with the same inputs reuse these exact bytes and ETag.
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(out); err != nil {
		fail(w, err)
		return
	}
	body := buf.Bytes()
	etag := formatStrongETag(sha256.Sum256(body))
	if ctx.Err() != nil {
		return
	}
	reps := make([]taskListIncludeRep, 0, len(repOrder))
	for _, key := range repOrder {
		reps = append(reps, taskListIncludeRep{key: key, included: repIncluded[key]})
	}
	var refs []taskListRefCheck
	if len(refsMap) != 0 {
		refs = make([]taskListRefCheck, 0, len(refsMap))
		for key, dist := range refsMap {
			refs = append(refs, taskListRefCheck{key: key, dist: dist})
		}
		slices.SortFunc(refs, func(a, b taskListRefCheck) int {
			if c := strings.Compare(a.key.repo, b.key.repo); c != 0 {
				return c
			}
			if c := strings.Compare(a.key.base, b.key.base); c != 0 {
				return c
			}
			return strings.Compare(a.key.branch, b.key.branch)
		})
	}
	s.tasks.storeTaskList(cacheKey, taskListCacheEntry{
		fingerprint:     fp,
		body:            body,
		etag:            etag,
		reps:            reps,
		refs:            refs,
		autoChecks:      autoChecks,
		checkChecks:     checkChecks,
		scopeIncomplete: locations.scopeIncomplete,
	})
	writeConditionalJSONBytes(w, r, body, etag)
}

// taskCapacity is FT89-01's machine-wide limit use: every task counts, not
// only the workspace's, as admission counts them.
func taskCapacity(tasks []providers.TaskMeta) (providers.TaskCapacity, error) {
	limits, err := providers.LoadTaskLimits()
	if err != nil {
		return providers.TaskCapacity{}, err
	}
	keep, err := providers.LoadKeepFull()
	if err != nil {
		return providers.TaskCapacity{}, err
	}
	return providers.TaskCapacityOf(tasks, limits, keep, time.Now()), nil
}

// GET /api/tasks/capacity is the same capacity for the settings page.
func (s *Server) getTaskCapacity(w http.ResponseWriter, r *http.Request) {
	tasks, _, err := s.tasks.list()
	if err != nil {
		fail(w, err)
		return
	}
	c, err := taskCapacity(tasks)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// PUT /api/tasks/capacity {keepFull, fillText} saves 「保持满员」 and answers
// with the capacity it now gives.
func (s *Server) setTaskCapacity(w http.ResponseWriter, r *http.Request) {
	var body providers.KeepFull
	if err := decode(r, 1<<14, &body); err != nil {
		fail(w, err)
		return
	}
	if _, err := providers.SetKeepFull(body.Keys, body.Text); err != nil {
		var ce *control.Error
		if errors.As(err, &ce) && ce.Code == control.CodeUsage {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		fail(w, err)
		return
	}
	s.getTaskCapacity(w, r)
}

// PUT /api/tasks/limits {base, next} saves the team header's limits form
// (FT176-01): 409 with the current values when base is no longer what
// config.json holds, 400 for a refused value. A save asks the queue to
// admit at once, so a raised limit starts waiting tasks without waiting
// for the next task to end.
func (s *Server) setTaskLimits(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Base providers.LimitsEdit `json:"base"`
		Next providers.LimitsEdit `json:"next"`
	}
	if err := decode(r, 1<<14, &body); err != nil {
		fail(w, err)
		return
	}
	saved, err := providers.SetTaskLimits(body.Base, body.Next)
	var ce *control.Error
	switch {
	case errors.Is(err, providers.ErrLimitsChanged):
		cur, lerr := providers.LoadTaskLimits()
		if lerr != nil {
			fail(w, lerr)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "current": providers.EditOf(cur)})
		return
	case errors.As(err, &ce) && ce.Code == control.CodeUsage:
		writeError(w, http.StatusBadRequest, err)
		return
	case err != nil:
		fail(w, err)
		return
	}
	out := map[string]any{"changes": saved.Changes, "backup": saved.Backup}
	if len(saved.Changes) > 0 {
		if err := drainTaskQueue(); err != nil {
			out["drainError"] = model.OneLine(err.Error())
		}
	}
	tasks, _, err := s.tasks.list()
	if err == nil {
		var c providers.TaskCapacity
		if c, err = taskCapacity(tasks); err == nil {
			out["capacity"] = c
		}
	}
	if err != nil {
		out["capacityError"] = model.OneLine(err.Error())
	}
	writeJSON(w, http.StatusOK, out)
}

// drainTaskQueue is replaced by tests.
var drainTaskQueue = providers.DrainQueue
