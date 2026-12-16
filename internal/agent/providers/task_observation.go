package providers

// ListTasksReadOnly returns readable saved metadata and any per-record errors.
// Observation neither migrates metadata nor reconciles runner/process state.
func ListTasksReadOnly() ([]TaskMeta, error) {
	return joinTaskReadProblems(listTaskRecords(true))
}

// TaskHistory returns saved rounds and the number of unreadable records.
// Only a directory read failure prevents showing the other tasks.
func TaskHistory() ([]TaskMeta, int, error) {
	tasks, broken, err := scanTaskRecords(true, taskScanLenient)
	return tasks, len(broken), err
}
