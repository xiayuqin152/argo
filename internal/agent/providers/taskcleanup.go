package providers

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"time"

	"loom/internal/userscope"
)

type taskCleanupScope interface {
	Populated() (bool, error)
}

var openTaskCleanupScope = func(ctx context.Context, unit string) (taskCleanupScope, error) {
	scope, err := userscope.Open(ctx, unit)
	if scope == nil {
		return nil, err
	}
	return scope, err
}

var taskCleanupGroupAlive = func(pid int) bool {
	return pid > 0 && !errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH)
}

// A pin owns an exited, unreaped child in the original group. Its parent
// serializes group signals and the one Wait that releases that kernel anchor.
// A member snapshot or a process handle alone cannot provide this contract.
type taskGroupPin interface {
	Signal(TaskMeta, syscall.Signal) error
	Empty() (bool, error)
	Close() error
}

var errTaskGroupUnverified = errors.New("task process group ownership unverified; further signalling stopped, cleanup incomplete")

// WaitDelay bounds inherited pipes after exit, not a still-running child.
// If ownership cannot be established, stop signalling and report a pending
// Wait after this deadline. The existing Wait goroutine still reaps on exit.
var taskCleanupWaitLimit = 2 * taskStopGrace

// The recorded scope identifies only this execution's current attempt. It
// does not establish exclusive ownership of every process born inside it.
// Never derive a target from the caller's cgroup, environment, workdir, family,
// check, runner or terminal. Older loom-task units retain their exact identity.
func taskWorkerScope(t TaskMeta) (string, error) {
	if runtime.GOOS != "linux" || t.Scope == "" {
		return "", nil
	}
	part := fmt.Sprintf("r%d", t.Attempts)
	if t.Scope != taskScopeUnit(t.ID, part) && t.Scope != "loom-task-"+t.ID+"-"+part+".scope" {
		return "", fmt.Errorf("scope %q does not belong to task %s attempt %d", t.Scope, t.ID, t.Attempts)
	}
	return t.Scope, nil
}

type taskCleanup struct {
	scope taskCleanupScope
	group taskGroupPin
}

func (c *taskCleanup) closeGroup() error {
	if c.group == nil {
		return nil
	}
	err := c.group.Close()
	c.group = nil
	return err
}

// An empty snapshot can race with a same-session member joining the group.
// Check absence after releasing the anchor; this probe never authorizes a signal.
func (c *taskCleanup) releaseEmptyGroup(pid int) error {
	if err := c.closeGroup(); err != nil {
		return err
	}
	if taskCleanupGroupAlive(pid) {
		return fmt.Errorf("%w: group remains after anchor release", errTaskGroupUnverified)
	}
	return nil
}

func (c *taskCleanup) signalGroup(t TaskMeta, sig syscall.Signal) (bool, error) {
	if c.group == nil {
		if t.PID <= 0 || !taskCleanupGroupAlive(t.PID) {
			return false, nil
		}
		return false, fmt.Errorf("%w: no held group anchor for pid=%d", errTaskGroupUnverified, t.PID)
	}
	if err := c.group.Signal(t, sig); err != nil {
		if runtime.GOOS == "darwin" && errors.Is(err, syscall.EPERM) {
			// XNU killpg excludes zombies and returns EPERM when it finds no
			// signalable member, including an anchor-only group. Observe that
			// case after the failed signal; this never authorizes another one.
			// A remaining member or failed observation retains the error.
			if empty, checkErr := c.group.Empty(); checkErr == nil && empty {
				return false, c.releaseEmptyGroup(t.PID)
			}
		}
		return false, fmt.Errorf("%w: %w", errTaskGroupUnverified, err)
	}
	return true, nil
}

func waitTaskCleanup(done <-chan error) error {
	timer := time.NewTimer(taskCleanupWaitLimit)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errors.New("task worker Wait still pending; cleanup incomplete")
	}
}

// checkScopeEmpty observes residual processes without signalling them. A
// detached service may serve other tasks even while it remains in this scope.
// Until its owner provides independent service supervision, scope membership
// cannot authorize termination. Read failures never widen the signal target.
func (c *taskCleanup) checkScopeEmpty(ctx context.Context, t TaskMeta) error {
	unit, err := taskWorkerScope(t)
	if err != nil || unit == "" {
		return err
	}
	if c.scope == nil {
		c.scope, err = openTaskCleanupScope(ctx, unit)
	}
	if err != nil || c.scope == nil {
		return err
	}
	alive, err := c.scope.Populated()
	if err != nil {
		return err
	}
	if alive {
		return fmt.Errorf("task scope %s still has processes; exclusive ownership is unknown, left untouched", unit)
	}
	return nil
}

// advance retains the anchor through TERM and the persisted grace deadline.
// Even after Cmd.Wait returns, the kernel group remains pinned until the final
// KILL selects its current members, or the caller observes early completion.
// A probe after release reports absence/residue only; it never authorizes a signal.
func (c *taskCleanup) advance(t *TaskMeta, now func() time.Time, grace time.Duration) (bool, error) {
	if !t.StopRequested {
		return true, nil
	}
	if t.StopKilled != nil {
		if !taskCleanupGroupAlive(t.PID) {
			return true, nil
		}
		if now().Sub(*t.StopKilled) >= taskCleanupWaitLimit {
			return false, errors.New("task process group still has processes after KILL; cleanup incomplete")
		}
		return false, nil
	}
	if t.StopSignaled == nil {
		if sent, err := c.signalGroup(*t, syscall.SIGTERM); err != nil || !sent {
			return !sent && err == nil, err
		}
		at := now().UTC()
		t.StopSignaled = &at
		return false, nil
	}
	if now().Sub(*t.StopSignaled) < grace {
		return false, nil
	}
	if sent, err := c.signalGroup(*t, syscall.SIGKILL); err != nil || !sent {
		return !sent && err == nil, err
	}
	at := now().UTC()
	t.StopKilled = &at
	if err := c.closeGroup(); err != nil {
		return false, err
	}
	return !taskCleanupGroupAlive(t.PID), nil
}

// A cleanup failure must remain visible even on a cancelled task. failTask's
// ordinary stop handling clears errors, which would hide unreclaimed resources.
func failTaskCleanup(id string, cause error) error {
	_, err := updateTask(id, func(t *TaskMeta) bool {
		if t.Ended() {
			return false
		}
		now := time.Now().UTC()
		t.Status, t.Finished, t.RetryAt, t.AutoPending = TaskFailed, &now, nil, false
		t.setError(cause.Error(), "任务进程回收失败", "task_cleanup_failed")
		return true
	})
	return errors.Join(cause, err)
}
