package providers

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/hostenv"
	"loom/internal/worktreesetup"
)

// The Argo check of an ordinary task (FT29-01): the same once-only run a race
// member gets (runTaskCheck), for any task that carries a check command. The
// result never changes the outcome; it sits beside the worker's own ✓.

// Where a task's check command came from.
const (
	CheckSourceTask = "task" // task start --check
	CheckSourceRepo = "repo" // the repository's worktree setup
	CheckSourceRole = "role" // the role table
	// CheckSourceOff records --check '': no check, and no default either,
	// including for --again (BG33-03). Its Command is empty.
	CheckSourceOff = "off"
)

// TaskCheckSpec is the check an ordinary task runs after it reported_done.
type TaskCheckSpec struct {
	Command string `json:"command"`
	// Timeout is a Go duration; empty means DefaultCheckTimeout.
	Timeout string `json:"timeout,omitempty"`
	Source  string `json:"source"`
	// ConfirmedAt is when the user confirmed a default check that this
	// task's autonomy does not run by itself (D76); it then runs as the user.
	ConfirmedAt *time.Time `json:"confirmed_at,omitempty"`
}

// tierRunsCommands reports whether a task at this autonomy may execute
// commands itself (full, workspace-shell); readonly and workspace may not.
func tierRunsCommands(level string) bool {
	return level == AutonomyFull || level == AutonomyShell
}

// CheckAwaitsConfirm reports a repository or role default that t's autonomy
// does not allow to run by itself (D76): it is shown as 「未复核」 and runs
// only after the user confirms it (ConfirmTaskCheck), as the user. A
// confirmed check whose runner died before recording a result awaits a new
// confirmation, so it can be retried.
func CheckAwaitsConfirm(t TaskMeta) bool {
	c := t.CheckSpec
	if t.Race != nil || c == nil || c.Command == "" || c.Source != CheckSourceRepo && c.Source != CheckSourceRole || tierRunsCommands(t.Autonomy) {
		return false
	}
	return c.ConfirmedAt == nil || (t.Check == nil || t.Check.State == checkRunning) && !taskRunnerAlive(t)
}

// checkCommand is the command Argo runs for t (a race member's --check or the
// task's own) and its time limit; "" when the task has none, it is turned
// off, or it awaits the user's confirmation.
func (t TaskMeta) checkCommand() (string, time.Duration) {
	if t.Race != nil {
		return t.Race.Check, t.Race.timeout()
	}
	if c := t.CheckSpec; c != nil && !CheckAwaitsConfirm(t) {
		return c.Command, TaskRace{CheckTimeout: c.Timeout}.timeout()
	}
	return "", 0
}

// checkSandboxed reports a default check that runs in its Codex task's own
// workspace-write sandbox (D76): Claude-engine tiers have no OS sandbox, a
// full Codex task has none, and a confirmed or explicit check runs as the
// user.
func checkSandboxed(t TaskMeta) bool {
	c := t.CheckSpec
	return t.Race == nil && c != nil && (c.Source == CheckSourceRepo || c.Source == CheckSourceRole) && c.ConfirmedAt == nil &&
		t.Engine == "codex" && t.Autonomy == AutonomyShell
}

// HasCheck reports whether Argo runs a check for t once it reported_done.
func HasCheck(t TaskMeta) bool {
	cmd, _ := t.checkCommand()
	return cmd != ""
}

// resolveTaskCheck picks the check of a new execution. An explicit spec
// (--check, or the one a continuation inherits, without its confirmation)
// wins; otherwise the task takes its repository's default, then its role's.
// The more specific default wins: a repository knows its own test command, a
// role spans repositories. Race members keep their race's check.
func resolveTaskCheck(spec TaskSpec, role Role, repo string) (*TaskCheckSpec, error) {
	if c := spec.Check; c != nil {
		cmd := strings.TrimSpace(c.Command)
		if cmd == "" {
			if c.Timeout != "" {
				return nil, errors.New("--check-timeout 需要同时设置 --check")
			}
			// Recorded, so --again keeps it off instead of taking the
			// default again (BG33-03).
			return &TaskCheckSpec{Source: CheckSourceOff}, nil
		}
		if c.Timeout != "" {
			if d, err := time.ParseDuration(c.Timeout); err != nil || d <= 0 {
				return nil, errors.New("--check-timeout 要是正的时长，如 10m：" + c.Timeout)
			}
		}
		return &TaskCheckSpec{Command: cmd, Timeout: c.Timeout, Source: firstNonEmpty(c.Source, CheckSourceTask)}, nil
	}
	// A tier that may not run commands still gets the default: it shows as
	// 「未复核」 until the user confirms it (CheckAwaitsConfirm).
	if spec.Race != nil || spec.Resume || spec.ReviewTask != "" {
		return nil, nil
	}
	cfg, _, err := worktreesetup.LoadConfig(repo)
	if err != nil && !errors.Is(err, worktreesetup.ErrInvalid) {
		return nil, err
	}
	if cmd := strings.TrimSpace(cfg.Check); cmd != "" {
		return &TaskCheckSpec{Command: cmd, Source: CheckSourceRepo}, nil
	}
	if cmd := strings.TrimSpace(role.Check); cmd != "" {
		return &TaskCheckSpec{Command: cmd, Source: CheckSourceRole}, nil
	}
	return nil, nil
}

// codexWorkspaceProfile is Codex's built-in permission profile matching
// `--sandbox workspace-write` (codex-cli 0.163, `codex sandbox -P`): writes
// in the directory and /tmp, the rest read-only, no network.
const codexWorkspaceProfile = ":workspace"

// checkProcess is the check's command in the task's own isolation: the
// task's identity (LOOM_TASK_ID, so a nested loomd task start is capped
// like the task), its worktree variables and declared/standard native home;
// undeclared wrappers keep their own environment. A default check of a
// sandboxed Codex task also uses that task's sandbox.
func checkProcess(t TaskMeta, command string) (*exec.Cmd, error) {
	argv := []string{"/bin/sh", "-c", command}
	if checkSandboxed(t) {
		p, err := recordedTaskProfile(t)
		if err != nil {
			return nil, err
		}
		sandbox := append(append(append([]string{}, p.Args...), "sandbox", "-P", codexWorkspaceProfile, "-C", t.Workdir, "--"), argv...)
		if p.Alias {
			argv = LoginShellCommand(append([]string{p.Command}, sandbox...))
		} else {
			exe, err := Executable(p)
			if err != nil {
				return nil, err
			}
			argv = append([]string{exe}, sandbox...)
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = t.Workdir
	cmd.Env = taskIdentityEnvironment(ChildEnvironment(os.Environ()), t)
	if env := worktreesetup.EnvForDir(t.Workdir); len(env) > 0 {
		cmd.Env = append(cmd.Env, env...)
	}
	cmd.Env = taskRecordedHomeEnvironment(cmd.Env, t)
	cmd.Env = hostenv.StripTaskHC(cmd.Env, t.Autonomy == AutonomyFull)
	return cmd, nil
}

// ErrCheckNotConfirmable reports a confirmation the task's state no longer
// allows (HTTP 409): nothing awaits it, it was already confirmed, the
// command shown is not the task's, or the checkout is busy again.
var ErrCheckNotConfirmable = errors.New("这个复核现在不能确认运行")

// AuthorizeConfirmTaskCheck verifies read-only that the calling process has
// both the autonomy capability (D76) and team authorization to inspect and
// confirm task id's awaiting default check without converging or mutating it.
func AuthorizeConfirmTaskCheck(id string) error {
	_, err := authorizeConfirmTaskCheckReadOnly(id)
	return err
}

func authorizeConfirmTaskCheckReadOnly(id string) (taskTeamAuth, error) {
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return taskTeamAuth{}, err
	}
	if err := checkCallerConfirmCheck(cap); err != nil {
		return taskTeamAuth{}, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return taskTeamAuth{}, err
	}
	if _, err := auth.authorizeTaskReadOnly(id); err != nil {
		return taskTeamAuth{}, err
	}
	return auth, nil
}

// ConfirmTaskCheck records the user's confirmation of a check that awaits it
// (D76) and starts it as the user in a detached `loomd task _check <id>`,
// which becomes the task's runner for CheckSettled. command is the one the
// user was shown; it must still be the task's. The checkout must be idle: a
// continuation started after the dialog opened would share it.
func ConfirmTaskCheck(id, command, executable string) (TaskMeta, error) {
	auth, err := authorizeConfirmTaskCheckReadOnly(id)
	if err != nil {
		return TaskMeta{}, err
	}
	dir, err := taskDir(id)
	if err != nil {
		return TaskMeta{}, err
	}
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("%w：%s", ErrCheckNotConfirmable, fmt.Sprintf(format, a...))
	}
	first, err := ReadTask(id)
	if err != nil {
		return TaskMeta{}, err
	}
	if err := auth.authorizeRun("task", id, first.Run); err != nil {
		return TaskMeta{}, err
	}
	drainCaller, err := resolveDrainCaller()
	if err != nil {
		return TaskMeta{}, err
	}
	// Follow the global lock hierarchy (LockWorktreeMutation -> withQueueLock
	// -> withTaskLock) so check confirmation cannot race worktree deletion,
	// merge, task launch, queue draining, or another check confirmation.
	lockTarget := checkConfirmLockTarget(first)
	lockKey := WorktreeMutationLockKey(lockTarget)
	unlock, err := LockWorktreeMutationKey(lockKey)
	if err != nil {
		return TaskMeta{}, err
	}
	defer unlock()
	var result TaskMeta
	err = withQueueLock(func() error {
		var tasks []TaskMeta
		scanned := false
		if pre, preErr := ReadTask(id); preErr == nil && auth.authorizeRun("task", id, pre.Run) == nil && confirmTargetBasicOK(pre, command, lockTarget, lockKey) {
			// An unrelated unreadable record must not block every confirmation;
			// reconcile overlapping non-ended tasks here under LockWorktreeMutationKey
			// and withQueueLock BEFORE acquiring withTaskLock(id) so withTaskLock(o.ID)
			// is never nested inside withTaskLock(id).
			var listErr error
			tasks, listErr = ListTasksLenient()
			if listErr != nil {
				// The readable records still decide; the broken ones are reported.
				fmt.Fprintln(os.Stderr, "argo task: confirm check: unreadable task records:", listErr)
			}
			scanned = true
			checkRoot := taskCheckRoot(pre)
			for i := range tasks {
				o := tasks[i]
				if o.ID == id || o.Worktree != nil && o.Worktree.RemovedAt != nil {
					continue
				}
				if !o.Ended() && o.Status != TaskQueued && checkRootOverlapsTask(checkRoot, o) {
					if fresh, rerr := RefreshTask(o.ID); rerr == nil {
						tasks[i] = fresh
					} else if errors.Is(rerr, os.ErrNotExist) {
						tasks[i].ID = ""
					} else {
						var incomplete taskCleanupIncompleteError
						if errors.As(rerr, &incomplete) && !fresh.Ended() {
							tasks[i] = fresh
						}
					}
				}
			}
		}
		return withTaskLock(id, func() error {
			t, err := ReadTask(id)
			if err != nil {
				return err
			}
			if err := auth.authorizeRun("task", id, t.Run); err != nil {
				return err
			}
			switch {
			case !CheckAwaitsConfirm(t):
				return refuse("任务 %s 没有等待确认的复核（可能已经确认过）", id)
			case strings.TrimSpace(command) != t.CheckSpec.Command:
				return refuse("复核命令已不是确认框里的那条")
			case !t.Ended() || t.Outcome != OutcomeReportedDone || t.Check != nil && t.Check.State != checkRunning:
				return refuse("任务 %s 不是已汇报完成、还没复核的状态", id)
			case t.Worktree != nil && t.Worktree.RemovedAt != nil:
				return refuse("任务的工作树已删除：%s", t.Worktree.Path)
			}
			if t.Worktree != nil {
				w := *t.Worktree
				if err := checkReusableWorktree(&w); err != nil {
					return refuse("%v", err)
				}
			}
			if info, err := os.Stat(t.Workdir); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return refuse("任务的工作目录不存在：%s", t.Workdir)
				}
				return err
			} else if !info.IsDir() {
				return refuse("任务的工作目录不是目录：%s", t.Workdir)
			}
			if currentTarget := checkConfirmLockTarget(t); currentTarget != lockTarget || WorktreeMutationLockKey(currentTarget) != lockKey {
				return refuse("任务 %s 的工作树记录在确认期间发生变化，请重试", id)
			}
			if !scanned {
				// An unrelated unreadable record must not block every confirmation;
				// a queued task or active check for this checkout would share it.
				var listErr error
				tasks, listErr = ListTasksLenient()
				if listErr != nil {
					// The readable records still decide; the broken ones are reported.
					fmt.Fprintln(os.Stderr, "argo task: confirm check: unreadable task records:", listErr)
				}
			}
			checkRoot := taskCheckRoot(t)
			for _, o := range tasks {
				if o.ID == "" || o.ID == t.ID || o.Worktree != nil && o.Worktree.RemovedAt != nil {
					continue
				}
				if o.Ended() {
					if !CheckInProgress(o) || !checkRootOverlapsTask(checkRoot, o) {
						continue
					}
					return refuse("任务 %s 的复核正在同一目录排队或运行，等它结束后再复核", o.ID)
				}
				if !checkRootOverlapsTask(checkRoot, o) {
					continue
				}
				if o.Status == TaskQueued {
					return refuse("任务 %s 在排队，要在同一目录里运行；等它跑完或取消后再复核", o.ID)
				}
				return refuse("任务 %s 正在同一目录里运行，等它结束后再复核", o.ID)
			}
			log, err := os.OpenFile(filepath.Join(dir, "runner.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
			if err != nil {
				return err
			}
			defer log.Close()
			resolvedExe, err := resolveExecutableForCaller(executable, drainCaller)
			if err != nil {
				return err
			}
			now := time.Now().UTC()
			t.CheckSpec.ConfirmedAt, t.Check = &now, nil // a retry drops the interrupted claim
			runner := exec.Command(resolvedExe, "task", "_check", t.ID)
			runner.Env = detachedTaskRunnerEnvForCaller(os.Environ(), drainCaller)
			inScopeForCaller(runner, runnerScopeUnit("check-"+t.ID), drainCaller)
			runner.Dir = t.Workdir
			runner.Stdout, runner.Stderr = log, log
			runner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := runner.Start(); err != nil {
				return err
			}
			t.RunnerPID, t.RunnerStart = runner.Process.Pid, runnerStartToken(runner.Process.Pid)
			if err := writeTask(t); err != nil {
				_ = runner.Process.Kill()
				_, _ = runner.Process.Wait()
				return err
			}
			go func() { _, _ = runner.Process.Wait() }()
			result = t
			return nil
		})
	})
	return result, err
}

func confirmTargetBasicOK(t TaskMeta, command, lockTarget, lockKey string) bool {
	if !CheckAwaitsConfirm(t) || t.CheckSpec == nil || strings.TrimSpace(command) != t.CheckSpec.Command {
		return false
	}
	if !t.Ended() || t.Outcome != OutcomeReportedDone || t.Check != nil && t.Check.State != checkRunning {
		return false
	}
	if t.Worktree != nil && t.Worktree.RemovedAt != nil {
		return false
	}
	if info, err := os.Stat(t.Workdir); err != nil || !info.IsDir() {
		return false
	}
	currentTarget := checkConfirmLockTarget(t)
	return currentTarget == lockTarget && WorktreeMutationLockKey(currentTarget) == lockKey
}

func checkConfirmLockTarget(t TaskMeta) string {
	if t.Worktree != nil && t.Worktree.Repo != "" {
		return t.Worktree.Repo
	}
	return t.Workdir
}

// RunConfirmedCheck is `loomd task _check <id>`: the check a user confirmed.
// It reads the task under the task lock: ConfirmTaskCheck starts this
// process while it still holds that lock and writes the confirmation after.
func RunConfirmedCheck(id string) error {
	var t TaskMeta
	if err := withTaskLock(id, func() (err error) { t, err = ReadTask(id); return err }); err != nil {
		return err
	}
	if t.CheckSpec == nil || t.CheckSpec.ConfirmedAt == nil {
		return fmt.Errorf("task %s has no confirmed check", id)
	}
	if !matchesCurrentRunner(t.RunnerPID, t.RunnerStart) {
		return fmt.Errorf("task %s confirmed check is not assigned to runner process %d", id, os.Getpid())
	}
	// Tasks for this checkout waited for the check (QueueCheck).
	defer func() {
		if err := drainQueueAfterRunner(t); err != nil {
			fmt.Fprintln(os.Stderr, "argo task: drain queue:", err)
		}
	}()
	runTaskCheck(t)
	return nil
}
