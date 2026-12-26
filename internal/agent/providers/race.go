package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"loom/internal/agent/model"
	"loom/internal/discover"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/statefile"
)

// Same-task race (docs/api.md v1.36): one prompt, several CLIs, each in its
// own worktree on branch race/<name>/<member>, all from one base commit. The
// race adds no launcher: every member is a StartTaskSpec task with a worktree,
// so the queue, --with rules, ownership checks and rollback are the existing
// ones. This file only plans the members, records the race, runs the optional
// --check, compares the results and applies the user's pick.

// RaceError is a refusal with a class the CLI and HTTP API report as such.
type RaceError struct {
	Kind string // invalid, notfound or conflict
	Msg  string
}

func (e *RaceError) Error() string { return e.Msg }

// IgnoredWorktree is one checkout a deletion refused to remove because it
// holds files matched by .gitignore. The page shows these and offers a second
// confirmation; deleting them loses files that are not recoverable from git.
type IgnoredWorktree struct {
	Member        string   `json:"member,omitempty"` // race member, empty for a plain task worktree
	Task          string   `json:"task,omitempty"`
	Path          string   `json:"path"`
	Ignored       int      `json:"ignored"`
	IgnoredSample []string `json:"ignoredSample,omitempty"` // at most 5 top-level names
}

// IgnoredFilesError is a refusal whose only blocker is ignored files. It is
// separate from RaceError so the HTTP API can answer with a code the page
// understands (409, code "ignored_files") instead of text matching; the CLI
// keeps printing Msg, which names --force.
type IgnoredFilesError struct {
	Msg   string
	Files []IgnoredWorktree
}

func (e *IgnoredFilesError) Error() string { return e.Msg }

func raceInvalid(format string, a ...any) error {
	return &RaceError{"invalid", fmt.Sprintf(format, a...)}
}
func raceConflict(format string, a ...any) error {
	return &RaceError{"conflict", fmt.Sprintf(format, a...)}
}

const (
	maxRaceMembers = 8
	raceTailLines  = 20
)

// DefaultCheckTimeout bounds one --check run unless --check-timeout says otherwise.
const DefaultCheckTimeout = 10 * time.Minute

var raceNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,39}$`)

// TaskRace marks a task as a race member. Check is the shell command Argo runs
// in the member's worktree once it reports_done.
type TaskRace struct {
	ID      string   `json:"id"`
	Member  string   `json:"member"`
	Members []string `json:"members"` // every member of the race, in start order
	Check   string   `json:"check,omitempty"`
	// CheckTimeout is a Go duration; empty means DefaultCheckTimeout.
	CheckTimeout string `json:"check_timeout,omitempty"`
}

func (r TaskRace) timeout() time.Duration {
	if d, err := time.ParseDuration(r.CheckTimeout); err == nil && d > 0 {
		return d
	}
	return DefaultCheckTimeout
}

// Check states in a member's meta. A check that was never started has no
// TaskCheck; the view derives its state from the task instead.
const (
	checkRunning  = "running"
	checkPassed   = "passed"
	checkFailed   = "failed"
	checkTimedOut = "timeout"
	checkError    = "error"
	// checkCancelled is a check that waited for a slot and never ran: the
	// user cancelled it, the task was stopped or continued, or it waited
	// longer than tasks.checkWait (BG192-01).
	checkCancelled = "cancelled"
)

// Exported check states for consumers outside the package (the notification
// summary). The values are the API contract in docs/api.md v1.36.
const (
	CheckStateRunning   = checkRunning
	CheckStatePassed    = checkPassed
	CheckStateFailed    = checkFailed
	CheckStateTimedOut  = checkTimedOut
	CheckStateError     = checkError
	CheckStateCancelled = checkCancelled
	// CheckStateUnconfirmed is a default check the task's autonomy does not
	// run by itself (D76); it is a view state, never stored.
	CheckStateUnconfirmed  = "unconfirmed"
	CheckUnconfirmedReason = "未复核：这一档不允许执行命令，确认后以你的身份运行"
)

// TaskCheck is the result of the --check run (v1.36). Log is the file in the
// task directory holding the whole output.
type TaskCheck struct {
	Command    string     `json:"command"`
	State      string     `json:"state"`
	ExitCode   *int       `json:"exit_code,omitempty"`
	Started    time.Time  `json:"started"`
	Finished   *time.Time `json:"finished,omitempty"`
	DurationMs int64      `json:"duration_ms"`
	Tail       []string   `json:"tail"`
	Log        string     `json:"log"`
	Error      string     `json:"error,omitempty"`
	// Queued is when the check began waiting for a check slot (FT115-01);
	// Started stays zero until it is admitted, QueueMessage says why it waits.
	Queued       *time.Time `json:"queued,omitempty"`
	QueueMessage string     `json:"queue_message,omitempty"`
}

// RaceMember is one racer in the race record.
type RaceMember struct {
	Name   string `json:"name"`
	CLI    string `json:"cli"`
	Role   string `json:"role,omitempty"`
	Task   string `json:"task"`
	Branch string `json:"branch"`
	Path   string `json:"path"`
}

// RaceMerge records the winner's --merge into the base branch.
type RaceMerge struct {
	Commit string    `json:"commit"`
	At     time.Time `json:"at"`
	Into   string    `json:"into,omitempty"` // the integration checkout (--into); empty: the main checkout
}

// RaceRecord is the race's own state file. The id is the race name.
type RaceRecord struct {
	ID         string       `json:"id"`
	Repo       string       `json:"repo"`
	Base       string       `json:"base"`
	BaseCommit string       `json:"base_commit"`
	Check      string       `json:"check,omitempty"`
	Run        string       `json:"run,omitempty"`
	Created    time.Time    `json:"created"`
	Members    []RaceMember `json:"members"`
	Winner     string       `json:"winner,omitempty"`
	PickedAt   *time.Time   `json:"picked_at,omitempty"`
	Merged     *RaceMerge   `json:"merged,omitempty"`
}

func (r RaceRecord) member(name string) (RaceMember, bool) {
	for _, m := range r.Members {
		if m.Name == name {
			return m, true
		}
	}
	return RaceMember{}, false
}

func raceDir() (string, error) {
	state, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "races"), nil
}

func racePath(id string) (string, error) {
	if !raceNamePattern.MatchString(id) {
		return "", raceInvalid("同题比较名不合法 %q（字母数字开头，只含字母数字 . _ -，最长 40）", model.OneLine(id))
	}
	dir, err := raceDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, id+".json"), nil
}

// LoadRace reads a race record.
func LoadRace(id string) (RaceRecord, error) {
	var r RaceRecord
	path, err := racePath(id)
	if err != nil {
		return r, err
	}
	doc, err := raceKind.Load(path)
	if err != nil {
		return r, err
	}
	if doc.Data == nil {
		return r, &RaceError{"notfound", "没有这个同题比较：" + id}
	}
	if err := json.Unmarshal(doc.Data, &r); err != nil {
		return r, &statefile.UnreadableError{Kind: raceKind, Path: path, Err: err}
	}
	return r, nil
}

// ListRaces reads every race record, newest first. A broken record is skipped
// with its file name reported, so one bad file cannot hide the others.
func ListRaces() ([]RaceRecord, error) {
	dir, err := raceDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := []RaceRecord{}
	var problems []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if !raceNamePattern.MatchString(id) {
			continue
		}
		rec, err := LoadRace(id)
		if err != nil {
			problems = append(problems, e.Name()+": "+model.OneLine(err.Error()))
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	if len(problems) > 0 {
		return out, fmt.Errorf("部分同题比较记录无法读取：%s", strings.Join(problems, "；"))
	}
	return out, nil
}

// saveRace writes the record atomically with mode 0600.
func saveRace(r RaceRecord) error {
	path, err := racePath(r.ID)
	if err != nil {
		return err
	}
	if err := paths.PrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return raceKind.Write(path, raceFile{Version: raceKind.Current, RaceRecord: r})
}

// raceKind is races/<id>.json (D68); A2 wrote it without a version. A
// broken record stays in place and ListRaces names it.
var raceKind = statefile.Register(statefile.Kind{
	Text: statefile.UserText,
	Name: "races", Class: "runs", Label: "同题比较记录",
	Root: statefile.StateRoot, Glob: "races/*.json", Current: 1, Legacy: 1,
	Steps: []statefile.Step{{From: 0, Up: statefile.SameShape}}, InPlace: true,
})

// raceFile is the on-disk form; the API shape has no version.
type raceFile struct {
	Version int `json:"version"`
	RaceRecord
}

// The purge of internal data rewrites a race record under its lock.
var _ = statefile.LockText(raceKind.Name, func(path string, fn func() error) error {
	return withRaceLock(strings.TrimSuffix(filepath.Base(raceKind.LivePath(path)), ".json"), fn)
})

func withRaceLock(id string, change func() error) error {
	path, err := racePath(id)
	if err != nil {
		return err
	}
	if err := paths.PrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := os.OpenFile(strings.TrimSuffix(path, ".json")+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	return change()
}

// RaceSpec is `loomd task race start`: either CLIs (one member each) or a Role
// with Count members.
type RaceSpec struct {
	Name    string
	CLIs    []string
	Role    string
	Count   int
	Workdir string
	Prompt  string
	With    []string
	Base    string
	Check   string
	// CheckTimeout is a Go duration such as 10m; empty takes DefaultCheckTimeout.
	CheckTimeout string
	Autonomy     string
	Run          string
	WorkspaceID  string
	// Sparse makes every member's checkout partial: a saved preset's name or
	// a comma-separated list of repository-relative directories (2026-11).
	Sparse string
}

type raceSlot struct{ member, cli, role string }

var memberSlug = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func slug(s string) string {
	return strings.Trim(memberSlug.ReplaceAllString(s, "-"), "-.")
}

// planRaceSlots validates the member list before anything is created.
func planRaceSlots(spec RaceSpec) ([]raceSlot, error) {
	var slots []raceSlot
	switch {
	case len(spec.CLIs) > 0 && spec.Role != "":
		return nil, raceInvalid("--cli 和 --role 只能选一个")
	case len(spec.CLIs) > 0:
		if spec.Count != 0 {
			return nil, raceInvalid("--count 只和 --role 一起用")
		}
		seen := map[string]string{}
		for _, name := range spec.CLIs {
			p, err := TaskProfile(name)
			if err != nil {
				return nil, raceInvalid("%v", err)
			}
			if prev, dup := seen[p.Name]; dup {
				return nil, raceInvalid("CLI 重复：%q 和 %q 是同一个 %s", prev, name, p.Name)
			}
			seen[p.Name] = name
			slots = append(slots, raceSlot{member: slug(p.Command), cli: p.Name})
		}
	case spec.Role != "":
		role, err := FindRole(spec.Role)
		if err != nil {
			return nil, raceInvalid("%v", err)
		}
		base := slug(role.Name)
		if base == "" {
			base = "member"
		}
		for i := 1; i <= spec.Count; i++ {
			slots = append(slots, raceSlot{member: fmt.Sprintf("%s-%d", base, i), cli: role.CLI, role: role.Name})
		}
	default:
		return nil, raceInvalid("需要 --cli a,b,c 或 --role <角色> --count <k>")
	}
	if len(slots) < 2 {
		return nil, raceInvalid("同题比较至少需要 2 个成员（现在 %d 个）", len(slots))
	}
	if len(slots) > maxRaceMembers {
		return nil, raceInvalid("同题比较最多 %d 个成员（现在 %d 个）", maxRaceMembers, len(slots))
	}
	names := map[string]bool{}
	for _, s := range slots {
		if s.member == "" || names[s.member] {
			return nil, raceInvalid("成员名 %q 为空或冲突；换一个 CLI", s.member)
		}
		names[s.member] = true
	}
	return slots, nil
}

// StartRace creates one worktree task per member. Everything that can be
// checked up front is checked before the first worktree exists; a member that
// still fails to start rolls back the members this call already created.
// The race record lock spans the whole start: two clients using the same name
// cannot both pass the "does it exist" check and then overwrite or roll back
// each other's members.
func StartRace(spec RaceSpec, executable string) (RaceRecord, error) {
	if !raceNamePattern.MatchString(spec.Name) || !gitx.ValidBranch("race/"+spec.Name) {
		return RaceRecord{}, raceInvalid("同题比较名不合法 %q（字母数字开头，只含字母数字 . _ -，最长 40）", model.OneLine(spec.Name))
	}
	var rec RaceRecord
	err := withRaceLock(spec.Name, func() error {
		var err error
		rec, err = startRaceLocked(spec, executable)
		return err
	})
	if err != nil {
		return RaceRecord{}, err
	}
	return rec, nil
}

func startRaceLocked(spec RaceSpec, executable string) (RaceRecord, error) {
	if !raceNamePattern.MatchString(spec.Name) || !gitx.ValidBranch("race/"+spec.Name) {
		return RaceRecord{}, raceInvalid("同题比较名不合法 %q（字母数字开头，只含字母数字 . _ -，最长 40）", model.OneLine(spec.Name))
	}
	if _, err := LoadRace(spec.Name); err == nil {
		return RaceRecord{}, raceConflict("同题比较 %s 已存在；换一个名字", spec.Name)
	} else if re := (*RaceError)(nil); !errors.As(err, &re) || re.Kind != "notfound" {
		return RaceRecord{}, err
	}
	slots, err := planRaceSlots(spec)
	if err != nil {
		return RaceRecord{}, err
	}
	if strings.TrimSpace(spec.Prompt) == "" {
		return RaceRecord{}, raceInvalid("同题比较需要提示词")
	}
	if spec.CheckTimeout != "" {
		if d, err := time.ParseDuration(spec.CheckTimeout); err != nil || d <= 0 {
			return RaceRecord{}, raceInvalid("--check-timeout 要是正的时长，如 10m：%q", spec.CheckTimeout)
		}
		if strings.TrimSpace(spec.Check) == "" {
			return RaceRecord{}, raceInvalid("--check-timeout 需要同时设置 --check")
		}
	}
	limit, from, fromAgent, err := callerTaskCap()
	if err != nil {
		return RaceRecord{}, err
	}
	cap := callerCap{limit: limit, from: from, fromAgent: fromAgent}
	if strings.TrimSpace(spec.Check) != "" {
		if err := checkCallerExplicitCheck(cap, nil, &TaskRace{Check: spec.Check}); err != nil {
			return RaceRecord{}, err
		}
	}
	if err := checkCallerWorktreeCreate(cap, true); err != nil {
		return RaceRecord{}, err
	}
	prompt, with := spec.Prompt, []TaskWithFile(nil)
	if len(spec.With) > 0 {
		// Read the shared rules once: every member gets the same bytes.
		if prompt, with, err = prependSharedRules(prompt, spec.With); err != nil {
			return RaceRecord{}, raceInvalid("%v", err)
		}
	}
	workdir, err := resolveTaskWorkdir(spec.Workdir)
	if err != nil {
		return RaceRecord{}, raceInvalid("仓库目录：%v", err)
	}
	if err := checkCallerWorktreeInit(cap, workdir, true); err != nil {
		return RaceRecord{}, err
	}
	root, err := LoadTaskWorktreeRoot()
	if err != nil {
		return RaceRecord{}, err
	}
	// Plan every worktree now (branch and directory must be free) with the
	// base resolved once; --worktree plans again at start with the same pin.
	var first *TaskWorktree
	for i, s := range slots {
		base, pinned := spec.Base, ""
		if first != nil {
			base, pinned = first.Base, first.BaseCommit
		}
		plan, err := planTaskWorktreeAtSparse(workdir, raceBranch(spec.Name, s.member), base, pinned, root, spec.Sparse)
		if err != nil {
			return RaceRecord{}, raceInvalid("成员 %s：%v", s.member, err)
		}
		if i == 0 {
			first = plan
			if gitx.BranchExists(plan.Repo, "race/"+spec.Name) {
				return RaceRecord{}, raceInvalid("分支 race/%s 已存在，会挡住 race/%s/<成员>；请换名字", spec.Name, spec.Name)
			}
		}
	}
	rec := RaceRecord{
		ID: spec.Name, Repo: first.Repo, Base: first.Base, BaseCommit: first.BaseCommit,
		Check: strings.TrimSpace(spec.Check), Created: time.Now().UTC(),
	}
	names := make([]string, len(slots))
	for i, s := range slots {
		names[i] = s.member
	}
	var created []TaskMeta
	for i, s := range slots {
		branch := raceBranch(spec.Name, s.member)
		cli := s.cli
		if s.role != "" {
			cli = "" // the role's CLI and autonomy apply
		}
		t, err := StartTaskSpec(TaskSpec{
			CLI: cli, Role: s.role, Autonomy: spec.Autonomy,
			Name: spec.Name + "/" + s.member, Workdir: workdir, Prompt: prompt, WithMeta: with,
			Worktree: branch, Base: rec.Base, BaseCommit: rec.BaseCommit, Run: spec.Run, WorkspaceID: spec.WorkspaceID, Sparse: spec.Sparse,
			Race: &TaskRace{ID: spec.Name, Member: s.member, Members: names, Check: rec.Check, CheckTimeout: spec.CheckTimeout},
		}, executable)
		if t.ID != "" {
			created = append(created, t) // even a failed start leaves its task and worktree behind
		}
		if err != nil {
			return RaceRecord{}, rollbackRace(created, fmt.Errorf("成员 %s 启动失败：%w", s.member, err))
		}
		rec.Members = append(rec.Members, RaceMember{Name: s.member, CLI: t.Profile, Role: s.role, Task: t.ID, Branch: branch, Path: t.Worktree.Path})
		rec.Run = t.Run
		afterRaceMember(i)
	}
	if err := saveRace(rec); err != nil {
		return RaceRecord{}, rollbackRace(created, fmt.Errorf("写入同题比较记录失败：%w", err))
	}
	return rec, nil
}

// afterRaceMember runs after each member started; tests move the base branch
// there to prove every member still starts from the one commit resolved first.
var afterRaceMember = func(i int) {}

func raceBranch(name, member string) string { return "race/" + name + "/" + member }

// rollbackRace undoes a start that failed part way: the members this call
// created are stopped, then their worktrees, branches and task records are
// removed. Nothing that existed before the call is touched. cause is returned
// with any cleanup problem joined to it.
func rollbackRace(created []TaskMeta, cause error) error {
	ids := make([]string, 0, len(created))
	for _, t := range created {
		if _, err := ReadTaskReadOnly(t.ID); err != nil {
			continue
		}
		ids = append(ids, t.ID)
		_ = stopTask(t.ID)
	}
	var waitErr error
	if len(ids) > 0 {
		_ = DrainQueue()
		_, waitErr = WaitTasks(ids, 30*time.Second)
	}
	var problems []error
	for _, t := range created {
		cur, err := ReadTask(t.ID)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// StartTaskSpec failed before it published the task and already
			// removed its own worktree; only the empty directory is left.
		case err != nil || !cur.Ended() || cur.Worktree == nil:
			problems = append(problems, fmt.Errorf("回滚：成员任务 %s 没有结束或无法读取，保留它的目录和工作树", t.ID))
			continue
		case CheckInProgress(cur) || runnerBusy(cur.ID):
			problems = append(problems, fmt.Errorf("回滚：成员任务 %s 的复核或 runner 仍在运行，保留它的目录和工作树", t.ID))
			continue
		default:
			if err := rollbackTaskWorktree(cur.Worktree); err != nil {
				problems = append(problems, err)
				continue
			}
		}
		if dir, err := taskDir(t.ID); err == nil {
			if err := os.RemoveAll(dir); err != nil {
				problems = append(problems, err)
			}
		}
	}
	if waitErr != nil && !errors.Is(waitErr, ErrWaitTimeout) {
		problems = append(problems, waitErr)
	}
	return errors.Join(append([]error{cause}, problems...)...)
}

// runTaskCheck is the Argo-owned check of a race member or an ordinary task
// (FT29-01): once, in the task's directory, after it reported_done. It runs
// in the task's own runner, which stays alive for it. A failing check never
// changes the task's outcome.
func runTaskCheck(t TaskMeta) {
	command, timeout := t.checkCommand()
	if command == "" || !t.Ended() || t.Outcome != OutcomeReportedDone {
		return
	}
	logPath, err := TaskFile(t.ID, "check.log")
	if err != nil {
		return
	}
	queued := time.Now().UTC()
	var started time.Time
	check := &TaskCheck{Command: command, State: checkRunning, Queued: &queued, Log: logPath, Tail: []string{}}
	claimed := false
	updated, err := updateTask(t.ID, func(m *TaskMeta) bool {
		if m.Check != nil {
			return false // once
		}
		m.Check, claimed = check, true
		return true
	})
	if err != nil || !claimed {
		return
	}
	t = updated
	finish := func(state string, code *int, cause string) {
		if state == checkError {
			fmt.Fprintln(os.Stderr, "argo task: check could not run:", cause)
		}
		now := time.Now().UTC()
		_, err := updateTask(t.ID, func(m *TaskMeta) bool {
			if started.IsZero() {
				started = now
			}
			m.Check = &TaskCheck{
				Command: check.Command, State: state, ExitCode: code, Started: started, Finished: &now,
				DurationMs: now.Sub(started).Milliseconds(), Tail: checkTail(logPath), Log: logPath, Error: cause, Queued: &queued,
			}
			return true
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "argo task: record check:", err)
		}
	}
	var expectedID string
	if t.Worktree != nil {
		if t.Worktree.RemovedAt != nil {
			finish(checkError, nil, fmt.Sprintf("任务的工作树已删除：%s；请用 --worktree 新建一个分支", t.Worktree.Path))
			return
		}
		expectedID = t.Worktree.CheckoutID
		if expectedID == "" {
			id, err := gitx.WorktreeID(t.Worktree.Path)
			if err != nil {
				finish(checkError, nil, err.Error())
				return
			}
			expectedID = id
		}
	}
	// A check slot (FT115-01): the time limit starts once it is admitted.
	if started, err = waitCheckSlot(t.ID); errors.Is(err, errCheckCancelled) {
		return // the record says why
	} else if err != nil {
		finish(checkError, nil, "复核排队失败："+err.Error())
		return
	}
	if t.Worktree != nil {
		fresh, err := ReadTask(t.ID)
		if err != nil {
			finish(checkError, nil, err.Error())
			return
		}
		w := fresh.Worktree
		if w == nil || filepath.Clean(w.Path) != filepath.Clean(t.Worktree.Path) ||
			w.Repo != t.Worktree.Repo || w.Branch != t.Worktree.Branch ||
			w.GitDir != t.Worktree.GitDir ||
			w.CheckoutID != "" && w.CheckoutID != expectedID {
			finish(checkError, nil, fmt.Sprintf("任务的工作树记录在复核排队期间发生变化：%s", t.Worktree.Path))
			return
		}
		if w.RemovedAt != nil {
			finish(checkError, nil, fmt.Sprintf("任务的工作树已删除：%s；请用 --worktree 新建一个分支", w.Path))
			return
		}
		if w.CheckoutID == "" {
			w.CheckoutID = expectedID
		}
		if err := checkReusableWorktree(w); err != nil {
			finish(checkError, nil, err.Error())
			return
		}
	}
	out, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		finish(checkError, nil, err.Error())
		return
	}
	defer out.Close()
	cmd, err := checkProcess(t, command)
	if err != nil {
		finish(checkError, nil, err.Error())
		return
	}
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The task's isolation (D76): loomd treats the check as the task.
	inScope(cmd, taskRunScopeUnit(t.ID, "check"))
	if err := cmd.Start(); err != nil {
		finish(checkError, nil, err.Error())
		return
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
			finish(checkPassed, &code, "")
		case errors.As(err, &exit):
			finish(checkFailed, &code, "")
		default:
			finish(checkError, nil, err.Error())
		}
	case <-timer.C:
		_ = signalTaskGroup(cmd.Process.Pid, syscall.SIGKILL)
		<-done
		finish(checkTimedOut, nil, fmt.Sprintf("超过 %s 未结束，已终止", timeout))
	}
}

// checkTail is the last raceTailLines lines of the check log.
func checkTail(path string) []string {
	lines := strings.Split(strings.TrimRight(string(readTaskTail(path, 64<<10)), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return []string{}
	}
	if len(lines) > raceTailLines {
		lines = lines[len(lines)-raceTailLines:]
	}
	return lines
}

// RaceChange counts files and lines against the base commit.
type RaceChange struct {
	Files   int `json:"files"`
	Added   int `json:"added"`
	Deleted int `json:"deleted"`
}

// RaceCheckView is the member's check state for the comparison. State is one
// of none (no --check), waiting (the member is still working), checking,
// skipped (the member did not report_done, so no check ran), passed, failed,
// timeout and error.
type RaceCheckView struct {
	State      string   `json:"state"`
	Command    string   `json:"command,omitempty"`
	ExitCode   *int     `json:"exitCode,omitempty"`
	DurationMs int64    `json:"durationMs,omitempty"`
	Tail       []string `json:"tail,omitempty"`
	Log        string   `json:"log,omitempty"`
	Error      string   `json:"error,omitempty"`
	// Queue says why a check (state checking) still waits for a slot.
	Queue string `json:"queue,omitempty"`
}

// RaceMemberView is one row of the comparison table.
type RaceMemberView struct {
	Name            string        `json:"name"`
	CLI             string        `json:"cli"`
	Role            string        `json:"role,omitempty"`
	Task            string        `json:"task"`
	Branch          string        `json:"branch"`
	Path            string        `json:"path"`
	State           string        `json:"state"`
	Outcome         string        `json:"outcome"`
	DurationSec     int64         `json:"durationSec"`
	Commits         int           `json:"commits"`
	Committed       RaceChange    `json:"committed"`
	Uncommitted     RaceChange    `json:"uncommitted"`
	Total           RaceChange    `json:"total"`
	Check           RaceCheckView `json:"check"`
	Summary         string        `json:"summary,omitempty"`
	WorktreeRemoved bool          `json:"worktreeRemoved"`
	Winner          bool          `json:"winner"`
	Error           string        `json:"error,omitempty"`
	// Usage is the member's own session's tokens and cost (FT56-04). Only
	// GET /api/tasks/race/{id} (the comparison dialog) fills it.
	Usage *RaceUsage `json:"usage,omitempty"`
}

// RaceUsage is a member session's token accounting, in the usage
// statistics' terms. Cost is nil when no price applies; CostPartial when
// some of the session's models have no price.
type RaceUsage struct {
	Input       int64    `json:"input"`
	Output      int64    `json:"output"`
	CacheRead   int64    `json:"cacheRead"`
	CacheWrite  int64    `json:"cacheWrite"`
	Requests    int64    `json:"requests"`
	Total       int64    `json:"total"`
	Cost        *float64 `json:"cost,omitempty"`
	CostPartial bool     `json:"costPartial,omitempty"`
	Currency    string   `json:"currency,omitempty"`
	Unpriced    []string `json:"unpriced,omitempty"`
	Error       string   `json:"error,omitempty"` // part of a transcript could not be read
}

// RaceView is the comparison: GET /api/tasks/race/{id} and race status --json.
type RaceView struct {
	ID         string           `json:"id"`
	Repo       string           `json:"repo"`
	RepoName   string           `json:"repoName,omitempty"`
	Base       string           `json:"base"`
	BaseCommit string           `json:"baseCommit"`
	Check      string           `json:"check,omitempty"`
	Run        string           `json:"run,omitempty"`
	Created    time.Time        `json:"created"`
	Members    []RaceMemberView `json:"members"`
	Winner     string           `json:"winner,omitempty"`
	PickedAt   *time.Time       `json:"pickedAt,omitempty"`
	Merged     *RaceMerge       `json:"merged,omitempty"`
	// Settled is true when every member ended and no check is still to run.
	Settled bool `json:"settled"`
}

// RaceStatus reads the comparison. Counts are relative to the shared base
// commit and include uncommitted work, split into committed and uncommitted.
func RaceStatus(id string) (RaceView, error) {
	rec, err := LoadRace(id)
	if err != nil {
		return RaceView{}, err
	}
	v := RaceView{ID: rec.ID, Repo: rec.Repo, Base: rec.Base, BaseCommit: rec.BaseCommit, Check: rec.Check, Run: rec.Run,
		Created: rec.Created, Members: []RaceMemberView{}, Winner: rec.Winner, PickedAt: rec.PickedAt, Merged: rec.Merged, Settled: true}
	if checkout, err := discover.Inspect(rec.Repo); err == nil {
		v.RepoName = checkout.Root().Name
	}
	for _, m := range rec.Members {
		mv := RaceMemberView{Name: m.Name, CLI: m.CLI, Role: m.Role, Task: m.Task, Branch: m.Branch, Path: m.Path, Winner: rec.Winner == m.Name}
		t, err := RefreshTask(m.Task)
		if err != nil {
			mv.State, mv.Error, v.Settled = "missing", fmt.Sprintf("读取任务 %s 失败：%v", m.Task, err), false
			v.Members = append(v.Members, mv)
			continue
		}
		mv.State, mv.Outcome = t.Status, t.Outcome
		if t.Started != nil {
			end := time.Now()
			if t.Finished != nil {
				end = *t.Finished
			}
			mv.DurationSec = int64(end.Sub(*t.Started).Seconds())
		}
		if t.Report != nil {
			mv.Summary = model.Clip(model.OneLine(t.Report.Summary), 200)
		}
		mv.Check = raceCheckView(rec, t)
		if !t.Ended() || mv.Check.State == "checking" {
			v.Settled = false
		}
		if w := t.Worktree; w != nil {
			mv.WorktreeRemoved = w.RemovedAt != nil
			if err := raceStats(rec.BaseCommit, w, &mv); err != nil {
				mv.Error = err.Error()
			}
		}
		v.Members = append(v.Members, mv)
	}
	return v, nil
}

// RaceTally is the end decision of one race from its member task records
// (FT56-03): the one rule behind both the off-machine summary and the Mac's
// local 「都做完了」 notice. Settled means every named member has a record,
// ended, and has no check still to run.
type RaceTally struct {
	ID        string
	Run       string // the team the members joined, "" when started from a plain shell
	Repo      string // the repository the member worktrees were made from
	Members   int
	Success   int // reported_done
	Failed    int // every other non-cancelled ending
	Cancelled int
	Checks    map[string]int // none, skipped, passed, failed, timeout, error
	Settled   bool
	Finished  *time.Time // the last member's end
	// A page can choose a workspace without joining a team.
	WorkspaceID string
}

// TallyRaces groups the race members among tasks by race id, sorted by id.
func TallyRaces(tasks []TaskMeta) []RaceTally {
	byID := map[string][]TaskMeta{}
	for _, t := range tasks {
		if t.Race != nil {
			byID[t.Race.ID] = append(byID[t.Race.ID], t)
		}
	}
	out := make([]RaceTally, 0, len(byID))
	for id, members := range byID {
		out = append(out, tallyRace(id, members))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func tallyRace(id string, members []TaskMeta) RaceTally {
	r := RaceTally{ID: id, WorkspaceID: members[0].WorkspaceID, Members: len(members), Checks: map[string]int{}, Settled: true}
	want := map[string]bool{}
	for _, name := range members[0].Race.Members {
		want[name] = true
	}
	have := map[string]bool{}
	for _, t := range members {
		have[t.Race.Member] = true
		if r.Run == "" {
			r.Run = t.Run
		}
		if r.WorkspaceID == "" {
			r.WorkspaceID = t.WorkspaceID
		}
		if r.Repo == "" && t.Worktree != nil {
			r.Repo = t.Worktree.Repo
		}
		if t.Finished != nil && (r.Finished == nil || t.Finished.After(*r.Finished)) {
			at := *t.Finished
			r.Finished = &at
		}
		if !t.Ended() || !CheckSettled(t) {
			r.Settled = false
		}
		switch {
		case t.Status == TaskCancelled:
			r.Cancelled++
		case t.Outcome == OutcomeReportedDone:
			r.Success++
		default:
			r.Failed++
		}
		switch {
		case t.Race.Check == "":
			r.Checks["none"]++
		case t.Check == nil || t.Check.State == checkCancelled: // never ran
			r.Checks["skipped"]++
		case t.Check.State == checkPassed || t.Check.State == checkFailed || t.Check.State == checkTimedOut:
			r.Checks[t.Check.State]++
		default:
			r.Checks["error"]++
		}
	}
	// A member whose record is gone (cleaned up) leaves the set incomplete:
	// such a race is never announced.
	for name := range want {
		if !have[name] {
			r.Settled = false
		}
	}
	return r
}

// Headline is the one-line outcome, e.g. 「3 个都做完了，2 个检查通过」.
func (r RaceTally) Headline() string {
	line := fmt.Sprintf("%d 个都做完了", r.Members)
	if r.Success != r.Members {
		parts := []string{fmt.Sprintf("%d 个完成", r.Success)}
		if r.Failed > 0 {
			parts = append(parts, fmt.Sprintf("%d 个失败", r.Failed))
		}
		if r.Cancelled > 0 {
			parts = append(parts, fmt.Sprintf("%d 个取消", r.Cancelled))
		}
		line = fmt.Sprintf("%d 个都结束了：%s", r.Members, strings.Join(parts, "，"))
	}
	if r.Checks["none"] < r.Members {
		line += fmt.Sprintf("，%d 个检查通过", r.Checks[checkPassed])
	}
	return line
}

// CheckText lists the check results that are not passes, e.g. 「失败 1，未运行 1」.
func (r RaceTally) CheckText() string {
	var parts []string
	for _, row := range []struct{ key, label string }{
		{checkFailed, "失败"}, {checkTimedOut, "超时"}, {"error", "出错"}, {"skipped", "未运行"},
	} {
		if n := r.Checks[row.key]; n > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", row.label, n))
		}
	}
	return strings.Join(parts, "，")
}

// CheckSettled reports whether a member's --check has reached a final state.
// A check that has not started yet is settled only when its runner is gone,
// matching raceCheckView: a live runner may still claim it.
func CheckSettled(t TaskMeta) bool {
	if t.Check == nil {
		return !(t.Outcome == OutcomeReportedDone && t.RunnerPID > 0 && taskRunnerAlive(t))
	}
	if t.Check.State != checkRunning {
		return true
	}
	return !taskRunnerAlive(t)
}

func raceCheckView(rec RaceRecord, t TaskMeta) RaceCheckView {
	return checkViewAt(rec.Check, t, true)
}

func specCommand(t TaskMeta) string {
	if t.CheckSpec != nil {
		return t.CheckSpec.Command
	}
	return ""
}

// TaskCheckView is the Argo check of any task (FT29-01) in the race view's
// terms; State is none when the task has no check.
// A default the task's autonomy does not run by itself is unconfirmed once
// the worker reported done (D76).
func TaskCheckView(t TaskMeta) RaceCheckView {
	t, err := RereadSettledCheck(t)
	if err != nil {
		command, _ := t.checkCommand()
		return RaceCheckView{State: checkError, Command: firstNonEmpty(command, specCommand(t)), Error: err.Error()}
	}
	return taskCheckView(t, true)
}

// TaskCheckSnapshot keeps a list row and its check on the same metadata
// revision. A result published after collection belongs to the next poll.
func TaskCheckSnapshot(t TaskMeta) RaceCheckView {
	return taskCheckView(t, false)
}

func taskCheckView(t TaskMeta, recheck bool) RaceCheckView {
	if CheckAwaitsConfirm(t) {
		switch {
		case !t.Ended():
			return RaceCheckView{State: "waiting", Command: t.CheckSpec.Command}
		case t.Outcome == OutcomeReportedDone && t.CheckSpec.ConfirmedAt != nil:
			return RaceCheckView{State: CheckStateUnconfirmed, Command: t.CheckSpec.Command, Error: raceCheckInterrupted(t, "确认运行的复核没有结果，可以再确认一次")}
		case t.Outcome == OutcomeReportedDone:
			return RaceCheckView{State: CheckStateUnconfirmed, Command: t.CheckSpec.Command, Error: CheckUnconfirmedReason}
		}
		return RaceCheckView{State: "skipped", Command: t.CheckSpec.Command, Error: "worker 没有 reported_done，没有运行检查"}
	}
	command, _ := t.checkCommand()
	return checkViewAt(command, t, recheck)
}

// checkViewAt renders one member's check. The caller got t from its own
// read; liveness is probed afterwards, so the runner can claim or record the
// check in between. When that probe says the runner is gone, recheck reads the
// task again once (recheck is then false): a result written in that window is
// the truth, not an interruption. Only a state that is still unfinished on the
// second read is reported as interrupted.
func checkViewAt(command string, t TaskMeta, recheck bool) RaceCheckView {
	if command == "" {
		return RaceCheckView{State: "none"}
	}
	c := t.Check
	switch {
	case c == nil && !t.Ended():
		return RaceCheckView{State: "waiting", Command: command}
	case c == nil && t.Outcome == OutcomeReportedDone:
		// The runner records reported_done and then claims the check. If it
		// died in that window no TaskCheck is ever written; reporting
		// "checking" forever would keep settled false and every pick refused.
		if t.RunnerPID > 0 && !taskRunnerAlive(t) {
			if recheck {
				if cur, ok := recheckAfterRunnerExit(t, func(cur TaskMeta) bool {
					return cur.Check != nil || cur.Status != t.Status || cur.Outcome != t.Outcome
				}); ok {
					return checkViewAt(command, cur, false)
				}
			}
			return RaceCheckView{State: checkError, Command: command, Error: raceCheckInterrupted(t, "检查尚未开始")}
		}
		return RaceCheckView{State: "checking", Command: command}
	case c == nil:
		return RaceCheckView{State: "skipped", Command: command, Error: "worker 没有 reported_done，没有运行检查"}
	}
	v := RaceCheckView{State: c.State, Command: c.Command, ExitCode: c.ExitCode, DurationMs: c.DurationMs, Tail: slices.Clone(c.Tail), Log: c.Log, Error: c.Error}
	for i, l := range v.Tail {
		v.Tail[i] = model.Clean(l)
	}
	if c.State == checkRunning {
		v.State = "checking"
		if c.Started.IsZero() {
			v.Queue = firstNonEmpty(model.Clean(c.QueueMessage), "排队中")
		}
		if !taskRunnerAlive(t) {
			if recheck {
				if cur, ok := recheckAfterRunnerExit(t, func(cur TaskMeta) bool {
					return cur.Check != nil && cur.Check.State != checkRunning
				}); ok {
					return checkViewAt(command, cur, false)
				}
			}
			v.State, v.Queue = checkError, ""
			if c.Started.IsZero() {
				v.Error = raceCheckInterrupted(t, "检查还在排队")
			} else {
				v.Error = raceCheckInterrupted(t, fmt.Sprintf("检查在 %s 开始后没有留下结果", c.Started.UTC().Format(time.RFC3339)))
			}
		}
	}
	return v
}

// recheckAfterRunnerExit reads a task once more after its runner looked gone.
// changed decides whether the new record is worth rendering; an unreadable
// record keeps the interruption report.
func recheckAfterRunnerExit(t TaskMeta, changed func(TaskMeta) bool) (TaskMeta, bool) {
	cur, err := ReadTaskReadOnly(t.ID)
	if err != nil || !changed(cur) {
		return TaskMeta{}, false
	}
	return cur, true
}

// raceCheckInterrupted names the runner that vanished and quotes its log: the
// runner's exit reason (or panic) is written there and nowhere else, so the
// comparison view and the test output carry the real cause.
func raceCheckInterrupted(t TaskMeta, state string) string {
	msg := fmt.Sprintf("检查中断：运行它的 runner（pid %d）已退出，%s", t.RunnerPID, state)
	if path, err := TaskFile(t.ID, "runner.log"); err == nil {
		if tail := strings.TrimSpace(string(readTaskTail(path, 4<<10))); tail != "" {
			msg += "；runner.log：" + model.Clip(model.OneLine(tail), 300)
		}
	}
	return msg
}

func parseNumstat(out string) (rows int, added, deleted int) {
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) < 3 {
			continue
		}
		rows++
		var a, d int
		fmt.Sscanf(f[0], "%d", &a) // binary files print "-": no lines
		fmt.Sscanf(f[1], "%d", &d)
		added += a
		deleted += d
	}
	return
}

// untrackedChange counts the files git does not track yet and their lines
// (text files up to 1 MiB; binary or larger ones count as a file only).
func untrackedChange(dir string) (RaceChange, error) {
	out, err := gitText(dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return RaceChange{}, err
	}
	var c RaceChange
	for _, name := range strings.Split(out, "\x00") {
		if name == "" {
			continue
		}
		c.Files++
		path := filepath.Join(dir, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil || strings.IndexByte(string(b), 0) >= 0 {
			continue
		}
		c.Added += strings.Count(string(b), "\n")
		if len(b) > 0 && b[len(b)-1] != '\n' {
			c.Added++
		}
	}
	return c, nil
}

func raceStats(baseCommit string, w *TaskWorktree, mv *RaceMemberView) error {
	branch := "refs/heads/" + w.Branch // not a same-named tag
	n, err := gitTrim(w.Repo, "rev-list", "--count", baseCommit+".."+branch)
	if err != nil {
		return fmt.Errorf("读取分支 %s 失败：%v", w.Branch, err)
	}
	fmt.Sscanf(n, "%d", &mv.Commits)
	out, err := gitText(w.Repo, "diff", "--numstat", "--no-renames", baseCommit+".."+branch)
	if err != nil {
		return err
	}
	mv.Committed.Files, mv.Committed.Added, mv.Committed.Deleted = parseNumstat(out)
	mv.Total = mv.Committed
	if w.RemovedAt != nil {
		return nil // a removed worktree was clean: nothing uncommitted
	}
	// Tracked work not yet committed, and what the worktree differs from base
	// by (a file committed and then edited counts once).
	if out, err = gitText(w.Path, "diff", "--numstat", "--no-renames", "HEAD"); err != nil {
		return err
	}
	mv.Uncommitted.Files, mv.Uncommitted.Added, mv.Uncommitted.Deleted = parseNumstat(out)
	if out, err = gitText(w.Path, "diff", "--numstat", "--no-renames", baseCommit); err != nil {
		return err
	}
	mv.Total.Files, mv.Total.Added, mv.Total.Deleted = parseNumstat(out)
	un, err := untrackedChange(w.Path)
	if err != nil {
		return err
	}
	for _, c := range []*RaceChange{&mv.Uncommitted, &mv.Total} {
		c.Files += un.Files
		c.Added += un.Added
	}
	return nil
}

// RaceRemoved is a loser worktree a pick removed.
type RaceRemoved struct {
	Member string `json:"member"`
	Task   string `json:"task"`
	Path   string `json:"path"`
}

// RacePickResult is what a pick did. Kept lists every branch left in place.
type RacePickResult struct {
	Race    string        `json:"race"`
	Winner  string        `json:"winner"`
	Branch  string        `json:"branch"`
	Removed []RaceRemoved `json:"removed"`
	Kept    []string      `json:"kept"`
	Merged  *RaceMerge    `json:"merged,omitempty"`
}

// PickRace records the winner and removes the losers' worktrees (their
// branches are always kept, merged or not). With merge it first merges the
// winner's branch --no-ff into the base branch of the repository's main
// checkout. Every refusal is decided before anything changes: a loser's
// worktree with uncommitted work, non-Git work the manager would protect,
// ignored files without o.Force, a task still running, or a merge whose
// preconditions fail leaves the race exactly as it was. A merge that
// conflicts is aborted, also leaving everything as it was.
func PickRace(id, member string, merge bool, o RemoveOptions) (RacePickResult, error) {
	return PickRaceInto(id, member, merge, "", o)
}

func authorizeRaceReadOnly(auth *taskTeamAuth, id string, rec RaceRecord) error {
	if auth == nil || !auth.scoped {
		return nil
	}
	if rec.Run != "" || len(rec.Members) == 0 {
		if err := auth.authorizeRun("race", id, rec.Run); err != nil {
			return err
		}
	}
	for _, m := range rec.Members {
		if _, err := auth.authorizeTaskReadOnly(m.Task); err != nil {
			return err
		}
	}
	return nil
}

// PickRaceInto is PickRace whose --merge goes into the integration checkout
// into instead of the main checkout (UT-10); empty into is PickRace.
func PickRaceInto(id, member string, merge bool, into string, o RemoveOptions) (RacePickResult, error) {
	if err := checkCallerFullAutonomyReadOnly("选定同题比较结果"); err != nil {
		return RacePickResult{}, err
	}
	auth, err := callerTaskTeamAuth()
	if err != nil {
		return RacePickResult{}, err
	}
	if auth.scoped {
		rec, err := LoadRace(id)
		if err != nil {
			return RacePickResult{}, err
		}
		if err := authorizeRaceReadOnly(&auth, id, rec); err != nil {
			return RacePickResult{}, err
		}
	}
	var out RacePickResult
	err = withRaceLock(id, func() error {
		rec, err := LoadRace(id)
		if err != nil {
			return err
		}
		if err := authorizeRaceReadOnly(&auth, id, rec); err != nil {
			return err
		}
		win, ok := rec.member(member)
		if !ok {
			names := make([]string, len(rec.Members))
			for i, m := range rec.Members {
				names[i] = m.Name
			}
			return raceInvalid("同题比较 %s 没有成员 %q；可选：%s", id, member, strings.Join(names, ", "))
		}
		if rec.Winner != "" && rec.Winner != member {
			return raceConflict("同题比较 %s 已经选了 %s；不能再换成 %s", id, rec.Winner, member)
		}
		tasks := map[string]TaskMeta{}
		for _, m := range rec.Members {
			t, err := RefreshTask(m.Task)
			if err != nil {
				return fmt.Errorf("读取成员 %s 的任务失败：%v", m.Name, err)
			}
			if err := auth.authorizeRun("task", m.Task, t.Run); err != nil {
				return err
			}
			if !t.Ended() {
				return raceConflict("成员 %s 的任务仍为 %s；等它结束或 argo task stop %s 后再选", m.Name, t.Status, t.ID)
			}
			if raceCheckView(rec, t).State == "checking" {
				return raceConflict("成员 %s 的检查还在运行；等它结束再选，免得在检查脚下删掉工作树", m.Name)
			}
			tasks[m.Name] = t
		}
		var allTasks []TaskMeta
		allTasksLoaded := false
		var allTasksErr error
		loadTasks := func() ([]TaskMeta, error) {
			if !allTasksLoaded {
				allTasks, allTasksErr = ListTasks()
				allTasksLoaded = true
			}
			return allTasks, allTasksErr
		}
		var problems []string
		var ignored []IgnoredWorktree
		otherProblem := false
		var losers []RaceMember
		for _, m := range rec.Members {
			t := tasks[m.Name]
			if m.Name == member || t.Worktree == nil || t.Worktree.RemovedAt != nil {
				continue
			}
			// send/--again continue a member in the same checkout. A pick must
			// not delete a worktree another (possibly just-started) round is
			// still writing, even when that round has not made it dirty yet.
			all, err := loadTasks()
			if err != nil {
				return fmt.Errorf("检查成员 %s 的工作树占用失败：%v", m.Name, err)
			}
			users := raceLiveWorktreeTasksFrom(all, t.Worktree.Path, m.Task)
			if len(users) > 0 {
				otherProblem = true
				problems = append(problems, fmt.Sprintf("%s：工作树 %s 仍被任务 %s 使用；先等它结束或 task stop", m.Name, t.Worktree.Path, strings.Join(users, ", ")))
				continue
			}
			if err := checkTaskWorktreeRemovableWith(context.Background(), t, false, o, false, all); err != nil {
				var ie *IgnoredFilesError
				if errors.As(err, &ie) {
					for _, w := range ie.Files {
						if w.Member == "" {
							w.Member = m.Name
						}
						ignored = append(ignored, w)
					}
				} else {
					otherProblem = true
				}
				problems = append(problems, fmt.Sprintf("%s：%v", m.Name, err))
				continue
			}
			losers = append(losers, m)
		}
		if len(problems) > 0 {
			// Only ignored files are fixable by force. If something else also
			// blocks the pick, the page must see the plain conflict: a second
			// confirmation would not make the retry succeed.
			if !otherProblem && len(ignored) > 0 {
				return &IgnoredFilesError{
					Msg: fmt.Sprintf("不能选 %s，下面的败者工作树包含被 .gitignore 忽略的文件，删除后无法恢复：\n  %s",
						member, strings.Join(problems, "\n  ")),
					Files: ignored,
				}
			}
			return raceConflict("不能选 %s，下面的败者工作树不能删除，什么都没有改：\n  %s", member, strings.Join(problems, "\n  "))
		}
		doMerge := merge && rec.Merged == nil
		if doMerge {
			if err := func() error {
				unlock, err := LockWorktreeMutation(rec.Repo)
				if err != nil {
					return err
				}
				defer unlock()
				return withQueueLock(func() error {
					winTask, err := RefreshTask(win.Task)
					if err != nil {
						return fmt.Errorf("读取成员 %s 的任务失败：%v", win.Name, err)
					}
					if err := auth.authorizeRun("task", win.Task, winTask.Run); err != nil {
						return err
					}
					if !winTask.Ended() {
						return raceConflict("成员 %s 的任务仍为 %s；等它结束或 argo task stop %s 后再选", win.Name, winTask.Status, winTask.ID)
					}
					if raceCheckView(rec, winTask).State == "checking" {
						return raceConflict("成员 %s 的检查还在运行；等它结束再选，免得在检查脚下删掉工作树", win.Name)
					}
					target, err := checkRaceMerge(rec, win, winTask, into, ListTasks)
					if err != nil {
						return err
					}
					commit, err := mergeRaceWinner(rec, win, target)
					if err != nil {
						return err
					}
					rec.Merged = &RaceMerge{Commit: commit, At: time.Now().UTC()}
					if into != "" {
						rec.Merged.Into = target
					}
					return nil
				})
			}(); err != nil {
				return err
			}
		}
		out = RacePickResult{Race: id, Winner: member, Branch: win.Branch, Removed: []RaceRemoved{}, Kept: []string{}}
		if rec.Winner == "" {
			now := time.Now().UTC()
			rec.Winner, rec.PickedAt = member, &now
		}
		if err := saveRace(rec); err != nil {
			if rec.Merged != nil && doMerge {
				return fmt.Errorf("已把 %s 合并到 %s（%s），但写入同题比较记录失败：%v", win.Branch, rec.Base, rec.Merged.Commit, err)
			}
			return err
		}
		out.Merged = rec.Merged
		var failed []string
		for _, m := range losers {
			if _, err := removeTaskWorktree(m.Task, false, o); err != nil {
				failed = append(failed, fmt.Sprintf("%s：%v", m.Name, err))
				continue
			}
			out.Removed = append(out.Removed, RaceRemoved{Member: m.Name, Task: m.Task, Path: m.Path})
		}
		for _, m := range rec.Members {
			out.Kept = append(out.Kept, m.Branch)
		}
		if len(failed) > 0 {
			return fmt.Errorf("已选择 %s，但有败者工作树没删掉（再执行一次同样的 pick 重试）：\n  %s", member, strings.Join(failed, "\n  "))
		}
		return nil
	})
	return out, err
}

// liveWorktreeTasks lists tasks other than exclude that still run in the
// worktree at path. send/--again successors reuse the original checkout, so a
// pick must see them before deleting it. Records are refreshed so a crashed
// runner that never recorded its end does not block the pick forever.
func liveWorktreeTasks(path, exclude string) ([]string, error) {
	tasks, err := ListTasks()
	if err != nil {
		return nil, err
	}
	return raceLiveWorktreeTasksFrom(tasks, path, exclude), nil
}

func raceLiveWorktreeTasksFrom(tasks []TaskMeta, path, exclude string) []string {
	return raceWorktreeBusyTasks(tasks, path, exclude, true)
}

func raceMergeSourceBusyTasks(tasks []TaskMeta, path, exclude string) []string {
	return raceWorktreeBusyTasks(tasks, path, exclude, false)
}

func raceWorktreeBusyTasks(tasks []TaskMeta, path, exclude string, deleting bool) []string {
	canonTarget := paths.Canonical(path)
	if canonTarget == "" {
		return nil
	}
	matchesLive := func(t TaskMeta) bool {
		if deleting {
			return taskUsesWorktreePath(t, path)
		}
		if t.Autonomy != AutonomyReadonly {
			return taskOwnCheckoutOverlapsWorktree(t, canonTarget, true) || taskAddDirsOverlapWorktree(t, canonTarget, true)
		}
		// Readonly observers cannot mutate the winner checkout during a
		// non-destructive merge, unless they carry a check that may just have
		// transitioned into CheckInProgress.
		return HasCheck(t) && taskOwnCheckoutOverlapsWorktree(t, canonTarget, true)
	}
	var ids []string
	for _, t := range tasks {
		if t.ID == exclude || (t.Ended() && !CheckInProgress(t)) {
			continue
		}
		if t.Ended() {
			if taskCheckOverlapsWorktree(t, canonTarget) {
				ids = append(ids, t.ID)
			}
			continue
		}
		if !matchesLive(t) {
			continue
		}
		if t.Status != TaskQueued {
			if fresh, err := RefreshTask(t.ID); err == nil {
				t = fresh
			} else if errors.Is(err, os.ErrNotExist) {
				continue
			} else {
				var incomplete taskCleanupIncompleteError
				if errors.As(err, &incomplete) && !fresh.Ended() {
					t = fresh
				}
			}
		}
		if !t.Ended() {
			if deleting {
				if taskUsesWorktreePath(t, path) {
					ids = append(ids, t.ID)
				}
			} else if t.Autonomy != AutonomyReadonly && (taskOwnCheckoutOverlapsWorktree(t, canonTarget, true) || taskAddDirsOverlapWorktree(t, canonTarget, true)) {
				ids = append(ids, t.ID)
			}
			continue
		}
		if taskCheckOverlapsWorktree(t, canonTarget) {
			ids = append(ids, t.ID)
		}
	}
	return ids
}

func manualMerge(path string, m RaceMember) string {
	return fmt.Sprintf("git -C %s merge --no-ff refs/heads/%s", path, m.Branch) // not a same-named tag (BG74-02)
}

// checkRaceMerge lists the preconditions of --merge and returns the checkout
// to merge into: the repository's main checkout on base, or the integration
// checkout into (UT-10). Each refusal names the manual command so the user
// can finish the merge themselves.
func checkRaceMerge(rec RaceRecord, win RaceMember, t TaskMeta, into string, loadTasks func() ([]TaskMeta, error)) (string, error) {
	path := rec.Repo
	refuse := func(format string, a ...any) error {
		return raceConflict("不合并：%s。什么都没有改；可以自己处理后手动合并：%s", fmt.Sprintf(format, a...), manualMerge(path, win))
	}
	if loadTasks == nil {
		loadTasks = ListTasks
	}
	var all []TaskMeta
	var loaded bool
	getTasks := func() ([]TaskMeta, error) {
		if !loaded {
			var err error
			all, err = loadTasks()
			if err != nil {
				return nil, err
			}
			loaded = true
		}
		return all, nil
	}
	if into != "" {
		top, _, err := checkMergeIntoWith(rec.Repo, into, getTasks)
		if err != nil {
			return "", err
		}
		path = top
	} else {
		if !gitx.BranchExists(rec.Repo, rec.Base) {
			return "", refuse("base %s 不是本地分支，没有可以合并进去的分支", rec.Base)
		}
		if cur := currentBranchRef(rec.Repo); cur != rec.Base {
			return "", refuse("主检出 %s 当前在 %s，不在 base 分支 %s", rec.Repo, cur, rec.Base)
		}
		if dirty, err := gitTrim(rec.Repo, "status", "--porcelain", "--untracked-files=all"); err != nil {
			return "", fmt.Errorf("读取主检出状态失败：%v", err)
		} else if dirty != "" {
			return "", refuse("主检出 %s 有未提交改动", rec.Repo)
		}
		tasks, err := getTasks()
		if err != nil {
			return "", fmt.Errorf("检查主检出占用失败：%v", err)
		}
		if reason := mergeTargetBusyReason(rec.Repo, tasks); reason != "" {
			return "", refuse("%s", reason)
		}
	}
	if t.Worktree == nil || t.Worktree.RemovedAt != nil {
		return "", refuse("胜者 %s 的工作树已不存在，无法确认它的改动都已提交", win.Name)
	}
	wt := *t.Worktree
	if err := checkReusableWorktree(&wt); err != nil {
		return "", refuse("%v", err)
	}
	if all, err := getTasks(); err != nil {
		return "", fmt.Errorf("检查胜者工作树占用失败：%v", err)
	} else if users := raceMergeSourceBusyTasks(all, t.Worktree.Path, win.Task); len(users) > 0 {
		return "", refuse("胜者 %s 的工作树 %s 仍被任务 %s 使用，等它结束再合并", win.Name, t.Worktree.Path, strings.Join(users, ", "))
	}
	if dirty, err := gitTrim(t.Worktree.Path, "status", "--porcelain", "--untracked-files=all"); err != nil {
		return "", fmt.Errorf("读取胜者工作树状态失败：%v", err)
	} else if dirty != "" {
		return "", refuse("胜者 %s 的工作树还有未提交改动（%s），先在那里提交", win.Name, win.Path)
	}
	// Against the main checkout: commits since the race's base; against an
	// integration checkout: commits it does not have yet.
	since, against := rec.BaseCommit, "base"
	if into != "" {
		since, against = "HEAD", path
	}
	if n, err := gitTrim(path, "rev-list", "--count", since+"..refs/heads/"+win.Branch); err != nil {
		return "", fmt.Errorf("读取胜者分支失败：%v", err)
	} else if n == "0" {
		return "", refuse("胜者 %s 的分支相对 %s 没有提交，没有可合并的内容", win.Name, against)
	}
	return path, nil
}

func mergeRaceWinner(rec RaceRecord, win RaceMember, path string) (string, error) {
	return mergeBranch(path, win.Branch, fmt.Sprintf("Merge %s (同题比较 %s 的胜者)", win.Branch, rec.ID), manualMerge(path, win))
}
