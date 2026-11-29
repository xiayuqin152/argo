package providers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
)

// BG1-05: workspace-shell promises no sub-agents; on Codex that is the
// multi_agent feature, off on both the exec and the resume path.
func TestCodexWorkspaceShellDisablesSubAgents(t *testing.T) {
	for _, resume := range []bool{false, true} {
		args, err := AutonomyArgs("codex", AutonomyShell, resume)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(args, " ")
		for _, want := range []string{"-c features.multi_agent=false", "-c features.multi_agent_v2=false", "workspace-write"} {
			if !strings.Contains(joined, want) {
				t.Errorf("resume=%v: %q lacks %q", resume, joined, want)
			}
		}
	}
	// A profile cannot switch it back on.
	for _, arg := range []string{"--enable", "--enable=multi_agent"} {
		p := model.Profile{Name: "CX", Engine: "codex", Command: "codex", Args: []string{arg, "multi_agent"}}
		if err := validateTaskProfile(p, AutonomyShell); err == nil {
			t.Errorf("profile %s accepted", arg)
		}
	}
}

// BG1-04: a task started from inside a running task's process tree never
// gets more autonomy than that task, whatever the caller asks for and
// whatever it does to its environment.
func TestTaskStartedByAWorkerIsCappedAtItsAutonomy(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("\x7fELF native"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRecord := func(id, autonomy string, pid int) {
		t.Helper()
		m := TaskMeta{ID: id, ProtocolVersion: TaskProtocolVersion, Engine: "claude", CLI: "claude", Profile: "Claude Code", Autonomy: autonomy, Status: TaskRunning, Created: time.Now(), Workdir: dir}
		if pid > 0 {
			m.PID, m.ProcessStart = pid, ProcessStart(pid)
			m.RunnerPID, m.RunnerStart = pid, ProcessStart(pid)
		}
		if _, _, err := createTaskDir(func() string { return id }); err != nil {
			t.Fatal(err)
		}
		if err := writeTask(m); err != nil {
			t.Fatal(err)
		}
	}
	// The caller (this test process) is inside the CLI of task "worker".
	writeRecord("worker", AutonomyShell, os.Getpid())
	try := func(autonomy string) (TaskMeta, error) {
		return StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: autonomy, Name: "child", Workdir: t.TempDir(), Prompt: "x"}, "/bin/false")
	}
	// Found by process ancestry, whatever LOOM_TASK_ID says.
	for _, id := range []string{"", "worker", "no-such-task"} {
		t.Setenv("LOOM_TASK_ID", id)
		if _, err := try(AutonomyFull); err == nil || !strings.Contains(err.Error(), "后台任务 worker（自主级别 workspace-shell）") {
			t.Fatalf("LOOM_TASK_ID=%q: a full child was started: %v", id, err)
		}
	}
	// int42: the CLI runs before the runner records its PID; the runner,
	// recorded first, is the ancestor that still finds the task.
	t.Setenv("LOOM_TASK_ID", "")
	worker, _ := ReadTask("worker")
	unrecorded := worker
	unrecorded.Status, unrecorded.PID, unrecorded.ProcessStart = TaskStarting, 0, ""
	if err := writeTask(unrecorded); err != nil {
		t.Fatal(err)
	}
	if _, err := try(AutonomyFull); err == nil || !strings.Contains(err.Error(), "后台任务 worker（自主级别 workspace-shell）") {
		t.Fatalf("CLI PID not recorded yet: a full child was started: %v", err)
	}
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	// Found by LOOM_TASK_ID alone (a CLI that left the process tree); the
	// stricter of the two wins.
	writeRecord("env-worker", AutonomyReadonly, 0)
	t.Setenv("LOOM_TASK_ID", "env-worker")
	if _, err := try(AutonomyShell); err == nil || !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("LOOM_TASK_ID cap: %v", err)
	}
	// A workspace claim next to the workspace-shell ancestor leaves only
	// what both allow: readonly (BG78-01).
	writeRecord("ws-worker", AutonomyWorkspace, 0)
	t.Setenv("LOOM_TASK_ID", "ws-worker")
	if child, err := try(""); err != nil || child.Autonomy != AutonomyReadonly {
		t.Fatalf("workspace + workspace-shell callers: %+v %v", child, err)
	}
	os.Unsetenv("LOOM_TASK_ID")
	child, err := try("")
	if err != nil || child.Autonomy != AutonomyShell {
		t.Fatalf("an unspecified level takes the worker's: %+v %v", child, err)
	}
	if child, err := try(AutonomyReadonly); err != nil || child.Autonomy != AutonomyReadonly {
		t.Fatalf("a narrower child: %+v %v", child, err)
	}
	// BG78-01: workspace is not narrower than workspace-shell, it adds the
	// sub-agents.
	if _, err := try(AutonomyWorkspace); err == nil || !strings.Contains(err.Error(), "多出子 Agent") {
		t.Fatalf("a workspace child of a workspace-shell worker: %v", err)
	}
	// Continuing an existing full task from inside the worker is the same
	// escalation.
	writeRecord("lead-full", AutonomyFull, 0)
	full, _ := ReadTask("lead-full")
	full.Status, full.SessionID, full.NativeHome = TaskDone, "s-full", filepath.Join(dir, ".claude")
	if err := writeTask(full); err != nil {
		t.Fatal(err)
	}
	if _, err := SendTask("lead-full", "继续", "/bin/false"); err == nil || !strings.Contains(err.Error(), "workspace-shell") {
		t.Fatalf("send to a full task from a worker: %v", err)
	}
	// Outside any task nothing is capped.
	os.Unsetenv("LOOM_TASK_ID")
	worker, _ = ReadTask("worker")
	worker.Status, worker.PID, worker.RunnerPID = TaskDone, 0, 0
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	if child, err := try(AutonomyFull); err != nil || child.Autonomy != AutonomyFull {
		t.Fatalf("no worker around: %+v %v", child, err)
	}
}

// The runner tells its CLI which task it is, so loomd can cap what it starts.
func TestTaskCLIGetsItsIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	envLog := filepath.Join(dir, "env.log")
	t.Setenv("ENV_LOG", envLog)
	// The starter's terminal is not the task's: LOOM_TERMINAL_ID is not
	// inherited (the control socket would refuse it, BG9-01).
	t.Setenv("LOOM_TERMINAL_ID", "starter-terminal")
	taskTestScript(t, filepath.Join(dir, "claude"), `env | grep -E '^LOOM_(TASK|TERMINAL)_ID=' > "$ENV_LOG"
cat >/dev/null`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	// An inherited id (the starter's own task) is replaced by the task's.
	writeTaskRecord(t, TaskMeta{ID: "starter", ProtocolVersion: TaskProtocolVersion, Autonomy: AutonomyFull, Status: TaskDone, Created: time.Now()})
	t.Setenv("LOOM_TASK_ID", "starter")
	task, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Name: "id", Workdir: dir, Prompt: "x"}, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitTask(task.ID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(envLog)
	got := strings.Split(strings.TrimSpace(string(b)), "\n")
	if want := []string{"LOOM_TASK_ID=" + task.ID}; !slices.Equal(got, want) {
		t.Fatalf("CLI env %q, want %q", got, want)
	}
}

func writeTaskRecord(t *testing.T, m TaskMeta) {
	t.Helper()
	if _, _, err := createTaskDir(func() string { return m.ID }); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(m); err != nil {
		t.Fatal(err)
	}
}

// TA-2: --add-dir is recorded as its real path, so a symlink into another
// writer's checkout (or macOS's /tmp → /private/tmp) cannot pass the
// write-conflict check.
func TestAddDirSymlinkCannotDodgeWriteConflict(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "other-checkout")
	if err := os.MkdirAll(filepath.Join(other, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "innocent")
	if err := os.Symlink(filepath.Join(other, "sub"), link); err != nil {
		t.Fatal(err)
	}
	claude := model.Profile{Name: "CC", Engine: "claude", Command: "claude"}
	dirs, err := checkAddDirs(claude, []string{link})
	if err != nil || !slices.Equal(dirs, []string{filepath.Join(other, "sub")}) {
		t.Fatalf("recorded %q %v, want the real path", dirs, err)
	}
	writer := TaskMeta{ID: "t-other", Status: TaskRunning, Engine: "claude", Autonomy: AutonomyShell, Workdir: other, WriteRoot: other}
	next := TaskMeta{Engine: "claude", Autonomy: AutonomyShell, WriteRoot: filepath.Join(base, "mine"), AddDirs: dirs}
	if err := checkTaskOwnership([]TaskMeta{writer}, next); err == nil || !strings.Contains(err.Error(), "write_conflict") {
		t.Fatalf("symlinked --add-dir into another checkout: %v", err)
	}
}
