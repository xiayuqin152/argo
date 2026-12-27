package providers

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"loom/internal/procid"
)

// This fixture intentionally also compiles against fdc, whose RunTask has no
// independent owner. It kills only its direct private runner. Becoming its
// subreaper before Start keeps every abandoned worker/anchor/owner waitable.
func TestTaskRealRunnerDeathPrivate(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	var previous int32
	if err := unix.Prctl(unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&previous)), 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	defer unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, uintptr(previous), 0, 0, 0)
	before := taskFixtureDirectChildren(t)
	// All children created after this point belong to the one serialized
	// private runner. Do not reap TestMain's pre-existing resource watcher.
	defer func() {
		reaped := 0
		for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			pending := 0
			for pid, id := range taskFixtureDirectChildren(t) {
				if old, ok := before[pid]; ok && old.Start == id.Start {
					continue
				}
				pending++
				if id.PPID != os.Getpid() || id.UID != uint32(os.Getuid()) || id.Start == "" {
					t.Errorf("unexpected adopted identity: %+v", id)
					continue
				}
				p, err := os.FindProcess(pid)
				if err != nil {
					t.Error(err)
					continue
				}
				// Direct unreaped child plus Linux's process handle; no group
				// signal, lookup-derived foreign process or concurrent reaper.
				var killErr error
				if !id.Zombie {
					killErr = p.Kill()
				}
				var status syscall.WaitStatus
				got, waitErr := syscall.Wait4(pid, &status, syscall.WNOHANG, nil)
				p.Release()
				if waitErr != nil {
					t.Errorf("private Wait pid=%d: %v", pid, waitErr)
				}
				if got == pid {
					reaped++
					t.Logf("adopted_wait pid=%d start=%s state=%v kill=%v", pid, id.Start, status, killErr)
				}
			}
			if pending == 0 {
				t.Logf("adopted_reaps=%d private_children_remaining=0", reaped)
				return
			}
			if time.Now().After(deadline) {
				t.Error("private adopted children still pending Wait")
				return
			}
		}
	}()
	taskTestScript(t, filepath.Join(dir, "dscc"), "printf ready > ready\nexec sleep 25")
	writeTaskFixture(t, TaskMeta{ID: "real-runner", CLI: "dscc", Engine: "claude", Workdir: dir, Status: TaskStarting, Created: time.Now()}, "private runner failure")
	binary, _ := os.Executable()
	runner := exec.Command(binary, "-test.run=^TestTaskRunnerProcess$", "--", "real-runner")
	runner.Env = append(os.Environ(), "LOOM_TASK_TEST_RUNNER=1")
	runner.Stdout, runner.Stderr = os.Stdout, os.Stderr
	runner.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := withTaskLock("real-runner", func() error {
		if err := runner.Start(); err != nil {
			return err
		}
		cur, err := ReadTask("real-runner")
		if err != nil {
			return err
		}
		cur.RunnerPID = runner.Process.Pid
		cur.RunnerStart = ProcessStart(cur.RunnerPID)
		return writeTask(cur)
	}); err != nil {
		t.Fatal(err)
	}
	runnerID, ok := procid.Stat(runner.Process.Pid)
	waited := false
	defer func() {
		if !waited {
			_ = runner.Process.Kill()
			_ = runner.Wait()
		}
	}()
	if !ok || runnerID.Start == "" {
		t.Fatal("private runner identity unavailable")
	}
	var launched TaskMeta
	awaitTaskCondition(t, func() bool {
		launched, _ = ReadTask("real-runner")
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil && launched.PID > 0 && launched.ProcessStart != ""
	})
	if err := signalTaskTestProcess(runner.Process, runnerID); err != nil {
		t.Fatal(err)
	}
	if err := runner.Wait(); err == nil {
		t.Fatal("private runner survived KILL")
	}
	waited = true
	got, err := waitTask(launched.ID, 3*time.Second)
	alive := taskProcessAlive(launched.PID) && ProcessStart(launched.PID) == launched.ProcessStart
	t.Logf("runner=%d/%s runner_waited=true worker=%d/%s worker_alive=%v status=%s error=%v", runnerID.PID, runnerID.Start, launched.PID, launched.ProcessStart, alive, got.Status, err)
	if err != nil || alive || got.Status != TaskCrashed || got.ErrorCode != "runner_lost" {
		t.Errorf("G1_ORPHAN: runner died but CLI cleanup did not complete: worker_alive=%v status=%s code=%s err=%v", alive, got.Status, got.ErrorCode, err)
	}
}

// Read only this supervisor's own thread child lists, not the machine's table.
func taskFixtureDirectChildren(t *testing.T) map[int]procid.Info {
	t.Helper()
	threads, err := os.ReadDir("/proc/self/task")
	if err != nil {
		t.Fatal(err)
	}
	children := map[int]procid.Info{}
	for _, thread := range threads {
		b, err := os.ReadFile(filepath.Join("/proc/self/task", thread.Name(), "children"))
		if os.IsNotExist(err) {
			continue // runtime thread retired
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, word := range strings.Fields(string(b)) {
			pid, err := strconv.Atoi(word)
			if err != nil {
				t.Fatal(fmt.Errorf("private child list: %w", err))
			}
			id, ok := procid.Stat(pid)
			if !ok && id.Zombie {
				// procid deliberately omits start for non-live processes. The
				// supervisor must still Wait its zombies; read their immutable
				// kernel start token only for this private reap receipt.
				b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
				if err != nil {
					t.Fatal(err)
				}
				end := strings.LastIndexByte(string(b), ')')
				fields := strings.Fields(string(b)[end+1:])
				if end < 0 || len(fields) < 20 {
					t.Fatal("invalid private zombie stat")
				}
				id.Start, ok = fields[19], true
			}
			if !ok {
				t.Fatalf("private child identity unavailable: pid=%d", pid)
			}
			children[pid] = id
		}
	}
	return children
}
