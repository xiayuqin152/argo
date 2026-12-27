package providers

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Uses the existing package-private fixture and production store/scheduler.
// Native model CLIs and systemd are never called. The only spawned fake logs
// its _run arguments and exits; the production caller reaps it.
func lifecycleAuditFixture(t *testing.T) (TaskMeta, string) {
	t.Helper()
	dir := taskTestEnvironment(t)
	priorScope := scopeProbe
	scopeProbe = func() string { return "offline lifecycle fixture" }
	t.Cleanup(func() { scopeProbe = priorScope })
	launches := filepath.Join(dir, "fake-runner-launches")
	t.Setenv("LIFECYCLE_AUDIT_LAUNCHES", launches)
	taskTestScript(t, filepath.Join(dir, "codex"), "exit 0")
	runner := taskTestScript(t, filepath.Join(dir, "fake-runner"),
		`printf '%s\n' "$*" >> "$LIFECYCLE_AUDIT_LAUNCHES"`+"\nexit 0")
	// Stand in for an already-present queue waker. DrainQueue itself still
	// executes; this prevents any timer process or real task from being run.
	lock, ok, err := tryQueueFile(".drain.lock")
	if err != nil || !ok {
		t.Fatalf("private drain lock: %v %v", ok, err)
	}
	t.Cleanup(func() { lock.Close() })
	at := time.Now().UTC()
	parent := TaskMeta{ID: "audit-parent", TaskID: "audit-parent", Name: "synthetic",
		CLI: "codex", Engine: "codex", Profile: "Codex", Autonomy: AutonomyFull,
		Workdir: dir, NativeHome: filepath.Join(dir, ".codex"), HomeSource: "native-default",
		SessionID: "audit-native-session", Executable: runner,
		Status: TaskFailed, Created: at.Add(-time.Minute), Finished: &at,
		Gateway: true, Error: "API Error: 503 Service Unavailable (synthetic)",
		AutoContinue: 1, AutoLimit: 1, AutoPending: true}
	writeTaskFixture(t, parent, "synthetic task; no user content")
	parent, err = ReadTask(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	return parent, launches
}

func TestLifecycleAuditStopBeforeCreation(t *testing.T) {
	parent, launches := lifecycleAuditFixture(t)
	if err := StopTask(parent.ID); err != nil {
		t.Fatal(err)
	}
	autoContinueTask(parent.ID)
	tasks, err := ListTasks()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("tasks=%v err=%v", tasks, err)
	}
	if _, err := os.Stat(launches); !os.IsNotExist(err) {
		t.Fatalf("unexpected fake spawn: %v", err)
	}
	t.Log("control: stop before autoContinueTask leaves one execution and no spawn")
}

func TestLifecycleAuditStopAfterLink(t *testing.T) {
	parent, launches := lifecycleAuditFixture(t)
	autoContinueTask(parent.ID)
	parent, err := ReadTask(parent.ID)
	if err != nil || parent.AutoNext == "" {
		t.Fatalf("normal handoff: %+v %v", parent, err)
	}
	if err := StopTask(parent.ID); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	next, err := ReadTask(parent.AutoNext)
	if err != nil || next.Status != TaskCancelled {
		t.Fatalf("linked stop: %+v %v", next, err)
	}
	if _, err := os.Stat(launches); !os.IsNotExist(err) {
		t.Fatalf("unexpected fake spawn: %v", err)
	}
	t.Log("control: normal AutoNext publication lets old-execution stop cancel successor")
}

func TestLifecycleAuditStopAcrossInterruptedHandoff(t *testing.T) {
	parent, launches := lifecycleAuditFixture(t)
	// Execute the real first half of autoContinueTask, then model the runner
	// exiting before its following updateTask(parent) can publish AutoNext.
	// No records are fabricated or edited to create the publication gap.
	next, err := startAutoContinue(parent, autoGateway)
	if err != nil {
		t.Fatal(err)
	}
	parent, err = ReadTask(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if parent.AutoNext != "" || !parent.AutoPending || next.Prev != parent.ID || next.AutoReason != autoGateway || next.Status != TaskQueued {
		t.Fatalf("not at the real handoff boundary: parent=%+v next=%+v", parent, next)
	}
	pending, autoErr := AutoState(parent)
	if !pending || autoErr != "" {
		t.Fatalf("persisted successor must remain pending after creator exit: %v %q", pending, autoErr)
	}
	if waited, err := followAutoContinue(parent.ID); err != nil || waited.ID != next.ID || TaskReady(waited, false) {
		t.Fatalf("wait must follow the persisted queued successor: %+v %v", waited, err)
	}
	if err := StopTask(parent.ID); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	parent, err = ReadTask(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	next, err = ReadTask(next.ID)
	if err != nil {
		t.Fatal(err)
	}
	waited, err := followAutoContinue(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("after old stop: auto_next=%q auto_error=%q successor_status=%s successor_stop=%v wait_id=%s wait_ready=%v",
		parent.AutoNext, parent.AutoError, next.Status, next.StopRequested, waited.ID, TaskReady(waited, false))
	if next.Status != TaskCancelled || !next.StopRequested || waited.ID != next.ID || !TaskReady(waited, false) || parent.AutoError != autoCancelled {
		t.Fatalf("stop must cancel and wait must settle on the exact successor: parent=%+v next=%+v waited=%+v", parent, next, waited)
	}
	// Advance only this private synthetic backoff; all admission/claim/spawn
	// methods below remain production. There is no wall-clock sleep or model.
	_, err = updateTask(next.ID, func(cur *TaskMeta) bool {
		past := time.Now().Add(-time.Second)
		cur.NotBefore = &past
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	next, err = ReadTask(next.ID)
	if err != nil {
		t.Fatal(err)
	}
	if next.Status == TaskStarting {
		awaitTaskCondition(t, func() bool { _, err := os.Stat(launches); return err == nil })
		awaitTaskCondition(t, func() bool { return !taskRunnerAlive(next) })
	}
	b, err := os.ReadFile(launches)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	t.Logf("after private backoff: successor_status=%s fake_dispatch=%q", next.Status, strings.TrimSpace(string(b)))
	if strings.Contains(string(b), "task _run "+next.ID) {
		t.Fatalf("stopping the original execution must prevent automatic successor dispatch after runner exit; successor was dispatched")
	}
}

func TestAutoHandoffStopWinsCreationRace(t *testing.T) {
	parent, launches := lifecycleAuditFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	scopeProbe = func() string {
		close(entered)
		<-release
		return "offline lifecycle fixture"
	}
	done := make(chan error, 1)
	go func() { _, err := startAutoContinue(parent, autoGateway); done <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("creator never reached the pre-queue boundary")
	}
	// The creator already captured the eligible parent; stop must win the
	// recheck inside the queue lock, not just autoContinueTask's first read.
	if err := StopTask(parent.ID); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a stale creation snapshot ignored the stop under the queue lock")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop/creation deadlocked")
	}
	tasks, err := ListTasks()
	if err != nil || len(tasks) != 1 {
		t.Fatalf("cancelled creation persisted a successor: %+v %v", tasks, err)
	}
	if _, err := os.Stat(launches); !os.IsNotExist(err) {
		t.Fatalf("cancelled creation dispatched a runner: %v", err)
	}
}

func TestAutoHandoffManualSendIsNotFollowedOrStopped(t *testing.T) {
	parent, launches := lifecycleAuditFixture(t)
	// The slot holder below intentionally owns this test process; keep its
	// caller capability and the manually continued task equally readonly.
	var err error
	parent, err = updateTask(parent.ID, func(cur *TaskMeta) bool { cur.Autonomy = AutonomyReadonly; return true })
	if err != nil {
		t.Fatal(err)
	}
	writeTaskConfig(t, `{"tasks":{"limit":1}}`)
	writeTaskFixture(t, TaskMeta{ID: "slot-holder", Status: TaskRunning, CLI: "codex", Engine: "codex", Autonomy: AutonomyReadonly, Workdir: t.TempDir(),
		RunnerPID: os.Getpid(), RunnerStart: ProcessStart(os.Getpid()), Created: time.Now()}, "synthetic slot holder")
	manual, err := SendTask(parent.ID, "explicit manual continuation", parent.Executable)
	if err != nil || manual.Status != TaskQueued || manual.AutoReason != "" || manual.Prev != parent.ID {
		t.Fatalf("manual send fixture: %+v %v", manual, err)
	}
	// Even a misleading index cannot turn an ordinary send into an automatic
	// child. Prev and AutoReason, with identity, decide the relationship.
	if _, err := updateTask(parent.ID, func(cur *TaskMeta) bool { cur.AutoNext = manual.ID; return true }); err != nil {
		t.Fatal(err)
	}
	if got, err := followAutoContinue(parent.ID); err != nil || got.ID != parent.ID {
		t.Fatalf("wait followed a manual send: %+v %v", got, err)
	}
	if err := StopTask(parent.ID); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	manual, err = ReadTask(manual.ID)
	if err != nil || manual.StopRequested || manual.Status != TaskQueued {
		t.Fatalf("stop crossed into a manual send: %+v %v", manual, err)
	}
	if _, err := os.Stat(launches); !os.IsNotExist(err) {
		t.Fatalf("held manual send was unexpectedly dispatched: %v", err)
	}
}

func TestAutoHandoffIdentityBoundary(t *testing.T) {
	for _, field := range []string{"run", "workdir"} {
		t.Run(field, func(t *testing.T) {
			parent, _ := lifecycleAuditFixture(t)
			next, err := startAutoContinue(parent, autoGateway)
			if err != nil {
				t.Fatal(err)
			}
			otherDir := t.TempDir()
			if _, err := updateTask(next.ID, func(cur *TaskMeta) bool {
				if field == "run" {
					cur.Run = "another-run"
				} else {
					cur.Workdir = otherDir
				}
				return true
			}); err != nil {
				t.Fatal(err)
			}
			for _, index := range []string{"", next.ID} {
				if _, err := updateTask(parent.ID, func(cur *TaskMeta) bool { cur.AutoNext = index; return true }); err != nil {
					t.Fatal(err)
				}
				if got, err := followAutoContinue(parent.ID); err != nil || got.ID != parent.ID {
					t.Fatalf("follow crossed %s boundary (index %q): %+v %v", field, index, got, err)
				}
			}
			if err := StopTask(parent.ID); err != nil {
				t.Fatal(err)
			}
			if next, err = ReadTask(next.ID); err != nil || next.StopRequested || next.Status != TaskQueued {
				t.Fatalf("stop crossed %s boundary: %+v %v", field, next, err)
			}
		})
	}
}

func TestAutoHandoffQueueHonorsParentCancellation(t *testing.T) {
	parent, launches := lifecycleAuditFixture(t)
	next, err := startAutoContinue(parent, autoGateway)
	if err != nil {
		t.Fatal(err)
	}
	// Model a stop writer exiting after its parent update, before its child
	// update. The already-persisted cancellation must fence dispatch too.
	if _, err := updateTask(parent.ID, func(cur *TaskMeta) bool {
		cur.AutoPending, cur.AutoError = false, autoCancelled
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := updateTask(next.ID, func(cur *TaskMeta) bool {
		past := time.Now().Add(-time.Second)
		cur.NotBefore = &past
		return true
	}); err != nil {
		t.Fatal(err)
	}
	if err := DrainQueue(); err != nil {
		t.Fatal(err)
	}
	if next, err = ReadTask(next.ID); err != nil || next.Status != TaskCancelled || !next.StopRequested {
		t.Fatalf("queue ignored the exact parent's cancellation: %+v %v", next, err)
	}
	if _, err := os.Stat(launches); !os.IsNotExist(err) {
		t.Fatalf("cancelled parent dispatched a runner: %v", err)
	}
}

func TestAutoHandoffQueueBeforeMetadataLock(t *testing.T) {
	parent, _ := lifecycleAuditFixture(t)
	release, err := lockQueue()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stopped := make(chan error, 1)
	go func() { stopped <- StopTask(parent.ID) }()
	updated := make(chan error, 1)
	go func() {
		_, err := updateTask(parent.ID, func(*TaskMeta) bool { return false })
		updated <- err
	}()
	select {
	case err := <-updated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop held metadata while waiting for the queue lock")
	}
	release()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("stop did not complete after queue release")
	}
}

// StopTask's caller dies after the first durable cancellation while the next
// execution's metadata lock prevents recursion. Kill and Wait only this helper;
// its exit also releases the production queue flock before DrainQueue runs.
func interruptAutoChainStop(t *testing.T, root, next TaskMeta) {
	t.Helper()
	path, err := TaskFile(next.ID, "lock")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAutoHandoffQueueAncestorCancellation$", "-test.timeout=10s")
	cmd.Env = append(os.Environ(), "LOOM_TASK_TEST_RUNNER=1", "ARGO_HANDOFF_STOP_PARENT="+root.ID)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	awaitTaskCondition(t, func() bool {
		cur, err := ReadTask(root.ID)
		return err == nil && cur.AutoError == autoCancelled && !cur.AutoPending
	})
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("stop helper exited before interruption: %v; output=%s", err, output.String())
	}
	err = cmd.Wait()
	waited = true
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("stop helper was not interrupted: %v; output=%s", err, output.String())
	}
	if err := syscall.Kill(cmd.Process.Pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("stop helper was not reaped: %v", err)
	}
	cur, err := ReadTask(next.ID)
	if err != nil || cur.StopRequested || cur.AutoError == autoCancelled {
		t.Fatalf("stop advanced past the intended durable boundary: %+v %v", cur, err)
	}
	t.Log("stop caller killed and reaped after root cancellation; next execution unchanged")
}

func TestAutoHandoffQueueAncestorCancellation(t *testing.T) {
	if id := os.Getenv("ARGO_HANDOFF_STOP_PARENT"); id != "" {
		if err := StopTask(id); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, tc := range []struct {
		name     string
		hops     int
		boundary string
		stop     bool
	}{
		{"two_hops", 2, "", true},
		{"five_hops", maxAutoContinue, "", true},
		{"manual_boundary", 3, "manual", true},
		{"run_boundary", 3, "run", true},
		{"session_boundary", 3, "session", true},
		{"team_boundary", 3, "team", true},
		{"workdir_boundary", 3, "workdir", true},
		{"uncancelled_chain", 2, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, launches := lifecycleAuditFixture(t)
			root, err := updateTask(root.ID, func(cur *TaskMeta) bool {
				cur.AutoLimit, cur.AutoContinue = tc.hops, tc.hops
				return true
			})
			if err != nil {
				t.Fatal(err)
			}
			chain := []TaskMeta{root}
			for hop := 1; hop <= tc.hops; hop++ {
				next, err := startAutoContinue(chain[hop-1], autoGateway)
				if err != nil {
					t.Fatal(err)
				}
				if next.Status != TaskQueued {
					t.Fatalf("automatic backoff did not queue: %+v", next)
				}
				if hop < tc.hops {
					// Finish only the synthetic intermediate round; successor
					// admission and every persisted Prev use production creation.
					next, err = updateTask(next.ID, func(cur *TaskMeta) bool {
						now := time.Now().UTC()
						cur.Status, cur.Finished = TaskFailed, &now
						cur.Gateway, cur.AutoPending = true, true
						cur.NotBefore = nil
						return true
					})
					if err != nil {
						t.Fatal(err)
					}
				}
				chain = append(chain, next)
			}
			// Place the boundary between B and C; the segment below C keeps
			// one identity, so the queued leaf must still be dispatched there.
			otherDir := t.TempDir()
			for i := 2; i < len(chain) && tc.boundary != ""; i++ {
				if _, err := updateTask(chain[i].ID, func(cur *TaskMeta) bool {
					switch tc.boundary {
					case "manual":
						if i == 2 {
							cur.AutoReason = ""
						}
					case "run":
						cur.Run = "other-run"
					case "session":
						cur.SessionID = "other-session"
					case "team":
						cur.Team = "other-team"
					case "workdir":
						cur.Workdir = otherDir
					}
					return true
				}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.stop {
				interruptAutoChainStop(t, root, chain[1])
			}
			leaf := chain[len(chain)-1]
			// This runs even on the original candidate's failing assertion.
			// The real spawn path owns Wait; require its fake runner to be reaped.
			t.Cleanup(func() {
				cur, err := ReadTask(leaf.ID)
				if err != nil {
					t.Error(err)
					return
				}
				if cur.RunnerPID > 0 {
					awaitTaskCondition(t, func() bool { return errors.Is(syscall.Kill(cur.RunnerPID, 0), syscall.ESRCH) })
					t.Log("dispatched fake runner reaped")
				}
			})
			if _, err := updateTask(leaf.ID, func(cur *TaskMeta) bool {
				past := time.Now().Add(-time.Second)
				cur.NotBefore = &past
				return true
			}); err != nil {
				t.Fatal(err)
			}
			if err := DrainQueue(); err != nil {
				t.Fatal(err)
			}
			leaf, err = ReadTask(leaf.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantCancelled := tc.stop && tc.boundary == ""
			if wantCancelled {
				if leaf.Status != TaskCancelled || !leaf.StopRequested {
					t.Fatalf("persisted ancestor cancellation did not fence dispatch: %+v", leaf)
				}
				if _, err := os.Stat(launches); !os.IsNotExist(err) {
					t.Fatalf("cancelled automatic chain dispatched: %v", err)
				}
			} else {
				if leaf.Status != TaskStarting || leaf.StopRequested || leaf.RunnerPID == 0 {
					t.Fatalf("queue crossed an identity/manual boundary or held an uncancelled chain: %+v", leaf)
				}
				awaitTaskCondition(t, func() bool {
					b, _ := os.ReadFile(launches)
					return strings.Contains(string(b), "task _run "+leaf.ID)
				})
			}
			t.Logf("hops=%d boundary=%q cancelled=%v status=%s", tc.hops, tc.boundary, wantCancelled, leaf.Status)
		})
	}
}
