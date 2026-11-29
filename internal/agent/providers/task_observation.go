package providers

import "errors"

// ListTasksReadOnly returns readable saved metadata and any per-record errors.
// Observation neither migrates metadata nor reconciles runner/process state.
func ListTasksReadOnly() ([]TaskMeta, error) {
	tasks, broken, err := listTaskRecords(true)
	if err != nil {
		return nil, err
	}
	var problems []error
	for _, problem := range broken {
		problems = append(problems, problem.err)
	}
	return tasks, errors.Join(problems...)
}
