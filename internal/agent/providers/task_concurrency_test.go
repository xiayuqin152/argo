package providers

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/testisolate"
)

func TestTaskSendProbeProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv("ARGO_TASK_SEND_PROBE") != "1" {
		return
	}
	next, err := SendTask("parent", "continue", os.Getenv("ARGO_TASK_PROBE_RUNNER"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(12)
	}
	fmt.Println(next.ID)
	os.Exit(0)
}

func TestTaskSendAcrossProcesses(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "sleep 0.1", 0)
	runner := testRunner(t, dir)
	writeTaskFixture(t, TaskMeta{ID: "parent", Engine: "claude", CLI: "claude", Autonomy: AutonomyReadonly, SessionID: "session", Workdir: dir, Status: TaskDone, Created: time.Now()}, "original")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmds := make([]*exec.Cmd, 2)
	outs := make([]bytes.Buffer, 2)
	for i := range cmds {
		cmds[i] = exec.Command(binary, "-test.run=^TestTaskSendProbeProcess$")
		cmds[i].Env = append(os.Environ(), "ARGO_TASK_SEND_PROBE=1", "ARGO_TASK_PROBE_RUNNER="+runner)
		cmds[i].Stdout = &outs[i]
		cmds[i].Stderr = &outs[i]
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
	}
	success := 0
	for _, cmd := range cmds {
		if err := cmd.Wait(); err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("cross-process send successes=%d output=%s / %s", success, outs[0].String(), outs[1].String())
	}
	tasks, err := ListTasks()
	if err != nil {
		t.Fatal(err)
	}
	children := 0
	for _, task := range tasks {
		if task.Prev != "parent" {
			continue
		}
		children++
		if _, err := waitTask(task.ID, 5*time.Second); err != nil {
			_ = StopTask(task.ID)
			t.Fatal(err)
		}
		_, _ = syscall.Wait4(task.RunnerPID, nil, 0, nil)
	}
	if children != 1 {
		t.Fatalf("published %d successors", children)
	}
	if _, err := SendTask("parent", "stale ancestor", runner); err == nil {
		t.Fatal("stale ancestor resumed again")
	}
}

func TestTaskRunnerAcrossProcesses(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	release := testisolate.NewGate(t)
	pids := filepath.Join(dir, "pids")
	taskTestScript(t, filepath.Join(dir, "claude"), fmt.Sprintf("cat >/dev/null\necho $$ >> %q\n%s || exit $?\necho '{\"type\":\"result\",\"is_error\":false,\"result\":\"ok\"}'", pids, release.Command()))
	writeTaskFixture(t, TaskMeta{ID: "once", Engine: "claude", CLI: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting, Created: time.Now()}, "x")
	binary, _ := os.Executable()
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	var first *taskTestProcess
	if err := withTaskLock("once", func() error {
		first = startTaskTestProcess(t, exec.Command(binary, "-test.run=^TestTaskRunnerProcess$", "--", "once"))
		cur, err := ReadTask("once")
		if err != nil {
			return err
		}
		cur.RunnerPID = first.cmd.Process.Pid
		cur.RunnerStart = ProcessStart(cur.RunnerPID)
		return writeTask(cur)
	}); err != nil {
		t.Fatal(err)
	}
	// Keep the CLI's parent alive until it has completed its own Cmd.Wait.
	// This runs before startTaskTestProcess's terminating Scope fallback.
	t.Cleanup(func() {
		release.Release()
		select {
		case <-first.done:
			return
		case <-time.After(5 * time.Second):
		}
		if err := StopTask("once"); err != nil {
			t.Errorf("stop fixture task before runner cleanup: %v", err)
		}
		select {
		case <-first.done:
		case <-time.After(5 * time.Second):
			t.Error("fixture runner did not complete CLI Wait before Scope fallback")
		}
	})
	awaitTaskCondition(t, func() bool { b, _ := os.ReadFile(pids); return len(b) > 0 })
	if lock, err := taskRunnerLock("once"); err == nil || !strings.Contains(err.Error(), "runner_busy") {
		if lock != nil {
			lock.Close()
		}
		t.Fatalf("cross-process runner.lock did not report runner_busy: %v", err)
	}
	second := exec.Command(binary, "-test.run=^TestTaskRunnerProcess$", "--", "once")
	out, err := second.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "not assigned to runner process") {
		t.Fatalf("duplicate/unassigned runner: %s %v", out, err)
	}
	release.Release()
	select {
	case <-first.done:
		if first.err != nil {
			t.Fatal(first.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runner stuck")
	}
	b, _ := os.ReadFile(pids)
	if len(strings.Fields(string(b))) != 1 {
		t.Fatalf("native started multiple times: %s", b)
	}
}

func TestTaskWriteRateLimitNeverReplays(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, autonomy := range []string{AutonomyFull, AutonomyWorkspace} {
		t.Run(autonomy, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			counter := filepath.Join(dir, "effects")
			taskTestScript(t, filepath.Join(dir, "claude"), fmt.Sprintf("cat >/dev/null\necho changed >> %q\necho 'API Error: 429 Too Many Requests' >&2\necho '{\"type\":\"result\",\"is_error\":true,\"result\":\"API Error: 429 Too Many Requests\"}'\nexit 1", counter))
			writeTaskFixture(t, TaskMeta{ID: "write", Engine: "claude", CLI: "claude", Autonomy: autonomy, Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}, "write")
			if err := RunTask("write"); err != nil {
				t.Fatal(err)
			}
			meta, err := ReadTask("write")
			b, _ := os.ReadFile(counter)
			if err != nil || meta.Status != TaskFailed || meta.Attempts != 0 || len(strings.Fields(string(b))) != 1 {
				t.Fatalf("write replayed: %+v effects=%s %v", meta, b, err)
			}
		})
	}
}

func TestTaskCancelReadonlyBackoffAndArchive(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	counter := filepath.Join(dir, "starts")
	progress := protocolFrame(t, TaskFrame{Kind: "progress", Summary: "first generation"})
	raw := jsonLines(t, object{"type": "assistant", "message": object{"content": []any{object{"type": "text", "text": progress}}}}, object{"type": "result", "is_error": true, "result": "429 Too Many Requests"})
	taskTestScript(t, filepath.Join(dir, "claude"), fmt.Sprintf("cat >/dev/null\necho started >> %q\ncat <<'JSON'\n%sJSON\nexit 1", counter, raw))
	old := taskRetryBase
	taskRetryBase = time.Minute
	t.Setenv("LOOM_TEST_TASK_RETRY_BASE", taskRetryBase.String())
	t.Cleanup(func() { taskRetryBase = old })
	path := writeTaskFixture(t, TaskMeta{ID: "retry", Engine: "claude", CLI: "claude", Autonomy: AutonomyReadonly, Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}, "read")
	done := make(chan error, 1)
	go func() { done <- RunTask("retry") }()
	awaitTaskCondition(t, func() bool { meta, _ := ReadTask("retry"); return meta.RetryAt != nil && meta.Attempts == 1 })
	meta, _, next, err := TaskTranscriptSnapshot("retry", 123, 0)
	if err != nil || meta.Attempts != 1 || next != 0 || meta.Report != nil || meta.Coordination.Progress != nil {
		t.Fatalf("new generation read old data: %+v next=%d %v", meta, next, err)
	}
	for _, name := range []string{"events.jsonl", "stderr.log", "output.md"} {
		if _, err := os.Stat(filepath.Join(path, name)); !os.IsNotExist(err) {
			t.Fatalf("old %s survived in new generation: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(path, "retry-0-"+name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := StopTask("retry"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel waited through backoff")
	}
	meta, _ = ReadTask("retry")
	b, _ := os.ReadFile(counter)
	if meta.Status != TaskCancelled || meta.Attempts != 1 || meta.RetryAt != nil || meta.Error != "" || len(strings.Fields(string(b))) != 1 {
		t.Fatalf("cancelled retry restarted: %+v %s", meta, b)
	}
}

func TestTaskFailureBeforeRetryLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "dscc"), "exit 1")
	for _, code := range []string{"runner_lost", "task_cleanup_failed"} {
		at := time.Now().UTC()
		meta := TaskMeta{ID: code, CLI: "dscc", Engine: "claude", Workdir: dir, Autonomy: AutonomyReadonly,
			Status: TaskStarting, Attempts: 1, RetryAt: &at, Created: at}
		writeTaskFixture(t, meta, "retry")
		if code == "runner_lost" {
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(errTaskRunnerLost)
			if _, err := runTaskAttempt(ctx, mustRead(t, meta.ID)); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := failTaskCleanup(meta.ID, errTaskRunnerLost); err == nil {
				t.Fatal("lost cleanup error")
			}
		}
		got := mustRead(t, meta.ID)
		if !got.Ended() || got.PID != 0 || got.ErrorCode != code || got.RetryAt != nil {
			t.Errorf("%s: status=%s code=%s pid=%d retry=%v", code, got.Status, got.ErrorCode, got.PID, got.RetryAt)
		}
	}
}

func TestTaskIndependentRealWorktrees(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	main, other := filepath.Join(dir, "checkout"), filepath.Join(dir, "linked")
	if err := os.MkdirAll(main, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", main}, args...)...)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, b)
		}
	}
	git("init", "-q")
	git("-c", "user.name=fixture", "-c", "user.email=fixture@invalid", "commit", "--allow-empty", "-qm", "fixture")
	git("worktree", "add", "--detach", "-q", other)
	if err := os.MkdirAll(filepath.Join(main, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	writeTaskFixture(t, TaskMeta{ID: "owner", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: main, WriteRoot: main, Status: TaskRunning, PID: os.Getpid(), Created: time.Now()}, "writer")
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	runner := testRunner(t, dir)
	if _, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: filepath.Join(main, "src"), Prompt: "write"}, runner); err == nil || !strings.Contains(err.Error(), "write_conflict") {
		t.Fatalf("same checkout: %v", err)
	}
	for _, spec := range []TaskSpec{{CLI: "claude", Workdir: other, Prompt: "write separate checkout"}, {CLI: "claude", Workdir: main, Autonomy: AutonomyReadonly, Prompt: "read shared checkout"}} {
		done := tasker{t}.await(StartTaskSpec(spec, runner))
		if done.Status != TaskDone {
			t.Fatalf("independent work rejected: %+v", done)
		}
	}
}

func TestTaskDeadOwnerReleasesSessionAndCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "dead", Engine: "claude", CLI: "claude", Autonomy: AutonomyFull, NativeHome: filepath.Join(dir, ".claude"), SessionID: "dead-session", Workdir: dir, WriteRoot: dir, Status: TaskRunning, RunnerPID: os.Getpid(), RunnerStart: "different-pid-start", Created: time.Now().Add(-time.Minute)}, "write")
	if err := WithTaskLaunchLock(func() error { return CheckTaskSessionBusy("claude", filepath.Join(dir, ".claude"), "dead-session") }); err != nil {
		t.Fatalf("stale owner retained native session: %v", err)
	}
	fakeCLI(t, filepath.Join(dir, "claude"), filepath.Join(dir, "rec"), jsonLines(t, claudeStream(reportBlock, false)...), "", "", 0)
	done := tasker{t}.await(StartTaskSpec(TaskSpec{CLI: "claude", Workdir: dir, Prompt: "next writer"}, testRunner(t, dir)))
	if done.Status != TaskDone {
		t.Fatalf("stale writer retained checkout: %+v", done)
	}
}

func TestTaskProfileExactNameAndAmbiguousCase(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	config := `{"profiles":[{"name":"case","engine":"claude","command":"claude","args":["--model","small"]},{"name":"Case","engine":"claude","command":"claude","args":["--model","complex"]}]}`
	if err := os.WriteFile(filepath.Join(dir, "config", "loom", "config.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := TaskProfile("Case")
	if err != nil || p.Name != "Case" || p.Args[1] != "complex" {
		t.Fatalf("exact profile lost: %+v %v", p, err)
	}
	if _, err := TaskProfile("CASE"); err == nil {
		t.Fatal("ambiguous case guessed a profile")
	}
}
