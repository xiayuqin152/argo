package server

import (
	"errors"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
	"loom/internal/control"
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
// again only when its meta.json changed (inode, size, mtime). Once a record
// satisfies old(meta, now), its full TaskMeta is evicted into oldIDs so old
// history neither consumes permanent heap nor gets stat'ed again, and whether
// a task belongs to a workspace is cached per directory (BG1-19).
type taskIndex struct {
	mu         sync.Mutex
	dir        string
	dirStamp   taskDirStamp
	dirValid   bool
	dirGen     uint64
	known      map[string]taskEntry  // active / recent (!old) readable tasks
	oldIDs     map[string]struct{}   // ended tasks older than recentTasks (full TaskMeta evicted)
	pendingIDs map[string]struct{}   // mid-creation or broken task IDs to re-stat even without ReadDir
	where      map[taskWhereKey]bool // workspace roots + task directories → inside
}

type taskDirStamp struct {
	ino  uint64
	size int64
	mod  int64
	mode os.FileMode
}

type taskMetaStamp struct {
	ino  uint64
	size int64
	mod  int64
}

type taskWhereKey struct {
	wsKey   string
	workdir string
	repo    string
}

type taskEntry struct {
	stamp taskMetaStamp
	meta  providers.TaskMeta
}

// recentTasks is how long an ended task stays in GET /api/tasks (the
// sidebar's window, web/js/bgtasks-model.js RECENT_MS).
const recentTasks = 24 * time.Hour

// taskListDirMtimeGuard prevents skipping os.ReadDir while TasksDir's mtime
// could still sit inside the same filesystem timestamp granularity tick.
const taskListDirMtimeGuard = 2 * time.Second

// old reports a task that ended longer than recentTasks ago.
func old(t providers.TaskMeta, now time.Time) bool {
	// A lead-less task waiting on the user's answer stays until it is
	// answered: nobody else will (BG64-01).
	if !t.Ended() || t.AutoPending || providers.TaskWaitsOnUser(t) {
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

// list returns the readable task records that are running or ended within
// recentTasks, and the ones that could not be read.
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
		clear(x.pendingIDs)
	}
	startGen := x.dirGen
	needReadDir := !x.dirValid || x.dirStamp != curDirStamp || !outsideGranularity
	snapshot := make(map[string]taskEntry, len(x.known))
	for id, entry := range x.known {
		snapshot[id] = entry
	}
	pendingSnap := make([]string, 0, len(x.pendingIDs))
	for id := range x.pendingIDs {
		pendingSnap = append(pendingSnap, id)
	}
	var oldSnap map[string]struct{}
	if needReadDir {
		oldSnap = make(map[string]struct{}, len(x.oldIDs))
		for id := range x.oldIDs {
			oldSnap[id] = struct{}{}
		}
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
				continue // finished long ago: full TaskMeta already evicted, not stat'ed
			}
			toCheck = append(toCheck, id)
		}
	} else {
		toCheck = make([]string, 0, len(snapshot)+len(pendingSnap))
		for id := range snapshot {
			toCheck = append(toCheck, id)
		}
		for _, id := range pendingSnap {
			if _, ok := snapshot[id]; !ok {
				toCheck = append(toCheck, id)
			}
		}
	}

	var updated map[string]taskEntry
	var newlyOld map[string]struct{}
	var stillPending map[string]struct{}
	var resolvedPending map[string]struct{}
	var out []providers.TaskMeta
	var broken []string
	for _, id := range toCheck {
		if entry, ok := snapshot[id]; ok && old(entry.meta, now) {
			if newlyOld == nil {
				newlyOld = map[string]struct{}{}
			}
			newlyOld[id] = struct{}{}
			continue
		}
		path, err := providers.TaskFile(id, "meta.json")
		if err != nil {
			continue
		}
		info, err := statTaskMeta(path)
		if err != nil {
			if stillPending == nil {
				stillPending = map[string]struct{}{}
			}
			stillPending[id] = struct{}{}
			continue // being created or temporarily unreadable
		}
		stamp := taskMetaStamp{size: info.Size(), mod: info.ModTime().UnixNano()}
		if sys, ok := info.Sys().(*syscall.Stat_t); ok && sys != nil {
			stamp.ino = uint64(sys.Ino)
		}
		entry, ok := snapshot[id]
		if !ok || entry.stamp != stamp {
			meta, err := providers.ReadTask(id)
			if err != nil {
				broken = append(broken, id)
				if stillPending == nil {
					stillPending = map[string]struct{}{}
				}
				stillPending[id] = struct{}{}
				continue
			}
			entry = taskEntry{stamp: stamp, meta: meta}
			if old(entry.meta, now) {
				if newlyOld == nil {
					newlyOld = map[string]struct{}{}
				}
				newlyOld[id] = struct{}{}
				continue
			}
			if updated == nil {
				updated = map[string]taskEntry{}
			}
			updated[id] = entry
		} else if old(entry.meta, now) {
			if newlyOld == nil {
				newlyOld = map[string]struct{}{}
			}
			newlyOld[id] = struct{}{}
			continue
		}
		if resolvedPending == nil {
			resolvedPending = map[string]struct{}{}
		}
		resolvedPending[id] = struct{}{}
		out = append(out, entry.meta)
	}

	x.mu.Lock()
	if x.dir == dir {
		if x.known == nil && len(updated) > 0 {
			x.known = make(map[string]taskEntry, len(updated))
		}
		if x.oldIDs == nil && len(newlyOld) > 0 {
			x.oldIDs = make(map[string]struct{}, len(newlyOld))
		}
		if x.pendingIDs == nil && len(stillPending) > 0 {
			x.pendingIDs = make(map[string]struct{}, len(stillPending))
		}
		for id, entry := range updated {
			x.known[id] = entry
			delete(x.oldIDs, id)
			delete(x.pendingIDs, id)
		}
		for id := range newlyOld {
			x.oldIDs[id] = struct{}{}
			delete(x.known, id)
			delete(x.pendingIDs, id)
		}
		for id := range stillPending {
			x.pendingIDs[id] = struct{}{}
			delete(x.known, id)
		}
		for id := range resolvedPending {
			delete(x.pendingIDs, id)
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

func workspaceLocationKey(ws workspace.Workspace) string {
	return strings.Join(ws.Paths(), "\x00")
}

// inWorkspace is taskInWorkspace, cached by the workspace's roots and the
// task's directories.
func (x *taskIndex) inWorkspace(ws workspace.Workspace, t providers.TaskMeta) bool {
	return x.inWorkspaceWithKey(ws, workspaceLocationKey(ws), t)
}

func (x *taskIndex) inWorkspaceWithKey(ws workspace.Workspace, wsKey string, t providers.TaskMeta) bool {
	key := taskWhereKey{wsKey: wsKey, workdir: t.Workdir}
	if t.Worktree != nil {
		key.repo = t.Worktree.Repo
	}
	x.mu.Lock()
	in, ok := x.where[key]
	x.mu.Unlock()
	if ok {
		return in
	}
	in = taskInWorkspace(ws, t)
	x.mu.Lock()
	if x.where == nil || len(x.where) > 8192 {
		x.where = map[taskWhereKey]bool{}
	}
	x.where[key] = in
	x.mu.Unlock()
	return in
}

// statTaskMeta is os.Stat of a task's meta.json; a variable so a test can
// count the reads.
var statTaskMeta = os.Stat

// readTaskDir is os.ReadDir of TasksDir; a variable so a test can verify
// unchanged directories skip ReadDir.
var readTaskDir = os.ReadDir

// taskLocation resolves a task directory against a workspace's roots; a
// variable so a test can count the resolutions.
var taskLocation = backgroundLocation

// maxTaskRows bounds GET /api/tasks.
const maxTaskRows = 200

// taskInWorkspace reports whether a task's directory, or the repository its
// Argo-managed worktree was made from, is inside one of ws's roots.
func taskInWorkspace(ws workspace.Workspace, t providers.TaskMeta) bool {
	if path, _, _ := taskLocation(ws, t.Workdir); path != "" {
		return true
	}
	if t.Worktree != nil {
		if path, _, _ := taskLocation(ws, t.Worktree.Repo); path != "" {
			return true
		}
	}
	return false
}

func (s *Server) listTasks(w http.ResponseWriter, r *http.Request) {
	ws, err := s.workspaceOf(r.URL.Query().Get("ws"))
	if err != nil {
		fail(w, err)
		return
	}
	tasks, broken, err := s.tasks.list()
	if err != nil {
		fail(w, err)
		return
	}
	// The cap keeps unfinished tasks and those waiting on the user before
	// ended ones (BG64-01); rows are then newest first.
	keep := func(t providers.TaskMeta) bool { return !t.Ended() || providers.TaskWaitsOnUser(t) }
	sort.SliceStable(tasks, func(i, j int) bool {
		if a, b := keep(tasks[i]), keep(tasks[j]); a != b {
			return a
		}
		return tasks[i].Created.After(tasks[j].Created)
	})
	rows, more := []taskRow{}, 0
	wsKey := workspaceLocationKey(ws)
	for _, t := range tasks {
		if !s.tasks.inWorkspaceWithKey(ws, wsKey, t) {
			continue
		}
		if len(rows) == maxTaskRows {
			more++
			continue
		}
		pending, autoErr := providers.AutoState(t)
		row := taskRow{
			ID: t.ID, TaskID: t.TaskID, Name: t.Name, Team: t.Team, Priority: t.Priority, Run: t.Run, CLI: t.CLI, Role: t.Role, Autonomy: t.Autonomy,
			ParentTaskID: t.ParentTaskID, Depth: t.Level,
			State: t.Status, Outcome: t.Outcome, QueueReason: t.QueueReason, QueueMessage: model.Clean(t.QueueMessage),
			BlockedReason: model.Clean(t.BlockedReason), Error: model.Clean(t.Error), ErrorSummary: t.ErrorSummary, ErrorCode: t.ErrorCode, Gateway: t.Gateway, Workdir: t.Workdir, Prev: t.Prev,
			AutoLimit: t.AutoLimit, AutoRound: t.AutoRound, AutoPending: pending, AutoNext: t.AutoNext, AutoError: model.Clean(autoErr), ScopeError: model.Clean(t.ScopeError),
			Created: t.Created, Started: t.Started, Finished: t.Finished,
		}
		if t.Report != nil {
			row.Summary = model.Clean(t.Report.Summary)
		}
		row.Ask = providers.TaskAsk(t)
		row.Worktree = taskWorktreeOf(t.Worktree)
		if c := providers.TaskCheckView(t); c.State != "none" {
			row.Check = &taskRowCheck{State: c.State, ExitCode: c.ExitCode}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Created.After(rows[j].Created) })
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
