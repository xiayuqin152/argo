package providers

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"loom/internal/control"
)

// TaskChildScope describes the verified caller's direct-child and subtree
// boundaries for `--children` commands (list, wait, inbox, stop).
type TaskChildScope struct {
	Run            string
	Team           string
	Runs           map[string]bool
	CallerTaskID   string
	CallerFamilyID string
	LeadChildren   bool
}

func (s TaskChildScope) inTeam(t TaskMeta) bool {
	if s.Run == "" {
		return t.Run == "" && (s.Team == "" || t.Team == s.Team)
	}
	if len(s.Runs) > 0 {
		return s.Runs[t.Run]
	}
	return t.Run == s.Run
}

// MatchesDirectChild reports whether t is a direct child execution of the
// scope's caller (L1 for Lead, L(k+1) for an Lk task family).
func (s TaskChildScope) MatchesDirectChild(t TaskMeta, byID map[string]TaskMeta) bool {
	if !s.inTeam(t) || t.ParentTaskID == nil {
		return false
	}
	pid := *t.ParentTaskID
	if s.LeadChildren {
		return pid == ""
	}
	if pid == "" {
		return false
	}
	if pid == s.CallerTaskID || (s.CallerFamilyID != "" && pid == s.CallerFamilyID) {
		return true
	}
	if s.CallerFamilyID != "" && byID != nil {
		if parent, ok := byID[pid]; ok && FamilyID(parent) == s.CallerFamilyID {
			return true
		}
	}
	return false
}

// MatchesSubtree reports whether t belongs to the caller's delegated subtree.
func (s TaskChildScope) MatchesSubtree(t TaskMeta, byID map[string]TaskMeta) bool {
	if !s.inTeam(t) || t.ParentTaskID == nil {
		return false
	}
	if s.LeadChildren {
		return true
	}
	return isTaskInSubtree(t, s.CallerTaskID, s.CallerFamilyID, byID)
}

// ScopeTag identifies the scope in pagination cursors so `--children` cursors
// cannot mix with unscoped team cursors or another sub-leader's cursor.
func (s TaskChildScope) ScopeTag() string {
	if s.LeadChildren {
		return "children:lead"
	}
	if s.CallerFamilyID != "" {
		return "children:task:" + s.CallerFamilyID
	}
	return "children:task:" + s.CallerTaskID
}

// CallerChildScope resolves the verified process caller for `--children`.
func CallerChildScope(explicitRun string) (TaskChildScope, error) {
	owners, err := verifiedTaskCapOwners(os.Getpid())
	if err != nil {
		return TaskChildScope{}, err
	}
	if len(owners) > 0 {
		for _, owner := range owners[1:] {
			if owner.pid == owners[0].pid && owner.entry.id != owners[0].entry.id {
				return TaskChildScope{}, fmt.Errorf("ambiguous task caller identity at pid %d", owner.pid)
			}
			if err := taskRunMatches(TaskMeta{ID: owner.entry.id, Run: owner.entry.run}, owners[0].entry.run); err != nil {
				return TaskChildScope{}, fmt.Errorf("ambiguous task caller identity: %w", err)
			}
		}
		run, err := TaskRunIdentity(os.Getpid(), explicitRun, os.Getenv("LOOM_RUN_ID"))
		if err != nil {
			return TaskChildScope{}, err
		}
		callerID := owners[0].entry.id
		callerFam := ""
		team := ""
		if full, rerr := ReadTaskReadOnly(owners[0].entry.dirID); rerr == nil {
			callerID = full.ID
			callerFam = FamilyID(full)
			team = full.Team
		} else {
			meta := owners[0].entry.toOwnerMeta()
			callerFam = FamilyID(meta)
		}
		var runs map[string]bool
		if run != "" {
			runs, err = TeamRuns(run)
			if err != nil {
				return TaskChildScope{}, err
			}
		}
		return TaskChildScope{
			Run: run, Team: team, Runs: runs,
			CallerTaskID: callerID, CallerFamilyID: callerFam,
		}, nil
	}
	leadRun, err := AgentRunFromPeerReadOnly(os.Getpid())
	if err != nil {
		return TaskChildScope{}, err
	}
	run, err := TaskRunIdentity(os.Getpid(), explicitRun, os.Getenv("LOOM_RUN_ID"))
	if err != nil {
		return TaskChildScope{}, err
	}
	if leadRun == "" && strings.TrimSpace(run) == "" {
		return TaskChildScope{}, &control.Error{Msg: "--children requires a verified task/Leader caller or explicit --run RUN", Code: control.CodeUsage}
	}
	runs, err := TeamRuns(run)
	if err != nil {
		return TaskChildScope{}, err
	}
	return TaskChildScope{Run: run, Runs: runs, LeadChildren: true}, nil
}

// SelectActiveChildTaskIDs freezes the active direct child execution IDs of the
// calling task (or Lead) once, without refreshing records or draining queues.
func SelectActiveChildTaskIDs(explicitRun string, processOnly bool) ([]string, error) {
	scope, err := CallerChildScope(explicitRun)
	if err != nil {
		return nil, err
	}
	tasks, broken, err := scanTaskRecords(true, taskScanLenient)
	if err != nil {
		return nil, err
	}
	if len(broken) > 0 {
		return nil, fmt.Errorf("--children: %d unreadable task records; cannot select a complete execution set", len(broken))
	}
	byID := make(map[string]TaskMeta, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	var ids []string
	for _, task := range tasks {
		if scope.MatchesDirectChild(task, byID) && (!task.Ended() || !TaskExecutionReady(task, processOnly)) {
			ids = append(ids, task.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// StopActiveChildTasks stops all active executions in the caller's subtree
// (deepest leaves first) under the queue lock after atomic authorization.
func StopActiveChildTasks(explicitRun string) ([]string, error) {
	scope, err := CallerChildScope(explicitRun)
	if err != nil {
		return nil, err
	}
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return nil, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return nil, err
	}
	release, err := lockQueue()
	if err != nil {
		return nil, err
	}
	defer release()
	tasks, broken, err := scanTaskRecords(true, taskScanLenient)
	if err != nil {
		return nil, err
	}
	if len(broken) > 0 {
		return nil, fmt.Errorf("--children: %d unreadable task records; cannot select a complete execution set", len(broken))
	}
	byID := make(map[string]TaskMeta, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	var selected []TaskMeta
	for _, task := range tasks {
		if scope.MatchesSubtree(task, byID) && (!task.Ended() || !TaskExecutionReady(task, false)) {
			selected = append(selected, task)
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		li, lj := 0, 0
		if selected[i].Level != nil {
			li = *selected[i].Level
		}
		if selected[j].Level != nil {
			lj = *selected[j].Level
		}
		if li != lj {
			return li > lj // deepest leaves first
		}
		return selected[i].ID < selected[j].ID
	})
	for _, task := range selected {
		if err := auth.authorizeRun("task", task.ID, task.Run); err != nil {
			return nil, err
		}
		if err := auth.authorizeSubtree(task, byID); err != nil {
			return nil, err
		}
		if err := cap.checkTargetAutonomy("停止任务", task); err != nil {
			return nil, err
		}
	}
	visited := make(map[string]bool, len(selected))
	var stopped []string
	for _, task := range selected {
		if err := stopTaskLockedVisited(task.ID, &auth, &cap, visited, &stopped); err != nil {
			return stopped, err
		}
	}
	return stopped, nil
}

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
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return nil, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return nil, err
	}
	release, err := lockQueue()
	if err != nil {
		return nil, err
	}
	defer release()
	selected, err := activeTasksForRuns(runs, false)
	if err != nil {
		return nil, err
	}
	var byID map[string]TaskMeta
	if auth.enforceSubtree {
		allTasks, _, _ := scanTaskRecords(true, taskScanLenient)
		byID = make(map[string]TaskMeta, len(allTasks))
		for _, t := range allTasks {
			byID[t.ID] = t
		}
	}
	if cap.restricted() || auth.enforceSubtree {
		for _, task := range selected {
			if err := auth.authorizeSubtree(task, byID); err != nil {
				return nil, err
			}
			if err := cap.checkTargetAutonomy("停止任务", task); err != nil {
				return nil, err
			}
		}
	}
	ids := make([]string, len(selected))
	for i, task := range selected {
		ids[i] = task.ID
	}
	for i, id := range ids {
		if err := stopTaskLockedWithAuth(id, &auth, &cap); err != nil {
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

func activeTasksForRuns(runs map[string]bool, processOnly bool) ([]TaskMeta, error) {
	teamAuth, err := callerTaskTeamAuth()
	if err != nil {
		return nil, err
	}
	tasks, broken, err := scanTaskRecords(true, taskScanLenient)
	if err != nil {
		return nil, err
	}
	if len(broken) > 0 {
		// Their membership is unknown: neither disclose foreign paths nor
		// silently claim that the selected team has been fully observed.
		return nil, fmt.Errorf("--active: %d unreadable task records; cannot select a complete execution set", len(broken))
	}
	var byID map[string]TaskMeta
	if teamAuth.enforceSubtree || teamAuth.blindReviewTarget != "" {
		byID = make(map[string]TaskMeta, len(tasks))
		for _, t := range tasks {
			byID[t.ID] = t
		}
	}
	selected := []TaskMeta{}
	for _, task := range tasks {
		if !runs[task.Run] {
			continue
		}
		if teamAuth.scoped && !teamAuth.isSelfOrSubtree(task, byID) {
			continue
		}
		if !task.Ended() || !TaskExecutionReady(task, processOnly) {
			selected = append(selected, task)
		}
	}
	sort.Slice(selected, func(i, j int) bool { return selected[i].ID < selected[j].ID })
	return selected, nil
}

func activeTaskIDs(runs map[string]bool, processOnly bool) ([]string, error) {
	selected, err := activeTasksForRuns(runs, processOnly)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(selected))
	for i, task := range selected {
		ids[i] = task.ID
	}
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
