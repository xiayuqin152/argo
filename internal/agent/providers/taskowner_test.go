package providers

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

// These actors run only inside TestMain's existing private resource owner.
// The outer test owns both coordinator and owner, including their sole Wait.
// Transferring the writer makes actual coordinator death produce kernel EOF
// while keeping an explicit parent for the owner on Darwin (no subreaper).
func taskOwnerTestActor(args []string) int {
	fail := func(err error) int { fmt.Fprintln(os.Stderr, err); return 2 }
	if len(args) == 0 {
		return fail(errors.New("missing private actor"))
	}
	if args[0] == "coordinator" {
		var data [1]byte
		oob := make([]byte, syscall.CmsgSpace(4))
		_, n, _, _, err := syscall.Recvmsg(3, data[:], oob, 0)
		if err != nil {
			return fail(err)
		}
		messages, err := syscall.ParseSocketControlMessage(oob[:n])
		if err != nil || len(messages) != 1 {
			return fail(fmt.Errorf("control transfer: %v", err))
		}
		fds, err := syscall.ParseUnixRights(&messages[0])
		if err != nil || len(fds) != 1 {
			return fail(fmt.Errorf("control descriptor: %v", err))
		}
		control := os.NewFile(uintptr(fds[0]), "private-coordinator-control")
		defer control.Close()
		socket := os.NewFile(3, "private-transfer")
		defer socket.Close()
		if _, err := socket.Write([]byte{'r'}); err != nil {
			return fail(err)
		}
		// Parent closes this socket on the normal path; a killed coordinator
		// drops the control writer without executing any test cleanup code.
		_, err = socket.Read(data[:])
		if err != nil && !errors.Is(err, io.EOF) {
			return fail(err)
		}
		return 0
	}
	if args[0] != "worker" || len(args) != 3 {
		return fail(errors.New("invalid private worker"))
	}
	dir, mode := args[1], args[2]
	var control []syscall.Stat_t
	for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		b, err := os.ReadFile(filepath.Join(dir, "control.json"))
		if err == nil {
			if err := json.Unmarshal(b, &control); err != nil {
				return fail(err)
			}
			break
		}
		if time.Now().After(deadline) {
			return fail(errors.New("private control identity not provided"))
		}
	}
	// Only inspect this helper's own descriptors, never the machine's processes.
	for fd := 3; fd < 128; fd++ {
		var stat syscall.Stat_t
		if syscall.Fstat(fd, &stat) == nil {
			for _, private := range control {
				if stat.Dev == private.Dev && stat.Ino == private.Ino {
					return fail(fmt.Errorf("runner control/lock FD leaked to workload: %d", fd))
				}
			}
		}
	}
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	defer signal.Stop(term)
	identity, ok := procid.Stat(os.Getpid())
	if !ok || identity.Start == "" {
		return fail(errors.New("private worker identity unavailable"))
	}
	b, _ := json.Marshal(identity)
	if err := os.WriteFile(filepath.Join(dir, "ready.json"), b, 0600); err != nil {
		return fail(err)
	}
	deadline := time.NewTimer(25 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-term:
			if err := os.WriteFile(filepath.Join(dir, "term"), nil, 0600); err != nil {
				return fail(err)
			}
			if mode != "ignore_term" {
				return 0
			}
		case <-tick.C:
			if _, err := os.Stat(filepath.Join(dir, "finish")); err == nil {
				fmt.Println(`{"type":"result","is_error":false,"result":"private fixture complete"}`)
				return 0
			}
		case <-deadline.C:
			return fail(errors.New("private worker hard deadline"))
		}
	}
}

func TestTaskProcessOwner(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"normal", "explicit_stop", "runner_killed", "runner_killed_during_anchor", "stop_then_runner_killed"} {
		t.Run(mode, func(t *testing.T) { testTaskProcessOwner(t, mode) })
	}
}

func testTaskProcessOwner(t *testing.T, mode string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("native group anchor requires Linux or Darwin")
	}
	dir := taskTestEnvironment(t)
	if mode == "runner_killed_during_anchor" {
		t.Setenv("LOOM_TEST_OWNER_ANCHOR_WAIT", dir)
		defer os.WriteFile(filepath.Join(dir, "anchor-release"), nil, 0600)
	}
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sockets, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range sockets {
		syscall.CloseOnExec(fd)
	}
	parent, child := os.NewFile(uintptr(sockets[0]), "transfer-parent"), os.NewFile(uintptr(sockets[1]), "transfer-child")
	defer parent.Close()
	defer child.Close()
	coordinator := exec.Command(binary, "_test-task-owner-actor", "coordinator")
	coordinator.ExtraFiles = []*os.File{child}
	coordinator.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	coordinator.Stdout, coordinator.Stderr = os.Stdout, os.Stderr
	if err := coordinator.Start(); err != nil {
		t.Fatal(err)
	}
	child.Close()
	coordinatorID, ok := procid.Stat(coordinator.Process.Pid)
	coordinatorWaited := false
	defer func() {
		parent.Close()
		if !coordinatorWaited {
			_ = coordinator.Process.Kill() // direct child, no concurrent Wait
			_ = coordinator.Wait()
		}
	}()
	if !ok || coordinatorID.Start == "" {
		t.Fatal("private coordinator identity missing")
	}
	workerMode := "term"
	if mode == "stop_then_runner_killed" {
		workerMode = "ignore_term"
	}
	taskTestScript(t, filepath.Join(dir, "dscc"), fmt.Sprintf("exec %q _test-task-owner-actor worker %q %s", binary, dir, workerMode))
	meta := TaskMeta{ID: "owner", CLI: "dscc", Engine: "claude", Workdir: dir, Status: TaskStarting,
		Created: time.Now(), RunnerPID: coordinatorID.PID, RunnerStart: coordinatorID.Start}
	writeTaskFixture(t, meta, "private owner lifecycle")
	meta, _ = ReadTask(meta.ID)
	lock, err := taskRunnerLock(meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	var lockStat syscall.Stat_t
	if err := syscall.Fstat(int(lock.Fd()), &lockStat); err != nil {
		t.Fatal(err)
	}
	owner, control, err := startTaskProcessOwner(meta, lock)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	lock.Close() // only the owner's inherited open-file description holds it
	ownerID, ok := procid.Stat(owner.Process.Pid)
	ownerDone := make(chan error, 1)
	go func() { ownerDone <- owner.Wait() }()
	ownerWaited := false
	defer func() {
		if !ownerWaited {
			// Close every writer and allow the real owner to finish/reap.
			control.Close()
			parent.Close()
			_ = StopTask(meta.ID)
			select {
			case err := <-ownerDone:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(28 * time.Second):
				_ = owner.Process.Kill()
				t.Error("owner hard deadline; cleanup incomplete")
				<-ownerDone
			}
		}
	}()
	if !ok || ownerID.Start == "" || ownerID.PGID == coordinatorID.PGID {
		t.Fatal("owner is not in a separate failure domain")
	}
	var pipe syscall.Stat_t
	if err := syscall.Fstat(int(control.Fd()), &pipe); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal([]syscall.Stat_t{pipe, lockStat})
	if err := os.WriteFile(filepath.Join(dir, "control.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Sendmsg(int(parent.Fd()), []byte{'c'}, syscall.UnixRights(int(control.Fd())), nil, 0); err != nil {
		t.Fatal(err)
	}
	if ack, err := bufio.NewReader(parent).ReadByte(); err != nil || ack != 'r' {
		t.Fatalf("coordinator did not acquire writer: %q %v", ack, err)
	}
	control.Close() // coordinator is now the only writer
	var worker procid.Info
	awaitTaskCondition(t, func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "ready.json"))
		return err == nil && json.Unmarshal(b, &worker) == nil
	})
	if worker.Start == "" || worker.PGID != worker.PID || worker.PID == ownerID.PID {
		t.Fatalf("worker identity invalid: %+v", worker)
	}
	if mode == "runner_killed_during_anchor" {
		awaitTaskCondition(t, func() bool { _, err := os.Stat(filepath.Join(dir, "anchor-ready")); return err == nil })
	}
	var firstTerm *time.Time
	if mode == "explicit_stop" || mode == "stop_then_runner_killed" {
		if err := StopTask(meta.ID); err != nil {
			t.Fatal(err)
		}
		if mode == "stop_then_runner_killed" {
			awaitTaskCondition(t, func() bool {
				current, _ := ReadTask(meta.ID)
				firstTerm = current.StopSignaled
				_, err := os.Stat(filepath.Join(dir, "term"))
				return firstTerm != nil && err == nil
			})
		}
	}
	if strings.Contains(mode, "runner_killed") {
		if err := signalTaskTestProcess(coordinator.Process, coordinatorID); err != nil {
			t.Fatal(err)
		}
		if err := coordinator.Wait(); err == nil {
			t.Fatal("private coordinator did not die")
		}
		coordinatorWaited = true
		if mode == "runner_killed_during_anchor" {
			if err := os.WriteFile(filepath.Join(dir, "anchor-release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if mode == "stop_then_runner_killed" {
			if err := RunTask(meta.ID); err == nil {
				t.Fatal("unassigned caller accepted after coordinator loss")
			}
			if lock, err := taskRunnerLock(meta.ID); err == nil || !strings.Contains(err.Error(), "runner_busy") {
				if lock != nil {
					lock.Close()
				}
				t.Fatalf("second runner ignored active owner: %v", err)
			}
			if err := StopTask(meta.ID); err != nil {
				t.Fatal(err)
			}
		}
	} else if mode == "normal" {
		if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-ownerDone:
		ownerWaited = true
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("owner did not complete CLI/anchor Wait after coordinator loss")
	}
	if !coordinatorWaited {
		parent.Close()
		if err := coordinator.Wait(); err != nil {
			t.Fatal(err)
		}
		coordinatorWaited = true
	}
	got, err := ReadTask(meta.ID)
	want := TaskCancelled
	if mode == "normal" {
		want = TaskDone
	} else if strings.HasPrefix(mode, "runner_killed") {
		want = TaskCrashed
		if got.ErrorCode != "runner_lost" {
			t.Fatalf("lost runner cause not recorded: %+v", got)
		}
	}
	if err != nil || got.Status != want || got.Finished == nil || got.ExitCode == nil || got.RunnerPID != coordinatorID.PID ||
		got.ProcessOwnerPID != ownerID.PID || got.ProcessOwnerStart != ownerID.Start || got.ProcessStart != worker.Start {
		t.Fatalf("owner result: %+v %v", got, err)
	}
	if mode == "normal" && got.StopSignaled != nil || mode != "normal" && got.StopSignaled == nil {
		t.Fatalf("unexpected TERM receipt: %+v", got)
	}
	if firstTerm != nil {
		if !got.StopSignaled.Equal(*firstTerm) || got.StopKilled == nil || got.StopKilled.Sub(*firstTerm) < taskStopGrace || got.StopKilled.Sub(*firstTerm) > taskStopGrace+2*time.Second {
			t.Fatalf("EOF/reentry reset the grace clock: first=%v got=%+v", firstTerm, got)
		}
		t.Logf("TERM_to_KILL=%s original_TERM_preserved=true", got.StopKilled.Sub(*firstTerm))
	} else if got.StopKilled != nil {
		t.Fatal("KILL used on the fast cancellation path")
	}
	if ProcessStart(worker.PID) == worker.Start || taskCleanupGroupAlive(worker.PID) || taskProcessOwnerAlive(got) {
		t.Fatal("private worker/group/owner remains after sole Wait")
	}
	t.Logf("coordinator=%d/%s owner=%d/%s worker=%d/%s coordinator_waited=true owner_waited=true worker_reaped=true group_absent=true control_and_lock_fds_in_workload=false status=%s",
		coordinatorID.PID, coordinatorID.Start, ownerID.PID, ownerID.Start, worker.PID, worker.Start, got.Status)
}

func TestTaskProcessOwnerRejectsUnhandedLaunch(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, mode := range []string{"EOF_before_start", "changed_identity"} {
		t.Run(mode, func(t *testing.T) {
			dir := taskTestEnvironment(t)
			taskTestScript(t, filepath.Join(dir, "dscc"), "printf started > started")
			meta := TaskMeta{ID: "unhanded", CLI: "dscc", Engine: "claude", Workdir: dir, Status: TaskStarting, Created: time.Now()}
			writeTaskFixture(t, meta, "must never launch")
			read, control, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer read.Close()
			defer control.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			binary, _ := os.Executable()
			lock, err := taskRunnerLock(meta.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			owner := exec.CommandContext(ctx, binary, taskProcessOwnerArg, meta.ID)
			owner.ExtraFiles = []*os.File{read, lock}
			var output strings.Builder
			owner.Stdout, owner.Stderr = &output, &output
			if err := owner.Start(); err != nil {
				t.Fatal(err)
			}
			read.Close()
			if mode == "changed_identity" {
				_, err := updateTask(meta.ID, func(cur *TaskMeta) bool {
					cur.ProcessOwnerPID, cur.ProcessOwnerStart = owner.Process.Pid, "replacement"
					return true
				})
				if err != nil {
					control.Close()
					_ = owner.Wait()
					t.Fatal(err)
				}
				_, _ = control.Write([]byte{'s'})
			}
			control.Close()
			err = owner.Wait()
			if err == nil || ctx.Err() != nil {
				t.Fatalf("owner did not refuse launch: %v %s", err, output.String())
			}
			got, _ := ReadTask(meta.ID)
			_, startedErr := os.Stat(filepath.Join(dir, "started"))
			if got.PID != 0 || !os.IsNotExist(startedErr) {
				t.Fatalf("unhanded owner launched a CLI: %+v", got)
			}
			t.Logf("owner_waited=true CLI_started=false reason=%s", strings.TrimSpace(output.String()))
		})
	}
}

func TestTaskProcessOwnerIdentity(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	for _, start := range []string{ProcessStart(os.Getpid()), "replacement", ""} {
		meta := TaskMeta{ID: "identity", Status: TaskRunning, ProcessOwnerPID: os.Getpid(), ProcessOwnerStart: start}
		want := start != "" && start != "replacement"
		if got := taskProcessOwnerAlive(meta); got != want {
			t.Fatalf("owner identity=%q alive=%v", start, got)
		}
		owners := taskProcessOwners(os.Getpid(), []TaskMeta{meta})
		if (len(owners) == 1) != want {
			t.Fatalf("caller identity=%q owners=%v", start, owners)
		}
		if excluded := taskOccupantExclude(meta); (len(excluded) == 1) != want {
			t.Fatalf("occupant identity=%q excluded=%v", start, excluded)
		}
	}
}

// EOF can become observable after the worker's Wait has already completed.
// Keep using the held pin and the release/absence check, including F5 residue.
func TestTaskOwnerEOFAtWorkerWaitOffline(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, residue := range []bool{false, true} {
		t.Run(fmt.Sprint(residue), func(t *testing.T) {
			taskTestEnvironment(t)
			meta := TaskMeta{ID: "evidence", Status: TaskRunning, PID: 100, ProcessStart: "original"}
			writeTaskFixture(t, meta, "owner EOF at worker Wait")
			mockTaskCleanup(t, nil)
			calls := 0
			cleanup := mockTaskSignals(t, func(pid int, sig syscall.Signal) error {
				if pid != meta.PID || sig != syscall.SIGTERM {
					t.Fatalf("unexpected signal: %d %v", pid, sig)
				}
				calls++
				return nil
			})
			pin := cleanup.group.(*cleanupGroupFixture)
			pin.empty = true
			taskCleanupGroupAlive = func(int) bool {
				if !pin.closed {
					t.Fatal("probe before releasing anchor")
				}
				return residue
			}
			done := make(chan error, 1)
			done <- nil
			ctx, cancel := context.WithCancelCause(context.Background())
			cancel(errTaskRunnerLost)
			err := waitTaskProcessResult(meta, taskProcessResult{pid: meta.PID, done: done, cleanup: cleanup,
				exitCode: func() int { return 0 }, runnerContext: ctx}, taskStopGrace, nil)
			got := evidenceMeta(t)
			want := TaskCrashed
			if residue {
				want = TaskFailed
			}
			if (err != nil) != residue || got.Status != want || calls != 1 || !pin.closed || len(done) != 0 {
				t.Fatalf("EOF Wait boundary: status=%s signals=%d closed=%v residue=%v err=%v", got.Status, calls, pin.closed, residue, err)
			}
		})
	}
}
