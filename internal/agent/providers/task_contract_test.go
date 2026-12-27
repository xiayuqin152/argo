package providers

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/paths"
	"loom/internal/testisolate"
)

func TestSendTaskSingleSuccessor(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "sleep 0.1", 0)
	runner := testRunner(t, dir)
	writeTaskFixture(t, TaskMeta{ID: "parent", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "session", Workdir: dir, Status: TaskDone, Created: time.Now()}, "original")
	var wg sync.WaitGroup
	results := make(chan TaskMeta, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if next, err := SendTask("parent", "continue", runner); err == nil {
				results <- next
			}
		}()
	}
	wg.Wait()
	close(results)
	var successors []TaskMeta
	for next := range results {
		successors = append(successors, next)
		_ = StopTask(next.ID)
		if _, err := waitTask(next.ID, 5*time.Second); err != nil {
			t.Fatal(err)
		}
		_, _ = syscall.Wait4(next.RunnerPID, nil, 0, nil)
	}
	if len(successors) != 1 {
		t.Fatalf("same native session got %d successors, want exactly one", len(successors))
	}
	if next, err := SendTask("parent", "stale ancestor", runner); err == nil {
		_ = StopTask(next.ID)
		_, _ = waitTask(next.ID, 5*time.Second)
		t.Fatal("ended ancestor created another continuation")
	}
}

func TestAgainTaskKeepsReadonly(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "codex"), filepath.Join(dir, "rec"), jsonLines(t, object{"type": "thread.started", "thread_id": "new"}, object{"type": "turn.completed"}), "", "", 0)
	writeTaskFixture(t, TaskMeta{ID: "parent", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskDone, Created: time.Now()}, "review")
	next := tasker{t}.await(AgainTask("parent", TaskSpec{CLI: "codex"}, testRunner(t, dir)))
	if next.Autonomy != AutonomyReadonly {
		t.Fatalf("provider switch escalated readonly to %q", next.Autonomy)
	}
}

func TestFinishTaskNativeFailureWithZeroExit(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "fatal", CLI: "codex", Engine: "codex", Status: TaskRunning, Created: time.Now()}
	dir := writeTaskFixture(t, meta, "x")
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(jsonLines(t, object{"type": "turn.failed", "error": object{"message": "503 upstream unavailable"}})), 0600); err != nil {
		t.Fatal(err)
	}
	finishTask(&meta, nil)
	if meta.Status != TaskFailed || !strings.Contains(meta.Error, "503") {
		t.Fatalf("fatal native result became success: %+v", meta)
	}
}

func TestTaskMemberOnlyReadsOwnExecution(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	meta := TaskMeta{ID: "round-two", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "same-session", Workdir: dir, Status: TaskDone, Created: time.Now()}
	task := writeTaskFixture(t, meta, "new prompt")
	writeLines(t, filepath.Join(dir, ".claude", "projects", ClaudeProjectPath(dir), "same-session.jsonl"), object{"type": "assistant", "uuid": "other-round", "message": object{"content": "another execution's answer"}})
	writeLines(t, filepath.Join(task, "events.jsonl"), object{"type": "assistant", "uuid": "this-round", "message": object{"content": []any{object{"type": "text", "text": "only this execution"}}}})
	var member taskMember
	if err := member.refresh(meta.ID, "lead"); err != nil {
		t.Fatal(err)
	}
	if got := lastAssistant(member.agent); got != "only this execution" {
		t.Fatalf("task answer came from shared session history: %q", got)
	}
}

func TestTaskRunnerKeepsSelectedProfile(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	config := `{"profiles":[{"name":"small","engine":"claude","command":"claude","args":["--model","small"]},{"name":"complex","engine":"claude","command":"claude","args":["--model","complex"]}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	rec := filepath.Join(dir, "rec")
	fakeCLI(t, filepath.Join(dir, "claude"), rec, jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	_ = tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "complex", Autonomy: AutonomyReadonly, Workdir: dir, Prompt: "research"}, testRunner(t, dir)))
	args := argList(t, rec, 0)
	if !slices.Contains(args, "complex") || slices.Contains(args, "small") {
		t.Fatalf("runner lost selected profile: %v", args)
	}
}

func TestRunTaskNeverReadsOldOutput(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "codex"), "cat >/dev/null\necho '{\"type\":\"thread.started\",\"thread_id\":\"new\"}'\necho '{\"type\":\"turn.completed\"}'")
	meta := TaskMeta{ID: "old-output", CLI: "codex", Engine: "codex", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
	task := writeTaskFixture(t, meta, "x")
	if err := os.WriteFile(filepath.Join(task, "output.md"), []byte(reportBlock), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RunTask(meta.ID); err != nil {
		t.Fatal(err)
	}
	got, err := ReadTask(meta.ID)
	if err != nil || got.Report != nil {
		t.Fatalf("old answer reused for a new execution: %+v %v", got, err)
	}
}

func TestTaskCheckoutWriterConflict(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "sleep 0.3", 0)
	runner := testRunner(t, dir)
	first, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "write one"}, runner)
	if err != nil {
		t.Fatal(err)
	}
	second, conflict := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "write two"}, runner)
	for _, x := range []TaskMeta{first, second} {
		if x.ID != "" {
			_ = StopTask(x.ID)
			_, _ = waitTask(x.ID, 5*time.Second)
			_, _ = syscall.Wait4(x.RunnerPID, nil, 0, nil)
		}
	}
	if conflict == nil || !strings.Contains(conflict.Error(), "write_conflict") {
		t.Fatalf("same checkout accepted a second writer: %v", conflict)
	}
}

func TestRunTaskSingleRunner(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	pids := filepath.Join(dir, "pids")
	release := testisolate.NewGate(t)
	taskTestScript(t, filepath.Join(dir, "claude"), fmt.Sprintf("cat >/dev/null\necho $$ >> %q\n%s || exit $?\necho '{\"type\":\"result\",\"is_error\":false,\"result\":\"ok\"}'", pids, release.Command()))
	meta := TaskMeta{ID: "single-runner", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
	writeTaskFixture(t, meta, "x")
	done := make(chan error, 2)
	pending := 1
	t.Cleanup(func() {
		release.Release()
		for pending > 0 {
			select {
			case <-done:
				pending--
			case <-time.After(5 * time.Second):
				if err := StopTask(meta.ID); err != nil {
					t.Errorf("stop fixture task before runner cleanup: %v", err)
				}
				for pending > 0 {
					select {
					case <-done:
						pending--
					case <-time.After(5 * time.Second):
						t.Error("fixture runner did not complete CLI Wait before Scope fallback")
						return
					}
				}
			}
		}
	})
	go func() { done <- RunTask(meta.ID) }()
	awaitTaskCondition(t, func() bool { b, _ := os.ReadFile(pids); return len(b) > 0 })
	pending++
	go func() { done <- RunTask(meta.ID) }()
	// The duplicate must refuse while the original CLI is still held.
	select {
	case err := <-done:
		pending--
		if err == nil || !strings.Contains(err.Error(), "runner_busy") {
			t.Fatalf("duplicate runner was not refused: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("duplicate runner did not refuse before release")
	}
	release.Release()
	select {
	case err := <-done:
		pending--
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not finish")
	}
	b, err := os.ReadFile(pids)
	if err != nil || len(strings.Fields(string(b))) != 1 {
		t.Fatalf("duplicate runner launched native CLI more than once: %q %v", b, err)
	}
}

func TestStartTaskSpecOwnership(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, scenario := range []struct {
		name, second       string
		readonly, conflict bool
	}{
		{"same checkout", "src", false, true},
		{"symlink alias", "alias", false, true},
		{"different checkout", "other", false, false},
		{"readonly shares checkout", "src", true, false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			checkout := filepath.Join(dir, "checkout")
			for _, root := range []string{checkout, filepath.Join(dir, "other")} {
				if err := os.MkdirAll(filepath.Join(root, ".git"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/test\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(filepath.Join(checkout, "src"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(checkout, filepath.Join(dir, "alias")); err != nil {
				t.Fatal(err)
			}
			writeTaskFixture(t, TaskMeta{ID: "writer", CLI: "claude", Engine: "claude", Workdir: checkout, Autonomy: AutonomyFull, Status: TaskRunning, PID: os.Getpid(), Created: time.Now()}, "write")
			fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
			second := filepath.Join(dir, scenario.second)
			if scenario.second == "src" {
				second = filepath.Join(checkout, "src")
			}
			autonomy := AutonomyFull
			if scenario.readonly {
				autonomy = AutonomyReadonly
			}
			next, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: second, Autonomy: autonomy, Prompt: "second"}, testRunner(t, dir))
			if next.ID != "" {
				_ = StopTask(next.ID)
				_, _ = waitTask(next.ID, 5*time.Second)
				_, _ = syscall.Wait4(next.RunnerPID, nil, 0, nil)
			}
			// Do not let the finishing fake runner drain the intentionally queued owner.
			_ = StopTask("writer")
			if (err != nil) != scenario.conflict {
				t.Fatalf("conflict=%v, error=%v", scenario.conflict, err)
			}
		})
	}
	for _, state := range []string{TaskQueued, TaskRunning} {
		t.Run("session "+state, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), "", "", "", 0)
			writeTaskFixture(t, TaskMeta{ID: "original", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "same", Workdir: dir, Status: TaskDone, Created: time.Now()}, "x")
			writeTaskFixture(t, TaskMeta{ID: "busy", CLI: "claude", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "same", Workdir: dir, Status: state, PID: os.Getpid(), Created: time.Now()}, "y")
			if _, err := SendTask("original", "more", testRunner(t, dir)); err == nil || !strings.Contains(err.Error(), "session_busy") {
				t.Fatalf("resumed occupied session: %v", err)
			}
		})
	}
}

func TestTaskProfileAuthority(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, profile := range []model.Profile{
		{Name: "resume", Engine: "claude", Args: []string{"-r", "other-session"}},
		{Name: "cwd", Engine: "codex", Args: []string{"--cd", "/another-checkout"}},
	} {
		if err := validateTaskProfile(profile, AutonomyFull); err == nil {
			t.Errorf("accepted runner identity/workdir override: %v", profile.Args)
		}
	}
	for _, args := range [][]string{
		{"--dangerously-bypass-approvals-and-sandbox"}, {"--sandbox=workspace-write"}, {"-cdangerous='x'"}, {"--config", "sandbox_mode='danger-full-access'"}, {"--profile", "opaque"}, {"--allowedTools", "Bash"}, {"--settings", "opaque.json"},
	} {
		if err := validateTaskProfile(model.Profile{Name: "restricted", Engine: "codex", Args: args}, AutonomyReadonly); err == nil {
			t.Errorf("accepted readonly override: %v", args)
		}
	}
	if err := validateTaskProfile(model.Profile{Name: "complex", Engine: "codex", Args: []string{"-c", "model='gpt-6.1-sol'"}}, AutonomyReadonly); err != nil {
		t.Fatal(err)
	}
	t.Run("wrapper home is default or explicit", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		home, source, err := taskHome(model.Profile{Command: "dscc", Engine: "claude"})
		if err != nil || home != paths.Canonical(filepath.Join(dir, ".claude")) || source != "native-default" {
			t.Fatalf("default wrapper home: %q %q %v", home, source, err)
		}
		home, source, err = taskHome(model.Profile{Command: "dscc", Engine: "claude", NativeHome: dir})
		if err != nil || home != paths.Canonical(dir) || source != "profile.native_home" {
			t.Fatalf("explicit home: %q %q %v", home, source, err)
		}
	})
	t.Run("interactive owner does not own the project", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		m := model.Manifest{ID: "leader", Created: time.Now(), CWD: dir, Profile: model.Profile{Engine: "claude", Command: "claude"}, RootSessionID: "native", NativeHome: filepath.Join(dir, ".claude"), Leader: true}
		if err := store.Create(m); err != nil {
			t.Fatal(err)
		}
		if err := checkTaskOwnership(nil, TaskMeta{Workdir: dir, WriteRoot: dir, Engine: "claude", SessionID: "child", Autonomy: AutonomyFull}); err != nil {
			t.Fatalf("leader prevented delegation: %v", err)
		}
		if err := checkTaskOwnership(nil, TaskMeta{Workdir: dir, Engine: "claude", SessionID: "native", NativeHome: m.NativeHome, Autonomy: AutonomyReadonly, Resume: true}); err == nil {
			t.Fatal("resumed interactive native owner")
		}
	})
}
