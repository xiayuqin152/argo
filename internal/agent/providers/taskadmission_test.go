package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/control"
	"loom/internal/testisolate"
)

// readTestLoad reads "<load1> <cpus>" from file (TestTaskQueueHoldsForLoad).
func readTestLoad(file string) (TaskLoad, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return TaskLoad{}, err
	}
	var l TaskLoad
	if _, err := fmt.Sscan(string(b), &l.One, &l.CPUs); err != nil {
		return TaskLoad{}, err
	}
	return l, nil
}

func writeTestLoad(t *testing.T, file string, one float64, cpus int) {
	t.Helper()
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%g %d\n", one, cpus)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, file); err != nil {
		t.Fatal(err)
	}
}

// readTestUsage reads "<cpu> <memory>" from file (TestTaskQueueHoldsForUsage);
// a file without two numbers is the sampling failure that test covers.
func readTestUsage(file string) (TaskUsage, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return TaskUsage{}, err
	}
	var u TaskUsage
	if _, err := fmt.Sscan(string(b), &u.CPU, &u.Mem); err != nil {
		return TaskUsage{}, err
	}
	return u, nil
}

func writeTestUsage(t *testing.T, file string, cpu, mem float64) {
	t.Helper()
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%g %g\n", cpu, mem)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, file); err != nil {
		t.Fatal(err)
	}
}

func TestLoadTaskLimitsMaxLoad(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	limits, err := LoadTaskLimits()
	if err != nil || limits.MaxLoad != 0 {
		t.Fatalf("default must be off: %+v %v", limits, err)
	}
	writeTaskConfig(t, `{"tasks":{"limits":{"dscc":6},"maxLoad":0.7}}`)
	if limits, err = LoadTaskLimits(); err != nil || limits.MaxLoad != 0.7 || limits.Per["dscc"] != 6 {
		t.Fatalf("configured: %+v %v", limits, err)
	}
	writeTaskConfig(t, `{"tasks":{"maxLoad":0}}`)
	if limits, err = LoadTaskLimits(); err != nil || limits.MaxLoad != 0 {
		t.Fatalf("0 is off: %+v %v", limits, err)
	}
	for _, bad := range []string{`{"tasks":{"maxLoad":-0.1}}`, `{"tasks":{"maxLoad":"high"}}`} {
		writeTaskConfig(t, bad)
		if _, err := LoadTaskLimits(); err == nil {
			t.Errorf("accepted broken config %s", bad)
		}
	}
}

// FT25-02: the dispatch limits the monitor and the status bar draw are read
// here, from the same "tasks" section as every other admission number.
func TestLoadTaskLimitsDispatchLimits(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	for _, c := range []struct {
		config   string
		cpu, mem float64
		bad      bool
	}{
		{`{}`, 0.75, 0.50, false},
		{`{"tasks":{"maxCPU":0.6,"maxMem":0.4}}`, 0.6, 0.4, false},
		{`{"tasks":{"maxMem":1}}`, 0.75, 1, false},
		{`{"tasks":{"maxCPU":0}}`, 0, 0, true},
		{`{"tasks":{"maxCPU":1.5}}`, 0, 0, true},
		{`{"tasks":{"maxMem":"half"}}`, 0, 0, true},
	} {
		writeTaskConfig(t, c.config)
		l, err := LoadTaskLimits()
		if c.bad {
			if err == nil {
				t.Errorf("accepted %s", c.config)
			}
			continue
		}
		if err != nil || l.MaxCPU != c.cpu || l.MaxMem != c.mem {
			t.Errorf("%s: %+v %v", c.config, l, err)
		}
	}
	// Merge of FT25-02 with FT109-01/FT115-01: one tasks block carries both
	// the dispatch limits and the queue settings, and the defaults of both
	// sides survive.
	writeTaskConfig(t, `{"tasks":{"maxCPU":0.6,"checks":3,"admitGap":"5s"}}`)
	l, err := LoadTaskLimits()
	if err != nil || l.MaxCPU != 0.6 || l.MaxMem != DefaultMaxMem || l.Checks != 3 || l.AdmitGap != 5*time.Second || l.AgeAfter != defaultAgeAfter {
		t.Errorf("merged tasks block: %+v %v", l, err)
	}
}

// The reason a task waits is a stable code plus the words the CLI prints.
func TestQueueReasonText(t *testing.T) {
	dscc := TaskMeta{CLI: "dscc", Engine: "claude"}
	cases := []struct {
		name          string
		limits        TaskLimits
		active        []TaskMeta
		task          TaskMeta
		reason, words string
	}{
		{"fits", TaskLimits{Total: 10, Per: map[string]int{"dscc": 2}}, []TaskMeta{dscc}, dscc, "", ""},
		{"total", TaskLimits{Total: 2}, []TaskMeta{dscc, dscc}, dscc, QueueLimitTotal, "等总名额（已运行 2/2）"},
		{"cli", TaskLimits{Total: 10, Per: map[string]int{"DSCC": 2}}, []TaskMeta{dscc, dscc}, dscc, "limit:dscc", "等 dscc 名额（已运行 2/2）"},
		{"engine", TaskLimits{Total: 10, Per: map[string]int{"claude": 1}}, []TaskMeta{{CLI: "gemcc", Engine: "claude"}}, dscc, "limit:claude", "等 claude 名额（已运行 1/1）"},
	}
	for _, c := range cases {
		reason, words := c.limits.limitHold(c.active, c.task)
		if reason != c.reason || words != c.words {
			t.Errorf("%s: %q %q, want %q %q", c.name, reason, words, c.reason, c.words)
		}
		if c.limits.Fits(c.active, c.task) != (c.reason == "") {
			t.Errorf("%s: Fits disagrees with limitHold", c.name)
		}
	}
	limits := TaskLimits{Total: 10, MaxLoad: 0.5}
	if r, w := limits.loadHold(TaskLoad{One: 24, CPUs: 48}); r != QueueLoad || w != "负载 24.0/48 超过阈值 0.50" {
		t.Errorf("at the threshold: %q %q", r, w)
	}
	if r, _ := limits.loadHold(TaskLoad{One: 23.9, CPUs: 48}); r != "" {
		t.Errorf("below the threshold held: %q", r)
	}
	if r, _ := (TaskLimits{Total: 10}).loadHold(TaskLoad{One: 480, CPUs: 48}); r != "" {
		t.Errorf("maxLoad off held: %q", r)
	}
	// The load is read only when maxLoad is on and the limits let a task
	// start; a read error is explicit.
	reads := 0
	old := readTaskLoad
	t.Cleanup(func() { readTaskLoad = old })
	readTaskLoad = func() (TaskLoad, error) { reads++; return TaskLoad{}, errors.New("读取负载失败：boom") }
	off := admission{limits: TaskLimits{Total: 10}}
	if r, _, err := off.hold(context.Background(), nil, dscc); r != "" || err != nil || reads != 0 {
		t.Fatalf("maxLoad off: %q %v reads=%d", r, err, reads)
	}
	full := admission{limits: TaskLimits{Total: 1, MaxLoad: 0.5}}
	if r, _, err := full.hold(context.Background(), []TaskMeta{dscc}, dscc); r != QueueLimitTotal || err != nil || reads != 0 {
		t.Fatalf("limit first: %q %v reads=%d", r, err, reads)
	}
	on := admission{limits: TaskLimits{Total: 10, MaxLoad: 0.5}}
	if _, _, err := on.hold(context.Background(), nil, dscc); err == nil || !strings.Contains(err.Error(), "tasks.maxLoad 已开启，但读取负载失败：boom") {
		t.Fatalf("read error: %v", err)
	}
}

// FT20-02: the dispatch limits hold new work at or above the limit, name the
// current value and the limit, and a machine that cannot be sampled holds
// it with an explicit reason instead of starting blind. The same gate is
// what Argo checks use.
func TestUsageHold(t *testing.T) {
	task := TaskMeta{CLI: "claude", Engine: "claude"}
	limits := TaskLimits{Total: 10, MaxCPU: 0.75, MaxMem: 0.50}
	if r, w := limits.usageHold(TaskUsage{CPU: 80, Mem: 20}); r != QueueCPU || w != "CPU 占用 80.0% 超过派活上限 75%" {
		t.Errorf("cpu: %q %q", r, w)
	}
	if r, w := limits.usageHold(TaskUsage{CPU: 75, Mem: 20}); r != QueueCPU || w != "CPU 占用 75.0% 超过派活上限 75%" {
		t.Errorf("at the limit counts as over: %q %q", r, w)
	}
	if r, _ := limits.usageHold(TaskUsage{CPU: 74.9, Mem: 49.9}); r != "" {
		t.Errorf("below both limits held: %q", r)
	}
	if r, w := limits.usageHold(TaskUsage{CPU: 10, Mem: 50}); r != QueueMem || w != "内存占用 50.0% 超过派活上限 50%" {
		t.Errorf("mem: %q %q", r, w)
	}
	// A queue decision samples once and gives every task the same reason.
	reads := 0
	old := readTaskUsage
	t.Cleanup(func() { readTaskUsage = old })
	readTaskUsage = func(context.Context) (TaskUsage, error) { reads++; return TaskUsage{CPU: 10, Mem: 10}, nil }
	a := admission{limits: limits}
	if r, _, _ := a.gate(context.Background()); r != "" || reads != 1 {
		t.Fatalf("first gate: %q reads=%d", r, reads)
	}
	if r, _, _ := a.gate(context.Background()); r != "" || reads != 1 {
		t.Fatalf("gate sampled again: %q reads=%d", r, reads)
	}
	// A failed sample queues with the error and is retried, not passed.
	readTaskUsage = func(context.Context) (TaskUsage, error) { return TaskUsage{}, errors.New("读取 CPU 失败：boom") }
	failed := admission{limits: limits}
	r, w, err := failed.gate(context.Background())
	if err != nil || r != QueueSample || !strings.Contains(w, "无法采样 CPU/内存占用，暂不放行：读取 CPU 失败：boom") {
		t.Fatalf("sample failure: %q %q %v", r, w, err)
	}
	second, secondW, _ := failed.gate(context.Background())
	if second != QueueSample || secondW != w {
		t.Fatalf("a second task in the same decision: %q %q", second, secondW)
	}
	if _, _, err := failed.hold(context.Background(), nil, task); err != nil {
		t.Fatalf("sample failure must queue, not error: %v", err)
	}
	// Zero-value limits (tests that do not care) read nothing.
	zero := 0
	readTaskUsage = func(context.Context) (TaskUsage, error) { zero++; return TaskUsage{CPU: 100, Mem: 100}, nil }
	if r, _, _ := (&admission{limits: TaskLimits{Total: 10}}).gate(context.Background()); r != "" || zero != 0 {
		t.Fatalf("zero limits sampled: %q reads=%d", r, zero)
	}
}

// B9 (bughunt9 #4): admitting a task drops the CPU/memory sample, so the
// next task in the same decision reads the machine after the first start
// instead of reusing the pre-start reading and starting the whole batch.
func TestAdmissionResamplesAfterAdmission(t *testing.T) {
	task := TaskMeta{CLI: "claude", Engine: "claude"}
	current := TaskUsage{CPU: 10, Mem: 20}
	reads := 0
	old := readTaskUsage
	t.Cleanup(func() { readTaskUsage = old })
	readTaskUsage = func(context.Context) (TaskUsage, error) { reads++; return current, nil }
	a := admission{limits: TaskLimits{Total: 10, MaxCPU: 0.75, MaxMem: 0.50}}
	if r, _, err := a.hold(context.Background(), nil, task); err != nil || r != "" || reads != 1 {
		t.Fatalf("first admission: %q reads=%d %v", r, reads, err)
	}
	a.admitted()
	current = TaskUsage{CPU: 95, Mem: 80}
	reason, message, err := a.hold(context.Background(), []TaskMeta{task}, task)
	if err != nil || reason != QueueCPU || !strings.Contains(message, "CPU 占用 95.0% 超过派活上限 75%") || reads != 2 {
		t.Fatalf("after an admission: %q %q reads=%d %v", reason, message, reads, err)
	}
}

// B9: the admission spacing stays off unless maxLoad turns it on (the 20 s
// gap is for the lagging 1-minute load average); CPU/memory only need the
// re-read above.
func TestAdmissionGapStaysOffWithoutMaxLoad(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	a := admission{limits: TaskLimits{Total: 10, MaxCPU: 0.75, MaxMem: 0.50, AdmitGap: 20 * time.Second}}
	if r, _, err := a.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("first admission: %q %v", r, err)
	}
	a.admitted()
	if r, message, err := a.gate(context.Background()); err != nil || r != "" {
		t.Fatalf("maxLoad off must not space CPU/memory admissions: %q %q %v", r, message, err)
	}
}

// B9: a failed sample is reused while nothing has been admitted (every task
// still waiting gets the same explicit reason), and dropped once one is.
func TestAdmissionReusesFailedSampleUntilAdmission(t *testing.T) {
	reads := 0
	old := readTaskUsage
	t.Cleanup(func() { readTaskUsage = old })
	readTaskUsage = func(context.Context) (TaskUsage, error) {
		reads++
		return TaskUsage{}, errors.New("读取 CPU 失败：boom")
	}
	a := admission{limits: TaskLimits{Total: 10, MaxCPU: 0.75, MaxMem: 0.50}}
	for i := 0; i < 2; i++ {
		if r, _, _ := a.gate(context.Background()); r != QueueSample || reads != 1 {
			t.Fatalf("gate %d: %q reads=%d", i, r, reads)
		}
	}
	a.admitted()
	if r, _, _ := a.gate(context.Background()); r != QueueSample || reads != 2 {
		t.Fatalf("after an admission: %q reads=%d", r, reads)
	}
}

// A wait deadline interrupts sampling without turning the cancellation
// into either a failed launch or a persistent sample error.
func TestTaskWaitQueueSampleDeadline(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "queued", Status: TaskQueued, Workdir: dir,
		Autonomy: AutonomyReadonly, Executable: filepath.Join(dir, "never-run")}, "fixture")
	cancelled := false
	readTaskUsage = func(ctx context.Context) (TaskUsage, error) {
		select {
		case <-ctx.Done():
			cancelled = true
			return TaskUsage{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
			return TaskUsage{CPU: 1, Mem: 1}, nil
		}
	}
	_, err := WaitTaskResults([]string{"queued"}, 40*time.Millisecond)
	cur := mustRead(t, "queued")
	if !errors.Is(err, ErrWaitTimeout) || !cancelled || cur.Status != TaskQueued || cur.QueueReason != "" || cur.Dispatched != nil {
		t.Fatalf("deadline during sample: wait=%v cancelled=%v status=%s reason=%s dispatched=%v", err, cancelled, cur.Status, cur.QueueReason, cur.Dispatched)
	}
}

// B9: a real queue drain starts at most one task per fresh reading: the
// second and third see the machine after the first start (here the sampler
// switches to over both limits) and queue with the reason.
func TestQueueDrainResamplesAfterEachAdmission(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	var actors []admissionTestActor
	t.Run("admission", func(t *testing.T) {
		writeTaskConfig(t, `{"tasks":{"limit":10,"maxCPU":0.75,"maxMem":0.50}}`)
		reads := 0
		old := readTaskUsage
		t.Cleanup(func() { readTaskUsage = old })
		readTaskUsage = func(context.Context) (TaskUsage, error) {
			reads++
			if reads == 1 {
				return TaskUsage{CPU: 10, Mem: 20}, nil
			}
			return TaskUsage{CPU: 95, Mem: 80}, nil
		}
		f := newAdmissionTestRunner(t, dir, 2)
		runner := f.script
		ids := []string{"b9-drain-a", "b9-drain-b", "b9-drain-c"}

		for i, id := range ids {
			writeTaskFixture(t, TaskMeta{ID: id, CLI: "claude", Engine: "claude", Profile: "Claude Code", Workdir: dir, Status: TaskQueued, Created: time.Now().Add(time.Duration(i) * time.Millisecond), Executable: runner}, "fixture")
		}
		if err := DrainQueue(); err != nil {
			t.Fatal(err)
		}
		if err := f.ready(); err != nil {
			t.Fatal(err)
		}
		actors = append(actors, f.actors...)
		var runnerPID, wakerPID int
		for _, actor := range actors {
			t.Logf("fixture spawn %s pid=%d start=%s uid=%d", actor.args, actor.identity.PID, actor.identity.Start, actor.identity.UID)
			switch actor.args {
			case "task _run b9-drain-a":
				runnerPID = actor.identity.PID
				meta, err := ReadTask(ids[0])
				if err != nil || meta.RunnerPID != runnerPID || meta.RunnerStart != actor.identity.Start {
					t.Fatalf("spawn/metadata identity differs: %+v %v", meta, err)
				}
			case "task _drain":
				wakerPID = actor.identity.PID
			default:
				t.Errorf("unexpected queue fixture actor: %s", actor.args)
			}
		}
		if runnerPID == 0 || wakerPID == 0 || runnerPID == wakerPID {
			t.Fatalf("runner/waker were not both registered: %+v", actors)
		}
		started := 0
		for _, id := range ids {
			m, err := ReadTask(id)
			if err != nil {
				t.Fatal(err)
			}
			if m.Status == TaskStarting || m.Status == TaskRunning {
				started++
				continue
			}
			if m.Status != TaskQueued || m.QueueReason != QueueCPU || !strings.Contains(m.QueueMessage, "95.0%") {
				t.Fatalf("%s: %+v", id, m)
			}
		}
		if started != 1 || reads < 2 {
			t.Fatalf("started=%d reads=%d: a batch started on the pre-start reading", started, reads)
		}
	})
	// Observe t.Cleanup itself, including the waker absent from TaskMeta.
	for _, actor := range actors {
		if err := syscall.Kill(actor.identity.PID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("queue fixture cleanup left %s pid=%d start=%s: %v", actor.args, actor.identity.PID, actor.identity.Start, err)
		} else {
			t.Logf("fixture reaped %s pid=%d start=%s", actor.args, actor.identity.PID, actor.identity.Start)
		}
	}
}

// FT20-02: a new task waits while the sampled CPU or memory is over its
// dispatch limit, whatever else the queue would allow; the 30 s waker starts
// it once the reading falls, a running task is untouched, and an unreadable
// sample queues with the reason rather than starting blind.
func TestTaskQueueHoldsForUsage(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// admitGap off: TestAdmissionsAreSpacedOut covers it.
	writeTaskConfig(t, `{"tasks":{"maxCPU":0.75,"maxMem":0.50,"admitGap":"0s"}}`)
	usage := filepath.Join(dir, "usage")
	writeTestUsage(t, usage, 5, 5)
	t.Setenv("LOOM_TASK_TEST_USAGE", usage)
	old := readTaskUsage
	t.Cleanup(func() { readTaskUsage = old })
	readTaskUsage = func(context.Context) (TaskUsage, error) { return readTestUsage(usage) }

	release := testisolate.NewGate(t)
	taskTestScript(t, filepath.Join(dir, "claude"), `input=$(cat)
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
	start := func(name, prompt string) TaskMeta {
		t.Helper()
		task, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Name: name, Workdir: dir, Prompt: prompt}, runner)
		if task.ID != "" {
			ids = append(ids, task.ID)
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return task
	}
	read := func(id string) TaskMeta {
		t.Helper()
		task, err := ReadTask(id)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}

	// Below both limits: the first task starts and keeps running.
	first := start("first", "one")
	if first.Status != TaskStarting || first.QueueReason != "" {
		t.Fatalf("low usage must start: %+v", first)
	}
	awaitTaskCondition(t, func() bool { return read(first.ID).Status == TaskRunning })

	// CPU over: the next task queues with the values; the running one stays.
	writeTestUsage(t, usage, 80, 20)
	second := start("second", "two")
	if second.Status != TaskQueued || second.RunnerPID != 0 || second.QueueReason != QueueCPU || second.QueueMessage != "CPU 占用 80.0% 超过派活上限 75%" {
		t.Fatalf("over CPU must queue with the reason: %+v", second)
	}
	if cur := read(first.ID); cur.Status != TaskRunning {
		t.Fatalf("the sample stopped a running task: %+v", cur)
	}

	// Memory over, CPU fine: its own reason.
	writeTestUsage(t, usage, 10, 60)
	third := start("third", "three")
	if third.Status != TaskQueued || third.QueueReason != QueueMem || third.QueueMessage != "内存占用 60.0% 超过派活上限 50%" {
		t.Fatalf("over memory must queue with the reason: %+v", third)
	}

	// No sample: queued with the error, never started blind.
	if err := os.WriteFile(usage, []byte("not a reading\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fourth := start("fourth", "four")
	if fourth.Status != TaskQueued || fourth.QueueReason != QueueSample || !strings.Contains(fourth.QueueMessage, "无法采样 CPU/内存占用，暂不放行：") {
		t.Fatalf("unreadable sample must queue with the reason: %+v", fourth)
	}

	// The first task ends; the CPU is still over, so nothing starts.
	writeTestUsage(t, usage, 80, 20)
	release.Release()
	awaitTaskCondition(t, func() bool { return read(first.ID).Ended() })
	time.Sleep(200 * time.Millisecond) // several waker rounds
	for _, id := range []string{second.ID, third.ID, fourth.ID} {
		if cur := read(id); cur.Status != TaskQueued {
			t.Fatalf("started while the sample was over: %+v", cur)
		}
	}

	// The reading falls: the waker starts them without any other command.
	writeTestUsage(t, usage, 10, 20)
	for _, id := range []string{second.ID, third.ID, fourth.ID} {
		awaitTaskCondition(t, func() bool { return read(id).Status != TaskQueued })
		awaitTaskCondition(t, func() bool { return read(id).Ended() })
		if cur := read(id); cur.Status != TaskDone || cur.QueueReason != "" || cur.QueueMessage != "" {
			t.Fatalf("dequeued task: %+v", cur)
		}
	}
	awaitNoWaker(t)
}

// FT20-02: Argo checks go through the same machine gate as tasks, so a check
// waits for the CPU/memory reading too and runs once it falls.
func TestCheckHoldsForUsage(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"maxCPU":0.75,"maxMem":0.50,"admitGap":"0s"}}`)
	usage := filepath.Join(dir, "usage")
	writeTestUsage(t, usage, 80, 20)
	oldUsage := readTaskUsage
	t.Cleanup(func() { readTaskUsage = oldUsage })
	readTaskUsage = func(context.Context) (TaskUsage, error) { return readTestUsage(usage) }
	oldPoll := checkQueuePoll
	checkQueuePoll = 20 * time.Millisecond
	t.Cleanup(func() { checkQueuePoll = oldPoll })

	m := checkFixture(t, dir, "c-usage", `touch check-ran`, "")
	done := make(chan struct{})
	go func() { runTaskCheck(m); close(done) }()
	awaitTaskCondition(t, func() bool {
		c := mustRead(t, m.ID).Check
		return c != nil && strings.Contains(c.QueueMessage, "CPU 占用 80.0% 超过派活上限 75%")
	})
	if _, err := os.Stat(filepath.Join(dir, "check-ran")); err == nil {
		t.Fatal("the check ran while the CPU was over the limit")
	}
	writeTestUsage(t, usage, 10, 20)
	awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(dir, "check-ran")); return err == nil })
	<-done
	if c := mustRead(t, m.ID).Check; c == nil || c.State != checkPassed || c.Started.IsZero() {
		t.Fatalf("check after the reading fell: %+v", c)
	}
}

// FT20-02: raising a dispatch limit in the limits form admits waiting tasks
// at once (the save drains the queue), and lowering it holds new ones — the
// running tasks are untouched.
func TestTaskLimitsEditDispatchLimitsAdmitNow(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"maxCPU":0.75,"maxMem":0.50}}`)
	usage := filepath.Join(dir, "usage")
	writeTestUsage(t, usage, 80, 20)
	t.Setenv("LOOM_TASK_TEST_USAGE", usage)
	old := readTaskUsage
	t.Cleanup(func() { readTaskUsage = old })
	readTaskUsage = func(context.Context) (TaskUsage, error) { return readTestUsage(usage) }

	taskTestScript(t, filepath.Join(dir, "claude"), `cat`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	var ids []string
	t.Cleanup(func() {
		for _, id := range ids {
			if t, err := ReadTask(id); err == nil {
				if t.RunnerPID > 0 {
					_ = syscall.Kill(t.RunnerPID, syscall.SIGKILL)
				}
				if t.PID > 0 {
					_ = signalTaskGroup(t.PID, syscall.SIGKILL)
				}
			}
		}
	})
	read := func(id string) TaskMeta {
		t.Helper()
		task, err := ReadTask(id)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}

	task, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Name: "held", Workdir: dir, Prompt: "work"}, runner)
	if err != nil {
		t.Fatal(err)
	}
	ids = append(ids, task.ID)
	if task.Status != TaskQueued || task.QueueReason != QueueCPU {
		t.Fatalf("fixture: CPU 80%% must hold the task: %+v", task)
	}
	cur, err := LoadTaskLimits()
	if err != nil {
		t.Fatal(err)
	}
	next := EditOf(cur)
	next.MaxCPU = 0.85
	saved, err := SetTaskLimits(EditOf(cur), next)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(saved.Changes, "；"), "CPU 派活上限 75% → 85%") {
		t.Fatalf("changes: %q", saved.Changes)
	}
	// config.json now carries the new value and admission reads it.
	b, err := os.ReadFile(filepath.Join(dir, "config", "loom", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Tasks struct {
			MaxCPU float64 `json:"maxCPU"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.Tasks.MaxCPU != 0.85 {
		t.Fatalf("saved config: %s %v", b, err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	awaitTaskCondition(t, func() bool { return read(task.ID).Ended() })
	if got := read(task.ID); got.Status != TaskDone || got.QueueReason != "" {
		t.Fatalf("the raised limit did not admit at once: %+v", got)
	}
}

// With tasks.maxLoad on, a new task waits while the load is high and starts
// once it falls, without any other command: the queue waker drains it. A
// task already running is not affected, and the waker exits with the queue.
func TestTaskQueueHoldsForLoad(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// admitGap off: TestAdmissionsAreSpacedOut covers it.
	writeTaskConfig(t, `{"tasks":{"maxLoad":0.5,"admitGap":"0s"}}`)
	load := filepath.Join(dir, "load")
	writeTestLoad(t, load, 1, 48)
	t.Setenv("LOOM_TASK_TEST_LOAD", load)
	old := readTaskLoad
	t.Cleanup(func() { readTaskLoad = old })
	readTaskLoad = func() (TaskLoad, error) { return readTestLoad(load) }

	release := testisolate.NewGate(t)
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
	start := func(name, prompt string) TaskMeta {
		t.Helper()
		task, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: name, Workdir: dir, Prompt: prompt}, runner)
		if task.ID != "" {
			ids = append(ids, task.ID)
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return task
	}
	read := func(id string) TaskMeta {
		t.Helper()
		task, err := ReadTask(id)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	wakerRunning := func() bool {
		f, ok, err := tryQueueFile(".drain.lock")
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			f.Close()
		}
		return !ok
	}

	// Low load: the first task starts at once and keeps running.
	first := start("first", "one")
	if first.Status != TaskStarting || first.QueueReason != "" {
		t.Fatalf("low load must start: %+v", first)
	}
	awaitTaskCondition(t, func() bool { return read(first.ID).Status == TaskRunning })
	if wakerRunning() {
		t.Fatal("a queue without load-held tasks started a waker")
	}

	// High load: the next task queues with the reason; the running one stays.
	writeTestLoad(t, load, 30, 48)
	second := start("second", "two")
	if second.Status != TaskQueued || second.RunnerPID != 0 || second.QueueReason != QueueLoad || second.QueueMessage != "负载 30.0/48 超过阈值 0.50" {
		t.Fatalf("high load must queue with the reason: %+v", second)
	}
	// The waker is a separate process; it holds its lock once it runs.
	awaitTaskCondition(t, wakerRunning)
	if cur := read(first.ID); cur.Status != TaskRunning {
		t.Fatalf("the load stopped a running task: %+v", cur)
	}

	// The first task ends; its runner drains, but the load still holds.
	release.Release()
	awaitTaskCondition(t, func() bool { return read(first.ID).Ended() })
	time.Sleep(200 * time.Millisecond) // several waker rounds
	if cur := read(second.ID); cur.Status != TaskQueued || cur.QueueReason != QueueLoad {
		t.Fatalf("started while the load was high: %+v", cur)
	}

	// The load falls: the waker starts it without any other command.
	writeTestLoad(t, load, 10, 48)
	awaitTaskCondition(t, func() bool { return read(second.ID).Status != TaskQueued })
	awaitTaskCondition(t, func() bool { return read(second.ID).Ended() })
	if cur := read(second.ID); cur.Status != TaskDone || cur.QueueReason != "" || cur.QueueMessage != "" {
		t.Fatalf("dequeued task: %+v", cur)
	}
	awaitNoWaker(t)
}

// A queued task names what it waits for: the dependency, then the limit.
func TestQueueReasonForDependencyAndLimit(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"limits":{"dscc":1}}}`)
	release := testisolate.NewGate(t)
	taskTestScript(t, filepath.Join(dir, "dscc"), `cat >/dev/null
`+release.Command()+` || exit $?`)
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
	start := func(name string, after ...string) TaskMeta {
		t.Helper()
		task, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: name, Workdir: dir, Prompt: name, After: after}, runner)
		if task.ID != "" {
			ids = append(ids, task.ID)
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return task
	}
	first := start("first")
	second := start("second")
	if second.Status != TaskQueued || second.QueueReason != "limit:dscc" || second.QueueMessage != "等 dscc 名额（已运行 1/1）" {
		t.Fatalf("limit reason: %+v", second)
	}
	third := start("third", first.ID)
	if third.Status != TaskQueued || third.QueueReason != QueueAfter || third.QueueMessage != "等前置任务完成："+first.ID {
		t.Fatalf("dependency reason: %+v", third)
	}
}

func TestTaskAddDir(t *testing.T) {
	extra := t.TempDir()
	file := filepath.Join(extra, "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	claude := model.Profile{Name: "DeepSeek CC", Engine: "claude", Command: "dscc"}
	codex := model.Profile{Name: "Codex", Engine: "codex", Command: "codex"}
	if dirs, err := checkAddDirs(claude, []string{extra + "/"}); err != nil || !slices.Equal(dirs, []string{extra}) {
		t.Fatalf("valid: %v %v", dirs, err)
	}
	for name, c := range map[string]struct {
		p    model.Profile
		dirs []string
		want string
	}{
		"codex":    {codex, []string{extra}, "只支持 Claude"},
		"relative": {claude, []string{"rel/dir"}, "需要绝对路径"},
		"missing":  {claude, []string{filepath.Join(extra, "missing")}, "目录不可用"},
		"file":     {claude, []string{file}, "不是目录"},
	} {
		_, err := checkAddDirs(c.p, c.dirs)
		if control.ExitCode(err) != control.CodeUsage || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: exit %d, %v", name, control.ExitCode(err), err)
		}
	}
	args, err := taskArgs(claude, TaskMeta{Autonomy: AutonomyWorkspace, SessionID: "s", AddDirs: []string{"/a", "/b"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); !strings.Contains(got, "--add-dir /a --add-dir /b") {
		t.Fatalf("argv: %s", got)
	}
}

// A writer's --add-dir is a write grant outside its checkout, so it must not
// overlap another writer's checkout; shared non-checkout directories are fine.
func TestTaskAddDirWriteConflict(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	base := t.TempDir()
	repoA, repoB, shared := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "shared")
	writer := func(id, root string, dirs ...string) TaskMeta {
		return TaskMeta{ID: id, Status: TaskRunning, Engine: "claude", Autonomy: AutonomyWorkspace, Workdir: root, WriteRoot: root, AddDirs: dirs}
	}
	other := writer("t-a", repoA, shared)
	if err := checkTaskOwnership([]TaskMeta{other}, writer("", repoB, shared)); err != nil {
		t.Fatalf("shared add-dir must not conflict: %v", err)
	}
	if err := checkTaskOwnership([]TaskMeta{other}, writer("", repoB, filepath.Join(repoA, "sub"))); err == nil || !strings.Contains(err.Error(), "write_conflict") {
		t.Fatalf("add-dir into another writer's checkout: %v", err)
	}
	if err := checkTaskOwnership([]TaskMeta{writer("t-a", repoA, base)}, writer("", repoB)); err == nil || !strings.Contains(err.Error(), "write_conflict") {
		t.Fatalf("checkout inside another writer's add-dir: %v", err)
	}
	reader := writer("", repoB, repoA)
	reader.Autonomy, reader.WriteRoot = AutonomyReadonly, ""
	if err := checkTaskOwnership([]TaskMeta{other}, reader); err != nil {
		t.Fatalf("a readonly add-dir only reads: %v", err)
	}
}

// --add-dir reaches the CLI's argv, and send keeps it on the same session.
// The fake is "claude" so the task has a native home and can be resumed.
func TestTaskAddDirReachesCLIAndSendKeepsIt(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	extra := t.TempDir()
	argvLog := filepath.Join(dir, "argv.log")
	t.Setenv("ARGV_LOG", argvLog)
	taskTestScript(t, filepath.Join(dir, "claude"), `printf "%s\n" "$*" >> "$ARGV_LOG"
cat`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	first, err := StartTaskSpec(TaskSpec{CLI: "claude", Autonomy: AutonomyReadonly, Name: "first", Workdir: dir, Prompt: "one", AddDirs: []string{extra}, Team: "夜间"}, runner)
	if err != nil || !slices.Equal(first.AddDirs, []string{extra}) {
		t.Fatalf("start: %+v %v", first, err)
	}
	if done, err := waitTask(first.ID, 10*time.Second); err != nil || !done.Ended() {
		t.Fatalf("first: %+v %v", done, err)
	}
	next, err := SendTask(first.ID, "two", runner)
	if err != nil || !slices.Equal(next.AddDirs, []string{extra}) || !next.Resume || next.Team != "夜间" {
		t.Fatalf("send: %+v %v", next, err)
	}
	if done, err := waitTask(next.ID, 10*time.Second); err != nil || !done.Ended() {
		t.Fatalf("send: %+v %v", done, err)
	}
	b, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 2 {
		t.Fatalf("argv log: %q", b)
	}
	for i, line := range lines {
		if !strings.Contains(line, "--add-dir "+extra) {
			t.Errorf("run %d argv lacks --add-dir: %s", i, line)
		}
	}
	if !strings.Contains(lines[1], "--resume "+first.SessionID) {
		t.Errorf("send did not resume: %s", lines[1])
	}
}

// TA-1: a read error during a waker round (a task record being rewritten, a
// config written in place) must not end the waker while a task waits for the
// load: once the record is readable and the load falls, the task starts
// without any other command.
func TestQueueWakerSurvivesAReadError(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	writeTaskConfig(t, `{"tasks":{"maxLoad":0.5}}`)
	load := filepath.Join(dir, "load")
	writeTestLoad(t, load, 30, 48)
	t.Setenv("LOOM_TASK_TEST_LOAD", load)
	old := readTaskLoad
	t.Cleanup(func() { readTaskLoad = old })
	readTaskLoad = func() (TaskLoad, error) { return readTestLoad(load) }
	taskTestScript(t, filepath.Join(dir, "dscc"), `cat`)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	held, err := StartTaskSpec(TaskSpec{CLI: "dscc", Autonomy: AutonomyReadonly, Name: "held", Workdir: dir, Prompt: "x"}, runner)
	if err != nil || held.QueueReason != QueueLoad {
		t.Fatalf("start: %+v %v", held, err)
	}
	tasks, _ := TasksDir()
	broken := filepath.Join(tasks, "zz-broken")
	if err := os.MkdirAll(broken, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "meta.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	// Let the waker hit the error a few times (it rechecks every 50 ms here).
	time.Sleep(400 * time.Millisecond)
	if err := os.RemoveAll(broken); err != nil {
		t.Fatal(err)
	}
	writeTestLoad(t, load, 1, 48)
	deadline := time.Now().Add(6 * time.Second)
	for {
		cur, _ := ReadTask(held.ID)
		if cur.Ended() {
			break
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(tasks, ".drain.log"))
			t.Fatalf("held task never started after the read error: %+v\n%s", cur, log)
		}
		time.Sleep(20 * time.Millisecond)
	}
	awaitNoWaker(t)
}

// TA-1: a DrainQueue that fails still leaves a waker for a task recorded as
// waiting for the load.
func TestFailedDrainStillStartsAWaker(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	t.Setenv("LOOM_TASK_TEST_LOAD", filepath.Join(dir, "load"))
	writeTestLoad(t, filepath.Join(dir, "load"), 30, 48)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	writeTaskRecord(t, TaskMeta{ID: "held", ProtocolVersion: TaskProtocolVersion, Status: TaskQueued, QueueReason: QueueLoad, Created: time.Now(), Executable: runner, Workdir: dir})
	writeTaskRecord(t, TaskMeta{ID: "zz-broken"})
	tasks, _ := TasksDir()
	if err := os.WriteFile(filepath.Join(tasks, "zz-broken", "meta.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err == nil {
		t.Fatal("the broken record was not reported")
	}
	awaitTaskCondition(t, func() bool {
		f, ok, err := tryQueueFile(".drain.lock")
		if ok {
			f.Close()
		}
		return err == nil && !ok
	})
	_ = os.RemoveAll(filepath.Join(tasks, "zz-broken"))
	_ = os.RemoveAll(filepath.Join(tasks, "held"))
	awaitNoWaker(t)
}

// TA-3: the product reads no test switch; tests inject through variables
// (TestTaskRunnerProcess) or a build overlay (cmd/loomd).
func TestNoTestSwitchInProductCode(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), "LOOM_TASK_TEST") {
			t.Errorf("%s reads a LOOM_TASK_TEST_* switch", f)
		}
	}
}
