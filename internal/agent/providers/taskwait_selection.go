package providers

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"loom/internal/control"
)

// SelectActiveTaskIDs reads the verified team's execution metadata once. It
// keeps every unfinished execution and ended executions still settling. It
// does not collapse families, refresh records, dispatch queues or read bodies.
func SelectActiveTaskIDs(explicitRun string, processOnly bool) ([]string, error) {
	runs, err := activeTaskRuns(explicitRun)
	if err != nil {
		return nil, err
	}
	return activeTaskIDs(runs, processOnly)
}

// StopActiveTasks keeps the queue locked from selection through the last
// request. A finishing runner must not dispatch a later member of the batch.
func StopActiveTasks(explicitRun string) ([]string, error) {
	runs, err := activeTaskRuns(explicitRun)
	if err != nil {
		return nil, err
	}
	release, err := lockQueue()
	if err != nil {
		return nil, err
	}
	defer release()
	ids, err := activeTaskIDs(runs, false)
	if err != nil {
		return nil, err
	}
	for i, id := range ids {
		if err := stopTaskLocked(id); err != nil {
			return ids[:i], err
		}
	}
	return ids, nil
}

func activeTaskRuns(explicitRun string) (map[string]bool, error) {
	if strings.TrimSpace(explicitRun) == "" {
		return nil, &control.Error{Msg: "--active requires explicit --run RUN", Code: control.CodeUsage}
	}
	run, err := TaskRunIdentity(os.Getpid(), explicitRun, os.Getenv("LOOM_RUN_ID"))
	if err != nil {
		return nil, err
	}
	return TeamRuns(run)
}

func activeTaskIDs(runs map[string]bool, processOnly bool) ([]string, error) {
	tasks, broken, err := scanTaskRecords(true, taskScanLenient)
	if err != nil {
		return nil, err
	}
	if len(broken) > 0 {
		// Their membership is unknown: neither disclose foreign paths nor
		// silently claim that the selected team has been fully observed.
		return nil, fmt.Errorf("--active: %d unreadable task records; cannot select a complete execution set", len(broken))
	}
	ids := []string{}
	for _, task := range tasks {
		if runs[task.Run] && (!task.Ended() || !TaskExecutionReady(task, processOnly)) {
			ids = append(ids, task.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// WaitTaskExecutions observes a caller-frozen set of exact execution IDs. It
// uses the normal readiness/timeout loop, with no queue dispatch, convergence
// writes or successor following. A missing runner stays pending until timeout;
// the runner/control plane owns convergence of its published record.
func WaitTaskExecutions(ids []string, timeout time.Duration, processOnly, any bool) ([]TaskMeta, error) {
	return waitTasks(ids, timeout, processOnly, any, true)
}

func readExecutionForWait(id string, processOnly bool) (TaskMeta, bool, error) {
	t, _, err := readTask(id, true, 0)
	if err != nil || !t.Ended() {
		return t, false, err
	}
	if runnerSettling(t, processOnly) {
		return t, true, nil
	}
	// The runner may have published its final check between the first read
	// and releasing runner.lock. Return its final exact-execution snapshot.
	t, _, err = readTask(id, true, 0)
	return t, false, err
}
