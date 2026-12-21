package providers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/store"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

func TestSpawnedRunnerIsReaped(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	// The CLI exits at once; the runner then records the result and exits.
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat >/dev/null\nexit 0")
	runner := testRunner(t, dir)
	meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Name: "reap", Workdir: dir, Prompt: "test prompt"}, runner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WaitTasks([]string{meta.ID}, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	// A started child that is never waited for stays a zombie in /proc until
	// its parent (this process, standing in for serve) exits.
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := syscall.Kill(meta.RunnerPID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			zombie := procid.Zombie(meta.RunnerPID)
			ppid := -1
			if st, ok := procid.Stat(meta.RunnerPID); ok {
				ppid = st.PPID
			}
			t.Fatalf("runner %d was not reaped (ppid=%d zombie=%v kill=%v)", meta.RunnerPID, ppid, zombie, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func writeTaskFixture(t *testing.T, meta TaskMeta, prompt string) string {
	t.Helper()
	// Fixture records represent the current contract. Historical-record tests
	// write their JSON directly instead of inventing missing runtime identity.
	if meta.Profile == "" {
		meta.Profile = map[string]string{"dscc": "DeepSeek CC", "claude": "Claude Code", "codex": "Codex", "gemcc": "Gemini CC"}[meta.CLI]
	}
	if meta.TaskID == "" {
		meta.TaskID = meta.ID
	}
	meta.ProtocolVersion = TaskProtocolVersion
	if meta.Autonomy == "" {
		meta.Autonomy = AutonomyFull // every current writer sets it
	}
	if meta.Coordination == nil {
		meta.Coordination = &TaskCoordination{Messages: []TaskMessage{}}
	}
	if meta.NativeHome == "" && (meta.CLI == "claude" || meta.CLI == "codex") {
		home, _ := os.UserHomeDir()
		meta.NativeHome = filepath.Join(home, "."+meta.Engine)
		meta.HomeSource = "native-default"
	}
	if err := os.MkdirAll(mustTaskDir(t, meta.ID), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeTask(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mustTaskDir(t, meta.ID), "prompt.md"), []byte(prompt), 0600); err != nil {
		t.Fatal(err)
	}
	return mustTaskDir(t, meta.ID)
}

func taskTestEnvironment(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"LOOM_RUN_ID", "LOOM_RUN_DIR", "LOOM_LAUNCH_ID", "LOOM_TASK_ID", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "CODEX_THREAD_ID", "CODEX_SESSION_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("HOME", dir)
	testisolate.CreateNativeHomes(t, dir)
	// Only the test's own fakes and the system tools: a CLI the developer
	// has installed (~/.local/bin/dscc, claude) must not stand in for a fake
	// a test forgot to write.
	t.Setenv("PATH", testisolate.Path(dir))
	// All children of this private store belong to its existing harness scope,
	// including runners/checks started indirectly by a production API.
	original := os.Environ()
	scoped, scope, err := testisolate.TrackEnv(original, dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range scoped[len(original):] {
		key, value, _ := strings.Cut(entry, "=")
		t.Setenv(key, value)
	}
	t.Cleanup(func() {
		if err := scope.Close(); err != nil {
			t.Error(err)
		}
	})
	config := filepath.Join(dir, "config", "loom", "config.json")
	if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(taskTestConfig), 0600); err != nil {
		t.Fatal(err)
	}
	// No systemd user manager unless a test installs one (D75).
	taskTestScript(t, filepath.Join(dir, "systemd-run"), `echo "Failed to connect to bus: No medium found" >&2; exit 1`)
	scopeProbe = newScopeProbe()
	// Admission samples the real machine's CPU and memory by default; tests
	// must not queue on whatever this machine is doing (FT20-02). A test
	// that exercises the sample replaces readTaskUsage itself.
	oldUsage := readTaskUsage
	readTaskUsage = func(context.Context) (TaskUsage, error) { return TaskUsage{CPU: 1, Mem: 1}, nil }
	t.Cleanup(func() { readTaskUsage = oldUsage })
	return dir
}

// The task tests run fakes (dscc, claude, codex, gemcc) from the test's
// PATH, configured by hand: detection (api.md v1.21) looks at an empty
// directory in tests, and the default roles name these CLIs.
const taskTestConfig = `{"profiles":[
	{"name":"DeepSeek CC","engine":"claude","command":"dscc"},
	{"name":"Claude Code","engine":"claude","command":"claude"},
	{"name":"Codex","engine":"codex","command":"codex"},
	{"name":"Gemini CC","engine":"claude","command":"gemcc"}]}`

func taskTestScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func awaitTaskCondition(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("task condition timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type taskTestProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

// The exec.Cmd (or FindProcess's pidfd) pins the signal target on Linux;
// still require the recorded kernel identity before sending any signal.
func signalTaskTestProcess(process *os.Process, want procid.Info) error {
	got, ok := procid.Stat(want.PID)
	if !ok {
		if errors.Is(syscall.Kill(want.PID, 0), syscall.ESRCH) || procid.Zombie(want.PID) {
			return nil // its owner still waits/reaps below
		}
		return fmt.Errorf("cannot verify fixture pid=%d start=%s", want.PID, want.Start)
	}
	if want.UID != uint32(os.Getuid()) || got.UID != want.UID {
		return fmt.Errorf("fixture UID mismatch pid=%d: got=%d want=%d", want.PID, got.UID, want.UID)
	}
	if want.Start == "" || got.Start != want.Start || process.Pid != want.PID {
		return fmt.Errorf("fixture start mismatch pid=%d: got=%s want=%s", want.PID, got.Start, want.Start)
	}
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	return nil
}

func startTaskTestProcess(t *testing.T, cmd *exec.Cmd) *taskTestProcess {
	t.Helper()
	// Reuse the harness's exact ownership scope, including descendants that
	// create another process group/session. Register it before Start can fail.
	// Scope stops live descendants; this helper joins only cmd's direct Wait.
	// Fixtures must let that child Wait for its own children before this cleanup,
	// or use an outer subreaper to Wait after timeout/SIGKILL interrupts the owner.
	env := cmd.Env
	if env == nil {
		env = os.Environ()
	}
	owned := t.TempDir()
	if err := os.Chmod(owned, 0700); err != nil {
		t.Fatal(err)
	}
	env, scope, err := testisolate.TrackEnv(env, owned)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = env
	p := &taskTestProcess{cmd: cmd, done: make(chan struct{})}
	var identity procid.Info
	t.Cleanup(func() {
		if err := scope.Close(); err != nil {
			t.Error(err)
		}
		if cmd.Process == nil {
			return
		}
		if err := signalTaskTestProcess(cmd.Process, identity); err != nil {
			t.Error(err)
		}
		select {
		case <-p.done:
		case <-time.After(4 * time.Second):
			t.Error("test process did not exit")
		}
	})
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var ok bool
	identity, ok = procid.Stat(cmd.Process.Pid)
	go func() { p.err = cmd.Wait(); close(p.done) }()
	if !ok {
		// The just-started exec.Cmd still owns this process handle.
		_ = cmd.Process.Kill()
		<-p.done
		t.Fatal("cannot record test process identity")
	}
	t.Logf("fixture spawn pid=%d start=%s uid=%d", identity.PID, identity.Start, identity.UID)
	return p
}

func exitedTaskPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestWriteTask(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("independentTemporaryFiles", func(t *testing.T) {
		taskTestEnvironment(t)
		meta := TaskMeta{ID: "atomic", Status: TaskStarting}
		dir := writeTaskFixture(t, meta, "prompt")
		legacy := filepath.Join(dir, "meta.json.tmp")
		if err := os.WriteFile(legacy, []byte("another writer"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeTask(meta); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(legacy); err != nil || string(b) != "another writer" {
			t.Fatalf("shared temporary file was touched: %q %v", b, err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 3 {
			t.Fatalf("temporary files leaked: %v %v", entries, err)
		}
	})
	t.Run("concurrentReplacement", func(t *testing.T) {
		taskTestEnvironment(t)
		meta := TaskMeta{ID: "atomic", Status: TaskStarting}
		writeTaskFixture(t, meta, "prompt")
		const writers = 12
		errs := make(chan error, writers+1)
		done, readerDone := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(readerDone)
			for {
				select {
				case <-done:
					return
				default:
				}
				task, err := ReadTask(meta.ID)
				if err != nil || task.Name != task.Error {
					errs <- fmt.Errorf("partial metadata: name=%q error=%q err=%v", task.Name, task.Error, err)
					return
				}
			}
		}()
		var wg sync.WaitGroup
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				task := meta
				task.Name = strings.Repeat(fmt.Sprint(i), 8192)
				task.Error = task.Name
				for j := 0; j < 20; j++ {
					if err := writeTask(task); err != nil {
						errs <- err
						return
					}
				}
			}(i)
		}
		wg.Wait()
		close(done)
		<-readerDone
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})
}

func TestUpdateTask(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("usesFileLock", func(t *testing.T) {
		taskTestEnvironment(t)
		dir := writeTaskFixture(t, TaskMeta{ID: "locked", Status: TaskStarting}, "prompt")
		lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- StopTask("locked") }()
		select {
		case err := <-done:
			t.Fatalf("stop ignored the metadata lock: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("concurrentStopAndUpdates", func(t *testing.T) {
		taskTestEnvironment(t)
		writeTaskFixture(t, TaskMeta{ID: "updates", Status: TaskStarting}, "prompt")
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(stop bool) {
				defer wg.Done()
				for j := 0; j < 10; j++ {
					var err error
					if stop {
						err = StopTask("updates")
					} else {
						_, err = updateTask("updates", func(t *TaskMeta) bool {
							time.Sleep(time.Millisecond)
							t.PID++
							return true
						})
					}
					if err != nil {
						errs <- err
						return
					}
				}
			}(i >= 8)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		meta, err := ReadTask("updates")
		if err != nil || meta.PID != 80 || !meta.StopRequested || meta.Ended() {
			t.Fatalf("lost state changes or premature stop: %+v %v", meta, err)
		}
	})
}

func TestCreateTaskDir(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	dir := writeTaskFixture(t, TaskMeta{ID: "collision", Name: "keep"}, "keep prompt")
	file := filepath.Join(filepath.Dir(dir), "collision-file")
	if err := os.WriteFile(file, []byte("keep file"), 0600); err != nil {
		t.Fatal(err)
	}
	ids := []string{"collision", "collision-file", "fresh"}
	calls := 0
	id, path, err := createTaskDir(func() string {
		if calls >= len(ids) {
			t.Fatal("unexpected retry")
		}
		id := ids[calls]
		calls++
		return id
	})
	if err != nil || id != "fresh" || path != mustTaskDir(t, "fresh") || calls != 3 {
		t.Fatalf("collision not retried: %q %q calls=%d err=%v", id, path, calls, err)
	}
	meta, err := ReadTask("collision")
	if err != nil || meta.Name != "keep" {
		t.Fatalf("existing metadata changed: %+v %v", meta, err)
	}
	for path, want := range map[string]string{filepath.Join(dir, "prompt.md"): "keep prompt", file: "keep file"} {
		if b, err := os.ReadFile(path); err != nil || string(b) != want {
			t.Fatalf("collision overwrote %s: %q %v", path, b, err)
		}
	}
}

func TestRunTask(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, name := range []string{"pendingStop", "setupStop", TaskDone, TaskFailed, "runningStop"} {
		t.Run(name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			body := "cat"
			if name == "failed" {
				body = "exit 7"
			} else if name == "runningStop" {
				body = "printf ready > ready\nexec sleep 30"
			} else if name == "pendingStop" || name == "setupStop" {
				body = "printf started > started"
			}
			taskTestScript(t, filepath.Join(dir, "dscc"), body)
			meta := TaskMeta{ID: "run", CLI: "dscc", Engine: "claude", Workdir: dir, Status: TaskStarting, Created: time.Now(), RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid())}
			writeTaskFixture(t, meta, "test prompt")
			config := filepath.Join(dir, "config", "loom", "config.json")
			if name == "setupStop" {
				// Hold profile loading between runner registration and cmd.Start.
				if err := os.MkdirAll(filepath.Dir(config), 0700); err != nil {
					t.Fatal(err)
				}
				os.Remove(config)
				if err := syscall.Mkfifo(config, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if name == "pendingStop" {
				if err := StopTask(meta.ID); err != nil {
					t.Fatal(err)
				}
				requested, err := ReadTask(meta.ID)
				if err != nil || !requested.StopRequested || requested.Ended() {
					t.Fatalf("stop must remain a request until the runner finishes: %+v %v", requested, err)
				}
			}
			done := make(chan struct{})
			var runErr error
			go func() { runErr = RunTask(meta.ID); close(done) }()
			t.Cleanup(func() {
				select {
				case <-done:
					return
				default:
				}
				_ = StopTask(meta.ID)
				select {
				case <-done:
				case <-time.After(4 * time.Second):
					t.Error("test runner did not exit")
				}
			})
			if name == "setupStop" {
				awaitTaskCondition(t, func() bool { current, _ := ReadTask(meta.ID); return current.ProcessOwnerPID > 0 })
				if err := StopTask(meta.ID); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(config, []byte(taskTestConfig), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if name == "runningStop" {
				awaitTaskCondition(t, func() bool {
					current, _ := ReadTask(meta.ID)
					_, err := os.Stat(filepath.Join(dir, "ready"))
					return current.PID > 0 && err == nil
				})
				if err := StopTask(meta.ID); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
				if runErr != nil {
					t.Fatal(runErr)
				}
			case <-time.After(4 * time.Second):
				t.Fatal("runner did not finish")
			}
			current, err := ReadTask(meta.ID)
			want := name
			if strings.HasSuffix(name, "Stop") {
				want = TaskCancelled
			}
			if err != nil || current.Status != want || current.RunnerPID != os.Getpid() || current.Finished == nil {
				t.Fatalf("runner terminal metadata: %+v %v", current, err)
			}
			if name == "pendingStop" || name == "setupStop" {
				if _, err := os.Stat(filepath.Join(dir, "started")); !os.IsNotExist(err) || current.PID != 0 {
					t.Fatalf("a cancelled pending task launched: %+v %v", current, err)
				}
			} else if current.PID <= 0 || current.ExitCode == nil || taskProcessAlive(current.PID) {
				t.Fatalf("runner did not reap CLI: %+v", current)
			}
			if name == "failed" && (*current.ExitCode != 7 || !strings.Contains(current.Error, "exit status 7")) {
				t.Fatalf("CLI failure was lost: %+v", current)
			}
		})
	}
}

// The detached runner is a test binary; no workspace or actual agent CLI runs.
func TestTaskRunnerProcess(t *testing.T) {
	t.Parallel()
	if os.Getenv("LOOM_TASK_TEST_RUNNER") != "1" {
		return
	}
	// A test's runner and queue waker must not queue on whatever this machine
	// is doing (FT20-02); a test of the sample sets LOOM_TASK_TEST_USAGE.
	// Recheck quickly for every time-held queue reason (including QueueAfter)
	// so test cleanup's awaitNoWaker never stalls on the 30 s production poll.
	readTaskUsage = func(context.Context) (TaskUsage, error) { return TaskUsage{CPU: 1, Mem: 1}, nil }
	taskLoadRecheck = 50 * time.Millisecond
	if file := os.Getenv("LOOM_TASK_TEST_LOAD"); file != "" {
		// TestTaskQueueHoldsForLoad: runners and the queue waker read the
		// load from the test's file, and the waker rechecks quickly.
		readTaskLoad = func() (TaskLoad, error) { return readTestLoad(file) }
	}
	if file := os.Getenv("LOOM_TASK_TEST_USAGE"); file != "" {
		// TestTaskQueueHoldsForUsage: the runners and the queue waker read
		// the CPU/memory sample from the test's file, and the waker
		// rechecks quickly.
		readTaskUsage = func(context.Context) (TaskUsage, error) { return readTestUsage(file) }
	}
	if v := os.Getenv("LOOM_TASK_TEST_AUTO_BACKOFF"); v != "" {
		// TestAutoContinue*: the backoff before a continuation after an
		// upstream failure.
		d, err := time.ParseDuration(v)
		if err != nil {
			panic(err)
		}
		autoContinueBackoff = d
	}
	if marker := os.Getenv("LOOM_TASK_TEST_SLOW_DRAIN"); marker != "" {
		// TestWaitReturnsAfterTheRunnerIsDone: the runner's work after it
		// recorded the end takes a while, then leaves a marker.
		drainAfterRun = func() error {
			time.Sleep(300 * time.Millisecond)
			err := DrainQueue()
			return errors.Join(err, os.WriteFile(marker, nil, 0600))
		}
	}
	if len(os.Args) > 2 && os.Args[len(os.Args)-2] == "_mutate" {
		if stage := os.Getenv("LOOM_TASK_TEST_MUTATION_FAULT"); stage != "" {
			mutationFault = func(at string) error {
				if at == stage {
					return errors.New("injected failure at " + at)
				}
				return nil
			}
		}
		if err := RunTaskMutation(os.Args[len(os.Args)-1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 2 && os.Args[len(os.Args)-2] == "_check" {
		if err := RunConfirmedCheck(os.Args[len(os.Args)-1]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 2 && os.Args[len(os.Args)-2] == "_drain" && os.Args[len(os.Args)-1] == "--once" {
		if err := DrainQueue(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Args[len(os.Args)-1] == "_drain" {
		if err := RunQueueWaker(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if err := RunTask(os.Args[len(os.Args)-1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestStartTaskSpecLifecycle(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, name := range []string{TaskDone, "runnerKilled", "launchFailure"} {
		t.Run(name, func(t *testing.T) {
			if name == "runnerKilled" {
				// The outer test owns both children so Darwin also has one
				// explicit Wait for the owner after the coordinator dies.
				testTaskProcessOwner(t, "runner_killed")
				return
			}
			dir := taskTestEnvironment(t)
			body := "cat"
			taskTestScript(t, filepath.Join(dir, "dscc"), body)
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
			t.Setenv("TASK_TEST_EXECUTABLE", binary)
			runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
			if name == "launchFailure" {
				runner = filepath.Join(dir, "missing-runner")
			}
			meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Name: "test", Workdir: dir, Prompt: "test prompt"}, runner)
			if name == "launchFailure" {
				current, readErr := ReadTask(meta.ID)
				if err == nil || readErr != nil || current.Status != "failed" || current.Error == "" {
					t.Fatalf("runner launch failure was not recorded: %+v %v %v", current, err, readErr)
				}
				return
			}
			if err != nil || meta.RunnerPID <= 0 || meta.RunnerPID == os.Getpid() {
				t.Fatalf("detached runner PID not published: %+v %v", meta, err)
			}
			t.Cleanup(func() {
				_ = StopTask(meta.ID)
				if _, err := waitTask(meta.ID, 15*time.Second); err != nil {
					t.Error(err)
				}
				if err := waitAdmissionTestActor(meta.RunnerPID); err != nil {
					t.Error(err)
				}
			})
			current, err := waitTask(meta.ID, 4*time.Second)
			want := TaskDone
			if err != nil || current.Status != want || current.RunnerPID != meta.RunnerPID || current.Finished == nil {
				log, _ := os.ReadFile(filepath.Join(mustTaskDir(t, meta.ID), "runner.log"))
				t.Fatalf("detached lifecycle failed: %+v %v\n%s", current, err, log)
			}
		})
	}
}

func TestRunnerStartTokenNeverMatchesAReusedPID(t *testing.T) {
	if !procid.Supported() {
		t.Skip("process identity is not observable here")
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	deadline := time.Now().Add(5 * time.Second)
	for !procid.Zombie(pid) {
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
			t.Fatal("fixture process did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := runnerStartToken(pid); got != "exited" {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		t.Fatalf("start token of an exited runner = %q, want a value a reused PID cannot match", got)
	}
	_, _ = cmd.Process.Wait()
	if taskRunnerAlive(TaskMeta{RunnerPID: os.Getpid(), RunnerStart: "exited"}) {
		t.Fatal("a different live process matched the exited runner token")
	}
}

func TestDeadStartingRunnerConvergesBeforeStartTimeout(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, stop := range []bool{false, true} {
		name := "crashed"
		if stop {
			name = "cancelled"
		}
		t.Run(name, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			taskTestScript(t, filepath.Join(dir, "dscc"), "cat >/dev/null\nexit 0")
			// The runner dies before it can start the CLI or write running.
			runner := taskTestScript(t, filepath.Join(dir, "runner"), "exit 1")
			meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Name: "dead", Workdir: dir, Prompt: "test prompt"}, runner)
			if err != nil {
				t.Fatal(err)
			}
			if stop {
				if err := StopTask(meta.ID); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Now()
			deadline := start.Add(10 * time.Second)
			var got TaskMeta
			for {
				got, err = RefreshTask(meta.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Ended() || time.Now().After(deadline) {
					break
				}
				time.Sleep(50 * time.Millisecond)
			}
			if !got.Ended() {
				t.Fatalf("starting task did not converge in 10s: %+v", got)
			}
			if stop {
				if got.Status != TaskCancelled {
					t.Fatalf("stopped starting task = %s %q, want cancelled", got.Status, got.Error)
				}
				return
			}
			if got.Status != TaskCrashed || !strings.Contains(got.Error, "runner 在启动 CLI 前退出") {
				t.Fatalf("dead runner = %s %q, want crashed with the runner message", got.Status, got.Error)
			}
		})
	}
	t.Run("normal", func(t *testing.T) {
		dir := taskTestEnvironment(t)
		taskTestScript(t, filepath.Join(dir, "dscc"), "cat >/dev/null\nexit 0")
		runner := testRunner(t, dir)
		meta, err := StartTaskSpec(TaskSpec{CLI: "dscc", Name: "normal", Workdir: dir, Prompt: "test prompt"}, runner)
		if err != nil {
			t.Fatal(err)
		}
		got, err := waitTask(meta.ID, 10*time.Second)
		if err != nil || got.Status != TaskDone {
			t.Fatalf("normal task = %s %q %v", got.Status, got.Error, err)
		}
	})
}

func TestWaitTaskProcess(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, childSurvives := range []bool{false, true} {
		t.Run(fmt.Sprintf("groupOutlivesLeader=%v", childSurvives), func(t *testing.T) {
			dir := taskTestEnvironment(t)
			script := taskTestScript(t, filepath.Join(dir, "ignore-term"), "trap '' TERM\nprintf ready > ready\nexec sleep 30")
			cmd := exec.Command(script)
			if childSurvives {
				cmd = exec.Command("sleep", "30")
			}
			cmd.Dir = dir
			cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			launched := TaskMeta{ID: "kill", Status: "running", RunnerPID: os.Getpid(), PID: cmd.Process.Pid, ProcessStart: ProcessStart(cmd.Process.Pid)}
			if launched.ProcessStart == "" {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatal("fixture worker has no kernel start identity")
			}
			writeTaskFixture(t, launched, "prompt")
			var child *taskTestProcess
			if childSurvives {
				member := exec.Command(script)
				member.Dir = dir
				member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: cmd.Process.Pid}
				child = startTaskTestProcess(t, member)
			}
			done := make(chan struct{})
			var runErr error
			go func() { runErr = waitTaskProcess(launched, cmd, 200*time.Millisecond, nil); close(done) }()
			t.Cleanup(func() {
				_ = cmd.Process.Kill() // the private exec.Cmd handle, never a recycled group number
				select {
				case <-done:
				case <-time.After(4 * time.Second):
					t.Error("test runner did not exit")
				}
			})
			awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(dir, "ready")); return err == nil })
			start := time.Now()
			if err := StopTask("kill"); err != nil {
				t.Fatal(err)
			}
			meta, err := waitTask("kill", 3*time.Second)
			if err != nil || meta.Status != TaskCancelled || meta.Finished == nil || time.Since(start) < 200*time.Millisecond {
				t.Fatalf("TERM/KILL sequence failed: %+v %v after %v", meta, err, time.Since(start))
			}
			<-done
			if runErr != nil {
				t.Fatal(runErr)
			}
			state := cmd.ProcessState
			if child != nil {
				select {
				case <-child.done:
				case <-time.After(time.Second):
					t.Fatal("group member survived the kill deadline")
				}
				state = child.cmd.ProcessState
			}
			if state.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
				t.Fatalf("TERM-ignoring process was not killed: %v", state)
			}
		})
	}
}

func TestStopTask(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	meta := TaskMeta{ID: "stop", Status: TaskStarting}
	dir := writeTaskFixture(t, meta, "prompt")
	if err := StopTask(meta.ID); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(filepath.Join(dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := StopTask(meta.ID); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(filepath.Join(dir, "meta.json"))
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("a repeated stop rewrote the request: %v", err)
	}
	// Setup failures must read the stop request instead of overwriting it
	// with the runner's older pending snapshot.
	_ = failTask(meta, errors.New("setup failed"))
	current, err := ReadTask(meta.ID)
	if err != nil || current.Status != TaskCancelled || current.Error != "" || !current.StopRequested {
		t.Fatalf("failure overwrote cancellation: %+v %v", current, err)
	}
	before, _ = os.Stat(filepath.Join(dir, "meta.json"))
	if err := StopTask(meta.ID); err != nil {
		t.Fatal(err)
	}
	after, _ = os.Stat(filepath.Join(dir, "meta.json"))
	if !os.SameFile(before, after) {
		t.Fatal("a terminal task was rewritten by stop")
	}
}

func TestWaitStoppedBeforeLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	root := taskTestEnvironment(t)
	m := TaskMeta{ID: "unclaimed", Status: TaskStarting, Created: time.Now(), Workdir: root, WriteRoot: root}
	writeTaskFixture(t, m, "")
	if err := StopTask(m.ID); err != nil {
		t.Fatal(err)
	}
	// An already published stop must also win when startup times out.
	m.ID, m.Created, m.StopRequested = "expired", m.Created.Add(-StartTimeout-time.Second), true
	writeTaskFixture(t, m, "")
	rows, err := WaitTasks([]string{"unclaimed", "expired"}, time.Second)
	if err != nil || len(rows) != 2 {
		t.Errorf("wait for stop before launch: %v, %d rows", err, len(rows))
	}
	for _, row := range rows {
		if row.Outcome != OutcomeCancelled || row.ErrorCode != "" || row.Started != nil {
			t.Errorf("%s: stop before launch returned %s/%s", row.ID, row.Status, row.ErrorCode)
		}
	}
	if err := checkTaskOwnership(rows, TaskMeta{ID: "next", WriteRoot: root}); err != nil {
		t.Errorf("cancelled task retained its checkout: %v", err)
	}
	// A published runner still owns the checkout until it handles the stop.
	m.ID, m.Created, m.RunnerPID = "claimed", time.Now(), os.Getpid()
	writeTaskFixture(t, m, "")
	got, err := RefreshTask(m.ID)
	if err != nil || got.Status != TaskStarting || !got.StopRequested {
		t.Fatalf("stop preempted the runner: %s, %v", got.Status, err)
	}
	if err := checkTaskOwnership([]TaskMeta{got}, TaskMeta{ID: "next", WriteRoot: root}); err == nil {
		t.Fatal("published runner lost its checkout before stopping")
	}
}

func TestWaitTasksSingleTask(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, name := range []string{"liveRunner", "finalWriteGrace", "lostRunning", "lostPending", "liveCLI", "timeout"} {
		t.Run(name, func(t *testing.T) {
			taskTestEnvironment(t)
			dead := exitedTaskPID(t)
			meta := TaskMeta{ID: "wait", Status: "running", PID: dead, RunnerPID: dead, Created: time.Now()}
			if name == "liveRunner" || name == "timeout" {
				meta.RunnerPID = os.Getpid()
			}
			if name == "lostPending" {
				meta.Status, meta.PID = TaskStarting, 0
			}
			if name == "liveCLI" {
				cli := startTaskTestProcess(t, exec.Command("sleep", "30"))
				meta.PID = cli.cmd.Process.Pid
			}
			writeTaskFixture(t, meta, "prompt")
			var updateErr error
			if name == "liveRunner" || name == "finalWriteGrace" {
				delay := 250 * time.Millisecond
				if name == "liveRunner" {
					delay = 2300 * time.Millisecond
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					time.Sleep(delay)
					_, updateErr = updateTask(meta.ID, func(t *TaskMeta) bool {
						finished := time.Now().UTC()
						t.Status, t.Finished = TaskDone, &finished
						return true
					})
				}()
				t.Cleanup(func() {
					<-done
					if updateErr != nil {
						t.Error(updateErr)
					}
				})
			}
			timeout := 4 * time.Second
			if name == "timeout" || name == "liveCLI" {
				timeout = 150 * time.Millisecond
			}
			start := time.Now()
			current, err := waitTask(meta.ID, timeout)
			switch name {
			case "timeout", "liveCLI":
				if err == nil || current.Status != "running" || !strings.Contains(err.Error(), "still running") {
					t.Fatalf("live task was treated as lost: %+v %v", current, err)
				}
			case "lostRunning", "lostPending":
				if err != nil || current.Status != TaskCrashed || current.Finished == nil || !strings.Contains(current.Error, "runner") || !strings.Contains(current.Error, "exited") || time.Since(start) < 2*time.Second {
					t.Fatalf("runner loss did not converge after grace: %+v %v", current, err)
				}
			default:
				if err != nil || current.Status != TaskDone {
					t.Fatalf("CLI reap raced the final write: %+v %v", current, err)
				}
			}
		})
	}
}

func TestTaskWaitLostRunnerDuringRetry(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	retry := time.Now().Add(time.Minute)
	meta := TaskMeta{ID: "lost-retry", Status: TaskStarting, Attempts: 1, RetryAt: &retry,
		RunnerPID: exitedTaskPID(t), StopRequested: true, Created: time.Now()}
	writeTaskFixture(t, meta, "prompt")
	ids := []string{meta.ID}
	if _, err := WaitTaskResults(ids, 200*time.Millisecond); !errors.Is(err, ErrWaitTimeout) {
		t.Fatalf("initial wait skipped grace: %v", err)
	}
	// --active may span the entire grace without converging a record.
	rows, err := WaitTaskExecutions(ids, taskMissingGrace, true, false)
	if !errors.Is(err, ErrWaitTimeout) || len(rows) != 1 || rows[0].Status != TaskStarting || mustRead(t, meta.ID).Ended() {
		t.Fatalf("frozen wait changed the retry: %+v %v", rows, err)
	}
	rows, err = WaitAnyTask(ids, time.Second, true)
	if err != nil || len(rows) != 1 || rows[0].Status != TaskCancelled || rows[0].RetryAt != nil || rows[0].ErrorCode != "" {
		t.Fatalf("process-only wait missed cancellation after grace: %+v %v", rows, err)
	}
}

func TestReconcileTask(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	dead := exitedTaskPID(t)
	meta := TaskMeta{ID: "reread", Status: "running", PID: dead, RunnerPID: dead}
	dir := writeTaskFixture(t, meta, "prompt")
	for _, status := range []string{TaskDone, "running"} {
		current := meta
		current.Status = status
		if status == "running" {
			current.RunnerPID = os.Getpid()
		}
		if err := writeTask(current); err != nil {
			t.Fatal(err)
		}
		before, _ := os.Stat(filepath.Join(dir, "meta.json"))
		missing := time.Now().Add(-3 * time.Second)
		got, err := reconcileTask(meta, &missing)
		after, _ := os.Stat(filepath.Join(dir, "meta.json"))
		if err != nil || got.Status != status || got.RunnerPID != current.RunnerPID || !os.SameFile(before, after) {
			t.Fatalf("reconciliation ignored latest metadata: %+v %v", got, err)
		}
	}
	// A retry can have started and exited between the liveness probe and
	// the locked reread. Its owner still gets its own final-write grace.
	current := meta
	current.Attempts++
	current.PID = exitedTaskPID(t)
	if err := writeTask(current); err != nil {
		t.Fatal(err)
	}
	missing := time.Now().Add(-taskMissingGrace)
	got, err := reconcileTask(meta, &missing)
	if err != nil || got.Status != TaskRunning || got.Attempts != current.Attempts || !missing.IsZero() {
		t.Fatalf("retry inherited previous absence: status=%s attempts=%d err=%v", got.Status, got.Attempts, err)
	}
}

func TestTaskMemberRefresh(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("replacementOwnerGetsFreshGrace", func(t *testing.T) {
		taskTestEnvironment(t)
		meta := TaskMeta{ID: "replace", Status: TaskRunning, RunnerPID: exitedTaskPID(t), RunnerStart: "first"}
		writeTaskFixture(t, meta, "prompt")
		member := &taskMember{}
		if err := member.refresh(meta.ID, "root"); err != nil {
			t.Fatal(err)
		}
		member.missingSince = time.Now().Add(-taskMissingGrace)
		meta.RunnerStart = "replacement"
		if err := writeTask(meta); err != nil {
			t.Fatal(err)
		}
		if err := member.refresh(meta.ID, "root"); err != nil || member.meta.Status != TaskRunning || member.missingSince.IsZero() {
			t.Fatalf("new owner inherited the prior grace: %s %v", member.meta.Status, err)
		}
	})
	t.Run("replacementWithSameSizeAndTime", func(t *testing.T) {
		taskTestEnvironment(t)
		meta := TaskMeta{ID: "replace", Status: "running", RunnerPID: os.Getpid()}
		dir := writeTaskFixture(t, meta, "prompt")
		member := &taskMember{}
		if err := member.refresh(meta.ID, "root"); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "meta.json")
		before, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		meta.Status = TaskCrashed // Same encoded length as running.
		if err := writeTask(meta); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := member.refresh(meta.ID, "root"); err != nil || member.agent.Status != model.Failed {
			t.Fatalf("atomic replacement was hidden by size/mtime cache: %+v %v", member.meta, err)
		}
	})
	for _, engine := range []string{"claude", "codex"} {
		for _, record := range []string{"bad", "oversized"} {
			t.Run(engine+"/"+record, func(t *testing.T) {
				dir := taskTestEnvironment(t)
				meta := TaskMeta{ID: "parse", CLI: "dscc", Engine: engine, Run: "mine", SessionID: "session", Workdir: dir, Status: "running", RunnerPID: os.Getpid(), Created: time.Now()}
				taskDir := writeTaskFixture(t, meta, "prompt")
				path := filepath.Join(taskDir, "events.jsonl")
				data := []byte("{broken\n")
				if engine == "claude" {
					data = []byte("{\"type\":\"assistant\",broken\n")
				}
				if record == "oversized" {
					data = append([]byte(`{"type":"assistant","padding":"`), bytes.Repeat([]byte("x"), maxRecord)...)
					data = append(data, []byte("\"}\n")...)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(taskDir, "output.md"), []byte("saved answer"), 0600); err != nil {
					t.Fatal(err)
				}
				member := &taskMember{}
				if err := member.refresh(meta.ID, "root"); err == nil {
					t.Fatal("transcript warning was lost")
				}
				for _, status := range []string{TaskDone, TaskFailed, TaskCancelled} {
					finished := time.Now().UTC()
					meta.Status, meta.Finished, meta.Error = status, &finished, "runner error"
					if err := writeTask(meta); err != nil {
						t.Fatal(err)
					}
					if err := member.refresh(meta.ID, "root"); err == nil || member.agent.Status != taskStatus(status) || lastAssistant(member.agent) != "saved answer" || !member.agent.StatusAt.Equal(finished) {
						t.Fatalf("warning blocked %s: %+v %v", status, member.agent, err)
					}
					if status == TaskFailed && !hasEntry(member.agent, "error", meta.Error) {
						t.Fatal("transcript warning hid the runner error")
					}
				}
				var members taskMembers
				s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
				loadTasks(model.Manifest{ID: "mine"}, &s, &members)
				if len(s.Warnings) != 1 || s.Agents[1].Status != model.Stopped {
					t.Fatalf("warning not surfaced alongside terminal state: %+v", s)
				}
			})
		}
	}
}

func TestLoadTasks(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Run("lostRunnerConvergesOnce", func(t *testing.T) {
		for _, status := range []string{TaskStarting, TaskRunning} {
			t.Run(status, func(t *testing.T) {
				taskTestEnvironment(t)
				dead := exitedTaskPID(t)
				meta := TaskMeta{ID: "lost", CLI: "dscc", Run: "mine", Status: status, PID: dead, RunnerPID: dead, Created: time.Now()}
				dir := writeTaskFixture(t, meta, "prompt")
				var members taskMembers
				s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
				loadTasks(model.Manifest{ID: "mine"}, &s, &members)
				want := model.Active
				if status == TaskStarting {
					want = model.Pending // not started yet, shown as such
				}
				if s.Agents[1].Status != want {
					t.Fatal("startup grace was skipped")
				}
				members.tasks[meta.ID].missingSince = time.Now().Add(-3 * time.Second)
				var before strings.Builder
				taskRevision(&before, members)
				loadTasks(model.Manifest{ID: "mine"}, &s, &members)
				current, err := ReadTask(meta.ID)
				var after strings.Builder
				taskRevision(&after, members)
				if err != nil || current.Status != TaskCrashed || current.Finished == nil || !strings.Contains(current.Error, "runner") || s.Agents[1].Status != model.Failed || before.String() == after.String() {
					t.Fatalf("lost runner did not converge: %+v %+v %v", current, s, err)
				}
				info, _ := os.Stat(filepath.Join(dir, "meta.json"))
				loadTasks(model.Manifest{ID: "mine"}, &s, &members)
				again, _ := os.Stat(filepath.Join(dir, "meta.json"))
				if !os.SameFile(info, again) {
					t.Fatal("terminal reconciliation rewrote metadata again")
				}
			})
		}
	})
	t.Run("indexedUpdates", func(t *testing.T) {
		taskTestEnvironment(t)
		const count = 96
		s := model.Snapshot{Agents: []model.Agent{{ID: "root"}, {ID: TaskMemberID("t-095")}, {ID: "native"}, {ID: TaskMemberID("t-000")}}}
		for i := 0; i < count; i++ {
			writeTaskFixture(t, TaskMeta{ID: fmt.Sprintf("t-%03d", i), Name: fmt.Sprint(i), CLI: "dscc", Run: "mine", Status: TaskDone}, "prompt")
		}
		var members taskMembers
		for round := 0; round < 2; round++ {
			loadTasks(model.Manifest{ID: "mine"}, &s, &members)
			if len(s.Agents) != count+2 || s.Agents[1].Name != "95 · dscc" || s.Agents[3].Name != "0 · dscc" || s.Agents[2].ID != "native" {
				t.Fatalf("indexed replacements moved or duplicated members: %+v", s.Agents)
			}
			seen := map[string]bool{}
			for _, a := range s.Agents {
				if seen[a.ID] || strings.HasPrefix(a.ID, "task:") && a.Status != model.Complete {
					t.Fatalf("member was duplicated or not updated: %+v", a)
				}
				seen[a.ID] = true
			}
		}
	})
}

func mustTaskDir(t *testing.T, id string) string {
	t.Helper()
	dir, err := taskDir(id)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBackgroundTasksJoinTheRunThatStartedThem(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	user := t.TempDir()
	t.Setenv("HOME", user)
	created := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	writeTaskFixture(t, TaskMeta{ID: "t1", Name: "查日志", CLI: "dscc", Engine: "claude", Run: "mine", SessionID: "s1", Workdir: "/repo", Status: "running", Created: created}, "总结 runner.log")
	writeTaskFixture(t, TaskMeta{ID: "t2", Name: "别人的", CLI: "dscc", Engine: "claude", Run: "other", Workdir: "/repo", Status: "running", Created: created}, "x")
	writeLines(t, filepath.Join(mustTaskDir(t, "t1"), "events.jsonl"),
		object{"type": "user", "timestamp": "2026-01-01T00:00:02Z", "message": object{"content": "总结 runner.log"}},
		claudeTool("g", "Grep", object{"pattern": "ERROR"}, 3))
	var members taskMembers
	s := model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	loadTasks(model.Manifest{ID: "mine"}, &s, &members)
	if len(s.Agents) != 2 {
		t.Fatalf("team = %+v", s.Agents)
	}
	a := s.Agents[1]
	if a.ID != TaskMemberID("t1") || a.ParentID != "root" || a.Kind != "task:dscc" || a.Name != "查日志 · dscc" || a.Task != "总结 runner.log" || a.Status != model.Active || a.Activity != "搜 ERROR" {
		t.Fatalf("running task: %+v", a)
	}
	// The runner finishes; with no reply in the transcript its output is the answer.
	finished := created.Add(time.Minute)
	code := 0
	dir := writeTaskFixture(t, TaskMeta{ID: "t1", Name: "查日志", CLI: "dscc", Engine: "claude", Run: "mine", SessionID: "s1", Workdir: "/repo", Status: TaskDone, Created: created, Finished: &finished, ExitCode: &code}, "总结 runner.log")
	if err := os.WriteFile(filepath.Join(dir, "output.md"), []byte("发现 2 处超时"), 0600); err != nil {
		t.Fatal(err)
	}
	s = model.Snapshot{Agents: []model.Agent{{ID: "root"}}}
	loadTasks(model.Manifest{ID: "mine"}, &s, &members)
	if a := s.Agents[1]; a.Status != model.Complete || lastAssistant(a) != "发现 2 处超时" {
		t.Fatalf("completed task: %v %q", a.Status, lastAssistant(a))
	}
}

func TestCodexExecEventsShowStepsChangesAndAnswer(t *testing.T) {
	t.Parallel()
	a := model.Agent{ID: "task:c"}
	for _, e := range []object{
		{"type": "thread.started", "thread_id": "th"},
		{"type": "item.started", "item": object{"type": "command_execution", "command": "bash -lc 'cd /repo && go test ./...'", "status": "in_progress"}},
		{"type": "item.completed", "item": object{"type": "file_change", "status": "completed", "changes": []any{object{"path": "/repo/a.go", "kind": "update"}, object{"path": "/repo/b.go", "kind": "add"}}}},
		{"type": "item.completed", "item": object{"type": "agent_message", "id": "item-msg-1", "text": "已修复"}},
		{"type": "turn.completed", "usage": object{"input_tokens": 1200.0, "cached_input_tokens": 1000.0, "output_tokens": 300.0}},
	} {
		applyCodexExecEvent(&a, e)
	}
	if len(a.Steps) != 2 || a.Steps[0].Text != "跑测试" || a.Steps[1].Text != "改 a.go 等 2 项" {
		t.Fatalf("steps: %+v", a.Steps)
	}
	if len(a.Changes) != 2 || lastAssistant(a) != "已修复" || a.Usage.Context != 1500 {
		t.Fatalf("changes %+v reply %q usage %d", a.Changes, lastAssistant(a), a.Usage.Context)
	}
	if n := len(a.Entries); n == 0 || a.Entries[n-1].NativeID != "item-msg-1" {
		t.Fatalf("answer identity: %+v", a.Entries)
	}
}

func TestLeadExitLeavesBackgroundTasksRunning(t *testing.T) {
	if isolate(t) {
		return
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	home := t.TempDir()
	m := model.Manifest{ID: "exit-tasks", CWD: "/p", RootSessionID: "root", NativeHome: home, Profile: model.Profile{Engine: "claude"}}
	if err := store.Create(m); err != nil {
		t.Fatal(err)
	}
	writeLines(t, filepath.Join(home, "projects", ClaudeProjectPath("/p"), "root.jsonl"), object{"type": "user", "message": object{"content": "go"}})
	writeTaskFixture(t, TaskMeta{ID: "t9", Name: "x", CLI: "dscc", Engine: "claude", Run: m.ID, Workdir: "/p", Status: "running", Created: time.Now()}, "x")
	exited := time.Now()
	code := 0
	if err := store.Write(m.ID, "runtime.json", model.Runtime{Exited: &exited, ExitCode: &code}); err != nil {
		t.Fatal(err)
	}
	s := Load(m)
	if len(s.Agents) != 2 || s.Agents[1].Status != model.Active {
		t.Fatalf("a background task stopped with its lead: %+v", s.Agents)
	}
}

func TestTaskIDsCannotEscapeTheTasksDirectory(t *testing.T) {
	t.Parallel()
	for _, id := range []string{"", ".", "..", "../x", "a/b"} {
		if _, err := taskDir(id); err == nil {
			t.Fatalf("task id %q accepted", id)
		}
	}
}

// A replacement observer cannot recover the dead runner's held group anchor.
func TestStopOrphanWithoutAnchorReportsIncomplete(t *testing.T) {
	if isolate(t) {
		return
	}
	orphan := func(t *testing.T, own bool) (*taskTestProcess, TaskMeta) {
		dir := taskTestEnvironment(t)
		runner := exitedTaskPID(t)
		ready := filepath.Join(dir, "trap-ready")
		cmd := exec.Command("sh", "-c", `trap '' TERM; : > "$1"; while :; do sleep 1; done`, "orphan", ready)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: own}
		cli := startTaskTestProcess(t, cmd)
		awaitTaskCondition(t, func() bool { _, err := os.Stat(ready); return err == nil })
		pid := cli.cmd.Process.Pid
		meta := TaskMeta{ID: "orphan", Status: TaskRunning, PID: pid, ProcessStart: ProcessStart(pid), RunnerPID: runner, Created: time.Now(), StopRequested: true}
		writeTaskFixture(t, meta, "prompt")
		return cli, meta
	}
	alive := func(cli *taskTestProcess) bool {
		select {
		case <-cli.done:
			return false
		default:
			return true
		}
	}
	long := time.Now().Add(-time.Hour)

	cli, meta := orphan(t, true)
	got, err := reconcileTask(meta, &long)
	if !errors.Is(err, errTaskGroupUnverified) || got.ErrorCode != "task_cleanup_failed" || got.StopSignaled != nil || !alive(cli) {
		t.Fatalf("metadata without a held anchor authorized cancellation: %+v %v", got, err)
	}
	// Even a persisted, expired TERM timestamp does not reconstruct a pin.
	if _, err := updateTask(meta.ID, func(cur *TaskMeta) bool {
		past := time.Now().Add(-taskStopGrace - time.Second)
		cur.StopSignaled = &past
		return true
	}); err != nil {
		t.Fatal(err)
	}
	cur, _ := ReadTask(meta.ID)
	if got, err := reconcileTask(cur, &long); !errors.Is(err, errTaskGroupUnverified) || got.StopKilled != nil || !alive(cli) {
		t.Fatalf("orphan metadata authorized KILL: %+v %v", got, err)
	}

	// a pid whose start identity differs is someone else's process
	long = time.Now().Add(-time.Hour)
	cli, meta = orphan(t, true)
	meta.ProcessStart = "not-this-process"
	writeTaskFixture(t, meta, "prompt")
	if got, err := reconcileTask(meta, &long); !errors.Is(err, errTaskGroupUnverified) || got.ErrorCode != "task_cleanup_failed" || got.StopSignaled != nil || !alive(cli) {
		t.Fatalf("signalled a process with another identity: %+v %v", got, err)
	}
	// a record without a start identity cannot be verified: never signalled
	cli, meta = orphan(t, true)
	meta.ProcessStart = ""
	writeTaskFixture(t, meta, "prompt")
	if got, err := reconcileTask(meta, &long); !errors.Is(err, errTaskGroupUnverified) || got.ErrorCode != "task_cleanup_failed" || got.StopSignaled != nil || !alive(cli) {
		t.Fatalf("signalled a process with no recorded identity: %+v %v", got, err)
	}
	// a process that is not the leader of its own group is never signalled
	// through -PID
	cli, meta = orphan(t, false)
	if got, err := reconcileTask(meta, &long); err != nil || got.StopSignaled != nil || !alive(cli) {
		t.Fatalf("signalled a process outside its own group: %+v %v", got, err)
	}
}

// waitTask waits for one task through the production WaitTasks entry.
func waitTask(id string, timeout time.Duration) (TaskMeta, error) {
	tasks, err := WaitTasks([]string{id}, timeout)
	var t TaskMeta
	if len(tasks) > 0 {
		t = tasks[0]
	}
	return t, err
}

func TestMissingCLIErrorIsActionable(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := resolveCommand("definitely-missing-cli"); err == nil ||
		!strings.Contains(err.Error(), "不在 PATH 上") || !strings.Contains(err.Error(), "~/.local/bin") {
		t.Fatalf("missing CLI error = %v", err)
	}
}

func TestListTasksLenientKeepsReadableRecords(t *testing.T) {
	dir := taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "good-task", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskDone}, "p")
	// The list must agree with the latest round and history on a timestamp tie.
	writeTaskFixture(t, TaskMeta{ID: "next", TaskID: "good-task", Prev: "good-task", Workdir: dir, Status: TaskDone}, "p")
	tasksRoot, err := TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(tasksRoot, "broken-task")
	if err := os.MkdirAll(broken, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "meta.json"), []byte(`{"id":`), 0600); err != nil {
		t.Fatal(err)
	}
	tasks, err := ListTasksLenient()
	if err == nil || !strings.Contains(err.Error(), "broken-task") {
		t.Fatalf("broken record error = %v", err)
	}
	if len(tasks) != 2 || tasks[0].ID != "next" || tasks[1].ID != "good-task" {
		t.Fatalf("readable tasks lost or out of round order: %+v", tasks)
	}
}

// A starting task whose runner is not recorded yet is still being created
// (the creator writes the task, then publishes the runner): RefreshTask must
// not take the missing runner for a dead one, however old the record is.
func TestStartingTaskWithoutRunnerWaitsForStartTimeout(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeTaskFixture(t, TaskMeta{ID: "norunner", Name: "norunner", Status: TaskStarting, Created: time.Now().Add(-10 * time.Second)}, "prompt")
	got, err := RefreshTask("norunner")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != TaskStarting {
		t.Fatalf("task without a recorded runner = %s %q, want starting until StartTimeout", got.Status, got.Error)
	}
	if got, err := waitTask("norunner", taskMissingGrace+200*time.Millisecond); !errors.Is(err, ErrWaitTimeout) || got.Status != TaskStarting {
		t.Fatalf("wait mistook an unpublished runner for a lost one: %s %v", got.Status, err)
	}
}

// INT40-TA: a runner keeps working after it records the end (the queue
// drain, here slowed down). Every waiter returns only once that work is done,
// so whoever acts on the result (a lead, a test's cleanup removing the store)
// never races the runner.
func TestWaitReturnsAfterTheRunnerIsDone(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOM_TASK_TEST_RUNNER", "1")
	t.Setenv("TASK_TEST_EXECUTABLE", binary)
	runner := taskTestScript(t, filepath.Join(dir, "runner"), `exec "$TASK_TEST_EXECUTABLE" -test.run='^TestTaskRunnerProcess$' -- "$@"`)
	for _, w := range []struct {
		name string
		wait func(id string) ([]TaskMeta, error)
	}{
		{"wait", func(id string) ([]TaskMeta, error) { return WaitTasks([]string{id}, 10*time.Second) }},
		{"results", func(id string) ([]TaskMeta, error) { return WaitTaskResults([]string{id}, 10*time.Second) }},
		{"any", func(id string) ([]TaskMeta, error) { return WaitAnyTask([]string{id}, 10*time.Second, false) }},
		{"any-process", func(id string) ([]TaskMeta, error) { return WaitAnyTask([]string{id}, 10*time.Second, true) }},
	} {
		marker := filepath.Join(dir, w.name+".drained")
		t.Setenv("LOOM_TASK_TEST_SLOW_DRAIN", marker)
		task, err := StartTaskSpec(TaskSpec{CLI: "DeepSeek CC", Autonomy: AutonomyFull, Name: w.name, Workdir: dir, Prompt: "x"}, runner)
		if err != nil {
			t.Fatal(err)
		}
		got, err := w.wait(task.ID)
		if err != nil || len(got) != 1 || !got[0].Ended() {
			t.Fatalf("%s: %+v %v", w.name, got, err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Errorf("%s returned while the runner was still draining the queue", w.name)
		}
	}
	// wait --any lists with TaskReady: not ready while a runner holds the
	// task, except a running check for a process-only waiter.
	writeTaskFixture(t, TaskMeta{ID: "held", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskDone}, "p")
	lock, err := taskRunnerLock("held")
	if err != nil {
		t.Fatal(err)
	}
	held := mustRead(t, "held")
	checking := held
	checking.Check = &TaskCheck{State: checkRunning}
	if TaskReady(held, false) || TaskReady(held, true) || !TaskReady(checking, true) {
		t.Error("TaskReady while the runner holds the task")
	}
	lock.Close()
	if !TaskReady(held, false) || !TaskReady(held, true) {
		t.Error("TaskReady after the runner let go")
	}
	// A wait follows an automatic continuation; the earlier execution's
	// runner may still be finishing (its last drain) after the continuation
	// ended, and the wait holds for it too.
	done := time.Now()
	writeTaskFixture(t, TaskMeta{ID: "chain-1", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskDone, Created: done, Finished: &done, AutoNext: "chain-2", AutoContinue: 1, SessionID: "chain-native", NativeHome: filepath.Join(dir, ".claude")}, "p")
	writeTaskFixture(t, TaskMeta{ID: "chain-2", TaskID: "chain-1", CLI: "dscc", Engine: "claude", Autonomy: AutonomyFull, Workdir: dir, Status: TaskCancelled, Created: done, Finished: &done, Prev: "chain-1", AutoReason: autoUnreported, Resume: true, SessionID: "chain-native", NativeHome: filepath.Join(dir, ".claude")}, "p")
	first, err := taskRunnerLock("chain-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WaitTasks([]string{"chain-1"}, 300*time.Millisecond); err != ErrWaitTimeout {
		t.Errorf("wait returned while the first runner of the chain still ran: %v", err)
	}
	first.Close()
	if got, err := WaitTasks([]string{"chain-1"}, time.Second); err != nil || got[0].ID != "chain-2" {
		t.Errorf("after the first runner let go: %+v %v", got, err)
	}
}

// B20: An orphaned task stuck in task_cleanup_failed must still protect its
// own checkout and session, without bricking unrelated StartTaskSpec,
// DrainQueue, or checkTaskSessionBusy calls host-wide. Genuine read/store
// failures must still fail closed.
func TestTaskStartNotBlockedByUnrelatedCleanupFailedOrphan(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	taskTestScript(t, filepath.Join(dir, "dscc"), "cat >/dev/null\nexit 0")

	orphanDir := t.TempDir()
	otherDir := t.TempDir()
	home := filepath.Join(dir, ".claude")

	// Live orphan PGID leader whose runner died while StopRequested is true ->
	// RefreshTask triggers cleanupOrphanTaskContext -> errTaskGroupUnverified
	// and persists ErrorCode="task_cleanup_failed" while remaining !Ended().
	ready := filepath.Join(dir, "orphan-ready")
	cmd := exec.Command("sh", "-c", `trap '' TERM; : > "$1"; while :; do sleep 1; done`, "orphan", ready)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cli := startTaskTestProcess(t, cmd)
	awaitTaskCondition(t, func() bool { _, err := os.Stat(ready); return err == nil })

	pid := cli.cmd.Process.Pid
	orphanMeta := TaskMeta{
		ID: "orphan-stuck", ProtocolVersion: TaskProtocolVersion,
		CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC", Autonomy: AutonomyFull,
		Workdir: orphanDir, WriteRoot: orphanDir, NativeHome: home,
		SessionID: "sess-orphan", Status: TaskRunning, StopRequested: true,
		PID: pid, ProcessStart: ProcessStart(pid), RunnerPID: exitedTaskPID(t),
		Created: time.Now().Add(-time.Minute),
	}
	writeTaskFixture(t, orphanMeta, "orphan prompt")

	// 1. Unrelated StartTaskSpec in another checkout/session must succeed.
	unrelated, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyFull, Name: "unrelated", Workdir: otherDir, Prompt: "work",
	}, "/bin/true")
	if err != nil {
		t.Fatalf("unrelated StartTaskSpec blocked by task_cleanup_failed orphan: %v", err)
	}
	gotOrphan, err := ReadTask("orphan-stuck")
	if err != nil || gotOrphan.Ended() || gotOrphan.ErrorCode != "task_cleanup_failed" {
		t.Fatalf("orphan should remain non-ended task_cleanup_failed: %+v %v", gotOrphan, err)
	}

	// 2. Conflicting StartTaskSpec in the orphan's own checkout must still be refused.
	if _, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyFull, Name: "conflict-checkout", Workdir: orphanDir, Prompt: "work",
	}, "/bin/true"); err == nil {
		t.Fatal("StartTaskSpec in orphan's own checkout was unexpectedly allowed")
	}

	// 3. checkTaskSessionBusy must still refuse the orphan's own session, while
	// an orphan with empty SessionID must not block unrelated sessions.
	if err := checkTaskSessionBusy(context.Background(), "claude", home, "sess-orphan", false); !errors.Is(err, ErrTaskSessionBusy) {
		t.Fatalf("orphan session check = %v, want ErrTaskSessionBusy", err)
	}
	if _, err := updateTask("orphan-stuck", func(m *TaskMeta) bool { m.SessionID = ""; return true }); err != nil {
		t.Fatal(err)
	}
	if err := checkTaskSessionBusy(context.Background(), "claude", home, "sess-unrelated", false); err != nil {
		t.Fatalf("unrelated session blocked by empty-session task_cleanup_failed orphan: %v", err)
	}

	// 4. DrainQueue with a dependent queued on orphan-stuck must keep the
	// dependent in QueueAfter without failing unrelated queued tasks.
	if _, err := updateTask(unrelated.ID, func(m *TaskMeta) bool {
		done := time.Now().UTC()
		m.Status, m.Finished = TaskDone, &done
		return true
	}); err != nil {
		t.Fatal(err)
	}
	dep, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyReadonly, Name: "dep", Workdir: t.TempDir(), Prompt: "after orphan",
		After: []string{"orphan-stuck"},
	}, "/bin/true")
	if err != nil || dep.Status != TaskQueued || dep.QueueReason != QueueAfter {
		t.Fatalf("dependent queued behind orphan: %+v %v", dep, err)
	}
	writeTaskFixture(t, TaskMeta{
		ID: "queued-other", CLI: "dscc", Engine: "claude", Profile: "DeepSeek CC",
		Autonomy: AutonomyReadonly, Workdir: t.TempDir(), Status: TaskQueued,
		Created: time.Now(), Executable: "/bin/true",
	}, "other")
	if err := DrainQueue(); err != nil {
		t.Fatalf("DrainQueue failed due to task_cleanup_failed prerequisite: %v", err)
	}
	if got := mustRead(t, dep.ID); got.Status != TaskQueued || got.QueueReason != QueueAfter {
		t.Fatalf("dependent should stay QueueAfter: %+v", got)
	}
	if got := mustRead(t, "queued-other"); got.Status == TaskQueued {
		t.Fatalf("unrelated queued task was not drained: %+v", got)
	}

	// 5. Genuine unreadable/corrupt meta.json must still fail StartTaskSpec closed.
	writeTaskFixture(t, TaskMeta{ID: "corrupt-live", Status: TaskRunning, Created: time.Now(), Workdir: t.TempDir()}, "p")
	corruptPath, err := TaskFile("corrupt-live", "meta.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(corruptPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := StartTaskSpec(TaskSpec{
		CLI: "dscc", Autonomy: AutonomyReadonly, Name: "after-corrupt", Workdir: t.TempDir(), Prompt: "work",
	}, "/bin/true"); err == nil {
		t.Fatal("corrupt task record did not fail StartTaskSpec closed")
	}
}
