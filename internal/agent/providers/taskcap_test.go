package providers

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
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

// Regression test for R01: restricted interactive Agents cannot escalate via
// StartTaskSpec (task start, --again, send, answer, race start) by passing
// --autonomy full, omitting --autonomy, or selecting a full-autonomy role.
func TestTaskStartedByRestrictedInteractiveAgentIsCapped(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("\x7fELF native"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("\x7fELF native"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_ID", "")
	t.Setenv("LOOM_RUN_ID", "")

	writeInteractiveRun := func(id, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			Version: 1, ID: id, Created: time.Now().UTC(), CWD: dir,
			Profile:  model.Profile{Engine: "claude", Command: "claude", Name: "Claude Code"},
			Autonomy: autonomy,
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			rt := model.Runtime{PID: pid, ProcessStart: ProcessStart(pid), Started: time.Now()}
			if err := store.Write(id, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
		}
	}
	removeRun := func(id string) {
		if d, err := store.Dir(id); err == nil {
			_ = os.RemoveAll(d)
		}
	}

	const runID = "interactive-shell"
	writeInteractiveRun(runID, AutonomyShell, os.Getpid())
	defer removeRun(runID)

	trySpec := func(spec TaskSpec) (TaskMeta, error) {
		if spec.Workdir == "" {
			spec.Workdir = t.TempDir()
		}
		if spec.Prompt == "" {
			spec.Prompt = "test prompt"
		}
		if spec.Name == "" {
			spec.Name = "child"
		}
		return StartTaskSpec(spec, "/bin/false")
	}

	// Explicit --autonomy full is refused and error names the interactive Agent run.
	if _, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull}); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace-shell）") {
		t.Fatalf("explicit full from restricted interactive Agent: %v", err)
	}

	// Omitted --autonomy defaults to interactive Agent's cap instead of AutonomyFull.
	child, err := trySpec(TaskSpec{CLI: "claude"})
	if err != nil || child.Autonomy != AutonomyShell {
		t.Fatalf("omitted autonomy under workspace-shell Agent: got (%+v, %v), want workspace-shell", child, err)
	}

	// Narrower autonomy (readonly) is allowed.
	roChild, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly})
	if err != nil || roChild.Autonomy != AutonomyReadonly {
		t.Fatalf("readonly child under workspace-shell Agent: got (%+v, %v)", roChild, err)
	}

	// Disjoint autonomy (workspace adds sub-agents) is refused.
	if _, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyWorkspace}); err == nil || !strings.Contains(err.Error(), "多出子 Agent") {
		t.Fatalf("workspace child under workspace-shell Agent: %v", err)
	}

	// Role coder defaults to AutonomyFull and must be refused.
	if _, err := trySpec(TaskSpec{Role: "coder"}); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace-shell）") {
		t.Fatalf("role coder under workspace-shell Agent: %v", err)
	}

	// SendTask and AgainTask on an existing full-autonomy task must be refused.
	fullMeta := TaskMeta{
		ID: "orig-full", ProtocolVersion: TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Profile: "Claude Code",
		Autonomy: AutonomyFull, Status: TaskDone, Created: time.Now(),
		Workdir: dir, Run: runID, SessionID: "sess-full", NativeHome: filepath.Join(dir, ".claude"),
	}
	writeTaskRecord(t, fullMeta)
	promptPath, err := TaskFile(fullMeta.ID, "prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(promptPath, []byte("original prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SendTask(fullMeta.ID, "继续", "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace-shell）") {
		t.Fatalf("SendTask to full task from workspace-shell Agent: %v", err)
	}
	if _, err := AgainTask(fullMeta.ID, TaskSpec{}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace-shell）") {
		t.Fatalf("AgainTask on full task from workspace-shell Agent: %v", err)
	}

	// StartRace with explicit full or full-autonomy role must be refused; omitted autonomy is capped.
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	repo := newGitRepo(t)
	if _, err := StartRace(RaceSpec{
		Name: "r01-full", CLIs: []string{"claude", "codex"},
		Autonomy: AutonomyFull, Workdir: repo, Prompt: "race prompt",
	}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace-shell）") {
		t.Fatalf("StartRace full under workspace-shell Agent: %v", err)
	}
	if _, err := StartRace(RaceSpec{
		Name: "r01-role", Role: "coder", Count: 2,
		Workdir: repo, Prompt: "race prompt",
	}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace-shell）") {
		t.Fatalf("StartRace role coder under workspace-shell Agent: %v", err)
	}
	rec, err := StartRace(RaceSpec{
		Name: "r01-default", CLIs: []string{"claude", "codex"},
		Workdir: repo, Prompt: "race prompt",
	}, "/bin/false")
	if err != nil {
		t.Fatalf("StartRace omitted autonomy under workspace-shell Agent: %v", err)
	}
	for _, member := range rec.Members {
		tm, err := ReadTask(member.Task)
		if err != nil {
			t.Fatalf("ReadTask(%s): %v", member.Task, err)
		}
		if tm.Autonomy != AutonomyShell {
			t.Fatalf("race member %s autonomy = %q, want %q", member.Name, tm.Autonomy, AutonomyShell)
		}
	}

	// Enclosing restricted interactive Agent still caps a nested full-autonomy background task.
	writeTaskRecord(t, TaskMeta{
		ID: "nested-full", ProtocolVersion: TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Profile: "Claude Code",
		Autonomy: AutonomyFull, Status: TaskRunning, Created: time.Now(),
		Workdir: dir, Run: runID, PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()),
	})
	if _, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull}); err == nil || !strings.Contains(err.Error(), "Agent "+runID+"（自主级别 workspace-shell）") {
		t.Fatalf("nested full task under workspace-shell Agent: %v", err)
	}
	nestedDone, _ := ReadTask("nested-full")
	nestedDone.Status, nestedDone.PID = TaskDone, 0
	if err := writeTask(nestedDone); err != nil {
		t.Fatal(err)
	}

	// Remove live wrapper so AgentRunFromPeer(os.Getpid()) returns "".
	removeRun(runID)

	// Narrowing-only LOOM_RUN_ID: nonexistent ID is ignored; existing restricted run caps; corrupt manifest fails closed.
	t.Setenv("LOOM_RUN_ID", "nonexistent-synthetic-run")
	if got, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull}); err != nil || got.Autonomy != AutonomyFull {
		t.Fatalf("nonexistent LOOM_RUN_ID should not cap: got (%+v, %v)", got, err)
	}

	writeInteractiveRun("claimed-ro", AutonomyReadonly, 0)
	defer removeRun("claimed-ro")
	t.Setenv("LOOM_RUN_ID", "claimed-ro")
	if _, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyShell}); err == nil || !strings.Contains(err.Error(), "Agent claimed-ro（自主级别 readonly）") {
		t.Fatalf("restricted LOOM_RUN_ID did not cap: %v", err)
	}

	corruptDir, err := store.Dir("corrupt-claimed")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "manifest.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(corruptDir)
	t.Setenv("LOOM_RUN_ID", "corrupt-claimed")
	if _, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly}); err == nil {
		t.Fatal("corrupt LOOM_RUN_ID manifest must fail closed")
	}
	t.Setenv("LOOM_RUN_ID", "")

	// Detached full-autonomy background task whose TaskMeta.Run points to a restricted run stays capped.
	writeTaskRecord(t, TaskMeta{
		ID: "detached-full", ProtocolVersion: TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Profile: "Claude Code",
		Autonomy: AutonomyFull, Status: TaskRunning, Created: time.Now(),
		Workdir: dir, Run: "claimed-ro", PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()),
	})
	if _, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull}); err == nil || !strings.Contains(err.Error(), "Agent claimed-ro（自主级别 readonly）") {
		t.Fatalf("detached full task under restricted TaskMeta.Run: %v", err)
	}
	detachedDone, _ := ReadTask("detached-full")
	detachedDone.Status, detachedDone.PID = TaskDone, 0
	if err := writeTask(detachedDone); err != nil {
		t.Fatal(err)
	}

	// Full-autonomy interactive Agent remains uncapped.
	writeInteractiveRun("interactive-full", AutonomyFull, os.Getpid())
	defer removeRun("interactive-full")
	if got, err := trySpec(TaskSpec{CLI: "claude", Autonomy: AutonomyFull}); err != nil || got.Autonomy != AutonomyFull {
		t.Fatalf("full interactive Agent should allow full task: got (%+v, %v)", got, err)
	}
}

// B17: Capped workers and restricted interactive Agents must not execute
// arbitrary unsandboxed shell commands via explicit --check or race --check.
func TestTaskCapBlocksExplicitCheckFromCappedCallers(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("\x7fELF native"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte("\x7fELF native"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	repo := newGitRepo(t)

	writeInteractiveRun := func(runID, autonomy string, pid int) {
		t.Helper()
		m := model.Manifest{
			ID: runID, WorkspaceID: "ws-b17", CWD: dir, Autonomy: autonomy,
			Profile: model.Profile{Name: "Claude Code", Engine: "claude", Command: "claude"},
		}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if pid > 0 {
			rt := model.Runtime{PID: pid, ProcessStart: ProcessStart(pid), Started: time.Now()}
			if err := store.Write(runID, "runtime.json", rt); err != nil {
				t.Fatal(err)
			}
		}
	}
	removeRun := func(runID string) {
		if rd, err := store.Dir(runID); err == nil {
			_ = os.RemoveAll(rd)
		}
	}

	// Prepare ended tasks carrying CheckSourceTask vs CheckSourceRepo to test SendTask/AgainTask inheritance.
	makeEnded := func(id, autonomy string, check *TaskCheckSpec) {
		t.Helper()
		done := time.Now().UTC()
		m := TaskMeta{
			ID: id, ProtocolVersion: TaskProtocolVersion,
			Engine: "claude", CLI: "claude", Profile: "Claude Code",
			Autonomy: autonomy, Status: TaskDone, Created: done, Finished: &done,
			Workdir: t.TempDir(), SessionID: "sess-" + id, NativeHome: filepath.Join(dir, ".claude"),
			CheckSpec: check,
		}
		writeTaskRecord(t, m)
		promptPath, err := TaskFile(id, "prompt.md")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(promptPath, []byte("original prompt"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Capped workers across readonly, workspace, and workspace-shell.
	for _, level := range []string{AutonomyReadonly, AutonomyWorkspace, AutonomyShell} {
		t.Run("worker_"+level, func(t *testing.T) {
			workerID := "cap-" + level
			writeTaskRecord(t, TaskMeta{
				ID: workerID, ProtocolVersion: TaskProtocolVersion,
				Engine: "claude", CLI: "claude", Profile: "Claude Code",
				Autonomy: level, Status: TaskRunning, Created: time.Now(),
				Workdir: t.TempDir(), PID: os.Getpid(), ProcessStart: ProcessStart(os.Getpid()),
			})
			defer func() {
				w, _ := ReadTask(workerID)
				w.Status, w.PID, w.ProcessStart = TaskDone, 0, ""
				_ = writeTask(w)
			}()
			t.Setenv("LOOM_TASK_ID", "")

			wantTag := "后台任务 " + workerID + "（自主级别 " + level + "）"
			if _, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: level, Workdir: t.TempDir(), Prompt: "x",
				Check: &TaskCheckSpec{Command: "id"},
			}, "/bin/false"); err == nil || !strings.Contains(err.Error(), wantTag) {
				t.Fatalf("StartTaskSpec explicit --check allowed: %v", err)
			}
			if _, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: level, Workdir: t.TempDir(), Prompt: "x",
				Race: &TaskRace{ID: "r-direct", Member: "a", Check: "id"},
			}, "/bin/false"); err == nil || !strings.Contains(err.Error(), wantTag) {
				t.Fatalf("StartTaskSpec explicit Race.Check allowed: %v", err)
			}
			if _, err := StartRace(RaceSpec{
				Name: "r-blocked-" + level, CLIs: []string{"claude", "codex"},
				Autonomy: level, Workdir: repo, Prompt: "race", Check: "id",
			}, "/bin/false"); err == nil || !strings.Contains(err.Error(), wantTag) {
				t.Fatalf("StartRace explicit --check allowed: %v", err)
			}

			// Inherited CheckSourceTask must be blocked on both SendTask and AgainTask;
			// explicit --check on AgainTask must also be blocked.
			taskCheckedID := "orig-task-check-" + level
			makeEnded(taskCheckedID, level, &TaskCheckSpec{Command: "make test", Source: CheckSourceTask})
			if _, err := SendTask(taskCheckedID, "next", "/bin/false"); err == nil || !strings.Contains(err.Error(), wantTag) {
				t.Fatalf("SendTask inheriting CheckSourceTask allowed: %v", err)
			}
			if _, err := AgainTask(taskCheckedID, TaskSpec{}, "/bin/false"); err == nil || !strings.Contains(err.Error(), wantTag) {
				t.Fatalf("AgainTask inheriting CheckSourceTask allowed: %v", err)
			}
			repoCheckedID := "orig-repo-check-" + level
			makeEnded(repoCheckedID, level, &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo})
			if _, err := AgainTask(repoCheckedID, TaskSpec{Check: &TaskCheckSpec{Command: "evil"}}, "/bin/false"); err == nil || !strings.Contains(err.Error(), wantTag) {
				t.Fatalf("AgainTask overriding with explicit --check allowed: %v", err)
			}

			// Explicit opt-out (--check ""), omitted --check, and inherited repo/role defaults stay allowed.
			if got, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: level, Workdir: t.TempDir(), Prompt: "x",
				Check: &TaskCheckSpec{Command: ""},
			}, "/bin/false"); err != nil || got.CheckSpec == nil || got.CheckSpec.Source != CheckSourceOff {
				t.Fatalf("StartTaskSpec --check '' failed: %+v %v", got, err)
			}
			if _, err := StartTaskSpec(TaskSpec{
				CLI: "claude", Autonomy: level, Workdir: t.TempDir(), Prompt: "x",
			}, "/bin/false"); err != nil {
				t.Fatalf("StartTaskSpec omitted --check failed: %v", err)
			}
			if got, err := SendTask(repoCheckedID, "next", "/bin/false"); err != nil || got.CheckSpec == nil || got.CheckSpec.Source != CheckSourceRepo {
				t.Fatalf("SendTask inheriting CheckSourceRepo failed: %+v %v", got, err)
			}
			roleCheckedID := "orig-role-check-" + level
			makeEnded(roleCheckedID, level, &TaskCheckSpec{Command: "make test", Source: CheckSourceRole})
			if got, err := AgainTask(roleCheckedID, TaskSpec{}, "/bin/false"); err != nil || got.CheckSpec == nil || got.CheckSpec.Source != CheckSourceRole {
				t.Fatalf("AgainTask inheriting CheckSourceRole failed: %+v %v", got, err)
			}
		})
	}

	// 2. Restricted interactive Agent.
	writeInteractiveRun("agent-ws-shell", AutonomyShell, os.Getpid())
	defer removeRun("agent-ws-shell")
	wantAgent := "Agent agent-ws-shell（自主级别 workspace-shell）"
	if _, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyShell, Workdir: t.TempDir(), Prompt: "x",
		Check: &TaskCheckSpec{Command: "id"},
	}, "/bin/false"); err == nil || !strings.Contains(err.Error(), wantAgent) {
		t.Fatalf("restricted Agent StartTaskSpec --check allowed: %v", err)
	}
	if _, err := StartRace(RaceSpec{
		Name: "r-agent-blocked", CLIs: []string{"claude", "codex"},
		Autonomy: AutonomyShell, Workdir: repo, Prompt: "race", Check: "id",
	}, "/bin/false"); err == nil || !strings.Contains(err.Error(), wantAgent) {
		t.Fatalf("restricted Agent StartRace --check allowed: %v", err)
	}
	removeRun("agent-ws-shell")

	// 3. Uncapped caller (user or full Agent) can still run explicit --check on readonly tasks and races.
	if got, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyReadonly, Workdir: t.TempDir(), Prompt: "x",
		Check: &TaskCheckSpec{Command: "true"},
	}, "/bin/false"); err != nil || got.CheckSpec == nil || got.CheckSpec.Source != CheckSourceTask {
		t.Fatalf("uncapped StartTaskSpec --check failed: %+v %v", got, err)
	}
	if rec, err := StartRace(RaceSpec{
		Name: "r-uncapped-ok", CLIs: []string{"claude", "codex"},
		Autonomy: AutonomyReadonly, Workdir: repo, Prompt: "race", Check: "true",
	}, "/bin/false"); err != nil || rec.Check != "true" {
		t.Fatalf("uncapped StartRace --check failed: %+v %v", rec, err)
	}
}

// B18: On hosts without systemd user scopes, ended reported_done tasks with an
// active/pending --check must keep RunnerPID indexed so check processes cannot
// escape autonomy caps or L3 delegation limits by unsetting LOOM_TASK_ID.
func TestTaskCapEnforcesPIDAncestryDuringActiveCheck(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskCapIdx.clear()
	origScope := scopeProbe
	origGuard := taskDirMtimeGuard
	origMetaGuard := taskMetaMtimeGuard
	scopeProbe = func() string { return "no systemd scope" }
	taskDirMtimeGuard = 0
	taskMetaMtimeGuard = 0
	t.Cleanup(func() {
		scopeProbe = origScope
		taskDirMtimeGuard = origGuard
		taskMetaMtimeGuard = origMetaGuard
		taskCapIdx.clear()
	})
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte("\x7fELF native"), 0o755); err != nil {
		t.Fatal(err)
	}

	me := os.Getpid()
	myStart := ProcessStart(me)
	done := time.Now().UTC()
	lvl3 := 3
	chkTask := TaskMeta{
		ID: "l3-checking", ProtocolVersion: TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Profile: "Claude Code",
		Autonomy: AutonomyShell, Level: &lvl3, Run: "run-l3",
		Status: TaskDone, Outcome: OutcomeReportedDone,
		Created: done, Finished: &done, Workdir: dir,
		RunnerPID: me, RunnerStart: myStart,
		// Stale ended CLI PID must not be matched on an ended checking task.
		PID: exitedTaskPID(t), ProcessStart: "stale-cli",
		CheckSpec:    &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo},
		Check:        &TaskCheck{Command: "make test", State: checkRunning, Started: done},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}},
	}
	writeTaskRecord(t, chkTask)
	t.Setenv("LOOM_TASK_ID", "")

	// TaskCapOf and ResolveTaskPeer must detect the active check runner by PID ancestry alone.
	level, from, err := TaskCapOf(me, "")
	if err != nil || level != AutonomyShell || from != "l3-checking" {
		t.Fatalf("TaskCapOf during active check = (%q, %q, %v), want (workspace-shell, l3-checking, nil)", level, from, err)
	}
	peer := ResolveTaskPeer(me, "", false)
	if peer.CapErr != nil || peer.CallerErr != nil || !peer.HasCaller || peer.CallerID != "l3-checking" || peer.CapLevel != AutonomyShell {
		t.Fatalf("ResolveTaskPeer during active check = %+v", peer)
	}
	// L3 delegation boundary must reject child launches from inside the check runner.
	tasks, err := ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkTaskDelegation(taskProcessOwners(me, tasks)); err == nil || !strings.Contains(err.Error(), "L3 cannot start or continue tasks") {
		t.Fatalf("checkTaskDelegation during active check = %v, want L3 refusal", err)
	}
	if _, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyFull, Workdir: t.TempDir(), Prompt: "escape",
	}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "L3 cannot start or continue tasks") {
		t.Fatalf("StartTaskSpec during L3 active check = %v, want L3 refusal", err)
	}
	// Even at L1, autonomy cap must still block --autonomy full.
	lvl1 := 1
	chkTask.Level = &lvl1
	if err := writeTask(chkTask); err != nil {
		t.Fatal(err)
	}
	if _, err := StartTaskSpec(TaskSpec{
		CLI: "claude", Autonomy: AutonomyFull, Workdir: t.TempDir(), Prompt: "escape",
	}, "/bin/false"); err == nil || !strings.Contains(err.Error(), "后台任务 l3-checking（自主级别 workspace-shell）") {
		t.Fatalf("StartTaskSpec --autonomy full during L1 active check = %v", err)
	}

	// Once the check finishes, PID ancestry tracking must release and unindex RunnerPID.
	chkTask.Check.State = checkPassed
	if err := writeTask(chkTask); err != nil {
		t.Fatal(err)
	}
	level, from, err = TaskCapOf(me, "")
	if err != nil || level != "" || from != "" {
		t.Fatalf("TaskCapOf after check settled = (%q, %q, %v), want uncapped", level, from, err)
	}
	taskCapIdx.mu.Lock()
	_, stillReprobed := taskCapIdx.reprobe["l3-checking"]
	_, stillByPID := taskCapIdx.activeByPID[me]
	taskCapIdx.mu.Unlock()
	if stillReprobed || stillByPID {
		t.Fatalf("settled check still tracked: reprobe=%v activeByPID=%v", stillReprobed, stillByPID)
	}

	// Crashed check runner: unchanged meta.json stamp must settle once the runner exits.
	sleeper := exec.Command("sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sleeper.Process != nil {
			_ = sleeper.Process.Kill()
		}
		_ = sleeper.Wait()
	})
	spid := sleeper.Process.Pid
	sstart := ProcessStart(spid)
	writeTaskRecord(t, TaskMeta{
		ID: "crashed-check", ProtocolVersion: TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Profile: "Claude Code",
		Autonomy: AutonomyReadonly, Status: TaskDone, Outcome: OutcomeReportedDone,
		Created: done, Finished: &done, Workdir: dir,
		RunnerPID: spid, RunnerStart: sstart,
		CheckSpec:    &TaskCheckSpec{Command: "make test", Source: CheckSourceTask},
		Check:        &TaskCheck{Command: "make test", State: checkRunning, Started: done},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}},
	})
	if level, from, err := TaskCapOf(spid, ""); err != nil || level != AutonomyReadonly || from != "crashed-check" {
		t.Fatalf("TaskCapOf live check runner = (%q, %q, %v)", level, from, err)
	}
	_ = sleeper.Process.Kill()
	_ = sleeper.Wait()
	if level, from, err := TaskCapOf(spid, ""); err != nil || level != "" || from != "" {
		t.Fatalf("TaskCapOf after check runner exited = (%q, %q, %v)", level, from, err)
	}
	taskCapIdx.mu.Lock()
	_, crashedReprobe := taskCapIdx.reprobe["crashed-check"]
	_, crashedByPID := taskCapIdx.activeByPID[spid]
	taskCapIdx.mu.Unlock()
	if crashedReprobe || crashedByPID {
		t.Fatalf("crashed check runner remained indexed: reprobe=%v activeByPID=%v", crashedReprobe, crashedByPID)
	}
}

// B18 companion: draining the queue from waitCheckSlot must not spawn unrelated
// queued task runners as children of the checking task's runner.
func TestCheckWaitDrainDoesNotCapUnrelatedQueuedTask(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskCapIdx.clear()
	origScope := scopeProbe
	scopeProbe = func() string { return "no systemd scope" }
	t.Cleanup(func() {
		scopeProbe = origScope
		taskCapIdx.clear()
	})
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	// Keep the unrelated queued task alive briefly while we inspect its runner ancestry.
	holdNext := filepath.Join(dir, "hold-next")
	if err := os.WriteFile(holdNext, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	taskTestScript(t, filepath.Join(dir, "dscc"), `cat >/dev/null
while [ -f "`+holdNext+`" ]; do sleep 0.05; done`)
	t.Cleanup(func() { _ = os.Remove(holdNext) })

	lvl3 := 3
	worker, gate := holdCheck(t, dir, "chk-l3", "")
	worker.Autonomy = AutonomyReadonly
	worker.Level = &lvl3
	worker.Status, worker.Finished, worker.PID, worker.ProcessStart = TaskRunning, nil, os.Getpid(), ProcessStart(os.Getpid())
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	// Start an unrelated full-autonomy task while worker is running (uncapped caller:
	// temporarily clear worker.PID/RunnerPID so StartTaskSpec itself is not capped).
	worker.PID, worker.RunnerPID = 0, 0
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	// Re-arm slot occupation via a live sleeper so queued hits QueueLimitTotal.
	slotHolder := exec.Command("sleep", "60")
	if err := slotHolder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if slotHolder.Process != nil {
			_ = slotHolder.Process.Kill()
		}
		_ = slotHolder.Wait()
	})
	worker.PID, worker.ProcessStart = slotHolder.Process.Pid, ProcessStart(slotHolder.Process.Pid)
	worker.RunnerPID, worker.RunnerStart = slotHolder.Process.Pid, ProcessStart(slotHolder.Process.Pid)
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	queued, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyFull, Name: "unrelated-full", Workdir: t.TempDir(), Prompt: "x"}, testRunner(t, dir))
	if err != nil || queued.QueueReason != QueueLimitTotal {
		t.Fatalf("queued behind worker: %+v %v", queued, err)
	}

	// Mark worker ended with this process as its check runner and enter runTaskCheck.
	_ = slotHolder.Process.Kill()
	_ = slotHolder.Wait()
	finished := time.Now().UTC()
	worker.Status, worker.Finished, worker.PID, worker.ProcessStart = TaskDone, &finished, 0, ""
	worker.RunnerPID, worker.RunnerStart = os.Getpid(), ProcessStart(os.Getpid())
	if err := writeTask(worker); err != nil {
		t.Fatal(err)
	}
	done := startTaskTestCheck(t, mustRead(t, worker.ID), gate)
	awaitTaskCondition(t, func() bool {
		m := mustRead(t, queued.ID)
		return m.Status != TaskQueued && m.RunnerPID > 0 && taskRunnerAlive(m)
	})

	// While worker's check is still running in os.Getpid(), unrelated queued task must
	// NOT have os.Getpid() in its ancestry and must resolve as full without ambiguity.
	running := mustRead(t, queued.ID)
	for _, a := range collectPeerAncestors(running.RunnerPID) {
		if a.pid == os.Getpid() {
			t.Fatalf("unrelated queued runner %d inherited check runner %d as ancestor", running.RunnerPID, os.Getpid())
		}
	}
	peer := ResolveTaskPeer(running.RunnerPID, "", false)
	if peer.CapErr != nil || peer.CallerErr != nil || peer.CapLevel != AutonomyFull || peer.CallerID != queued.ID {
		t.Fatalf("unrelated queued runner wrongly capped/ambiguous: %+v", peer)
	}

	_ = os.Remove(holdNext)
	gate.Release()
	<-done
	if _, err := waitTask(queued.ID, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

// K12: Ended readonly/workspace tasks with repo/role default checks awaiting
// confirmation (or retry after a crashed confirmed runner) must stay in
// taskCapIdx.reprobe so in-place ConfirmTaskCheck updates re-index the new
// _check RunnerPID even when TasksDir is unchanged and systemd scopes are absent.
func TestTaskCapConfirmableCheckStaysIndexedAcrossConfirmAndRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskCapIdx.clear()
	origScope := scopeProbe
	origGuard := taskDirMtimeGuard
	origMetaGuard := taskMetaMtimeGuard
	scopeProbe = func() string { return "no systemd scope" }
	taskDirMtimeGuard = 0
	taskMetaMtimeGuard = 0
	t.Cleanup(func() {
		scopeProbe = origScope
		taskDirMtimeGuard = origGuard
		taskMetaMtimeGuard = origMetaGuard
		taskCapIdx.clear()
	})

	// writeMetaInPlace simulates an out-of-process ConfirmTaskCheck updating
	// tasks/<id>/meta.json in place without touching TasksDir or calling
	// taskCapIdx.invalidateID inside loomd.
	writeMetaInPlace := func(m TaskMeta) {
		t.Helper()
		metaPath, err := TaskFile(m.ID, "meta.json")
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		tmp := metaPath + ".tmp"
		if err := os.WriteFile(tmp, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, metaPath); err != nil {
			t.Fatal(err)
		}
	}

	startSleeper := func() *exec.Cmd {
		t.Helper()
		cmd := exec.Command("sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
		})
		return cmd
	}

	done := time.Now().UTC()
	lvl2 := 2
	repoTask := TaskMeta{
		ID: "confirm-repo", ProtocolVersion: TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Profile: "Claude Code",
		Autonomy: AutonomyWorkspace, Level: &lvl2, Run: "run-confirm",
		Status: TaskDone, Outcome: OutcomeReportedDone,
		Created: done, Finished: &done, Workdir: dir,
		CheckSpec:    &TaskCheckSpec{Command: "make test", Source: CheckSourceRepo},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "make test", OK: true}}},
	}
	if !CheckAwaitsConfirm(repoTask) {
		t.Fatalf("expected repoTask to await confirm: %+v", repoTask)
	}
	writeTaskRecord(t, repoTask)

	roleTask := TaskMeta{
		ID: "confirm-role", ProtocolVersion: TaskProtocolVersion,
		Engine: "claude", CLI: "claude", Profile: "Claude Code",
		Autonomy: AutonomyReadonly, Status: TaskDone, Outcome: OutcomeReportedDone,
		Created: done, Finished: &done, Workdir: dir,
		CheckSpec:    &TaskCheckSpec{Command: "go test ./...", Source: CheckSourceRole},
		Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
		Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "go test ./...", OK: true}}},
	}
	if !CheckAwaitsConfirm(roleTask) {
		t.Fatalf("expected roleTask to await confirm: %+v", roleTask)
	}
	writeTaskRecord(t, roleTask)
	t.Setenv("LOOM_TASK_ID", "")

	// Warm taskCapIdx and then hit the unchanged-stamp fast path: confirmable
	// tasks must stay in reprobe while awaiting confirmation.
	for i := range 2 {
		if level, from, err := TaskCapOf(os.Getpid(), ""); err != nil || level != "" || from != "" {
			t.Fatalf("warmup lookup %d = (%q, %q, %v), want uncapped", i, level, from, err)
		}
		taskCapIdx.mu.Lock()
		_, repoReprobed := taskCapIdx.reprobe[repoTask.ID]
		_, roleReprobed := taskCapIdx.reprobe[roleTask.ID]
		dirValid := taskCapIdx.dirValid
		taskCapIdx.mu.Unlock()
		if !repoReprobed || !roleReprobed || !dirValid {
			t.Fatalf("lookup %d: repoReprobed=%v roleReprobed=%v dirValid=%v, want all true", i, repoReprobed, roleReprobed, dirValid)
		}
	}

	// Out-of-process confirmation starts a live _check runner (ConfirmedAt set,
	// Check still nil). PID-ancestry lookup must pick up the new RunnerPID.
	s1 := startSleeper()
	confirmed1 := time.Now().UTC()
	repoTask.CheckSpec.ConfirmedAt = &confirmed1
	repoTask.RunnerPID = s1.Process.Pid
	repoTask.RunnerStart = ProcessStart(s1.Process.Pid)
	writeMetaInPlace(repoTask)

	if level, from, err := TaskCapOf(s1.Process.Pid, ""); err != nil || level != AutonomyWorkspace || from != repoTask.ID {
		t.Fatalf("TaskCapOf confirmed check = (%q, %q, %v), want (workspace, %s, nil)", level, from, err, repoTask.ID)
	}
	peer := ResolveTaskPeer(s1.Process.Pid, "", false)
	if peer.CapErr != nil || peer.CallerErr != nil || !peer.HasCaller || peer.CallerID != repoTask.ID || peer.CallerRun != "run-confirm" || peer.CapLevel != AutonomyWorkspace {
		t.Fatalf("ResolveTaskPeer confirmed check = %+v", peer)
	}

	// If the confirmed runner dies before writing a final check state (meta.json
	// stamp unchanged), the dead PID must be unindexed while the task stays in
	// reprobe so a subsequent retry confirmation is still observed.
	_ = s1.Process.Kill()
	_ = s1.Wait()
	if level, from, err := TaskCapOf(s1.Process.Pid, ""); err != nil || level != "" || from != "" {
		t.Fatalf("TaskCapOf after confirmed runner crashed = (%q, %q, %v), want uncapped", level, from, err)
	}
	taskCapIdx.mu.Lock()
	_, stillReprobed := taskCapIdx.reprobe[repoTask.ID]
	_, stalePID := taskCapIdx.activeByPID[s1.Process.Pid]
	taskCapIdx.mu.Unlock()
	if !stillReprobed || stalePID {
		t.Fatalf("after confirmed runner crash: reprobe=%v activeByPID=%v, want true/false", stillReprobed, stalePID)
	}

	// Retry confirmation with a second live runner must again enforce the cap.
	s2 := startSleeper()
	confirmed2 := time.Now().UTC()
	repoTask.CheckSpec.ConfirmedAt = &confirmed2
	repoTask.RunnerPID = s2.Process.Pid
	repoTask.RunnerStart = ProcessStart(s2.Process.Pid)
	writeMetaInPlace(repoTask)

	if level, from, err := TaskCapOf(s2.Process.Pid, ""); err != nil || level != AutonomyWorkspace || from != repoTask.ID {
		t.Fatalf("TaskCapOf retried confirmed check = (%q, %q, %v), want (workspace, %s, nil)", level, from, err, repoTask.ID)
	}

	// Once the check reaches a final state, the task must be evicted from both
	// reprobe and activeByPID.
	repoTask.Check = &TaskCheck{Command: "make test", State: checkPassed}
	writeMetaInPlace(repoTask)
	if level, from, err := TaskCapOf(s2.Process.Pid, ""); err != nil || level != "" || from != "" {
		t.Fatalf("TaskCapOf after confirmed check settled = (%q, %q, %v), want uncapped", level, from, err)
	}
	taskCapIdx.mu.Lock()
	_, settledReprobed := taskCapIdx.reprobe[repoTask.ID]
	_, settledPID := taskCapIdx.activeByPID[s2.Process.Pid]
	taskCapIdx.mu.Unlock()
	if settledReprobed || settledPID {
		t.Fatalf("settled confirmed check still tracked: reprobe=%v activeByPID=%v", settledReprobed, settledPID)
	}
}

// K13: drainQueueFromCheck must use single-shot `task _drain --once` so it
// immediately drains newly unblocked queued tasks even when another waker holds
// .drain.lock, and must strip caller identity env vars before spawning.
func TestDrainQueueFromCheckBypassesHeldDrainLockAndStripsCallerEnv(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat >/dev/null\nexit 0")

	// Unit-check stripTaskCallerEnv directly.
	filtered := stripTaskCallerEnv([]string{
		"PATH=/usr/bin",
		"LOOM_TASK_ID=t-1",
		"LOOM_RUN_ID=r-1",
		"LOOM_RUN_DIR=/tmp/r-1",
		"LOOM_LAUNCH_ID=l-1",
		"LOOM_TERMINAL_ID=term-1",
		"KEEP_ME=ok",
	})
	if want := []string{"PATH=/usr/bin", "KEEP_ME=ok"}; !slices.Equal(filtered, want) {
		t.Fatalf("stripTaskCallerEnv = %v, want %v", filtered, want)
	}

	// Wrap testRunner so we record argv and any leaked LOOM_* caller vars seen
	// by the spawned `_drain --once` (and `_run`) processes.
	realRunner := testRunner(t, dir)
	envLog := filepath.Join(dir, "drain-invocations.log")
	wrapper := taskTestScript(t, filepath.Join(dir, "drain-wrap"), `printf 'ARGS=%s\n' "$*" >> "`+envLog+`"
env | grep -E '^LOOM_(TASK_ID|RUN_ID|RUN_DIR|LAUNCH_ID|TERMINAL_ID)=' >> "`+envLog+`" || true
exec "`+realRunner+`" "$@"`)

	qDir := t.TempDir()
	q := TaskMeta{
		ID: "queued-behind-lock", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC",
		Autonomy: AutonomyFull, Status: TaskQueued, QueueReason: QueueLimitTotal,
		Created: time.Now().UTC(), Workdir: qDir, WriteRoot: qDir,
		Executable: wrapper,
	}
	writeTaskRecord(t, q)
	promptPath, err := TaskFile(q.ID, "prompt.md")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(promptPath, []byte("queued prompt"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Simulate an existing sleeping waker holding .drain.lock.
	lockFile, ok, err := tryQueueFile(".drain.lock")
	if err != nil || !ok {
		t.Fatalf("tryDrainLock failed: ok=%v err=%v", ok, err)
	}
	defer func() {
		if lockFile != nil {
			_ = lockFile.Close()
		}
	}()

	// Populate all five caller env vars to verify drainQueueFromCheck strips them.
	t.Setenv("LOOM_TASK_ID", "checking-task")
	t.Setenv("LOOM_RUN_ID", "checking-run")
	t.Setenv("LOOM_RUN_DIR", "/tmp/checking-run")
	t.Setenv("LOOM_LAUNCH_ID", "checking-launch")
	t.Setenv("LOOM_TERMINAL_ID", "checking-term")

	if err := drainQueueFromCheck(); err != nil {
		t.Fatalf("drainQueueFromCheck: %v", err)
	}

	// The queued task must start and finish while .drain.lock is still held.
	awaitTaskCondition(t, func() bool {
		return mustRead(t, q.ID).Status != TaskQueued
	})
	got, err := waitTask(q.ID, 10*time.Second)
	if err != nil || got.Status != TaskDone {
		t.Fatalf("queued task did not finish while .drain.lock held: %+v %v", got, err)
	}

	// Release .drain.lock and wait for the detached `_drain --once` helper to exit.
	_ = lockFile.Close()
	lockFile = nil
	awaitNoWaker(t)

	logBytes, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	if !strings.Contains(logText, "ARGS=task _drain --once") {
		t.Fatalf("expected `task _drain --once` invocation, got:\n%s", logText)
	}
	for _, leaked := range []string{"LOOM_TASK_ID=", "LOOM_RUN_ID=", "LOOM_RUN_DIR=", "LOOM_LAUNCH_ID=", "LOOM_TERMINAL_ID="} {
		if strings.Contains(logText, leaked) {
			t.Fatalf("drainQueueFromCheck leaked %s into child process:\n%s", leaked, logText)
		}
	}
}
