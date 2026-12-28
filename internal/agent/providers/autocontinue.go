package providers

import (
	"errors"
	"fmt"
	"iter"
	"os"
	"slices"
	"time"

	"loom/internal/agent/model"
	"loom/internal/control"
)

// Automatic continuation (UT-02). A task started with --auto-continue N
// continues its own native session, at most N times in a row, when a round
// ended without anything for the lead to act on:
//
//   - unreported: the CLI exited normally but the worker only wrote text and
//     sent no argo-task result frame (a headless CLI ends its turn as soon as
//     it stops calling tools);
//   - gateway: the CLI failed on its endpoint (401/503/529 and the rest of
//     gatewayPattern, plus the shared rate-limit/capacity classification);
//     the continuation waits a backoff first.
//
// A question, blocker, partial or reported_done result, any other failure, a
// stop and a race member never continue. Each continuation is an ordinary
// successor execution (Prev chain, same session, profile and autonomy) that
// `task send` would create; it is never a replay of the original prompt.
// `task wait` follows the chain; `task stop` on any execution of it stops the
// chain for good.

// maxAutoContinue bounds --auto-continue.
const maxAutoContinue = 5

// autoCancelled is AutoError of an execution whose continuation was stopped.
const autoCancelled = "已取消自动续跑"

// autoContinueBackoff is the wait before the first continuation after an
// upstream failure; each later one doubles it, up to autoContinueBackoffMax.
var (
	autoContinueBackoff    = 30 * time.Second
	autoContinueBackoffMax = 5 * time.Minute
)

// AutoContinueDelay is the shared bounded exponential backoff, indexed by
// completed automatic rounds (the task's AutoRound).
func AutoContinueDelay(round int) time.Duration {
	return min(autoContinueBackoff<<min(max(round, 0), maxAutoContinue), autoContinueBackoffMax)
}

const (
	autoUnreported = "unreported"
	autoGateway    = "gateway"
)

func checkAutoContinue(n int) error {
	if n < 0 || n > maxAutoContinue {
		return &control.Error{Msg: fmt.Sprintf("--auto-continue 需要 0~%d 之间的整数（0 表示不自动续跑）", maxAutoContinue), Code: control.CodeUsage}
	}
	return nil
}

// autoContinueReason is why an execution that just ended continues by
// itself, or "" when it does not.
func autoContinueReason(t TaskMeta) string {
	if t.AutoContinue <= 0 || t.StopRequested || t.SessionID == "" || t.Race != nil || !t.Ended() {
		return ""
	}
	switch {
	case t.Status == TaskDone && t.Report == nil && taskOutcome(t) == OutcomeUnreported:
		return autoUnreported
	case t.Status == TaskFailed && t.Gateway && taskProtocolStop(t) == "":
		if t.Report == nil || t.Report.verifiedDone() {
			return autoGateway
		}
	}
	return ""
}

// autoStale is AutoError of an execution whose runner died before it could
// continue it (BG1-18): nothing will continue it, the lead has to act.
const autoStale = "runner 已退出，没有自动续跑"

// AutoState is what a view shows about an ended execution's continuation:
// pending while its runner can continue it or its persisted successor waits;
// an error when the runner died without leaving a successor.
func AutoState(t TaskMeta) (pending bool, autoErr string) {
	return autoState(t, nil)
}

// AutoStateLookup shares one successor index across a view. With a complete
// snapshot, never combine a stored round with a later read of its successor.
// A windowed list leaves Snapshot nil to search outside its window on demand.
type AutoStateLookup struct {
	Snapshot iter.Seq[TaskMeta]
	byPrev   map[string][]TaskMeta
	err      error
}

func (lookup *AutoStateLookup) State(t TaskMeta) (pending bool, autoErr string) {
	if t.AutoPending && lookup.Snapshot != nil && lookup.byPrev == nil {
		lookup.index(lookup.Snapshot)
	}
	return autoState(t, lookup)
}

func autoState(t TaskMeta, lookup *AutoStateLookup) (pending bool, autoErr string) {
	if t.AutoPending && t.Ended() && t.AutoError == "" {
		next, err := findAutomaticSuccessor(t, lookup)
		if err != nil {
			return false, "读取自动续跑失败：" + err.Error()
		}
		if next.ID != "" {
			return !next.Ended(), ""
		}
		if !autoWaiting(t) {
			return false, autoStale
		}
	}
	return autoWaiting(t), t.AutoError
}

// autoWaiting reports an ended execution whose runner is still about to
// continue it; waiters treat it as running.
func autoWaiting(t TaskMeta) bool {
	return t.Ended() && t.AutoPending && taskRunnerAlive(t)
}

// followAutoContinue reads id and, while it ended and was continued
// automatically, the continuation instead.
func followAutoContinue(id string) (TaskMeta, error) {
	return followAutoContinueWith(id, nil)
}

func followAutoContinueWith(id string, lookup *AutoStateLookup) (TaskMeta, error) {
	t, err := ReadTask(id)
	for seen := 0; err == nil && t.Ended() && seen <= maxAutoContinue; seen++ {
		// An explicit index can postdate the shared scan. Read it directly
		// so a malformed ID or a read error is never treated as a miss.
		fallback := lookup
		if t.AutoNext != "" {
			fallback = nil
		}
		var next TaskMeta
		if next, err = findAutomaticSuccessor(t, fallback); err != nil || next.ID == "" {
			break
		}
		t = next
	}
	return t, err
}

// continuationIdentity is the identity StartTaskSpec requires for any resume.
func continuationIdentity(orig, next TaskMeta) bool {
	return orig.sameProfile(next.Profile, next.CLI, next.Engine, next.ProfileAlias, next.NamedAlias) &&
		next.SessionID == orig.SessionID && next.Autonomy == orig.Autonomy && SameSessionDir(next.NativeHome, orig.NativeHome) &&
		next.Run == orig.Run && next.WorkspaceID == orig.WorkspaceID && next.Role == orig.Role && slices.Equal(next.AddDirs, orig.AddDirs)
}

func isAutomaticSuccessor(orig, next TaskMeta) bool {
	// Legacy rounds may both lack a task ID. A new continuation of a
	// legacy root inherits the root's execution ID as its family.
	return orig.SessionID != "" && next.Prev == orig.ID && next.AutoReason != "" && next.Resume &&
		(next.TaskID == FamilyID(orig) || orig.TaskID == "" && next.TaskID == "") &&
		continuationIdentity(orig, next) && next.Team == orig.Team && SameSessionDir(next.Workdir, orig.Workdir)
}

func automaticSuccessor(t TaskMeta) (TaskMeta, error) {
	return findAutomaticSuccessor(t, nil)
}

// AutoNext is an index. The successor's persisted Prev and AutoReason remain
// authoritative when its creator exits before publishing that index. No lock
// is acquired here: callers holding the queue lock may read metadata, but must
// never wait for the queue while holding an execution's metadata lock.
func findAutomaticSuccessor(t TaskMeta, lookup *AutoStateLookup) (TaskMeta, error) {
	if t.ID == "" || t.SessionID == "" || t.AutoNext == "" && t.AutoContinue <= 0 {
		return TaskMeta{}, nil
	}
	if t.AutoNext != "" {
		next, err := lookup.indexed(t.ID, t.AutoNext)
		if err == nil && isAutomaticSuccessor(t, next) {
			return next, nil
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return TaskMeta{}, err
		}
	} else if !t.AutoPending && autoContinueReason(t) == "" {
		// An unused budget alone cannot produce a successor. Don't make a
		// settled result depend on reading every unrelated task record.
		return TaskMeta{}, nil
	}
	tasks, err := lookup.candidates(t.ID)
	if err != nil {
		return TaskMeta{}, err
	}
	var found TaskMeta
	for _, next := range tasks {
		if isAutomaticSuccessor(t, next) {
			if found.ID != "" {
				return TaskMeta{}, fmt.Errorf("task %s has multiple automatic successors", t.ID)
			}
			found = next
		}
	}
	return found, nil
}

func (lookup *AutoStateLookup) indexed(prev, id string) (TaskMeta, error) {
	if lookup == nil {
		return ReadTask(id)
	}
	if lookup.byPrev == nil {
		return ReadTaskReadOnly(id)
	}
	for _, next := range lookup.byPrev[prev] {
		if next.ID == id {
			return next, nil
		}
	}
	return TaskMeta{}, os.ErrNotExist
}

func (lookup *AutoStateLookup) candidates(prev string) ([]TaskMeta, error) {
	if lookup == nil {
		return ListTasks()
	}
	if lookup.byPrev == nil && lookup.err == nil {
		// A successor can be outside the list's recent window. Keep the full
		// strict read, but group candidates once instead of sorting the table.
		tasks, _, err := scanTaskRecords(true, taskScanStrict)
		lookup.err = err
		if err == nil {
			lookup.index(slices.Values(tasks))
		}
	}
	return lookup.byPrev[prev], lookup.err
}

func (lookup *AutoStateLookup) index(tasks iter.Seq[TaskMeta]) {
	lookup.byPrev = make(map[string][]TaskMeta)
	for next := range tasks {
		if next.Prev != "" && next.Resume && next.AutoReason != "" {
			lookup.byPrev[next.Prev] = append(lookup.byPrev[next.Prev], next)
		}
	}
}

func autoContinuePrompt(t TaskMeta, reason string) string {
	head := fmt.Sprintf("（Argo 自动续跑，第 %d/%d 次）", t.AutoRound+1, t.AutoLimit)
	if reason == autoGateway {
		return head + "上一轮因上游错误中断：" + model.Clip(model.OneLine(t.Error), 300) +
			"\n先检查已经执行过的操作和工作树的当前状态，不要重复已经完成的步骤，然后继续完成任务。完成后按完成要求发 result 帧；确实需要 lead 决定时发 question 或 blocked 帧。"
	}
	return head + "上一轮你只输出了文字就结束了，没有发 argo-task result 帧。继续完成任务里的全部工作，不要中途停下来汇报进度：" +
		"在非交互模式下，只输出文字而不调用工具，这一轮就会结束。一直用工具推进，直到实现、测试和验证全部完成，再按完成要求发 result 帧；确实需要 lead 决定时发 question 或 blocked 帧。"
}

// autoContinueTask is the runner's last step: it starts the continuation of
// an execution that ended with AutoPending and records the outcome on it. A
// failure is recorded as AutoError, never retried.
func autoContinueTask(id string) {
	t, err := ReadTask(id)
	if err != nil || !t.AutoPending {
		return
	}
	reason := autoContinueReason(t)
	var next TaskMeta
	if reason == "" {
		err = fmt.Errorf("状态已变化，不再续跑")
	} else {
		next, err = startAutoContinue(t, reason)
	}
	stopped := false
	_, werr := updateTask(id, func(cur *TaskMeta) bool {
		if !cur.AutoPending {
			// `task stop` won the race: never leave its continuation running.
			stopped = next.ID != ""
			if stopped {
				cur.AutoNext = next.ID
			}
			return stopped
		}
		cur.AutoPending = false
		if err != nil {
			text := err.Error()
			if errors.Is(err, ErrTaskSessionBusy) {
				// Who holds the session and what to do, in the page's words.
				text = SessionBusyMessage(err)
			}
			cur.AutoError = "自动续跑失败：" + model.Clip(model.OneLine(text), 300)
		} else {
			cur.AutoNext = next.ID
		}
		return true
	})
	if stopped {
		werr = stopTask(next.ID)
	}
	if werr != nil {
		fmt.Fprintln(os.Stderr, "argo task: auto-continue:", werr)
	}
}

func startAutoContinue(t TaskMeta, reason string) (TaskMeta, error) {
	executable, err := taskExecutable(t)
	if err != nil {
		return TaskMeta{}, err
	}
	p, err := t.ResolveProfile()
	if err != nil {
		return TaskMeta{}, err
	}
	spec := TaskSpec{
		CLI: p.Name, Role: t.Role, Model: t.Model, TierMeta: t.Tier, TierRank: t.TierRank, Autonomy: t.Autonomy, Name: t.Name, Workdir: t.Workdir,
		Prompt: autoContinuePrompt(t, reason), Run: t.Run, Prev: t.ID, SessionID: t.SessionID, Resume: true, Origin: t.Origin,
		TaskID: firstNonEmpty(t.TaskID, t.ID), NativeHome: t.NativeHome, HomeSource: t.HomeSource,
		ReuseWorktree: t.Worktree, AddDirs: t.AddDirs, ContextFilesMeta: t.ContextFiles, ReviewTargetMeta: t.ReviewTarget, Team: t.Team, Priority: firstNonEmpty(t.Priority, "normal"), Check: t.CheckSpec, ForceShared: t.ForceShared,
		AutoLimit: t.AutoLimit, AutoLeft: t.AutoContinue - 1, AutoRound: t.AutoRound + 1, AutoReason: reason,
	}
	if reason == autoGateway {
		delay := AutoContinueDelay(t.AutoRound)
		at := time.Now().UTC().Add(delay)
		spec.NotBefore = &at
	}
	return StartTaskSpec(spec, executable)
}
