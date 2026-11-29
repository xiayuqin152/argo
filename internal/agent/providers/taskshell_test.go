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

// UT-05: workspace-shell edits files and runs any shell command, but a Claude
// worker cannot start sub-agents; Codex keeps its workspace-write sandbox.
func TestWorkspaceShellAutonomy(t *testing.T) {
	args, err := AutonomyArgs("claude", AutonomyShell, false)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--permission-mode", "acceptEdits", "--allowedTools", "Bash,Read,Write,Edit,Glob,Grep", "--disallowedTools", "Agent,Task"}
	if !slices.Equal(args, want) {
		t.Fatalf("claude args: %q", args)
	}
	for _, resume := range []bool{false, true} {
		shell, err1 := AutonomyArgs("codex", AutonomyShell, resume)
		workspace, err2 := AutonomyArgs("codex", AutonomyWorkspace, resume)
		if err1 != nil || err2 != nil || !slices.Equal(shell, append(workspace, codexNoAgentConfig...)) {
			t.Fatalf("codex resume=%v: %q %q %v %v", resume, shell, workspace, err1, err2)
		}
	}
	if !ValidAutonomy(AutonomyShell) || ValidAutonomy("shell") {
		t.Fatal("ValidAutonomy")
	}
	if err := ValidateRoles([]Role{{Name: "tester", CLI: "dscc", Autonomy: AutonomyShell}}); err != nil {
		t.Fatalf("role: %v", err)
	}
	if note := autonomyNotes[AutonomyShell]; !strings.Contains(note, "shell 命令") || !strings.Contains(note, "子 Agent") {
		t.Fatalf("note: %q", note)
	}
	// A profile cannot widen it with its own permission flags.
	p := model.Profile{Name: "CC", Engine: "claude", Command: "claude", Args: []string{"--allowedTools", "Agent"}}
	if err := validateTaskProfile(p, AutonomyShell); err == nil {
		t.Fatal("profile override accepted")
	}
}

// BG78-01: a level is within another when it grants no capability the other
// lacks; workspace (sub-agents) and workspace-shell (shell) are incomparable,
// so neither may start the other and their common level is readonly.
func TestAutonomyNarrowing(t *testing.T) {
	t.Parallel()
	r, w, s, f := AutonomyReadonly, AutonomyWorkspace, AutonomyShell, AutonomyFull
	for _, c := range []struct {
		level, limit, meet string
		within             bool
	}{
		{r, r, r, true}, {r, w, r, true}, {r, s, r, true}, {r, f, r, true},
		{w, r, r, false}, {w, w, w, true}, {w, s, r, false}, {w, f, w, true},
		{s, r, r, false}, {s, w, r, false}, {s, s, s, true}, {s, f, s, true},
		{f, r, r, false}, {f, w, w, false}, {f, s, s, false}, {f, f, f, true},
	} {
		if got := autonomyWithin(c.level, c.limit); got != c.within {
			t.Errorf("within(%s, %s) = %v", c.level, c.limit, got)
		}
		if got := stricterAutonomy(c.level, c.limit); got != c.meet {
			t.Errorf("stricter(%s, %s) = %s, want %s", c.level, c.limit, got, c.meet)
		}
	}
	if autonomyWithin("root", f) || autonomyWithin(r, "root") {
		t.Error("an unknown level is within something")
	}
}

// A workspace-shell task is a writer (it records its checkout as WriteRoot,
// which the single-writer check uses) and its CLI
// gets the shell allow list and the sub-agent deny list.
func TestWorkspaceShellTaskRuns(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	argvLog := filepath.Join(dir, "argv.log")
	t.Setenv("ARGV_LOG", argvLog)
	taskTestScript(t, filepath.Join(dir, "claude"), `printf "%s\n" "$*" >> "$ARGV_LOG"
cat > "$ARGV_LOG.stdin"`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	task, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyShell, Name: "shell", Workdir: dir, Prompt: "跑测试"}, runner)
	if err != nil || task.Autonomy != AutonomyShell || task.WriteRoot == "" {
		t.Fatalf("start: %+v %v", task, err)
	}
	if done, err := waitTask(task.ID, 10*time.Second); err != nil || !done.Ended() {
		t.Fatalf("wait: %+v %v", done, err)
	}
	b, _ := os.ReadFile(argvLog)
	if !strings.Contains(string(b), "--permission-mode acceptEdits --allowedTools Bash,Read,Write,Edit,Glob,Grep --disallowedTools Agent,Task") {
		t.Fatalf("argv: %s", b)
	}
	if in, _ := os.ReadFile(argvLog + ".stdin"); !strings.Contains(string(in), "自主级别 workspace-shell") {
		t.Fatalf("worker was not told its level:\n%s", in)
	}
}
