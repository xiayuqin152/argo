package providers

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// autoFake installs a fake "claude" whose behaviour per round comes from
// $ROUNDS: line N of that file is what round N does — "text" (prose only,
// exit 0, no result frame), "gateway" (an upstream 503, exit 1) or "done"
// (a valid reported_done frame). It logs argv and stdin per round.
func autoFake(t *testing.T, dir string, rounds ...string) (runner string) {
	t.Helper()
	report := map[string]any{"status": "done", "summary": "ok", "changed": []string{}, "commits": []string{}, "verified": []map[string]any{{"cmd": "go test", "ok": true}}, "assumptions": []string{}, "blockers": []string{}}
	frame, _ := json.Marshal(map[string]any{"v": 1, "kind": "result", "report": report})
	done := "```argo-task\n" + string(frame) + "\n```"
	line := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	assistant := func(text string) string {
		return line(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}})
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("rounds", strings.Join(rounds, "\n")+"\n")
	write("text.jsonl", assistant("我先说一下进度，下一步继续。")+"\n"+line(map[string]any{"type": "result", "is_error": false, "result": "我先说一下进度，下一步继续。"})+"\n")
	write("gateway.jsonl", line(map[string]any{"type": "result", "is_error": true, "result": "API Error: 503 service unavailable"})+"\n")
	write("done.jsonl", assistant(done)+"\n"+line(map[string]any{"type": "result", "is_error": false, "result": done})+"\n")
	t.Setenv("FAKE_DIR", dir)
	taskTestScript(t, filepath.Join(dir, "claude"), `FAKE_DIR="`+dir+`"
n=$(( $(cat "$FAKE_DIR/count" 2>/dev/null || echo 0) + 1 ))
echo $n > "$FAKE_DIR/count"
printf "%s\n" "$*" > "$FAKE_DIR/argv.$n"
cat > "$FAKE_DIR/stdin.$n"
mode=$(sed -n "${n}p" "$FAKE_DIR/rounds")
cat "$FAKE_DIR/$mode.jsonl"
[ "$mode" = gateway ] && { echo "503 Service Unavailable" >&2; exit 1; }
exit 0`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	return taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
}

func startAuto(t *testing.T, dir, runner string, limit int) TaskMeta {
	t.Helper()
	task, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Name: "auto", Workdir: dir, Prompt: "做事", AutoLimit: limit, AutoLeft: limit}, runner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cleanupAutoTasks(t) })
	return task
}

func cleanupAutoTasks(t *testing.T) {
	t.Helper()
	tasks, _ := ListTasks()
	for _, meta := range tasks {
		if meta.RunnerPID != os.Getpid() && taskRunnerAlive(meta) {
			_ = syscall.Kill(meta.RunnerPID, syscall.SIGKILL)
		}
	}
	// Sending KILL is asynchronous. Finish the writers before TempDir
	// removes their store, then let their last queue waker give it up.
	awaitTaskCondition(t, func() bool {
		for _, meta := range tasks {
			if meta.RunnerPID != os.Getpid() && taskRunnerAlive(meta) {
				return false
			}
		}
		return true
	})
	awaitNoWaker(t)
}

func fakeRounds(t *testing.T, dir string) int {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "count"))
	n := 0
	_, _ = fmt.Sscan(strings.TrimSpace(string(b)), &n)
	return n
}

func TestAutoContinueReason(t *testing.T) {
	done := &TaskReport{Status: "done", Verified: []VerifiedStep{{Cmd: "x", OK: true}}}
	base := func(f func(*TaskMeta)) TaskMeta {
		t := TaskMeta{Status: TaskDone, AutoContinue: 1, SessionID: "s", ProtocolVersion: TaskProtocolVersion, Coordination: &TaskCoordination{NativeComplete: true}}
		f(&t)
		return t
	}
	cases := []struct {
		name string
		task TaskMeta
		want string
	}{
		{"text only", base(func(*TaskMeta) {}), autoUnreported},
		{"gateway", base(func(t *TaskMeta) { t.Status, t.Gateway = TaskFailed, true }), autoGateway},
		{"gateway after blocked", base(func(t *TaskMeta) {
			t.Status, t.Gateway = TaskFailed, true
			t.Coordination.Messages = []TaskMessage{{TaskFrame: TaskFrame{Kind: "blocked", Blockers: []string{"permission"}}}}
		}), ""},
		{"gateway after earlier retry blocked", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Attempts = TaskFailed, true, 1
			t.Coordination.Messages = []TaskMessage{{TaskFrame: TaskFrame{Kind: "blocked"}}}
		}), autoGateway},
		{"gateway after protocol error", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Coordination.Error = TaskFailed, true, "bad frame"
		}), ""},
		{"gateway after blocked report", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Report = TaskFailed, true, &TaskReport{Status: "blocked"}
		}), ""},
		{"gateway after partial report", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Report = TaskFailed, true, &TaskReport{Status: "partial"}
		}), ""},
		{"gateway after done with blockers", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Report = TaskFailed, true, &TaskReport{Status: "done", Verified: done.Verified, Blockers: []string{"permission"}}
		}), ""},
		{"gateway after done without verification", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Report = TaskFailed, true, &TaskReport{Status: "done"}
		}), ""},
		{"gateway after done with failed verification", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Report = TaskFailed, true, &TaskReport{Status: "done", Verified: []VerifiedStep{{Cmd: "x", OK: false}}}
		}), ""},
		{"gateway after verified done", base(func(t *TaskMeta) {
			t.Status, t.Gateway, t.Report = TaskFailed, true, done
		}), autoGateway},
		{"result without native completion", base(func(t *TaskMeta) {
			t.Coordination.NativeComplete, t.Report = false, done
		}), ""},
		{"other failure", base(func(t *TaskMeta) { t.Status = TaskFailed }), ""},
		{"reported_done", base(func(t *TaskMeta) { t.Report = done }), ""},
		{"partial", base(func(t *TaskMeta) { t.Report = &TaskReport{Status: "partial"} }), ""},
		{"blocked", base(func(t *TaskMeta) { t.Report = &TaskReport{Status: "blocked"} }), ""},
		{"question", base(func(t *TaskMeta) {
			t.Coordination.Messages = []TaskMessage{{TaskFrame: TaskFrame{Kind: "question", Question: &TaskQuestion{Text: "?"}}}}
		}), ""},
		{"protocol error", base(func(t *TaskMeta) { t.Coordination.Error = "bad frame" }), ""},
		{"cancelled", base(func(t *TaskMeta) { t.Status = TaskCancelled }), ""},
		{"crashed", base(func(t *TaskMeta) { t.Status = TaskCrashed }), ""},
		{"stop requested", base(func(t *TaskMeta) { t.StopRequested = true }), ""},
		{"budget spent", base(func(t *TaskMeta) { t.AutoContinue = 0 }), ""},
		{"race member", base(func(t *TaskMeta) { t.Race = &TaskRace{ID: "r"} }), ""},
		{"no session", base(func(t *TaskMeta) { t.SessionID = "" }), ""},
		{"running", base(func(t *TaskMeta) { t.Status = TaskRunning }), ""},
	}
	for _, c := range cases {
		if got := autoContinueReason(c.task); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	for _, n := range []int{-1, maxAutoContinue + 1} {
		if err := checkAutoContinue(n); err == nil {
			t.Errorf("accepted --auto-continue %d", n)
		}
	}
}

func waitAutoPair(dir, id string) (TaskMeta, TaskMeta) {
	parent := TaskMeta{ID: id, TaskID: id, Name: "same", Status: TaskDone, Created: time.Now(),
		Workdir: dir, NativeHome: dir, SessionID: id, AutoPending: true, AutoContinue: 1}
	next := parent
	next.ID, next.Prev, next.Resume, next.AutoReason = id+"-next", id, true, autoUnreported
	next.Status, next.AutoPending, next.AutoContinue = TaskStarting, false, 0
	return parent, next
}

func TestTaskWaitAutomaticFamily(t *testing.T) {
	if isolate(t) {
		return
	}
	parent, next := waitAutoPair(taskTestEnvironment(t), "parent")
	parent.TaskID, next.TaskID = "family", "family"
	other := next
	other.ID, other.TaskID, other.Status = "other", "another-family", TaskQueued
	writeTaskFixture(t, other, "")
	next.Status = TaskDone
	next.Coordination = &TaskCoordination{NativeComplete: true}
	next.Report = &TaskReport{Status: "partial"}
	writeTaskFixture(t, next, "")

	// A conflicting family must neither obscure the real handoff before
	// AutoNext is published nor become authoritative through a stale index.
	for _, index := range []string{"", other.ID} {
		parent.AutoNext = index
		writeTaskFixture(t, parent, "")
		rows, err := WaitTaskResults([]string{parent.ID}, time.Nanosecond)
		if len(rows) != 1 {
			t.Fatalf("index %q: got %d rows, err=%v", index, len(rows), err)
		}
		if err != nil || rows[0].ID != next.ID || rows[0].Outcome != OutcomePartial {
			t.Errorf("index %q lost partial successor: id=%q outcome=%q err=%v", index, rows[0].ID, rows[0].Outcome, err)
		}
	}
	if err := StopTask(parent.ID); err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, other.ID); got.Status != TaskQueued || got.StopRequested {
		t.Errorf("stop crossed family: %s", got.Status)
	}
}

func TestTaskWaitInvalidIndexAfterScan(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	first, a := waitAutoPair(dir, "scan")
	second, b := waitAutoPair(dir, "bad")
	second.AutoNext = "invalid/index"
	for _, m := range []TaskMeta{first, a, second, b} {
		writeTaskFixture(t, m, "")
	}
	_, err := WaitAnyTask([]string{first.ID, second.ID}, time.Nanosecond, false)
	if err == nil || !strings.Contains(err.Error(), "invalid task id") {
		t.Fatalf("invalid index was masked by an earlier scan: %v", err)
	}
}

// Measure one wait poll without the 100 ms sleep, including the publication
// gap where the successor exists but its parent has no AutoNext yet.
func BenchmarkTaskWaitAutoContinue(b *testing.B) {
	for _, mode := range []string{"indexed", "unindexed"} {
		b.Run(mode, func(b *testing.B) {
			dir := b.TempDir()
			b.Setenv("XDG_STATE_HOME", dir)
			save := func(m TaskMeta) {
				m.ProtocolVersion = TaskProtocolVersion
				if _, _, err := createTaskDir(func() string { return m.ID }); err != nil {
					b.Fatal(err)
				}
				if err := writeTask(m); err != nil {
					b.Fatal(err)
				}
			}
			for i := range 128 {
				save(TaskMeta{ID: fmt.Sprintf("old-%d", i), Status: TaskDone})
			}
			ids := make([]string, 8)
			for i := range ids {
				ids[i] = fmt.Sprintf("worker-%d", i)
				parent, next := waitAutoPair(dir, ids[i])
				if mode == "indexed" {
					parent.AutoNext, parent.AutoPending = next.ID, false
				}
				save(parent)
				save(next)
			}
			b.ReportAllocs()
			for b.Loop() {
				rows, err := WaitAnyTask(ids, time.Nanosecond, false)
				if err != ErrWaitTimeout || len(rows) != len(ids) {
					b.Fatalf("wait: %d rows, err=%v", len(rows), err)
				}
				for i, row := range rows {
					if row.ID != ids[i]+"-next" || row.Status != TaskStarting {
						b.Fatalf("row %d: %s %s", i, row.ID, row.Status)
					}
				}
			}
		})
	}
}

// A text-only round continues the same session once; the continuation's
// result ends the chain, and wait returns it.
func TestAutoContinueUnreported(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	runner := autoFake(t, dir, "text", "done")
	first := startAuto(t, dir, runner, 2)
	got, err := WaitTaskResults([]string{first.ID}, 20*time.Second)
	if err != nil || len(got) != 1 {
		t.Fatalf("wait: %+v %v", got, err)
	}
	last := got[0]
	if last.ID == first.ID || last.Outcome != OutcomeReportedDone || last.Prev != first.ID || last.AutoRound != 1 || last.AutoLimit != 2 || last.AutoReason != autoUnreported || !last.Resume {
		t.Fatalf("wait did not follow the continuation: %+v", last)
	}
	parent, _ := ReadTask(first.ID)
	if parent.Outcome != OutcomeUnreported || parent.AutoNext != last.ID || parent.AutoPending || parent.AutoError != "" {
		t.Fatalf("parent: %+v", parent)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv.2"))
	if !strings.Contains(string(argv), "--resume "+first.SessionID) {
		t.Fatalf("round 2 argv: %s", argv)
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin.2"))
	if !strings.Contains(string(stdin), "Argo 自动续跑，第 1/2 次") || !strings.Contains(string(stdin), "没有发 argo-task result 帧") {
		t.Fatalf("round 2 prompt:\n%s", stdin)
	}
	if n := fakeRounds(t, dir); n != 2 {
		t.Fatalf("rounds = %d", n)
	}
}

// The budget bounds consecutive continuations.
func TestAutoContinueStopsAtTheLimit(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	runner := autoFake(t, dir, "text", "text", "text", "text")
	first := startAuto(t, dir, runner, 2)
	got, err := WaitTaskResults([]string{first.ID}, 20*time.Second)
	if err != nil || len(got) != 1 {
		t.Fatalf("wait: %+v %v", got, err)
	}
	if last := got[0]; last.Name != first.Name || last.AutoRound != 2 || last.Outcome != OutcomeUnreported || last.AutoContinue != 0 || last.AutoNext != "" || last.AutoPending {
		t.Fatalf("last: %+v", last)
	}
	if n := fakeRounds(t, dir); n != 3 {
		t.Fatalf("rounds = %d, want 1 + 2 continuations", n)
	}
	// A continuation the lead asks for renews the budget.
	next, err := SendTask(got[0].ID, "再来", runner)
	if err != nil || next.AutoLimit != 2 || next.AutoContinue != 2 || next.AutoRound != 0 {
		t.Fatalf("send: %+v %v", next, err)
	}
	_, _ = WaitTaskResults([]string{next.ID}, 20*time.Second)
}

// --any returns as soon as one task is ready; the others stay pending.
func TestWaitAnyTask(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	now := time.Now().UTC()
	for _, m := range []TaskMeta{
		{ID: "ready", Status: TaskDone, Finished: &now, Coordination: &TaskCoordination{NativeComplete: true},
			Report: &TaskReport{Status: "done", Verified: []VerifiedStep{{Cmd: "x", OK: true}}}},
		{ID: "busy", Status: TaskRunning, RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())},
	} {
		m.ProtocolVersion, m.Engine, m.Created = TaskProtocolVersion, "claude", now
		if _, _, err := createTaskDir(func() string { return m.ID }); err != nil {
			t.Fatal(err)
		}
		if err := writeTask(m); err != nil {
			t.Fatal(err)
		}
	}
	got, err := WaitAnyTask([]string{"busy", "ready"}, 5*time.Second, false)
	if err != nil || !TaskReady(got[1], false) || TaskReady(got[0], false) {
		t.Fatalf("--any: %+v %v", got, err)
	}
	if _, err := WaitAnyTask([]string{"busy"}, 300*time.Millisecond, false); err != ErrWaitTimeout {
		t.Fatalf("nothing ready: %v", err)
	}
	if _, err := WaitTaskResults([]string{"busy", "ready"}, 300*time.Millisecond); err != ErrWaitTimeout {
		t.Fatalf("plain wait must wait for all: %v", err)
	}
}

// An upstream failure continues after a backoff, queued with the reason.
func TestAutoContinueGatewayBackoff(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// Keep the successor queued until its metadata has been inspected, then
	// move its recorded deadline. Reading it need not beat a 600ms waker.
	t.Setenv("LOOM_TASK_TEST_AUTO_BACKOFF", "1h")
	runner := autoFake(t, dir, "gateway", "done")
	first := startAuto(t, dir, runner, 1)
	var next TaskMeta
	awaitTaskCondition(t, func() bool {
		parent, _ := ReadTask(first.ID)
		if parent.AutoNext == "" {
			return false
		}
		next, _ = ReadTask(parent.AutoNext)
		return true
	})
	parent, _ := ReadTask(first.ID)
	if parent.Status != TaskFailed || !parent.Gateway {
		t.Fatalf("parent: %+v", parent)
	}
	if next.Status != TaskQueued || next.QueueReason != QueueBackoff || next.NotBefore == nil || !strings.Contains(next.QueueMessage, "后自动续跑（第 1/1 次）") || next.AutoReason != autoGateway {
		t.Fatalf("continuation must wait the backoff: %+v", next)
	}
	next, err := updateTask(next.ID, func(cur *TaskMeta) bool {
		past := time.Now().UTC().Add(-time.Second)
		cur.NotBefore = &past
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	// Nobody waits or drains: the queue waker alone starts it when due.
	awaitTaskCondition(t, func() bool { cur, _ := ReadTask(next.ID); return cur.Ended() })
	done, _ := ReadTask(next.ID)
	if done.Outcome != OutcomeReportedDone {
		t.Fatalf("continuation: %+v", done)
	}
	if started := done.Started; started == nil || started.Before(*next.NotBefore) {
		t.Fatalf("started before the backoff ended: %v < %v", started, next.NotBefore)
	}
	got, err := WaitTaskResults([]string{first.ID}, 20*time.Second)
	if err != nil || got[0].ID != next.ID {
		t.Fatalf("wait: %+v %v", got, err)
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin.2"))
	if !strings.Contains(string(stdin), "上一轮因上游错误中断") {
		t.Fatalf("round 2 prompt:\n%s", stdin)
	}
}

// Codex 的容量错误使用同一分类进入托管自动续跑，恢复后执行后续回合。
func TestAutoContinueCodexCapacity(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("LOOM_TASK_TEST_AUTO_BACKOFF", "1h")
	t.Setenv("FAKE_DIR", dir)
	taskTestScript(t, filepath.Join(dir, "codex"), `FAKE_DIR="`+dir+`"
n=$(( $(cat "$FAKE_DIR/count" 2>/dev/null || echo 0) + 1 ))
echo $n > "$FAKE_DIR/count"
cat > "$FAKE_DIR/stdin.$n"
if [ "$n" -eq 1 ]; then
  cat <<'EOF'
{"type":"thread.started","thread_id":"capacity-thread"}
{"type":"turn.failed","error":{"message":"Selected model is at capacity. Please try a different model."}}
EOF
  exit 1
fi
cat <<'EOF'
{"type":"thread.started","thread_id":"capacity-thread"}
{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}
EOF`)
	oldBackoff := autoContinueBackoff
	autoContinueBackoff = time.Hour
	t.Cleanup(func() { autoContinueBackoff = oldBackoff })
	t.Cleanup(func() { cleanupAutoTasks(t) })
	runner := testRunner(t, dir)
	first := TaskMeta{ID: "codex-capacity-auto", CLI: "codex", Engine: "codex", Autonomy: AutonomyReadonly,
		Workdir: dir, Status: TaskStarting, Created: time.Now(), Executable: runner,
		RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()),
		AutoLimit: 1, AutoContinue: 1, Attempts: maxTaskRetries}
	writeTaskFixture(t, first, "prompt")
	if err := RunTask(first.ID); err != nil {
		t.Fatal(err)
	}
	parent, _ := ReadTask(first.ID)
	if parent.AutoNext == "" {
		t.Fatalf("首轮没有续跑：%+v", parent)
	}
	next, _ := ReadTask(parent.AutoNext)
	if parent.Status != TaskFailed || !parent.Gateway || next.Status != TaskQueued || next.QueueReason != QueueBackoff || next.AutoReason != autoGateway {
		t.Fatalf("容量错误没有进入续跑：parent=%+v next=%+v", parent, next)
	}
	next, err := updateTask(next.ID, func(cur *TaskMeta) bool {
		past := time.Now().UTC().Add(-time.Second)
		cur.NotBefore = &past
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	awaitTaskCondition(t, func() bool { cur, _ := ReadTask(next.ID); return cur.Ended() })
	got, err := WaitTaskResults([]string{first.ID}, 20*time.Second)
	if err != nil || len(got) != 1 || got[0].ID != next.ID || got[0].Status != TaskDone {
		t.Fatalf("续跑结果：%+v %v", got, err)
	}
	if n := fakeRounds(t, dir); n != 2 {
		t.Fatalf("回合数 = %d，想要 2", n)
	}
	stdin, _ := os.ReadFile(filepath.Join(dir, "stdin.2"))
	if !strings.Contains(string(stdin), "上一轮因上游错误中断") {
		t.Fatalf("续跑提示：\n%s", stdin)
	}
}

// Stopping any execution of the chain stops the continuation for good.
func TestAutoContinueStop(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	t.Setenv("LOOM_TASK_TEST_AUTO_BACKOFF", "1h")
	runner := autoFake(t, dir, "gateway", "done")
	first := startAuto(t, dir, runner, 2)
	awaitTaskCondition(t, func() bool { p, _ := ReadTask(first.ID); return p.AutoNext != "" })
	if err := StopTask(first.ID); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	got, err := WaitTaskResults([]string{first.ID}, 10*time.Second)
	if err != nil || got[0].Status != TaskCancelled || got[0].AutoNext != "" {
		t.Fatalf("stopped chain: %+v %v", got, err)
	}
	if n := fakeRounds(t, dir); n != 1 {
		t.Fatalf("rounds = %d after stop", n)
	}

	// A stop while the runner is about to continue: nothing starts.
	pending := TaskMeta{ID: "pending-1", Status: TaskDone, AutoContinue: 1, AutoLimit: 1, AutoPending: true, SessionID: "s", ProtocolVersion: TaskProtocolVersion, Created: time.Now()}
	if _, _, err := createTaskDir(func() string { return pending.ID }); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(pending); err != nil {
		t.Fatal(err)
	}
	if err := StopTask(pending.ID); err != nil {
		t.Fatal(err)
	}
	autoContinueTask(pending.ID)
	cur, _ := ReadTask(pending.ID)
	if cur.AutoPending || cur.AutoNext != "" || cur.AutoError != autoCancelled {
		t.Fatalf("pending stop: %+v", cur)
	}
	// The backoff-held continuation had a queue waker; it exits with the
	// queue, before the cleanup removes its directory.
	awaitNoWaker(t)
}
