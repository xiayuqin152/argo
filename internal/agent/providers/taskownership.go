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
	if next.SessionID != "" {
		if err := checkInteractiveSession(next.Engine, next.NativeHome, next.SessionID); err != nil {
			return err
		}
		if next.Resume {
			return CheckExternalSession(next.Engine, next.NativeHome, next.SessionID)
		}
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
	var agents []string
	teamWriters, exempt := 0, -1
	for _, c := range broken {
		if c.Run != next.Run && RunProcessAlive(c.Run) {
			agents = append(agents, fmt.Sprintf("记录读不出的 Agent %s（%s，无法确认它的工作目录）", c.Run, c.Path))
		}
	}
	evalCache := make(map[string]ownershipResolvedPath, len(runs))
	for _, m := range runs {
		if m.Demo || m.CWD == "" {
			continue
		}
		dir, ok := ownershipEvalSymlinks(evalCache, m.CWD)
		if !ok || !within(next.WriteRoot, dir) {
			continue // outside the checkout, or its directory is gone
		}
		name := firstNonEmpty(m.Title, m.Profile.Name, m.Profile.Command)
		rt, err := readWrapperProcessCached(m.ID)
		alive := err == nil && rt.alive()
		if alive && team[m.ID] {
			teamWriters++
			if m.ID != next.Run && (continuing || callerAncestors()[rt.PID] == rt.ProcessStart) {
				exempt = len(agents)
			}
		}
		if m.ID == next.Run {
			continue // historical exact-run exemption
		}
		var corrupt *store.CorruptError
		switch {
		case errors.As(err, &corrupt):
			agents = append(agents, fmt.Sprintf("%s（%s，进程记录 %s 读不出，无法确认是否还在运行）", name, m.ID, corrupt.Path))
		case alive:
			agents = append(agents, fmt.Sprintf("%s（%s）", name, m.ID))
		case errors.Is(err, os.ErrNotExist) && time.Since(m.Created) < StartTimeout:
			// Created in this checkout and about to write there: its wrapper
			// has not recorded its process yet (BG20-02). SessionBusy counts
			// only recorded writers; a writer check must not let a new Agent
			// and a task start in one checkout at the same moment.
			agents = append(agents, fmt.Sprintf("%s（%s，刚启动）", name, m.ID))
		}
	}
	// Two live runs of this team still compete for the checkout, even if
	// one of them is the caller or the original exact-run owner.
	if teamWriters == 1 && exempt >= 0 {
		agents = append(agents[:exempt], agents[exempt+1:]...)
	}
	if len(agents) == 0 {
		return nil
	}
	return fmt.Errorf("%w: checkout %s 里有正在运行的交互 Agent：%s。同一个检出同时只能有一个写入者；换一个工作树（--worktree 或 --adopt-worktree），或确认它不会同时改文件后加 --force-shared", ErrInteractiveWriter, next.WriteRoot, strings.Join(agents, "、"))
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
		if m.Profile.Engine != engine || (m.RootSessionID != session && BindExplicit(m).SessionID != session) {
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
		if !mayShareHome(NativeHome(m), home) {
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
	return a == "" || b == "" || paths.SameDir(a, b)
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
	list := ListTasks
	if readOnly {
		list = ListTasksReadOnly
	}
	tasks, err := list()
	if err != nil {
		return err
	}
	for _, t := range tasks {
		if t.Ended() || t.Engine != engine || (t.SessionID != "" && t.SessionID != session) || !mayShareHome(home, t.NativeHome) {
			continue
		}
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
	Engine string
	ID     string
	Active bool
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
		root, bound := m.RootSessionID, BindExplicit(m).SessionID
		if root != "" {
			out = append(out, ArgoSession{Engine: m.Profile.Engine, ID: root, Active: active})
		}
		if bound != "" && bound != root {
			out = append(out, ArgoSession{Engine: m.Profile.Engine, ID: bound, Active: active})
		}
	}
	tasks, err := ListTasks()
	if err != nil {
		return nil, err
	}
	for _, t := range tasks {
		if t.SessionID != "" {
			out = append(out, ArgoSession{Engine: t.Engine, ID: t.SessionID, Active: TaskWorking(t)})
		}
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
	for _, t := range tasks {
		if t.Ended() || !TaskWorking(t) || t.Workdir == "" {
			continue
		}
		dir, ok := ownershipEvalSymlinks(evalCache, t.Workdir)
		if !ok || !within(root, dir) {
			continue
		}
		add(firstNonEmpty(t.Name, t.ID))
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

// MatchesNativeSession compares a live interactive owner with a concrete
// engine/home/session tuple. An engine without a default home cannot declare isolation.
func MatchesNativeSession(m model.Manifest, engine, home, session string) (bool, error) {
	if m.Profile.Engine != engine || (m.RootSessionID != session && BindExplicit(m).SessionID != session) {
		return false, nil
	}
	owner := m.NativeHome
	if owner == "" {
		var source HomeSource
		owner, source = EffectiveHome(m.Profile)
		if source == HomeSourceUnknown {
			err := EffectiveHomeError(m.Profile)
			return false, apierr.Wrap(err, "native_home_unresolved", err.Error())
		}
	}
	if home == "" {
		return false, apierr.Wrap(fmt.Errorf("native_home unresolved for session %s owner %s", session, m.ID),
			"native_home_unresolved", "确定不了这个会话属于哪个 CLI 配置目录，不能恢复；在设置的 CLI 配置里声明 native_home")
	}
	return paths.SameDir(owner, home), nil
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
// environment/default resolution, including for wrappers. Only an engine with
// no default (for example engine=other) returns HomeSourceUnknown.
func EffectiveHome(p model.Profile) (home string, source HomeSource) {
	home, _, err := taskHome(p)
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
func EffectiveHomeError(p model.Profile) error {
	if _, _, err := taskHome(p); err != nil {
		return err
	}
	name := p.Name
	if name == "" {
		name = p.Command
	}
	return fmt.Errorf("该 CLI 配置的引擎「%s」无法确定默认会话目录；请在「设置 → CLI 配置」中为「%s」声明 native_home", p.Engine, name)
}

// taskHome records a declared home or the engine default, never a wrapper
// implementation guessed from its script. Wrappers that change the native
// environment must declare that directory explicitly in native_home.
func taskHome(p model.Profile) (string, string, error) {
	path, source := p.NativeHome, "profile.native_home"
	if path == "" {
		key := "CLAUDE_CONFIG_DIR"
		dir := ".claude"
		switch p.Engine {
		case "claude":
		case "codex":
			key, dir = "CODEX_HOME", ".codex"
		case "gemini":
			key, dir = "", ".gemini"
		default:
			return "", "unresolved-engine", nil
		}
		if key != "" {
			path, source = os.Getenv(key), "environment."+key
		}
		if path == "" {
			h, err := os.UserHomeDir()
			if err != nil {
				return "", "", err
			}
			path, source = filepath.Join(h, dir), "native-default"
		}
	}
	if !filepath.IsAbs(path) {
		return "", "", errors.New("native_home must be an absolute path")
	}
	path = filepath.Clean(path)
	if _, err := filepath.EvalSymlinks(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	return paths.Canonical(path), source, nil
}

func taskHomeEnvironment(env []string, engine, home string) []string {
	key := "CLAUDE_CONFIG_DIR"
	if engine == "codex" {
		key = "CODEX_HOME"
	}
	var out []string
	for _, value := range env {
		if !strings.HasPrefix(value, key+"=") {
			out = append(out, value)
		}
	}
	return append(out, key+"="+home)
}

// taskRecordedHomeEnvironment injects a recorded home only for an explicit
// declaration or a standard claude/codex command. An undeclared wrapper keeps
// the caller's environment and therefore its own default. NativeHome remains
// the EffectiveHome used for ownership/resume comparisons; it is not proof of
// the directory such a wrapper actually chooses.
func taskRecordedHomeEnvironment(env []string, t TaskMeta) []string {
	if t.NativeHome == "" || t.HomeSource != "profile.native_home" && filepath.Base(t.CLI) != t.Engine {
		return env
	}
	return taskHomeEnvironment(env, t.Engine, t.NativeHome)
}

func recordedTaskProfile(t TaskMeta) (model.Profile, error) {
	if t.Profile == "" {
		return model.Profile{}, apierr.Wrap(errors.New("historical task has no recorded profile; start a new task"), "profile_missing", "这个历史任务没有记录用的是哪个 CLI 配置，请新开一个任务")
	}
	profiles, err := Profiles()
	if err != nil {
		return model.Profile{}, err
	}
	for _, p := range profiles {
		if p.Name != t.Profile {
			continue
		}
		if p.Engine != t.Engine || p.Command != t.CLI {
			return p, apierr.Wrap(fmt.Errorf("profile %s changed engine or command; cannot resume this execution", p.Name), "profile_changed", "CLI 配置「"+p.Name+"」换了引擎或命令，不能续跑这次执行")
		}
		p, err = taskModelProfile(p, t.Model)
		if err != nil {
			return p, err
		}
		if err := checkTaskProfile(p, t.Workdir, t.Autonomy); err != nil {
			return p, err
		}
		return p, nil
	}
	return model.Profile{}, apierr.Wrap(fmt.Errorf("recorded profile %q is unavailable", t.Profile), "profile_unavailable", "任务记录的 CLI 配置「"+t.Profile+"」已不可用")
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
