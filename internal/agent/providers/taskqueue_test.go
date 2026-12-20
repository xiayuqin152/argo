package providers

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/install"
	"loom/internal/testisolate"
)

func writeTaskConfig(t *testing.T, body string) {
	t.Helper()
	var cfg map[string]any
	if err := json.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatal(err)
	}
	var profiles map[string]any
	_ = json.Unmarshal([]byte(taskTestConfig), &profiles)
	cfg["profiles"] = profiles["profiles"]
	data, _ := json.Marshal(cfg)
	body = string(data)
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadTaskLimits(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	limits, err := LoadTaskLimits()
	if err != nil || limits.Total != defaultTaskLimit || len(limits.Per) != 0 {
		t.Fatalf("default: %+v %v", limits, err)
	}
	writeTaskConfig(t, `{"tasks":{"limit":4,"limits":{"claude":2,"dscc":1}}}`)
	limits, err = LoadTaskLimits()
	if err != nil || limits.Total != 4 || limits.Per["claude"] != 2 || limits.Per["dscc"] != 1 {
		t.Fatalf("configured: %+v %v", limits, err)
	}
	if n, byEngine, ok := limits.LimitFor(TaskMeta{CLI: "gemcc", Engine: "claude"}); !ok || n != 2 || !byEngine {
		t.Fatalf("engine limit: %d %v %v", n, byEngine, ok)
	}
	if n, byEngine, ok := limits.LimitFor(TaskMeta{CLI: "dscc", Engine: "claude"}); !ok || n != 1 || byEngine {
		t.Fatalf("command limit must win over engine: %d %v %v", n, byEngine, ok)
	}
	engineOnly := TaskLimits{Total: 10, Per: map[string]int{"claude": 2}}
	active := []TaskMeta{{CLI: "gemcc", Engine: "claude"}, {CLI: "dscc", Engine: "claude"}}
	if engineOnly.Fits(active, TaskMeta{CLI: "mycc", Engine: "claude"}) {
		t.Fatal("engine limit counted only one CLI")
	}
	if !engineOnly.Fits(active[:1], TaskMeta{CLI: "mycc", Engine: "claude"}) {
		t.Fatal("engine limit rejected below the limit")
	}
	for _, bad := range []string{
		`{"tasks":{"limit":0}}`,
		`{"tasks":{"limit":-1}}`,
		`{"tasks":{"limits":{"claude":0}}}`,
		`{"tasks":{"limits":{"claude":1,"CLAUDE":2}}}`,
		`{"tasks":{"limit":"many"}}`,
	} {
		writeTaskConfig(t, bad)
		if _, err := LoadTaskLimits(); err == nil {
			t.Errorf("accepted broken config %s", bad)
		}
	}
}

func TestListTasksAfterDrainDependencyOrder(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	// Directory order is the reverse of admission order. The first block
	// must reach the next task in this drain, before any CLI refresh.
	now := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "z-failed", Status: TaskFailed, Created: now.Add(-2 * time.Second)}, "")
	writeTaskFixture(t, TaskMeta{ID: "b-parent", Status: TaskQueued, After: []string{"z-failed"}, Created: now.Add(-time.Second)}, "")
	writeTaskFixture(t, TaskMeta{ID: "a-child", Status: TaskQueued, After: []string{"b-parent"}, Created: now}, "")

	tasks, drainErr, listErr := ListTasksAfterDrain()
	if drainErr != nil || listErr != nil || len(tasks) != 3 || tasks[2].ID != "z-failed" {
		t.Fatalf("list after drain: %+v, %v, %v", tasks, drainErr, listErr)
	}
	for i, id := range []string{"a-child", "b-parent"} {
		m := tasks[i]
		if m.ID != id || m.Status != TaskQueued || m.Outcome != OutcomeBlocked || !strings.Contains(m.BlockedReason, tasks[i+1].ID) {
			t.Fatalf("expected %s blocked by %s, got %+v", id, tasks[i+1].ID, m)
		}
	}
}

func TestTaskWaitForCancelledPrerequisite(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "parent", Status: TaskQueued, StopRequested: true}, "")
	writeTaskFixture(t, TaskMeta{ID: "child", Status: TaskQueued, After: []string{"parent"}, Created: time.Now()}, "")
	// Observe the waiter's own drain, without a second pass by a queue waker.
	lock, ok, err := tryQueueFile(".drain.lock")
	if err != nil || !ok {
		t.Fatalf("drain lock: %v %v", ok, err)
	}
	defer lock.Close()
	rows, err := WaitTaskResults([]string{"parent", "child"}, time.Second)
	if err != nil || len(rows) != 2 || rows[0].Outcome != OutcomeCancelled || rows[1].Outcome != OutcomeBlocked {
		t.Fatalf("wait after queued cancellation: %v, parent=%s child=%s", err, mustRead(t, "parent").Outcome, mustRead(t, "child").Outcome)
	}
	if err := StopTask("child"); err != nil {
		t.Fatal(err)
	}
	rows, err = WaitTaskResults([]string{"child"}, time.Second)
	if err != nil || len(rows) != 1 || rows[0].Outcome != OutcomeCancelled || rows[0].BlockedReason != "" {
		t.Fatalf("cancelled dependent still blocked: %+v, %v", rows, err)
	}
}

func TestListTasksAfterDrainRejectsIncompleteQueue(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "a", Status: TaskQueued, StopRequested: true}, "")
	dir := writeTaskFixture(t, TaskMeta{ID: "z-broken", Status: TaskDone}, "")
	path := filepath.Join(dir, "meta.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}

	tasks, drainErr, listErr := ListTasksAfterDrain()
	if drainErr == nil || !strings.Contains(drainErr.Error(), "z-broken") || listErr == nil || !strings.Contains(listErr.Error(), path) {
		t.Fatalf("drain error %v, list error %v", drainErr, listErr)
	}
	if len(tasks) != 1 || tasks[0].ID != "a" || tasks[0].Status != TaskQueued || mustRead(t, "a").Status != TaskQueued {
		t.Fatalf("partial scan changed or hid the queued task: %+v", tasks)
	}
}

func TestQueueRejectedBeforeDispatch(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "queued", Status: TaskQueued, Workdir: dir, WriteRoot: dir, Executable: "/bin/false",
		Prev: "missing", QueueReason: QueueLimitTotal, QueueMessage: "waiting"}, "")
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	m := mustRead(t, "queued")
	if m.Status != TaskFailed || m.Error == "" || m.Dispatched != nil || m.QueueReason != "" || m.QueueMessage != "" {
		t.Fatalf("rejected task: status=%s err=%q queue=%q %q", m.Status, m.Error, m.QueueReason, m.QueueMessage)
	}
}

func TestStopActiveTasksExcludesDrain(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, id := range []string{"a", "b"} {
		writeTaskFixture(t, TaskMeta{ID: id, Run: "team", Status: TaskRunning}, "")
	}
	writeTaskFixture(t, TaskMeta{ID: "queued", Run: "team", Status: TaskQueued, Workdir: dir, Executable: "/bin/false"}, "")
	stopped := make(chan error, 1)
	// Pause after the first stop, before the batch reaches "queued".
	err := withTaskLock("b", func() error {
		go func() {
			_, err := StopActiveTasks("team")
			stopped <- err
		}()
		awaitTaskCondition(t, func() bool { return mustRead(t, "a").StopRequested })
		if drained, err := tryDrainQueue(t.Context()); drained || err != nil {
			t.Errorf("drain during batch: %v, %v", drained, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if m := mustRead(t, "queued"); !m.StopRequested || m.Dispatched != nil {
		t.Fatalf("queued member: stopped=%v dispatched=%v", m.StopRequested, m.Dispatched)
	}
}

func TestTaskQueueStartsWhenASlotFrees(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	release := testisolate.NewGate(t)
	// The first task blocks until the test releases it, so the second one
	// stays queued long enough to inspect.
	taskTestScript(t, filepath.Join(dir, "dscc"), `input=$(cat)
if printf "%s\n" "$input" | grep -qx one; then
  `+release.Command()+` || exit $?
fi
printf "%s\n" "$input"`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	var ids []string
	t.Cleanup(func() {
		release.Release()
		for _, id := range ids {
			if err := StopTask(id); err != nil {
				t.Error(err)
			}
		}
		for _, id := range ids {
			meta, err := waitTask(id, 4*time.Second)
			if err != nil {
				t.Error(err)
			}
			if meta.RunnerPID > 0 {
				if err := waitAdmissionTestActor(meta.RunnerPID); err != nil {
					t.Error(err)
				}
			}
		}
		awaitNoWaker(t)
	})

	first, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: "first", Workdir: dir, Prompt: "one"}, runner)
	if first.ID != "" {
		ids = append(ids, first.ID)
	}
	if err != nil || first.Status != TaskStarting || first.RunnerPID <= 0 {
		t.Fatalf("first: %+v %v", first, err)
	}
	second, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: "second", Workdir: dir, Prompt: "two"}, runner)
	if second.ID != "" {
		ids = append(ids, second.ID)
	}
	if err != nil || second.Status != "queued" || second.RunnerPID != 0 || second.Finished != nil {
		t.Fatalf("second must queue: %+v %v", second, err)
	}
	// WaitTask on a queued task must not converge it as a lost runner.
	current, err := waitTask(second.ID, 100*time.Millisecond)
	if err == nil || current.Status != "queued" {
		t.Fatalf("queued task was reconciled: %+v %v", current, err)
	}
	release.Release()
	done, err := waitTask(first.ID, 10*time.Second)
	if err != nil || done.Status != TaskDone {
		log, _ := os.ReadFile(filepath.Join(mustTaskDir(t, first.ID), "runner.log"))
		t.Fatalf("first did not finish: %+v %v\n%s", done, err, log)
	}
	// The finishing runner drains the queue by itself.
	done, err = waitTask(second.ID, 10*time.Second)
	if err != nil || done.Status != TaskDone || done.PID <= 0 {
		log, _ := os.ReadFile(filepath.Join(mustTaskDir(t, second.ID), "runner.log"))
		t.Fatalf("queued task was not started: %+v %v\n%s", done, err, log)
	}
}

func TestTaskQueueSurvivesMacRuntimeUpgrade(t *testing.T) {
	if isolate(t) {
		return
	}
	home := taskTestEnvironment(t)
	runtime := filepath.Join(home, "Library", "Application Support", "Argo", "runtime")
	t.Setenv("XDG_DATA_HOME", filepath.Join(runtime, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(runtime, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(runtime, "config"))
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	rec := filepath.Join(home, "rec")
	report := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	fakeCLI(t, filepath.Join(home, "claude"), rec, jsonLines(t, claudeStream(report, false)...), "", "", 0)
	runner := testRunner(t, home)
	layout, err := install.DefaultLayout()
	if err != nil {
		t.Fatal(err)
	}
	publicLink := layout.Link
	layout.Link = filepath.Join(runtime, "bin", "argo")
	v1, err := layout.Install(runner, "v1")
	if err != nil {
		t.Fatal(err)
	}
	oldExe := filepath.Join(v1, "argo")
	// Released builds recorded either the versioned executable or the public
	// link when it existed, even in the private task store.
	queued := []struct{ id, executable string }{
		{"queued-with-version", oldExe},
		{"queued-with-public-link", publicLink},
	}
	for _, saved := range queued {
		writeTaskFixture(t, TaskMeta{
			ID: saved.id, CLI: "claude", Engine: "claude", Workdir: home, Autonomy: AutonomyReadonly,
			SessionID: "native-" + saved.id, Resume: true,
			Status: TaskQueued, Created: time.Now(), Executable: saved.executable,
		}, "queued on v1")
	}
	for _, version := range []string{"v2", "v3"} {
		if _, err := layout.Install(runner, version); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(oldExe); !os.IsNotExist(err) {
		t.Fatalf("old runner was not pruned: %v", err)
	}
	drain := exec.Command(layout.Link, "task", "_drain", "--once")
	if out, err := drain.CombinedOutput(); err != nil {
		t.Fatalf("drain after upgrading: %v\n%s", err, out)
	}
	for i, saved := range queued {
		done, err := waitTask(saved.id, 10*time.Second)
		if err != nil || done.Status != TaskDone || done.Outcome != OutcomeReportedDone {
			log, _ := os.ReadFile(filepath.Join(mustTaskDir(t, saved.id), "runner.log"))
			t.Errorf("%s ended as %q: %s (outcome: %s, wait: %v)\n%s", saved.id, done.Status, done.Error, done.Outcome, err, log)
			continue
		}
		args := recorded(t, rec, "args", i)
		if !done.Resume || done.Autonomy != AutonomyReadonly || done.SessionID != "native-"+saved.id || !strings.Contains(args, "--resume\n"+done.SessionID+"\n") {
			t.Errorf("lost continuation of %s: session=%s args=%q", saved.id, done.SessionID, args)
		}
	}

	// An old public path, or a recent private one, must never send _run to
	// another installation when the private link has been replaced.
	if err := os.MkdirAll(filepath.Dir(publicLink), 0700); err != nil {
		t.Fatal(err)
	}
	taskTestScript(t, publicLink, `touch "$HOME/foreign-runner"; exit 99`)
	if err := os.Remove(layout.Link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(publicLink, layout.Link); err != nil {
		t.Fatal(err)
	}
	for id, path := range map[string]string{"old-public": publicLink, "new-private": layout.Link} {
		writeTaskFixture(t, TaskMeta{
			ID: id, CLI: "claude", Engine: "claude", Workdir: home, Autonomy: AutonomyReadonly,
			Status: TaskQueued, Created: time.Now(), Executable: path,
		}, "must not run")
		if err := DrainQueue(); err != nil {
			t.Fatal(err)
		}
		got, err := ReadTask(id)
		if err != nil || got.Status != TaskFailed || got.RunnerPID != 0 || !strings.Contains(got.Error, path) {
			t.Errorf("foreign task runner selected for %q: status=%q pid=%d error=%q (%v)", path, got.Status, got.RunnerPID, got.Error, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "foreign-runner")); !os.IsNotExist(err) {
		t.Fatalf("foreign runner was invoked: %v", err)
	}
}

func TestTaskRetriesRateLimitThenSucceeds(t *testing.T) {
	if isolate(t) {
		return
	}
	old := taskRetryBase
	taskRetryBase = 5 * time.Millisecond
	t.Setenv("LOOM_TEST_TASK_RETRY_BASE", taskRetryBase.String())
	t.Cleanup(func() { taskRetryBase = old })
	dir := taskTestEnvironment(t)
	counter := filepath.Join(dir, "attempts")
	taskTestScript(t, filepath.Join(dir, "dscc"), `n=$(cat "$COUNTER" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$COUNTER"
if [ "$n" -le 1 ]; then
  echo "API Error: 429 Too Many Requests" >&2
  exit 1
fi
echo "recovered"`)
	t.Setenv("COUNTER", counter)
	meta := TaskMeta{ID: "retry", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "old-session", Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
	writeTaskFixture(t, meta, "prompt")
	if err := RunTask(meta.ID); err != nil {
		t.Fatal(err)
	}
	current, err := ReadTask(meta.ID)
	if err != nil || current.Status != TaskDone || current.Attempts != 1 || current.Finished == nil {
		t.Fatalf("retry did not recover: %+v %v", current, err)
	}
	if current.SessionID == "old-session" {
		t.Fatal("retry reused the failed Claude session id")
	}
	if b, _ := os.ReadFile(filepath.Join(mustTaskDir(t, meta.ID), "output.md")); strings.TrimSpace(string(b)) != "recovered" {
		t.Fatalf("output: %q", b)
	}
}

func TestTaskRetryBudgetAndNonRetryable(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, tc := range []struct {
		name     string
		body     string
		attempts int
	}{
		{"exhausted", `echo "API Error: 529 overloaded" >&2; exit 1`, maxTaskRetries},
		{"notRetryable", `echo "API Error: 500 internal" >&2; exit 1`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := taskRetryBase
			taskRetryBase = 5 * time.Millisecond
			t.Setenv("LOOM_TEST_TASK_RETRY_BASE", taskRetryBase.String())
			t.Cleanup(func() { taskRetryBase = old })
			dir := taskTestEnvironment(t)
			taskTestScript(t, filepath.Join(dir, "dscc"), tc.body)
			meta := TaskMeta{ID: "retry", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "s", Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
			writeTaskFixture(t, meta, "prompt")
			if err := RunTask(meta.ID); err != nil {
				t.Fatal(err)
			}
			current, err := ReadTask(meta.ID)
			if err != nil || current.Status != "failed" || current.Attempts != tc.attempts || current.Finished == nil || current.RetryAt != nil {
				t.Fatalf("retry budget: %+v %v", current, err)
			}
		})
	}
}

func TestStopQueuedTaskDoesNotLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	dir := writeTaskFixture(t, TaskMeta{ID: "queued", CLI: "dscc", Engine: "claude", Name: "q", Workdir: root, WriteRoot: root, Status: TaskQueued, Created: time.Now()}, "prompt")
	if err := StopTask("queued"); err != nil {
		t.Fatal(err)
	}
	// A later drain may be unavailable. No runner owns a queued checkout.
	if err := checkTaskOwnership([]TaskMeta{mustRead(t, "queued")}, TaskMeta{ID: "next", WriteRoot: root}); err != nil {
		t.Fatalf("queued stop retained its checkout: %v", err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	current, err := ReadTask("queued")
	if err != nil || current.Status != TaskCancelled || current.Finished == nil || current.RunnerPID != 0 {
		t.Fatalf("stopped queued task: %+v %v", current, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runner.log")); !os.IsNotExist(err) {
		t.Fatalf("stopped queued task started a runner: %v", err)
	}
}

// A waiter must never see a retried 429 as finished: `loomd task wait`
// returns on the first terminal state it reads.
func TestTaskRetryNeverShowsFailedToWaiters(t *testing.T) {
	if isolate(t) {
		return
	}
	old := taskRetryBase
	taskRetryBase = 50 * time.Millisecond
	t.Setenv("LOOM_TEST_TASK_RETRY_BASE", taskRetryBase.String())
	t.Cleanup(func() { taskRetryBase = old })
	dir := taskTestEnvironment(t)
	counter := filepath.Join(dir, "attempts")
	t.Setenv("COUNTER", counter)
	taskTestScript(t, filepath.Join(dir, "dscc"), `n=$(cat "$COUNTER" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$COUNTER"
if [ "$n" -le 2 ]; then
  echo "API Error: 429 Too Many Requests" >&2
  exit 1
fi
echo "recovered"`)
	meta := TaskMeta{ID: "noflap", CLI: "dscc", Engine: "claude", Autonomy: AutonomyReadonly, SessionID: "s", Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
	writeTaskFixture(t, meta, "prompt")
	done := make(chan error, 1)
	go func() { done <- RunTask(meta.ID) }()
	var seen []string
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range seen {
				if s == "failed" {
					t.Fatalf("a waiter saw the retried task as failed: %v", seen)
				}
			}
			if cur, _ := ReadTask(meta.ID); cur.Status != TaskDone || cur.Attempts != 2 {
				t.Fatalf("final: %+v", cur)
			}
			return
		default:
		}
		if cur, err := ReadTask(meta.ID); err == nil && (len(seen) == 0 || seen[len(seen)-1] != cur.Status) {
			seen = append(seen, cur.Status)
		}
	}
}

// Codex 容量不足与限流一样走完整后台重试：第一轮失败不落地为终态，
// 第二轮恢复后任务完成。
func TestTaskRetriesCodexCapacity(t *testing.T) {
	if isolate(t) {
		return
	}
	old := taskRetryBase
	taskRetryBase = time.Millisecond
	t.Setenv("LOOM_TEST_TASK_RETRY_BASE", taskRetryBase.String())
	t.Cleanup(func() { taskRetryBase = old })
	dir := taskTestEnvironment(t)
	counter := filepath.Join(dir, "attempts")
	t.Setenv("COUNTER", counter)
	result := protocolFrame(t, TaskFrame{Kind: "result", Report: successfulReport()})
	taskTestScript(t, filepath.Join(dir, "codex"), `n=$(cat "$COUNTER" 2>/dev/null || echo 0)
n=$((n+1))
echo "$n" > "$COUNTER"
cat >/dev/null
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"capacity-thread"}
{"type":"turn.failed","error":{"message":"Selected model is at capacity. Please try a different model."}}
EOF
  exit 1
fi
cat <<'EOF'
{"type":"thread.started","thread_id":"capacity-thread"}
`+jsonLines(t, evidenceText("codex", "result", result))+`{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}
EOF`)
	meta := TaskMeta{ID: "codex-capacity-retry", CLI: "codex", Engine: "codex", Autonomy: AutonomyReadonly, SessionID: "capacity-thread", Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
	writeTaskFixture(t, meta, "prompt")
	done := make(chan error, 1)
	go func() { done <- RunTask(meta.ID) }()
	rows, err := WaitTaskResults([]string{meta.ID}, 5*time.Second)
	if runErr := <-done; runErr != nil {
		t.Fatal(runErr)
	}
	if err != nil || len(rows) != 1 {
		t.Fatalf("wait after capacity retry returned %d rows: %v", len(rows), err)
	}
	cur := rows[0]
	if cur.Status != TaskDone || cur.Attempts != 1 || cur.Outcome != OutcomeReportedDone || cur.Report == nil || cur.Report.Summary != successfulReport().Summary || cur.RetryAt != nil || cur.Error != "" {
		t.Fatalf("wait after capacity retry: %+v", cur)
	}
	if attempts, _ := os.ReadFile(counter); strings.TrimSpace(string(attempts)) != "2" {
		t.Fatalf("CLI 执行次数 = %q，想要 2", attempts)
	}
}

// Only an upstream error counts: a codex transcript that merely mentions 429
// or "overloaded" in tool output must not re-run the whole task.
func TestRateLimitedTaskIgnoresTranscriptNoise(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	dir := writeTaskFixture(t, TaskMeta{ID: "noise", CLI: "codex", Engine: "codex", Workdir: "/tmp", Status: "failed", Created: time.Now()}, "prompt")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("events.jsonl", `{"type":"item.completed","item":{"type":"command_execution","aggregated_output":"main.go:429: overloaded function f; HTTP 429 Too Many Requests handler"}}`+"\n"+
		`{"type":"turn.failed","error":{"message":"exit status 2"}}`+"\n")
	write("output.md", "fixed the 429 handler")
	write("stderr.log", "")
	if retryableTaskFailure(TaskMeta{ID: "noise", Engine: "codex"}) {
		t.Fatal("transcript noise counted as a rate limit")
	}
	write("events.jsonl", `{"type":"error","message":"unexpected status 429 Too Many Requests"}`+"\n")
	if !retryableTaskFailure(TaskMeta{ID: "noise", Engine: "codex"}) {
		t.Fatal("codex 429 error event not detected")
	}
}

// A queued task has no runner by design; waiting on it past the lost-runner
// grace must leave it queued, not converge it to failed.
func TestWaitKeepsQueuedTaskPastRunnerGrace(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	now := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "busy", CLI: "dscc", Engine: "claude", Workdir: "/tmp", Status: "running", RunnerPID: os.Getpid(), Created: now}, "p")
	writeTaskFixture(t, TaskMeta{ID: "waiting", CLI: "dscc", Engine: "claude", Workdir: "/tmp", Status: "queued", Created: now}, "p")
	current, err := waitTask("waiting", 2500*time.Millisecond)
	if err == nil || current.Status != "queued" || current.Finished != nil {
		t.Fatalf("queued task changed while waiting: %+v %v", current, err)
	}
}

// A task may wait in the concurrency queue longer than the startup timeout.
// Its startup clock begins when dispatched, while retry backoff retains a slot.
func TestQueueDispatchAndRetryPreserveTaskLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	now := time.Now()
	dispatched := TaskMeta{Status: TaskStarting, Created: now.Add(-time.Hour), Dispatched: &now}
	if !dispatched.Busy(now) || !taskActive(dispatched, now) {
		t.Fatal("queue time consumed the startup grace")
	}
	for _, tc := range []struct {
		name              string
		dispatched, retry *time.Time
	}{
		{"dispatched", &now, nil}, {"backoff", nil, &now},
	} {
		meta := TaskMeta{ID: tc.name, Status: TaskStarting, Created: now.Add(-time.Hour), Dispatched: tc.dispatched, RetryAt: tc.retry, RunnerPID: os.Getpid()}
		writeTaskFixture(t, meta, "prompt")
		since := time.Time{}
		got, err := reconcileTask(meta, &since)
		if err != nil || got.Status != TaskStarting {
			t.Fatalf("%s: %+v %v", tc.name, got, err)
		}
	}
	dir := writeTaskFixture(t, TaskMeta{ID: "resume-retry", Status: TaskFailed}, "prompt")
	if err := os.WriteFile(filepath.Join(dir, "stderr.log"), []byte("429 Too Many Requests"), 0600); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "resume-retry", Engine: "claude", Resume: true, SessionID: "native-session", Autonomy: AutonomyReadonly}
	meta.Report = successfulReport()
	meta.Crosscheck = []VerifiedCrosscheck{{Cmd: meta.Report.Verified[0].Cmd, Found: CrossOK}}
	meta.EmptySearches = 1
	if !planTaskRetry(&meta) || meta.SessionID != "native-session" || !meta.Resume || meta.Autonomy != AutonomyReadonly {
		t.Fatalf("retry lost continuation: %+v", meta)
	}
	if meta.Report != nil || len(meta.Crosscheck) != 0 || meta.EmptySearches != 0 {
		t.Fatalf("retry retained archived results: crosscheck=%v empty_searches=%d", meta.Crosscheck, meta.EmptySearches)
	}
}
