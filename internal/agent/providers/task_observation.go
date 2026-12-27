package providers

import (
	"os"
	"path/filepath"
	"slices"
	"time"
)

// SessionTaskRef holds the minimal read-only projection of a saved task record
// needed by session history worker attribution and live-session detection.
type SessionTaskRef struct {
	ID           string
	Created      time.Time
	Engine       string
	SessionID    string
	NativeHome   string
	Name         string
	WorktreePath string
	Ended        bool
}

// ListTasksReadOnly returns readable saved metadata and any per-record errors.
// Observation neither migrates metadata nor reconciles runner/process state.
func ListTasksReadOnly() ([]TaskMeta, error) {
	return joinTaskReadProblems(listTaskRecords(true))
}

// ListSessionTaskRefsReadOnly scans saved task metadata leniency-style for
// native session bindings without deep-cloning full TaskMeta trees or sorting.
func ListSessionTaskRefsReadOnly() ([]SessionTaskRef, error) {
	dir, err := TasksDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		taskListedCache.forget(nil)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	taskListedCache.grow(len(entries))
	seen := make(map[string]bool, len(entries))
	var out []SessionTaskRef
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name(), "meta.json")
		t, err := taskCachedMetaQueued(path, seen)
		if err != nil || t.SessionID == "" {
			continue
		}
		var wtPath string
		if t.Worktree != nil {
			wtPath = t.Worktree.Path
		}
		out = append(out, SessionTaskRef{
			ID:           t.ID,
			Created:      t.Created,
			Engine:       t.Engine,
			SessionID:    t.SessionID,
			NativeHome:   t.NativeHome,
			Name:         t.Name,
			WorktreePath: wtPath,
			Ended:        t.Ended(),
		})
	}
	taskListedCache.forget(seen)
	return out, nil
}

// TaskHistory returns saved rounds with their current continuation state
// and the number of unreadable records.
// Only a directory read failure prevents showing the other tasks.
func TaskHistory() ([]TaskMeta, int, error) {
	tasks, broken, err := scanTaskRecords(true, taskScanLenient)
	// A runner may exit after publishing the next round but before clearing
	// AutoPending. Resolve both sides from this same read-only scan.
	auto := AutoStateLookup{Snapshot: slices.Values(tasks)}
	for i := range tasks {
		t := &tasks[i]
		if t.AutoPending {
			t.AutoPending, t.AutoError = auto.State(*t)
		}
	}
	return tasks, len(broken), err
}
