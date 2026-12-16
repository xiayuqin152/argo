package providers

import "slices"

// ListTasksReadOnly returns readable saved metadata and any per-record errors.
// Observation neither migrates metadata nor reconciles runner/process state.
func ListTasksReadOnly() ([]TaskMeta, error) {
	return joinTaskReadProblems(listTaskRecords(true))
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
