package server

import (
	"context"
	"errors"
	"maps"
	"net/http"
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
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/workspace"
)

// GET /api/tasks?ws=<id> (UT-01) lists the background tasks whose directory
// belongs to the workspace, newest first, so tasks started without a leader
// run are visible too. It only reads task records: it never reconciles,
// drains the queue or signals anything.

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

// taskIndex keeps parsed task records between requests; a record is read
// again only when its meta.json stamp changes. Old records keep stamps and
// round identity. Confirmable checks are probed on each list, while
// the rest of old history is probed periodically.
type taskIndex struct {
	mu           sync.Mutex
	dir          string
	dirStamp     taskDirStamp
	dirValid     bool
	dirGen       uint64
	known        map[string]*taskEntry // active / recent (!old) readable tasks
	oldIDs       map[string]oldTask    // ended tasks older than recentTasks (full TaskMeta evicted)
	oldCheckIDs  map[string]oldTask    // oldIDs whose default check can be confirmed or retried
	oldRefreshAt time.Time
	pendingIDs   map[string]struct{}  // mid-creation or broken task IDs to re-stat even without ReadDir
	where        map[string]fileStamp // non-symlink entries keyed by real path and validated by parent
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
	stamp   fileStamp
	family  string
	created time.Time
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
	dir, err := providers.TasksDir()
	if err != nil {
		return nil, nil, err
	}
	dirInfo, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		x.mu.Lock()
		if x.dir == dir {
			clear(x.known)
			clear(x.oldIDs)
			clear(x.oldCheckIDs)
			clear(x.pendingIDs)
			x.dirValid = false
			x.dirGen++
		}
		x.mu.Unlock()
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	curDirStamp := taskDirStampOf(dirInfo)
	now := time.Now()
	outsideGranularity := now.Sub(dirInfo.ModTime()) >= taskListDirMtimeGuard

	x.mu.Lock()
	if x.dir != dir {
		x.dir = dir
		x.dirValid = false
		x.dirGen++
		clear(x.known)
		clear(x.oldIDs)
		clear(x.oldCheckIDs)
		clear(x.pendingIDs)
	}
	startGen := x.dirGen
	needReadDir := !x.dirValid || x.dirStamp != curDirStamp || !outsideGranularity
	snapshot := maps.Clone(x.known)
	pendingSnap := make([]string, 0, len(x.pendingIDs))
	for id := range x.pendingIDs {
		pendingSnap = append(pendingSnap, id)
	}
	var oldSnap map[string]oldTask
	if needReadDir {
		oldSnap = maps.Clone(x.oldIDs)
	}
	var probeOld map[string]oldTask
	if !now.Before(x.oldRefreshAt) {
		x.oldRefreshAt = now.Add(taskListOldRefreshInterval)
		if needReadDir {
			probeOld = oldSnap
		} else {
			probeOld = maps.Clone(x.oldIDs)
		}
	} else {
		probeOld = maps.Clone(x.oldCheckIDs)
	}
	x.mu.Unlock()

	var allPresent map[string]struct{}
	var toCheck []string
	if needReadDir {
		entries, err := readTaskDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			x.mu.Lock()
			if x.dir == dir {
				clear(x.known)
				clear(x.oldIDs)
				clear(x.oldCheckIDs)
				clear(x.pendingIDs)
				x.dirValid = false
				x.dirGen++
			}
			x.mu.Unlock()
			return nil, nil, nil
		}
		if err != nil {
			return nil, nil, err
		}
		allPresent = make(map[string]struct{}, len(entries))
		toCheck = make([]string, 0, len(snapshot)+len(pendingSnap)+8)
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			id := e.Name()
			allPresent[id] = struct{}{}
			if _, isOld := oldSnap[id]; isOld {
				if _, probe := probeOld[id]; !probe {
					continue
				}
			}
			toCheck = append(toCheck, id)
		}
	} else {
		toCheck = make([]string, 0, len(snapshot)+len(pendingSnap)+len(probeOld))
		for id := range snapshot {
			toCheck = append(toCheck, id)
		}
		for _, id := range pendingSnap {
			if _, ok := snapshot[id]; !ok {
				toCheck = append(toCheck, id)
			}
		}
		for id := range probeOld {
			toCheck = append(toCheck, id)
		}
	}

	type oldEntry struct {
		oldTask
		confirmable bool
	}
	var updated map[string]*taskEntry
	var newlyOld map[string]oldEntry
	var stillPending map[string]struct{}
	out := make([]providers.TaskMeta, 0, len(snapshot))
	var broken []string
	for _, id := range toCheck {
		// IDs come from directory entries in this exact TasksDir, not a request.
		path := filepath.Join(dir, id, "meta.json")
		info, err := statTaskMeta(path)
		if err != nil {
			if stillPending == nil {
				stillPending = map[string]struct{}{}
			}
			stillPending[id] = struct{}{}
			continue // being created or temporarily unreadable
		}
		stamp := stampFromInfo(info)
		if prev, ok := probeOld[id]; ok && prev.stamp == stamp {
			continue
		}
		entry, ok := snapshot[id]
		changed := !ok || entry.stamp != stamp
		if changed {
			meta, err := providers.ReadTaskReadOnly(id)
			if err != nil {
				broken = append(broken, id)
				if stillPending == nil {
					stillPending = map[string]struct{}{}
				}
				stillPending[id] = struct{}{}
				continue
			}
			entry = &taskEntry{stamp: stamp, meta: meta}
		}
		// Confirming a check starts a runner with the task's original end time.
		if old(entry.meta, now) && !providers.TaskWaitsOnUser(entry.meta) && !providers.CheckInProgress(entry.meta) {
			if newlyOld == nil {
				newlyOld = map[string]oldEntry{}
			}
			newlyOld[id] = oldEntry{
				oldTask:     oldTask{stamp, providers.FamilyID(entry.meta), entry.meta.Created},
				confirmable: entry.meta.Outcome == providers.OutcomeReportedDone && providers.CheckAwaitsConfirm(entry.meta),
			}
			continue
		}
		if changed {
			if updated == nil {
				updated = map[string]*taskEntry{}
			}
			updated[id] = entry
		}
		out = append(out, entry.meta)
	}

	x.mu.Lock()
	if x.dir == dir {
		if x.known == nil && len(updated) > 0 {
			x.known = make(map[string]*taskEntry, len(updated))
		}
		if x.oldIDs == nil && len(newlyOld) > 0 {
			x.oldIDs = make(map[string]oldTask, len(newlyOld))
		}
		if x.pendingIDs == nil && len(stillPending) > 0 {
			x.pendingIDs = make(map[string]struct{}, len(stillPending))
		}
		for id, entry := range updated {
			x.known[id] = entry
			delete(x.oldIDs, id)
			delete(x.oldCheckIDs, id)
			delete(x.pendingIDs, id)
		}
		for id, entry := range newlyOld {
			x.oldIDs[id] = entry.oldTask
			if entry.confirmable {
				if x.oldCheckIDs == nil {
					x.oldCheckIDs = make(map[string]oldTask)
				}
				x.oldCheckIDs[id] = entry.oldTask
			} else {
				delete(x.oldCheckIDs, id)
			}
			delete(x.known, id)
			delete(x.pendingIDs, id)
		}
		for id := range stillPending {
			x.pendingIDs[id] = struct{}{}
			delete(x.known, id)
			delete(x.oldIDs, id)
			delete(x.oldCheckIDs, id)
		}
		if needReadDir && x.dirGen == startGen {
			for id := range x.known {
				if _, ok := allPresent[id]; !ok {
					delete(x.known, id)
				}
			}
			for id := range x.oldIDs {
				if _, ok := allPresent[id]; !ok {
					delete(x.oldIDs, id)
					delete(x.oldCheckIDs, id)
				}
			}
			for id := range x.pendingIDs {
				if _, ok := allPresent[id]; !ok {
					delete(x.pendingIDs, id)
				}
			}
			if outsideGranularity {
				x.dirStamp = curDirStamp
				x.dirValid = true
			} else {
				x.dirStamp = taskDirStamp{}
				x.dirValid = false
			}
			x.dirGen++
		}
	}
	x.mu.Unlock()
	return out, broken, nil
}

// statTaskMeta is os.Stat of a task's meta.json; a variable so a test can
// count the reads.
var statTaskMeta = os.Stat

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
}

type taskLocationParent struct {
	real   string
	stamp  fileStamp
	inside bool
}

func (x *taskIndex) locations(ws workspace.Workspace) taskLocations {
	return taskLocations{
		index: x, now: time.Now(), roots: resolveWorkspaceRoots(ws, nil),
		parents: make(map[string]taskLocationParent),
	}
}

func (l *taskLocations) includes(t *providers.TaskMeta) bool {
	inside, _ := matchTaskWorkspace(t, func(path string) (bool, error) {
		return l.contains(path), nil
	})
	return inside
}

func matchTaskWorkspace(t *providers.TaskMeta, contains func(string) (bool, error)) (bool, error) {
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
	if !ok || admin == common || !gitx.IsGitDir(admin, common) {
		return false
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
func (x *taskIndex) latestVisibleRounds(tasks []providers.TaskMeta) map[string]*providers.TaskMeta {
	latest := providers.LatestTaskRounds(tasks)
	x.mu.Lock()
	defer x.mu.Unlock()
	for id, past := range x.oldIDs {
		if t := latest[past.family]; t != nil && providers.CompareTaskRounds(past.created, id, t.Created, t.ID) > 0 {
			delete(latest, past.family)
		}
	}
	return latest
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	if r.URL.Query().Get("history") == "1" {
		s.taskHistory(w, r, ws)
		return
	}
	tasks, broken, err := s.tasks.list()
	if err != nil {
		fail(w, err)
		return
	}
	// The cap keeps unfinished tasks and those waiting on the user before
	// ended ones (BG64-01); rows are then newest first.
	// Filter before ordering. A task can hold thousands of bytes of protocol
	// state. Sort pointers, and compute the priority just once per record.
	type candidate struct {
		task       *providers.TaskMeta
		keep       bool
		superseded bool
	}
	locations := s.tasks.locations(ws)
	candidates := make([]candidate, 0, len(tasks))
	var latest map[string]*providers.TaskMeta
	now := time.Now()
	for i := range tasks {
		t := &tasks[i]
		if !locations.includes(t) {
			continue
		}
		c := candidate{task: t, keep: !t.Ended()}
		if providers.TaskWaitsOnUser(*t) {
			if latest == nil {
				latest = s.tasks.latestVisibleRounds(tasks)
			}
			c.keep = latest[providers.FamilyID(*t)] == t
			c.superseded = !c.keep
			if c.superseded && old(*t, now) {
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
	var auto providers.AutoStateLookup
	for _, selected := range candidates[:n] {
		t := *selected.task
		pending, autoErr := auto.State(t)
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
		if !selected.superseded {
			row.Ask = providers.TaskAsk(t)
			if t.Status == providers.TaskRunning && row.Ask == "" && t.Coordination != nil && t.Coordination.Progress != nil {
				row.Progress = model.OneLineBounded(t.Coordination.Progress.Summary, maxMemberSummaryActivity)
			}
		}
		row.Worktree = taskWorktreeOf(r.Context(), &distances, t.Worktree)
		if c := providers.TaskCheckView(t); c.State != "none" {
			row.Check = &taskRowCheck{State: c.State, ExitCode: c.ExitCode}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := &rows[i], &rows[j]
		return providers.CompareTaskRounds(a.Created, a.ID, b.Created, b.ID) > 0
	})
	sort.Strings(broken)
	if broken == nil {
		broken = []string{}
	}
	out := map[string]any{"tasks": rows, "more": more, "unreadable": broken}
	if c, err := taskCapacity(tasks); err != nil {
		out["capacityError"] = model.OneLine(err.Error())
	} else {
		out["capacity"] = c
	}
	// Validate the complete representation we just built, including capacity,
	// visibility and ref-derived distances, rather than a task revision. This
	// saves unchanged response bodies; it still scans and encodes the list.
	writeConditionalJSON(w, r, out)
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
