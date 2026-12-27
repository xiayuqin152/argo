package providers

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/userscope"
)

// Task identity by cgroup (D75, BG26-03; the scope mechanics live in
// internal/userscope). The process ancestry that TaskCapOf walks is lost as
// soon as a worker's process is adopted by init or systemd
// (`(loomd mac open URL &)`, setsid, nohup), and LOOM_TASK_ID can be unset.
// Every task CLI and every default check runs in its own systemd user scope,
// argo-task-<id>-<part>.scope, and TaskCapOf reads the caller's cgroup
// first (a task a 1.0.9 runner started is in loom-task-*.scope and is
// recognised the same). The runner and the queue waker get scopes of their
// own (argo-runner-*.scope), so a runner that a worker's `argo task start`
// spawned does not stay in the worker's scope. A worker can still leave on
// purpose, so this is not a sandbox either. Hosts without a systemd user
// manager, or without lingering (BG176-01), run tasks unscoped and say so
// (TaskMeta.ScopeError, GET /api/roles).

// scopeProbe is how this process learns whether systemd user scopes work;
// a variable so a test can probe again (newScopeProbe).
var scopeProbe = userscope.Unavailable

func newScopeProbe() func() string { return sync.OnceValue(userscope.Probe) }

// ScopeUnavailable is why this host cannot isolate tasks, "" when it can.
func ScopeUnavailable() string { return scopeProbe() }

// taskScopeUnit names the scope of one process of a task: part is "r<N>"
// for the CLI's N-th attempt, "check-<nonce>" for a check run or
// "mutation-<nonce>" for a mutation verification run (FT29-05).
func taskScopeUnit(id, part string) string { return "argo-task-" + id + "-" + part + ".scope" }

var taskScopeSeq atomic.Uint64

// taskRunScopeUnit names a per-invocation transient scope for a task's check
// or mutation run: each invocation gets a distinct numeric suffix
// (<unixNano>-<pid>-<seq>) so back-to-back stages (baseline -> check) and
// retries never collide on an unloading or still-populated systemd scope.
func taskRunScopeUnit(id, kind string) string {
	now := time.Now().UnixNano()
	if now < 0 {
		now = 0
	}
	return taskScopeUnit(id, fmt.Sprintf("%s-%d-%d-%d", kind, now, os.Getpid(), taskScopeSeq.Add(1)))
}

// taskScopePattern accepts the prefix of Argo 1.0.9 (loom) as well: tasks it
// started are still running in such scopes after an upgrade. Numeric-only
// suffixes on check/mutation keep greedy (.+) unambiguous even when a task ID
// contains "-check" or "-mutation".
var taskScopePattern = regexp.MustCompile(`^(?:argo|loom)-task-(.+)-(?:r[0-9]+|check(?:-[0-9]+)*|mutation(?:-[0-9]+)*)\.scope$`)

// inScope rewrites cmd to start in the systemd user scope unit, and returns
// the unit, or "" and why not (userscope.Wrap).
func inScope(cmd *exec.Cmd, unit string) (string, string) {
	if cmd.Err != nil {
		return "", cmd.Err.Error()
	}
	if why := scopeProbe(); why != "" {
		return "", why
	}
	if why := userscope.Wrap(cmd, unit); why != "" {
		return "", why
	}
	return unit, ""
}

// runnerScopeUnit names the scope of a runner or the queue waker.
func runnerScopeUnit(what string) string {
	return fmt.Sprintf("argo-runner-%s-%d.scope", what, time.Now().UnixNano())
}

// procCgroup reads a process's cgroup file; a variable so a test can stand
// in a process's cgroup.
var procCgroup = func(pid int) ([]byte, error) {
	return os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
}

func readProcCgroup(pid int) ([]byte, error) {
	termScopeMembersMu.RLock()
	fn := procCgroup
	termScopeMembersMu.RUnlock()
	return fn(pid)
}

// cgroupTaskOrRunner reports whether pid is inside a task scope
// (argo-task-*/loom-task-*) or a task runner scope (argo-runner-*/loom-runner-*).
func cgroupTaskOrRunner(pid int) (taskID, runnerUnit string) {
	b, err := readProcCgroup(pid)
	if err != nil {
		return "", ""
	}
	if _, cg, ok := userscope.SystemdCgroup(b); ok {
		unit := userscope.Unit(cg)
		if m := taskScopePattern.FindStringSubmatch(unit); m != nil {
			return m[1], ""
		}
		if strings.HasPrefix(unit, "argo-runner-") || strings.HasPrefix(unit, "loom-runner-") {
			return "", unit
		}
	}
	return "", ""
}

// cgroupTask returns the task whose scope pid is in, or "".
func cgroupTask(pid int) string {
	taskID, _ := cgroupTaskOrRunner(pid)
	return taskID
}

// PeerTaskScope returns the task ID or runner scope unit if pid itself is
// inside a background task or task runner systemd scope, or "".
func PeerTaskScope(pid int) string {
	taskID, runnerUnit := cgroupTaskOrRunner(pid)
	if taskID != "" {
		return taskID
	}
	return runnerUnit
}

var (
	termScopeMembersMu       sync.RWMutex
	termScopeMembers         = userscope.Members
	ignoreOuterTermScopeOnce sync.Once
	ignoredOuterTermScope    string
	ignoredOuterTermScopes   map[string]bool
)

func isTerminalScopeUnit(unit string) bool {
	_, ok := termScopeID(unit)
	return ok
}

// termScopeID extracts <termID> from argo-term-<termID>.scope or legacy
// loom-term-<termID>.scope.
func termScopeID(unit string) (string, bool) {
	if !strings.HasSuffix(unit, ".scope") {
		return "", false
	}
	body := strings.TrimSuffix(unit, ".scope")
	if id, ok := strings.CutPrefix(body, "argo-term-"); ok && id != "" {
		return id, true
	}
	if id, ok := strings.CutPrefix(body, "loom-term-"); ok && id != "" {
		return id, true
	}
	return "", false
}

// PeerTerminalScopeID returns the terminal ID of pid's argo-term-*/loom-term-*
// systemd scope, or "".
func PeerTerminalScopeID(pid int) string {
	id, _ := termScopeID(cgroupTermUnit(pid))
	return id
}

// IgnoreInheritedTermScope ignores this daemon's own inherited argo-term-*/
// loom-term-* systemd user scope (matching server's inheritedDaemonScope and
// ptyd's inheritedPtydScope) so peers sharing the daemon's outer launch scope
// are not mistaken for terminals created by this daemon.
func IgnoreInheritedTermScope() {
	IgnoreInheritedTermScopeOfPID(os.Getpid())
}

// IgnoreInheritedTermScopeTemporary ignores os.Getpid()'s inherited
// argo-term-*/loom-term-* scope until the returned restore closure is called,
// so a verified parent check during CLI startup does not leave a scope-wide
// exemption active across the long-lived daemon's lifetime.
func IgnoreInheritedTermScopeTemporary() func() {
	unit := rawCgroupTermUnit(os.Getpid())
	if unit == "" {
		return func() {}
	}
	termScopeMembersMu.Lock()
	prevPrimary := ignoredOuterTermScope
	wasInMap := ignoredOuterTermScopes[unit]
	if ignoredOuterTermScope == "" {
		ignoredOuterTermScope = unit
	}
	if ignoredOuterTermScopes == nil {
		ignoredOuterTermScopes = map[string]bool{}
	}
	ignoredOuterTermScopes[unit] = true
	termScopeMembersMu.Unlock()
	return func() {
		termScopeMembersMu.Lock()
		if prevPrimary == "" && ignoredOuterTermScope == unit {
			ignoredOuterTermScope = ""
		}
		if !wasInMap && ignoredOuterTermScopes != nil {
			delete(ignoredOuterTermScopes, unit)
		}
		termScopeMembersMu.Unlock()
	}
}

// IgnoreInheritedTermScopeOfPID ignores pid's inherited argo-term-*/loom-term-*
// systemd user scope. Used when a newly spawned daemon (such as ptyd) moves
// into its own non-terminal daemon scope while its verified parent (`argo serve`)
// still sits in an inherited pre-upgrade terminal scope.
func IgnoreInheritedTermScopeOfPID(pid int) {
	if pid <= 0 {
		return
	}
	if unit := rawCgroupTermUnit(pid); unit != "" {
		termScopeMembersMu.Lock()
		if ignoredOuterTermScope == "" {
			ignoredOuterTermScope = unit
		}
		if ignoredOuterTermScopes == nil {
			ignoredOuterTermScopes = map[string]bool{}
		}
		ignoredOuterTermScopes[unit] = true
		termScopeMembersMu.Unlock()
	}
}

// IgnoreOuterTermScopeForTest ignores an inherited test-runner argo-term-*
// systemd user scope (matching internal/server/private_main_test.go and
// internal/ptyd/server.go) so `go test` running inside an Argo terminal stays
// isolated from host or parallel test-runner scopes.
func IgnoreOuterTermScopeForTest() {
	ignoreOuterTermScopeOnce.Do(func() {
		if unit := rawCgroupTermUnit(os.Getpid()); unit != "" {
			termScopeMembersMu.Lock()
			ignoredOuterTermScope = unit
			termScopeMembersMu.Unlock()
		}
	})
}

// IgnoredOuterTermScope returns the outer argo-term-*/loom-term-* systemd scope
// unit ignored by IgnoreOuterTermScopeForTest / IgnoreOuterTermScopeUnitForTest.
func IgnoredOuterTermScope() string {
	termScopeMembersMu.RLock()
	defer termScopeMembersMu.RUnlock()
	return ignoredOuterTermScope
}

// IgnoreOuterTermScopeUnitForTest ignores an explicit inherited test-runner
// argo-term-*/loom-term-* scope unit in -tags=argo_test_bin subprocesses so
// test binaries stay isolated from the host Argo terminal running `go test`
// without affecting any test-created scopes.
func IgnoreOuterTermScopeUnitForTest(unit string) {
	if !isTerminalScopeUnit(unit) {
		return
	}
	termScopeMembersMu.Lock()
	ignoredOuterTermScope = unit
	termScopeMembersMu.Unlock()
}

// StandInProcCgroupForTest replaces procCgroup and clears ignoredOuterTermScope
// for Go tests outside package providers, returning a restore function.
func StandInProcCgroupForTest(fn func(pid int) ([]byte, error)) func() {
	if !testing.Testing() {
		panic("StandInProcCgroupForTest called outside go test")
	}
	termScopeMembersMu.Lock()
	origProcCgroup := procCgroup
	origIgnored := ignoredOuterTermScope
	origIgnoredSet := ignoredOuterTermScopes
	procCgroup = fn
	ignoredOuterTermScope = ""
	ignoredOuterTermScopes = nil
	termScopeMembersMu.Unlock()
	return func() {
		termScopeMembersMu.Lock()
		procCgroup = origProcCgroup
		ignoredOuterTermScope = origIgnored
		ignoredOuterTermScopes = origIgnoredSet
		termScopeMembersMu.Unlock()
	}
}

func isIgnoredOuterTermScopeLocked(unit string) bool {
	if unit == "" {
		return false
	}
	return unit == ignoredOuterTermScope || ignoredOuterTermScopes[unit]
}

func rawCgroupTermUnit(pid int) string {
	b, err := readProcCgroup(pid)
	if err != nil {
		return ""
	}
	if _, cg, ok := userscope.SystemdCgroup(b); ok {
		if unit := userscope.Unit(cg); isTerminalScopeUnit(unit) {
			return unit
		}
	}
	return ""
}

// cgroupTermUnit returns the argo-term-*/loom-term-* systemd scope unit of pid,
// or "" if pid is not in a terminal scope (or is in an ignored outer test-runner
// scope). Checking procCgroup before userscope.Members avoids mountinfo and
// cgroup.procs reads for non-terminal callers.
func cgroupTermUnit(pid int) string {
	unit := rawCgroupTermUnit(pid)
	if unit == "" {
		return ""
	}
	termScopeMembersMu.RLock()
	ignored := isIgnoredOuterTermScopeLocked(unit)
	termScopeMembersMu.RUnlock()
	if ignored {
		return ""
	}
	return unit
}

func callTermScopeMembers(pid int) (string, []int, error) {
	termScopeMembersMu.RLock()
	fn := termScopeMembers
	termScopeMembersMu.RUnlock()
	unit, pids, err := fn(pid)
	if err == nil && unit != "" {
		termScopeMembersMu.RLock()
		ignored := isIgnoredOuterTermScopeLocked(unit)
		termScopeMembersMu.RUnlock()
		if ignored {
			return "", nil, errors.New("inherited outer test-runner scope")
		}
	}
	return unit, pids, err
}
