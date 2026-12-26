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

// taskScopeUnitExists reports whether unit was already loaded before this
// attempt started its own scope. Tests replace it to model a preset unit.
var taskScopeUnitExists = func(ctx context.Context, unit string) (bool, error) {
	return userscope.UnitExists(ctx, unit)
}

// A short-lived child can outlive the CLI by a few milliseconds while it
// exits. Poll before treating a populated scope as residue, and bound the
// exclusive reaping window after TERM and after KILL+stop.
var (
	taskScopeGraceWait = 300 * time.Millisecond
	taskScopeGracePoll = 30 * time.Millisecond
	taskScopeReapWait  = 2 * time.Second
	taskScopeReapPoll  = 30 * time.Millisecond
)

type taskCleanupScopeIdentity interface {
	InvocationID() string
}

type taskCleanupScopeUnit interface {
	Unit() string
}

type taskCleanupSignaler interface {
	Signal(context.Context, syscall.Signal) error
}

type taskCleanupStopper interface {
	Stop(context.Context) error
}

// taskCleanupLiveVerifier re-reads the live unit identity before signalling.
type taskCleanupLiveVerifier interface {
	LivePresent(context.Context) (bool, error)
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

// taskScopePreexists is true when the target scope unit may already belong to
// something else. An unreadable manager is treated as pre-existing so this
// attempt never claims exclusive ownership of a unit it cannot prove it made.
func taskScopePreexists(unit string) bool {
	if runtime.GOOS != "linux" || unit == "" {
		return false
	}
	exists, err := taskScopeUnitExists(context.Background(), unit)
	if err != nil {
		return true
	}
	return exists
}

// systemd-run --scope can register its transient unit a few milliseconds after
// the parent process returns from Start, so reading the new scope identity is
// retried briefly before giving up on ownership.
var (
	taskScopeInvocationRetryDelay  = 20 * time.Millisecond
	taskScopeInvocationRetryWindow = 150 * time.Millisecond
)

var taskScopePIDUnit = userscope.UnitOf

// taskScopeCreatedInvocation reads the invocation identity of a scope this
// attempt just created. Open returning nil or a transient error while systemd
// is still activating/assigning ControlGroup is retried at 20ms intervals up to
// 150ms. Empty still means ownership cannot be proven and the scope is observed
// read-only.
func taskScopeCreatedInvocation(unit string) string {
	return taskScopeCreatedInvocationForPID(unit, 0)
}

func taskScopeCreatedInvocationForPID(unit string, pid int) string {
	deadline := time.Now().Add(taskScopeInvocationRetryWindow)
	for {
		scope, err := openTaskCleanupScope(context.Background(), unit)
		if err == nil && scope != nil {
			ident, ok := scope.(taskCleanupScopeIdentity)
			if !ok {
				return ""
			}
			if named, ok := scope.(taskCleanupScopeUnit); ok && named.Unit() != unit {
				return ""
			}
			if invocation := ident.InvocationID(); invocation != "" {
				pidJoined := true
				if pid > 0 {
					if gotUnit, hasUnit := taskScopePIDUnit(pid); hasUnit && gotUnit != unit {
						pidJoined = false
					}
				}
				if pidJoined {
					return invocation
				}
			}
		}
		now := time.Now()
		if !now.Before(deadline) {
			return ""
		}
		wait := taskScopeInvocationRetryDelay
		if remaining := deadline.Sub(now); remaining < wait {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		<-timer.C
	}
}

// taskScopeCreatedOwnership returns exclusive ownership only for a started,
// non-preexisting scope created by this attempt. A failed Start never claims
// ownership even if the unit name was created externally in the meantime.
func taskScopeCreatedOwnership(unit, scopeErr string, preexisting, started bool) (bool, string) {
	return taskScopeCreatedOwnershipPID(unit, scopeErr, preexisting, started, 0)
}

func taskScopeCreatedOwnershipPID(unit, scopeErr string, preexisting, started bool, pid int) (bool, string) {
	if !started || unit == "" || scopeErr != "" || preexisting {
		return false, ""
	}
	if invocation := taskScopeCreatedInvocationForPID(unit, pid); invocation != "" {
		return true, invocation
	}
	return false, ""
}

func waitTaskScopeEmpty(ctx context.Context, scope taskCleanupScope, wait, poll time.Duration) (bool, error) {
	deadline := time.Now().Add(wait)
	for {
		alive, err := scope.Populated()
		if err != nil {
			return false, err
		}
		if !alive {
			return true, nil
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false, nil
		}
		delay := poll
		if remaining < delay {
			delay = remaining
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-timer.C:
		}
	}
}

func (c *taskCleanup) scopeExclusive(t TaskMeta, unit string) bool {
	if !t.ScopeOwned || t.ScopeInvocationID == "" {
		return false
	}
	ident, ok := c.scope.(taskCleanupScopeIdentity)
	if !ok {
		return false
	}
	current := ident.InvocationID()
	if current == "" || current != t.ScopeInvocationID {
		return false
	}
	if named, ok := c.scope.(taskCleanupScopeUnit); ok && named.Unit() != unit {
		return false
	}
	return true
}

// taskScopeLivePresent re-reads the live identity. False means the original
// scope vanished or its unit name now belongs to another invocation, which is
// equivalent to the original scope being gone. Errors keep the check closed.
func taskScopeLivePresent(ctx context.Context, scope taskCleanupScope, t TaskMeta, unit string) (bool, error) {
	if named, ok := scope.(taskCleanupScopeUnit); ok && named.Unit() != unit {
		return false, nil
	}
	if verifier, ok := scope.(taskCleanupLiveVerifier); ok {
		return verifier.LivePresent(ctx)
	}
	ident, ok := scope.(taskCleanupScopeIdentity)
	if !ok {
		return false, nil
	}
	current := ident.InvocationID()
	if current == "" || current != t.ScopeInvocationID {
		return false, nil
	}
	return true, nil
}

// reapTaskScope terminates the members of an exclusively created scope:
// TERM, up to taskScopeReapWait, then KILL plus a manager stop, then another
// bounded wait. The live invocation identity is re-checked before TERM, KILL
// and stop so a recreated same-name unit is never signalled.
func reapTaskScope(ctx context.Context, scope taskCleanupScope, t TaskMeta, unit string) error {
	signaler, ok := scope.(taskCleanupSignaler)
	if !ok {
		return fmt.Errorf("task scope %s ownership verified but signalling is unavailable", unit)
	}
	present, err := taskScopeLivePresent(ctx, scope, t, unit)
	if err != nil || !present {
		return err
	}
	termErr := signaler.Signal(ctx, syscall.SIGTERM)
	empty, waitErr := waitTaskScopeEmpty(ctx, scope, taskScopeReapWait, taskScopeReapPoll)
	if waitErr != nil {
		return errors.Join(termErr, waitErr)
	}
	if empty {
		return nil
	}
	present, err = taskScopeLivePresent(ctx, scope, t, unit)
	if err != nil {
		return errors.Join(termErr, err)
	}
	if !present {
		return nil
	}
	killErr := signaler.Signal(ctx, syscall.SIGKILL)
	var stopErr error
	if stopper, ok := scope.(taskCleanupStopper); ok {
		present, err = taskScopeLivePresent(ctx, scope, t, unit)
		if err != nil {
			stopErr = err
		} else if !present {
			return nil
		} else {
			stopErr = stopper.Stop(ctx)
		}
	}
	empty, waitErr = waitTaskScopeEmpty(ctx, scope, taskScopeReapWait, taskScopeReapPoll)
	if waitErr != nil {
		return errors.Join(termErr, killErr, stopErr, waitErr)
	}
	if !empty {
		present, err = taskScopeLivePresent(ctx, scope, t, unit)
		if err == nil && !present {
			return nil
		}
		return errors.Join(termErr, killErr, stopErr, err, fmt.Errorf("task scope %s still has processes after SIGKILL and stop", unit))
	}
	return nil
}

// taskHasTerminalReport reports whether the worker finished normally with a
// valid terminal report/question. Residual scope cleanup must not overwrite
// such a result with task_cleanup_failed.
func taskHasTerminalReport(t TaskMeta) bool {
	if t.Status != TaskDone || t.StopRequested {
		return false
	}
	switch taskOutcome(t) {
	case OutcomeReportedDone, OutcomePartial, OutcomeBlocked:
		return true
	}
	return false
}

// checkScopeEmpty observes residual processes without signalling them unless
// this attempt created the scope exclusively and its recorded invocation
// identity still matches. A detached service may serve other tasks even while
// it remains in this scope. Until its owner provides independent service
// supervision, unverified scope membership cannot authorize termination.
// Read failures never widen the signal target.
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
	if !alive {
		return nil
	}
	empty, err := waitTaskScopeEmpty(ctx, c.scope, taskScopeGraceWait, taskScopeGracePoll)
	if err != nil {
		return err
	}
	if empty {
		return nil
	}
	if !c.scopeExclusive(t, unit) {
		return fmt.Errorf("task scope %s still has processes; exclusive ownership is unknown, left untouched", unit)
	}
	present, err := taskScopeLivePresent(ctx, c.scope, t, unit)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	if err := reapTaskScope(ctx, c.scope, t, unit); err != nil {
		return err
	}
	present, err = taskScopeLivePresent(ctx, c.scope, t, unit)
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	alive, err = c.scope.Populated()
	if err != nil {
		return err
	}
	if alive {
		return fmt.Errorf("task scope %s still has processes after exclusive cleanup", unit)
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
