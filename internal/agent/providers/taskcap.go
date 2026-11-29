package providers

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"loom/internal/agent/store"
	"loom/internal/procid"
)

// A worker must not use loomd to get more than it was given (BG1-04): a
// workspace-shell or workspace task can run `loomd task start --autonomy full`
// (or send to an existing full task) from its shell. StartTaskSpec therefore
// caps the new execution at the autonomy of the task it was started from.
//
// The caller's task is found three ways, and the strictest recorded level
// wins, so a worker that edits its environment can only narrow itself:
//   - the cgroup (D75, taskscope.go): the caller or an ancestor is in a
//     task's systemd scope. It survives adoption by init/systemd, so
//     `(env -u LOOM_TASK_ID loomd task start --autonomy full … &)` is still
//     the worker's (BG26-03), and it counts after the task ended;
//   - LOOM_TASK_ID, which the runner sets for its CLI, naming a task of this
//     tasks directory (an id from another store, e.g. a test's, is ignored);
//   - the process ancestry: any ancestor that is a running task's CLI or
//     its runner (same PID and start identity). The runner records itself
//     before it starts the CLI, while the CLI's PID is written only after
//     cmd.Start, so a CLI that calls loomd at once is still found by its
//     runner.
//
// The control socket applies the same rule to its peer (server ControlGate,
// BG9-01), so `loomd agent fork`, `loomd browser` and the other methods that
// act beyond the task are closed too. It is not a sandbox: a worker with a
// shell can still run other programs directly, which the autonomy notes say.
const envTaskID = "LOOM_TASK_ID"

// maxAncestors bounds the parent walk; real chains are a few levels deep.
const maxAncestors = 64

// callerTaskCap returns the strictest autonomy of the tasks this process was
// started from, and which task set it; "" when it was not started by a task.
func callerTaskCap() (level, from string, err error) {
	return TaskCapOf(os.Getpid(), os.Getenv(envTaskID))
}

// TaskCapOf is callerTaskCap for another process: pid and its ancestors, and
// the task id it claims (LOOM_TASK_ID, which can only narrow). The control
// socket uses it for the connecting process (BG9-01).
func TaskCapOf(pid int, claimed string) (level, from string, err error) {
	return taskCapOf(pid, claimed, false)
}

// TaskCapOfReadOnly applies the same caller cap without publishing statefile
// warnings or migrating metadata as a side effect of a diagnostic request.
func TaskCapOfReadOnly(pid int, claimed string) (level, from string, err error) {
	return taskCapOf(pid, claimed, true)
}

func taskCapOf(pid int, claimed string, readOnly bool) (level, from string, err error) {
	consider := func(l, id string) {
		if !ValidAutonomy(l) {
			return
		}
		if level == "" {
			level, from = l, id
		} else if m := stricterAutonomy(level, l); m != level {
			level, from = m, id
		}
	}
	if claimed != "" {
		if t, _, err := readTask(claimed, readOnly, 0); err == nil {
			consider(t.Autonomy, t.ID)
		}
	}
	var tasks []TaskMeta
	if readOnly {
		var broken []taskReadProblem
		tasks, broken, err = listTaskRecords(true)
		if err == nil && len(broken) > 0 {
			err = broken[0].err // preserve ListTasks' fail-closed caller check
		}
	} else {
		tasks, err = ListTasks()
	}
	if err != nil {
		return "", "", err
	}
	for _, owner := range taskProcessOwners(pid, tasks) {
		consider(owner.task.Autonomy, owner.task.ID)
	}
	return level, from, nil
}

type taskProcessOwner struct {
	task TaskMeta
	pid  int
}

// taskProcessOwners is the kernel-backed portion of TaskCapOf, nearest
// first. Environment claims may narrow autonomy, but never establish an
// owner, team or delegation level. Cgroups also identify adopted children.
func taskProcessOwners(pid int, tasks []TaskMeta) []taskProcessOwner {
	byID := make(map[string]TaskMeta, len(tasks))
	byPID := map[int][]TaskMeta{}
	for _, task := range tasks {
		byID[task.ID] = task
		if !task.Ended() {
			if task.PID > 0 && task.ProcessStart != "" {
				byPID[task.PID] = append(byPID[task.PID], task)
			}
			if task.RunnerPID > 0 && task.RunnerStart != "" && (task.RunnerPID != task.PID || task.ProcessStart == "") {
				byPID[task.RunnerPID] = append(byPID[task.RunnerPID], task)
			}
			if task.ProcessOwnerPID > 0 && task.ProcessOwnerStart != "" {
				byPID[task.ProcessOwnerPID] = append(byPID[task.ProcessOwnerPID], task)
			}
		}
	}
	var owners []taskProcessOwner
	seen := map[string]bool{}
	add := func(task TaskMeta, pid int) {
		if !seen[task.ID] {
			owners = append(owners, taskProcessOwner{task, pid})
			seen[task.ID] = true
		}
	}
	for n := 0; pid > 1 && n < maxAncestors; n++ {
		if task, ok := byID[cgroupTask(pid)]; ok {
			add(task, pid)
		}
		if start := ProcessStart(pid); start != "" {
			for _, task := range byPID[pid] {
				if task.PID == pid && task.ProcessStart == start || task.RunnerPID == pid && task.RunnerStart == start ||
					task.ProcessOwnerPID == pid && task.ProcessOwnerStart == start {
					add(task, pid)
				}
			}
		}
		info, ok := procid.Stat(pid)
		if !ok || info.PPID == pid {
			break
		}
		pid = info.PPID
	}
	return owners
}

func checkTaskDelegation(owners []taskProcessOwner) error {
	for _, owner := range owners {
		if owner.task.Level != nil && *owner.task.Level >= 3 {
			return fmt.Errorf("task %s is L%d: L3 cannot start or continue tasks", owner.task.ID, *owner.task.Level)
		}
	}
	return nil
}

// callerAncestors observes kernel identities, not environment claims. Crossing
// into another user's parent ends this user's chain; an unreadable same-user
// process leaves the caller unknown and must not become a manual invocation.
func callerAncestors(peer int) ([]procid.Info, error) {
	var ancestors []procid.Info
	for n := 0; peer > 1 && n < maxAncestors; n++ {
		info, ok := procid.Stat(peer)
		if !ok {
			if uid, ok := procid.UID(peer); ok && uid != uint32(os.Getuid()) && len(ancestors) != 0 {
				return ancestors, nil
			}
			return nil, fmt.Errorf("无法确认 caller 进程 %d 的身份", peer)
		}
		ancestors = append(ancestors, info)
		if info.PPID <= 1 || info.PPID == peer {
			return ancestors, nil
		}
		peer = info.PPID
	}
	return nil, fmt.Errorf("无法确认 caller 进程链")
}

// AgentRunFromPeer is shared with ControlGate: only a live wrapper with
// the same process start identity establishes the calling interactive run.
// Unreadable records matter only when their wrapper is a possible caller.
func AgentRunFromPeer(peer int) (string, error) {
	return agentRunFromPeer(peer, false)
}

// AgentRunFromPeerReadOnly keeps report observations from migrating manifests
// while using the same kernel-backed caller and ambiguity checks.
func AgentRunFromPeerReadOnly(peer int) (string, error) {
	return agentRunFromPeer(peer, true)
}

func agentRunFromPeer(peer int, readOnly bool) (string, error) {
	ancestors, err := callerAncestors(peer)
	if err != nil {
		return "", err
	}
	byPID := map[int]int{}
	wrappers := map[string]int{}
	for distance, p := range ancestors {
		byPID[p.PID] = distance
		// argv is restrictive evidence only. It cannot grant a run: a
		// readable manifest and matching runtime PID/start are still required.
		if len(p.Argv) >= 4 && p.Argv[1] == "_agent" && p.Argv[3] == "--" {
			if _, seen := wrappers[p.Argv[2]]; !seen {
				wrappers[p.Argv[2]] = distance
			}
		}
	}
	list, manifest := store.ListChecked, store.Manifest
	if readOnly {
		list, manifest = store.ListReadOnly, store.ManifestReadOnly
	}
	runs, broken, err := list()
	if err != nil {
		return "", fmt.Errorf("读取 Agent caller 列表：%w", err)
	}
	matched, nearest := "", maxAncestors+1
	var failed error
	failureDistance := maxAncestors + 1
	refuse := func(distance int, err error) {
		if distance < failureDistance {
			failed, failureDistance = err, distance
		}
	}
	for _, c := range broken {
		rt, err := store.ReadWrapperProcess(c.Run)
		if distance, owned := byPID[rt.PID]; err == nil && owned && wrapperProcessAlive(rt) && ancestors[distance].Start == rt.ProcessStart {
			refuse(distance, c)
		}
	}
	for _, m := range runs {
		rt, err := store.ReadWrapperProcess(m.ID)
		if err != nil {
			continue // checked below if this run is named by an ancestor wrapper
		}
		distance, owned := byPID[rt.PID]
		if !owned || !wrapperProcessAlive(rt) || ancestors[distance].Start != rt.ProcessStart {
			continue
		}
		if distance < nearest {
			matched, nearest = m.ID, distance
		}
	}
	for run, distance := range wrappers {
		if distance > nearest {
			continue // the nearer verified caller already establishes identity
		}
		if _, err := manifest(run); err != nil {
			refuse(distance, fmt.Errorf("读取 Agent caller %s：%w", run, err))
			continue
		}
		rt, err := store.ReadWrapperProcess(run)
		if err != nil {
			refuse(distance, fmt.Errorf("读取 Agent caller %s：%w", run, err))
		} else if rt.PID != ancestors[distance].PID || rt.ProcessStart != ancestors[distance].Start || !wrapperProcessAlive(rt) {
			refuse(distance, fmt.Errorf("Agent caller %s 的进程身份无法确认", run))
		} else if distance < nearest {
			matched, nearest = run, distance
		}
	}
	if failed != nil && failureDistance <= nearest {
		return "", failed
	}
	return matched, nil
}

// verifiedTaskProcessOwners returns kernel-backed task owners without letting
// an environment claim establish identity. A damaged record is fatal only when
// the caller's scope or runner says it may own that record.
func verifiedTaskProcessOwners(peer int) ([]taskProcessOwner, error) {
	tasks, broken, err := listTaskRecords(true)
	if err != nil {
		return nil, err
	}
	if len(broken) != 0 {
		ancestors, err := callerAncestors(peer)
		if err != nil {
			return nil, err
		}
		for _, p := range ancestors {
			scoped, runner := cgroupTask(p.PID), ""
			if len(p.Argv) >= 4 && p.Argv[1] == "task" && p.Argv[2] == "_run" {
				runner = p.Argv[3] // restrictive evidence only, as for _agent above
			}
			if len(p.Argv) == 3 && p.Argv[1] == taskProcessOwnerArg {
				runner = p.Argv[2]
			}
			for _, problem := range broken {
				if problem.id == scoped || problem.id == runner {
					return nil, problem.err
				}
			}
		}
	}
	return taskProcessOwners(peer, tasks), nil
}

// TaskCallerOf returns the nearest kernel-backed task owner. Environment
// claims can narrow capabilities, but cannot establish a task or workspace.
func TaskCallerOf(peer int) (*TaskMeta, error) {
	owners, err := verifiedTaskProcessOwners(peer)
	if err != nil {
		return nil, err
	}
	if len(owners) == 0 {
		return nil, nil
	}
	for _, owner := range owners[1:] {
		if owner.pid == owners[0].pid && owner.task.ID != owners[0].task.ID {
			return nil, fmt.Errorf("ambiguous task caller identity at pid %d", owner.pid)
		}
		if err := taskRunMatches(owner.task, owners[0].task.Run); err != nil {
			return nil, fmt.Errorf("ambiguous task caller identity: %w", err)
		}
	}
	return &owners[0].task, nil
}

// TaskExecutionFromPeer returns the nearest task execution that owns peer by
// cgroup or exact process ancestry. LOOM_TASK_ID is deliberately not an input:
// a caller can narrow its autonomy with that variable, but cannot use it to
// attribute a newly created resource to another execution.
func TaskExecutionFromPeer(peer int) (TaskMeta, bool, error) {
	owners, err := verifiedTaskProcessOwners(peer)
	if err != nil {
		// Creator provenance is display-only. When the whole task store is
		// unreadable, the capability gates (TaskCapOf/TaskCallerOf) already
		// fail closed on the same read — including every fresh hello — so a
		// connection authenticated before the fault must stay live as an
		// unowned peer instead of losing its terminals. Damaged individual
		// records and every other store error still refuse explicitly.
		if errors.Is(err, fs.ErrPermission) {
			return TaskMeta{}, false, nil
		}
		return TaskMeta{}, false, err
	}
	if len(owners) == 0 {
		return TaskMeta{}, false, nil
	}
	nearest := owners[0]
	if nearest.task.ID == "" {
		return TaskMeta{}, false, fmt.Errorf("task creator at pid %d has an empty execution id", nearest.pid)
	}
	for _, owner := range owners[1:] {
		if owner.pid == nearest.pid && owner.task.ID != nearest.task.ID {
			return TaskMeta{}, false, fmt.Errorf("ambiguous task creator identity at pid %d", nearest.pid)
		}
	}
	return nearest.task, true, nil
}

// TaskRunIdentity checks message callers before interpreting the requested
// team. An unaffiliated user may explicitly select a run; an environment
// claim alone is never evidence of membership.
func TaskRunIdentity(peer int, explicit, claimed string) (string, error) {
	if explicit != "" && claimed != "" && explicit != claimed {
		return "", fmt.Errorf("--run cannot override the current LOOM_RUN_ID")
	}
	owners, err := verifiedTaskProcessOwners(peer)
	if err != nil {
		return "", err
	}
	run, known := "", len(owners) != 0
	if known {
		run = owners[0].task.Run
		for _, owner := range owners[1:] {
			if err := taskRunMatches(owner.task, run); err != nil {
				return "", fmt.Errorf("ambiguous task caller identity: %w", err)
			}
		}
	} else {
		run, err = agentRunFromPeer(peer, true)
		if err != nil {
			return "", err
		}
		known = run != ""
	}
	selected := firstNonEmpty(explicit, claimed)
	if known {
		if selected != "" {
			if err := taskRunMatches(TaskMeta{Run: run}, selected); err != nil {
				return "", fmt.Errorf("caller team: %w", err)
			}
		}
		return run, nil
	}
	if claimed != "" {
		return "", fmt.Errorf("LOOM_RUN_ID=%s does not belong to the calling process; use --run from a user terminal", claimed)
	}
	return explicit, nil
}

// capTaskAutonomy applies callerTaskCap to a requested level: an unspecified
// level takes the caller's, one with any capability the caller lacks is
// refused (BG78-01: workspace from workspace-shell adds sub-agents).
func capTaskAutonomy(requested string) (string, error) {
	limit, from, err := callerTaskCap()
	if err != nil || limit == "" {
		return requested, err
	}
	if requested == "" {
		return limit, nil
	}
	if !autonomyWithin(requested, limit) {
		hint := "--autonomy " + limit
		if limit != AutonomyReadonly {
			hint += " 或 readonly"
		}
		return "", fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能派出或续跑自主级别 %s 的任务：它多出%s；改用 %s", from, limit, requested, autonomyExtra(requested, limit), hint)
	}
	return requested, nil
}

// taskIdentityEnvironment sets LOOM_TASK_ID for a task's CLI, replacing one
// the runner inherited.
func taskIdentityEnvironment(env []string, t TaskMeta) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, envTaskID+"=") {
			out = append(out, kv)
		}
	}
	return append(out, envTaskID+"="+t.ID)
}
