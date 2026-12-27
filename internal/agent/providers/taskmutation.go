package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/binname"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/slots"
)

// FT29-05: the mutation check of a worktree task, on the user's click only.
// A temporary worktree takes the branch's commit, every change that is not a
// test file is put back to the base, and the task's check runs there. A
// check that fails without the fix shows its tests catch what the fix
// changed; one that still passes may be a false green. The result never
// changes the outcome. The temporary worktree is removed whatever happens;
// a runner that died leaves it for the next run to remove first.
//
// Tests and code must live in separate files: a language that keeps tests
// in the source file (Rust's #[cfg(test)] mod tests) cannot be split.

// MutationSlot is the FT20-04 heavy-work slot a mutation check takes when
// config.json defines it; without it the check runs at once and says so.
const MutationSlot = "heavy"

// Mutation states. running covers waiting for the slot (Started zero).
const (
	MutationRunning = "running"
	MutationRed     = "red"   // the check failed without the fix: the tests are effective
	MutationGreen   = "green" // it still passed: possibly a false green
	MutationTimeout = "timeout"
	MutationError   = "error"
	// MutationInconclusive: no verdict either way (BG496-01). The check did
	// not pass in the temporary tree even with the fix (the baseline), or
	// the run without it was killed by a signal.
	MutationInconclusive = "inconclusive"
)

// MutationBaseline is the check's run in the temporary tree before anything
// is put back: it must pass for the run without the fix to mean anything.
// The tree is a fresh checkout, so what git ignores (node_modules, .venv,
// generated code) and the worktree's setup are not there.
type MutationBaseline struct {
	State    string   `json:"state"` // passed, failed, signal, timeout, error
	ExitCode *int     `json:"exit_code,omitempty"`
	Tail     []string `json:"tail"`
	Log      string   `json:"log"`
	Error    string   `json:"error,omitempty"`
}

// TaskMutation is the latest mutation check of a task (meta mutation).
type TaskMutation struct {
	State   string `json:"state"`
	Command string `json:"command"`
	// Commit is the branch's commit taken; Base the commit the non-test
	// changes were put back to.
	Commit string `json:"commit"`
	Base   string `json:"base"`
	// Reverted are the non-test paths put back (first maxMutationPaths of
	// RevertedTotal); Tests the changed test files kept.
	Reverted      []string   `json:"reverted"`
	RevertedTotal int        `json:"reverted_total"`
	Tests         []string   `json:"tests"`
	ExitCode      *int       `json:"exit_code,omitempty"`
	Queued        time.Time  `json:"queued"`
	Started       *time.Time `json:"started,omitempty"`
	Finished      *time.Time `json:"finished,omitempty"`
	DurationMs    int64      `json:"duration_ms,omitempty"`
	// Slot is the heavy slot held; SlotNote says why none was.
	Slot         string   `json:"slot,omitempty"`
	SlotNote     string   `json:"slot_note,omitempty"`
	QueueMessage string   `json:"queue_message,omitempty"`
	Tail         []string `json:"tail"`
	Log          string   `json:"log"`
	Error        string   `json:"error,omitempty"`
	// Baseline is the run with the fix still in place (BG496-01).
	Baseline *MutationBaseline `json:"baseline,omitempty"`
	// RunnerPID/RunnerStart identify the `loomd task _mutate` process.
	RunnerPID   int    `json:"runner_pid"`
	RunnerStart string `json:"runner_start,omitempty"`
}

const maxMutationPaths = 100

// taskMutationMarkerPrefix marks an active detached `task _mutate` runner as a
// regular dotfile inside TasksDir so another process's taskCapIndex (e.g. ptyd)
// observes the TasksDir stamp change and re-probes the settled ended task's
// meta.json without keeping every ended task in reprobe.
const taskMutationMarkerPrefix = ".mutation-"

func taskMutationMarkerPath(tasksDir, id string) string {
	return filepath.Join(tasksDir, taskMutationMarkerPrefix+id)
}

func touchTaskMutationMarker(tasksDir, id string) error {
	f, err := os.CreateTemp(tasksDir, ".tmp-mutation-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0600); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, taskMutationMarkerPath(tasksDir, id)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func removeTaskMutationMarkerIfOwned(id string, runnerPID int, runnerStart string) {
	dir, err := taskDir(id)
	if err != nil {
		return
	}
	_ = removeTaskMutationMarkerInDirIfOwned(filepath.Dir(dir), id, runnerPID, runnerStart)
}

func removeTaskMutationMarkerInDirIfOwned(tasksDir, id string, runnerPID int, runnerStart string) bool {
	tDir := filepath.Join(tasksDir, id)
	if _, err := os.Stat(tDir); errors.Is(err, os.ErrNotExist) {
		rmErr := os.Remove(taskMutationMarkerPath(tasksDir, id))
		return rmErr == nil || errors.Is(rmErr, os.ErrNotExist)
	} else if err != nil {
		return false
	}
	lockPath := filepath.Join(tDir, "lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	defer f.Close()
	lockMode := syscall.LOCK_EX
	if runnerPID == 0 {
		lockMode |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), lockMode); err != nil {
		return false
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	metaBytes, err := os.ReadFile(filepath.Join(tDir, "meta.json"))
	if errors.Is(err, os.ErrNotExist) {
		if _, dirErr := os.Stat(tDir); errors.Is(dirErr, os.ErrNotExist) {
			rmErr := os.Remove(taskMutationMarkerPath(tasksDir, id))
			return rmErr == nil || errors.Is(rmErr, os.ErrNotExist)
		}
		return false
	}
	if err != nil {
		return false
	}
	var cur TaskMeta
	if err := json.Unmarshal(metaBytes, &cur); err != nil {
		return false
	}
	if cur.Mutation != nil && cur.Mutation.State == MutationRunning {
		if runnerPID == 0 {
			if taskMutationPIDAncestryActive(cur) {
				return true
			}
		} else if cur.Mutation.RunnerPID != runnerPID || (runnerStart != "" && cur.Mutation.RunnerStart != runnerStart) {
			return true
		}
	}
	rmErr := os.Remove(taskMutationMarkerPath(tasksDir, id))
	return rmErr == nil || errors.Is(rmErr, os.ErrNotExist)
}

func sweepDeadTaskMutationMarker(tasksDir, id string) bool {
	return removeTaskMutationMarkerInDirIfOwned(tasksDir, id, 0, "")
}

// mutationTestPath reports a test file by its repository path: the guard's
// test file names (_test.*, *.test.*, test_*.py) or anything under a tests/
// or Go testdata/ directory. The path is git's, so a symlink is judged by
// its own name, not by what it points to.
var mutationTestDir = regexp.MustCompile(`(?:^|/)(?:tests|testdata)/`)

func mutationTestPath(p string) bool {
	return testFile.MatchString(p) || mutationTestDir.MatchString(p)
}

// mutationCommand is the check the mutation runs: a race member's or the
// task's own, confirmed or not (the user's click is the confirmation).
func mutationCommand(t TaskMeta) (string, time.Duration) {
	if t.Race != nil {
		return t.Race.Check, t.Race.timeout()
	}
	if c := t.CheckSpec; c != nil && c.Command != "" {
		return c.Command, TaskRace{CheckTimeout: c.Timeout}.timeout()
	}
	return "", 0
}

func mutationAlive(m *TaskMutation) bool {
	return m != nil && m.RunnerPID > 0 && taskProcessAlive(m.RunnerPID) && (m.RunnerStart == "" || ProcessStart(m.RunnerPID) == m.RunnerStart)
}

// MutationUnavailable is why the card's 「变异验证」 is greyed out, or "".
func MutationUnavailable(t TaskMeta) string {
	switch cmd, _ := mutationCommand(t); {
	case cmd == "":
		return "这个任务没有 check（task start --check，或仓库 / 角色的默认 check）"
	case t.Worktree == nil || (t.Worktree.BaseCommit == "" && (!t.Worktree.Adopted || t.Worktree.Base == "")):
		return "不是 Argo 工作树任务，没有 base 可以恢复"
	case !t.Ended():
		return "任务还在运行，结束后再做"
	case t.Mutation != nil && t.Mutation.State == MutationRunning && mutationAlive(t.Mutation):
		return "变异验证正在运行"
	}
	return ""
}

// mutationBranchCommit is the commit the task's branch points at now.
func mutationBranchCommit(w *TaskWorktree) (string, error) {
	out, err := gitx.Run(context.Background(), w.Repo, nil, "rev-parse", "--verify", "--end-of-options", "refs/heads/"+w.Branch+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("读不到分支 %s：%w", w.Branch, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// mutationBaseCommit resolves the base commit for a mutation check against the
// already-resolved branch commit SHA. Non-adopted worktrees stay strictly
// pinned to w.BaseCommit; adopted worktrees resolve live merge-base against
// w.Base in w.Repo (falling back to w.BaseCommit only when live base resolution
// fails, e.g. a deleted base ref).
func mutationBaseCommit(w *TaskWorktree, commit string) (string, error) {
	if w == nil {
		return "", errors.New("不是 Argo 工作树任务，没有 base 可以恢复")
	}
	if !w.Adopted {
		if w.BaseCommit == "" {
			return "", errors.New("不是 Argo 工作树任务，没有 base 可以恢复")
		}
		return w.BaseCommit, nil
	}
	var mbErr error
	if w.Base != "" {
		baseRef := resolveBaseRef(w.Repo, w.Base)
		out, err := gitx.Run(context.Background(), w.Repo, nil, "merge-base", "--end-of-options", baseRef, commit)
		if err == nil {
			if sha := strings.TrimSpace(string(out)); sha != "" {
				return sha, nil
			}
		} else {
			mbErr = err
		}
	}
	if w.BaseCommit != "" {
		out, err := gitx.Run(context.Background(), w.Repo, nil, "rev-parse", "--verify", "--end-of-options", w.BaseCommit+"^{commit}")
		if err == nil {
			if sha := strings.TrimSpace(string(out)); sha != "" {
				return sha, nil
			}
		}
		return "", fmt.Errorf("读不到基线提交 %s：%w", shortCommit(w.BaseCommit), err)
	}
	if mbErr != nil {
		return "", fmt.Errorf("读不到基线 %s 的共同祖先：%w", w.Base, mbErr)
	}
	return "", errors.New("不是 Argo 工作树任务，没有 base 可以恢复")
}

// MutationOffer is what the confirmation dialog shows: the command and the
// commit it will take. Reason is set when it cannot run.
type MutationOffer struct {
	Command string `json:"command,omitempty"`
	Commit  string `json:"commit,omitempty"`
	Base    string `json:"base,omitempty"`
	Branch  string `json:"branch,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// OfferMutation is the dialog's view of t.
func OfferMutation(t TaskMeta) MutationOffer {
	if why := MutationUnavailable(t); why != "" {
		return MutationOffer{Reason: why}
	}
	cmd, _ := mutationCommand(t)
	commit, err := mutationBranchCommit(t.Worktree)
	if err != nil {
		return MutationOffer{Reason: err.Error()}
	}
	base, err := mutationBaseCommit(t.Worktree, commit)
	if err != nil {
		return MutationOffer{Reason: err.Error()}
	}
	return MutationOffer{Command: cmd, Commit: commit, Base: base, Branch: t.Worktree.Branch}
}

// ErrMutationRefused is a start the task's state no longer allows (HTTP 409):
// it became unavailable, or the command or commit the user confirmed is no
// longer the task's.
var ErrMutationRefused = errors.New("现在不能做变异验证")

// StartTaskMutation records a mutation check the user confirmed and starts
// its detached `loomd task _mutate <id>` runner. command and commit are what
// the dialog showed; both must still hold.
func StartTaskMutation(id, command, commit, executable string) (TaskMeta, error) {
	dir, err := taskDir(id)
	if err != nil {
		return TaskMeta{}, err
	}
	refuse := func(format string, a ...any) error {
		return fmt.Errorf("%w：%s", ErrMutationRefused, fmt.Sprintf(format, a...))
	}
	var result TaskMeta
	err = withTaskLock(id, func() error {
		t, err := ReadTask(id)
		if err != nil {
			return err
		}
		if why := MutationUnavailable(t); why != "" {
			return refuse("%s", why)
		}
		cmd, _ := mutationCommand(t)
		if strings.TrimSpace(command) != cmd {
			return refuse("check 命令已不是确认框里的那条")
		}
		now, err := mutationBranchCommit(t.Worktree)
		if err != nil {
			return refuse("%v", err)
		}
		if commit != now {
			return refuse("分支 %s 在确认后有了新提交（%s），请重新打开再确认", t.Worktree.Branch, shortCommit(now))
		}
		base, err := mutationBaseCommit(t.Worktree, commit)
		if err != nil {
			return refuse("%v", err)
		}
		logPath := filepath.Join(dir, "mutation.log")
		log, err := os.OpenFile(filepath.Join(dir, "runner.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		defer log.Close()
		prevMutation := t.Mutation
		runner := exec.Command(executable, "task", "_mutate", t.ID)
		runner.Env = detachedTaskRunnerEnv(os.Environ())
		runner.Dir = t.Worktree.Repo
		runner.Stdout, runner.Stderr = log, log
		runner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := runner.Start(); err != nil {
			return err
		}
		t.Mutation = &TaskMutation{
			State: MutationRunning, Command: cmd, Commit: commit, Base: base, Queued: time.Now().UTC(),
			Reverted: []string{}, Tests: []string{}, Tail: []string{}, Log: logPath,
			RunnerPID: runner.Process.Pid, RunnerStart: runnerStartToken(runner.Process.Pid),
		}
		if err := writeTask(t); err != nil {
			_ = runner.Process.Kill()
			_, _ = runner.Process.Wait()
			return err
		}
		tasksDir := filepath.Dir(dir)
		runnerPID := runner.Process.Pid
		runnerStart := t.Mutation.RunnerStart
		if err := touchTaskMutationMarker(tasksDir, id); err != nil {
			_ = runner.Process.Kill()
			_, _ = runner.Process.Wait()
			t.Mutation = prevMutation
			_ = writeTask(t)
			return err
		}
		go func() {
			_, _ = runner.Process.Wait()
			_ = removeTaskMutationMarkerInDirIfOwned(tasksDir, id, runnerPID, runnerStart)
		}()
		result = t
		return nil
	})
	return result, err
}

func shortCommit(c string) string { return c[:min(len(c), 10)] }

// mutationFault, when set by a test, fails the run at a named stage
// ("worktree", "baseline", "revert", "check") to prove nothing is left
// behind.
var mutationFault func(stage string) error

// RunTaskMutation is `loomd task _mutate <id>`. It reads the record under the
// task lock: StartTaskMutation starts it while holding that lock.
func RunTaskMutation(id string) error {
	var t TaskMeta
	if err := withTaskLock(id, func() (err error) { t, err = ReadTask(id); return err }); err != nil {
		return err
	}
	m := t.Mutation
	if m == nil || m.State != MutationRunning || !matchesCurrentRunner(m.RunnerPID, m.RunnerStart) {
		return fmt.Errorf("task %s has no mutation check for this process", id)
	}
	defer removeTaskMutationMarkerIfOwned(id, m.RunnerPID, m.RunnerStart)
	tree, err := TaskFile(id, "mutation-tree")
	if err != nil {
		return err
	}
	record := func(change func(*TaskMutation)) {
		if _, err := updateTask(id, func(cur *TaskMeta) bool {
			if cur.Mutation == nil || cur.Mutation.RunnerPID != m.RunnerPID || (m.RunnerStart != "" && cur.Mutation.RunnerStart != m.RunnerStart) {
				return false // a newer run owns the record
			}
			change(cur.Mutation)
			return true
		}); err != nil {
			fmt.Fprintln(os.Stderr, "argo task: record mutation:", err)
		}
	}
	treeCreated := false
	finish := func(state string, code *int, cause, log string) {
		now := time.Now().UTC()
		// The worktree goes first: a result is only recorded once nothing
		// is left behind, or says what was.
		if treeCreated {
			if err := removeMutationTree(t.Worktree.Repo, tree); err != nil {
				cause = strings.TrimPrefix(cause+"；临时工作树没有删掉："+err.Error(), "；")
			}
		}
		record(func(x *TaskMutation) {
			x.State, x.ExitCode, x.Error, x.Finished, x.QueueMessage = state, code, cause, &now, ""
			if x.Started != nil {
				x.DurationMs = now.Sub(*x.Started).Milliseconds()
			}
			x.Tail = checkTail(log)
		})
	}
	_, timeout := mutationCommand(t)
	// A runner that died earlier may have left its worktree.
	if err := removeMutationTree(t.Worktree.Repo, tree); err != nil {
		finish(MutationError, nil, "上一次留下的临时工作树删不掉："+err.Error(), m.Log)
		return nil
	}
	held, slotNote, err := acquireMutationSlot(id, record)
	if err != nil {
		finish(MutationError, nil, "等重活名额失败："+err.Error(), m.Log)
		return nil
	}
	defer held.Release()
	started := time.Now().UTC()
	record(func(x *TaskMutation) {
		x.Started, x.QueueMessage, x.SlotNote = &started, "", slotNote
		if held != nil {
			x.Slot = MutationSlot
		}
	})
	reverted, tests, list, err := diffMutationPaths(t)
	if err != nil {
		finish(MutationError, nil, err.Error(), m.Log)
		return nil
	}
	record(func(x *TaskMutation) {
		x.RevertedTotal, x.Reverted, x.Tests = len(reverted), reverted[:min(len(reverted), maxMutationPaths)], tests[:min(len(tests), maxMutationPaths)]
	})
	if len(reverted) == 0 {
		finish(MutationError, nil, "分支相对 base 只改了测试文件，没有可以去掉的修复", m.Log)
		return nil
	}
	treeCreated = true
	if err := checkoutMutationTree(t, tree); err != nil {
		finish(MutationError, nil, err.Error(), m.Log)
		return nil
	}
	baseLog := filepath.Join(filepath.Dir(m.Log), "mutation-baseline.log")
	bState, bCode, bCause := runMutationCheck(t, tree, m.Command, timeout, baseLog, "baseline")
	baseline := &MutationBaseline{State: baselineStates[bState], ExitCode: bCode, Tail: checkTail(baseLog), Log: baseLog, Error: bCause}
	record(func(x *TaskMutation) { x.Baseline = baseline })
	switch bState {
	case MutationGreen:
	case MutationError:
		finish(MutationError, nil, "保留修复的基线没能运行："+bCause, baseLog)
		return nil
	default:
		why := "保留修复时 check 也没有通过"
		if bCode != nil {
			why += fmt.Sprintf("（退出码 %d）", *bCode)
		} else if bCause != "" {
			why += "（" + bCause + "）"
		}
		finish(MutationInconclusive, nil, why+"：临时工作树是新检出，没有被 git 忽略的依赖、生成物和 worktree setup 环境，去掉修复后的结果不能说明什么", baseLog)
		return nil
	}
	if err := revertMutationTree(t, tree, list); err != nil {
		finish(MutationError, nil, err.Error(), m.Log)
		return nil
	}
	state, code, cause := runMutationCheck(t, tree, m.Command, timeout, m.Log, "check")
	finish(state, code, cause, m.Log)
	return nil
}

// baselineStates names a baseline run's outcome in check terms.
var baselineStates = map[string]string{
	MutationGreen: "passed", MutationRed: "failed", MutationInconclusive: "signal", MutationTimeout: "timeout", MutationError: "error",
}

// acquireMutationSlot waits for the heavy slot when config.json defines it.
// Without the definition it returns nil and the note the card shows.
func acquireMutationSlot(id string, record func(func(*TaskMutation))) (*slots.Held, string, error) {
	held, err := slots.Acquire(context.Background(), slots.Request{
		Name: MutationSlot, Command: []string{binname.Name, "task", "_mutate", id},
		Progress: func(p slots.Progress) {
			record(func(x *TaskMutation) {
				x.QueueMessage = fmt.Sprintf("等重活名额 %s：占用 %d/%d，前面 %d 个", MutationSlot, p.Busy, p.Max, p.Ahead)
			})
		},
	})
	if errors.Is(err, slots.ErrUnknown) {
		return nil, fmt.Sprintf("没有配置重活名额 %s（config.json slots.%s.max），没有排队", MutationSlot, MutationSlot), nil
	}
	return held, "", err
}

// diffMutationPaths lists the branch commit's changes against the base directly
// from the repository object database: the non-test paths revertMutationTree
// puts back (also as NUL-separated pathspecs) and the kept test files.
func diffMutationPaths(t TaskMeta) (reverted, tests []string, list []byte, err error) {
	m, w := t.Mutation, t.Worktree
	// -z: names come raw (no quoting of unusual characters); --no-renames: a
	// rename is a deletion and an addition, each judged by its own path.
	out, err := gitx.Run(context.Background(), w.Repo, nil, "diff", "--name-only", "-z", "--no-renames", m.Base, m.Commit)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("读改动列表失败：%w", err)
	}
	var names bytes.Buffer
	for _, p := range strings.Split(string(out), "\x00") {
		switch {
		case p == "":
		case mutationTestPath(p):
			tests = append(tests, p)
		default:
			reverted = append(reverted, p)
			names.WriteString(p)
			names.WriteByte(0)
		}
	}
	return reverted, tests, names.Bytes(), nil
}

// checkoutMutationTree checks out the branch's commit into tree.
func checkoutMutationTree(t TaskMeta, tree string) error {
	m, w := t.Mutation, t.Worktree
	ctx := context.Background()
	// No hooks: the repository's post-checkout must not see this tree.
	if _, err := gitx.Run(ctx, w.Repo, nil, "-c", "core.hooksPath="+os.DevNull, "worktree", "add", "--detach", "--force", tree, m.Commit); err != nil {
		return fmt.Errorf("建临时工作树失败：%w", err)
	}
	if mutationFault != nil {
		if err := mutationFault("worktree"); err != nil {
			return err
		}
	}
	return nil
}

// revertMutationTree puts the listed non-test paths back to the base.
func revertMutationTree(t TaskMeta, tree string, list []byte) error {
	if mutationFault != nil {
		if err := mutationFault("revert"); err != nil {
			return err
		}
	}
	// Literal pathspecs: a name with * ? [ or a leading :! is that one file.
	// A path the base does not have is removed, one it has comes back as it was there.
	if _, err := gitx.Run(context.Background(), tree, list, "--literal-pathspecs", "restore", "--source="+t.Mutation.Base, "--staged", "--worktree",
		"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return fmt.Errorf("把非测试改动恢复成 base 失败：%w", err)
	}
	return nil
}

// runMutationCheck runs the check in the tree's counterpart of the task's
// directory, as the user (the click confirmed it), with the check's time
// limit.
func runMutationCheck(t TaskMeta, tree, command string, timeout time.Duration, logPath, stage string) (string, *int, string) {
	if mutationFault != nil {
		if err := mutationFault(stage); err != nil {
			return MutationError, nil, err.Error()
		}
	}
	dir, err := mutationDir(t, tree)
	if err != nil {
		return MutationError, nil, err.Error()
	}
	out, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return MutationError, nil, err.Error()
	}
	defer out.Close()
	run := t
	run.Race, run.Workdir = nil, dir
	run.CheckSpec = &TaskCheckSpec{Command: command, Source: CheckSourceTask}
	cmd, err := checkProcess(run, command)
	if err != nil {
		return MutationError, nil, err.Error()
	}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	inScope(cmd, taskRunScopeUnit(t.ID, "mutation"))
	if err := cmd.Start(); err != nil {
		return MutationError, nil, err.Error()
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		code := cmd.ProcessState.ExitCode()
		var exit *exec.ExitError
		switch {
		case err == nil:
			return MutationGreen, &code, ""
		case errors.As(err, &exit):
			// A kill (OOM, the user, a watchdog) says nothing about the tests.
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return MutationInconclusive, nil, fmt.Sprintf("被信号 %s 终止", ws.Signal())
			}
			// Shells can turn a signaled child into 128+signal while
			// the shell itself exits normally. Keep that outcome inconclusive too.
			if code >= 128 {
				return MutationInconclusive, &code, fmt.Sprintf("退出码 %d（shell 的信号退出状态），没有结论", code)
			}
			return MutationRed, &code, ""
		default:
			return MutationError, nil, err.Error()
		}
	case <-timer.C:
		_ = signalTaskGroup(cmd.Process.Pid, syscall.SIGKILL)
		<-done
		return MutationTimeout, nil, fmt.Sprintf("超过 %s 未结束，已终止（没有结论）", timeout)
	}
}

// mutationDir is the task's directory inside tree. Both sides are resolved
// first: a worktree recorded through a symlink (macOS /tmp) and a workdir
// recorded resolved are still the same place, even after the worktree itself
// has been removed.
func mutationDir(t TaskMeta, tree string) (string, error) {
	root := paths.Canonical(t.Worktree.Path)
	work := paths.Canonical(t.Workdir)
	rel, err := filepath.Rel(root, work)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("任务目录 %s 不在它的工作树 %s 里", t.Workdir, t.Worktree.Path)
	}
	return filepath.Join(tree, rel), nil
}

// removeMutationTree removes the temporary worktree and git's record of it,
// and only that record: `git worktree prune` would also drop the records of
// the user's own worktrees whose directories are gone (an unmounted disk).
func removeMutationTree(repo, tree string) error {
	if _, err := os.Lstat(tree); err == nil {
		// Fails for a half-made tree git does not know yet; RemoveAll follows.
		if _, removeErr := gitx.Run(context.Background(), repo, nil, "worktree", "remove", "--force", "--force", tree); removeErr == nil {
			if _, statErr := os.Lstat(tree); errors.Is(statErr, os.ErrNotExist) {
				return nil
			}
		}
		if err := os.RemoveAll(tree); err != nil {
			return err
		}
	}
	_, common, ok := gitx.Dirs(repo)
	if !ok {
		return fmt.Errorf("%s 不是 git 仓库", repo)
	}
	records, err := filepath.Glob(filepath.Join(common, "worktrees", "*", "gitdir"))
	if err != nil {
		return err
	}
	want := map[string]bool{filepath.Join(tree, ".git"): true}
	if parent, err := filepath.EvalSymlinks(filepath.Dir(tree)); err == nil {
		want[filepath.Join(parent, filepath.Base(tree), ".git")] = true
	}
	for _, r := range records {
		b, err := os.ReadFile(r)
		if err == nil && want[filepath.Clean(strings.TrimSpace(string(b)))] {
			if err := os.RemoveAll(filepath.Dir(r)); err != nil {
				return err
			}
		}
	}
	return nil
}

// MutationView is the card's and task status's view of the latest mutation
// check: a dead runner's running record reads as an error.
func MutationView(t TaskMeta) *TaskMutation {
	m := t.Mutation
	if m == nil {
		return nil
	}
	v := *m
	if v.State == MutationRunning && !mutationAlive(m) {
		if cur, err := ReadTask(t.ID); err == nil && cur.Mutation != nil && cur.Mutation.RunnerPID == m.RunnerPID && cur.Mutation.State != MutationRunning {
			v = *cur.Mutation // it finished between the two reads
		} else {
			v.State, v.QueueMessage = MutationError, ""
			v.Error = "变异验证没有留下结果（runner 已退出）；可以再做一次，会先删掉留下的临时工作树"
		}
	}
	v.Tail = append([]string{}, v.Tail...)
	for i, l := range v.Tail {
		v.Tail[i] = model.Clean(l)
	}
	return &v
}

// MutationText is the one-line result the card and task status show.
func MutationText(m *TaskMutation) string {
	switch m.State {
	case MutationRunning:
		if m.Started == nil {
			return "排队中（" + firstNonEmpty(model.Clean(m.QueueMessage), "等重活名额") + "）"
		}
		return "运行中 · " + model.Clean(m.Command)
	case MutationRed:
		return fmt.Sprintf("去掉修复后测试失败 ✓（测试有效）· 恢复了 %d 个非测试文件", m.RevertedTotal)
	case MutationGreen:
		return fmt.Sprintf("去掉修复后测试仍通过 ✗（可能是假绿）· 恢复了 %d 个非测试文件", m.RevertedTotal)
	case MutationTimeout:
		return "超时，没有结论 · " + model.Clean(m.Error)
	case MutationInconclusive:
		return "没有结论 · " + model.Clean(m.Error)
	}
	return "没能完成 · " + model.Clean(m.Error)
}
