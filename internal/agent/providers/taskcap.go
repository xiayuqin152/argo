package providers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/binname"
	"loom/internal/paths"
	"loom/internal/procid"
	"loom/internal/worktreesetup"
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

// Timestamp granularity guards: avoid trusting an unchanged directory or file
// stat stamp while the mtime/ctime could still sit inside the same filesystem
// coarse timer tick. Variables so tests can exercise both sides without sleep.
var (
	taskDirMtimeGuard  = 2 * time.Second
	taskMetaMtimeGuard = 50 * time.Millisecond
	readTaskCapDir     = os.ReadDir
)

type taskCapEntry struct {
	dirID                 string
	id                    string // meta.ID (may differ from dirID or be "" if corrupt)
	autonomy              string
	ended                 bool
	checkActive           bool
	checkConfirmable      bool
	mutationActive        bool
	pid                   int
	processStart          string
	runnerPID             int
	runnerStart           string
	mutationRunnerPID     int
	mutationRunnerStart   string
	processOwnerPID       int
	processOwnerStart     string
	hasLevel              bool
	level                 int
	run                   string
	stamp                 string
	warningOrRO           bool
	absent                bool
	brokenErr             error
	mutationMarkerUnswept bool
}

// taskCheckPIDAncestryActive reports an ended reported_done task whose runner
// is still live for an unsettled Argo check. On hosts without systemd user
// scopes, keeping RunnerPID indexed during checks keeps PID-ancestry autonomy
// caps and L3 delegation limits intact even if the check unsets LOOM_TASK_ID.
func taskCheckPIDAncestryActive(t TaskMeta) bool {
	return t.Ended() && t.Outcome == OutcomeReportedDone &&
		t.RunnerPID > 0 && t.RunnerStart != "" && CheckInProgress(t)
}

// taskMutationPIDAncestryActive reports an ended task whose detached
// `task _mutate` runner is still live for an active mutation check. On hosts
// without systemd user scopes, keeping Mutation.RunnerPID indexed keeps
// PID-ancestry autonomy caps, L3 delegation limits, and ControlGate identity
// intact even if the mutation check unsets LOOM_TASK_ID.
func taskMutationPIDAncestryActive(t TaskMeta) bool {
	return t.Ended() && t.Mutation != nil && t.Mutation.State == MutationRunning &&
		t.Mutation.RunnerPID > 0 && t.Mutation.RunnerStart != "" && mutationAlive(t.Mutation)
}

// taskCheckConfirmable reports an ended reported_done task whose repo/role
// default check can still be confirmed (or retried after a crashed confirmed
// runner). Keeping such entries in taskCapIndex.reprobe ensures an in-place
// ConfirmTaskCheck meta.json update re-indexes the new _check RunnerPID on
// hosts without systemd user scopes.
func taskCheckConfirmable(t TaskMeta) bool {
	c := t.CheckSpec
	return t.Ended() && t.Outcome == OutcomeReportedDone &&
		t.Race == nil && c != nil && c.Command != "" &&
		(c.Source == CheckSourceRepo || c.Source == CheckSourceRole) &&
		!tierRunsCommands(t.Autonomy) &&
		(t.Check == nil || t.Check.State == checkRunning)
}

func (e taskCapEntry) toOwnerMeta() TaskMeta {
	t := TaskMeta{
		ID:                e.id,
		Autonomy:          e.autonomy,
		Run:               e.run,
		PID:               e.pid,
		ProcessStart:      e.processStart,
		RunnerPID:         e.runnerPID,
		RunnerStart:       e.runnerStart,
		ProcessOwnerPID:   e.processOwnerPID,
		ProcessOwnerStart: e.processOwnerStart,
	}
	if e.mutationActive {
		t.Mutation = &TaskMutation{
			State:       MutationRunning,
			RunnerPID:   e.mutationRunnerPID,
			RunnerStart: e.mutationRunnerStart,
		}
	}
	if e.hasLevel {
		lvl := e.level
		t.Level = &lvl
	}
	return t
}

type taskCapOwner struct {
	entry taskCapEntry
	pid   int
}

type peerAncestor struct {
	pid        int
	ppid       int
	start      string
	cgroup     string
	argv       []string
	runnerID   string
	wrapperRun string
}

type taskCapProbeResult struct {
	entry       taskCapEntry
	keepReprobe bool
	dirMissing  bool
}

// taskCapIndex maintains an incremental, lightweight identity index over
// TasksDir() with zero TaskMeta deep clones and zero sorting. Settled ended
// tasks are never re-statted unless TasksDir changes or a peer's cgroup names
// them; non-ended, new, mid-creation, and previously unreadable tasks are
// re-statted on every call outside mu.
type taskCapIndex struct {
	mu       sync.Mutex
	dir      string
	dirStamp string
	dirValid bool
	dirGen   uint64
	opGen    uint64

	entries     map[string]taskCapEntry
	entryGen    map[string]uint64
	reprobe     map[string]struct{}
	byMetaID    map[string][]string // non-empty meta.ID -> []dirID
	activeByPID map[int][]string    // non-ended or active check/mutation PIDs -> []dirID
}

var taskCapIdx taskCapIndex

func (idx *taskCapIndex) clear() {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.resetLocked("")
}

func (idx *taskCapIndex) resetLocked(dir string) {
	idx.dir = dir
	idx.dirStamp = ""
	idx.dirValid = false
	idx.dirGen++
	idx.opGen++
	clear(idx.entries)
	clear(idx.entryGen)
	clear(idx.reprobe)
	clear(idx.byMetaID)
	clear(idx.activeByPID)
}

func (idx *taskCapIndex) invalidateID(dir, id string) {
	if dir == "" || id == "" {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.dir != dir {
		return
	}
	if idx.entryGen == nil {
		idx.entryGen = map[string]uint64{}
	}
	if idx.reprobe == nil {
		idx.reprobe = map[string]struct{}{}
	}
	idx.opGen++
	idx.entryGen[id] = idx.opGen
	idx.reprobe[id] = struct{}{}
}

func appendUniqueStr(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func removeStr(list []string, v string) []string {
	for i, x := range list {
		if x == v {
			list[i] = list[len(list)-1]
			list[len(list)-1] = ""
			return list[:len(list)-1]
		}
	}
	return list
}

func (idx *taskCapIndex) unindexEntryLocked(e taskCapEntry) {
	if e.dirID == "" {
		return
	}
	if e.id != "" {
		if next := removeStr(idx.byMetaID[e.id], e.dirID); len(next) == 0 {
			delete(idx.byMetaID, e.id)
		} else {
			idx.byMetaID[e.id] = next
		}
	}
	if (!e.ended || e.checkActive || e.mutationActive) && !e.absent && e.brokenErr == nil {
		for _, p := range [4]int{e.pid, e.runnerPID, e.processOwnerPID, e.mutationRunnerPID} {
			if p <= 0 {
				continue
			}
			if next := removeStr(idx.activeByPID[p], e.dirID); len(next) == 0 {
				delete(idx.activeByPID, p)
			} else {
				idx.activeByPID[p] = next
			}
		}
	}
}

func (idx *taskCapIndex) indexEntryLocked(e taskCapEntry) {
	if e.dirID == "" || e.absent || e.brokenErr != nil {
		return
	}
	if e.id != "" {
		if idx.byMetaID == nil {
			idx.byMetaID = map[string][]string{}
		}
		idx.byMetaID[e.id] = appendUniqueStr(idx.byMetaID[e.id], e.dirID)
	}
	if !e.ended || e.checkActive || e.mutationActive {
		if idx.activeByPID == nil {
			idx.activeByPID = map[int][]string{}
		}
		if !e.ended {
			if e.pid > 0 && e.processStart != "" {
				idx.activeByPID[e.pid] = appendUniqueStr(idx.activeByPID[e.pid], e.dirID)
			}
			if e.runnerPID > 0 && e.runnerStart != "" && (e.runnerPID != e.pid || e.processStart == "") {
				idx.activeByPID[e.runnerPID] = appendUniqueStr(idx.activeByPID[e.runnerPID], e.dirID)
			}
			if e.processOwnerPID > 0 && e.processOwnerStart != "" {
				idx.activeByPID[e.processOwnerPID] = appendUniqueStr(idx.activeByPID[e.processOwnerPID], e.dirID)
			}
		} else {
			if e.checkActive && e.runnerPID > 0 && e.runnerStart != "" {
				idx.activeByPID[e.runnerPID] = appendUniqueStr(idx.activeByPID[e.runnerPID], e.dirID)
			}
			if e.mutationActive && e.mutationRunnerPID > 0 && e.mutationRunnerStart != "" {
				idx.activeByPID[e.mutationRunnerPID] = appendUniqueStr(idx.activeByPID[e.mutationRunnerPID], e.dirID)
			}
		}
	}
}

func (idx *taskCapIndex) setEntryLocked(e taskCapEntry, keepReprobe bool) {
	if idx.entries == nil {
		idx.entries = map[string]taskCapEntry{}
	}
	if idx.reprobe == nil {
		idx.reprobe = map[string]struct{}{}
	}
	if prev, ok := idx.entries[e.dirID]; ok {
		idx.unindexEntryLocked(prev)
	}
	idx.entries[e.dirID] = e
	idx.indexEntryLocked(e)
	if keepReprobe {
		idx.reprobe[e.dirID] = struct{}{}
	} else {
		delete(idx.reprobe, e.dirID)
	}
}

func (idx *taskCapIndex) deleteEntryLocked(dirID string) {
	if prev, ok := idx.entries[dirID]; ok {
		idx.unindexEntryLocked(prev)
		delete(idx.entries, dirID)
	}
	delete(idx.reprobe, dirID)
}

func collectPeerAncestors(pid int) []peerAncestor {
	var out []peerAncestor
	for n := 0; pid > 1 && n < maxAncestors; n++ {
		cg := cgroupTask(pid)
		info, ok := procid.StatMeta(pid)
		start := ""
		ppid := 0
		var argv []string
		runnerID := ""
		wrapperRun := ""
		if ok {
			start = info.Start
			ppid = info.PPID
			argv = procid.Args(pid)
			if len(argv) > 0 {
				if id, matched := taskRunnerArgv(argv); matched {
					runnerID = id
				}
				if run, matched := agentWrapperRun(argv); matched {
					wrapperRun = run
				}
			}
		}
		out = append(out, peerAncestor{
			pid:        pid,
			ppid:       ppid,
			start:      start,
			cgroup:     cg,
			argv:       argv,
			runnerID:   runnerID,
			wrapperRun: wrapperRun,
		})
		if !ok || info.PPID == pid {
			break
		}
		pid = info.PPID
	}
	return out
}

// canonicalPath resolves symlinks across the longest existing prefix of p
// without creating missing directories, so symlinked XDG_STATE_HOME aliases
// match their target even when loom/ has not been created yet.
func canonicalPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func stateDirFromEnv(env map[string]string) (string, error) {
	if base := env["XDG_STATE_HOME"]; base != "" {
		if !filepath.IsAbs(base) {
			return "", errors.New("XDG_STATE_HOME must be an absolute path")
		}
		return filepath.Join(base, "loom"), nil
	}
	if home := env["HOME"]; home != "" {
		if !filepath.IsAbs(home) {
			return "", errors.New("HOME must be an absolute path")
		}
		return filepath.Join(home, ".local", "state", "loom"), nil
	}
	return "", errors.New("缺少 XDG_STATE_HOME 与 HOME")
}

func configPathFromEnv(xdgConfigHome, home string) (string, error) {
	if xdgConfigHome != "" {
		if !filepath.IsAbs(xdgConfigHome) {
			return "", errors.New("XDG_CONFIG_HOME must be an absolute path")
		}
		return filepath.Join(xdgConfigHome, "loom", "config.json"), nil
	}
	if home != "" {
		if !filepath.IsAbs(home) {
			return "", errors.New("HOME must be an absolute path")
		}
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, "Library", "Application Support", "loom", "config.json"), nil
		}
		return filepath.Join(home, ".config", "loom", "config.json"), nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "loom", "config.json"), nil
}

func enclosingArgoAncestorLabel(wrapperRun, runnerID string) (kind, id string, ok bool) {
	if wrapperRun != "" {
		return "Agent", wrapperRun, true
	}
	if runnerID != "" {
		return "后台任务", runnerID, true
	}
	return "", "", false
}

func verifyEnclosingAncestorStateDir(pid int, start, kind, id string) error {
	callerState, err := paths.StateDir()
	if err != nil {
		return err
	}
	sessionsRoot, err := store.Root()
	if err != nil {
		return err
	}
	env, ok := procid.Env(pid, start, "XDG_STATE_HOME", "HOME")
	if !ok {
		return fmt.Errorf("无法读取上层%s %s（PID %d）的状态目录环境", kind, id, pid)
	}
	ancestorState, err := stateDirFromEnv(env)
	if err != nil {
		return fmt.Errorf("无法解析上层%s %s（PID %d）的状态目录：%w", kind, id, pid, err)
	}
	want := canonicalPath(ancestorState)
	if canonicalPath(callerState) != want || canonicalPath(filepath.Dir(sessionsRoot)) != want {
		return fmt.Errorf("当前状态目录与上层%s %s 的状态目录不一致，拒绝校验权限", kind, id)
	}
	return nil
}

// verifySelfAncestorStateDir ensures a process running inside an enclosing
// `_agent`, `task _run|_check|_mutate`, or `_task-process-owner` ancestor
// cannot forge XDG_STATE_HOME or HOME to hide or replace manifest.json,
// meta.json, or control.sock. Unaffiliated callers have no such ancestor and
// remain completely unaffected (preserving testisolate and absent-state tests).
func verifySelfAncestorStateDir(ancestors []peerAncestor) error {
	self := os.Getpid()
	for _, a := range ancestors {
		if a.pid == self {
			continue
		}
		if kind, id, ok := enclosingArgoAncestorLabel(a.wrapperRun, a.runnerID); ok {
			if err := verifyEnclosingAncestorStateDir(a.pid, a.start, kind, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func verifySelfAncestorStateDirInfo(ancestors []procid.Info) error {
	self := os.Getpid()
	for _, p := range ancestors {
		if p.PID == self {
			continue
		}
		wrapperRun, _ := agentWrapperRun(p.Argv)
		runnerID, _ := taskRunnerArgv(p.Argv)
		if kind, id, ok := enclosingArgoAncestorLabel(wrapperRun, runnerID); ok {
			if err := verifyEnclosingAncestorStateDir(p.PID, p.Start, kind, id); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkOrphanedSelfTaskCgroup fails closed when the current process is inside
// an argo-task-*/loom-task-* cgroup whose topmost scoped ancestor was detached
// from its task runner and adopted by init or systemd --user (so no enclosing
// runner ancestor exists to verify XDG_STATE_HOME against).
func checkOrphanedSelfTaskCgroup(ancestors []peerAncestor) error {
	topIdx := -1
	for i, a := range ancestors {
		if a.cgroup != "" {
			topIdx = i
		}
	}
	if topIdx < 0 {
		return nil
	}
	top := ancestors[topIdx]
	if top.ppid <= 1 {
		return fmt.Errorf("孤立后台任务进程（%s）无法核验状态目录与权限", top.cgroup)
	}
	if topIdx+1 < len(ancestors) {
		parent := ancestors[topIdx+1]
		if isSystemdUserManager(procid.Info{PID: parent.pid, PPID: parent.ppid, Argv: parent.argv}) {
			return fmt.Errorf("孤立后台任务进程（%s）无法核验状态目录与权限", top.cgroup)
		}
	}
	return nil
}

func checkUnmatchedTaskAncestors(peer int, ancestors []peerAncestor, owners []taskCapOwner, matchedPID map[int]bool, broken []taskReadProblem, idx *taskCapIndex) error {
	matchedID := make(map[string]bool, len(owners)*2)
	for _, o := range owners {
		if o.entry.id != "" {
			matchedID[o.entry.id] = true
		}
		if o.entry.dirID != "" {
			matchedID[o.entry.dirID] = true
		}
	}
	brokenID := make(map[string]bool, len(broken))
	for _, b := range broken {
		brokenID[b.id] = true
	}
	for _, a := range ancestors {
		if a.cgroup != "" && !matchedID[a.cgroup] && !brokenID[a.cgroup] {
			return fmt.Errorf("后台任务 %s 的记录不存在或无法核验", a.cgroup)
		}
		if a.runnerID != "" && !matchedPID[a.pid] && !brokenID[a.runnerID] {
			// A trusted finishing runner (`task _run`/`_check`/`_mutate`) calling
			// DrainQueue after its task already ended matches its own ended record.
			if idx != nil && a.pid == peer && a.start != "" {
				verifiedEndedRunner := false
				for _, dirID := range idx.byMetaID[a.runnerID] {
					if e, ok := idx.entries[dirID]; ok && e.ended && !e.absent && e.brokenErr == nil &&
						((e.runnerPID == a.pid && e.runnerStart == a.start) ||
							(e.mutationRunnerPID == a.pid && e.mutationRunnerStart == a.start)) {
						verifiedEndedRunner = true
						break
					}
				}
				if verifiedEndedRunner {
					continue
				}
			}
			return fmt.Errorf("后台任务 %s 的执行器身份无法核验", a.runnerID)
		}
	}
	return nil
}

func validTaskDirID(id string) bool {
	return id != "" && !strings.ContainsAny(id, `/\`) && id != "." && id != ".."
}

func probeTaskCapEntry(dir, dirID string, prev taskCapEntry, hasPrev, readOnly bool, now time.Time) taskCapProbeResult {
	metaPath := filepath.Join(dir, dirID, "meta.json")
	info, statErr := os.Stat(metaPath)
	if statErr != nil {
		if errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, syscall.ENOTDIR) {
			// Distinguish missing meta.json inside an existing task dir (mid-creation)
			// from a non-existent or non-directory path probed speculatively from a cgroup.
			if dinfo, dirErr := os.Stat(filepath.Join(dir, dirID)); errors.Is(dirErr, os.ErrNotExist) || (dirErr == nil && !dinfo.IsDir()) {
				return taskCapProbeResult{dirMissing: true}
			}
			return taskCapProbeResult{
				entry:       taskCapEntry{dirID: dirID, absent: true},
				keepReprobe: true,
			}
		}
		return taskCapProbeResult{
			entry:       taskCapEntry{dirID: dirID, brokenErr: fmt.Errorf("任务 %s（%s）：%w", dirID, metaPath, statErr)},
			keepReprobe: true,
		}
	}

	regular := info.Mode().IsRegular()
	stamp := ""
	outsideTick := false
	if regular {
		stamp = taskFileStamp(info)
		outsideTick = now.Sub(info.ModTime()) >= taskMetaMtimeGuard && now.Sub(taskMetaCtime(info)) >= taskMetaMtimeGuard
		if hasPrev && !prev.absent && prev.brokenErr == nil && !prev.warningOrRO && prev.stamp != "" && prev.stamp == stamp && outsideTick {
			if prev.ended && (prev.checkActive || prev.mutationActive) {
				settled := prev
				settled.mutationMarkerUnswept = false
				changed := false
				if settled.checkActive && (settled.runnerPID <= 0 || settled.runnerStart == "" || !taskProcessAlive(settled.runnerPID) || ProcessStart(settled.runnerPID) != settled.runnerStart) {
					settled.checkActive = false
					settled.runnerPID = 0
					settled.runnerStart = ""
					changed = true
				}
				if settled.mutationActive && (settled.mutationRunnerPID <= 0 || settled.mutationRunnerStart == "" || !taskProcessAlive(settled.mutationRunnerPID) || ProcessStart(settled.mutationRunnerPID) != settled.mutationRunnerStart) {
					settled.mutationActive = false
					settled.mutationRunnerPID = 0
					settled.mutationRunnerStart = ""
					changed = true
				}
				if changed {
					return taskCapProbeResult{
						entry:       settled,
						keepReprobe: settled.checkActive || settled.mutationActive || settled.checkConfirmable,
					}
				}
			}
			clean := prev
			clean.mutationMarkerUnswept = false
			return taskCapProbeResult{
				entry:       clean,
				keepReprobe: !clean.ended || clean.checkActive || clean.mutationActive || clean.checkConfirmable,
			}
		}
	}

	t, doc, _, err := taskReadPath(metaPath, readOnly, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return taskCapProbeResult{
				entry:       taskCapEntry{dirID: dirID, absent: true},
				keepReprobe: true,
			}
		}
		return taskCapProbeResult{
			entry:       taskCapEntry{dirID: dirID, brokenErr: fmt.Errorf("任务 %s（%s）：%w", dirID, metaPath, err)},
			keepReprobe: true,
		}
	}

	ended := t.Ended()
	checkActive := taskCheckPIDAncestryActive(t)
	checkConfirmable := taskCheckConfirmable(t)
	mutationActive := taskMutationPIDAncestryActive(t)
	warnOrRO := doc.Warning != nil || doc.ReadOnly
	cachedStamp := ""
	if regular && outsideTick {
		cachedStamp = stamp
	}
	entry := taskCapEntry{
		dirID:            dirID,
		id:               t.ID,
		autonomy:         t.Autonomy,
		ended:            ended,
		checkActive:      checkActive,
		checkConfirmable: checkConfirmable,
		mutationActive:   mutationActive,
		run:              t.Run,
		stamp:            cachedStamp,
		warningOrRO:      warnOrRO,
	}
	if !ended {
		entry.pid = t.PID
		entry.processStart = t.ProcessStart
		entry.runnerPID = t.RunnerPID
		entry.runnerStart = t.RunnerStart
		entry.processOwnerPID = t.ProcessOwnerPID
		entry.processOwnerStart = t.ProcessOwnerStart
	} else {
		entry.runnerPID = t.RunnerPID
		entry.runnerStart = t.RunnerStart
		if t.Mutation != nil {
			entry.mutationRunnerPID = t.Mutation.RunnerPID
			entry.mutationRunnerStart = t.Mutation.RunnerStart
		}
	}
	if t.Level != nil {
		entry.hasLevel = true
		entry.level = *t.Level
	}
	keepReprobe := !ended || checkActive || mutationActive || checkConfirmable || warnOrRO || !regular || !outsideTick
	return taskCapProbeResult{
		entry:       entry,
		keepReprobe: keepReprobe,
	}
}

func (idx *taskCapIndex) lookup(peer int, readOnly bool) ([]taskCapOwner, []taskReadProblem, error) {
	// Walk peer ancestors via StatMeta and cgroupTask first so any matched
	// cgroup task IDs can be loaded directly without waiting for full scans.
	ancestors := collectPeerAncestors(peer)
	if peer == os.Getpid() {
		if err := verifySelfAncestorStateDir(ancestors); err != nil {
			return nil, nil, err
		}
		if err := checkOrphanedSelfTaskCgroup(ancestors); err != nil {
			return nil, nil, err
		}
	}

	dir, err := TasksDir()
	if err != nil {
		return nil, nil, err
	}
	// os.Stat + access check on every call so chmod 0 or ENOTDIR on TasksDir
	// always fails closed immediately even when ReadDir is otherwise skipped.
	dirInfo, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		idx.mu.Lock()
		if idx.dir == dir {
			idx.resetLocked(dir)
		}
		idx.mu.Unlock()
		if err := checkUnmatchedTaskAncestors(peer, ancestors, nil, nil, nil, nil); err != nil {
			return nil, nil, err
		}
		return nil, nil, nil
	}
	if err != nil {
		idx.invalidateDir(dir)
		return nil, nil, err
	}
	if !dirInfo.IsDir() {
		idx.invalidateDir(dir)
		return nil, nil, &os.PathError{Op: "open", Path: dir, Err: syscall.ENOTDIR}
	}
	if err := unix.Access(dir, unix.R_OK|unix.X_OK); err != nil {
		idx.invalidateDir(dir)
		return nil, nil, &os.PathError{Op: "open", Path: dir, Err: err}
	}

	curDirStamp := taskFileStamp(dirInfo)
	now := time.Now()
	outsideDirTick := now.Sub(dirInfo.ModTime()) >= taskDirMtimeGuard && now.Sub(taskMetaCtime(dirInfo)) >= taskDirMtimeGuard

	idx.mu.Lock()
	if idx.dir != dir {
		idx.resetLocked(dir)
	}
	startGen := idx.dirGen
	needReadDir := !idx.dirValid || idx.dirStamp != curDirStamp || !outsideDirTick

	prevEntries := map[string]taskCapEntry{}
	probeSet := map[string]struct{}{}
	for id := range idx.reprobe {
		probeSet[id] = struct{}{}
		if e, ok := idx.entries[id]; ok {
			prevEntries[id] = e
		}
	}
	addProbeID := func(taskID string) {
		if taskID == "" {
			return
		}
		matched := false
		for _, dirID := range idx.byMetaID[taskID] {
			probeSet[dirID] = struct{}{}
			if e, ok := idx.entries[dirID]; ok {
				prevEntries[dirID] = e
			}
			matched = true
		}
		if !matched && validTaskDirID(taskID) {
			probeSet[taskID] = struct{}{}
			if e, ok := idx.entries[taskID]; ok {
				prevEntries[taskID] = e
			}
		}
	}
	for _, a := range ancestors {
		addProbeID(a.cgroup)
		addProbeID(a.runnerID)
	}
	var knownIDs map[string]struct{}
	if needReadDir {
		knownIDs = make(map[string]struct{}, len(idx.entries))
		for id := range idx.entries {
			knownIDs[id] = struct{}{}
		}
	}
	probeGen := make(map[string]uint64, len(probeSet))
	for id := range probeSet {
		probeGen[id] = idx.entryGen[id]
	}
	idx.mu.Unlock()

	var allPresent map[string]struct{}
	var markerSet map[string]struct{}
	unsweptMarkers := false
	if needReadDir {
		entries, err := readTaskCapDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			idx.mu.Lock()
			if idx.dir == dir {
				idx.resetLocked(dir)
			}
			idx.mu.Unlock()
			if err := checkUnmatchedTaskAncestors(peer, ancestors, nil, nil, nil, nil); err != nil {
				return nil, nil, err
			}
			return nil, nil, nil
		}
		if err != nil {
			idx.invalidateDir(dir)
			return nil, nil, err
		}
		allPresent = make(map[string]struct{}, len(entries))
		var mutationMarkers []string
		for _, e := range entries {
			if !e.IsDir() {
				if id, ok := strings.CutPrefix(e.Name(), taskMutationMarkerPrefix); ok && validTaskDirID(id) {
					mutationMarkers = append(mutationMarkers, id)
				}
				continue
			}
			id := e.Name()
			allPresent[id] = struct{}{}
			if _, ok := knownIDs[id]; !ok {
				probeSet[id] = struct{}{}
			}
		}
		if len(mutationMarkers) > 0 {
			markerSet = make(map[string]struct{}, len(mutationMarkers))
		}
		for _, id := range mutationMarkers {
			if _, ok := allPresent[id]; ok {
				probeSet[id] = struct{}{}
				markerSet[id] = struct{}{}
			} else if !readOnly {
				if rmErr := os.Remove(taskMutationMarkerPath(dir, id)); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					unsweptMarkers = true
				}
			} else {
				unsweptMarkers = true
			}
		}
		// Avoid probing IDs that ReadDir just showed are gone.
		for id := range probeSet {
			if _, ok := allPresent[id]; !ok {
				delete(probeSet, id)
			}
		}
		idx.mu.Lock()
		if idx.dir == dir {
			for id := range probeSet {
				if _, seen := probeGen[id]; !seen {
					probeGen[id] = idx.entryGen[id]
					if e, ok := idx.entries[id]; ok {
						prevEntries[id] = e
					}
				}
			}
		}
		idx.mu.Unlock()
	}

	results := make(map[string]taskCapProbeResult, len(probeSet))
	for dirID := range probeSet {
		prev, hasPrev := prevEntries[dirID]
		res := probeTaskCapEntry(dir, dirID, prev, hasPrev, readOnly, now)
		_, hadMarker := markerSet[dirID]
		needsSweep := hadMarker || (!needReadDir && hasPrev && (prev.mutationActive || prev.mutationMarkerUnswept))
		if needsSweep && !res.dirMissing && !res.entry.mutationActive {
			if res.entry.absent || res.entry.brokenErr != nil || readOnly || !sweepDeadTaskMutationMarker(dir, dirID) {
				res.entry.mutationMarkerUnswept = true
				res.keepReprobe = true
				unsweptMarkers = true
			}
		}
		results[dirID] = res
	}

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.dir != dir {
		// Directory switched concurrently; re-run matching from local results only.
		return nil, nil, fmt.Errorf("tasks directory changed during lookup")
	}
	if idx.entryGen == nil {
		idx.entryGen = map[string]uint64{}
	}
	if idx.reprobe == nil {
		idx.reprobe = map[string]struct{}{}
	}
	for dirID, res := range results {
		curGen := idx.entryGen[dirID]
		snapGen := probeGen[dirID]
		if res.dirMissing {
			if idx.dirGen == startGen && curGen == snapGen {
				idx.deleteEntryLocked(dirID)
				idx.opGen++
				idx.entryGen[dirID] = idx.opGen
			} else if _, exists := idx.entries[dirID]; exists {
				idx.reprobe[dirID] = struct{}{}
			}
			continue
		}
		if curGen == snapGen {
			idx.setEntryLocked(res.entry, res.keepReprobe)
			idx.opGen++
			idx.entryGen[dirID] = idx.opGen
		} else {
			if existing, exists := idx.entries[dirID]; !exists {
				idx.setEntryLocked(res.entry, true)
			} else {
				if res.entry.mutationMarkerUnswept && !existing.mutationMarkerUnswept {
					existing.mutationMarkerUnswept = true
					idx.entries[dirID] = existing
				}
				idx.reprobe[dirID] = struct{}{}
			}
		}
	}
	if needReadDir && idx.dirGen == startGen {
		for dirID := range idx.entries {
			if _, ok := allPresent[dirID]; !ok {
				idx.deleteEntryLocked(dirID)
				idx.opGen++
				idx.entryGen[dirID] = idx.opGen
			}
		}
		for dirID := range idx.reprobe {
			if _, ok := allPresent[dirID]; !ok {
				delete(idx.reprobe, dirID)
			}
		}
		if outsideDirTick && !unsweptMarkers {
			idx.dirStamp = curDirStamp
			idx.dirValid = true
		} else {
			idx.dirStamp = ""
			idx.dirValid = false
		}
		idx.dirGen++
	} else if unsweptMarkers && idx.dirValid {
		idx.dirStamp = ""
		idx.dirValid = false
		idx.dirGen++
	}

	var broken []taskReadProblem
	for dirID := range idx.reprobe {
		if e, ok := idx.entries[dirID]; ok && e.brokenErr != nil {
			broken = append(broken, taskReadProblem{id: dirID, err: e.brokenErr})
		}
	}
	if len(broken) > 1 {
		sort.Slice(broken, func(i, j int) bool { return broken[i].id < broken[j].id })
	}

	var owners []taskCapOwner
	seen := map[string]bool{}
	matchedPID := map[int]bool{}
	add := func(e taskCapEntry, pid int) {
		matchedPID[pid] = true
		key := e.id
		if key == "" {
			key = "\x00" + e.dirID
		}
		if !seen[key] {
			owners = append(owners, taskCapOwner{entry: e, pid: pid})
			seen[key] = true
		}
	}
	for _, a := range ancestors {
		if a.cgroup != "" {
			for _, dirID := range idx.byMetaID[a.cgroup] {
				if e, ok := idx.entries[dirID]; ok && !e.absent && e.brokenErr == nil {
					add(e, a.pid)
				}
			}
		}
		if a.start != "" {
			for _, dirID := range idx.activeByPID[a.pid] {
				e, ok := idx.entries[dirID]
				if !ok || (e.ended && !e.checkActive && !e.mutationActive) || e.absent || e.brokenErr != nil {
					continue
				}
				if (!e.ended && (e.pid == a.pid && e.processStart == a.start ||
					e.runnerPID == a.pid && e.runnerStart == a.start ||
					e.processOwnerPID == a.pid && e.processOwnerStart == a.start)) ||
					(e.checkActive && e.runnerPID == a.pid && e.runnerStart == a.start) ||
					(e.mutationActive && e.mutationRunnerPID == a.pid && e.mutationRunnerStart == a.start) {
					add(e, a.pid)
				}
			}
		}
	}
	if err := checkUnmatchedTaskAncestors(peer, ancestors, owners, matchedPID, broken, idx); err != nil {
		return nil, nil, err
	}
	return owners, broken, nil
}

func (idx *taskCapIndex) invalidateDir(dir string) {
	idx.mu.Lock()
	if idx.dir == dir {
		idx.dirValid = false
		idx.dirStamp = ""
	}
	idx.mu.Unlock()
}

// callerTaskCap returns the strictest autonomy of the background tasks and
// enclosing interactive Agent runs this process was started from, and which
// task or Agent run set it; "" when uncapped.
func callerTaskCap() (level, from string, fromAgent bool, err error) {
	peerTask := ResolveTaskPeer(os.Getpid(), os.Getenv(envTaskID), false)
	if peerTask.CapErr != nil {
		return "", "", false, peerTask.CapErr
	}
	level, from = peerTask.CapLevel, peerTask.CapFrom
	applyManifest := func(runID string, m model.Manifest) error {
		if m.Autonomy == "" || m.Autonomy == AutonomyFull {
			return nil
		}
		if !ValidAutonomy(m.Autonomy) {
			return fmt.Errorf("Agent %s 自主级别无效：%q", runID, m.Autonomy)
		}
		if level == "" {
			level, from, fromAgent = m.Autonomy, runID, true
		} else if combined := stricterAutonomy(level, m.Autonomy); combined != level {
			level, from, fromAgent = combined, runID, true
		}
		return nil
	}
	applyRun := func(runID string, ignoreMissing bool) error {
		if runID == "" {
			return nil
		}
		m, err := store.Manifest(runID)
		if err != nil {
			if ignoreMissing && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		return applyManifest(runID, m)
	}
	peerRuns, err := agentRunsFromPeerResolved(os.Getpid(), false)
	if err != nil {
		return "", "", false, err
	}
	seenRuns := make(map[string]bool, len(peerRuns))
	for _, pr := range peerRuns {
		seenRuns[pr.run] = true
		if pr.hasManifest {
			if err := applyManifest(pr.run, pr.manifest); err != nil {
				return "", "", false, err
			}
			// Also apply any manifest in callerStateDir for pr.run so neither
			// source can weaken the other's autonomy cap.
			if err := applyRun(pr.run, true); err != nil {
				return "", "", false, err
			}
			continue
		}
		if err := applyRun(pr.run, false); err != nil {
			return "", "", false, err
		}
	}
	if peerTask.CallerRun != "" && !seenRuns[peerTask.CallerRun] {
		seenRuns[peerTask.CallerRun] = true
		if err := applyRun(peerTask.CallerRun, true); err != nil {
			return "", "", false, err
		}
	}
	if claimedRun := os.Getenv("LOOM_RUN_ID"); claimedRun != "" && !seenRuns[claimedRun] {
		if err := applyRun(claimedRun, true); err != nil {
			return "", "", false, err
		}
	}
	return level, from, fromAgent, nil
}

// CallerIdentity describes a process's task/Agent identity and strictest
// autonomy cap resolved strictly read-only without migrating metadata or
// letting an unrelated unreadable task record block unaffiliated callers
// (BG55-02).
type CallerIdentity struct {
	Limit     string
	From      string
	FromAgent bool
	TaskID    string
	RunID     string
}

func callerIdentityReadOnly(pid int, claimedTask, claimedRun string) (CallerIdentity, error) {
	owners, broken, err := taskCapIdx.lookup(pid, true)
	if err != nil {
		return CallerIdentity{}, err
	}
	if err := brokenCallerError(pid, broken); err != nil {
		return CallerIdentity{}, err
	}
	var out CallerIdentity
	consider := func(l, id string) {
		if !ValidAutonomy(l) {
			return
		}
		if out.Limit == "" {
			out.Limit, out.From = l, id
		} else if m := stricterAutonomy(out.Limit, l); m != out.Limit {
			out.Limit, out.From = m, id
		}
	}
	var claimedTaskRun string
	for _, owner := range owners {
		if out.TaskID == "" {
			out.TaskID = owner.entry.id
		}
		consider(owner.entry.autonomy, owner.entry.id)
	}
	if claimedTask != "" {
		for _, problem := range broken {
			if problem.id == claimedTask {
				return CallerIdentity{}, problem.err
			}
		}
		if _, err := taskDir(claimedTask); err == nil {
			if t, _, err := readTask(claimedTask, true, 0); err == nil {
				consider(t.Autonomy, t.ID)
				claimedTaskRun = t.Run
				if out.TaskID == "" {
					out.TaskID = t.ID
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return CallerIdentity{}, err
			}
		}
	}
	applyManifest := func(runID string, m model.Manifest) error {
		if m.Autonomy == "" || m.Autonomy == AutonomyFull {
			return nil
		}
		if !ValidAutonomy(m.Autonomy) {
			return fmt.Errorf("Agent %s 自主级别无效：%q", runID, m.Autonomy)
		}
		if out.Limit == "" {
			out.Limit, out.From, out.FromAgent = m.Autonomy, runID, true
		} else if combined := stricterAutonomy(out.Limit, m.Autonomy); combined != out.Limit {
			out.Limit, out.From, out.FromAgent = combined, runID, true
		}
		return nil
	}
	applyRun := func(runID string, ignoreMissing bool) (bool, error) {
		if runID == "" {
			return false, nil
		}
		m, err := store.ManifestReadOnly(runID)
		if err != nil {
			if ignoreMissing && errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		return true, applyManifest(runID, m)
	}
	peerRuns, err := agentRunsFromPeerResolved(pid, true)
	if err != nil {
		return CallerIdentity{}, err
	}
	seenRuns := make(map[string]bool, len(peerRuns))
	if len(peerRuns) > 0 {
		out.RunID = peerRuns[0].run
	}
	for _, pr := range peerRuns {
		seenRuns[pr.run] = true
		if pr.hasManifest {
			if err := applyManifest(pr.run, pr.manifest); err != nil {
				return CallerIdentity{}, err
			}
			if _, err := applyRun(pr.run, true); err != nil {
				return CallerIdentity{}, err
			}
			continue
		}
		if _, err := applyRun(pr.run, false); err != nil {
			return CallerIdentity{}, err
		}
	}
	for _, owner := range owners {
		if r := owner.entry.run; r != "" && !seenRuns[r] {
			seenRuns[r] = true
			if _, err := applyRun(r, true); err != nil {
				return CallerIdentity{}, err
			}
		}
	}
	if claimedTaskRun != "" && !seenRuns[claimedTaskRun] {
		seenRuns[claimedTaskRun] = true
		if _, err := applyRun(claimedTaskRun, true); err != nil {
			return CallerIdentity{}, err
		}
	}
	if claimedRun != "" {
		if seenRuns[claimedRun] {
			if out.RunID == "" {
				out.RunID = claimedRun
			}
		} else {
			exists, err := applyRun(claimedRun, true)
			if err != nil {
				return CallerIdentity{}, err
			}
			if exists && out.RunID == "" {
				out.RunID = claimedRun
			}
		}
	}
	return out, nil
}

// CallerIdentityReadOnly resolves the current process's task/Agent identity
// and strictest autonomy cap without migrating metadata or letting an unrelated
// corrupt task record block unaffiliated callers (BG55-02).
func CallerIdentityReadOnly() (CallerIdentity, error) {
	return callerIdentityReadOnly(os.Getpid(), os.Getenv(envTaskID), os.Getenv("LOOM_RUN_ID"))
}

// PeerIdentityReadOnly is CallerIdentityReadOnly for a connecting socket peer.
func PeerIdentityReadOnly(peer int, claimedTask, claimedRun string) (CallerIdentity, error) {
	return callerIdentityReadOnly(peer, claimedTask, claimedRun)
}

func callerTaskCapReadOnly() (callerCap, error) {
	id, err := CallerIdentityReadOnly()
	if err != nil {
		return callerCap{}, err
	}
	return callerCap{limit: id.Limit, from: id.From, fromAgent: id.FromAgent}, nil
}

// CallerAutonomyCapReadOnly returns the strictest autonomy cap applying to the
// current process from its background task ancestry/LOOM_TASK_ID and enclosing
// interactive Agent runs/LOOM_RUN_ID, without migrating metadata or letting an
// unrelated corrupt task record block unaffiliated callers (BG55-02).
func CallerAutonomyCapReadOnly() (level, from string, fromAgent bool, err error) {
	id, err := CallerIdentityReadOnly()
	if err != nil {
		return "", "", false, err
	}
	return id.Limit, id.From, id.FromAgent, nil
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

func taskCapFromOwners(owners []taskCapOwner, claimed string, readOnly bool) (level, from string) {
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
	for _, owner := range owners {
		consider(owner.entry.autonomy, owner.entry.id)
	}
	return level, from
}

func taskCapOf(pid int, claimed string, readOnly bool) (level, from string, err error) {
	owners, broken, err := taskCapIdx.lookup(pid, readOnly)
	if err != nil {
		return "", "", err
	}
	if len(broken) > 0 {
		return "", "", broken[0].err // preserve ListTasks' fail-closed caller check
	}
	level, from = taskCapFromOwners(owners, claimed, readOnly)
	return level, from, nil
}

// TaskPeerCap holds the combined caller-identity (TaskCallerOf) and autonomy-cap
// (TaskCapOf / TaskCapOfReadOnly) resolution from a single incremental lookup.
type TaskPeerCap struct {
	HasCaller bool
	CallerID  string
	CallerRun string
	CallerErr error
	CapLevel  string
	CapFrom   string
	CapErr    error
}

// ResolveTaskPeer resolves both TaskCallerOf and TaskCapOf(ReadOnly) semantics
// for peer in a single incremental index lookup and ancestor walk.
func ResolveTaskPeer(peer int, claimed string, readOnly bool) TaskPeerCap {
	owners, broken, err := taskCapIdx.lookup(peer, readOnly)
	if err != nil {
		return TaskPeerCap{CallerErr: err, CapErr: err}
	}
	var out TaskPeerCap
	if len(broken) > 0 {
		out.CapErr = broken[0].err
		if cerr := brokenCallerError(peer, broken); cerr != nil {
			out.CallerErr = cerr
			return out
		}
	} else {
		out.CapLevel, out.CapFrom = taskCapFromOwners(owners, claimed, readOnly)
	}
	if len(owners) == 0 {
		return out
	}
	for _, owner := range owners[1:] {
		if owner.pid == owners[0].pid && owner.entry.id != owners[0].entry.id {
			out.CallerErr = fmt.Errorf("ambiguous task caller identity at pid %d", owner.pid)
			return out
		}
		if err := taskRunMatches(TaskMeta{ID: owner.entry.id, Run: owner.entry.run}, owners[0].entry.run); err != nil {
			out.CallerErr = fmt.Errorf("ambiguous task caller identity: %w", err)
			return out
		}
	}
	out.HasCaller = true
	out.CallerID = owners[0].entry.id
	out.CallerRun = owners[0].entry.run
	return out
}

type taskProcessOwner struct {
	task TaskMeta
	pid  int
}

// taskProcessOwners is the kernel-backed portion of TaskCapOf, nearest
// first. Environment claims may narrow autonomy, but never establish an
// owner, team or delegation level. Cgroups also identify adopted children.
func taskProcessOwners(pid int, tasks []TaskMeta) []taskProcessOwner {
	type activeTaskPID struct {
		task  TaskMeta
		start string
	}
	byID := make(map[string]TaskMeta, len(tasks))
	byPID := map[int][]activeTaskPID{}
	addPID := func(p int, start string, task TaskMeta) {
		if p > 0 && start != "" {
			byPID[p] = append(byPID[p], activeTaskPID{task: task, start: start})
		}
	}
	for _, task := range tasks {
		if task.ID != "" {
			byID[task.ID] = task
		}
		if !task.Ended() {
			addPID(task.PID, task.ProcessStart, task)
			if task.RunnerPID != task.PID || task.RunnerStart != task.ProcessStart {
				addPID(task.RunnerPID, task.RunnerStart, task)
			}
			addPID(task.ProcessOwnerPID, task.ProcessOwnerStart, task)
		} else {
			if taskCheckPIDAncestryActive(task) {
				addPID(task.RunnerPID, task.RunnerStart, task)
			}
			if taskMutationPIDAncestryActive(task) {
				addPID(task.Mutation.RunnerPID, task.Mutation.RunnerStart, task)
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
		if cg := cgroupTask(pid); cg != "" {
			if task, ok := byID[cg]; ok {
				add(task, pid)
			}
		}
		info, ok := procid.StatMeta(pid)
		if ok && info.Start != "" {
			for _, candidate := range byPID[pid] {
				if candidate.start == info.Start {
					add(candidate.task, pid)
				}
			}
		}
		if !ok || info.PPID == pid {
			break
		}
		pid = info.PPID
	}
	return owners
}

// taskProcessOwnersChecked enforces the same state-dir and unmatched-ancestor
// fail-closed boundaries as taskCapIndex.lookup before recording task parent
// hierarchy and L3 delegation limits.
func taskProcessOwnersChecked(pid int, tasks []TaskMeta) ([]taskProcessOwner, error) {
	ancestors := collectPeerAncestors(pid)
	if pid == os.Getpid() {
		if err := verifySelfAncestorStateDir(ancestors); err != nil {
			return nil, err
		}
		if err := checkOrphanedSelfTaskCgroup(ancestors); err != nil {
			return nil, err
		}
	}
	owners := taskProcessOwners(pid, tasks)
	byID := make(map[string]TaskMeta, len(tasks))
	for _, task := range tasks {
		if task.ID != "" {
			byID[task.ID] = task
		}
	}
	matchedID := make(map[string]bool, len(owners))
	matchedPID := make(map[int]bool, len(owners))
	for _, o := range owners {
		matchedID[o.task.ID] = true
		matchedPID[o.pid] = true
	}
	for _, a := range ancestors {
		if a.cgroup != "" && !matchedID[a.cgroup] {
			return nil, fmt.Errorf("后台任务 %s 的记录不存在或无法核验", a.cgroup)
		}
		if a.runnerID != "" && !matchedPID[a.pid] {
			if a.start != "" {
				if t, ok := byID[a.runnerID]; ok {
					activeMatch := (!t.Ended() && (t.PID == a.pid && t.ProcessStart == a.start ||
						t.RunnerPID == a.pid && t.RunnerStart == a.start ||
						t.ProcessOwnerPID == a.pid && t.ProcessOwnerStart == a.start)) ||
						(taskCheckPIDAncestryActive(t) && t.RunnerPID == a.pid && t.RunnerStart == a.start) ||
						(taskMutationPIDAncestryActive(t) && t.Mutation.RunnerPID == a.pid && t.Mutation.RunnerStart == a.start)
					endedSelfRunner := a.pid == pid && t.Ended() &&
						((t.RunnerPID == a.pid && t.RunnerStart == a.start) ||
							(t.Mutation != nil && t.Mutation.RunnerPID == a.pid && t.Mutation.RunnerStart == a.start))
					if activeMatch || endedSelfRunner {
						continue
					}
				}
			}
			return nil, fmt.Errorf("后台任务 %s 的执行器身份无法核验", a.runnerID)
		}
	}
	return owners, nil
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

func agentWrapperRun(argv []string) (string, bool) {
	if len(argv) < 4 || argv[1] != "_agent" || argv[2] == "" {
		return "", false
	}
	if argv[3] == "--" || (len(argv) >= 5 && argv[3] == "--await-viewer" && argv[4] == "--") {
		return argv[2], true
	}
	return "", false
}

func taskRunnerArgv(argv []string) (string, bool) {
	if len(argv) >= 4 && argv[1] == "task" && (argv[2] == "_run" || argv[2] == "_check" || argv[2] == "_mutate") && argv[3] != "" {
		return argv[3], true
	}
	if len(argv) >= 3 && argv[1] == taskProcessOwnerArg && argv[2] != "" {
		return argv[2], true
	}
	return "", false
}

func taskQueueRunnerArgv(argv []string) (string, bool) {
	if len(argv) == 4 && argv[1] == "task" && (argv[2] == "_run" || argv[2] == "_check") && argv[3] != "" {
		return argv[3], true
	}
	return "", false
}

// IsTrustedTaskRunnerPeer reports whether peer itself (not a descendant) is a
// verified live `task _run <id>` or `task _check <id>` runner matching task
// <id>'s recorded RunnerPID/RunnerStart in this state directory, outside any
// task worker cgroup and enclosing interactive Agent wrapper, and carrying no
// LOOM_TASK_ID or LOOM_RUN_ID caller identity variables.
//
// ControlGate uses this strictly for `task.wake-queue` so finishing runners in
// `argo-runner-*` scopes and check-waiting runners (`waitCheckSlot`) can wake
// the daemon's clean queue waker without opening any other control method.
func IsTrustedTaskRunnerPeer(peer int) bool {
	if peer <= 1 {
		return false
	}
	info, ok := procid.Stat(peer)
	if !ok || info.Zombie || info.Start == "" || info.UID != uint32(os.Getuid()) {
		return false
	}
	taskID, ok := taskQueueRunnerArgv(info.Argv)
	if !ok || !validTaskDirID(taskID) {
		return false
	}
	if cgroupTask(peer) != "" {
		return false
	}
	env, ok := procid.Env(peer, info.Start, envTaskID, "LOOM_RUN_ID")
	if !ok || env[envTaskID] != "" || env["LOOM_RUN_ID"] != "" {
		return false
	}
	ancestors, err := callerAncestors(peer)
	if err != nil {
		return false
	}
	for _, a := range ancestors {
		if cgroupTask(a.PID) != "" {
			return false
		}
		if _, isWrapper := agentWrapperRun(a.Argv); isWrapper {
			return false
		}
		if a.PID != peer {
			if _, isOtherRunner := taskRunnerArgv(a.Argv); isOtherRunner {
				return false
			}
		}
	}
	if peerRuns, err := agentRunsFromPeer(peer, true); err != nil || len(peerRuns) > 0 {
		return false
	}
	meta, err := ReadTaskReadOnly(taskID)
	if err != nil {
		return false
	}
	if meta.ID != taskID || meta.RunnerPID != peer || meta.RunnerStart == "" || meta.RunnerStart != info.Start {
		return false
	}
	return procid.Start(peer) == info.Start
}

func isSystemdUserManager(info procid.Info) bool {
	if info.PPID > 1 || len(info.Argv) < 2 {
		return false
	}
	if filepath.Base(info.Argv[0]) != "systemd" {
		return false
	}
	for _, a := range info.Argv[1:] {
		if a == "--user" {
			return true
		}
	}
	return false
}

func isShellExecutable(argv []string) bool {
	if len(argv) == 0 || argv[0] == "" {
		return false
	}
	base := strings.TrimPrefix(filepath.Base(argv[0]), "-")
	switch base {
	case "sh", "bash", "dash", "zsh", "fish", "ash", "ksh", "csh", "tcsh":
		return true
	}
	return false
}

// isOrphanedChain reports whether ancestors looks like a double-forked /
// reparented process: direct parent is init (PPID <= 1) or systemd --user, or
// a shell sits directly under systemd --user (systemd --user never spawns
// interactive user shells directly).
func isOrphanedChain(ancestors []procid.Info) bool {
	if len(ancestors) == 0 {
		return true
	}
	if ancestors[0].PPID <= 1 {
		return true
	}
	if len(ancestors) >= 2 && isSystemdUserManager(ancestors[1]) {
		return true
	}
	if n := len(ancestors); n >= 3 && isSystemdUserManager(ancestors[n-1]) && isShellExecutable(ancestors[n-2].Argv) {
		return true
	}
	return false
}

// isOrphanedTermScopeChain reports whether ancestors is orphaned inside termUnit
// (an argo-term-*/loom-term-* scope), matching checkOrphanedSelfTaskCgroup:
// find the highest-index ancestor in termUnit and treat it as orphaned whenever
// its PPID <= 1 or its parent is systemd --user, regardless of intermediate
// non-shell wrappers such as python3 or timeout.
func isOrphanedTermScopeChain(ancestors []procid.Info, termUnit string) bool {
	if len(ancestors) == 0 {
		return true
	}
	topIdx := -1
	for i, a := range ancestors {
		if cgroupTermUnit(a.PID) == termUnit {
			topIdx = i
		}
	}
	if topIdx < 0 {
		return isOrphanedChain(ancestors)
	}
	top := ancestors[topIdx]
	if top.PPID <= 1 {
		return true
	}
	if topIdx+1 < len(ancestors) && isSystemdUserManager(ancestors[topIdx+1]) {
		return true
	}
	return false
}

// IsOrphanedParent reports whether parent is init (PID <= 1), a systemd --user
// subreaper, a shell reparented directly under systemd --user, or an unreadable
// parent chain (fail-closed, matching isOrphanedChain).
func IsOrphanedParent(parent int) bool {
	if parent <= 1 {
		return true
	}
	ancestors, err := callerAncestors(parent)
	if err != nil {
		return true
	}
	if len(ancestors) == 0 {
		return true
	}
	if isSystemdUserManager(ancestors[0]) {
		return true
	}
	if n := len(ancestors); n >= 2 && isSystemdUserManager(ancestors[n-1]) && isShellExecutable(ancestors[n-2].Argv) {
		return true
	}
	return false
}

type peerAgentRun struct {
	run      string
	distance int
}

type agentWrapperHit struct {
	run      string
	distance int
	pid      int
	start    string
}

type termScopeCandidate struct {
	info       procid.Info
	wrapperRun string
}

func isDescendantOf(info procid.Info, targetPID int) bool {
	if targetPID <= 1 {
		return false
	}
	ppid := info.PPID
	for n := 0; ppid > 1 && n < maxAncestors; n++ {
		if ppid == targetPID {
			return true
		}
		st, ok := procid.StatMeta(ppid)
		if !ok || st.PPID == ppid {
			return false
		}
		ppid = st.PPID
	}
	return false
}

// isTerminalScopeOwner reports whether info is positioned as an owning
// interactive Agent of terminal scope unit (either the scope root spawned by
// ptyd/herdr-core outside unit, or an in-place promoted wrapper directly under
// the scope's shell chain). This excludes unrelated nested test harnesses
// sharing an inherited plain terminal scope as well as orphaned/reparented
// `_agent` processes (which checkAgentCommandCaller rejects).
func isTerminalScopeOwner(info procid.Info, unit string) bool {
	cur := info
	for n := 0; n < maxAncestors; n++ {
		if cur.PPID <= 1 || cur.PPID == cur.PID {
			return false
		}
		parent, ok := procid.Stat(cur.PPID)
		if !ok {
			if uid, uok := procid.UID(cur.PPID); uok && uid != uint32(os.Getuid()) {
				return true
			}
			return false
		}
		if cgroupTermUnit(cur.PPID) != unit {
			return !isSystemdUserManager(parent)
		}
		if !isShellExecutable(parent.Argv) {
			return false
		}
		cur = parent
	}
	return false
}

// collectTermScopeCandidates inspects peer's argo-term-*/loom-term-* systemd
// user scope (when present) to recover any live owning `_agent` wrapper or
// session runtime process that survived reparenting outside peer's parent chain.
// Descendants of peer (and os.Getpid() when peer != os.Getpid()) are excluded
// so in-place promotion (`argo _auto` calling PeerIdentityReadOnly(parent))
// never self-matches its own starting `_agent` child.
func collectTermScopeCandidates(peer int, ancestorPIDs map[int]int) []termScopeCandidate {
	unit := cgroupTermUnit(peer)
	if unit == "" {
		return nil
	}
	scopeUnit, memberPIDs, err := callTermScopeMembers(peer)
	if err != nil || scopeUnit != unit || !isTerminalScopeUnit(scopeUnit) {
		return nil
	}
	self := os.Getpid()
	seen := make(map[int]bool, len(memberPIDs))
	var out []termScopeCandidate
	for _, mpid := range memberPIDs {
		if mpid <= 1 || seen[mpid] {
			continue
		}
		seen[mpid] = true
		if _, inAnc := ancestorPIDs[mpid]; inAnc {
			continue
		}
		if peer != self && mpid == self {
			continue
		}
		info, ok := procid.Stat(mpid)
		if !ok {
			continue
		}
		if isDescendantOf(info, peer) {
			continue
		}
		if !isTerminalScopeOwner(info, unit) {
			continue
		}
		wrun, _ := agentWrapperRun(info.Argv)
		out = append(out, termScopeCandidate{
			info:       info,
			wrapperRun: wrun,
		})
	}
	return out
}

func agentRunFromPeer(peer int, readOnly bool) (string, error) {
	runs, err := agentRunsFromPeer(peer, readOnly)
	if err != nil || len(runs) == 0 {
		return "", err
	}
	return runs[0], nil
}

type termScopeManifestInfo struct {
	found         bool
	ptydVerified  bool
	livePlainUser bool
	runs          []string
}

func parseTermManifestAgentRun(raw json.RawMessage, label, termID string) (string, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", false, nil
	}
	var meta struct {
		Run string `json:"run"`
	}
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return "", true, fmt.Errorf("解析终端 %s 的 %s 元数据失败：%w", termID, label, err)
	}
	run := strings.TrimSpace(meta.Run)
	if run == "" {
		return "", true, fmt.Errorf("终端 %s 的 %s 元数据缺少 run 标识", termID, label)
	}
	return run, true, nil
}

func livePTYDStart(pid int) (string, bool) {
	if pid <= 1 {
		return "", false
	}
	info, ok := procid.Stat(pid)
	if !ok || info.Start == "" || info.UID != uint32(os.Getuid()) || procid.Zombie(pid) {
		return "", false
	}
	exe := procid.Executable(pid)
	if exe == "" || !binname.IsPath(exe) {
		return "", false
	}
	argv := info.Argv
	if len(argv) == 0 {
		argv = procid.Args(pid)
	}
	if len(argv) != 2 || argv[1] != "ptyd" {
		return "", false
	}
	return info.Start, true
}

func isLivePTYDProcess(pid int) bool {
	_, ok := livePTYDStart(pid)
	return ok
}

// isLivePTYDProcessForStateDir verifies both that pid is a live same-UID
// `argo ptyd` / `loomd ptyd` process and that it actually serves stateDir
// (either by holding the exclusive flock on <stateDir>/ptyd-v1.sock.lock
// with a single link, or via its own XDG_STATE_HOME/HOME resolving to stateDir).
func isLivePTYDProcessForStateDir(pid int, stateDir string) bool {
	if stateDir == "" {
		return false
	}
	start, ok := livePTYDStart(pid)
	if !ok {
		return false
	}
	canonState := canonicalPath(stateDir)
	lockPath := filepath.Join(canonState, "ptyd-v1.sock.lock")
	var st unix.Stat_t
	if unix.Lstat(lockPath, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Nlink == 1 {
		if paths.LockOwnedBy(lockPath, pid, start) {
			return true
		}
	}
	if env, ok := procid.Env(pid, start, "XDG_STATE_HOME", "HOME"); ok {
		if ptydState, err := stateDirFromEnv(env); err == nil && canonicalPath(ptydState) == canonState {
			return true
		}
	}
	return false
}

// isHerdrCoreProcess reports whether info is a herdr-core daemon or terminal
// holder process (`herdr-core` / `hc hold`). A herdr-core holder's own
// XDG_STATE_HOME (<hcState>/xdg-state or shared default) is never ptyd's
// authoritative Argo state directory.
func isHerdrCoreProcess(info procid.Info) bool {
	if info.PID <= 1 {
		return false
	}
	if strings.Contains(info.Name, "herdr-core") {
		return true
	}
	exeBase := ""
	if exe := procid.Executable(info.PID); exe != "" {
		exeBase = filepath.Base(exe)
		if strings.Contains(exeBase, "herdr-core") {
			return true
		}
	}
	argv := info.Argv
	if len(argv) == 0 {
		argv = procid.Args(info.PID)
	}
	arg0Base := ""
	if len(argv) > 0 && argv[0] != "" {
		arg0Base = filepath.Base(argv[0])
		if strings.Contains(arg0Base, "herdr-core") {
			return true
		}
	}
	if info.Name == "hc" || exeBase == "hc" || arg0Base == "hc" {
		for _, arg := range argv[1:] {
			if arg == "hold" || arg == "holder" || arg == "server" {
				return true
			}
		}
	}
	return false
}

var (
	validTermScopeRunID    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,80}$`)
	termScopeLookupUID     = user.LookupId
	termScopeUsePasswdHome = func() bool { return !testing.Testing() && !termScopeTestIsolated }
	termScopeTestIsolated  = false
	// termScopeAncestorBoundary is nil in production builds. Go tests and
	// -tags=argo_test_bin binaries install a boundary predicate so ancestor env
	// inspection stops at the test harness boundary instead of inspecting the
	// outer host shell or `go test` runner.
	termScopeAncestorBoundary func(pid int, start string) bool
)

// SetTermScopeTestIsolatedForTest configures test-binary isolation for
// -tags=argo_test_bin subprocesses so tests never inspect the host passwd
// HomeDir or processes outside the test harness boundary. Production binaries
// never call this function.
func SetTermScopeTestIsolatedForTest(boundary func(pid int, start string) bool) {
	termScopeTestIsolated = true
	termScopeAncestorBoundary = boundary
}

// HasAgentOrTaskInAncestry reports whether pid or any of its ancestors is an
// `_agent` wrapper, a `task _run|_check|_mutate` / `_task-process-owner`
// process, or inside a task/runner systemd scope. Fails closed (returns true)
// when caller ancestry cannot be read.
func HasAgentOrTaskInAncestry(pid int) bool {
	ancestors, err := callerAncestors(pid)
	if err != nil || len(ancestors) == 0 {
		return true
	}
	for _, p := range ancestors {
		if _, ok := agentWrapperRun(p.Argv); ok {
			return true
		}
		if _, ok := taskRunnerArgv(p.Argv); ok {
			return true
		}
		if taskID, runnerUnit := cgroupTaskOrRunner(p.PID); taskID != "" || runnerUnit != "" {
			return true
		}
	}
	return false
}

// readTermScopeManifestAt inspects <stateDir>/ptyd-v1-terminals.json for termID
// to recover any live Agent or released EndedAgent bound to an argo-term-*/
// loom-term-* scope (even after _agent has exited or exec'd /bin/sh), and to
// determine whether termID has a live plain-user-terminal record.
func readTermScopeManifestAt(stateDir, termID string) (termScopeManifestInfo, error) {
	if termID == "" || stateDir == "" {
		return termScopeManifestInfo{}, nil
	}
	path := filepath.Join(stateDir, "ptyd-v1-terminals.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return termScopeManifestInfo{}, nil
		}
		return termScopeManifestInfo{}, fmt.Errorf("读取终端状态清单失败：%w", err)
	}
	var doc struct {
		PID       int `json:"pid"`
		Terminals []struct {
			ID         string          `json:"id"`
			Agent      json.RawMessage `json:"agent,omitempty"`
			EndedAgent json.RawMessage `json:"endedAgent,omitempty"`
		} `json:"terminals"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return termScopeManifestInfo{}, fmt.Errorf("解析终端状态清单失败：%w", err)
	}
	ptydOK := doc.PID > 0 && isLivePTYDProcessForStateDir(doc.PID, stateDir)
	for _, entry := range doc.Terminals {
		if entry.ID != termID {
			continue
		}
		info := termScopeManifestInfo{found: true, ptydVerified: ptydOK}
		agentRun, hasAgent, err := parseTermManifestAgentRun(entry.Agent, "Agent", termID)
		if err != nil {
			return termScopeManifestInfo{}, err
		}
		if hasAgent {
			info.runs = appendUniqueStr(info.runs, agentRun)
		}
		endedRun, hasEnded, err := parseTermManifestAgentRun(entry.EndedAgent, "EndedAgent", termID)
		if err != nil {
			return termScopeManifestInfo{}, err
		}
		if hasEnded {
			info.runs = appendUniqueStr(info.runs, endedRun)
		}
		if !hasAgent && !hasEnded && ptydOK {
			info.livePlainUser = true
		}
		return info, nil
	}
	return termScopeManifestInfo{ptydVerified: ptydOK}, nil
}

// readTermScopeManifest inspects <state>/ptyd-v1-terminals.json for termID to
// recover any live Agent or released EndedAgent bound to an argo-term-*/
// loom-term-* scope (even after _agent has exited or exec'd /bin/sh), and to
// determine whether termID has a live plain-user-terminal record.
func readTermScopeManifest(termID string) (termScopeManifestInfo, error) {
	if termID == "" {
		return termScopeManifestInfo{}, nil
	}
	stateDir, err := paths.StateDir()
	if err != nil {
		return termScopeManifestInfo{}, fmt.Errorf("读取终端状态目录失败：%w", err)
	}
	return readTermScopeManifestAt(stateDir, termID)
}

type resolvedAgentRun struct {
	run         string
	hasManifest bool
	manifest    model.Manifest
}

func readTermScopeSessionManifestAt(stateDir, runID string) (model.Manifest, error) {
	if !validTermScopeRunID.MatchString(runID) {
		return model.Manifest{}, fmt.Errorf("invalid run id %q", model.OneLine(runID))
	}
	path := filepath.Join(stateDir, "sessions", runID, "manifest.json")
	info, err := os.Lstat(path)
	if err != nil {
		return model.Manifest{}, err
	}
	if !info.Mode().IsRegular() {
		return model.Manifest{}, fmt.Errorf("%s is not a regular file", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return model.Manifest{}, err
	}
	var m model.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return model.Manifest{}, err
	}
	if m.ID != runID {
		return model.Manifest{}, errors.New("manifest run id does not match directory")
	}
	return m, nil
}

func inspectTermScopeStateDir(stateDir, termID string) ([]resolvedAgentRun, termScopeManifestInfo, error) {
	manifestInfo, err := readTermScopeManifestAt(stateDir, termID)
	if err != nil {
		return nil, termScopeManifestInfo{}, err
	}
	runIDs := append([]string(nil), manifestInfo.runs...)
	sessionsDir := filepath.Join(stateDir, "sessions")
	entries, err := os.ReadDir(sessionsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, termScopeManifestInfo{}, fmt.Errorf("读取终端关联会话目录失败：%w", err)
	}
	for _, e := range entries {
		if !e.IsDir() || !validTermScopeRunID.MatchString(e.Name()) {
			continue
		}
		rtPath := filepath.Join(sessionsDir, e.Name(), "runtime.json")
		b, rerr := os.ReadFile(rtPath)
		if rerr != nil {
			continue
		}
		var rt model.Runtime
		if json.Unmarshal(b, &rt) != nil {
			continue
		}
		if rt.TerminalID == termID {
			runIDs = appendUniqueStr(runIDs, e.Name())
		}
	}
	if len(runIDs) == 0 {
		return nil, manifestInfo, nil
	}
	runs := make([]resolvedAgentRun, 0, len(runIDs))
	for _, runID := range runIDs {
		m, merr := readTermScopeSessionManifestAt(stateDir, runID)
		if merr != nil {
			return nil, termScopeManifestInfo{}, fmt.Errorf("读取终端 %s 关联的 Agent %s：%w", termID, runID, merr)
		}
		runs = append(runs, resolvedAgentRun{
			run:         runID,
			hasManifest: true,
			manifest:    m,
		})
	}
	manifestInfo.livePlainUser = false
	return runs, manifestInfo, nil
}

// stateDirVerifiedByPTYD reports whether stateDir's ptyd-v1-terminals.json is a
// regular file naming a live same-UID ptyd process that actually serves stateDir
// (holding its exclusive ptyd-v1.sock.lock or carrying stateDir in its env).
func stateDirVerifiedByPTYD(stateDir string) bool {
	if stateDir == "" {
		return false
	}
	path := filepath.Join(stateDir, "ptyd-v1-terminals.json")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var doc struct {
		PID int `json:"pid"`
	}
	if json.Unmarshal(data, &doc) != nil || doc.PID <= 0 {
		return false
	}
	return isLivePTYDProcessForStateDir(doc.PID, stateDir)
}

// mergeManifestAutonomy combines two manifests observed for the same run ID so
// neither state directory can weaken the other's autonomy cap. Any non-empty
// invalid autonomy is preserved so applyManifest fails closed.
func mergeManifestAutonomy(prev, next model.Manifest) model.Manifest {
	if prev.Autonomy != "" && !ValidAutonomy(prev.Autonomy) {
		return prev
	}
	if next.Autonomy != "" && !ValidAutonomy(next.Autonomy) {
		return next
	}
	pa := prev.Autonomy
	if pa == "" {
		pa = AutonomyFull
	}
	na := next.Autonomy
	if na == "" {
		na = AutonomyFull
	}
	merged := prev
	merged.Autonomy = stricterAutonomy(pa, na)
	return merged
}

func termScopeAuthoritativeStateDirs(ancestors []procid.Info, termUnit string) (ancestorDirs, passwdDirs []string, scopeParentReadable bool) {
	topIdx := -1
	for i, a := range ancestors {
		if cgroupTermUnit(a.PID) == termUnit {
			topIdx = i
		}
	}
	uid := uint32(os.Getuid())
	seen := map[string]bool{}
	allowAncestor := func(a procid.Info) bool {
		if testing.Testing() || termScopeTestIsolated {
			if termScopeAncestorBoundary == nil {
				return false
			}
			return termScopeAncestorBoundary(a.PID, a.Start)
		}
		return true
	}
	envStateDir := func(a procid.Info) (string, bool) {
		if a.PID <= 1 || a.UID != uid || !allowAncestor(a) || isHerdrCoreProcess(a) {
			return "", false
		}
		env, ok := procid.Env(a.PID, a.Start, "XDG_STATE_HOME", "HOME")
		if !ok {
			return "", false
		}
		dir, err := stateDirFromEnv(env)
		if err != nil || dir == "" {
			return "", false
		}
		return canonicalPath(dir), true
	}
	addCanon := func(dst *[]string, canon string) bool {
		if canon == "" {
			return false
		}
		if !seen[canon] {
			seen[canon] = true
			*dst = append(*dst, canon)
		}
		return true
	}
	if topIdx >= 0 && topIdx+1 < len(ancestors) {
		parent := ancestors[topIdx+1]
		if !isSystemdUserManager(parent) && !isHerdrCoreProcess(parent) {
			if canon, ok := envStateDir(parent); ok {
				scopeParentReadable = addCanon(&ancestorDirs, canon)
			}
		}
	}
	self := os.Getpid()
	// Never collect arbitrary caller-spawned intermediate subshells inside
	// termUnit (ancestors[1..topIdx-1]); only inspect topScopedAncestor
	// (ancestors[topIdx]) when verified by live ptyd lock/env ownership.
	if topIdx >= 1 && ancestors[topIdx].PID != self {
		if canon, ok := envStateDir(ancestors[topIdx]); ok && stateDirVerifiedByPTYD(canon) {
			addCanon(&ancestorDirs, canon)
		}
	}
	if termScopeUsePasswdHome() {
		if u, err := termScopeLookupUID(strconv.Itoa(os.Getuid())); err == nil && u != nil && u.HomeDir != "" && filepath.IsAbs(u.HomeDir) {
			canon := canonicalPath(filepath.Join(u.HomeDir, ".local", "state", "loom"))
			if !seen[canon] {
				seen[canon] = true
				passwdDirs = append(passwdDirs, canon)
			}
		}
	}
	return ancestorDirs, passwdDirs, scopeParentReadable
}

// isVerifiedOwnTaskRunner reports whether peer itself is a kernel-verified live
// `task _run|_check|_mutate` runner whose PID/Start matches meta.json in this
// state directory, outside any task worker cgroup and carrying no LOOM_TASK_ID
// or LOOM_RUN_ID claims. On hosts without systemd-run, detached task runners
// stay in their originating shell's terminal scope after reparenting; when that
// scope is not bound to any Agent run, a verified runner must remain operable.
func isVerifiedOwnTaskRunner(peer int, self procid.Info) bool {
	if peer <= 1 || self.PID != peer || self.Start == "" {
		return false
	}
	taskID, ok := taskRunnerArgv(self.Argv)
	if !ok || !validTaskDirID(taskID) {
		return false
	}
	if cgroupTask(peer) != "" {
		return false
	}
	env, ok := procid.Env(peer, self.Start, envTaskID, "LOOM_RUN_ID")
	if !ok || env[envTaskID] != "" || env["LOOM_RUN_ID"] != "" {
		return false
	}
	meta, err := ReadTaskReadOnly(taskID)
	if err != nil || meta.ID != taskID {
		return false
	}
	if meta.RunnerPID == peer && meta.RunnerStart != "" && meta.RunnerStart == self.Start {
		return true
	}
	if meta.Mutation != nil && meta.Mutation.RunnerPID == peer && meta.Mutation.RunnerStart != "" && meta.Mutation.RunnerStart == self.Start {
		return true
	}
	return false
}

// agentRunsFromPeer returns all verified interactive Agent runs bound to peer's
// ancestry and, when peer is inside an argo-term-<termID>.scope /
// loom-term-<termID>.scope, any live scope wrapper, <state>/ptyd-v1-terminals.json
// Agent/EndedAgent record, or sessions/<run>/runtime.json TerminalID bound to
// <termID> (ordered nearest-first). Any nested `_agent` wrapper argv is rejected
// as ambiguous, any single `_agent` wrapper must match both a readable manifest
// and a live runtime PID/ProcessStart, and orphaned peers in a terminal scope
// without a live plain-user-terminal record fail closed.
func agentRunsFromPeer(peer int, readOnly bool) ([]string, error) {
	resolved, err := agentRunsFromPeerResolved(peer, readOnly)
	if err != nil || len(resolved) == 0 {
		return nil, err
	}
	out := make([]string, len(resolved))
	for i, r := range resolved {
		out[i] = r.run
	}
	return out, nil
}

func agentRunsFromPeerResolved(peer int, readOnly bool) ([]resolvedAgentRun, error) {
	ancestors, err := callerAncestors(peer)
	if err != nil {
		return nil, err
	}
	hasVerifiedEnclosingAncestor := false
	if peer == os.Getpid() {
		if err := verifySelfAncestorStateDirInfo(ancestors); err != nil {
			return nil, err
		}
		for _, p := range ancestors {
			if p.PID == peer {
				continue
			}
			wrapperRun, _ := agentWrapperRun(p.Argv)
			runnerID, _ := taskRunnerArgv(p.Argv)
			if _, _, ok := enclosingArgoAncestorLabel(wrapperRun, runnerID); ok {
				hasVerifiedEnclosingAncestor = true
				break
			}
		}
	}
	byPID := make(map[int]int, len(ancestors))
	var wrapperHits []agentWrapperHit
	for distance, p := range ancestors {
		byPID[p.PID] = distance
		// argv is restrictive evidence only. It cannot grant a run: a
		// readable manifest and matching runtime PID/start are still required.
		if run, ok := agentWrapperRun(p.Argv); ok {
			wrapperHits = append(wrapperHits, agentWrapperHit{run: run, distance: distance, pid: p.PID, start: p.Start})
		}
	}
	termUnit := cgroupTermUnit(peer)
	termID, inTermScope := termScopeID(termUnit)
	scopeCandidates := collectTermScopeCandidates(peer, byPID)
	var scopeByPID map[int]procid.Info
	if len(scopeCandidates) > 0 {
		scopeByPID = make(map[int]procid.Info, len(scopeCandidates))
		for _, c := range scopeCandidates {
			scopeByPID[c.info.PID] = c.info
			if c.wrapperRun != "" {
				if peer == os.Getpid() {
					if err := verifyEnclosingAncestorStateDir(c.info.PID, c.info.Start, "Agent", c.wrapperRun); err != nil {
						return nil, err
					}
					hasVerifiedEnclosingAncestor = true
				}
				wrapperHits = append(wrapperHits, agentWrapperHit{
					run:      c.wrapperRun,
					distance: maxAncestors,
					pid:      c.info.PID,
					start:    c.info.Start,
				})
			}
		}
	}
	if len(wrapperHits) > 1 {
		names := make([]string, len(wrapperHits))
		for i, h := range wrapperHits {
			names[i] = h.run
		}
		return nil, fmt.Errorf("ambiguous nested Agent wrappers in caller ancestry: %s", strings.Join(names, ", "))
	}
	var termManifest termScopeManifestInfo
	callerStateDir := ""
	if inTermScope {
		if sd, sdErr := paths.StateDir(); sdErr == nil {
			callerStateDir = canonicalPath(sd)
		}
		termManifest, err = readTermScopeManifest(termID)
		if err != nil {
			return nil, err
		}
	}
	authManifestByRun := map[string]model.Manifest{}
	authMatchedRuns := map[string]bool{}
	var authCheckDirs []string
	livePlainByDir := map[string]bool{}
	callerDirVerified := true
	orphanedSelf := false
	verifiedOwnTaskRunner := false
	isTestIsolated := testing.Testing() || termScopeTestIsolated
	if inTermScope && peer == os.Getpid() {
		orphanedSelf = isOrphanedTermScopeChain(ancestors, termUnit)
		verifiedOwnTaskRunner = len(ancestors) > 0 && isVerifiedOwnTaskRunner(peer, ancestors[0])
		ancestorDirs, passwdDirs, scopeParentReadable := termScopeAuthoritativeStateDirs(ancestors, termUnit)
		inspectAuthDir := func(d string, fromPasswd, fromScopeParent bool) error {
			if d == "" || d == callerStateDir {
				return nil
			}
			extRuns, extManifest, ierr := inspectTermScopeStateDir(d, termID)
			if ierr != nil {
				return ierr
			}
			livePlainByDir[d] = extManifest.livePlainUser
			// Only accept runs from verified authoritative directories (passwd
			// HomeDir, scopeParent outside termUnit, or a state dir owned by a
			// live ptyd). Never trust arbitrary in-scope subshell XDG_STATE_HOME
			// even when !orphanedSelf.
			dirTrusted := fromPasswd || fromScopeParent || extManifest.ptydVerified
			if !dirTrusted {
				return nil
			}
			for _, r := range extRuns {
				if prev, ok := authManifestByRun[r.run]; ok {
					authManifestByRun[r.run] = mergeManifestAutonomy(prev, r.manifest)
				} else {
					authManifestByRun[r.run] = r.manifest
				}
				authMatchedRuns[r.run] = true
			}
			return nil
		}
		for i, d := range ancestorDirs {
			if err := inspectAuthDir(d, false, scopeParentReadable && i == 0); err != nil {
				return nil, err
			}
		}
		for _, d := range passwdDirs {
			if err := inspectAuthDir(d, true, false); err != nil {
				return nil, err
			}
		}
		if scopeParentReadable && len(ancestorDirs) > 0 {
			authCheckDirs = []string{ancestorDirs[0]}
		} else {
			authCheckDirs = append(authCheckDirs, ancestorDirs...)
			authCheckDirs = append(authCheckDirs, passwdDirs...)
		}
		callerMatchesScopeParent := scopeParentReadable && len(ancestorDirs) > 0 && callerStateDir != "" && callerStateDir == ancestorDirs[0]
		callerMatchesTopScopedAncestor := !orphanedSelf && !scopeParentReadable && len(ancestorDirs) > 0 && callerStateDir != "" && callerStateDir == ancestorDirs[0]
		callerMatchesPasswd := callerStateDir != "" && slices.Contains(passwdDirs, callerStateDir)
		callerDirVerified = hasVerifiedEnclosingAncestor ||
			termManifest.ptydVerified ||
			callerMatchesScopeParent ||
			(callerMatchesPasswd && (!scopeParentReadable || callerMatchesScopeParent)) ||
			(callerMatchesTopScopedAncestor && isTestIsolated) ||
			(isTestIsolated && len(authCheckDirs) == 0 && !orphanedSelf)
	}
	const authTermRecordDistance = -1
	const termRecordDistance = maxAncestors + 2
	nearest := termRecordDistance + 1
	matchedByRun := map[string]int{}
	recordMatch := func(run string, distance int) {
		if prev, ok := matchedByRun[run]; !ok || distance < prev {
			matchedByRun[run] = distance
		}
		if distance < nearest {
			nearest = distance
		}
	}
	for run := range authMatchedRuns {
		recordMatch(run, authTermRecordDistance)
	}
	if callerDirVerified {
		list, manifest := store.ListChecked, store.Manifest
		if readOnly {
			list, manifest = store.ListReadOnly, store.ManifestReadOnly
		}
		runs, broken, err := list()
		if err != nil {
			return nil, fmt.Errorf("读取 Agent caller 列表：%w", err)
		}
		var failed error
		failureDistance := termRecordDistance + 1
		refuse := func(distance int, err error) {
			if distance < failureDistance {
				failed, failureDistance = err, distance
			}
		}
		for _, c := range broken {
			rt, err := readWrapperProcessCached(c.Run)
			if err != nil {
				continue
			}
			if rt.alive() {
				if distance, owned := byPID[rt.PID]; owned && ancestors[distance].Start == rt.ProcessStart {
					refuse(distance, c)
				} else if info, inScope := scopeByPID[rt.PID]; inScope && info.Start == rt.ProcessStart {
					refuse(maxAncestors, c)
				}
			}
			if inTermScope && rt.TerminalID == termID {
				refuse(termRecordDistance, c)
			}
		}
		for _, m := range runs {
			rt, err := readWrapperProcessCached(m.ID)
			if err != nil {
				continue // checked below if this run is named by an ancestor, scope wrapper, or terminal manifest
			}
			if rt.alive() {
				if distance, owned := byPID[rt.PID]; owned && ancestors[distance].Start == rt.ProcessStart {
					recordMatch(m.ID, distance)
					continue
				} else if info, inScope := scopeByPID[rt.PID]; inScope && info.Start == rt.ProcessStart {
					recordMatch(m.ID, maxAncestors)
					continue
				}
			}
			if inTermScope && rt.TerminalID == termID {
				recordMatch(m.ID, termRecordDistance)
			}
		}
		for _, runID := range termManifest.runs {
			if _, err := manifest(runID); err != nil {
				return nil, fmt.Errorf("读取终端 %s 关联的 Agent %s：%w", termID, runID, err)
			}
			recordMatch(runID, termRecordDistance)
		}
		var wrapperFailed error
		for _, h := range wrapperHits {
			if _, err := manifest(h.run); err != nil {
				wrapperFailed = fmt.Errorf("读取 Agent caller %s：%w", h.run, err)
				continue
			}
			rt, err := readWrapperProcessCached(h.run)
			if err != nil {
				wrapperFailed = fmt.Errorf("读取 Agent caller %s：%w", h.run, err)
			} else if rt.PID != h.pid || rt.ProcessStart != h.start || !rt.alive() {
				wrapperFailed = fmt.Errorf("Agent caller %s 的进程身份无法确认", h.run)
			} else {
				recordMatch(h.run, h.distance)
			}
		}
		if wrapperFailed != nil {
			return nil, wrapperFailed
		}
		if failed != nil && failureDistance <= nearest {
			return nil, failed
		}
	}
	if len(matchedByRun) == 0 {
		if inTermScope && isOrphanedTermScopeChain(ancestors, termUnit) &&
			(len(ancestors) == 0 || !isVerifiedOwnTaskRunner(peer, ancestors[0])) {
			// When peer == os.Getpid() is orphaned inside a terminal scope, no
			// enclosing ancestor exists to verify XDG_STATE_HOME against, so a
			// caller-forged XDG_STATE_HOME/ptyd-v1-terminals.json must never grant
			// livePlainUser=true; fail closed when no verified run was recovered.
			if peer == os.Getpid() || !termManifest.livePlainUser {
				return nil, fmt.Errorf("孤立终端进程（%s）无法核验所属终端与权限", termUnit)
			}
		}
		if inTermScope && peer == os.Getpid() && !verifiedOwnTaskRunner {
			verifiedPlain := termManifest.livePlainUser
			if !verifiedPlain {
				for _, d := range authCheckDirs {
					if d != "" && d != callerStateDir && livePlainByDir[d] {
						verifiedPlain = true
						break
					}
				}
			}
			if !verifiedPlain {
				for _, d := range authCheckDirs {
					if d != "" && d != callerStateDir {
						return nil, fmt.Errorf("终端 %s 的状态目录与终端服务不一致，无法核验权限", termID)
					}
				}
				if !(isTestIsolated && len(authCheckDirs) == 0 && !termManifest.found) {
					return nil, fmt.Errorf("无法核验终端 %s 的所属状态与权限", termID)
				}
			}
		}
		return nil, nil
	}
	matches := make([]peerAgentRun, 0, len(matchedByRun))
	for run, dist := range matchedByRun {
		matches = append(matches, peerAgentRun{run: run, distance: dist})
	}
	sort.Slice(matches, func(i, j int) bool {
		if matches[i].distance != matches[j].distance {
			return matches[i].distance < matches[j].distance
		}
		return matches[i].run < matches[j].run
	})
	out := make([]resolvedAgentRun, len(matches))
	for i, m := range matches {
		r := resolvedAgentRun{run: m.run}
		if mf, ok := authManifestByRun[m.run]; ok {
			r.hasManifest = true
			r.manifest = mf
		}
		out[i] = r
	}
	return out, nil
}

// VerifyAgentRunCaller performs a fast O(ancestor-depth), zero-fork, zero-fsync
// kernel caller check for `argo hook` and `argo statusline` targeting targetRun.
// It rejects background tasks (env, cgroup, or runner/owner argv), orphaned or
// reparented processes, nested or foreign `_agent` wrappers, and unverified
// `_agent <targetRun>` wrappers. When no `_agent` wrapper appears in ancestry,
// it checks targetRun's runtime.json via readWrapperProcessCached: returning
// nil only when runtime.json does not exist (preserving unit/benchmark tests
// without runtime.json), failing closed on any read/parse error, and requiring
// a live runtime.json whose PID/ProcessStart matches an ancestor in ancestors.
func VerifyAgentRunCaller(peer int, targetRun, claimedTask string) error {
	if claimedTask != "" {
		return fmt.Errorf("后台任务 %s 不能向 Agent %s 写入事件", claimedTask, targetRun)
	}
	if peer <= 1 {
		return fmt.Errorf("无法确认 caller 进程 %d 的身份", peer)
	}
	ancestors, err := callerAncestors(peer)
	if err != nil {
		return err
	}
	if len(ancestors) == 0 {
		return fmt.Errorf("无法确认 caller 进程 %d 的身份", peer)
	}
	if isOrphanedChain(ancestors) {
		return fmt.Errorf("孤儿进程不能向 Agent %s 写入事件", targetRun)
	}
	if termUnit := cgroupTermUnit(peer); termUnit != "" && isOrphanedTermScopeChain(ancestors, termUnit) {
		return fmt.Errorf("孤儿进程不能向 Agent %s 写入事件", targetRun)
	}
	if peer == os.Getpid() {
		if err := verifySelfAncestorStateDirInfo(ancestors); err != nil {
			return err
		}
	}
	var matchedWrapper *procid.Info
	wrapperCount := 0
	for i := range ancestors {
		p := ancestors[i]
		if taskID, runnerUnit := cgroupTaskOrRunner(p.PID); taskID != "" {
			return fmt.Errorf("后台任务 %s 不能向 Agent %s 写入事件", taskID, targetRun)
		} else if runnerUnit != "" {
			return fmt.Errorf("后台任务执行器（%s）不能向 Agent %s 写入事件", runnerUnit, targetRun)
		}
		if taskID, ok := taskRunnerArgv(p.Argv); ok {
			return fmt.Errorf("后台任务 %s 不能向 Agent %s 写入事件", taskID, targetRun)
		}
		if run, ok := agentWrapperRun(p.Argv); ok {
			wrapperCount++
			if wrapperCount > 1 {
				return fmt.Errorf("检测到嵌套的 Agent 包装进程，拒绝向 Agent %s 写入事件", targetRun)
			}
			if run != targetRun {
				return fmt.Errorf("Agent %s 不能向另一个 Agent %s 写入事件", run, targetRun)
			}
			matchedWrapper = &ancestors[i]
		}
	}
	if targetRun == "" {
		return errors.New("LOOM_RUN_ID is missing")
	}
	if matchedWrapper != nil {
		rt, err := readWrapperProcessCached(targetRun)
		if err != nil {
			return fmt.Errorf("读取 Agent %s 的运行状态失败：%w", targetRun, err)
		}
		if !rt.alive() || rt.PID != matchedWrapper.PID || rt.ProcessStart != matchedWrapper.Start {
			return fmt.Errorf("Agent %s 的包装进程身份无法确认", targetRun)
		}
		return nil
	}
	rt, err := readWrapperProcessCached(targetRun)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("读取 Agent %s 的运行状态失败：%w", targetRun, err)
	}
	if !rt.alive() {
		return fmt.Errorf("Agent %s 的包装进程身份无法确认", targetRun)
	}
	for _, p := range ancestors {
		if p.PID == rt.PID && p.Start == rt.ProcessStart {
			return nil
		}
	}
	return fmt.Errorf("调用方不属于 Agent %s 的包装进程树，拒绝写入事件", targetRun)
}

func brokenCallerError(peer int, broken []taskReadProblem) error {
	if len(broken) == 0 {
		return nil
	}
	ancestors, err := callerAncestors(peer)
	if err != nil {
		return err
	}
	for _, p := range ancestors {
		scoped := cgroupTask(p.PID)
		runner, _ := taskRunnerArgv(p.Argv)
		for _, problem := range broken {
			if problem.id == scoped || problem.id == runner {
				return problem.err
			}
		}
	}
	return nil
}

// verifiedTaskCapOwners returns kernel-backed task owners without letting
// an environment claim establish identity. A damaged record is fatal only when
// the caller's scope or runner says it may own that record.
func verifiedTaskCapOwners(peer int) ([]taskCapOwner, error) {
	owners, broken, err := taskCapIdx.lookup(peer, true)
	if err != nil {
		return nil, err
	}
	if err := brokenCallerError(peer, broken); err != nil {
		return nil, err
	}
	return owners, nil
}

// TaskCallerOf returns the nearest kernel-backed task owner. Environment
// claims can narrow capabilities, but cannot establish a task or workspace.
func TaskCallerOf(peer int) (*TaskMeta, error) {
	owners, err := verifiedTaskCapOwners(peer)
	if err != nil {
		return nil, err
	}
	if len(owners) == 0 {
		return nil, nil
	}
	for _, owner := range owners[1:] {
		if owner.pid == owners[0].pid && owner.entry.id != owners[0].entry.id {
			return nil, fmt.Errorf("ambiguous task caller identity at pid %d", owner.pid)
		}
		if err := taskRunMatches(TaskMeta{ID: owner.entry.id, Run: owner.entry.run}, owners[0].entry.run); err != nil {
			return nil, fmt.Errorf("ambiguous task caller identity: %w", err)
		}
	}
	if full, err := ReadTaskReadOnly(owners[0].entry.dirID); err == nil {
		return &full, nil
	}
	meta := owners[0].entry.toOwnerMeta()
	return &meta, nil
}

// TaskExecutionFromPeer returns the nearest task execution that owns peer by
// cgroup or exact process ancestry. LOOM_TASK_ID is deliberately not an input:
// a caller can narrow its autonomy with that variable, but cannot use it to
// attribute a newly created resource to another execution.
func TaskExecutionFromPeer(peer int) (TaskMeta, bool, error) {
	owners, err := verifiedTaskCapOwners(peer)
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
	if nearest.entry.id == "" {
		return TaskMeta{}, false, fmt.Errorf("task creator at pid %d has an empty execution id", nearest.pid)
	}
	for _, owner := range owners[1:] {
		if owner.pid == nearest.pid && owner.entry.id != nearest.entry.id {
			return TaskMeta{}, false, fmt.Errorf("ambiguous task creator identity at pid %d", nearest.pid)
		}
	}
	if full, err := ReadTaskReadOnly(nearest.entry.dirID); err == nil {
		return full, true, nil
	}
	return nearest.entry.toOwnerMeta(), true, nil
}

// A task without a lead still has a verified caller identity. Only an
// unaffiliated terminal can select arbitrary teams.
func verifiedTaskRun(peer int) (string, bool, error) {
	owners, err := verifiedTaskCapOwners(peer)
	if err != nil {
		return "", false, err
	}
	if len(owners) == 0 {
		run, err := AgentRunFromPeerReadOnly(peer)
		return run, run != "", err
	}
	run := owners[0].entry.run
	for _, owner := range owners[1:] {
		if err := taskRunMatches(TaskMeta{ID: owner.entry.id, Run: owner.entry.run}, run); err != nil {
			return "", false, fmt.Errorf("ambiguous task caller identity: %w", err)
		}
	}
	return run, true, nil
}

// TaskRunIdentity checks message callers before interpreting the requested
// team. An unaffiliated user may explicitly select a run; an environment
// claim alone is never evidence of membership.
func TaskRunIdentity(peer int, explicit, claimed string) (string, error) {
	if explicit != "" && claimed != "" && explicit != claimed {
		return "", fmt.Errorf("--run cannot override the current LOOM_RUN_ID")
	}
	run, known, err := verifiedTaskRun(peer)
	if err != nil {
		return "", err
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

type callerCap struct {
	limit     string
	from      string
	fromAgent bool
}

func (c callerCap) restricted() bool {
	return c.limit != "" && c.limit != AutonomyFull
}

// checkTargetAutonomy enforces BG1-04 for task-level mutations (review, stop,
// check cancel, ack): unaffiliated callers and full-autonomy callers
// (limit == "" or limit == AutonomyFull) short-circuit so legacy/empty-autonomy
// records remain operable; restricted callers must satisfy
// autonomyWithin(target.Autonomy, c.limit) and fail closed on empty/invalid
// target autonomy.
func (c *callerCap) checkTargetAutonomy(action string, target TaskMeta) error {
	if c == nil || !c.restricted() {
		return nil
	}
	if autonomyWithin(target.Autonomy, c.limit) {
		return nil
	}
	targetLevel := target.Autonomy
	if !ValidAutonomy(targetLevel) {
		targetLevel = "未知/未声明"
	}
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能%s（目标任务 %s 的自主级别为 %s）", c.from, c.limit, action, model.OneLine(target.ID), targetLevel)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能%s（目标任务 %s 的自主级别为 %s）", c.from, c.limit, action, model.OneLine(target.ID), targetLevel)
}

func (c *callerCap) checkReadonlyMutation(action string) error {
	if c == nil || c.limit != AutonomyReadonly {
		return nil
	}
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能%s（readonly 不能修改任务审查状态）", c.from, c.limit, action)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能%s（readonly 不能修改任务审查状态）", c.from, c.limit, action)
}

// capTaskAutonomyWithCap applies callerTaskCap to a requested level and returns
// the resolved caller cap so callers can also gate explicit --check commands
// without re-walking process ancestry.
func capTaskAutonomyWithCap(requested string) (string, callerCap, error) {
	limit, from, fromAgent, err := callerTaskCap()
	c := callerCap{limit: limit, from: from, fromAgent: fromAgent}
	if err != nil || limit == "" {
		return requested, c, err
	}
	if requested == "" {
		return limit, c, nil
	}
	if !autonomyWithin(requested, limit) {
		hint := "--autonomy " + limit
		if limit != AutonomyReadonly {
			hint += " 或 readonly"
		}
		if fromAgent {
			return "", c, fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能派出或续跑自主级别 %s 的任务：它多出%s；改用 %s", from, limit, requested, autonomyExtra(requested, limit), hint)
		}
		return "", c, fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能派出或续跑自主级别 %s 的任务：它多出%s；改用 %s", from, limit, requested, autonomyExtra(requested, limit), hint)
	}
	return requested, c, nil
}

// capTaskAutonomy applies callerTaskCap to a requested level: an unspecified
// level takes the caller's, one with any capability the caller lacks is
// refused (BG78-01: workspace from workspace-shell adds sub-agents).
func capTaskAutonomy(requested string) (string, error) {
	level, _, err := capTaskAutonomyWithCap(requested)
	return level, err
}

// checkCallerExplicitCheck prevents a capped worker or restricted interactive
// Agent from running arbitrary unsandboxed host commands through an explicit
// --check (CheckSourceTask) or race --check. Explicit opt-out (--check ""),
// omitted --check, and inherited repo/role defaults remain allowed and stay
// governed by D76 (CheckAwaitsConfirm / checkSandboxed).
func checkCallerExplicitCheck(c callerCap, check *TaskCheckSpec, race *TaskRace) error {
	if c.limit == "" || c.limit == AutonomyFull {
		return nil
	}
	explicitTaskCheck := check != nil && strings.TrimSpace(check.Command) != "" &&
		check.Source != CheckSourceRepo && check.Source != CheckSourceRole
	explicitRaceCheck := race != nil && strings.TrimSpace(race.Check) != ""
	if !explicitTaskCheck && !explicitRaceCheck {
		return nil
	}
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能通过 --check 运行自定义复核命令；去掉 --check，或由用户自行确认仓库/角色默认复核", c.from, c.limit)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能通过 --check 运行自定义复核命令；去掉 --check，或由用户自行确认仓库/角色默认复核", c.from, c.limit)
}

// checkCallerConfirmCheck prevents a capped worker or restricted interactive
// Agent from bypassing D76 by confirming an awaiting default check (which runs
// unsandboxed as the user). Unaffiliated user terminals, loomd serve HTTP
// handlers, and full-autonomy callers remain allowed (with team scoping
// enforced separately).
func checkCallerConfirmCheck(c callerCap) error {
	if c.limit == "" || c.limit == AutonomyFull {
		return nil
	}
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能确认运行复核命令；请由用户自行确认", c.from, c.limit)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能确认运行复核命令；请由用户自行确认", c.from, c.limit)
}

// checkCallerFullAutonomyReadOnly rejects restricted background tasks and
// restricted interactive Agents (readonly, workspace, workspace-shell) from
// WriteGlobal/Destructive task worktree/merge/race-pick mutations and from
// triggering unsandboxed repo archive hooks (D76). Uses callerTaskCapReadOnly
// so unaffiliated human terminals and loomd serve HTTP handlers remain BG55-02
// safe (no metadata migration and unrelated corrupt task records do not block
// them), while full-autonomy callers remain allowed subject to team scoping.
func (c callerCap) fullAutonomyRefusal(action string) error {
	if c.limit == "" || c.limit == AutonomyFull {
		return nil
	}
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），无权%s；请由用户或 full 自主级别的负责人执行", c.from, c.limit, action)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），无权%s；请由用户或 full 自主级别的负责人执行", c.from, c.limit, action)
}

func checkCallerFullAutonomyReadOnly(action string) error {
	c, err := callerTaskCapReadOnly()
	if err != nil {
		return err
	}
	return c.fullAutonomyRefusal(action)
}

// checkCallerWorktreeCreate prevents a readonly background task or readonly
// interactive Agent from mutating Git refs/worktrees (or fast-forwarding the
// local default branch) via `task start --worktree` or `task race start`.
// Uncapped callers (human terminals, loomd serve HTTP, full-autonomy Agents)
// remain allowed to launch readonly tasks/races in new worktrees.
func checkCallerWorktreeCreate(c callerCap, isRace bool) error {
	if c.limit != AutonomyReadonly {
		return nil
	}
	op := "通过 --worktree 创建工作树"
	if isRace {
		op = "创建同题比较工作树"
	}
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能%s（readonly 不能修改 Git 分支或工作树）", c.from, c.limit, op)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能%s（readonly 不能修改 Git 分支或工作树）", c.from, c.limit, op)
}

// checkCallerWorktreeInit prevents a capped worker or restricted interactive
// Agent from bypassing D76 / `argo worktree setup run` by triggering an
// unsandboxed repo `worktree-setup` `init` command via `task start --worktree`
// or `task race start`. Unreadable worktree-setup.json fails closed before any
// Git/worktree mutation.
func checkCallerWorktreeInit(c callerCap, workdir string, isRace bool) error {
	if c.limit == "" || c.limit == AutonomyFull {
		return nil
	}
	cfg, _, err := worktreesetup.LoadConfig(workdir)
	if err != nil {
		if errors.Is(err, worktreesetup.ErrNotRepository) || errors.Is(err, worktreesetup.ErrInvalid) {
			return nil
		}
		return err
	}
	if strings.TrimSpace(cfg.Init) == "" {
		return nil
	}
	if isRace {
		if c.fromAgent {
			return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能在配置了仓库初始化命令（worktree-setup init）的仓库中启动同题比较；请由用户执行", c.from, c.limit)
		}
		return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能在配置了仓库初始化命令（worktree-setup init）的仓库中启动同题比较；请由用户执行", c.from, c.limit)
	}
	if c.fromAgent {
		return fmt.Errorf("当前进程属于 Agent %s（自主级别 %s），不能通过 --worktree 自动执行仓库初始化命令（worktree-setup init）；改用 --skip-setup，或由用户自行执行", c.from, c.limit)
	}
	return fmt.Errorf("当前进程属于后台任务 %s（自主级别 %s），不能通过 --worktree 自动执行仓库初始化命令（worktree-setup init）；改用 --skip-setup，或由用户自行执行", c.from, c.limit)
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
