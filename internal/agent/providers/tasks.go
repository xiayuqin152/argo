package providers

import (
	"container/list"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/apierr"
	"loom/internal/control"
	"loom/internal/gitx"
	"loom/internal/hostenv"
	"loom/internal/install"
	"loom/internal/paths"
	"loom/internal/statefile"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

// Background tasks are work a main agent hands to another CLI with
// `argo task start --role <role>` or `--cli <name>`: Claude Code or Codex
// run headless in their own process, and the team shows
// each as a member with its steps and answer. The task records the run that
// started it, so it joins exactly that main's team.
//
// Process states (docs/api.md v1.23): starting (the runner has not started
// the CLI; after StartTimeout it is crashed), running, done (exit 0 and no
// error result), failed (non-zero exit or an error result; Gateway marks
// 401/503/ENOTFOUND-like upstream failures), cancelled (loomd task stop) and
// crashed (the processes vanished without recording an end). The worker's
// own JSON report is separate: Report.Status is done, partial or blocked.

const (
	TaskQueued    = "queued"
	TaskStarting  = "starting"
	TaskRunning   = "running"
	TaskDone      = "done"
	TaskFailed    = "failed"
	TaskCancelled = "cancelled"
	TaskCrashed   = "crashed"
)

// Task origins. A scheduled task records its origin so the notification
// service can leave its result to the schedule.result notice instead of
// sending a second task.done/task.failed for the same round.
const (
	TaskOriginSchedule = "schedule"
)

// StartTimeout is how long a task may stay starting before it is crashed.
var StartTimeout = 90 * time.Second

// taskMissingGrace is how long a recorded owner must stay missing before a
// task is converged. It leaves room for the short interval between a runner's
// Wait and its final state write.
const taskMissingGrace = 2 * time.Second

// TaskMeta is a background task's state, written by its runner.
type TaskMeta struct {
	ID              string            `json:"id"`
	TaskID          string            `json:"task_id,omitempty"`
	ProtocolVersion int               `json:"protocol_version,omitempty"`
	Outcome         string            `json:"outcome"`
	Coordination    *TaskCoordination `json:"coordination,omitempty"`
	InReplyTo       string            `json:"in_reply_to,omitempty"`
	Profile         string            `json:"profile,omitempty"`
	// An alias and an executable can share a command and profile name.
	// Older records did not capture which launch path was selected.
	ProfileAlias *bool `json:"profile_alias,omitempty"`
	// A hand-written alias name stays fixed even when it looks like the
	// detector's default name or its collision suffix.
	NamedAlias bool `json:"named_alias,omitempty"`
	// NativeHome is the EffectiveHome used for ownership and resume checks. It
	// does not prove which directory an undeclared wrapper actually selects.
	// HomeSource records whether the value was declared; only a declaration or
	// a standard CLI command injects it into child processes.
	NativeHome string `json:"native_home,omitempty"`
	HomeSource string `json:"home_source,omitempty"`
	WriteRoot  string `json:"write_root,omitempty"`
	Name       string `json:"name"`
	CLI        string `json:"cli"`    // the profile's command, e.g. claude
	Engine     string `json:"engine"` // claude or codex
	Role       string `json:"role,omitempty"`
	// Model is the task's explicit selection, retained across send/answer and
	// automatic continuation even if the tier table changes (task-meta v2).
	Model string `json:"model,omitempty"`
	// statefile:discard-safe task-meta: 旧版丢弃后保留已解析的 cli 与 model，续跑与按模型分级仍正常运行。
	Tier string `json:"tier,omitempty"`
	// statefile:discard-safe task-meta: 旧版丢弃后回退按 model 推导档位等级，不影响任务运行与权限。
	TierRank int `json:"tier_rank,omitempty"`
	Autonomy string `json:"autonomy"` // full, workspace or readonly
	Run      string `json:"run,omitempty"`
	// A page can dispatch a batch without a Lead. Shared repository paths
	// and workspace names cannot identify the workspace it selected.
	WorkspaceID string `json:"workspace_id,omitempty"`
	// ParentTaskID is the verified delegating execution. Empty means the
	// Lead itself; nil means no parent was recorded. Level is likewise
	// unknown when the parent's own ancestry was not recorded.
	// Both fields belong to the unreleased task-meta v2; released v1
	// writers open these records read-only and cannot discard ancestry.
	ParentTaskID *string `json:"parent_task_id,omitempty"`
	// A recorded L3 is a dispatch boundary; historical missing levels
	// remain unknown and never come from environment or prompt claims.
	Level *int `json:"level,omitempty"`
	// ActiveChildren records unfinished or blocked child execution IDs observed
	// when this execution attempted to settle as reported_done, alongside
	// setting Report.Status = "partial".
	// statefile:discard-safe task-meta: 旧版丢弃后 report.status 已记为 partial，结果仍保持 partial，不会误判为 reported_done。
	ActiveChildren []string `json:"active_children,omitempty"`
	// Team groups tasks started without a leader run (UT-01, task start
	// --team): a name, not a process. send/--again keep it.
	Team string `json:"team,omitempty"`
	// Priority is "high" or "" (normal): high starts first from the queue
	// (FT109-01).
	Priority string `json:"priority,omitempty"`
	// Origin records who started the task when it was not a user/Lead `task
	// start`: "schedule" for a scheduled round (v1.32). It is metadata, not a
	// guess from the task name.
	Origin    string `json:"origin,omitempty"`
	SessionID string `json:"session_id,omitempty"` // native session of the task
	Resume    bool   `json:"resume,omitempty"`     // continues SessionID instead of starting it
	Prev      string `json:"prev,omitempty"`       // task this one continues (loomd task send)
	Again     string `json:"again,omitempty"`      // task this one dispatches again (--again)
	Workdir   string `json:"workdir"`
	// Worktree is the Argo-managed checkout created by `task start --worktree`
	// (v1.33). It is reused by send/--again and never deleted automatically.
	Worktree *TaskWorktree `json:"worktree,omitempty"`
	// FastForward is the optional safe fast-forward of the repository's local
	// default branch done just before this task's worktree was planned
	// (WF-FF). nil when the switch is off, no worktree was created, or the
	// base commit was pinned by a race.
	// statefile:discard-safe task-meta: 旧版本丢弃此字段是安全的：只是创建时快进本地默认分支的结果记录，丢失后只少一行说明，不影响任务和工作树。
	FastForward *workspace.FastForward `json:"fast_forward,omitempty"`
	// ForceShared records that the user started this writer beside a live
	// interactive Agent in the same checkout (--force-shared, UT-04); send,
	// answer and --again of the task keep it.
	ForceShared bool `json:"force_shared,omitempty"`
	// With records the shared-rule files prepended to the prompt, in order.
	With []TaskWithFile `json:"with,omitempty"`
	// ContextFiles records immutable 0400 context snapshots (--context-file).
	// statefile:discard-safe task-meta: 旧版丢弃后 prompt.md 指针与 context/ 0400 快照仍在原处，仅少状态展示行，不影响运行与权限。
	ContextFiles []TaskContextFile `json:"context_files,omitempty"`
	// ReviewTarget records the blind-reviewed target snapshot (--review-task).
	// statefile:discard-safe task-meta: 旧版丢弃后盲审提示词与只读权限已固化在 prompt.md 与 autonomy 中，不影响运行与权限。
	ReviewTarget *TaskReviewTarget `json:"review_target,omitempty"`
	// Race and Check belong to a same-task race (v1.36, race.go): the member's
	// identity, and the result of the --check command Argo ran after the member
	// reported_done.
	Race  *TaskRace  `json:"race,omitempty"`
	Check *TaskCheck `json:"check,omitempty"`
	// CheckSpec is an ordinary task's check (FT29-01, taskcheck.go); its
	// result is Check, exactly as for a race member.
	CheckSpec *TaskCheckSpec `json:"check_spec,omitempty"`
	// Crosscheck is, per Report.Verified entry, what this execution's own
	// event stream says about that command (FT29-02, taskcrosscheck.go).
	Crosscheck []VerifiedCrosscheck `json:"crosscheck,omitempty"`
	// Guard is the scan of a worktree task's changes for skipped tests,
	// lint suppressions and removed tests when it ended (FT29-04).
	Guard *TaskGuard `json:"guard,omitempty"`
	// Mutation is the latest check with the fix taken out (FT29-05,
	// taskmutation.go), run only when the user asks for it.
	Mutation *TaskMutation `json:"mutation,omitempty"`
	// After lists prerequisite executions. The task stays queued until every
	// one reports reported_done; a failed/cancelled/blocked prerequisite turns
	// this task into a blocked queue item with BlockedReason.
	After         []string `json:"after,omitempty"`
	BlockedReason string   `json:"blocked_reason,omitempty"`
	// QueueReason says why a queued task has not started yet: "after",
	// "limit:total", "limit:<CLI or engine>", "load", "cpu", "mem",
	// "sample" or "backoff" (taskqueue.go); QueueMessage says the same in
	// words, e.g. 「等 claude 名额（已运行 6/6）」.
	// Both are cleared when the task leaves the queue.
	QueueReason  string `json:"queue_reason,omitempty"`
	QueueMessage string `json:"queue_message,omitempty"`
	// AddDirs are extra directories passed to Claude as --add-dir; send and
	// --again keep them.
	AddDirs []string `json:"add_dirs,omitempty"`
	// Automatic continuation (UT-02, autocontinue.go). AutoLimit is the
	// --auto-continue budget of the chain, AutoContinue what this execution
	// may still spend, AutoRound which automatic continuation this is (0 for
	// one a user or lead started) and AutoReason why it was started. On the
	// ended execution, AutoPending says its runner is about to continue it,
	// AutoNext names the continuation and AutoError why it did not happen.
	// NotBefore keeps a continuation after an upstream failure queued.
	AutoLimit    int        `json:"auto_limit,omitempty"`
	AutoContinue int        `json:"auto_continue,omitempty"`
	AutoRound    int        `json:"auto_round,omitempty"`
	AutoReason   string     `json:"auto_reason,omitempty"`
	AutoPending  bool       `json:"auto_pending,omitempty"`
	AutoNext     string     `json:"auto_next,omitempty"`
	AutoError    string     `json:"auto_error,omitempty"`
	NotBefore    *time.Time `json:"not_before,omitempty"`
	Status       string     `json:"status"`
	Created      time.Time  `json:"created"`
	Started      *time.Time `json:"started,omitempty"`
	Finished     *time.Time `json:"finished,omitempty"`
	ExitCode     *int       `json:"exit_code,omitempty"`
	PID          int        `json:"pid,omitempty"`
	RunnerPID    int        `json:"runner_pid,omitempty"`
	RunnerStart  string     `json:"runner_start,omitempty"`
	// The attempt's separate owner holds the CLI and anchor's sole Wait even
	// after the coordinator runner dies. Identity is for observation only.
	ProcessOwnerPID   int    `json:"process_owner_pid,omitempty"`
	ProcessOwnerStart string `json:"process_owner_start,omitempty"`
	// Scope is the systemd user scope the CLI runs in (D75); ScopeError says
	// why it runs without one, so loomd cannot tell its adopted processes
	// from the user's. ScopeOwned records that this attempt created its
	// transient scope itself, with ScopeInvocationID as the unit invocation
	// observed at launch; only a matching invocation may be reaped.
	Scope             string `json:"scope,omitempty"`
	ScopeError        string `json:"scope_error,omitempty"`
	ScopeOwned        bool   `json:"scope_owned,omitempty"`
	ScopeInvocationID string `json:"scope_invocation_id,omitempty"`
	// CleanupWarning records residual scope cleanup that could not reclaim
	// every process while preserving the worker's valid terminal report.
	CleanupWarning string `json:"cleanup_warning,omitempty"`
	ProcessStart   string `json:"process_start,omitempty"`
	StopRequested  bool   `json:"stop_requested,omitempty"`
	// StopSignaled is the first TERM for explicit cancellation. A replacement
	// observer preserves this grace-period deadline.
	StopSignaled *time.Time `json:"stop_signaled,omitempty"`
	// StopKilled records the PGID cancellation's KILL.
	StopKilled *time.Time `json:"stop_killed,omitempty"`
	Error      string     `json:"error,omitempty"`
	// ErrorSummary and ErrorCode are Error for people (apierr): a Chinese
	// line and a stable code; "" summary when Error already is one. Error
	// stays the raw text `loomd task` prints and Leader Agents read.
	ErrorSummary string      `json:"error_summary,omitempty"`
	ErrorCode    string      `json:"error_code,omitempty"`
	Gateway      bool        `json:"gateway,omitempty"` // the failure looks like the CLI's gateway, not the task
	Report       *TaskReport `json:"report,omitempty"`
	// ReportFile is the long report the worker last pointed at (UT-08,
	// report_file of a progress or result frame), relative to Workdir or
	// absolute. It stays when the round ends without a result.
	ReportFile  string `json:"report_file,omitempty"`
	ReportError string `json:"report_error,omitempty"` // why the reply has no usable report
	// EmptySearches counts this execution's WebSearch results that ran no
	// search (FT101-01); the result printout ends with a note about them.
	EmptySearches int `json:"empty_searches,omitempty"`
	// Executable is the loomd binary that started the task; a drained queued
	// task uses it so any process can start it.
	Executable string `json:"executable,omitempty"`
	// Attempts counts 429/529 retries already scheduled (v1.25 item 3).
	Attempts   int        `json:"attempts,omitempty"`
	RetryAt    *time.Time `json:"retry_at,omitempty"`
	Dispatched *time.Time `json:"dispatched,omitempty"`
	// waitBusy retains an observer's runner/chain settling decision through
	// CLI readiness classification. It is local to the snapshot, never persisted.
	waitBusy     bool
	waitingSlot  bool
	missingSince time.Time
}

// Ended reports whether the task's runner finished.
// Busy reports whether the task can still do work on this machine, for a
// caller that must not let it sleep (BG34-01): queued and not blocked,
// starting within StartTimeout or with a live runner, running with a live
// runner, or ended with its check (race or Argo check, queued for a slot or
// running) still held by a live runner. A record whose runner is gone is
// not busy even before it is converged.
func (t TaskMeta) Busy(now time.Time) bool {
	switch t.Status {
	case TaskQueued:
		return t.Outcome != OutcomeBlocked
	case TaskStarting:
		return now.Sub(taskStartupTime(t)) < StartTimeout || t.RunnerPID > 0 && taskRunnerAlive(t)
	case TaskRunning:
		return t.RunnerPID > 0 && taskRunnerAlive(t)
	}
	return t.Check != nil && t.Check.State == checkRunning && t.RunnerPID > 0 && taskRunnerAlive(t)
}

func (t TaskMeta) Ended() bool {
	switch t.Status {
	case TaskDone, TaskFailed, TaskCancelled, TaskCrashed:
		return true
	}
	return false
}

// TasksDir holds one directory per background task.
func TasksDir() (string, error) {
	root, err := store.Root()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(root), "tasks"), nil
}

func taskDir(id string) (string, error) {
	if id == "" || strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return "", fmt.Errorf("invalid task id %q", id)
	}
	dir, err := TasksDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, id), nil
}

// TaskFile is the path of one of a task's files: meta.json, prompt.md,
// output.md (the answer), runner.log or events.jsonl (Codex).
func TaskFile(id, name string) (string, error) {
	dir, err := taskDir(id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

// taskKind is tasks/<id>/meta.json (D68). Version 0 is every record A2 and
// earlier wrote; step 0→1 renames the states used before v1.23 and fills the
// autonomy every task ran with before roles. A runner may be rewriting the
// record, so the upgrade happens in memory and lands with the next
// writeTask under the task lock; a broken record stays in place. Version 2
// retains the selected model; older writers must not drop it on continuation.
var taskKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "task-meta", Class: "tasks", Label: "后台任务记录",
	Root: statefile.StateRoot, Glob: "tasks/*/meta.json", Current: 2, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: upgradeTask0}, {From: 1, Up: statefile.SameShape}}, InPlace: true, Lazy: true,
})

func upgradeTask0(b []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return nil, fmt.Errorf("任务记录应是 JSON 对象")
	}
	var status string
	json.Unmarshal(m["status"], &status) //nolint:errcheck // a missing status stays missing
	if renamed, ok := map[string]string{"pending": TaskStarting, "completed": TaskDone, "stopped": TaskCancelled}[status]; ok {
		m["status"], _ = json.Marshal(renamed)
	}
	var autonomy string
	json.Unmarshal(m["autonomy"], &autonomy) //nolint:errcheck
	if autonomy == "" {
		m["autonomy"], _ = json.Marshal(AutonomyFull)
	}
	return json.Marshal(m)
}

// taskFile is the on-disk form; TaskMeta (the API shape) has no version.
type taskFile struct {
	Version      int       `json:"version"`
	MissingSince time.Time `json:"missing_since,omitzero"`
	TaskMeta
}

// ReadTask reads a task's meta.json.
func ReadTask(id string) (TaskMeta, error) {
	t, _, err := readTask(id, false, 0)
	return t, err
}

// ReadTaskReadOnly applies the same in-memory migrations without publishing
// warnings or rewriting the record. Read-only resource projections use it so
// displaying a task cannot mutate its metadata.
func ReadTaskReadOnly(id string) (TaskMeta, error) {
	t, _, err := readTask(id, true, 0)
	return t, err
}

// ReadTaskLimited is a read-only metadata query with a hard input bound.
// It shares ReadTask's state version and accepted-report semantics.
func ReadTaskLimited(id string, limit int64) (TaskMeta, int64, error) {
	if limit <= 0 {
		return TaskMeta{}, 0, fmt.Errorf("invalid task read limit")
	}
	return readTask(id, true, limit)
}

// All three reads share version decoding and outcome projection. Inbox uses
// quiet reads; bounded search retains its regular-file and byte accounting.
func readTask(id string, readOnly bool, limit int64) (TaskMeta, int64, error) {
	path, err := TaskFile(id, "meta.json")
	if err != nil {
		return TaskMeta{}, 0, err
	}
	t, _, n, err := taskReadPath(path, readOnly, limit)
	return t, n, err
}

var errTaskIDMismatch = errors.New("任务 ID 与保存目录不一致")

func taskReadPath(path string, readOnly bool, limit int64) (TaskMeta, statefile.Doc, int64, error) {
	var doc statefile.Doc
	var n int64
	var err error
	if limit > 0 {
		doc, n, err = taskKind.LoadReadOnlyLimit(path, limit)
	} else if readOnly {
		doc, err = taskKind.LoadReadOnlyRegular(path)
	} else {
		doc, err = taskKind.Load(path)
	}
	if err != nil {
		return TaskMeta{}, doc, n, err
	}
	t, err := decodeTaskMeta(path, doc, readOnly)
	return t, doc, n, err
}

func decodeTaskMeta(path string, doc statefile.Doc, readOnly bool) (TaskMeta, error) {
	if doc.Data == nil {
		return TaskMeta{}, os.ErrNotExist
	}
	var record taskFile
	err := json.Unmarshal(doc.Data, &record)
	t := record.TaskMeta
	t.missingSince = record.MissingSince
	if err == nil && t.ID != filepath.Base(filepath.Dir(path)) {
		err = errTaskIDMismatch
	}
	if err == nil && t.Coordination != nil && slices.ContainsFunc(t.Coordination.Messages, func(m TaskMessage) bool {
		return m.Kind == "question" && m.Question == nil
	}) {
		err = errors.New("任务提问缺少问题内容")
	}
	if err != nil {
		return TaskMeta{}, &statefile.UnreadableError{Kind: taskKind, Path: path, Err: err, ReadOnly: readOnly}
	}
	t.Outcome = taskOutcome(t)
	return t, nil
}

const taskListedCacheMax = 16384

type taskMetaCacheEntry struct {
	stamp string
	meta  TaskMeta
	elem  *list.Element
}

type taskMetaCache struct {
	mu    sync.Mutex
	tasks map[string]taskMetaCacheEntry
	order list.List // front = oldest, back = newest
	limit int       // 0 uses taskListedCacheMax
}

func (c *taskMetaCache) maxEntries() int {
	if c.limit > 0 {
		return c.limit
	}
	return taskListedCacheMax
}

// grow raises the capacity for a directory whose record count exceeds the
// current limit so one full scan never evicts its own earlier entries.
func (c *taskMetaCache) grow(entries int) {
	if entries <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entries > c.maxEntries() {
		c.limit = entries
	}
}

func (c *taskMetaCache) get(path, stamp string) (TaskMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.tasks[path]; ok && entry.stamp == stamp {
		if entry.elem != nil {
			c.order.MoveToBack(entry.elem)
		}
		return taskCloneMeta(entry.meta), true
	}
	return TaskMeta{}, false
}

// getRaw returns the cached value without cloning for internal read-only
// callers such as hasQueuedTasks; callers must not mutate or retain shared
// slices and pointers from the result.
func (c *taskMetaCache) getRaw(path, stamp string) (TaskMeta, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.tasks[path]; ok && entry.stamp == stamp {
		if entry.elem != nil {
			c.order.MoveToBack(entry.elem)
		}
		return entry.meta, true
	}
	return TaskMeta{}, false
}

func (c *taskMetaCache) set(path, stamp string, meta TaskMeta) {
	cloned := taskCloneMeta(meta)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tasks == nil {
		c.tasks = map[string]taskMetaCacheEntry{}
	}
	if prev, ok := c.tasks[path]; ok {
		elem := prev.elem
		if elem != nil {
			c.order.MoveToBack(elem)
		} else {
			elem = c.order.PushBack(path)
		}
		c.tasks[path] = taskMetaCacheEntry{stamp: stamp, meta: cloned, elem: elem}
	} else {
		elem := c.order.PushBack(path)
		c.tasks[path] = taskMetaCacheEntry{stamp: stamp, meta: cloned, elem: elem}
	}
	capLimit := c.maxEntries()
	for len(c.tasks) > capLimit {
		if front := c.order.Front(); front != nil {
			oldest := front.Value.(string)
			c.order.Remove(front)
			delete(c.tasks, oldest)
			continue
		}
		for k := range c.tasks {
			delete(c.tasks, k)
			break
		}
	}
}

func (c *taskMetaCache) delete(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.tasks[path]; ok {
		if entry.elem != nil {
			c.order.Remove(entry.elem)
		}
		delete(c.tasks, path)
	}
}

func (c *taskMetaCache) forget(seen map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(seen) == 0 {
		clear(c.tasks)
		c.order.Init()
		return
	}
	for path, entry := range c.tasks {
		if !seen[path] {
			if entry.elem != nil {
				c.order.Remove(entry.elem)
			}
			delete(c.tasks, path)
		}
	}
}

func (c *taskMetaCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.tasks)
	c.order.Init()
}

// taskListedCache is shared between ListTasks and ListTasksReadOnly for clean
// records (doc.Warning == nil && !doc.ReadOnly): taskKind is InPlace+Lazy, so
// clean records produce identical TaskMeta with zero disk writes or warnings.
// Future-version or warning records are never cached, preserving read-only
// silence and read-write warning publication.
var taskListedCache taskMetaCache

var _ = statefile.OnTextRewritten(func() {
	taskListedCache.clear()
	taskCapIdx.clear()
	taskRunIdx.clear()
})

func taskFileStamp(info os.FileInfo) string {
	var buf [144]byte
	b := appendTaskMetaStamp(buf[:0], info)
	b = append(b, '/')
	b = strconv.AppendUint(b, uint64(info.Mode()), 8)
	return string(b)
}

func taskCachedMeta(path string, readOnly bool, seen map[string]bool) (TaskMeta, error) {
	if seen != nil {
		seen[path] = true
	}
	info, statErr := os.Lstat(path)
	stamp := ""
	if statErr == nil && info.Mode().IsRegular() {
		stamp = taskFileStamp(info)
		if cached, ok := taskListedCache.get(path, stamp); ok {
			return cached, nil
		}
	}
	t, doc, _, err := taskReadPath(path, readOnly, 0)
	if err == nil && statErr == nil && info.Mode().IsRegular() && doc.Data != nil && doc.Warning == nil && !doc.ReadOnly {
		taskListedCache.set(path, stamp, t)
	} else {
		taskListedCache.delete(path)
	}
	return t, err
}

// taskCachedMetaRaw returns a stat-validated cached TaskMeta without deep
// cloning for internal read-only callers that never mutate or retain slices/pointers.
func taskCachedMetaRaw(path string, readOnly bool, seen map[string]bool) (TaskMeta, error) {
	if seen != nil {
		seen[path] = true
	}
	info, statErr := os.Lstat(path)
	stamp := ""
	if statErr == nil && info.Mode().IsRegular() {
		stamp = taskFileStamp(info)
		if cached, ok := taskListedCache.getRaw(path, stamp); ok {
			return cached, nil
		}
	}
	t, doc, _, err := taskReadPath(path, readOnly, 0)
	if err == nil && statErr == nil && info.Mode().IsRegular() && doc.Data != nil && doc.Warning == nil && !doc.ReadOnly {
		taskListedCache.set(path, stamp, t)
	} else {
		taskListedCache.delete(path)
	}
	return t, err
}

// forEachTaskRecordStrict iterates saved task metadata without deep-cloning
// full TaskMeta trees or O(N log N) sorting, failing closed on any unreadable
// record just like ListTasks / ListTasksReadOnly.
func forEachTaskRecordStrict(readOnly bool, fn func(TaskMeta) error) error {
	dir, err := TasksDir()
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		taskListedCache.forget(nil)
		return nil
	}
	if err != nil {
		return err
	}
	taskListedCache.grow(len(entries))
	seen := make(map[string]bool, len(entries))
	varproblems := make([]error, 0)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name(), "meta.json")
		t, rerr := taskCachedMetaRaw(path, readOnly, seen)
		if errors.Is(rerr, os.ErrNotExist) {
			continue
		}
		if rerr != nil {
			if !readOnly {
				return fmt.Errorf("read task %s: %w", e.Name(), rerr)
			}
			varproblems = append(varproblems, fmt.Errorf("任务 %s（%s）：%w", e.Name(), path, rerr))
			continue
		}
		if err := fn(t); err != nil {
			return err
		}
	}
	taskListedCache.forget(seen)
	return errors.Join(varproblems...)
}

// taskCachedMetaQueued is taskCachedMeta for hasQueuedTasks: a cache hit
// returns a read-only view without cloning, matching the same stamp and disk
// fallback rules as the cloned path.
func taskCachedMetaQueued(path string, seen map[string]bool) (TaskMeta, error) {
	if seen != nil {
		seen[path] = true
	}
	info, statErr := os.Lstat(path)
	if statErr == nil && info.Mode().IsRegular() {
		stamp := taskFileStamp(info)
		if cached, ok := taskListedCache.getRaw(path, stamp); ok {
			return cached, nil
		}
		t, doc, _, err := taskReadPath(path, true, 0)
		if err == nil && doc.Data != nil && doc.Warning == nil && !doc.ReadOnly {
			taskListedCache.set(path, stamp, t)
		} else {
			taskListedCache.delete(path)
		}
		return t, err
	}
	t, _, _, err := taskReadPath(path, true, 0)
	taskListedCache.delete(path)
	return t, err
}

func taskCloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func taskCloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func taskCloneTimePtr(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func taskCloneReport(r *TaskReport) *TaskReport {
	if r == nil {
		return nil
	}
	out := *r
	out.Changed = slices.Clone(r.Changed)
	out.Commits = slices.Clone(r.Commits)
	out.Verified = slices.Clone(r.Verified)
	out.Assumptions = slices.Clone(r.Assumptions)
	out.Blockers = slices.Clone(r.Blockers)
	return &out
}

func taskCloneMessage(m TaskMessage) TaskMessage {
	out := m
	if m.Question != nil {
		q := *m.Question
		out.Question = &q
	}
	out.Blockers = slices.Clone(m.Blockers)
	out.Report = taskCloneReport(m.Report)
	out.Artifacts = slices.Clone(m.Artifacts)
	return out
}

func taskCloneMeta(t TaskMeta) TaskMeta {
	if t.Coordination != nil {
		c := *t.Coordination
		if c.Progress != nil {
			p := taskCloneMessage(*c.Progress)
			c.Progress = &p
		}
		if c.Messages != nil {
			msgs := make([]TaskMessage, len(c.Messages))
			for i, m := range c.Messages {
				msgs[i] = taskCloneMessage(m)
			}
			c.Messages = msgs
		}
		t.Coordination = &c
	}
	if t.ProfileAlias != nil {
		alias := *t.ProfileAlias
		t.ProfileAlias = &alias
	}
	t.ParentTaskID = taskCloneStringPtr(t.ParentTaskID)
	t.Level = taskCloneIntPtr(t.Level)
	t.ActiveChildren = slices.Clone(t.ActiveChildren)
	if t.Worktree != nil {
		w := *t.Worktree
		w.RemovedAt = taskCloneTimePtr(w.RemovedAt)
		w.Sparse = slices.Clone(w.Sparse)
		t.Worktree = &w
	}
	if t.FastForward != nil {
		ff := *t.FastForward
		t.FastForward = &ff
	}
	t.With = slices.Clone(t.With)
	t.ContextFiles = slices.Clone(t.ContextFiles)
	if t.ReviewTarget != nil {
		rt := *t.ReviewTarget
		t.ReviewTarget = &rt
	}
	if t.Race != nil {
		r := *t.Race
		r.Members = slices.Clone(r.Members)
		t.Race = &r
	}
	if t.Check != nil {
		c := *t.Check
		c.ExitCode = taskCloneIntPtr(c.ExitCode)
		c.Finished = taskCloneTimePtr(c.Finished)
		c.Tail = slices.Clone(c.Tail)
		c.Queued = taskCloneTimePtr(c.Queued)
		t.Check = &c
	}
	if t.CheckSpec != nil {
		cs := *t.CheckSpec
		cs.ConfirmedAt = taskCloneTimePtr(cs.ConfirmedAt)
		t.CheckSpec = &cs
	}
	if t.Crosscheck != nil {
		cc := make([]VerifiedCrosscheck, len(t.Crosscheck))
		for i, item := range t.Crosscheck {
			item.ExitCode = taskCloneIntPtr(item.ExitCode)
			cc[i] = item
		}
		t.Crosscheck = cc
	}
	if t.Guard != nil {
		g := *t.Guard
		g.Hits = slices.Clone(g.Hits)
		g.Unscanned = slices.Clone(g.Unscanned)
		t.Guard = &g
	}
	if t.Mutation != nil {
		m := *t.Mutation
		m.Reverted = slices.Clone(m.Reverted)
		m.Tests = slices.Clone(m.Tests)
		m.ExitCode = taskCloneIntPtr(m.ExitCode)
		m.Started = taskCloneTimePtr(m.Started)
		m.Finished = taskCloneTimePtr(m.Finished)
		m.Tail = slices.Clone(m.Tail)
		if m.Baseline != nil {
			b := *m.Baseline
			b.ExitCode = taskCloneIntPtr(b.ExitCode)
			b.Tail = slices.Clone(b.Tail)
			m.Baseline = &b
		}
		t.Mutation = &m
	}
	t.After = slices.Clone(t.After)
	t.AddDirs = slices.Clone(t.AddDirs)
	t.NotBefore = taskCloneTimePtr(t.NotBefore)
	t.Started = taskCloneTimePtr(t.Started)
	t.Finished = taskCloneTimePtr(t.Finished)
	t.ExitCode = taskCloneIntPtr(t.ExitCode)
	t.StopSignaled = taskCloneTimePtr(t.StopSignaled)
	t.StopKilled = taskCloneTimePtr(t.StopKilled)
	t.Report = taskCloneReport(t.Report)
	t.RetryAt = taskCloneTimePtr(t.RetryAt)
	t.Dispatched = taskCloneTimePtr(t.Dispatched)
	return t
}

func writeTask(t TaskMeta) error {
	return writeTaskWithObservation(t, time.Time{})
}

func writeTaskWithObservation(t TaskMeta, missingSince time.Time) error {
	t.Outcome = taskOutcome(t)
	path, err := TaskFile(t.ID, "meta.json")
	if err != nil {
		return err
	}
	// A task whose directory was removed (cleaned up, or a test's temp
	// home) stays gone: a late runner write must not bring back a
	// directory holding only meta.json.
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return err
	}
	if err := taskKind.Write(path, taskFile{Version: taskKind.Current, TaskMeta: t, MissingSince: missingSince}); err != nil {
		return err
	}
	tasksDir := filepath.Dir(filepath.Dir(path))
	taskCapIdx.invalidateID(tasksDir, t.ID)
	taskRunIdx.updateRun(tasksDir, t.ID, t.Run)
	return nil
}

// The lock file stays in place: locking meta.json would lock the inode that
// writeTask replaces. Each caller opens its own descriptor for flock.
// The purge of internal data rewrites a task record under its lock
// (BG212-02): the runner may be writing it.
var _ = statefile.LockText(taskKind.Name, func(path string, fn func() error) error {
	return withTaskLock(filepath.Base(filepath.Dir(path)), fn)
})

func withTaskLock(id string, change func() error) error {
	return withTaskFileLock(id, syscall.LOCK_EX, change)
}

func withTaskLockContext(ctx context.Context, id string, change func() error) error {
	return withTaskFileLockContext(ctx, id, syscall.LOCK_EX, change)
}

// Native readers share the generation lock: they only read the runner record
// and transcript, updating their own Loader's parser. Retry/archive writers
// retain the exclusive lock, so a reader cannot mix two generations.
func withTaskReadLock(id string, read func() error) error {
	return withTaskFileLock(id, syscall.LOCK_SH, read)
}

func withTaskReadLockContext(ctx context.Context, id string, read func() error) error {
	return withTaskFileLockContext(ctx, id, syscall.LOCK_SH, read)
}

func withTaskFileLock(id string, mode int, action func() error) error {
	return withTaskFileLockContext(context.Background(), id, mode, action)
}

func withTaskFileLockContext(ctx context.Context, id string, mode int, action func() error) error {
	f, err := lockTaskFile(ctx, id, mode)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := action(); err != nil {
		return err
	}
	return ctx.Err()
}

func lockTaskFile(ctx context.Context, id string, mode int) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := TaskFile(id, "lock")
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := flockTask(ctx, f, mode); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Cancellable callers poll flock on their own descriptor. A wait scan
// shares one contention budget across all records, even without a timeout.
func flockTask(ctx context.Context, f *os.File, operation int) error {
	wait, polling := ctx.(taskWaitContext)
	if polling || ctx.Done() != nil {
		operation |= syscall.LOCK_NB
	}
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := syscall.Flock(int(f.Fd()), operation)
		if err == nil {
			return ctx.Err()
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		delay := 10 * time.Millisecond
		if polling {
			delay = min(delay, time.Until(wait.nextPoll))
			if delay <= 0 {
				return errWaitPoll
			}
		}
		if timer == nil {
			timer = time.NewTimer(delay)
		} else {
			timer.Reset(delay)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func updateTask(id string, change func(*TaskMeta) bool) (TaskMeta, error) {
	return updateTaskContext(context.Background(), id, change)
}

func updateTaskContext(ctx context.Context, id string, change func(*TaskMeta) bool) (TaskMeta, error) {
	var t TaskMeta
	err := withTaskLockContext(ctx, id, func() error {
		var err error
		t, err = ReadTask(id)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if change(&t) {
			t.Outcome = taskOutcome(t)
			return writeTask(t)
		}
		return nil
	})
	return t, err
}

func createTaskDir(nextID func() string) (string, string, error) {
	root, err := TasksDir()
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return "", "", err
	}
	for {
		id := nextID()
		dir, err := taskDir(id)
		if err != nil {
			return "", "", err
		}
		if err := os.Mkdir(dir, 0700); os.IsExist(err) {
			continue
		} else if err != nil {
			return "", "", err
		}
		return id, dir, nil
	}
}

// ListTasks returns every task, newest first.
func ListTasks() ([]TaskMeta, error) {
	tasks, _, err := scanTaskRecords(false, taskScanStrict)
	sortTasksNewest(tasks)
	return tasks, err
}

// ListTasksLenient is ListTasks for consumers that must keep working when one
// task directory is damaged (the notification poller). It returns every task
// it could read plus a joined error naming the broken records; a directory
// that cannot be listed at all is still a hard error.
func ListTasksLenient() ([]TaskMeta, error) {
	return listTasksLenient(false)
}

// ListTasksAfterDrain reuses the locked scan for scheduling. Only an empty
// queue leaves the snapshot safe to return. Otherwise read the resulting
// state after unlocking, keeping drain and listing errors separate.
func ListTasksAfterDrain() (tasks []TaskMeta, drainErr, listErr error) {
	caller, err := resolveDrainCaller()
	if err != nil {
		tasks, listErr = ListTasksLenient()
		return tasks, err, listErr
	}
	warmTaskUsage(context.Background(), caller)
	var queueEmpty bool
	var wakeTarget *TaskMeta
	drainErr = withQueueLock(func() error {
		snapshot, _, err := scanTaskRecords(false, taskScanStrict)
		if err != nil {
			if !caller.restricted {
				return wakeQueueLockedWithCaller(nil, err, caller)
			}
			wakeTarget = selectWakeTargetLocked(nil, err, caller)
			return err
		}
		for i := range snapshot {
			if snapshot[i].Status == TaskQueued && !snapshot[i].Ended() && caller.canDrainTask(snapshot[i]) {
				// Match ListTasks' input order for the scheduler's stable sort.
				sortTasksNewest(snapshot)
				held, _, err := drainTasksLockedWithCaller(context.Background(), snapshot, caller)
				if !caller.restricted {
					return wakeQueueLockedWithCaller(held, err, caller)
				}
				wakeTarget = selectWakeTargetLocked(held, err, caller)
				return err
			}
		}
		tasks, queueEmpty = snapshot, true
		return nil
	})
	if wakeTarget != nil {
		drainErr = errors.Join(drainErr, wakeQueueForRestrictedCaller(context.Background(), *wakeTarget, caller))
	}
	if queueEmpty {
		sortTasksNewest(tasks)
		return tasks, nil, nil
	}
	tasks, listErr = ListTasksLenient()
	return tasks, drainErr, listErr
}

// ListTasksReadOnlyUnordered is the saved metadata view for aggregations
// whose result is independent of the order of execution rows.
func ListTasksReadOnlyUnordered() ([]TaskMeta, error) {
	return joinTaskReadProblems(scanTaskRecords(true, taskScanLenient))
}

func listTasksLenient(readOnly bool) ([]TaskMeta, error) {
	return joinTaskReadProblems(listTaskRecords(readOnly))
}

func joinTaskReadProblems(tasks []TaskMeta, broken []taskReadProblem, err error) ([]TaskMeta, error) {
	if err != nil {
		return nil, err
	}
	var problems []error
	for _, problem := range broken {
		problems = append(problems, problem.err)
	}
	return tasks, errors.Join(problems...)
}

type taskReadProblem struct {
	id  string
	err error
}

// listTasksChecked keeps per-record failures separate from a directory read
// failure, so caller identification can refuse only a damaged caller record.
func listTasksChecked() ([]TaskMeta, []taskReadProblem, error) {
	return listTaskRecords(false)
}

func listTaskRecords(readOnly bool) ([]TaskMeta, []taskReadProblem, error) {
	tasks, problems, err := scanTaskRecords(readOnly, taskScanLenient)
	sortTasksNewest(tasks)
	return tasks, problems, err
}

func sortTasksNewest(tasks []TaskMeta) {
	sort.Slice(tasks, func(i, j int) bool {
		a, b := &tasks[i], &tasks[j]
		return CompareTaskRounds(a.Created, a.ID, b.Created, b.ID) > 0
	})
}

type taskScanMode uint8

const (
	taskScanLenient taskScanMode = iota
	taskScanStrict
)

func scanTaskRecords(readOnly bool, mode taskScanMode) ([]TaskMeta, []taskReadProblem, error) {
	dir, err := TasksDir()
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		taskListedCache.forget(nil)
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	taskListedCache.grow(len(entries))
	seen := make(map[string]bool, len(entries))
	var tasks []TaskMeta
	var problems []taskReadProblem
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name(), "meta.json")
		t, err := taskCachedMeta(path, readOnly, seen)
		if errors.Is(err, os.ErrNotExist) {
			continue // directory prepared before atomic metadata publication
		}
		if err != nil {
			if mode != taskScanLenient {
				return nil, nil, fmt.Errorf("read task %s: %w", e.Name(), err)
			}
			problems = append(problems, taskReadProblem{e.Name(), fmt.Errorf("任务 %s（%s）：%w", e.Name(), path, err)})
			continue
		}
		if tasks == nil {
			tasks = make([]TaskMeta, 0, len(entries))
		}
		tasks = append(tasks, t)
	}
	taskListedCache.forget(seen)
	return tasks, problems, nil
}

// scanTaskRecordsQueued scans leniently for a runnable queued task without
// cloning every cached record. It shares taskListedCache and stamp rules so a
// second pass over unchanged records performs no disk reads or JSON decoding.
func scanTaskRecordsQueued() (bool, error) {
	dir, err := TasksDir()
	if err != nil {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		taskListedCache.forget(nil)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	taskListedCache.grow(len(entries))
	seen := make(map[string]bool, len(entries))
	queued := false
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		path := filepath.Join(dir, e.Name(), "meta.json")
		t, err := taskCachedMetaQueued(path, seen)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			continue
		}
		if t.Status == TaskQueued && !t.Ended() && t.BlockedReason == "" {
			queued = true
		}
	}
	taskListedCache.forget(seen)
	return queued, nil
}

// errNoProfile reports that cli matches no profile in the current list. It is
// distinct from an ambiguity error, which a detection pass cannot resolve.
var errNoProfile = errors.New("no such profile")

// matchProfile matches cli to a profile by exact name, a unique
// case-insensitive name, or a unique command. Bare commands prefer files
// when a login-shell alias also exists. It never runs detection.
func matchProfile(cli string, profiles []model.Profile) (model.Profile, error) {
	for _, p := range profiles {
		if p.Name == cli {
			return p, nil
		}
	}
	var named []model.Profile
	for _, p := range profiles {
		if strings.EqualFold(p.Name, cli) {
			named = append(named, p)
		}
	}
	if len(named) == 1 {
		return named[0], nil
	}
	if len(named) > 1 {
		return model.Profile{}, fmt.Errorf("ambiguous profile %q; use its exact case-sensitive name", cli)
	}
	var matches, aliases []model.Profile
	for _, p := range profiles {
		if strings.EqualFold(p.Command, cli) || slices.ContainsFunc(p.Links, func(link string) bool { return strings.EqualFold(link, cli) }) {
			if p.Alias {
				aliases = append(aliases, p)
			} else {
				matches = append(matches, p)
			}
		}
	}
	if len(matches) == 0 {
		matches = aliases
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return model.Profile{}, fmt.Errorf("ambiguous CLI %q; select its exact profile name", cli)
	}
	return model.Profile{}, errNoProfile
}

// LookupProfile finds a profile without starting or waiting for a CLI
// detection pass. Request handlers that only render a list (GET /api/roles)
// use it so a page read never blocks on probing the user's PATH; a CLI
// installed since the last detection appears after the background refresh,
// exactly like GET /api/agents/profiles.
func LookupProfile(cli string) (model.Profile, bool) {
	profiles, err := Profiles()
	if err != nil {
		return model.Profile{}, false
	}
	return MatchProfile(cli, profiles)
}

// MatchProfile resolves cli against a profile list the caller already loaded.
// It has the same name/command matching as LookupProfile but never reloads the
// catalog, so a caller that needs many tiers can keep one catalog read and its
// error instead of folding a config failure into "profile missing".
func MatchProfile(cli string, profiles []model.Profile) (model.Profile, bool) {
	p, err := matchProfile(cli, profiles)
	return p, err == nil
}

// LaunchProfiles waits for initial discovery before selecting a command.
// List requests use Profiles so they never wait on a shell or CLI probe.
func LaunchProfiles(ctx context.Context) ([]model.Profile, error) {
	profiles, _, err := taskProfiles(ctx, false)
	return profiles, err
}

// On a cold path even a fully named profile can resolve to the wrong file.
// Return whether we waited so a miss doesn't trigger the same scan twice.
func taskProfiles(ctx context.Context, waitForShell bool) ([]model.Profile, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	configured, err := configuredProfiles()
	if err != nil {
		return nil, false, err
	}
	snap := detectCLIs(false, configured)
	if snap.pending == nil || !snap.cold && !waitForShell {
		list, err := catalog(configured, snap.clis)
		if err == nil || snap.pending == nil {
			return ProfilesFromCatalog(list), false, err
		}
	}
	if err := waitCLIPass(ctx, snap.pending); err != nil {
		return nil, false, err
	}
	list, err := catalog(configured, cachedDetectedCLIs(configured))
	return ProfilesFromCatalog(list), true, err
}

// TaskProfile finds a launch profile by name or command. A missing name
// or unconfirmed shell entry waits for one detection pass. Request paths
// that just render a list use LookupProfile instead.
func TaskProfile(cli string) (model.Profile, error) {
	profiles, fresh, err := taskProfiles(context.Background(), false)
	if err != nil {
		return model.Profile{}, err
	}
	p, err := matchProfile(cli, profiles)
	if !fresh && (errors.Is(err, errNoProfile) || p.Alias && !Available(p)) {
		DetectCLIsNow()
		if profiles, err = Profiles(); err != nil {
			return model.Profile{}, err
		}
		p, err = matchProfile(cli, profiles)
	}
	if !errors.Is(err, errNoProfile) {
		return p, err
	}
	var names []string
	for _, p := range profiles {
		names = append(names, p.Command)
	}
	return model.Profile{}, apierr.Wrap(fmt.Errorf("unknown CLI %q; use one of %s", cli, strings.Join(names, ", ")),
		"unknown_cli", "没有叫「"+cli+"」的 CLI 配置（可能已卸载或改名），可用："+strings.Join(names, "、"))
}

// TaskSpec describes a task to start.
type TaskSpec struct {
	CLI      string // profile name or command; empty takes the role's
	Role     string
	Tier     string // selects a configured model tier; role still supplies autonomy
	TierMeta string // resolved/inherited tier ID persisted on TaskMeta
	TierRank int    // resolved/inherited tier rank (1=frontier, 2=engineering, 3=fast)
	Model    string // explicit native --model / -m, retained for continuations
	Autonomy string // empty takes the role's, else full
	Name     string
	Workdir  string
	Prompt   string
	// Worktree asks for a new Argo-managed worktree on this branch. Base is
	// the ref it starts from (default: the repository's current branch).
	Worktree string
	Base     string
	// Sparse (--sparse, with Worktree) makes the new checkout partial: the
	// name of one of the repository's saved presets, or a comma-separated
	// list of repository-relative directories. Empty: a full checkout.
	Sparse string
	// BaseCommit pins the commit Worktree starts from instead of resolving Base
	// again (a race resolves --base once for all its members).
	BaseCommit string
	// ReuseWorktree continues a task's existing worktree (send / --again)
	// instead of creating another one.
	ReuseWorktree *TaskWorktree
	// SkipWorktreeSetup starts the task even when a new worktree's configured
	// initialisation failed. It never skips a still-running initialisation.
	SkipWorktreeSetup bool
	// AdoptWorktree records the existing linked worktree Workdir as the
	// task's worktree (UT-04): Base is its base ref, nothing is created.
	AdoptWorktree bool
	// Handoff (--again only) gives the new CLI a handoff of the family's
	// work so far instead of the original prompt (UT-11).
	Handoff bool
	// ForceShared starts a writer although a live interactive Argo Agent
	// works in the same checkout (UT-04); writers among tasks stay exclusive.
	ForceShared bool
	// With lists shared-rule files prepended to the prompt in order.
	With []string
	// WithMeta records already-prepared rule files (used by --again, whose
	// prompt already contains them).
	WithMeta         []TaskWithFile
	ContextFiles     []string
	ContextFilesMeta []TaskContextFile
	ReviewTask       string
	ReviewTargetMeta *TaskReviewTarget
	// After lists prerequisite execution ids.
	After []string
	// Race marks the task as a member of a same-task race (v1.36).
	Race        *TaskRace
	Run         string // the team it joins; CLI launches default to LOOM_RUN_ID
	WorkspaceID string // explicit workspace of a page dispatch
	Team        string // a named group for tasks without a leader run (UT-01)
	// Priority is "high", "normal" or "" (the role's, else normal).
	Priority string
	// Origin marks a non-user launcher (TaskOriginSchedule). It is copied to
	// the task record and never inferred from the name.
	Origin string
	Prev   string
	Again  string
	// AddDirs are absolute, existing directories passed to a Claude CLI as
	// --add-dir.
	AddDirs []string
	// AutoLimit is the --auto-continue budget (0–maxAutoContinue); AutoLeft
	// what this execution may still spend. AutoRound, AutoReason and
	// NotBefore describe an automatic continuation (autocontinue.go).
	AutoLimit  int
	AutoLeft   int
	AutoRound  int
	AutoReason string
	NotBefore  *time.Time
	// SessionID with Resume continues that native session (loomd task send).
	SessionID  string
	Resume     bool
	TaskID     string
	NativeHome string
	HomeSource string
	InReplyTo  string

	// Check is the Argo check (--check); nil takes the repository's or the
	// role's default (resolveTaskCheck).
	Check *TaskCheckSpec
}

// checkTaskProfile is what a profile must satisfy before it can run a
// background task at the given autonomy.
func checkTaskProfile(p model.Profile, cwd, autonomy string) error {
	if p.Engine != "claude" && p.Engine != "codex" {
		return fmt.Errorf("%s (engine %s) cannot run background tasks; use a Claude or Codex CLI", p.Name, p.Engine)
	}
	if !p.Alias {
		if _, err := Executable(p); err != nil {
			return err
		}
	}
	if err := ValidateWrapperAutonomy(p, cwd, autonomy, nil); err != nil {
		return err
	}
	if err := validateTaskProfile(p, autonomy); err != nil {
		return err
	}
	return CheckReadonlyLaunch(model.Manifest{Profile: p, CWD: cwd, Autonomy: autonomy})
}

// StartTaskSpec records a task and starts its runner in the background,
// detached from the caller's terminal and process group.
func StartTaskSpec(spec TaskSpec, executable string) (TaskMeta, error) {
	return startTaskSpec(spec, executable, nil)
}

// Abs and Join clean away "link/.." before following the link. Resolve the
// directory the worker would enter, including for a relative -w.
func resolveTaskWorkdir(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = cwd + string(filepath.Separator) + dir
	}
	return filepath.EvalSymlinks(dir)
}

// Ordinary and adopted workdirs store physical paths. Resolving both sides
// would follow a replacement symlink. A managed worktree can have an alias
// in its configured root.
func (t TaskMeta) MatchesWorkdir(dir string) bool {
	if t.Worktree != nil && !t.Worktree.Adopted {
		return SameSessionDir(t.Workdir, dir)
	}
	real, err := filepath.EvalSymlinks(dir)
	return err == nil && real == cleanCLIPath(t.Workdir)
}

// Only send/answer supplies an original execution for review-note delivery.
func startTaskSpec(spec TaskSpec, executable string, send *TaskMeta) (ret TaskMeta, retErr error) {
	// Refuse a forbidden caller before creating worktrees or other launch
	// resources. Recheck under the queue lock before recording the task.
	callers, err := ListTasks()
	if err != nil {
		return TaskMeta{}, err
	}
	parent := TaskMeta{Run: spec.Run, Team: spec.Team, WorkspaceID: spec.WorkspaceID}
	if err := recordTaskSpecParent(&parent, callers, spec); err != nil {
		return TaskMeta{}, err
	}
	reviewTarget := spec.ReviewTargetMeta
	if spec.ReviewTask != "" {
		reviewTarget, err = prepareBlindReviewTask(&spec, callers)
		if err != nil {
			return TaskMeta{}, err
		}
	}
	spec, err = resolveTaskTier(spec)
	if err != nil {
		return TaskMeta{}, err
	}
	if spec.TierRank == 0 && spec.Model != "" {
		spec.TierRank = initialModelTier(spec.Model).Rank
	}
	var role Role
	if spec.Role != "" && !spec.Resume {
		var err error
		role, err = FindRole(spec.Role)
		if err != nil {
			return TaskMeta{}, err
		}
		spec.Role = role.Name
		if spec.CLI == "" {
			spec.CLI = role.CLI
		}
		if spec.Autonomy == "" {
			spec.Autonomy = role.Autonomy
		}
		if spec.Priority == "" {
			spec.Priority = role.Priority
		}
	}
	if spec.CLI == "" {
		return TaskMeta{}, errors.New("--role, --cli or --tier is required")
	}
	if spec.Priority, err = normalPriority(spec.Priority); err != nil {
		return TaskMeta{}, &control.Error{Msg: "--priority: " + err.Error(), Code: control.CodeUsage}
	}
	var cap callerCap
	if spec.Autonomy, cap, err = capTaskAutonomyWithCap(spec.Autonomy); err != nil {
		return TaskMeta{}, err
	}
	if err := checkCallerExplicitCheck(cap, spec.Check, spec.Race); err != nil {
		return TaskMeta{}, err
	}
	if spec.Worktree != "" {
		if err := checkCallerWorktreeCreate(cap, false); err != nil {
			return TaskMeta{}, err
		}
	}
	if spec.Autonomy == "" {
		spec.Autonomy = AutonomyFull
	}
	if !ValidAutonomy(spec.Autonomy) {
		return TaskMeta{}, fmt.Errorf("unknown autonomy %q (full, workspace-shell, workspace, readonly)", spec.Autonomy)
	}
	p, err := TaskProfile(spec.CLI)
	if err != nil {
		return TaskMeta{}, err
	}
	p, err = taskModelProfile(p, spec.Model)
	if err != nil {
		return TaskMeta{}, err
	}
	addDirs, err := checkAddDirs(p, spec.AddDirs)
	if err != nil {
		return TaskMeta{}, err
	}
	if err := checkAutoContinue(spec.AutoLimit); err != nil {
		return TaskMeta{}, err
	}
	if err := CheckTaskTeam(spec.Team); err != nil {
		return TaskMeta{}, err
	}
	// A manual continuation can also carry the pending review as its prompt.
	if send == nil && strings.TrimSpace(spec.Prompt) == "" {
		return TaskMeta{}, errors.New("the task needs a prompt")
	}
	if len(spec.WithMeta) == 0 && len(spec.With) > 0 {
		var err error
		if spec.Prompt, spec.WithMeta, err = prependSharedRules(spec.Prompt, spec.With); err != nil {
			return TaskMeta{}, err
		}
	}
	var stagedContexts []stagedContextFile
	if len(spec.ContextFilesMeta) == 0 && len(spec.ContextFiles) > 0 {
		var err error
		if stagedContexts, err = loadContextFiles(spec.ContextFiles); err != nil {
			return TaskMeta{}, err
		}
	}
	workdir, err := resolveTaskWorkdir(spec.Workdir)
	if err != nil {
		return TaskMeta{}, fmt.Errorf("task workdir: %w", err)
	}
	// Ordinary tasks store a physical -w. Reject a new symlink there on
	// continuation, while allowing --again to select a different -w.
	if spec.ReuseWorktree == nil && workdir != spec.Workdir {
		from := firstNonEmpty(spec.Prev, spec.Again)
		if from != "" && slices.ContainsFunc(callers, func(t TaskMeta) bool {
			return t.ID == from && t.Workdir == spec.Workdir
		}) {
			return TaskMeta{}, fmt.Errorf("任务的工作目录已变化：%s", spec.Workdir)
		}
	}
	if spec.Worktree != "" && spec.ReuseWorktree != nil {
		return TaskMeta{}, errors.New("--worktree 不能和复用已有工作树同时使用")
	}
	if spec.AdoptWorktree && (spec.Worktree != "" || spec.ReuseWorktree != nil) {
		return TaskMeta{}, errors.New("--adopt-worktree 不能和 --worktree 或复用已有工作树同时使用")
	}
	if spec.Worktree == "" && !spec.AdoptWorktree && spec.Base != "" {
		return TaskMeta{}, errors.New("--base 只能和 --worktree 或 --adopt-worktree 一起使用")
	}
	if spec.Sparse != "" && spec.Worktree == "" {
		return TaskMeta{}, errors.New("--sparse 只能和 --worktree 一起使用")
	}
	if spec.Worktree != "" && !spec.SkipWorktreeSetup {
		if err := checkCallerWorktreeInit(cap, workdir, false); err != nil {
			return TaskMeta{}, err
		}
	}
	drainCaller, err := resolveDrainCaller()
	if err != nil {
		return TaskMeta{}, err
	}
	limits, err := loadTaskLimitsForCaller(drainCaller)
	if err != nil {
		return TaskMeta{}, err
	}
	// Acquire deduplicated worktree locks in sorted key order before queue/task
	// locks so worktree creation/reuse/adopt (LOCK_EX) and plain tasks using
	// workdir or --add-dir (LOCK_SH) serialize cleanly with worktree removal
	// and merges without self-deadlock or multi-repo AB-BA deadlocks.
	mutatesWorktree := spec.Worktree != "" || spec.ReuseWorktree != nil || spec.AdoptWorktree
	lockModes := map[string]int{}
	addWorktreeLock := func(dir string, mode int) {
		if dir == "" {
			return
		}
		key := WorktreeMutationLockKey(dir)
		if cur, ok := lockModes[key]; !ok || mode == syscall.LOCK_EX && cur != syscall.LOCK_EX {
			lockModes[key] = mode
		}
	}
	if mutatesWorktree {
		addWorktreeLock(workdir, syscall.LOCK_EX)
		if spec.ReuseWorktree != nil {
			addWorktreeLock(spec.ReuseWorktree.Repo, syscall.LOCK_EX)
			addWorktreeLock(spec.ReuseWorktree.Path, syscall.LOCK_EX)
		}
	} else {
		addWorktreeLock(workdir, syscall.LOCK_SH)
	}
	for _, dir := range addDirs {
		addWorktreeLock(dir, syscall.LOCK_SH)
	}
	unlockWorktrees, err := lockWorktreeTargets(context.Background(), lockModes)
	if err != nil {
		return TaskMeta{}, err
	}
	defer unlockWorktrees()
	var worktree *TaskWorktree
	createdWorktree := false
	if mutatesWorktree {
		defer func() {
			if retErr != nil && createdWorktree {
				if rbErr := rollbackTaskWorktreeLocked(worktree); rbErr != nil {
					retErr = errors.Join(retErr, rbErr)
				}
			}
		}()
	}
	verifyLockedDir := func(label, dir string, checkKey bool) error {
		info, err := os.Stat(dir)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("%s: %s is not a directory", label, dir)
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		if real != dir {
			return fmt.Errorf("%s 目录已变化：%s", label, dir)
		}
		if checkKey {
			if _, ok := lockModes[WorktreeMutationLockKey(dir)]; !ok {
				return fmt.Errorf("%s 的工作树归属在启动期间发生变化，请重试：%s", label, dir)
			}
		}
		return nil
	}
	if spec.ReuseWorktree == nil {
		if err := verifyLockedDir("task workdir", workdir, true); err != nil {
			return TaskMeta{}, err
		}
	}
	for _, dir := range addDirs {
		if err := verifyLockedDir("--add-dir", dir, true); err != nil {
			return TaskMeta{}, err
		}
	}
	worktree = spec.ReuseWorktree
	var localFF *workspace.FastForward
	if spec.AdoptWorktree {
		if worktree, err = planAdoptedWorktree(workdir, spec.Base); err != nil {
			return TaskMeta{}, err
		}
	} else if spec.Worktree != "" {
		root, err := LoadTaskWorktreeRoot()
		if err != nil {
			return TaskMeta{}, err
		}
		// WF-FF: keep the repository's local default branch current before the
		// default base is resolved, so the new worktree starts from its new
		// tip. A pinned base (race members) already decided its commit, and an
		// explicit --base had its own fetch decision.
		if spec.Base == "" && spec.BaseCommit == "" {
			if top := gitx.Toplevel(workdir); top != "" {
				if realTop, rerr := filepath.EvalSymlinks(top); rerr == nil {
					if main, merr := mainWorktree(realTop); merr == nil && main == realTop {
						localFF = workspace.SyncLocalDefault(context.Background(), top)
					}
				}
			}
		}
		if worktree, err = planTaskWorktreeAtSparse(workdir, spec.Worktree, spec.Base, spec.BaseCommit, root, spec.Sparse); err != nil {
			return TaskMeta{}, err
		}
		workdir = worktree.Path
	} else if worktree != nil {
		if err := checkReusableWorktree(worktree); err != nil {
			return TaskMeta{}, err
		}
		workdir = worktree.Path
	}
	if err := checkTaskProfile(p, workdir, spec.Autonomy); err != nil {
		return TaskMeta{}, err
	}
	// A new worktree does not exist yet; its repository holds the default.
	checkRepo := workdir
	if worktree != nil {
		checkRepo = worktree.Repo
	}
	check, err := resolveTaskCheck(spec, role, checkRepo)
	if err != nil {
		return TaskMeta{}, err
	}
	writeRoot := ""
	if spec.Autonomy != AutonomyReadonly {
		if writeRoot, err = checkoutWriteRoot(workdir); err != nil {
			return TaskMeta{}, err
		}
	}
	nativeHome, homeSource, err := taskLaunchHome(p, spec.Resume, spec.NativeHome, spec.HomeSource)
	if err != nil {
		return TaskMeta{}, err
	}
	if spec.Worktree != "" {
		if err := createTaskWorktree(worktree); err != nil {
			return TaskMeta{}, err
		}
		createdWorktree = true
		// The Agent must not start in a checkout whose initialisation failed.
		// LD tasks wait here; web-launched Agents are gated by the server.
		if err := prepareTaskWorktree(worktree, spec.SkipWorktreeSetup); err != nil {
			return TaskMeta{}, err
		}
	}
	// The scope probe (systemd-run calls, once per process) before the start
	// clock: it is the host's, not this task's startup (StartTimeout).
	scopeProbeForCaller(drainCaller)
	now := time.Now().UTC()
	var review *reviewDelivery
	if send != nil {
		// Reuse the caller snapshot. A newer round appearing before
		// publication will be rejected by the successor check below.
		review, err = pendingReviewNotes(*send, callers)
		if err != nil {
			return TaskMeta{}, err
		}
		if review != nil {
			now = review.created
			spec.Prompt = review.prefix + spec.Prompt
		}
		if strings.TrimSpace(spec.Prompt) == "" {
			return TaskMeta{}, errors.New("the task needs a prompt")
		}
	}
	t := TaskMeta{
		Name:        model.Clip(model.OneLine(firstNonEmpty(spec.Name, promptTitle(spec.Prompt))), 40),
		CLI:         p.Command,
		Engine:      p.Engine,
		Role:        spec.Role,
		Model:       spec.Model,
		Tier:        spec.TierMeta,
		TierRank:    spec.TierRank,
		Autonomy:    spec.Autonomy,
		Run:         spec.Run,
		WorkspaceID: spec.WorkspaceID,
		Team:        spec.Team,
		Priority:    spec.Priority,
		Origin:      spec.Origin,
		SessionID:   spec.SessionID,
		Resume:      spec.Resume,
		Prev:        spec.Prev,
		Again:       spec.Again,
		Workdir:     workdir,
		Worktree:    worktree,
		FastForward: localFF,
		With:         spec.WithMeta,
		ContextFiles: spec.ContextFilesMeta,
		ReviewTarget: reviewTarget,
		After:        spec.After,
		AddDirs:     addDirs,
		AutoLimit:   spec.AutoLimit, AutoContinue: spec.AutoLeft, AutoRound: spec.AutoRound, AutoReason: spec.AutoReason, NotBefore: spec.NotBefore,
		Race:       spec.Race,
		CheckSpec:  check,
		Status:     TaskStarting,
		Created:    now,
		Executable: executable,
		Profile:    p.Name, ProfileAlias: &p.Alias, NamedAlias: p.NamedAlias,
		NativeHome: nativeHome, HomeSource: homeSource, WriteRoot: writeRoot, TaskID: spec.TaskID,
		ProtocolVersion: TaskProtocolVersion, Coordination: &TaskCoordination{Messages: []TaskMessage{}}, InReplyTo: spec.InReplyTo,
	}
	// A page dispatch without a team must not inherit the daemon's run.
	if t.Run == "" && t.WorkspaceID == "" {
		t.Run = os.Getenv("LOOM_RUN_ID")
	}
	t.ForceShared = spec.ForceShared
	if p.Engine == "claude" && t.SessionID == "" {
		t.SessionID = store.UUID()
	}
	if len(t.After) == 0 {
		warmTaskUsageForAdmission(context.Background(), drainCaller)
	}
	var autoContinueOrig *TaskMeta
	err = withQueueLock(func() error {
		// Re-verify plain workdir and --add-dir directories inside withQueueLock
		// so a task that waited behind a winning RemoveTaskWorktree never
		// persists a record targeting a deleted checkout.
		if spec.Worktree == "" && spec.ReuseWorktree == nil {
			if err := verifyLockedDir("task workdir", workdir, false); err != nil {
				return err
			}
		}
		for _, dir := range addDirs {
			if err := verifyLockedDir("--add-dir", dir, false); err != nil {
				return err
			}
		}
		tasks, err := ListTasks()
		if err != nil {
			return err
		}
		for i := range tasks {
			if !tasks[i].Ended() && tasks[i].Status != TaskQueued {
				fresh, err := RefreshTask(tasks[i].ID)
				if err != nil {
					var incomplete taskCleanupIncompleteError
					if !errors.As(err, &incomplete) || fresh.Ended() {
						return err
					}
				}
				tasks[i] = fresh
			}
		}
		if err := recordTaskSpecParent(&t, tasks, spec); err != nil {
			return err
		}
		if err := checkTaskOwnership(tasks, t); err != nil {
			return err
		}
		// A scheduled round is the user's own standing order; it keeps
		// running beside their open Agents as before.
		if !spec.ForceShared && t.Origin != TaskOriginSchedule {
			if err := checkInteractiveWriters(t); err != nil {
				return err
			}
		}
		if err := validateTaskAfter(tasks, t); err != nil {
			return err
		}
		if spec.Prev != "" {
			orig, err := ReadTask(spec.Prev)
			if err != nil {
				return err
			}
			if !orig.Ended() {
				return fmt.Errorf("task %s is still %s; wait before sending", orig.ID, orig.Status)
			}
			if orig.ProtocolVersion != TaskProtocolVersion {
				return errors.New("historical task protocol is unsupported; original files are retained")
			}
			if !continuationIdentity(orig, t) {
				return errors.New("continuation identity/profile/autonomy changed; use the original execution configuration")
			}
			if t.AutoReason != "" {
				if !isAutomaticSuccessor(orig, t) || !orig.AutoPending || autoContinueReason(orig) != t.AutoReason || orig.AutoError == autoCancelled {
					return fmt.Errorf("task %s automatic continuation is no longer pending", orig.ID)
				}
				origCopy := orig
				autoContinueOrig = &origCopy
			}
			if q := pendingTaskQuestion(orig); q != nil {
				if spec.InReplyTo != q.ID {
					return fmt.Errorf("task needs answer to question %s", q.ID)
				}
			} else if spec.InReplyTo != "" {
				return errors.New("question does not belong to this execution")
			}
			for _, other := range tasks {
				if other.Prev == orig.ID {
					return fmt.Errorf("task %s already has successor %s; continue from that execution%s", orig.ID, other.ID, latestRoundHint(tasks, orig))
				}
			}
			// An --again round belongs to the family without being a Prev successor.
			if hint := latestRoundHint(tasks, orig); hint != "" {
				return fmt.Errorf("task %s is not the latest execution of its family%s", orig.ID, hint)
			}
		}
		if spec.Again != "" && cap.restricted() {
			orig, err := ReadTask(spec.Again)
			if err != nil {
				return err
			}
			if err := cap.checkTargetAutonomy("重跑任务", orig); err != nil {
				return err
			}
			for _, r := range familyRounds(tasks, FamilyID(orig)) {
				if err := cap.checkTargetAutonomy("重跑任务", r); err != nil {
					return err
				}
			}
		}
		// Serialize active --check exclusion inside withQueueLock before
		// creating the task directory: continuations refuse with
		// ErrCheckRunning (while superseding same-family queued checks only
		// after publish); new and adopted tasks overlapping an active or
		// queued check wait in the queue with QueueCheck (BG55-02).
		var superseded []string // queued checks this continuation cancels once sent (BG217-01)
		checkHoldID := ""
		if spec.ReuseWorktree != nil || spec.Prev != "" || spec.Again != "" {
			if superseded, err = checkWorktreeChecksIdleTasks(tasks, t, spec.TaskID); err != nil {
				return err
			}
			if err := supersededChecksQueued(superseded); err != nil {
				return err
			}
			if cap.restricted() && len(superseded) > 0 {
				action := "重跑任务"
				if spec.Again == "" {
					action = "续跑任务"
				}
				byID := make(map[string]TaskMeta, len(tasks))
				for _, item := range tasks {
					byID[item.ID] = item
				}
				for _, sid := range superseded {
					st, ok := byID[sid]
					if !ok {
						st, err = ReadTask(sid)
						if err != nil {
							return err
						}
					}
					if err := cap.checkTargetAutonomy(action, st); err != nil {
						return err
					}
				}
			}
		} else {
			checkHoldID = activeCheckForTask(tasks, t)
		}
		// Decide before the record exists: a load that cannot be read is an
		// error for the caller, not a failed task.
		admit := admission{limits: limits}
		if len(t.After) == 0 {
			if checkHoldID != "" {
				t.QueueReason, t.QueueMessage = QueueCheck, "等任务 "+checkHoldID+" 的 Argo 复核结束"
			} else if t.QueueReason, t.QueueMessage, err = admit.hold(context.Background(), activeTasks(tasks, time.Now()), t); err != nil {
				return err
			}
		}
		id, dir, err := createTaskDir(func() string {
			unique := store.NewID()
			return fmt.Sprintf("t%s-%s", now.Format("0102-150405"), unique[len(unique)-8:])
		})
		if err != nil {
			return err
		}
		persisted := false
		defer func() {
			if !persisted {
				_ = os.RemoveAll(dir)
				t.ID, t.TaskID = "", spec.TaskID
			}
		}()
		t.ID = id
		if t.TaskID == "" {
			t.TaskID = id
		}
		promptText := spec.Prompt
		if len(stagedContexts) > 0 {
			ctxMeta, cerr := writeContextSnapshots(dir, stagedContexts)
			if cerr != nil {
				return cerr
			}
			t.ContextFiles = ctxMeta
			promptText = prependContextFilePointers(promptText, ctxMeta)
		}
		if err := os.WriteFile(filepath.Join(dir, "prompt.md"), []byte(promptText), 0600); err != nil {
			return err
		}
		if len(t.After) > 0 || t.QueueReason != "" {
			t.Status = TaskQueued
			if err := writeTask(t); err != nil {
				return err
			}
			persisted = true
			cancelSupersededChecks(superseded)
			return nil
		}
		if err := writeTask(t); err != nil {
			return err
		}
		persisted = true
		if t, err = spawnTaskRunnerWithCaller(t, drainCaller); err != nil {
			return err
		}
		cancelSupersededChecks(superseded)
		admit.admitted()
		return nil
	})
	if err != nil {
		if t.ID != "" {
			if _, readErr := ReadTask(t.ID); readErr == nil {
				createdWorktree = false
				return t, failTask(t, err)
			}
		}
		return t, err
	}
	createdWorktree = false
	// A dependency-gated task is written as queued. Drain now so an already
	// satisfied chain starts without waiting for another command or a runner.
	if t.Status == TaskQueued {
		var drainErr error
		if autoContinueOrig != nil {
			drainErr = drainQueueAfterRunner(*autoContinueOrig)
		} else {
			drainErr = DrainQueue()
		}
		// Always report the latest persisted state after the drain: t itself may
		// have already transitioned to starting/running/failed/blocked before a
		// later task or waker step returned drainErr.
		if fresh, err := ReadTask(t.ID); err == nil {
			t = fresh
		}
		if drainErr != nil {
			return t, fmt.Errorf("已创建执行 %s，排队调度失败：%w", t.ID, drainErr)
		}
	}
	if review != nil {
		if err := review.markSent(t); err != nil {
			return t, fmt.Errorf("已创建执行 %s，审查意见已附至 %s，写入审查记录失败：%w", t.ID, review.carrier, err)
		}
	}
	return t, nil
}

// recordTaskSpecParent checks explicit selections against inherited identity.
// LOOM_RUN_ID is a process claim, not an explicit TaskSpec.Run selection: a
// resumed Lead's current run may legitimately continue an older team run.
func recordTaskSpecParent(next *TaskMeta, tasks []TaskMeta, spec TaskSpec) error {
	parent := *next
	if err := recordTaskParent(&parent, tasks, firstNonEmpty(spec.Prev, spec.Again)); err != nil {
		return err
	}
	if (spec.Run != "" || spec.WorkspaceID != "") && spec.Run != parent.Run {
		return &control.Error{Msg: fmt.Sprintf("--run %q conflicts with inherited run %q", spec.Run, parent.Run), Code: control.CodeUsage}
	}
	if spec.WorkspaceID != "" && spec.WorkspaceID != parent.WorkspaceID {
		return &control.Error{Msg: "任务所属工作区与发起请求不一致", Code: control.CodeUsage}
	}
	if spec.Team != "" && spec.Team != parent.Team {
		return &control.Error{Msg: fmt.Sprintf("--team %q conflicts with inherited team %q", spec.Team, parent.Team), Code: control.CodeUsage}
	}
	*next = parent
	return nil
}

// recordTaskParent uses launcher process identity, never a prompt, role, or
// LOOM_TASK_ID claim. A continuation keeps its original delegation even if
// another process starts this round. StartTaskSpec refreshes the task listing
// under the queue lock before recording it.
func recordTaskParent(next *TaskMeta, tasks []TaskMeta, continuation string) error {
	owners, err := taskProcessOwnersChecked(os.Getpid(), tasks)
	if err != nil {
		return err
	}
	if err := checkTaskDelegation(owners); err != nil {
		return err
	}
	var parent *TaskMeta
	lead := ""
	if len(owners) != 0 {
		first := &owners[0].task
		if len(owners) == 1 || owners[0].pid != owners[1].pid {
			parent = first
		} else {
			// An ambiguous parent must not let a claimed Run replace the
			// caller's recorded team. Its hierarchy remains unrecorded.
			for _, owner := range owners[1:] {
				if owner.task.Run != first.Run || owner.task.Team != first.Team || owner.task.WorkspaceID != first.WorkspaceID {
					return fmt.Errorf("ambiguous task caller team")
				}
			}
			next.Run, next.Team, next.WorkspaceID = first.Run, first.Team, first.WorkspaceID
		}
	} else {
		var err error
		lead, err = AgentRunFromPeer(os.Getpid())
		if err != nil {
			return err
		}
	}
	if continuation != "" {
		var orig *TaskMeta
		for i := range tasks {
			if tasks[i].ID == continuation {
				orig = &tasks[i]
				break
			}
		}
		if orig == nil {
			return fmt.Errorf("parent execution %s not found", continuation)
		}
		// Authorize this invocation before retaining the original round's
		// parent and level. A continuation does not change its ancestry, and a
		// delegated worker cannot continue an execution at or above its own
		// level (or an unlevelled execution), which would reset delegation depth
		// and bypass the L3 ceiling.
		var byID map[string]TaskMeta
		for _, owner := range owners {
			if err := taskRunMatches(*orig, owner.task.Run); err != nil {
				return err
			}
			if owner.task.Run == "" && orig.Run == "" && owner.task.Team != orig.Team {
				return fmt.Errorf("task %s belongs to team %q, not %q", orig.ID, orig.Team, owner.task.Team)
			}
			if owner.task.Level != nil && (orig.Level == nil || *orig.Level <= *owner.task.Level) {
				if orig.Level == nil {
					return fmt.Errorf("task %s is L%d: cannot continue unlevelled task %s (would bypass L3 delegation limit)", owner.task.ID, *owner.task.Level, orig.ID)
				}
				return fmt.Errorf("task %s is L%d: cannot continue L%d task %s (would bypass L3 delegation limit)", owner.task.ID, *owner.task.Level, *orig.Level, orig.ID)
			}
			if owner.task.ParentTaskID != nil {
				if byID == nil {
					byID = make(map[string]TaskMeta, len(tasks))
					for _, t := range tasks {
						byID[t.ID] = t
					}
				}
				if !isTaskInSubtree(*orig, owner.task.ID, FamilyID(owner.task), byID) {
					return fmt.Errorf("task %s is outside caller task %s's subtree", model.OneLine(orig.ID), model.OneLine(owner.task.ID))
				}
			}
		}
		if lead != "" {
			if err := taskRunMatches(*orig, lead); err != nil {
				return err
			}
		}
		// Removal can finish while a continuation waits for the repo lock.
		if orig.Worktree != nil && orig.Worktree.RemovedAt != nil {
			return fmt.Errorf("任务的工作树已删除：%s", orig.Worktree.Path)
		}
		next.ParentTaskID, next.Level = orig.ParentTaskID, orig.Level
		next.Run, next.Team, next.WorkspaceID = orig.Run, orig.Team, orig.WorkspaceID
		return nil
	}
	if parent != nil {
		next.ParentTaskID = &parent.ID
		next.Run, next.Team, next.WorkspaceID = parent.Run, parent.Team, parent.WorkspaceID
		if parent.Level != nil {
			level := *parent.Level + 1
			next.Level = &level
		}
	} else if lead != "" {
		parent, level := "", 1
		next.ParentTaskID, next.Level, next.Run = &parent, &level, lead
	}
	return nil
}

// runnerStartToken records the identity of the runner we just started. A
// runner that exits before the token can be read is a zombie; store a token
// no live process can match so a reused PID is never mistaken for it.
func runnerStartToken(pid int) string {
	if start := ProcessStart(pid); start != "" {
		return start
	}
	if processExited(pid) {
		return "exited"
	}
	return ""
}

// taskExecutable is the loomd binary that runs t's runner (and the queue
// waker): the one that recorded it, through the install link.
func taskExecutable(t TaskMeta) (string, error) {
	if t.Executable != "" {
		return install.ResolveRecordedPath(t.Executable)
	}
	// Records from before the executable was stored use the current build.
	executable, err := paths.Executable()
	if err != nil {
		return "", err
	}
	return install.StablePath(executable), nil
}

// CheckTaskTeam validates a --team name: one line, 1–40 characters, no
// slash. Empty means no team.
func CheckTaskTeam(name string) error {
	if name == "" {
		return nil
	}
	if model.OneLine(name) != name || strings.TrimSpace(name) != name || utf8.RuneCountInString(name) > 40 || strings.ContainsAny(name, `/\`) {
		return &control.Error{Msg: fmt.Sprintf("--team 名字 %q 不合法（一行、最多 40 个字符、不含斜杠、首尾无空白）", name), Code: control.CodeUsage}
	}
	return nil
}

// checkAddDirs validates --add-dir: only a Claude CLI has it, and every
// directory must be an existing absolute path. Errors are usage errors.
func checkAddDirs(p model.Profile, dirs []string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	usage := func(format string, args ...any) error {
		return &control.Error{Msg: fmt.Sprintf(format, args...), Code: control.CodeUsage}
	}
	if p.Engine != "claude" {
		return nil, usage("--add-dir 只支持 Claude 类 CLI；%s（engine %s）不支持", p.Name, p.Engine)
	}
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			return nil, usage("--add-dir 需要绝对路径：%s", dir)
		}
		info, err := os.Stat(dir)
		if err != nil {
			return nil, usage("--add-dir 目录不可用：%v", err)
		}
		if !info.IsDir() {
			return nil, usage("--add-dir 不是目录：%s", dir)
		}
		// Checkouts are compared as real paths; a symlink (or macOS's /tmp)
		// must not slip past the write-conflict check (TA-2).
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return nil, usage("--add-dir 目录不可用：%v", err)
		}
		out = append(out, real)
	}
	return out, nil
}

// spawnTaskRunner starts `loomd task _run <id>` detached and publishes its
// PID before the runner can acquire the task lock.
func spawnTaskRunner(t TaskMeta) (TaskMeta, error) {
	return spawnTaskRunnerWithCaller(t, drainCallerScope{})
}

func spawnTaskRunnerWithCaller(t TaskMeta, caller drainCallerScope) (TaskMeta, error) {
	err := withTaskLock(t.ID, func() error {
		cur, err := ReadTask(t.ID)
		if err != nil {
			return err
		}
		if cur.Ended() || cur.Status == TaskQueued {
			return nil
		}
		t, err = spawnTaskRunnerLockedWithCaller(cur, caller)
		return err
	})
	return t, err
}

func spawnTaskRunnerLocked(t TaskMeta) (TaskMeta, error) {
	return spawnTaskRunnerLockedWithCaller(t, drainCallerScope{})
}

func spawnTaskRunnerLockedWithCaller(t TaskMeta, caller drainCallerScope) (TaskMeta, error) {
	dir, err := taskDir(t.ID)
	if err != nil {
		return t, err
	}
	executable, err := taskExecutable(t)
	if err != nil {
		return t, err
	}
	executable, err = resolveExecutableForCaller(executable, caller)
	if err != nil {
		return t, err
	}
	log, err := os.OpenFile(filepath.Join(dir, "runner.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return t, err
	}
	defer log.Close()
	runner := exec.Command(executable, "task", "_run", t.ID)
	runner.Env = detachedTaskRunnerEnvForTarget(os.Environ(), caller, t)
	// Out of the caller's scope: a runner a worker's loomd started must not
	// count as that worker (D75). Resolve systemd-run without trusting caller PATH.
	inScopeForCaller(runner, runnerScopeUnit(t.ID), caller)
	runner.Dir = t.Workdir
	runner.Stdout, runner.Stderr = log, log
	runner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := runner.Start(); err != nil {
		return t, err
	}
	t.RunnerPID = runner.Process.Pid
	t.RunnerStart = runnerStartToken(t.RunnerPID)
	if err := writeTask(t); err != nil {
		killErr := runner.Process.Kill()
		return t, errors.Join(err, killErr, runner.Wait())
	}
	// A long-lived parent must reap its detached runners. When the CLI
	// exits first, init adopts the runner as before.
	go func() { _ = runner.Wait() }()
	return t, nil
}

// SendTask continues an ended task's native session with more instructions
// (loomd task send): a new task on the same CLI, role and directory, in the
// same team, chained to the original by Prev.
func SendTask(id, text, executable string) (TaskMeta, error) {
	return sendTask(id, text, "", executable, false)
}

// SendTaskWithRoundName is SendTask with an optional display name for only
// the new execution. force has SendTaskShared's semantics.
func SendTaskWithRoundName(id, text, roundName, executable string, force bool) (TaskMeta, error) {
	return sendTaskNamed(id, text, "", roundName, executable, force)
}

// SendTaskShared is SendTask with --force-shared: the continuation may run
// beside a live interactive Agent in the same checkout from now on.
func SendTaskShared(id, text, executable string) (TaskMeta, error) {
	return sendTask(id, text, "", executable, true)
}

func sendTask(id, text, question, executable string, force bool) (TaskMeta, error) {
	return sendTaskNamed(id, text, question, "", executable, force)
}

func sendTaskNamed(id, text, question, roundName, executable string, force bool) (TaskMeta, error) {
	orig, err := ReadTask(id)
	if err != nil {
		return TaskMeta{}, err
	}
	if !orig.Ended() {
		return TaskMeta{}, fmt.Errorf("task %s is still %s; wait for it to end before sending more", id, orig.Status)
	}
	if orig.SessionID == "" {
		return TaskMeta{}, fmt.Errorf("task %s has no native session to resume (it never started one); use --again", id)
	}
	p, err := orig.ResolveProfile()
	if err != nil {
		return TaskMeta{}, err
	}
	return startTaskSpec(TaskSpec{
		CLI: p.Name, Role: orig.Role, Model: orig.Model, TierMeta: orig.Tier, TierRank: orig.TierRank, Autonomy: orig.Autonomy, Name: firstNonEmpty(roundName, orig.Name), Workdir: orig.Workdir,
		Prompt: text, Run: orig.Run, Prev: orig.ID, SessionID: orig.SessionID, Resume: true, Origin: orig.Origin,
		TaskID: firstNonEmpty(orig.TaskID, orig.ID), NativeHome: orig.NativeHome, HomeSource: orig.HomeSource,
		ReuseWorktree: orig.Worktree, InReplyTo: question, AddDirs: orig.AddDirs,
		ContextFilesMeta: orig.ContextFiles, ReviewTargetMeta: orig.ReviewTarget,
		// A continuation the user or lead asks for renews the budget.
		AutoLimit: orig.AutoLimit, AutoLeft: orig.AutoLimit, Team: orig.Team, Check: orig.CheckSpec, Priority: firstNonEmpty(orig.Priority, "normal"),
		ForceShared: orig.ForceShared || force,
	}, executable, &orig)
}

// AgainTask dispatches an existing task's prompt once more, by default on
// the same role or CLI, in the same directory and team (--again).
func AgainTask(id string, spec TaskSpec, executable string) (TaskMeta, error) {
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return TaskMeta{}, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return TaskMeta{}, err
	}
	preOrig, err := ReadTaskReadOnly(id)
	if err != nil {
		return TaskMeta{}, err
	}
	if auth.scoped {
		if err := taskRunMatches(preOrig, auth.run); err != nil {
			return TaskMeta{}, err
		}
		if err := auth.authorizeRunWithTeam("task", preOrig.ID, preOrig.Run, preOrig.Team); err != nil {
			return TaskMeta{}, err
		}
		if auth.callerLevel != nil && *auth.callerLevel >= 3 {
			return TaskMeta{}, fmt.Errorf("task %s is L%d: L3 cannot start or continue tasks", auth.callerTaskID, *auth.callerLevel)
		}
		if auth.callerLevel != nil && (preOrig.Level == nil || *preOrig.Level <= *auth.callerLevel) {
			if preOrig.Level == nil {
				return TaskMeta{}, fmt.Errorf("task %s is L%d: cannot continue unlevelled task %s (would bypass L3 delegation limit)", auth.callerTaskID, *auth.callerLevel, preOrig.ID)
			}
			return TaskMeta{}, fmt.Errorf("task %s is L%d: cannot continue L%d task %s (would bypass L3 delegation limit)", auth.callerTaskID, *auth.callerLevel, *preOrig.Level, preOrig.ID)
		}
		if err := auth.authorizeSubtree(preOrig, nil); err != nil {
			return TaskMeta{}, err
		}
	}
	if cap.restricted() {
		if err := cap.checkTargetAutonomy("重跑任务", preOrig); err != nil {
			return TaskMeta{}, err
		}
		roTasks, err := ListTasksReadOnly()
		if err != nil {
			return TaskMeta{}, err
		}
		for _, r := range familyRounds(roTasks, FamilyID(preOrig)) {
			if err := cap.checkTargetAutonomy("重跑任务", r); err != nil {
				return TaskMeta{}, err
			}
		}
	}
	orig, err := ReadTask(id)
	if err != nil {
		return TaskMeta{}, err
	}
	if cap.restricted() {
		if err := cap.checkTargetAutonomy("重跑任务", orig); err != nil {
			return TaskMeta{}, err
		}
	}
	if !spec.Handoff {
		prompt, err := TaskFile(id, "prompt.md")
		if err != nil {
			return TaskMeta{}, err
		}
		b, err := os.ReadFile(prompt)
		if err != nil {
			return TaskMeta{}, err
		}
		spec.Prompt = string(b)
	}
	if spec.Role == "" && spec.CLI == "" && spec.Tier == "" {
		spec.Role, spec.CLI = orig.Role, orig.CLI
		if orig.Profile != "" {
			p, err := orig.ResolveProfile()
			if err != nil {
				return TaskMeta{}, err
			}
			spec.CLI = p.Name
		}
		if spec.Model == "" {
			spec.Model = orig.Model
			spec.TierMeta = orig.Tier
			spec.TierRank = orig.TierRank
		}
	}
	if spec.Autonomy == "" {
		spec.Autonomy = orig.Autonomy
		if spec.Role != "" {
			role, err := FindRole(spec.Role)
			if err != nil {
				return TaskMeta{}, err
			}
			spec.Autonomy = stricterAutonomy(spec.Autonomy, role.Autonomy)
		}
	}
	spec.TaskID = firstNonEmpty(orig.TaskID, orig.ID)
	spec.Name = firstNonEmpty(spec.Name, orig.Name)
	if spec.Workdir == "" {
		spec.Workdir = orig.Workdir
	}
	if len(spec.With) > 0 {
		return TaskMeta{}, errors.New("--again reuses the task's prompt, which already contains --with rules; do not pass --with again")
	}
	if len(spec.ContextFiles) > 0 {
		return TaskMeta{}, &control.Error{Msg: "--again 复用原任务的只读上下文快照指针，请勿再次传入 --context-file", Code: control.CodeUsage}
	}
	if spec.ReviewTask != "" {
		return TaskMeta{}, &control.Error{Msg: "--again 不能与 --review-task 同时使用", Code: control.CodeUsage}
	}
	spec.WithMeta = orig.With
	spec.ContextFilesMeta = orig.ContextFiles
	spec.ReviewTargetMeta = orig.ReviewTarget
	if len(spec.After) == 0 {
		spec.After = orig.After
	}
	if len(spec.AddDirs) == 0 {
		spec.AddDirs = orig.AddDirs
	}
	if spec.AutoLimit < 0 {
		spec.AutoLimit = orig.AutoLimit
	}
	if spec.Team == "" {
		spec.Team = orig.Team
	}
	if spec.Priority == "" {
		spec.Priority = firstNonEmpty(orig.Priority, "normal")
	}
	if spec.Check == nil {
		spec.Check = orig.CheckSpec
	}
	spec.AutoLeft = spec.AutoLimit
	// --again always reuses the same worktree. A different --worktree is an
	// explicit error instead of silently creating a second checkout.
	if orig.Worktree != nil {
		if spec.Worktree != "" && spec.Worktree != orig.Worktree.Branch {
			return TaskMeta{}, fmt.Errorf("任务已有工作树分支 %s；--again 复用同一个工作树，不能换成 %s", orig.Worktree.Branch, spec.Worktree)
		}
		spec.Worktree, spec.ReuseWorktree, spec.Workdir = "", orig.Worktree, orig.Worktree.Path
	}
	spec.Run, spec.Again = firstNonEmpty(spec.Run, orig.Run), orig.ID
	if spec.Handoff {
		if spec.Prompt, err = handoffPrompt(orig); err != nil {
			return TaskMeta{}, err
		}
	}
	spec.Origin = orig.Origin
	spec.ForceShared = spec.ForceShared || orig.ForceShared
	return StartTaskSpec(spec, executable)
}

// Codex can reject symlinked output directories. Resolve the existing parent
// and keep the filename that Codex will create.
func codexLastMessagePath(output string) (string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(output))
	if err != nil {
		return "", fmt.Errorf("resolve Codex output directory: %w", err)
	}
	return filepath.Join(dir, filepath.Base(output)), nil
}

// taskArgs are the CLI arguments of a headless task run.
func taskArgs(p model.Profile, t TaskMeta, output string) ([]string, error) {
	permission, err := AutonomyArgs(p.Engine, t.Autonomy, t.Resume)
	if err != nil {
		return nil, err
	}
	args := append([]string(nil), p.Args...)
	switch p.Engine {
	case "claude":
		args = append(args, "--print", "--output-format", "stream-json", "--verbose")
		args = append(args, permission...)
		args = append(args, fallbackArgs(p)...)
		for _, dir := range t.AddDirs {
			args = append(args, "--add-dir", dir)
		}
		args = appendClaudePrompt(args, portNote(t.Workdir))
		if t.Resume {
			args = append(args, "--resume", t.SessionID)
		} else {
			args = append(args, "--session-id", t.SessionID)
		}
	case "codex":
		args = append(args, "exec")
		if t.Resume {
			args = append(args, "resume")
		}
		args = append(args, "--json", "--skip-git-repo-check")
		args = append(args, permission...)
		if note := portNote(t.Workdir); note != "" && !codexOwnInstructions(args, taskCodexHome(t)) {
			args = append(args, "-c", "developer_instructions="+tomlString(note))
		}
		if !t.Resume {
			args = append(args, "-C", t.Workdir)
		}
		args = append(args, "-o", output)
		if t.Resume {
			args = append(args, t.SessionID)
		}
		args = append(args, "-")
	default:
		return nil, fmt.Errorf("unsupported engine %q", p.Engine)
	}
	return args, nil
}

// drainAfterRun is the runner's last DrainQueue; a variable so a test can
// slow it down.
var drainAfterRun = DrainQueue

// matchesCurrentRunner verifies that the recorded runner identity belongs to
// this exact live process (PID + kernel start token on Linux/Darwin), preventing
// unauthorized foreign callers or PID-reuse collisions from hijacking internal
// runner entrypoints (`task _run`, `task _check`, `task _mutate`).
func matchesCurrentRunner(pid int, start string) bool {
	if pid != os.Getpid() {
		return false
	}
	curStart := ProcessStart(os.Getpid())
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		return curStart != "" && start == curStart
	}
	if curStart != "" {
		return start == curStart
	}
	return start != "exited"
}

// RunTask is the runner: it runs the task's CLI headless with the prompt
// and the completion requirements on stdin and records how it ended.
func RunTask(id string) error {
	hostenv.Scrub()
	hostenv.ScrubDaemonHC()
	initial, err := ReadTask(id)
	if err != nil {
		return err
	}
	if initial.ProtocolVersion != TaskProtocolVersion {
		return errors.New("unsupported historical task protocol; original files are retained")
	}
	// Synchronize with spawnTaskRunnerLocked/claimAndSpawn (which hold
	// withTaskLock across runner.Start and writeTask) and reject unassigned
	// callers BEFORE acquiring runner.lock or registering defer drainAfterRun.
	// Release withTaskLock before acquiring taskRunnerLock to preserve the global
	// runner.lock -> meta.lock ordering.
	var verified TaskMeta
	if err := withTaskLock(id, func() error {
		cur, err := ReadTask(id)
		if err != nil {
			return err
		}
		if cur.ProtocolVersion != TaskProtocolVersion {
			return errors.New("unsupported historical task protocol; original files are retained")
		}
		if !matchesCurrentRunner(cur.RunnerPID, cur.RunnerStart) {
			return fmt.Errorf("task %s is not assigned to runner process %d", id, os.Getpid())
		}
		verified = cur
		return nil
	}); err != nil {
		return err
	}
	if verified.Ended() || verified.Status == TaskQueued {
		return nil
	}
	lock, err := taskRunnerLock(id)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer func() {
		// runner.log: a queue that cannot drain must not fail silently.
		var drainErr error
		if isRestrictedOrTeamTask(verified) {
			drainErr = drainQueueAfterRunner(verified)
		} else {
			drainErr = drainAfterRun()
		}
		if drainErr != nil {
			fmt.Fprintln(os.Stderr, "argo task: drain queue:", drainErr)
		}
	}()
	runnerMismatch := false
	ownerBusy := false
	t, err := updateTask(id, func(t *TaskMeta) bool {
		if t.ProtocolVersion != TaskProtocolVersion || !matchesCurrentRunner(t.RunnerPID, t.RunnerStart) {
			runnerMismatch = true
			return false
		}
		if t.Ended() || t.Status == TaskQueued {
			return false
		}
		if taskProcessOwnerAlive(*t) {
			ownerBusy = true
			return false
		}
		if t.StopRequested {
			t.cancelBeforeLaunch()
			return true
		}
		return false
	})
	if err != nil {
		return err
	}
	if runnerMismatch {
		return fmt.Errorf("task %s is not assigned to runner process %d", id, os.Getpid())
	}
	if ownerBusy {
		return fmt.Errorf("runner_busy: task %s still has a process owner", id)
	}
	if t.Ended() || t.Status == TaskQueued {
		return nil
	}
	for {
		t, err = runOwnedTaskAttempt(t, lock)
		// A retryable upstream failure comes back still pending with RetryAt
		// set; it never passes through "failed", so waiters keep waiting.
		if err != nil || t.Status != TaskStarting || t.RetryAt == nil {
			if err == nil {
				runTaskCheck(t)
				recordTaskGuard(t)
				autoContinueTask(t.ID)
			}
			return err
		}
		if err := waitTaskRetry(t.ID, time.Until(*t.RetryAt)); err != nil {
			return err
		}
		if t, err = ReadTask(id); err != nil || t.Ended() {
			return err
		}
	}
}

// runTaskAttempt runs the CLI once. t is the task as read before the run.
func runTaskAttempt(ctx context.Context, t TaskMeta) (TaskMeta, error) {
	p, err := recordedTaskProfile(t)
	if err != nil {
		return t, failTask(t, err)
	}
	// The current profile also supplies the launch kind for older records.
	t.ProfileAlias, t.NamedAlias = &p.Alias, p.NamedAlias
	// Only a declaration or native command needs a home before building
	// the environment. Other wrappers resolve it once, at launch below.
	if !taskPinsNativeHome(t) && (p.NativeHome != "" || IsNativeCommand(p)) {
		t.NativeHome, t.HomeSource, err = taskLaunchHome(p, t.Resume, t.NativeHome, t.HomeSource)
		if err != nil {
			return t, failTask(t, err)
		}
	}
	promptPath, err := TaskFile(t.ID, "prompt.md")
	if err != nil {
		return t, failTask(t, err)
	}
	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		return t, failTask(t, err)
	}
	role := Role{Name: t.Role}
	if t.Role != "" {
		if r, err := FindRole(t.Role); err == nil {
			role = r
		}
	}
	// input.md is the full text the worker received.
	inputPath, _ := TaskFile(t.ID, "input.md")
	contextPrompt := "文件引用（仅路径，不授予额外目录权限）：\n原始任务：" + promptPath + "\n完整本轮输入：" + inputPath + "\n\n" + string(prompt)
	if err := os.WriteFile(inputPath, []byte(TaskInput(role, t, contextPrompt)), 0600); err != nil {
		return t, failTask(t, err)
	}
	in, err := os.Open(inputPath)
	if err != nil {
		return t, failTask(t, err)
	}
	defer in.Close()
	output, _ := TaskFile(t.ID, "output.md")
	if err := prepareTaskRound(t); err != nil {
		return t, failTask(t, err)
	}
	if err := os.Remove(output); err != nil && !errors.Is(err, os.ErrNotExist) {
		return t, failTask(t, err)
	}
	if p.Engine == "codex" {
		output, err = codexLastMessagePath(output)
		if err != nil {
			return t, failTask(t, err)
		}
	}
	events, _ := TaskFile(t.ID, "events.jsonl")
	args, err := taskArgs(p, t, output)
	if err != nil {
		return t, failTask(t, err)
	}
	out, err := os.OpenFile(events, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return t, failTask(t, err)
	}
	defer out.Close()
	// stderr is kept for the shared retry classification; runner.log keeps the
	// previous behaviour of showing the CLI's stderr next to the runner's own.
	errPath, _ := TaskFile(t.ID, "stderr.log")
	errFile, err := os.OpenFile(errPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return t, failTask(t, err)
	}
	defer errFile.Close()
	var cmd *exec.Cmd
	if p.Alias {
		argv := LoginShellCommand(append([]string{p.Command}, args...), taskRecordedHomeEnvironment(nil, t)...)
		argv = headlessAliasCommand(argv, t.Workdir, usageHomeEnv(p.Engine))
		cmd = exec.Command(argv[0], argv[1:]...)
	} else {
		command, err := Executable(p)
		if err != nil {
			return t, failTask(t, err)
		}
		cmd = exec.Command(command, args...)
	}
	cmd.Dir = t.Workdir
	streamWriter := &taskStreamWriter{file: out, task: t}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, streamWriter, io.MultiWriter(os.Stderr, errFile)
	// The task is not a lead and is not observed by any workspace's hooks.
	cmd.Env = taskIdentityEnvironment(ChildEnvironment(os.Environ()), t)
	if env, err := ToolMemoryEnv(t.Engine); err != nil {
		fmt.Fprintf(errFile, "argo: 单条命令内存上限这次没有设置：%v\n", err)
	} else {
		cmd.Env = append(cmd.Env, env...)
	}
	if env := worktreesetup.EnvForDir(t.Workdir); len(env) > 0 {
		cmd.Env = append(cmd.Env, env...)
	}
	// RC files may select the alias by home. LoginShellCommand also
	// reapplies the declaration after any changes those files make.
	cmd.Env = taskRecordedHomeEnvironment(cmd.Env, t)
	cmd.Env = hostenv.StripTaskHC(cmd.Env, t.Autonomy == AutonomyFull)
	// Its own process group, so stopping the task also ends what a wrapper
	// script started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Its own systemd scope, which identifies the task to loomd even after
	// a process of it was adopted (D75).
	scope, scopeErr := inScope(cmd, taskScopeUnit(t.ID, fmt.Sprintf("r%d", t.Attempts)))
	scopePreexisting := false
	scopeChecked := false
	launch := func(env []string) error {
		cur, err := ReadTask(t.ID)
		if err != nil {
			return err
		}
		cur.NativeHome, cur.HomeSource, cur.ProfileAlias = t.NativeHome, t.HomeSource, t.ProfileAlias
		cur.NamedAlias = t.NamedAlias
		t = cur
		if t.Ended() {
			return nil
		}
		if t.Status == TaskQueued {
			return nil
		}
		if ctx.Err() != nil && !t.StopRequested {
			t.StopRequested = true
			finishLostTaskRunner(&t, context.Cause(ctx))
			return writeTask(t)
		}
		if t.StopRequested {
			t.cancelBeforeLaunch()
			return writeTask(t)
		}
		// A queue delay or retry backoff can outlive the checkout validated
		// at submission. Check again before each worker gets the directory.
		if err := checkReusableWorktree(t.Worktree); err != nil {
			return err
		}
		if !t.MatchesWorkdir(cmd.Dir) {
			return fmt.Errorf("任务的工作目录已变化：%s", t.Workdir)
		}
		// A directory can disappear or an inherited link can move while
		// preparing the attempt. Resolve the worker's actual environment
		// here. An alias supplies it only on the second call, after login.
		pinned := taskPinsNativeHome(t)
		if !pinned && env != nil {
			home, source, err := taskLaunchHome(p, t.Resume, t.NativeHome, t.HomeSource, env)
			if err != nil {
				return err
			}
			t.NativeHome, t.HomeSource = home, source
		} else if pinned && t.Resume {
			if err := checkTaskResumeHome(t.NativeHome, t.HomeSource, t.NativeHome, t.HomeSource); err != nil {
				return err
			}
		}
		// Re-verify session ownership right before starting the CLI (or letting
		// an alias login shell expand) so a session resumed externally or via
		// /resume during queue/retry backoff is never written by two CLIs at once.
		if env != nil {
			var skip func(int) bool
			if cmd.Process != nil {
				selfPID := cmd.Process.Pid
				skip = func(pid int) bool { return pid == selfPID }
			}
			if err := checkTaskSessionOwnershipExcept(t, skip); err != nil {
				return err
			}
		}
		if cmd.Process == nil {
			if !scopeChecked && scope != "" && scopeErr == "" {
				scopePreexisting = taskScopePreexists(scope)
				scopeChecked = true
			}
			// An alias starts just the login shell first.
			// startTaskAlias waits outside the lock, then comes back to
			// publish the launch after it has checked the actual home.
			if err := cmd.Start(); err != nil || p.Alias {
				return err
			}
		}
		started := time.Now().UTC()
		if t.Started == nil {
			t.Started = &started
		}
		t.Status, t.PID, t.RetryAt = TaskRunning, cmd.Process.Pid, nil
		t.setError("", "", "")
		t.Scope, t.ScopeError = scope, scopeErr
		t.ScopeOwned, t.ScopeInvocationID, t.CleanupWarning = false, "", ""
		if owned, invocation := taskScopeCreatedOwnershipPID(scope, scopeErr, scopePreexisting, cmd.Process != nil, t.PID); owned {
			t.ScopeOwned, t.ScopeInvocationID = true, invocation
		}
		t.ProcessStart = ProcessStart(t.PID)
		return writeTask(t)
	}
	if p.Alias {
		err = startTaskAlias(ctx, cmd, &t, launch)
	} else if t.SessionID != "" {
		// Global lock order: .queue.lock -> <id>/meta.lock (never reversed).
		err = withQueueLock(func() error { return withTaskLock(t.ID, func() error { return launch(cmd.Env) }) })
	} else {
		err = withTaskLock(t.ID, func() error { return launch(cmd.Env) })
	}
	if err != nil || t.Status != TaskRunning {
		if cmd.Process != nil {
			// No Wait has started: this owned child's PID itself reserves the
			// original group number until this signal returns. This proof is
			// local to launch and cannot be reconstructed from task metadata.
			killErr := signalTaskGroup(cmd.Process.Pid, syscall.SIGKILL)
			waitErr := waitTaskCleanup(startTaskProcessWait(cmd))
			var exit *exec.ExitError
			if p.Alias && errors.As(waitErr, &exit) {
				// A rejected login has no CLI exit status to report.
				waitErr = nil
			}
			t.Scope = scope
			// A failed launch never claims scope ownership: another process
			// may have created this same-name unit between the existence
			// check and Start, and its invocation must not be reaped.
			t.ScopeOwned, t.ScopeInvocationID = false, ""
			cleanupErr := errors.Join(killErr, waitErr, (&taskCleanup{}).checkScopeEmpty(context.Background(), t))
			if cleanupErr != nil || !p.Alias {
				return t, failTaskCleanup(t.ID, errors.Join(err, cleanupErr))
			}
		}
		if err != nil {
			return t, failTask(t, err)
		}
		return t, nil
	}
	if err := waitTaskProcessContext(ctx, t, cmd, taskStopGrace, planTaskRetry); err != nil {
		return t, err
	}
	return ReadTask(t.ID)
}

const maxTaskRetries = 3

var (
	// taskRetryBase is the first upstream-error backoff; tests shorten it.
	taskRetryBase = 5 * time.Second
	// taskRetryMax caps one backoff.
	taskRetryMax = time.Minute
)

// planTaskRetry turns a failed attempt into a scheduled retry when the shared
// classifier says the model service may recover and the budget allows. It runs
// under the task lock, before the failure would be recorded. A new Claude
// session id lets the retry start a fresh native session.
func planTaskRetry(t *TaskMeta) bool {
	if t.Autonomy != AutonomyReadonly || t.Attempts >= maxTaskRetries || !retryableTaskFailure(*t) {
		return false
	}
	if taskProtocolStop(*t) != "" {
		return false
	}
	if err := archiveTaskRound(*t); err != nil {
		t.Error += "; " + err.Error()
		return false
	}
	delay := taskRetryBase << t.Attempts
	if delay > taskRetryMax {
		delay = taskRetryMax
	}
	at := time.Now().UTC().Add(delay)
	clearWaitingLeases(t.ID)
	t.Attempts++
	t.Status, t.RetryAt = TaskStarting, &at
	t.setError(fmt.Sprintf("上游暂时不可用，%s 后第 %d 次重试", delay.Round(time.Second), t.Attempts), "", "")
	t.PID, t.Finished, t.ExitCode = 0, nil, nil
	t.Scope, t.ScopeError, t.ProcessStart, t.StopSignaled = "", "", "", nil
	t.ScopeOwned, t.ScopeInvocationID, t.CleanupWarning = false, "", ""
	t.StopKilled = nil
	t.Report, t.ReportError, t.Gateway = nil, "", false
	t.Crosscheck, t.EmptySearches = nil, 0
	if t.Coordination != nil {
		t.Coordination.Progress = nil
		t.Coordination.NativeComplete = false
	}
	if !t.Resume {
		t.SessionID = ""
		if t.Engine == "claude" {
			t.SessionID = store.UUID()
		}
	}
	return true
}

// retryableTaskFailure applies the shared API-error classifier to what the
// attempt reported as its error: stderr, Claude's printed answer (the API error
// text on failure), and Codex's error events. Codex's whole transcript is not
// scanned: tool output mentioning 429 or "overloaded" must not re-run the task.
func retryableTaskFailure(t TaskMeta) bool {
	var parts []string
	read := func(name string) string {
		path, err := TaskFile(t.ID, name)
		if err != nil {
			return ""
		}
		return string(readTaskTail(path, 256<<10))
	}
	parts = append(parts, read("stderr.log"))
	switch t.Engine {
	case "claude":
		// output.md preserves all assistant parts. Native API errors belong
		// to result.is_error and may follow a progress message there.
		for _, line := range strings.Split(read("events.jsonl"), "\n") {
			var ev struct {
				Type    string `json:"type"`
				IsError bool   `json:"is_error"`
				Result  string `json:"result"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && ev.Type == "result" && ev.IsError {
				parts = append(parts, ev.Result)
			}
		}
	case "codex":
		for _, line := range strings.Split(read("events.jsonl"), "\n") {
			var ev struct {
				Type    string `json:"type"`
				Message string `json:"message"`
				Error   struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal([]byte(line), &ev) == nil && (ev.Type == "error" || ev.Type == "turn.failed") {
				parts = append(parts, ev.Message, ev.Error.Message)
			}
		}
	}
	return retryableAPIError(strings.Join(parts, "\n"))
}

func readTaskTail(path string, max int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	offset := info.Size() - max
	if offset < 0 {
		offset = 0
	}
	b := make([]byte, info.Size()-offset)
	n, _ := f.ReadAt(b, offset)
	return b[:n]
}

// A stop before launch retires any queue or retry diagnostics.
func (t *TaskMeta) cancelBeforeLaunch() {
	t.StopRequested = true
	if t.Status == TaskQueued {
		t.PID, t.RunnerPID = 0, 0
		t.QueueReason, t.QueueMessage, t.BlockedReason = "", "", ""
	}
	finished := time.Now().UTC()
	t.Status, t.Finished, t.RetryAt = TaskCancelled, &finished, nil
	t.setError("", "", "")
}

// waitTaskRetry sleeps through the backoff, honoring a stop request.
func waitTaskRetry(id string, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	deadline := time.Now().Add(delay)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		t, err := ReadTask(id)
		if err != nil {
			return err
		}
		if t.Ended() {
			return nil
		}
		if t.StopRequested {
			_, err = updateTask(id, func(cur *TaskMeta) bool {
				if cur.Ended() {
					return false
				}
				cur.cancelBeforeLaunch()
				return true
			})
			return err
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		<-ticker.C
	}
}

func failTask(t TaskMeta, cause error) error {
	_, err := updateTask(t.ID, func(t *TaskMeta) bool {
		if t.Ended() {
			return false
		}
		t.recordFailure(cause)
		return true
	})
	return errors.Join(cause, err)
}

func (t *TaskMeta) recordFailure(cause error) {
	if t.StopRequested {
		t.cancelBeforeLaunch()
		return
	}
	finished := time.Now().UTC()
	t.Status, t.Finished, t.RetryAt = TaskFailed, &finished, nil
	var public apierr.Public
	if errors.As(cause, &public) {
		t.setError(cause.Error(), public.Summary(), public.Code())
	} else {
		t.setError(cause.Error(), "", "")
	}
}

// StopTaskOptions controls whether stopping a parent execution also cascades
// deepest-first to active descendants in its subtree.
type StopTaskOptions struct {
	KeepChildren bool
}

// StopTask requests cancellation of id and cascades deepest-first to active
// descendants in its subtree; the runner ends the group and records stopped.
func StopTask(id string) error {
	_, err := StopTaskWithOptions(id, StopTaskOptions{})
	return err
}

// StopTaskCascade stops id and all active descendants in its subtree, returning
// the ordered list of execution IDs requested to stop.
func StopTaskCascade(id string) ([]string, error) {
	return StopTaskWithOptions(id, StopTaskOptions{KeepChildren: false})
}

// StopTaskWithOptions stops id and, unless opts.KeepChildren is true, cascades
// deepest-first across active/settling descendants of id's family under the
// queue lock after atomically authorizing all targets.
func StopTaskWithOptions(id string, opts StopTaskOptions) ([]string, error) {
	cap, err := callerTaskCapReadOnly()
	if err != nil {
		return nil, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return nil, err
	}
	var preTarget TaskMeta
	if auth.scoped {
		preTarget, err = auth.authorizeTaskReadOnly(id)
		if err != nil {
			return nil, err
		}
	} else if cap.restricted() {
		preTarget, err = ReadTaskReadOnly(id)
		if err != nil {
			return nil, err
		}
	}
	if cap.restricted() {
		if err := cap.checkTargetAutonomy("停止任务", preTarget); err != nil {
			return nil, err
		}
	}
	// Creation and dispatch already take queue -> task. Take the same order,
	// and retain it while following a persisted automatic handoff or cascade.
	var stopped []string
	err = withQueueLock(func() error {
		visited := map[string]bool{}
		if !opts.KeepChildren {
			descendants, byID, derr := collectStopDescendants(id)
			if derr != nil {
				return derr
			}
			for _, d := range descendants {
				if err := auth.authorizeRun("task", d.ID, d.Run); err != nil {
					return err
				}
				if err := auth.authorizeSubtree(d, byID); err != nil {
					return err
				}
				if err := cap.checkTargetAutonomy("停止任务", d); err != nil {
					return err
				}
			}
			for _, d := range descendants {
				if err := stopTaskLockedVisited(d.ID, &auth, &cap, visited, &stopped); err != nil && !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
		return stopTaskLockedVisited(id, &auth, &cap, visited, &stopped)
	})
	return stopped, err
}

func collectStopDescendants(rootID string) ([]TaskMeta, map[string]TaskMeta, error) {
	tasks, _, err := scanTaskRecords(true, taskScanLenient)
	if err != nil || len(tasks) == 0 {
		return nil, nil, err
	}
	byID := make(map[string]TaskMeta, len(tasks))
	for _, t := range tasks {
		byID[t.ID] = t
	}
	root, ok := byID[rootID]
	if !ok {
		return nil, byID, nil
	}
	var teamRuns map[string]bool
	if root.Run != "" {
		if r, rerr := TeamRuns(root.Run); rerr == nil {
			teamRuns = r
		}
	}
	inSameTeam := func(t TaskMeta) bool {
		if root.Run == "" {
			return t.Run == "" && t.Team == root.Team
		}
		if teamRuns != nil {
			return teamRuns[t.Run]
		}
		return t.Run == root.Run
	}
	rootFam := FamilyID(root)
	dist := map[string]int{root.ID: 0}
	for _, t := range tasks {
		if inSameTeam(t) && FamilyID(t) == rootFam {
			dist[t.ID] = 0
		}
	}
	for pass := 0; pass < 8; pass++ {
		changed := false
		for _, t := range tasks {
			if _, seen := dist[t.ID]; seen || !inSameTeam(t) {
				continue
			}
			if t.ParentTaskID == nil || *t.ParentTaskID == "" {
				continue
			}
			if d, ok := dist[*t.ParentTaskID]; ok {
				dist[t.ID] = d + 1
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	type item struct {
		task TaskMeta
		dist int
	}
	var items []item
	for _, t := range tasks {
		d, ok := dist[t.ID]
		if !ok || d <= 0 {
			continue
		}
		if !t.Ended() || checkQueued(t.Check) || t.AutoPending {
			items = append(items, item{task: t, dist: d})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].dist != items[j].dist {
			return items[i].dist > items[j].dist // deepest leaves first
		}
		return items[i].task.ID < items[j].task.ID
	})
	out := make([]TaskMeta, len(items))
	for i, it := range items {
		out[i] = it.task
	}
	return out, byID, nil
}

// stopTask stops id from already-authorized internal paths (auto-continue race
// cleanup, race start rollback) without re-running caller team checks.
func stopTask(id string) error {
	return withQueueLock(func() error { return stopTaskLocked(id) })
}

func stopTaskLocked(id string) error {
	return stopTaskLockedWithAuth(id, nil, nil)
}

func stopTaskLockedWithAuth(id string, auth *taskTeamAuth, cap *callerCap) error {
	return stopTaskLockedVisited(id, auth, cap, map[string]bool{}, nil)
}

func stopTaskLockedVisited(id string, auth *taskTeamAuth, cap *callerCap, visited map[string]bool, stopped *[]string) error {
	if visited[id] {
		return nil
	}
	visited[id] = true
	var authErr error
	didMutate := false
	t, err := updateTask(id, func(t *TaskMeta) bool {
		if err := auth.authorizeRun("task", id, t.Run); err != nil {
			authErr = err
			return false
		}
		if err := auth.authorizeSubtree(*t, nil); err != nil {
			authErr = err
			return false
		}
		if err := cap.checkTargetAutonomy("停止任务", *t); err != nil {
			authErr = err
			return false
		}
		// The queue lock excludes dispatch. A queued task can release its
		// checkout now, without waiting for another drain.
		if t.Status == TaskQueued {
			t.cancelBeforeLaunch()
			didMutate = true
			return true
		}
		if t.Ended() {
			// Stopping an ended execution stops its automatic continuation
			// (UT-02): the pending one is never started, a started one stops.
			// A check still waiting for its slot is cancelled (BG192-01).
			changed := false
			if checkQueued(t.Check) {
				now := time.Now().UTC()
				t.Check.State, t.Check.Finished, t.Check.QueueMessage, t.Check.Error = checkCancelled, &now, "", "任务已停止，排队中的复核取消（没有运行）"
				changed = true
			}
			if t.AutoPending || t.AutoContinue > 0 || t.AutoNext != "" {
				changed = changed || t.AutoPending || t.AutoError != autoCancelled
				t.AutoPending, t.AutoError = false, autoCancelled
			}
			didMutate = changed
			return changed
		}
		if t.StopRequested {
			return false
		}
		t.StopRequested = true
		didMutate = true
		return true
	})
	if authErr != nil {
		return authErr
	}
	if err == nil && stopped != nil && (didMutate || !t.Ended() || t.StopRequested) {
		*stopped = append(*stopped, id)
	}
	if err != nil || !t.Ended() || t.Status == TaskCancelled {
		return err
	}
	next, err := automaticSuccessor(t)
	if err != nil || next.ID == "" {
		return err
	}
	if err := auth.authorizeRun("task", next.ID, next.Run); err != nil {
		return err
	}
	if err := auth.authorizeSubtree(next, nil); err != nil {
		return err
	}
	if err := cap.checkTargetAutonomy("停止任务", next); err != nil {
		return err
	}
	return stopTaskLockedVisited(next.ID, auth, cap, visited, stopped)
}

func signalTaskGroup(pid int, signal syscall.Signal) error {
	err := syscall.Kill(-pid, signal)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// retry, when set, may turn a failed exit into a scheduled retry under the
// same lock (v1.25 item 3); it returns true when it did.
func waitTaskProcess(launched TaskMeta, cmd *exec.Cmd, stopTimeout time.Duration, retry func(*TaskMeta) bool) error {
	return waitTaskProcessContext(context.Background(), launched, cmd, stopTimeout, retry)
}

func waitTaskProcessContext(ctx context.Context, launched TaskMeta, cmd *exec.Cmd, stopTimeout time.Duration, retry func(*TaskMeta) bool) error {
	// This caller exclusively owns the started, not-yet-waited command.
	// Establish the exited group anchor before allowing Cmd.Wait to reap it.
	cleanup, err := newTaskCleanup(launched, cmd)
	if err != nil {
		// The CLI is still our unreaped child, so its PID cannot be reused.
		// Abort this failed launch before starting its sole Wait.
		killErr := signalTaskGroup(cmd.Process.Pid, syscall.SIGKILL)
		return failTaskCleanup(launched.ID, errors.Join(err, killErr, waitTaskCleanup(startTaskProcessWait(cmd))))
	}
	return waitTaskProcessResult(launched, taskProcessResult{
		pid: cmd.Process.Pid, done: startTaskProcessWait(cmd), cleanup: cleanup,
		runnerContext: ctx,
		exitCode:      func() int { return cmd.ProcessState.ExitCode() },
	}, stopTimeout, retry)
}

func startTaskProcessWait(cmd *exec.Cmd) <-chan error {
	// Bound output pipes inherited by detached processes. Their membership in
	// the task scope does not establish exclusive ownership or permission to kill.
	cmd.WaitDelay = 2 * taskStopGrace
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if writer, ok := cmd.Stdout.(*taskStreamWriter); ok {
			err = errors.Join(err, writer.finish())
		}
		done <- err
	}()
	return done
}

// The process boundary is separate so lifecycle tests supply only data and
// channels, without launching workers or signalling any real process.
type taskProcessResult struct {
	pid           int
	done          <-chan error
	exitCode      func() int
	cleanup       *taskCleanup
	runnerContext context.Context
}

func waitTaskProcessResult(launched TaskMeta, process taskProcessResult, stopTimeout time.Duration, retry func(*TaskMeta) bool) error {
	// Keep the identity captured after Start even if the first lock/read fails.
	// Later task records supply lifecycle state, never a replacement signal target.
	id := launched.ID
	done := process.done
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	cleanup := process.cleanup
	if cleanup == nil {
		cleanup = &taskCleanup{}
	}
	var waitErr error
	exited := false
	ctx := process.runnerContext
	if ctx == nil {
		ctx = context.Background()
	}
	runnerDone := ctx.Done()
	lostRunner := false
	metaPath, _ := TaskFile(id, "meta.json")
	lastStamp := ""
	stopping := false
	var scopeFailure error
	for {
		workerExitedNow := false
		tickOnly := false
		select {
		case waitErr = <-done:
			done, exited = nil, true
			workerExitedNow = true
		case <-runnerDone:
			runnerDone = nil
		case <-ticker.C:
			tickOnly = true
		}
		if tickOnly && !exited && ctx.Err() == nil && !stopping && lastStamp != "" && metaPath != "" {
			if info, err := os.Stat(metaPath); err == nil && info.Mode().IsRegular() && taskFileStamp(info) == lastStamp {
				continue
			}
		}
		finished := false
		err := withTaskLock(id, func() error {
			lastStamp = ""
			beforeStamp := ""
			if metaPath != "" {
				if info, err := os.Stat(metaPath); err == nil && info.Mode().IsRegular() {
					beforeStamp = taskFileStamp(info)
				}
			}
			t, err := ReadTask(id)
			if err != nil {
				return err
			}
			if t.PID != process.pid {
				return fmt.Errorf("task %s worker PID changed from %d to %d", id, process.pid, t.PID)
			}
			if t.ID != launched.ID || t.PID != launched.PID || t.ProcessStart != launched.ProcessStart ||
				t.Attempts != launched.Attempts || t.Scope != launched.Scope ||
				t.ScopeOwned != launched.ScopeOwned || t.ScopeInvocationID != launched.ScopeInvocationID {
				return fmt.Errorf("task %s worker identity changed since launch", id)
			}
			if ctx.Err() != nil && !t.StopRequested {
				t.StopRequested, lostRunner = true, true
				if err := writeTask(t); err != nil {
					return err
				}
			}
			if t.StopRequested {
				stopping = true
				beforeTerm, beforeKill := t.StopSignaled, t.StopKilled
				complete, err := cleanup.advance(&t, time.Now, stopTimeout)
				if err != nil {
					return err
				}
				if t.StopSignaled != beforeTerm || t.StopKilled != beforeKill {
					if err := writeTask(t); err != nil {
						return err
					}
				}
				if !complete && workerExitedNow && cleanup.group != nil {
					empty, err := cleanup.group.Empty()
					if err != nil {
						return err
					}
					if empty {
						if err := cleanup.releaseEmptyGroup(t.PID); err != nil {
							return err
						}
						complete = true
					}
				}
				if !complete {
					return nil
				}
			}
			if !exited {
				if !stopping && ctx.Err() == nil && beforeStamp != "" && metaPath != "" {
					if info, err := os.Stat(metaPath); err == nil && info.Mode().IsRegular() && taskFileStamp(info) == beforeStamp {
						lastStamp = beforeStamp
					}
				}
				return nil
			}
			if err := cleanup.closeGroup(); err != nil {
				return err
			}
			scopeErr := cleanup.checkScopeEmpty(context.Background(), launched)
			if scopeErr != nil && !launched.ScopeOwned {
				scopeFailure = scopeErr
				return scopeErr
			}
			finished = true
			if t.Ended() {
				if scopeErr != nil {
					scopeFailure = scopeErr
					return scopeErr
				}
				return nil
			}
			at := time.Now().UTC()
			code := process.exitCode()
			t.Finished, t.ExitCode = &at, &code
			finishTask(&t, waitErr)
			if lostRunner {
				finishLostTaskRunner(&t, context.Cause(ctx))
			}
			if scopeErr != nil {
				// Only an exclusively created scope reaches this branch. Keep a
				// valid terminal report and record the residual scope as a warning
				// instead of overwriting reported_done/partial/blocked with failed.
				if !taskHasTerminalReport(t) {
					scopeFailure = scopeErr
					return scopeErr
				}
				t.CleanupWarning = scopeErr.Error()
				fmt.Fprintf(os.Stderr, "argo: task %s cleanup warning: %v\n", id, scopeErr)
			}
			if t.Status == TaskFailed && retry != nil && retry(&t) {
				return writeTask(t)
			}
			// Waiters keep waiting while the runner continues the session.
			t.AutoPending = autoContinueReason(t) != ""
			return writeTask(t)
		})
		if err != nil {
			var killErr error
			if !exited || cleanup.group != nil {
				// A failed ownership check stops signalling, including emergency
				// KILL. Other errors use the same live-identity fence as cancel.
				if !errors.Is(err, errTaskGroupUnverified) {
					_, killErr = cleanup.signalGroup(launched, syscall.SIGKILL)
				}
			}
			closeErr := cleanup.closeGroup()
			if !exited {
				waitErr = waitTaskCleanup(done)
			}
			if scopeFailure != nil {
				return failTaskCleanup(id, errors.Join(err, killErr, closeErr, waitErr))
			}
			return failTaskCleanup(id, errors.Join(err, killErr, closeErr, waitErr, cleanup.checkScopeEmpty(context.Background(), launched)))
		}
		if finished {
			return nil
		}
	}
}

func taskProcessAlive(pid int) bool {
	if pid <= 0 || errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		return false
	}
	// An orphaned CLI can remain a zombie until its new parent reaps it.
	// procid checks /proc on Linux and kern.proc.pid on Darwin.
	return !processExited(pid)
}

func taskStartupTime(t TaskMeta) time.Time {
	if t.Dispatched != nil {
		return *t.Dispatched
	}
	return t.Created
}

// Each attempt has its own grace period. PIDs alone can be reused.
func sameTaskOwner(a, b *TaskMeta) bool {
	return a.Attempts == b.Attempts &&
		a.RunnerPID == b.RunnerPID && a.RunnerStart == b.RunnerStart &&
		a.ProcessOwnerPID == b.ProcessOwnerPID && a.ProcessOwnerStart == b.ProcessOwnerStart &&
		a.PID == b.PID && a.ProcessStart == b.ProcessStart
}

// Share the first observation between short waits. The observation lives
// only in the on-disk record and expires on the next ordinary task write.
func taskMissingSince(ctx context.Context, observed TaskMeta) (time.Time, error) {
	var since time.Time
	err := withTaskLockContext(ctx, observed.ID, func() error {
		current, err := ReadTaskReadOnly(observed.ID)
		if err != nil || current.Ended() || !sameTaskOwner(&observed, &current) || taskOwnerAlive(current) {
			return err
		}
		if !current.missingSince.IsZero() {
			since = current.missingSince
			return nil
		}
		since = time.Now().UTC()
		return writeTaskWithObservation(current, since)
	})
	return since, err
}

// Recheck under the lock before converging a lost runner, leaving a short
// grace period for startup and the interval between Wait and the final write.
// A task still starting after StartTimeout is crashed even if its runner
// lives: the runner checks the state under the lock before it starts the CLI.
func reconcileTask(t TaskMeta, missingSince *time.Time) (TaskMeta, error) {
	return reconcileTaskContext(context.Background(), t, missingSince)
}

func reconcileTaskContext(ctx context.Context, t TaskMeta, missingSince *time.Time) (TaskMeta, error) {
	if err := ctx.Err(); err != nil {
		return t, err
	}
	if t.Ended() || t.Status == TaskQueued {
		*missingSince = time.Time{}
		return t, nil
	}
	// A stop remains a request while a runner can still claim startup.
	// Recheck ownership under the same lock used to publish the runner.
	settleStartup := func(t *TaskMeta) bool {
		return t.Status == TaskStarting && t.RetryAt == nil &&
			(time.Since(taskStartupTime(*t)) > StartTimeout ||
				t.StopRequested && t.RunnerPID == 0 && t.ProcessOwnerPID == 0 && t.PID == 0)
	}
	if settleStartup(&t) {
		return updateTaskContext(ctx, t.ID, func(t *TaskMeta) bool {
			if !settleStartup(t) {
				return false
			}
			if t.StopRequested {
				t.cancelBeforeLaunch()
				return true
			}
			finished := time.Now().UTC()
			t.Status, t.Finished = TaskCrashed, &finished
			t.setError(fmt.Sprintf("CLI 在 %d 秒内没有启动", int(StartTimeout.Seconds())), "", "cli_start_timeout")
			return true
		})
	}
	// A creator writes starting before it publishes the runner. Without
	// a stop, allow the whole startup window.
	if t.Status == TaskStarting && t.RunnerPID <= 0 && t.RetryAt == nil {
		*missingSince = time.Time{}
		return t, nil
	}
	if taskOwnerAlive(t) {
		*missingSince = time.Time{}
		if t.StopRequested && !taskRunnerAlive(t) {
			return reapOrphanWorkerContext(ctx, t)
		}
		return t, nil
	}
	if missingSince.IsZero() {
		*missingSince = t.missingSince
		if missingSince.IsZero() {
			since, err := taskMissingSince(ctx, t)
			if err != nil || since.IsZero() {
				return t, err
			}
			*missingSince = since
		}
	}
	if time.Since(*missingSince) < taskMissingGrace {
		return t, nil
	}
	// Detached members may outlive both original PIDs. Observe and report them
	// before publishing a terminal state; birth scope alone cannot authorize a kill.
	observed := t
	t, pending, err := cleanupOrphanTaskContext(ctx, t)
	if err != nil || pending {
		return t, err
	}
	return updateTaskContext(ctx, t.ID, func(t *TaskMeta) bool {
		if t.Ended() || !sameTaskOwner(t, &observed) || taskOwnerAlive(*t) {
			*missingSince = time.Time{}
			return false
		}
		finished := time.Now().UTC()
		status := TaskCrashed
		message := fmt.Sprintf("task runner %d exited before recording a terminal state", t.RunnerPID)
		summary, code := "任务执行器在记下结果前退出了", "runner_lost"
		if t.Status == TaskStarting && t.PID == 0 {
			message = fmt.Sprintf("runner 在启动 CLI 前退出（runner %d exited before starting the CLI）", t.RunnerPID)
			summary = "任务执行器在启动 CLI 前退出了"
		}
		if t.StopRequested {
			status, message, summary, code = TaskCancelled, "", "", "" // the stop did what was asked
		}
		t.Status, t.Finished, t.RetryAt = status, &finished, nil
		t.setError(message, summary, code)
		return true
	})
}

// checkPending reports that t reported_done and its runner has yet to record
// the Argo check (FT29-01).
func checkPending(t TaskMeta) bool {
	return HasCheck(t) && t.Ended() && t.Outcome == OutcomeReportedDone && !CheckSettled(t)
}

// RereadSettledCheck returns t read again when its check looks unfinished
// but its runner is gone: the runner may have recorded the result and exited
// between the caller's read and the liveness probe, and a waiter must return
// that result, not the stale claim (same rule as checkViewAt). It must not
// ask HasCheck: on such a stale read a confirmed default looks interrupted
// (CheckAwaitsConfirm), which would hide the check.
//
// A failed re-read is returned (BG60-06): the caller must not present the
// stale claim as an interrupted check.
func RereadSettledCheck(t TaskMeta) (TaskMeta, error) {
	if t.CheckSpec == nil && t.Race == nil || !t.Ended() || t.Outcome != OutcomeReportedDone || t.Check != nil && t.Check.State != checkRunning || t.RunnerPID <= 0 || taskRunnerAlive(t) {
		return t, nil
	}
	cur, err := ReadTaskReadOnly(t.ID)
	if err != nil {
		return t, fmt.Errorf("读取任务记录失败：%w", err)
	}
	return cur, nil
}

// ErrWaitTimeout is returned by WaitTasks when tasks are still running.
var ErrWaitTimeout = errors.New("tasks still running")

const taskWaitPoll = 100 * time.Millisecond

// A waiter's observation deadline covers the whole call. Its earlier poll
// time bounds only contended locks, so a full admission sample can finish.
type taskWaitContext struct {
	context.Context
	nextPoll time.Time
}

var errWaitPoll = errors.New("task lock still held at next poll")

func waitInterrupted(ctx context.Context, err error) bool {
	return errors.Is(err, errWaitPoll) || ctx.Err() != nil && errors.Is(err, ctx.Err())
}

// WaitTasks blocks until every task ends, or until timeout passes (0 waits
// forever) with ErrWaitTimeout. It returns the tasks in the order given.
func WaitTasks(ids []string, timeout time.Duration) ([]TaskMeta, error) {
	return waitTasks(ids, timeout, true, false, false)
}

// WaitTaskResults wakes on a semantic blocker/error as well as completion, so
// one worker's question never waits behind another worker's long-running CLI.
func WaitTaskResults(ids []string, timeout time.Duration) ([]TaskMeta, error) {
	return waitTasks(ids, timeout, false, false, false)
}

// WaitAnyTask returns as soon as one task is ready (TaskReady), so a lead can
// review the first finished worker while the others keep running (UT-06).
func WaitAnyTask(ids []string, timeout time.Duration, processOnly bool) ([]TaskMeta, error) {
	return waitTasks(ids, timeout, processOnly, true, false)
}

// TaskReady reports whether a waiter has something to act on: the task ended,
// or (unless processOnly) it reported something other than running/done, such
// as a question or a blocker. An ended task whose runner is still at work on
// it is not ready yet. Wait snapshots retain the reader's busy decision until
// the caller observes again, including an earlier runner in an automatic chain.
func TaskReady(t TaskMeta, processOnly bool) bool {
	return !autoWaiting(t) && TaskExecutionReady(t, processOnly)
}

// TaskExecutionReady observes this execution, not its automatic successors.
func TaskExecutionReady(t TaskMeta, processOnly bool) bool {
	if t.waitBusy || !processOnly && (checkPending(t) || guardPending(t)) || runnerSettling(t, processOnly) {
		return false
	}
	return t.Ended() || !processOnly && t.Outcome != OutcomeRunning && t.Outcome != OutcomeReportedDone
}

func waitTasks(ids []string, timeout time.Duration, processOnly, any, frozen bool) ([]TaskMeta, error) {
	if auth, err := callerTaskTeamAuth(); err != nil {
		return nil, err
	} else if auth.scoped {
		for _, id := range ids {
			target, rerr := ReadTaskReadOnly(id)
			if rerr != nil {
				return nil, rerr
			}
			if err := auth.authorizeTaskRecord(target, nil, true); err != nil {
				return nil, err
			}
		}
	}
	ctx := context.Background()
	deadline := time.Now().Add(timeout)
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	callerMeta, waitTargets := resolveWaitingCallerTask(ids)
	var lease *waitingLeaseHandle
	leaseNeedDrain := false
	defer func() { lease.release() }()
	var drained time.Time
	var rereadOnly bool
	tasks := make([]TaskMeta, len(ids))
	for {
		// A peer may have finished while a later refresh or drain was
		// blocked. At expiry take one last snapshot without queue work.
		now := time.Now()
		final := timeout > 0 && !now.Before(deadline)
		refresh := !frozen && !final && !rereadOnly
		rereadOnly = false
		scan := taskWaitContext{Context: ctx, nextPoll: now.Add(taskWaitPoll)}
		// Share one strict fallback scan for unpublished AutoNext links.
		// Discard it on the next poll or when reconciliation needs a reread.
		var auto AutoStateLookup
		read, isReady := auto.readForWait, TaskReady
		if frozen {
			read, isReady = readExecutionForWait, TaskExecutionReady
		}
		pending, queued, wake := false, false, false
		for i, id := range ids {
			t, busy, err := read(id, processOnly)
			if err == nil && refresh && !t.Ended() && t.Status != TaskQueued {
				var missing time.Time
				t, err = reconcileTaskContext(scan, t, &missing)
				// A writer may have handed off the execution or still be
				// settling it. Reapply both checks after a lock wait.
				if waitInterrupted(scan, err) || err == nil && t.Ended() {
					auto = AutoStateLookup{}
					t, busy, err = read(id, processOnly)
				}
			}
			if err != nil {
				return tasks, err
			}
			if !frozen && !busy {
				if t, err = RereadSettledCheck(t); err != nil {
					return tasks, err
				}
			}
			t.waitBusy = busy
			tasks[i] = t
			queued = queued || t.Status == TaskQueued
			if !isReady(t, processOnly) {
				pending = true
			} else if !wake && (any || !processOnly && t.Outcome != OutcomeRunning && t.Outcome != OutcomeReportedDone) {
				wake = true
				// Finish uncontended work, but don't hold a ready peer
				// through another writer, slow cleanup or a cold sample.
				if refresh {
					var cancel context.CancelFunc
					scan.Context, cancel = context.WithDeadline(ctx, scan.nextPoll)
					defer cancel()
					scan.nextPoll = now
				}
			}
		}
		if !final && ctx.Err() != nil {
			continue
		}
		if pending && !wake && !final && lease == nil && callerMeta != nil {
			lease = acquireWaitingLease(callerMeta, waitTargets)
			if lease != nil {
				leaseNeedDrain = true
			}
		}
		if lease != nil && scan.Err() == nil && (leaseNeedDrain || (frozen && queued && time.Since(drained) >= 2*time.Second)) {
			didDrain, _ := tryDrainQueue(scan)
			if didDrain {
				leaseNeedDrain = false
				drained = time.Now()
				rereadOnly = wake
				continue
			}
		}
		if refresh && queued && scan.Err() == nil && time.Since(drained) >= 2*time.Second {
			didDrain, err := tryDrainQueue(scan)
			if err != nil && !(wake && waitInterrupted(scan, err)) {
				return tasks, err
			}
			if didDrain {
				drained = time.Now()
			}
			if didDrain || wake {
				// Even a partial drain can publish a cancellation or block
				// that outranks a ready peer. Recheck without more lock waits.
				rereadOnly = wake
				continue
			}
		}
		if !pending || wake {
			return tasks, nil
		}
		if final {
			return tasks, ErrWaitTimeout
		}
		delay := time.Until(scan.nextPoll)
		if timeout > 0 {
			delay = min(delay, time.Until(deadline))
		}
		time.Sleep(delay)
	}
}

// readForWait is followAutoContinue for a waiter. An ended execution whose
// runner is still at work on it is busy: the runner may still record the
// check or the continuation, and it still drains the queue. Once the runner
// let go, the record is read again so it includes everything it wrote. A
// process-only waiter does not wait for a running check.
func (lookup *AutoStateLookup) readForWait(id string, processOnly bool) (TaskMeta, bool, error) {
	t, err := followAutoContinueWith(id, lookup)
	for err == nil && t.Ended() {
		if runnerSettling(t, processOnly) || t.ID != id && chainRunnerBusy(id, t.ID) {
			return t, true, nil
		}
		// The releasing runner may have published a successor between
		// our first read and the probe. Its runner has its own lock.
		checked := t.ID
		t, err = followAutoContinue(id)
		if t.ID == checked {
			break
		}
	}
	return t, false, err
}

// chainRunnerBusy reports a runner still at work on an execution of id's
// automatic-continuation chain before last: it may still be draining the
// queue after its continuation already ended.
func chainRunnerBusy(id, last string) bool {
	for n := 0; id != "" && id != last && n <= maxAutoContinue; n++ {
		if runnerBusy(id) {
			return true
		}
		t, err := ReadTask(id)
		if err != nil {
			return false
		}
		next, err := automaticSuccessor(t)
		if err != nil {
			return false
		}
		id = next.ID
	}
	return false
}

// runnerSettling reports an ended execution whose runner still holds it
// (runnerBusy); a process-only waiter does not wait for a running check.
func runnerSettling(t TaskMeta, processOnly bool) bool {
	return t.Ended() && !(processOnly && t.Check != nil && t.Check.State == checkRunning) && (runnerBusy(t.ID) || taskProcessOwnerAlive(t))
}

// RefreshTask reads a task and converges a start timeout or a lost runner
// that is already past its grace period.
func RefreshTask(id string) (TaskMeta, error) {
	return RefreshTaskContext(context.Background(), id)
}

// RefreshTaskContext also cancels any generation-lock wait needed to converge
// a task. RefreshTask keeps the original background/CLI behaviour.
func RefreshTaskContext(ctx context.Context, id string) (t TaskMeta, err error) {
	if err = ctx.Err(); err != nil {
		return
	}
	defer func() {
		if err == nil {
			err = ctx.Err()
		}
	}()
	t, err = ReadTask(id)
	if err != nil {
		return t, err
	}
	// A one-shot refresh converges a lost worker immediately. During
	// startup it allows the recorded runner its grace from dispatch.
	since := time.Now().Add(-taskMissingGrace)
	if t.Status == TaskStarting && t.RetryAt == nil {
		since = taskStartupTime(t)
	}
	return reconcileTaskContext(ctx, t, &since)
}

// resolveCommand finds a CLI on PATH, then in ~/.local/bin, where the
// wrappers live but which agents' non-login shells often leave off PATH.
func resolveCommand(name string) (string, error) {
	if strings.Contains(name, "/") {
		return exec.LookPath(name)
	}
	if path := ExecutableInPath(name, os.Getenv("PATH"), ""); path != "" {
		return path, nil
	}
	if home, err := os.UserHomeDir(); err == nil {
		if path, err := exec.LookPath(home + "/.local/bin/" + name); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%s 不在 PATH 上，也没有安装在 ~/.local/bin；先安装它，或用 --cli 选择已安装的 CLI", name)
}
