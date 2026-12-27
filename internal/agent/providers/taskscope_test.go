package providers

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"loom/internal/testisolate"
)

// The two cgroup file shapes measured on systemd 252 for a process in a
// scope: cgroup v1 hybrid (name=systemd line, 0:: is "/") and v2 (0:: only).
func cgroupV1(unit string) string {
	return "11:perf_event:/\n10:pids:/user.slice/user-1001.slice/user@1001.service\n2:memory:/user.slice/user-1001.slice/user@1001.service\n" +
		"1:name=systemd:/user.slice/user-1001.slice/user@1001.service/app.slice/" + unit + "\n0::/\n"
}

func cgroupV2(unit string) string {
	return "0::/user.slice/user-1001.slice/user@1001.service/app.slice/" + unit + "\n"
}

// standInCgroups makes procCgroup answer from files for the given pids.
func standInCgroups(t *testing.T, files map[int]string) {
	t.Helper()
	real := procCgroup
	procCgroup = func(pid int) ([]byte, error) {
		if s, ok := files[pid]; ok {
			return []byte(s), nil
		}
		return real(pid)
	}
	t.Cleanup(func() { procCgroup = real })
}

// BG26-03 / D75: a process the worker left behind and init adopted (no
// task ancestor, no LOOM_TASK_ID) is still the task by its scope, also
// after the task ended; that covers the control socket (TaskCapOf of the
// peer) and `loomd task start --autonomy full` from such a process.
func TestTaskFoundByItsScope(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("LOOM_TASK_ID", "")
	done := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "t-ro", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: done, Finished: &done}, "p")
	orphan := exec.Command("sleep", "30")
	if err := orphan.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { orphan.Process.Kill(); orphan.Wait() })
	for _, c := range []struct {
		name, file, want string
	}{
		{"v1 CLI", cgroupV1(taskScopeUnit("t-ro", "r0")), AutonomyReadonly},
		{"v2 check legacy", cgroupV2(taskScopeUnit("t-ro", "check")), AutonomyReadonly},
		{"v2 check invocation", cgroupV2(taskRunScopeUnit("t-ro", "check")), AutonomyReadonly},
		{"v2 mutation legacy", cgroupV2(taskScopeUnit("t-ro", "mutation")), AutonomyReadonly},
		{"v2 mutation invocation", cgroupV2(taskRunScopeUnit("t-ro", "mutation")), AutonomyReadonly},
		// a task Argo 1.0.9 started is still running in a loom-task scope after the upgrade
		{"1.0.9 CLI", cgroupV1("loom-task-t-ro-r0.scope"), AutonomyReadonly},
		{"1.0.9 check", cgroupV2("loom-task-t-ro-check.scope"), AutonomyReadonly},
		{"1.0.9 mutation", cgroupV2("loom-task-t-ro-mutation.scope"), AutonomyReadonly},
		{"1.0.9 runner", cgroupV2("loom-runner-t-ro-1.scope"), ""},
		{"runner scope", cgroupV2(runnerScopeUnit("t-ro")), ""},
		{"own systemd-run scope", cgroupV1("run-u80019.scope"), ""},
	} {
		standInCgroups(t, map[int]string{orphan.Process.Pid: c.file})
		level, from, err := TaskCapOf(orphan.Process.Pid, "")
		if err != nil || level != c.want || c.want != "" && from != "t-ro" {
			t.Errorf("%s: %q %q %v", c.name, level, from, err)
		}
	}
	// An argo-task-* scope with no matching record in TasksDir must fail closed
	// (e.g. a task overriding XDG_STATE_HOME to an empty directory).
	standInCgroups(t, map[int]string{orphan.Process.Pid: cgroupV2(taskScopeUnit("t-gone", "r1"))})
	if level, from, err := TaskCapOf(orphan.Process.Pid, ""); err == nil {
		t.Errorf("unknown task scope must fail closed, got (%q, %q, nil)", level, from)
	}
	standInCgroups(t, map[int]string{os.Getpid(): cgroupV1(taskScopeUnit("t-ro", "r0"))})
	_, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyFull, Name: "up", Workdir: t.TempDir(), Prompt: "x"}, "/bin/false")
	if err == nil || !strings.Contains(err.Error(), "后台任务 t-ro（自主级别 readonly）") {
		t.Fatalf("task start from an adopted process of a readonly task: %v", err)
	}
}

// The runner starts the CLI in the task's scope and itself outside the
// caller's; the check runs in its own task scope. Without a systemd user
// manager the CLI still runs and the record says why it is not isolated.
func TestTaskCLIRunsInItsScope(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	scopeLog := filepath.Join(dir, "scope.log")
	t.Setenv("SCOPE_LOG", scopeLog)
	// The real one (systemd 252): moves itself into the scope, then execs
	// what follows "--"; fails with the bus error when there is no manager.
	// The namespace probe (--wait --pipe … readlink /proc/self/ns/pid) prints
	// the manager's PID namespace, "pid:[4026531836]" on the host.
	taskTestScript(t, filepath.Join(dir, "systemd-run"), `[ "$SCOPE_FAIL" = 1 ] && { echo "Failed to connect to bus: No medium found" >&2; exit 1; }
case "$*" in *--pipe*) [ -n "$OTHER_PIDNS" ] && { echo "pid:[1]"; exit 0; };; esac
printf '%s\n' "$*" >> "$SCOPE_LOG"
while [ "$1" != "--" ]; do shift; done; shift
exec "$@"`)
	// The real one (systemd 252): `loginctl show-user <uid> -p Linger --value`
	// prints yes or no (BG176-01).
	taskTestScript(t, filepath.Join(dir, "loginctl"), `[ "$*" = "show-user `+strconv.Itoa(os.Getuid())+` -p Linger --value" ] || { echo "unexpected: $*" >&2; exit 2; }
echo "${LINGER:-yes}"`)
	taskTestScript(t, filepath.Join(dir, "systemctl"), `echo "LoadState=not-found"`)
	scopeProbe = newScopeProbe()
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	run := func(name string) TaskMeta {
		t.Helper()
		task, err := StartTaskSpec(TaskSpec{CLI: "DeepSeek CC", Autonomy: AutonomyReadonly, Name: name, Workdir: dir, Prompt: "x"}, runner)
		if err != nil {
			t.Fatal(err)
		}
		done, err := waitTask(task.ID, 10*time.Second)
		if err != nil || done.Status != TaskDone {
			t.Fatalf("%s: %+v %v", name, done, err)
		}
		return done
	}
	scoped := run("scoped")
	b, _ := os.ReadFile(scopeLog)
	log := string(b)
	cli := "--unit=" + taskScopeUnit(scoped.ID, "r0") + " -- " + filepath.Join(dir, "dscc")
	if scoped.Scope != taskScopeUnit(scoped.ID, "r0") || scoped.ScopeError != "" || !strings.Contains(log, cli) || !strings.Contains(log, "--unit=argo-runner-"+scoped.ID+"-") {
		t.Fatalf("scoped: %q %q\n%s", scoped.Scope, scoped.ScopeError, log)
	}
	// The default check (D76) runs in the task's check scope.
	fixture := TaskMeta{ID: "chk", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskDone, Outcome: OutcomeReportedDone,
		CheckSpec:    &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}}}
	writeTaskFixture(t, fixture, "p")
	runTaskCheck(mustRead(t, "chk"))
	if b, err := os.ReadFile(scopeLog); err != nil {
		t.Fatalf("read check scope log: %v", err)
	} else {
		matched := false
		for _, line := range strings.Split(string(b), "\n") {
			if _, after, ok := strings.Cut(line, "--unit="); ok {
				unit, rest, ok := strings.Cut(after, " -- ")
				if ok && strings.HasPrefix(unit, "argo-task-chk-check-") && strings.HasPrefix(rest, "/bin/sh") {
					if m := taskScopePattern.FindStringSubmatch(unit); m != nil && m[1] == "chk" {
						matched = true
						break
					}
				}
			}
		}
		if !matched {
			t.Fatalf("check scope unit not found or not recognized:\n%s", b)
		}
	}
	if c := mustRead(t, "chk").Check; c == nil || c.State != checkPassed {
		t.Fatalf("check: %+v", c)
	}
	// Without lingering the user manager stops after the last logout and
	// takes every scope with it: no scope then (BG176-01).
	t.Setenv("LINGER", "no")
	scopeProbe = newScopeProbe()
	if lone := run("no-linger"); lone.Scope != "" || !strings.Contains(lone.ScopeError, "没有开启 lingering") {
		t.Fatalf("Linger=no: %q %q", lone.Scope, lone.ScopeError)
	}
	t.Setenv("LINGER", "yes")
	// In another PID namespace than the manager's, systemd-run's PID would
	// name another process: no scope then.
	t.Setenv("OTHER_PIDNS", "1")
	scopeProbe = newScopeProbe()
	if other := run("other-pidns"); other.Scope != "" || !strings.Contains(other.ScopeError, "另一个 PID 命名空间（pid:[1]") {
		t.Fatalf("other PID namespace: %q %q", other.Scope, other.ScopeError)
	}
	t.Setenv("OTHER_PIDNS", "")
	t.Setenv("SCOPE_FAIL", "1")
	scopeProbe = newScopeProbe()
	bare := run("bare")
	if bare.Scope != "" || !strings.Contains(bare.ScopeError, "systemd 用户实例不可用：Failed to connect to bus") {
		t.Fatalf("no user manager: %q %q", bare.Scope, bare.ScopeError)
	}
}

// The real systemd-run, against this host's user manager: a process that
// leaves the task's scope's process tree (setsid, adopted by systemd) is
// still found by its cgroup. Opt-in (LOOM_TEST_REAL_SYSTEMD=1): it starts a
// real transient scope, and a PID namespace (sandbox.sh) cannot.
func TestRealScopeSurvivesAdoption(t *testing.T) {
	if os.Getenv("LOOM_TEST_REAL_SYSTEMD") != "1" {
		t.Skip("LOOM_TEST_REAL_SYSTEMD=1 runs it against the real systemd user manager")
	}
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("PATH", testisolate.Path())
	scopeProbe = newScopeProbe()
	if why := ScopeUnavailable(); why != "" {
		t.Fatal(why)
	}
	done := time.Now()
	id := fmt.Sprintf("real-%d", time.Now().UnixNano())
	writeTaskFixture(t, TaskMeta{ID: id, CLI: "dscc", Engine: "claude", Autonomy: AutonomyShell, Workdir: dir, Status: TaskDone, Created: done, Finished: &done}, "p")
	pidFile := filepath.Join(dir, "orphan.pid")
	cmd := exec.Command("sh", "-c", `(setsid sleep 30 >/dev/null 2>&1 & echo $! > "$0")`, pidFile)
	if _, why := inScope(cmd, taskScopeUnit(id, "r0")); why != "" {
		t.Fatal(why)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	b, _ := os.ReadFile(pidFile)
	var pid int
	fmt.Sscan(string(b), &pid)
	t.Cleanup(func() { exec.Command("kill", fmt.Sprint(pid)).Run() })
	if level, from, err := TaskCapOf(pid, ""); err != nil || level != AutonomyShell || from != id {
		cg, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
		t.Fatalf("adopted orphan %d: %q %q %v\n%s", pid, level, from, err, cg)
	}
}

func TestTaskScopePatternAndRunUnitUniqueness(t *testing.T) {
	seen := map[string]bool{}
	for _, kind := range []string{"check", "mutation"} {
		for _, id := range []string{"t1", "t-ro", "id-check", "id-mutation"} {
			for i := 0; i < 4; i++ {
				unit := taskRunScopeUnit(id, kind)
				if seen[unit] {
					t.Fatalf("duplicate scope unit %q", unit)
				}
				seen[unit] = true
				m := taskScopePattern.FindStringSubmatch(unit)
				if m == nil || m[1] != id {
					t.Fatalf("taskScopePattern(%q) = %v, want task ID %q", unit, m, id)
				}
			}
		}
	}
	for _, tc := range []struct {
		unit string
		want string
	}{
		{"argo-task-t1-check.scope", "t1"},
		{"loom-task-t1-check.scope", "t1"},
		{"argo-task-t1-mutation.scope", "t1"},
		{"loom-task-t1-mutation.scope", "t1"},
		{"argo-task-t1-check-123.scope", "t1"},
		{"argo-task-t1-mutation-123-456-1.scope", "t1"},
		// Reject non-numeric suffixes so greedy (.+) cannot misattribute task IDs.
		{"argo-task-t1-mutation-baseline-1.scope", ""},
		{"argo-task-t1-check-.scope", ""},
		{"argo-runner-t1-123.scope", ""},
	} {
		m := taskScopePattern.FindStringSubmatch(tc.unit)
		got := ""
		if m != nil {
			got = m[1]
		}
		if got != tc.want {
			t.Errorf("taskScopePattern(%q) = %q, want %q", tc.unit, got, tc.want)
		}
	}
}

// Regression test for taskmutation-check-systemd-scope-collision:
// RunTaskMutation (baseline + reverted check + repeat run) and retried
// runTaskCheck must use distinct transient systemd scope unit names so an
// unloading or populated scope never causes systemd-run exit-1 collisions
// (turning false-green mutations into false-positive MutationRed or failing
// ConfirmTaskCheck retries with checkFailed).
func TestMutationAndCheckScopeUnitsDoNotCollide(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("systemd user scopes are Linux-only")
	}
	if isolate(t) {
		return
	}
	r := newMutationRepo(t)
	dir := filepath.Dir(r.runner)
	seenDir := filepath.Join(dir, "seen-units")
	if err := os.MkdirAll(seenDir, 0700); err != nil {
		t.Fatal(err)
	}
	scopeLog := filepath.Join(dir, "scope-units.log")
	t.Setenv("SCOPE_SEEN", seenDir)
	t.Setenv("SCOPE_LOG", scopeLog)
	taskTestScript(t, filepath.Join(dir, "systemd-run"), `unit=""
for arg in "$@"; do
	case "$arg" in
		--unit=*) unit="${arg#--unit=}" ;;
	esac
done
if [ -n "$unit" ]; then
	if ! mkdir "$SCOPE_SEEN/$unit" 2>/dev/null; then
		echo "Failed to start transient scope unit: Unit $unit was already loaded or has a fragment file." >&2
		exit 1
	fi
	printf '%s\n' "$unit" >> "$SCOPE_LOG"
fi
while [ "$1" != "--" ]; do shift; done; shift
exec "$@"`)
	taskTestScript(t, filepath.Join(dir, "loginctl"), `[ "$*" = "show-user `+strconv.Itoa(os.Getuid())+` -p Linger --value" ] || { echo "unexpected: $*" >&2; exit 2; }
echo yes`)
	scopeProbe = newScopeProbe()
	if why := ScopeUnavailable(); why != "" {
		t.Fatalf("expected fake systemd-run user scope to be available, got: %s", why)
	}

	// 1. False-green mutation command (`exit 0`): baseline + reverted check +
	// second mutation run on the same task ID must all run without colliding and
	// stay MutationGreen (never false-positive MutationRed).
	r.task(t, "mut-scope", "echo ran >> \"$MUTATION_SEEN\"; exit 0")
	for attempt := 1; attempt <= 2; attempt++ {
		m := r.run(t, "mut-scope")
		if m.State != MutationGreen {
			logBody, _ := os.ReadFile(m.Log)
			t.Fatalf("mutation attempt %d: state=%q exit=%v err=%q\nlog:\n%s", attempt, m.State, m.ExitCode, m.Error, logBody)
		}
		if m.Baseline == nil || m.Baseline.State != "passed" {
			t.Fatalf("mutation attempt %d: baseline=%+v, want passed", attempt, m.Baseline)
		}
		r.noLeftover(t, "mut-scope")
	}
	ranRaw, err := os.ReadFile(r.seen)
	if err != nil {
		t.Fatalf("read MUTATION_SEEN: %v", err)
	}
	if lines := strings.Split(strings.TrimSpace(string(ranRaw)), "\n"); len(lines) != 4 {
		t.Fatalf("expected 4 mutation check executions (2 baseline + 2 reverted), got %d:\n%s", len(lines), ranRaw)
	}

	// 2. Retried check (as ConfirmTaskCheck resets Check=nil after an interrupted
	// runner): sequential runTaskCheck calls for the same task ID must use
	// distinct check scope units and both pass instead of colliding with exit 1.
	fixture := TaskMeta{
		ID: "chk-retry", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: dir, Status: TaskDone, Outcome: OutcomeReportedDone,
		CheckSpec:    &TaskCheckSpec{Command: "true", Source: CheckSourceTask},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "true", OK: true}}},
	}
	writeTaskFixture(t, fixture, "p")
	for attempt := 1; attempt <= 2; attempt++ {
		if attempt > 1 {
			if _, err := updateTask("chk-retry", func(m *TaskMeta) bool {
				m.Check = nil
				return true
			}); err != nil {
				t.Fatal(err)
			}
		}
		runTaskCheck(mustRead(t, "chk-retry"))
		c := mustRead(t, "chk-retry").Check
		if c == nil || c.State != checkPassed {
			t.Fatalf("check attempt %d: %+v, want passed", attempt, c)
		}
	}

	// Verify all logged units are distinct and resolve back to their task IDs.
	rawUnits, err := os.ReadFile(scopeLog)
	if err != nil {
		t.Fatalf("read scope log: %v", err)
	}
	var mutUnits, chkUnits []string
	unique := map[string]bool{}
	for _, u := range strings.Split(strings.TrimSpace(string(rawUnits)), "\n") {
		if u == "" {
			continue
		}
		if unique[u] {
			t.Fatalf("reused transient scope unit %q", u)
		}
		unique[u] = true
		m := taskScopePattern.FindStringSubmatch(u)
		if m == nil {
			t.Fatalf("scope unit %q not matched by taskScopePattern", u)
		}
		switch m[1] {
		case "mut-scope":
			if !strings.HasPrefix(u, "argo-task-mut-scope-mutation-") {
				t.Fatalf("unexpected mutation unit %q", u)
			}
			mutUnits = append(mutUnits, u)
		case "chk-retry":
			if !strings.HasPrefix(u, "argo-task-chk-retry-check-") {
				t.Fatalf("unexpected check unit %q", u)
			}
			chkUnits = append(chkUnits, u)
		}
	}
	if len(mutUnits) != 4 {
		t.Fatalf("expected 4 distinct mutation units, got %d: %v", len(mutUnits), mutUnits)
	}
	if len(chkUnits) != 2 {
		t.Fatalf("expected 2 distinct check units, got %d: %v", len(chkUnits), chkUnits)
	}
}
