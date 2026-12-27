package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/discover"
	"loom/internal/paths"
	"loom/internal/procid"
)

var ErrTaskSessionBusy = errors.New("session_busy")

func taskOwnerAlive(t TaskMeta) bool {
	return taskRunnerAlive(t) || taskProcessAlive(t.PID) && (t.ProcessStart == "" || ProcessStart(t.PID) == t.ProcessStart)
}

// TaskWorking reports whether a task still counts as working. It is
// read-only: unlike RefreshTask it never reconciles or signals a task, so the
// worktree listing can decide safely without changing task state. A record
// with no process identity falls back to its recorded status.
func TaskWorking(t TaskMeta) bool {
	if t.Ended() || t.Status == TaskQueued {
		return false
	}
	if t.RunnerPID == 0 && t.PID == 0 {
		return true
	}
	return taskOwnerAlive(t)
}

func taskRunnerAlive(t TaskMeta) bool {
	return taskProcessOwnerAlive(t) || taskProcessAlive(t.RunnerPID) && (t.RunnerStart == "" || ProcessStart(t.RunnerPID) == t.RunnerStart)
}

// taskStopGrace is how long a CLI group has between TERM and KILL.
const taskStopGrace = 10 * time.Second

// An observer of a dead runner cannot inherit its unreaped-child capability.
// Reconcile absence or report incomplete cleanup; metadata alone never grants
// permission to resume the old runner's group signals.
func reapOrphanWorker(t TaskMeta) (TaskMeta, error) {
	return reapOrphanWorkerContext(context.Background(), t)
}

func reapOrphanWorkerContext(ctx context.Context, t TaskMeta) (TaskMeta, error) {
	cur, _, err := cleanupOrphanTaskContext(ctx, t)
	return cur, err
}

// taskCleanupIncompleteError marks a persisted task_cleanup_failed outcome
// where updateTaskContext itself succeeded and only orphan cleanup residue
// remained. Host-wide startup, queue-drain, and session-busy scans retain the
// non-ended snapshot for ownership checks instead of failing unrelated work;
// genuine read/lock/write errors remain unwrapped.
type taskCleanupIncompleteError struct{ err error }

func (e taskCleanupIncompleteError) Error() string { return e.err.Error() }
func (e taskCleanupIncompleteError) Unwrap() error { return e.err }

// cleanupOrphanTaskContext has no live runner's group anchor. A scope
// outliving both runner and CLI is observed, never terminated:
// its members may include a shared service with a different lifetime.
func cleanupOrphanTaskContext(ctx context.Context, t TaskMeta) (TaskMeta, bool, error) {
	var sigErr error
	pending := false
	cur, err := updateTaskContext(ctx, t.ID, func(cur *TaskMeta) bool {
		if cur.Ended() || !sameTaskOwner(cur, &t) {
			return false
		}
		if taskRunnerAlive(*cur) || !cur.StopRequested && taskOwnerAlive(*cur) {
			pending = true
			return false
		}
		beforeTerm, beforeKill := cur.StopSignaled, cur.StopKilled
		cleanup := &taskCleanup{}
		complete, err := cleanup.advance(cur, time.Now, taskStopGrace)
		if err == nil && complete && !taskOwnerAlive(*cur) {
			err = cleanup.checkScopeEmpty(ctx, *cur)
			// An interrupted observer has no cleanup result to publish.
			// The lock helper returns ctx.Err() and the next refresh retries.
			if ctx.Err() != nil {
				return false
			}
		}
		pending, sigErr = !complete, err
		if err != nil {
			cur.setError(err.Error(), "任务进程回收失败", "task_cleanup_failed")
			return true
		}
		return cur.StopSignaled != beforeTerm || cur.StopKilled != beforeKill
	})
	if err == nil && sigErr != nil {
		return cur, pending, taskCleanupIncompleteError{err: sigErr}
	}
	return cur, pending, errors.Join(err, sigErr)
}

// WithTaskLaunchLock is the existing queue's short cross-process startup
// critical section. Interactive native resumes use it too, only for exact
// session ownership: a leader's project directory never becomes a write lock.
func WithTaskLaunchLock(fn func() error) error { return withQueueLock(fn) }

// LockTaskLaunch takes the same lock and returns its release, for a caller
// whose protected work also contains another wait (session_vault delete waits
// for the scan gate first, so the lock covers only the ownership check and
// the removal).
func LockTaskLaunch() (release func(), err error) { return lockQueue() }

func checkoutWriteRoot(dir string) (string, error) {
	// Recognise the selected checkout itself, never its common Git directory
	// or sibling repositories. Also handles a cwd inside a checkout.
	for cur := dir; ; cur = filepath.Dir(cur) {
		if _, err := os.Lstat(filepath.Join(cur, ".git")); err == nil {
			if _, err := discover.Inspect(cur); err == nil {
				return cur, nil
			} else if !errors.Is(err, discover.ErrNotCheckout) && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("cannot verify checkout %s: %w", cur, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if filepath.Dir(cur) == cur {
			return dir, nil
		}
	}
}

func pathsOverlap(a, b string) bool {
	return a != "" && b != "" && (within(a, b) || within(b, a))
}

func checkTaskOwnership(tasks []TaskMeta, next TaskMeta) error {
	for _, other := range tasks {
		if other.Ended() || other.ID == next.ID {
			continue
		}
		if next.SessionID != "" && other.Engine == next.Engine && other.SessionID == next.SessionID &&
			mayShareHome(next.NativeHome, other.NativeHome) {
			return sessionBusy(fmt.Errorf("%w: native session is owned by task %s (%s)", ErrTaskSessionBusy, other.ID, other.Status))
		}
		if next.WriteRoot != "" && other.Autonomy != AutonomyReadonly {
			root := other.WriteRoot
			if root == "" {
				var err error
				dir, err := filepath.EvalSymlinks(other.Workdir)
				if err != nil {
					return fmt.Errorf("cannot verify writer %s workdir: %w", other.ID, err)
				}
				if root, err = checkoutWriteRoot(dir); err != nil {
					return err
				}
			}
			if pathsOverlap(root, next.WriteRoot) {
				return apierr.Wrap(fmt.Errorf("write_conflict: checkout %s is owned by task %s (%s); use a separate worktree", root, other.ID, other.Status),
					"write_conflict", fmt.Sprintf("仓库 %s 正被任务 %s 使用，请改用独立工作树", root, other.ID))
			}
			// --add-dir lets a writer edit outside its checkout: it must not
			// reach into another writer's checkout, in either direction.
			for _, dir := range next.AddDirs {
				if pathsOverlap(root, dir) {
					return apierr.Wrap(fmt.Errorf("write_conflict: --add-dir %s overlaps checkout %s owned by task %s (%s)", dir, root, other.ID, other.Status),
						"write_conflict", fmt.Sprintf("附加目录 %s 和任务 %s 正在用的仓库 %s 重叠", dir, other.ID, root))
				}
			}
			for _, dir := range other.AddDirs {
				if pathsOverlap(dir, next.WriteRoot) {
					return apierr.Wrap(fmt.Errorf("write_conflict: checkout %s is inside --add-dir %s of task %s (%s)", next.WriteRoot, dir, other.ID, other.Status),
						"write_conflict", fmt.Sprintf("仓库 %s 在任务 %s 的附加目录 %s 里", next.WriteRoot, other.ID, dir))
				}
			}
		}
	}
	return checkTaskSessionOwnership(next)
}

// checkTaskSessionOwnership verifies that no live interactive Argo Agent or
// (for resumed tasks) external CLI currently holds t's native session. Fresh
// (!t.Resume) tasks never query CheckExternalSession (BG20-01).
func checkTaskSessionOwnership(t TaskMeta) error {
	return checkTaskSessionOwnershipExcept(t, nil)
}

func checkTaskSessionOwnershipExcept(t TaskMeta, skip func(pid int) bool) error {
	if t.SessionID == "" {
		return nil
	}
	if err := checkInteractiveSession(t.Engine, t.NativeHome, t.SessionID); err != nil {
		return err
	}
	if t.Resume {
		return CheckExternalSessionExcept(t.Engine, t.NativeHome, t.SessionID, skip)
	}
	return nil
}

// ExternalSessionError is a native session held by a live CLI process outside
// Argo (sessions.Index.SessionOwner): another application or a plain terminal. Argo
// never stops that process.
type ExternalSessionError struct {
	PID      int
	Where    string // OwnerArgoTerminal, OwnerArgo, OwnerExternal, OwnerOrphan or ""
	Shell    int    // OwnerArgoTerminal: the terminal's shell, ptyd.Info.PID
	Evidence string // how the process was tied to the session
}

// Where a session's live CLI runs, from its process ancestry.
const (
	OwnerArgoTerminal = "argo-terminal" // in a terminal of Argo's ptyd
	OwnerArgo         = "argo"          // started by loomd (a task runner, serve)
	OwnerExternal     = "external"      // another application or terminal
	OwnerOrphan       = "orphan"        // adopted by init: its terminal or wrapper is gone
)

func (e ExternalSessionError) Error() string {
	where := map[string]string{
		OwnerArgoTerminal: "in an Argo terminal; continue there",
		OwnerArgo:         "started by Argo; wait for it to end",
		OwnerExternal:     "in another application outside Argo; exit it there first",
		OwnerOrphan:       "without a terminal (its terminal or wrapper is gone); end that process first",
	}[e.Where]
	if where == "" {
		where = "outside Argo; exit it there first"
	}
	return fmt.Sprintf("%v: native session is held by process %d %s (%s), or fork the session instead", ErrTaskSessionBusy, e.PID, where, e.Evidence)
}

func (e ExternalSessionError) Unwrap() error { return ErrTaskSessionBusy }

// Summary and Code are the error response form (apierr): the Chinese next
// step for where the process runs; Error() stays the CLI's text.
func (e ExternalSessionError) Summary() string { return SessionBusyMessage(e) }
func (e ExternalSessionError) Code() string    { return "session_busy" }

// RunSessionError is a native session written by an Agent run whose wrapper
// is alive; right after its terminal closed that is the CLI still exiting.
type RunSessionError struct{ Run string }

func (e RunSessionError) Error() string {
	return fmt.Sprintf("%v: native session is owned by agent run %s", ErrTaskSessionBusy, e.Run)
}

func (e RunSessionError) Unwrap() error { return ErrTaskSessionBusy }

// Summary and Code are the error response form, as for ExternalSessionError.
func (e RunSessionError) Summary() string { return SessionBusyMessage(e) }
func (e RunSessionError) Code() string    { return "session_busy" }

// SessionOwnerLookup finds a live CLI that runs a native session, passing
// over the processes skip names (nil: none).
type SessionOwnerLookup func(engine, home, session string, skip func(pid int) bool) (ExternalSessionError, bool)

// externalSessionOwner finds a live CLI outside Argo that runs a native
// session. Package sessions registers it (sessions.Index.SessionOwner); this
// package cannot import that one. loomd always links it.
var externalSessionOwner SessionOwnerLookup

// RegisterExternalSessionOwner sets the lookup CheckExternalSession uses and
// returns the previous one (a test puts it back).
func RegisterExternalSessionOwner(f SessionOwnerLookup) SessionOwnerLookup {
	old := externalSessionOwner
	externalSessionOwner = f
	return old
}

// CheckExternalSession reports a live CLI outside Argo (an Orca pane, a plain
// terminal) that runs the native session: every resume of a session (the
// session library, restore and 「全部续接」, task send and auto-continue) asks
// it, since a second CLI on the session would interleave both. A fork only
// reads the source transcript and does not ask. It reads /proc afresh.
func CheckExternalSession(engine, home, session string) error {
	return CheckExternalSessionExcept(engine, home, session, nil)
}

// CheckExternalSessionExcept is CheckExternalSession passing over the
// processes skip names: a takeover asks it about everyone but the CLI it is
// about to end (BG186-01).
func CheckExternalSessionExcept(engine, home, session string, skip func(pid int) bool) error {
	if externalSessionOwner == nil || session == "" {
		return nil
	}
	if owner, ok := externalSessionOwner(engine, home, session, skip); ok {
		return owner
	}
	return nil
}

// ErrInteractiveWriter is the write_conflict of a writer task whose checkout
// a live interactive Argo Agent works in (UT-04).
var ErrInteractiveWriter = errors.New("write_conflict")

// checkInteractiveWriters refuses a writer task whose write root contains
// the working directory of a live interactive Argo Agent: such an Agent can
// edit the same files at any time. The task's own leader is exempt — it
// hands the work over and waits — and so is every Agent outside the
// checkout, including one in a parent directory of it. External sessions
// are not Argo runs and are not seen here. Run under the queue lock.
//
// An unreadable run record never stops every writer (BG15-01): a run whose
// manifest cannot be read counts only while its wrapper is alive (its
// directory is unknown, so it may be this checkout), and a run in the
// checkout whose runtime cannot be read counts as possibly alive. Everything
// else that cannot be read is left out. A run created in the checkout less
// than StartTimeout ago without a process record yet is starting and counts.
type ownershipResolvedPath struct {
	dir string
	ok  bool
}

func ownershipEvalSymlinks(cache map[string]ownershipResolvedPath, path string) (string, bool) {
	if hit, ok := cache[path]; ok {
		return hit.dir, hit.ok
	}
	dir, err := filepath.EvalSymlinks(path)
	res := ownershipResolvedPath{dir: dir, ok: err == nil}
	cache[path] = res
	return res.dir, res.ok
}

func checkInteractiveWriters(next TaskMeta) error {
	if next.WriteRoot == "" {
		return nil
	}
	// Only extend the exemption when a readable recorded run establishes
	// the team. Historical exact-run exemptions keep their old contract.
	team := map[string]bool{next.Run: true}
	if next.Run != "" {
		if m, err := store.Manifest(next.Run); err == nil {
			team, err = teamRuns(m)
			if err != nil {
				return err
			}
		}
	}
	// StartTaskSpec has authorized the caller in recordTaskParent before
	// reaching here. A recorded continuation also represents that team when
	// launched by the web board or the runner, outside the Lead's process
	// tree. A Run claim alone never establishes this continuation.
	continuing := false
	if id := firstNonEmpty(next.Prev, next.Again); id != "" {
		orig, err := ReadTask(id)
		if err != nil {
			return err
		}
		continuing = orig.Ended() && orig.Run == next.Run && FamilyID(orig) == FamilyID(next)
	}
	var ancestors map[int]string
	callerAncestors := func() map[int]string {
		if ancestors != nil {
			return ancestors
		}
		ancestors = map[int]string{}
		for pid, n := os.Getpid(), 0; pid > 1 && n < maxAncestors; n++ {
			info, ok := procid.StatMeta(pid)
			if !ok {
				ancestors[pid] = ""
				break
			}
			ancestors[pid] = info.Start
			if info.PPID == pid {
				break
			}
			pid = info.PPID
		}
		return ancestors
	}
	runs, broken, err := store.ListChecked()
	if err != nil {
		return err
	}
	type interactiveConflict struct {
		target string
		desc   string
	}
	type addDirScope struct {
		dir  string
		root string
	}
	evalCache := make(map[string]ownershipResolvedPath, len(runs)+len(next.AddDirs))
	var addScopes []addDirScope
	for _, raw := range next.AddDirs {
		if raw == "" {
			continue
		}
		dir, ok := ownershipEvalSymlinks(evalCache, raw)
		if !ok {
			dir = paths.Canonical(raw)
		}
		if dir == "" {
			continue
		}
		addScopes = append(addScopes, addDirScope{dir: dir, root: checkCheckoutRoot(dir, "")})
	}
	matchTarget := func(dir string) (string, bool) {
		if within(next.WriteRoot, dir) {
			return next.WriteRoot, true
		}
		dirRootLoaded := false
		dirRoot := ""
		for _, scope := range addScopes {
			if within(scope.dir, dir) {
				return scope.dir, true
			}
			// Match an Agent elsewhere in the same Git checkout as a subdir
			// --add-dir (e.g. Agent at /repoA, --add-dir /repoA/pkg), without
			// falsely matching a non-git parent (/ws) or a nested worktree
			// (/repoA/.worktrees/wt1).
			if scope.root != "" && scope.root != scope.dir && within(scope.root, dir) {
				if !dirRootLoaded {
					dirRoot = checkCheckoutRoot(dir, "")
					dirRootLoaded = true
				}
				if dirRoot == scope.root {
					return scope.root, true
				}
			}
		}
		return "", false
	}
	var conflicts []interactiveConflict
	teamWriters, exempt := 0, -1
	for _, c := range broken {
		if c.Run != next.Run && RunProcessAlive(c.Run) {
			conflicts = append(conflicts, interactiveConflict{
				target: next.WriteRoot,
				desc:   fmt.Sprintf("记录读不出的 Agent %s（%s，无法确认它的工作目录）", c.Run, c.Path),
			})
		}
	}
	for _, m := range runs {
		if m.Demo || m.CWD == "" {
			continue
		}
		dir, ok := ownershipEvalSymlinks(evalCache, m.CWD)
		if !ok {
			continue // its directory is gone
		}
		target, matched := matchTarget(dir)
		if !matched {
			continue // outside the write root and add-dirs (including parent directories)
		}
		name := firstNonEmpty(m.Title, m.Profile.Name, m.Profile.Command)
		rt, err := readWrapperProcessCached(m.ID)
		alive := err == nil && rt.alive()
		if alive && team[m.ID] {
			teamWriters++
			if m.ID != next.Run && (continuing || callerAncestors()[rt.PID] == rt.ProcessStart) {
				exempt = len(conflicts)
			}
		}
		if m.ID == next.Run {
			continue // historical exact-run exemption
		}
		var corrupt *store.CorruptError
		switch {
		case errors.As(err, &corrupt):
			conflicts = append(conflicts, interactiveConflict{
				target: target,
				desc:   fmt.Sprintf("%s（%s，进程记录 %s 读不出，无法确认是否还在运行）", name, m.ID, corrupt.Path),
			})
		case alive:
			conflicts = append(conflicts, interactiveConflict{
				target: target,
				desc:   fmt.Sprintf("%s（%s）", name, m.ID),
			})
		case errors.Is(err, os.ErrNotExist) && time.Since(m.Created) < StartTimeout:
			// Created in this checkout and about to write there: its wrapper
			// has not recorded its process yet (BG20-02). SessionBusy counts
			// only recorded writers; a writer check must not let a new Agent
			// and a task start in one checkout at the same moment.
			conflicts = append(conflicts, interactiveConflict{
				target: target,
				desc:   fmt.Sprintf("%s（%s，刚启动）", name, m.ID),
			})
		}
	}
	// Two live runs of this team still compete for the checkout, even if
	// one of them is the caller or the original exact-run owner.
	if teamWriters == 1 && exempt >= 0 {
		conflicts = append(conflicts[:exempt], conflicts[exempt+1:]...)
	}
	if len(conflicts) == 0 {
		return nil
	}
	var targets []string
	seenTarget := make(map[string]bool, len(conflicts))
	descs := make([]string, 0, len(conflicts))
	for _, c := range conflicts {
		if c.target != "" && !seenTarget[c.target] {
			seenTarget[c.target] = true
			targets = append(targets, c.target)
		}
		descs = append(descs, c.desc)
	}
	if len(targets) == 0 {
		targets = []string{next.WriteRoot}
	}
	return fmt.Errorf("%w: checkout %s 里有正在运行的交互 Agent：%s。同一个检出同时只能有一个写入者；换一个工作树（--worktree 或 --adopt-worktree），或确认它不会同时改文件后加 --force-shared", ErrInteractiveWriter, strings.Join(targets, "、"), strings.Join(descs, "、"))
}

// sessionBusy gives an ErrTaskSessionBusy refusal its Chinese next step for
// the error response; Error() stays the text the CLI prints.
func sessionBusy(err error) error {
	return apierr.Wrap(err, "session_busy", SessionBusyMessage(err))
}

// ownerUnreadable is a run record whose wrapper state cannot be read: the
// session's owner is unknown, so it is not resumed.
func ownerUnreadable(run string, err error) error {
	return apierr.Wrap(fmt.Errorf("read session owner %s: %w", run, err), "session_owner_unreadable", "读不到会话归属记录（"+run+"），不能确认没人在用这个会话")
}

// SessionBusyMessage turns the internal ownership error into an actionable
// Chinese message while keeping the task or run id. A background task and an
// interactive Agent run hold a session in different ways, so each gets its own
// next step: a task ends or is stopped, an Agent's terminal is closed.
func SessionBusyMessage(err error) string {
	var outside ExternalSessionError
	if errors.As(err, &outside) {
		switch outside.Where {
		case OwnerArgoTerminal:
			return fmt.Sprintf("这个会话已在 Argo 的某个终端里打开（进程 %d），请到那个终端里继续，或改用分叉", outside.PID)
		case OwnerArgo:
			return fmt.Sprintf("这个会话正被 Argo 启动的进程 %d 使用（后台任务或 Agent 的 CLI），请等它结束，或改用分叉", outside.PID)
		case OwnerOrphan:
			return fmt.Sprintf("这个会话还有一个没有终端的 CLI 进程在运行（进程 %d，启动它的终端或 Agent 已经结束），请先结束这个进程，或改用分叉", outside.PID)
		}
		return fmt.Sprintf("这个会话正在别的程序里运行（进程 %d），请先在那边退出，或改用分叉", outside.PID)
	}
	text := err.Error()
	for _, owner := range []struct{ marker, format string }{
		{"owned by task ", "这个会话正被后台任务 %s 使用，请等它结束或先停止任务"},
		{"owned by agent run ", "这个会话正被 Agent %s 使用，请先关闭它的终端"},
	} {
		i := strings.Index(text, owner.marker)
		if i < 0 {
			continue
		}
		id := text[i+len(owner.marker):]
		if j := strings.IndexAny(id, " ("); j >= 0 {
			id = id[:j]
		}
		return fmt.Sprintf(owner.format, id)
	}
	return "这个会话正被另一个后台任务或 Agent 使用，请等它结束，或先停止任务、关闭 Agent 的终端"
}

// SessionBusy reports a background task, an Agent run whose wrapper is
// alive (on any ptyd, including one this loomd lost), or a CLI outside Argo
// (CheckExternalSession) that writes the native session. Only live writers
// count: a run record that never started its CLI does not; a live run whose
// record cannot be read counts for every session. It must run under
// WithTaskLaunchLock.
func SessionBusy(engine, home, session string) error {
	return observeSessionBusy(context.Background(), engine, home, session, false)
}

// SessionBusyReadOnly conservatively displays saved task ownership without
// reconciling a runner. Mutations still recheck through SessionBusy.
func SessionBusyReadOnly(ctx context.Context, engine, home, session string) error {
	return observeSessionBusy(ctx, engine, home, session, true)
}

func observeSessionBusy(ctx context.Context, engine, home, session string, readOnly bool) error {
	if err := checkTaskSessionBusy(ctx, engine, home, session, readOnly); err != nil {
		return err
	}
	list := store.ListChecked
	if readOnly {
		list = store.ListReadOnly
	}
	runs, broken, err := list()
	if err != nil {
		return err
	}
	if err := unreadableOwner(broken); err != nil {
		return err
	}
	for _, m := range runs {
		b, owned := sessionBinding(m, engine, session)
		if !owned {
			continue
		}
		rt, err := readWrapperProcessCached(m.ID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return ownerUnreadable(m.ID, err)
		}
		if err != nil || !rt.alive() {
			continue
		}
		// Another home with the same session id is another conversation;
		// a home that cannot be resolved is not proof of that.
		if !mayShareHome(RunSessionHomeFor(m, b), home) {
			continue
		}
		return RunSessionError{Run: m.ID}
	}
	return CheckExternalSession(engine, home, session)
}

// mayShareHome reports that two CLI homes can hold the same session files: a
// home that is not known (empty) could be either one. Homes are never
// compared as strings, so one directory reached through a symlinked $HOME or
// CLAUDE_CONFIG_DIR is still one home.
func mayShareHome(a, b string) bool {
	a, b = SessionDir(a), SessionDir(b)
	return a == "" || b == "" || a == b
}

// NativeHome is the CLI home the run's native sessions live in.
func NativeHome(m model.Manifest) string {
	switch m.Profile.Engine {
	case "claude":
		return claudeHome(m)
	case "codex":
		return codexHome(m)
	}
	return m.NativeHome
}

// CheckTaskSessionBusy must run under WithTaskLaunchLock. It checks background
// sessions only; the server also checks its live interactive terminals.
func CheckTaskSessionBusy(engine, home, session string) error {
	return checkTaskSessionBusy(context.Background(), engine, home, session, false)
}

func checkTaskSessionBusy(ctx context.Context, engine, home, session string, readOnly bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var candidates []TaskMeta
	err := forEachTaskRecordStrict(readOnly, func(t TaskMeta) error {
		if t.Ended() || t.Engine != engine || (t.SessionID != "" && t.SessionID != session) || !mayShareHome(home, t.NativeHome) {
			return nil
		}
		candidates = append(candidates, TaskMeta{
			ID:         t.ID,
			Engine:     t.Engine,
			SessionID:  t.SessionID,
			NativeHome: t.NativeHome,
			Status:     t.Status,
			Finished:   taskCloneTimePtr(t.Finished),
		})
		return nil
	})
	if err != nil {
		return err
	}
	for _, t := range candidates {
		if !readOnly && t.Status != TaskQueued {
			fresh, err := RefreshTask(t.ID)
			if err != nil {
				var incomplete taskCleanupIncompleteError
				if !errors.As(err, &incomplete) || fresh.Ended() {
					return err
				}
			}
			t = fresh
		}
		if !t.Ended() && t.Engine == engine && t.SessionID == session && mayShareHome(home, t.NativeHome) {
			return sessionBusy(fmt.Errorf("%w: native session is owned by task %s (%s)", ErrTaskSessionBusy, t.ID, t.Status))
		}
	}
	return nil
}

// CheckUnreadableRuns is unreadableOwner over the current listing, for a
// resume that checks the live terminals itself (server.resumeSession).
func CheckUnreadableRuns() error {
	_, broken, err := store.ListChecked()
	if err != nil {
		return err
	}
	return unreadableOwner(broken)
}

// unreadableOwner refuses while a run whose manifest cannot be read still has
// a live wrapper: without its record the session it writes is unknown, so it
// may be this one. A dead one owns nothing and is skipped like any ended run.
func unreadableOwner(broken []*store.CorruptError) error {
	for _, c := range broken {
		if RunProcessAlive(c.Run) {
			return sessionBusy(fmt.Errorf("%w: native session may be owned by agent run %s (alive, record unreadable: %v)", ErrTaskSessionBusy, c.Run, c.Err))
		}
	}
	return nil
}

func checkInteractiveSession(engine, home, session string) error {
	runs, broken, err := store.ListChecked()
	if err != nil {
		return err
	}
	if err := unreadableOwner(broken); err != nil {
		return err
	}
	for _, m := range runs {
		if m.Profile.Engine != engine || (m.RootSessionID != session && BindExplicit(m).SessionID != session) {
			continue
		}
		rt, err := readWrapperProcessCached(m.ID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return ownerUnreadable(m.ID, err)
		}
		starting := errors.Is(err, os.ErrNotExist) && time.Since(m.Created) < StartTimeout
		alive := err == nil && rt.alive()
		if starting || alive {
			matches, err := MatchesNativeSession(m, engine, home, session)
			if err != nil {
				return err
			}
			if !matches {
				continue
			}
			return RunSessionError{Run: m.ID}
		}
	}
	return nil
}

// ArgoSession is a native session an Argo agent run or loomd task refers to.
// Active means its owner is running or still starting, by the same rules the
// resume checks use (checkInteractiveSession, TaskWorking).
type ArgoSession struct {
	Engine      string
	ID          string
	Active      bool
	Home        string // recorded native home, empty when unknown
	CWD         string // launch directory before a transcript is bound
	Transcript  string
	UnknownHome bool // undeclared wrapper whose actual home is unverified
}

// MatchesHome reports whether o can own a session stored in home. Legacy
// Claude records have only an ID; Codex and undeclared wrappers need
// positive home evidence.
func (o ArgoSession) MatchesHome(home string) bool {
	if o.Home == "" {
		return o.Engine == "claude" && !o.UnknownHome
	}
	return SameSessionDir(o.Home, home)
}

// MatchesRecord disambiguates Claude copies with the same ID and home.
// A wrapper in one project may have resumed a file in another. A registry
// row only provides a launch directory until its record has been verified.
func (o ArgoSession) MatchesRecord(transcript, cwd string) bool {
	if o.Engine != "claude" {
		return true
	}
	if o.Transcript != "" && transcript != "" {
		return o.Transcript == transcript || SameSessionDir(o.Transcript, transcript)
	}
	project := SessionLaunchCWD(o.Engine, Binding{SessionID: o.ID, Transcript: o.Transcript})
	return mayShareHome(firstNonEmpty(project, o.CWD), cwd)
}

// ArgoSessions lists the native sessions Argo owns. It is read-only: no task
// is refreshed or reconciled, so a poller may call it every round.
func ArgoSessions() ([]ArgoSession, error) {
	runs, err := store.List()
	if err != nil {
		return nil, err
	}
	var out []ArgoSession
	for _, m := range runs {
		rt, err := readWrapperProcessCached(m.ID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read session owner %s: %w", m.ID, err)
		}
		starting := errors.Is(err, os.ErrNotExist) && time.Since(m.Created) < StartTimeout
		active := starting || (err == nil && rt.alive())
		for _, b := range RunSessionBindings(m) {
			home := firstNonEmpty(TranscriptHome(m.Profile.Engine, b.Transcript), m.NativeHome, m.Profile.NativeHome)
			unknownHome := home == "" && m.Profile.Command != "" && !IsNativeCommand(m.Profile)
			out = append(out, ArgoSession{Engine: m.Profile.Engine, ID: b.SessionID, Active: active, Home: home, CWD: m.CWD, Transcript: b.Transcript, UnknownHome: unknownHome})
		}
	}
	err = forEachTaskRecordStrict(false, func(t TaskMeta) error {
		if t.SessionID != "" {
			home := taskInjectedHome(t)
			p := model.Profile{Command: t.CLI, Engine: t.Engine, Alias: t.ProfileAlias != nil && *t.ProfileAlias}
			unknownHome := home == "" && (t.NativeHome != "" || (t.CLI != "" && !IsNativeCommand(p)))
			out = append(out, ArgoSession{Engine: t.Engine, ID: t.SessionID, Active: TaskWorking(t), Home: home, CWD: t.Workdir, UnknownHome: unknownHome})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// LiveWritersIn names the live writers Argo knows of inside path: Agent runs
// and tasks whose directory is path or below, and live terminals when
// TerminalsIn is set. It is read-only. An unreadable source is an error: a
// caller about to change the checkout must skip rather than guess nobody is
// writing (WF-FF reads it before fast-forwarding a local branch).
func LiveWritersIn(path string) ([]string, error) {
	evalCache := map[string]ownershipResolvedPath{}
	root := path
	if real, ok := ownershipEvalSymlinks(evalCache, path); ok {
		root = real
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	runs, broken, err := store.ListChecked()
	if err != nil {
		return nil, err
	}
	for _, c := range broken {
		if RunProcessAlive(c.Run) {
			add(fmt.Sprintf("Agent %s（记录读不出，无法确认它的工作目录）", c.Run))
		}
	}
	for _, m := range runs {
		if m.Demo || m.CWD == "" {
			continue
		}
		dir, ok := ownershipEvalSymlinks(evalCache, m.CWD)
		if !ok || !within(root, dir) {
			continue
		}
		name := firstNonEmpty(m.Title, m.Profile.Name, m.Profile.Command)
		rt, err := readWrapperProcessCached(m.ID)
		var corrupt *store.CorruptError
		switch {
		case errors.As(err, &corrupt):
			add(fmt.Sprintf("%s（%s，进程记录读不出）", name, m.ID))
		case err == nil && rt.alive():
			add(fmt.Sprintf("%s（%s）", name, m.ID))
		case errors.Is(err, os.ErrNotExist) && time.Since(m.Created) < StartTimeout:
			add(fmt.Sprintf("%s（%s，刚启动）", name, m.ID))
		}
	}
	tasks, err := ListTasks()
	if err != nil {
		return nil, err
	}
	resolvePath := func(p string) string {
		if p == "" {
			return ""
		}
		if dir, ok := ownershipEvalSymlinks(evalCache, p); ok {
			return dir
		}
		return paths.Canonical(p)
	}
	rootCheckoutLoaded := false
	rootCheckout := ""
	for _, t := range tasks {
		if t.Ended() {
			if !CheckInProgress(t) || (t.Worktree != nil && t.Worktree.RemovedAt != nil) {
				continue
			}
			// An ended task's --check executes in t.Workdir (never t.AddDirs).
			// Avoid promoting to bidirectional checkCheckoutRoot overlap so a
			// check in /repo/sub never falsely blocks nested worktree /repo/.worktrees/wt.
			matched := false
			if t.Workdir != "" {
				if dir := resolvePath(t.Workdir); dir != "" && pathsOverlap(root, dir) {
					matched = true
				}
			}
			if !matched {
				if !rootCheckoutLoaded {
					rootCheckout = checkCheckoutRoot(root, "")
					rootCheckoutLoaded = true
				}
				if tCheckRoot := taskCheckRoot(t); tCheckRoot != "" && rootCheckout != "" && tCheckRoot == rootCheckout {
					matched = true
				}
			}
			if matched {
				add(firstNonEmpty(t.Name, t.ID))
			}
			continue
		}
		if !TaskWorking(t) {
			continue
		}
		matched := false
		if t.Workdir != "" {
			if dir, ok := ownershipEvalSymlinks(evalCache, t.Workdir); ok && within(root, dir) {
				matched = true
			}
		}
		if !matched && t.Autonomy != AutonomyReadonly {
			for _, addDir := range t.AddDirs {
				if dir := resolvePath(addDir); dir != "" && pathsOverlap(root, dir) {
					matched = true
					break
				}
			}
		}
		if matched {
			add(firstNonEmpty(t.Name, t.ID))
		}
	}
	if TerminalsIn != nil {
		names, err := TerminalsIn(root)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			add(name)
		}
	}
	return out, nil
}

// RunSessionBindings keeps the launch session after a /clear or /resume.
// When the ID hasn't changed, the observed transcript identifies its home.
func RunSessionBindings(m model.Manifest) []Binding {
	b := BindExplicit(m)
	if b.SessionID == "" {
		return nil
	}
	if m.RootSessionID != "" && m.RootSessionID != b.SessionID {
		return []Binding{{SessionID: m.RootSessionID, Transcript: m.Transcript}, b}
	}
	return []Binding{b}
}

func sessionBinding(m model.Manifest, engine, session string) (Binding, bool) {
	if m.Profile.Engine == engine {
		for _, b := range RunSessionBindings(m) {
			if b.SessionID == session {
				return b, true
			}
		}
	}
	return Binding{}, false
}

// MatchesNativeSession compares a live interactive owner with a concrete
// engine/home/session tuple. An engine without a default home cannot declare isolation.
func MatchesNativeSession(m model.Manifest, engine, home, session string) (bool, error) {
	b, owned := sessionBinding(m, engine, session)
	if !owned {
		return false, nil
	}
	return b.MatchesHome(m, home)
}

// MatchesHome compares an already identified session with a requested home.
func (b Binding) MatchesHome(m model.Manifest, home string) (bool, error) {
	owner := RunSessionHomeFor(m, b)
	if owner == "" {
		err := EffectiveHomeError(m.Profile)
		return false, apierr.Wrap(err, "native_home_unresolved", err.Error())
	}
	if home == "" {
		return false, apierr.Wrap(fmt.Errorf("native_home unresolved for session %s owner %s", b.SessionID, m.ID),
			"native_home_unresolved", "确定不了这个会话属于哪个 CLI 配置目录，不能恢复；在设置的 CLI 配置里声明 native_home")
	}
	return SameSessionDir(owner, home), nil
}

// runnerBusy reports that a runner still holds id's runner.lock. A runner
// keeps it until it exits, and after recording the end it still runs the
// Argo check, the automatic continuation and the queue drain; a waiter that
// returned before then raced it (INT40-TA). A missing lock file means no
// runner ever ran.
func runnerBusy(id string) bool {
	path, err := TaskFile(id, "runner.lock")
	if err != nil {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil
}

func taskRunnerLock(id string) (*os.File, error) {
	path, err := TaskFile(id, "runner.lock")
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, apierr.Wrap(fmt.Errorf("runner_busy: task %s: %w", id, err), "runner_busy", "任务 "+id+" 正在执行，等它这一轮结束再试")
	}
	return f, nil
}

// stricterAutonomy returns the most capable level within both a and b
// (BG78-01): workspace and workspace-shell give readonly, as neither
// contains the other.
// StricterAutonomy is stricterAutonomy for the server (FT55-03).
func StricterAutonomy(a, b string) string { return stricterAutonomy(a, b) }

func stricterAutonomy(a, b string) string {
	for i := len(autonomyLevels) - 1; i >= 0; i-- {
		if l := autonomyLevels[i]; autonomyWithin(l, a) && autonomyWithin(l, b) {
			return l
		}
	}
	return AutonomyReadonly
}

// HomeSource says whether a profile's effective session directory came from
// its explicit native_home or from the engine's default resolution.
type HomeSource string

const (
	HomeSourceUnknown  HomeSource = ""
	HomeSourceDefault  HomeSource = "default"
	HomeSourceDeclared HomeSource = "declared"
)

// EffectiveHome is the single profile-to-session-directory rule used by CLI
// switches, native resume/fork, session ownership and skill visibility. An
// explicit native_home wins; otherwise claude/codex/gemini use their existing
// environment/default resolution, including for wrappers. The launch overlay,
// when supplied, takes precedence over the process environment.
func EffectiveHome(p model.Profile, environ ...[]string) (home string, source HomeSource) {
	home, _, err := taskHome(p, environ...)
	if err != nil || home == "" {
		return "", HomeSourceUnknown
	}
	if p.NativeHome != "" {
		return home, HomeSourceDeclared
	}
	return home, HomeSourceDefault
}

// EffectiveHomeError explains an unknown EffectiveHome. Configuration and I/O
// errors keep their original detail; only an engine without a default home
// gets the declaration guidance below.
func EffectiveHomeError(p model.Profile, environ ...[]string) error {
	if _, _, err := taskHome(p, environ...); err != nil {
		return err
	}
	name := p.Name
	if name == "" {
		name = p.Command
	}
	return fmt.Errorf("该 CLI 配置的引擎「%s」无法确定默认会话目录；请在「设置 → CLI 配置」中为「%s」声明 native_home", p.Engine, name)
}

// NativeHomePath keeps the declared or inherited spelling for the history
// index to resolve on each scan. Use EffectiveHome for physical identity.
func NativeHomePath(p model.Profile, environ ...[]string) (string, string) {
	if p.NativeHome != "" {
		return p.NativeHome, "profile.native_home"
	}
	getenv := os.Getenv
	if len(environ) > 0 {
		getenv = func(key string) string {
			for i := len(environ[0]) - 1; i >= 0; i-- {
				if value, ok := strings.CutPrefix(environ[0][i], key+"="); ok {
					return value
				}
			}
			return os.Getenv(key)
		}
	}
	return defaultNativeHome(SkillCLI(p), getenv)
}

// Wrappers that change the native environment must declare native_home.
func taskHome(p model.Profile, environ ...[]string) (string, string, error) {
	path, source := NativeHomePath(p, environ...)
	if source == "unresolved-engine" {
		return "", source, nil
	}
	if path == "" {
		return "", "", errors.New("$HOME is not defined")
	}
	if !filepath.IsAbs(path) {
		return "", "", errors.New("native_home must be an absolute path")
	}
	dir, err := nativeDirectory(path)
	return dir, source, err
}

// Keep the CLI's spelling until the caller resolves the physical directory.
// Join would erase a symlink followed by "..".
func defaultNativeHome(engine string, getenv func(string) string) (string, string) {
	var key string
	switch engine {
	case "claude":
		key = "CLAUDE_CONFIG_DIR"
	case "codex":
		key = "CODEX_HOME"
	case "gemini":
	default:
		return "", "unresolved-engine"
	}
	if key != "" {
		if home := getenv(key); home != "" {
			return home, "environment." + key
		}
	}
	home := getenv("HOME")
	if home != "" {
		home += "/." + engine
	}
	return home, "native-default"
}

func cleanCLIPath(path string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	clean, _ := paths.CleanParentPath(context.Background(), path)
	return clean
}

// SessionDir resolves a recorded cwd, home or transcript. A record can
// outlive its worktree. A relative or unresolvable path grants no scope.
func SessionDir(path string) string {
	if !filepath.IsAbs(path) {
		return ""
	}
	dir, err := nativeDirectory(path)
	if err != nil {
		return ""
	}
	return dir
}

// SameSessionDir compares physical directories before attributing a native
// record to a process. A link followed by .. must be traversed in that order.
func SameSessionDir(a, b string) bool {
	dir := SessionDir(a)
	return dir != "" && dir == SessionDir(b)
}

func nativeDirectory(path string) (string, error) {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		// Keep the original spelling for the structured resume diagnostic.
		return path, err
	}
	clean, err := paths.CleanParentPath(context.Background(), path)
	if err != nil {
		return path, err
	}
	return paths.Canonical(clean), nil
}

// taskLaunchHome checks a continuation against the environment that will run
// it. An undeclared alias can only supply that environment after login. Keep
// the original directory for queue ownership until the shell reports it.
func taskLaunchHome(p model.Profile, resume bool, recorded, source string, env ...[]string) (string, string, error) {
	if resume && recorded == "" {
		return "", "", errors.New("native_home was not recorded for this wrapper; declare profile.native_home before starting a new task; original files are retained")
	}
	var home, currentSource string
	var err error
	if resume && p.Alias && p.NativeHome == "" && len(env) == 0 {
		home, currentSource = recorded, source
		if currentSource == "profile.native_home" {
			// A declaration removed before send no longer pins this launch.
			currentSource = ""
		}
	} else {
		home, currentSource, err = taskHome(p, env...)
	}
	if resume && home != "" {
		if refusal := checkTaskResumeHome(recorded, source, home, currentSource); refusal != nil {
			return "", "", refusal
		}
	}
	return home, currentSource, err
}

func checkTaskResumeHome(recordedHome, recordedSource, currentHome, currentSource string) error {
	// SameDir deliberately also matches missing paths. Only a new session
	// can initialise its home. A continuation needs the existing directory.
	info, err := os.Stat(recordedHome)
	if err == nil {
		if !info.IsDir() {
			err = errors.New("recorded path is not a directory")
		} else if recordedHome == currentHome {
			return nil
		} else if current, statErr := os.Stat(currentHome); statErr == nil && os.SameFile(info, current) {
			return nil
		}
	}
	if recordedSource == "" {
		recordedSource = "not recorded"
	}
	values := fmt.Sprintf("recorded=%q (home_source=%s), current=%q (home_source=%s)", recordedHome, recordedSource, currentHome, currentSource)
	if err != nil {
		return apierr.Wrap(fmt.Errorf("native_home unavailable: %s; recorded home check: %w; restore the recorded home and its original profile or environment before resuming, or start a new task", values, err),
			"native_home_unavailable", "任务记录的会话目录不可用，不能续跑；请按详情恢复该目录和原 home 配置，或新开任务")
	}
	return apierr.Wrap(fmt.Errorf("native_home changed: %s; recorded directory exists; restore the recorded home through the original profile or environment before resuming, or start a new task", values),
		"native_home_changed", "当前有效 home 与任务记录不同，不能续跑；请按详情恢复记录的 home，或新开任务")
}

func nativeHomeEnvironment(env []string, engine, home string) []string {
	if home == "" {
		return env
	}
	prefix := usageHomeEnv(engine) + "="
	out := make([]string, 0, len(env)+1)
	for _, value := range env {
		if !strings.HasPrefix(value, prefix) {
			out = append(out, value)
		}
	}
	return append(out, prefix+home)
}

func taskPinsNativeHome(t TaskMeta) bool {
	p := model.Profile{Command: t.CLI, Engine: t.Engine, Alias: t.ProfileAlias != nil && *t.ProfileAlias}
	return t.NativeHome != "" && (t.HomeSource == "profile.native_home" || IsNativeCommand(p))
}

// taskRecordedHomeEnvironment injects a recorded home only for an explicit
// declaration or a standard claude/codex command. An undeclared wrapper keeps
// the caller's environment and therefore its own default. NativeHome remains
// the EffectiveHome used for ownership/resume comparisons; it is not proof of
// the directory such a wrapper actually chooses.
func taskRecordedHomeEnvironment(env []string, t TaskMeta) []string {
	return nativeHomeEnvironment(env, t.Engine, taskInjectedHome(t))
}

func taskInjectedHome(t TaskMeta) string {
	if taskPinsNativeHome(t) {
		return t.NativeHome
	}
	return ""
}

// Only a confirmed shell entry can gain or lose the detector's collision
// suffix. Keep custom names and records without a launch kind exact.
func (t TaskMeta) sameProfile(name, command, engine string, alias *bool, namedAlias bool) bool {
	if t.CLI != command || t.Engine != engine || t.NamedAlias && !namedAlias {
		return false
	}
	if t.ProfileAlias == nil || alias == nil {
		return t.Profile == name
	}
	if *t.ProfileAlias != *alias {
		return false
	}
	return t.Profile == name || *alias && !namedAlias &&
		(t.Profile == command && name == command+aliasProfileSuffix ||
			t.Profile == command+aliasProfileSuffix && name == command)
}

func (t TaskMeta) MatchesProfile(p model.Profile) bool {
	return t.sameProfile(p.Name, p.Command, p.Engine, &p.Alias, p.NamedAlias)
}

// ResolveProfile finds this task's launch entry under its current display
// name. A newly installed file can now own the old name.
func (t TaskMeta) ResolveProfile() (model.Profile, error) {
	if t.Profile == "" {
		return model.Profile{}, apierr.Wrap(errors.New("historical task has no recorded profile; start a new task"), "profile_missing", "这个历史任务没有记录用的是哪个 CLI 配置，请新开一个任务")
	}
	profiles, _, err := taskProfiles(context.Background(), t.ProfileAlias == nil || *t.ProfileAlias)
	if err != nil {
		return model.Profile{}, err
	}
	var match *model.Profile
	var nameTaken, legacyCollision bool
	for i, p := range profiles {
		nameTaken = nameTaken || p.Name == t.Profile
		if t.MatchesProfile(p) {
			// Two configured aliases can have the same command and engine.
			// A matching recorded name takes priority over a suffix change.
			if p.Name == t.Profile && t.ProfileAlias != nil {
				return p, nil
			}
			match = &profiles[i]
		}
		if t.ProfileAlias == nil && t.Profile == t.CLI && p.Alias &&
			p.Command == t.CLI && p.Engine == t.Engine && p.Name == t.CLI+aliasProfileSuffix {
			legacyCollision = true
		}
	}
	if match != nil {
		// Without a recorded launch kind the old bare name could have
		// referred to the shell entry before this file appeared.
		if legacyCollision && !match.Alias {
			return model.Profile{}, apierr.Wrap(fmt.Errorf("ambiguous recorded profile %q", t.Profile), "profile_changed", "任务记录的 CLI 配置「"+t.Profile+"」对应多个启动项，不能续跑")
		}
		return *match, nil
	}
	if nameTaken {
		return model.Profile{}, apierr.Wrap(fmt.Errorf("profile %s changed engine, command or alias mode; cannot resume this execution", t.Profile), "profile_changed", "CLI 配置「"+t.Profile+"」换了引擎、命令或别名启动方式，不能续跑这次执行")
	}
	return model.Profile{}, apierr.Wrap(fmt.Errorf("recorded profile %q is unavailable", t.Profile), "profile_unavailable", "任务记录的 CLI 配置「"+t.Profile+"」已不可用")
}

func recordedTaskProfile(t TaskMeta) (model.Profile, error) {
	p, err := t.ResolveProfile()
	if err != nil {
		return p, err
	}
	p, err = taskModelProfile(p, t.Model)
	if err != nil {
		return p, err
	}
	// Validate the recorded home used by the queued runner, even if the
	// profile has since been configured to use another one.
	launch := p
	launch.NativeHome = taskInjectedHome(t)
	return p, checkTaskProfile(launch, t.Workdir, t.Autonomy)
}

// Reject permission overrides rather than relying on native flag order. Model
// selection uses the selected profile and task override; opaque settings/profiles cannot
// be audited as readonly and must not be silently accepted.
func validateTaskProfile(p model.Profile, autonomy string) error {
	for i := 0; i < len(p.Args); i++ {
		flag, value, inline := strings.Cut(p.Args[i], "=")
		if !strings.HasPrefix(flag, "--") && len(flag) > 2 && strings.ContainsAny(flag[1:2], "cCsapr") {
			flag, value, inline = flag[:2], strings.TrimPrefix(p.Args[i][2:], "="), true
		}
		conflict := func() error {
			return fmt.Errorf("profile %s argument %s conflicts with %s autonomy", p.Name, flag, autonomy)
		}
		switch flag {
		case "--resume", "--session-id", "--continue", "--fork-session", "--print", "--output-format", "--output-last-message", "-o", "--json", "--output-schema", "--cd", "--cwd", "-C":
			return fmt.Errorf("profile %s overrides runner-owned argument %s", p.Name, flag)
		}
		if p.Engine == "claude" && (flag == "-c" || flag == "-r" || flag == "-p") {
			return fmt.Errorf("profile %s overrides runner-owned continuation", p.Name)
		}
		if autonomy == AutonomyFull {
			continue
		}
		if strings.HasPrefix(flag, "--dangerously-") {
			return conflict()
		}
		switch flag {
		case "--yolo", "--full-auto", "--approve-for-me", "--profile", "-p", "--enable", "--settings", "--setting-sources", "--plugin-dir", "--add-dir", "--mcp-config", "--permission-mode", "--sandbox", "-s", "--ask-for-approval", "-a", "--tools", "--allowedTools", "--allowed-tools", "--disallowedTools", "--disallowed-tools":
			return conflict()
		case "-c", "--config":
			if !inline {
				i++
				if i == len(p.Args) {
					return conflict()
				}
				value = p.Args[i]
			}
			key, _, ok := strings.Cut(value, "=")
			key = strings.TrimSpace(key)
			// Only non-permission model options are accepted here. Do not
			// parse arbitrary TOML or read a settings file to guess its effects.
			switch key {
			case "model", "model_provider", "model_reasoning_effort", "model_verbosity", "model_context_window", "model_max_output_tokens", "model_auto_compact_token_limit":
				if !ok {
					return conflict()
				}
			default:
				return conflict()
			}
		}
	}
	return nil
}
