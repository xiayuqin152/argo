package providers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// Only this test's direct child handles this command. Joining stays in the
// original session; unlike setsid, moving to another PGID does permit rejoin.
func TestDarwinTaskGroupRejoinHelper(t *testing.T) {
	value := os.Getenv("ARGO_PRIVATE_REJOIN_PGID")
	if value == "" {
		return
	}
	pgid, err := strconv.Atoi(value)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println("ready")
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		if scan.Text() != "join" {
			t.Fatal("unexpected private command")
		}
		if err := syscall.Setpgid(0, pgid); err != nil {
			t.Fatal(err)
		}
		fmt.Println("joined")
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
}

type darwinAfterEmptyGroup struct {
	taskGroupPin
	after func()
}

func (g *darwinAfterEmptyGroup) Empty() (bool, error) {
	empty, err := g.taskGroupPin.Empty()
	if empty && err == nil && g.after != nil {
		f := g.after
		g.after = nil
		f()
	}
	return empty, err
}

func TestDarwinTaskGroupEmptyReleasePrivate(t *testing.T) {
	if isolate(t) {
		return
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			for _, join := range []bool{false, true} {
				t.Run(map[bool]string{false: "empty_control", true: "join_after_empty"}[join], func(t *testing.T) {
					taskTestEnvironment(t)
					ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
					defer cancel()
					leader := exec.CommandContext(ctx, "cat")
					leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
					leader.Stdout, leader.Stderr, leader.WaitDelay = io.Discard, io.Discard, time.Second
					leaderIn, err := leader.StdinPipe()
					if err != nil {
						t.Fatal(err)
					}
					if err := leader.Start(); err != nil {
						leaderIn.Close()
						t.Fatal(err)
					}
					leaderWaited := false
					defer func() {
						leaderIn.Close()
						if !leaderWaited {
							_ = leader.Wait()
						}
					}()
					meta := TaskMeta{ID: "evidence", Status: TaskRunning, PID: leader.Process.Pid, ProcessStart: ProcessStart(leader.Process.Pid), StopRequested: true}
					cleanup, err := newTaskCleanup(meta, leader)
					if err != nil {
						t.Fatal(err)
					}
					defer cleanup.closeGroup()
					member := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDarwinTaskGroupRejoinHelper$")
					member.Env = append(os.Environ(), "ARGO_PRIVATE_REJOIN_PGID="+strconv.Itoa(meta.PID))
					member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
					member.Stderr, member.WaitDelay = io.Discard, time.Second
					memberIn, err := member.StdinPipe()
					if err != nil {
						t.Fatal(err)
					}
					defer memberIn.Close()
					memberOut, err := member.StdoutPipe()
					if err != nil {
						t.Fatal(err)
					}
					defer memberOut.Close()
					if err := member.Start(); err != nil {
						t.Fatal(err)
					}
					memberWaited := false
					defer func() {
						memberIn.Close()
						if !memberWaited {
							_ = member.Wait()
						}
					}()
					scan := bufio.NewScanner(memberOut)
					if !scan.Scan() || scan.Text() != "ready" {
						t.Fatal("private member not ready")
					}
					leaderIn.Close()
					if err := leader.Wait(); err != nil {
						t.Fatal(err)
					}
					leaderWaited = true
					pin := cleanup.group.(*heldTaskGroup)
					reaps, realReap := 0, pin.reap
					pin.reap = func() error { reaps++; return realReap() }
					joined := false
					if join {
						cleanup.group = &darwinAfterEmptyGroup{taskGroupPin: pin, after: func() {
							if _, err := io.WriteString(memberIn, "join\n"); err != nil {
								t.Fatal(err)
							}
							if !scan.Scan() || scan.Text() != "joined" {
								t.Fatal("private rejoin failed")
							}
							joined = true
						}}
					}
					if sig == syscall.SIGKILL {
						at := time.Now().Add(-taskStopGrace)
						meta.StopSignaled = &at
					}
					realSignal := signalHeldTaskGroup
					t.Cleanup(func() { signalHeldTaskGroup = realSignal })
					signals := 0
					signalHeldTaskGroup = func(pgid int, got syscall.Signal) error {
						if pgid != meta.PID || got != sig {
							t.Fatalf("unexpected group signal: pgid=%d signal=%v", pgid, got)
						}
						signals++
						return realSignal(pgid, got)
					}
					writeTaskFixture(t, meta, "private Darwin empty-group release boundary")
					done := make(chan error, 1)
					done <- nil
					resultErr := waitTaskProcessResult(meta, taskProcessResult{pid: meta.PID, done: done, cleanup: cleanup, exitCode: func() int { return 0 }}, taskStopGrace, nil)
					got := evidenceMeta(t)
					pgid, pgErr := syscall.Getpgid(member.Process.Pid)
					residue := pgErr == nil && pgid == meta.PID
					memberIn.Close()
					memberErr := member.Wait()
					memberWaited = true
					t.Logf("joined=%v live_member_after_release=%v result=%s result_error=%v error_code=%s signals=%d anchor_reaps=%d member_wait=%v group_absent_after_private_wait=%v", joined, residue, got.Status, resultErr, got.ErrorCode, signals, reaps, memberErr, !taskCleanupGroupAlive(meta.PID))
					if reaps != 1 || signals != 1 || memberErr != nil || taskCleanupGroupAlive(meta.PID) {
						t.Fatal("private resource receipt incomplete")
					}
					if join && (!residue || !errors.Is(resultErr, errTaskGroupUnverified) || got.Status != TaskFailed || got.ErrorCode != "task_cleanup_failed") {
						t.Fatalf("DARWIN_EMPTY_RELEASE: live residue was reported as %s, err=%v", got.Status, resultErr)
					}
					if !join && (residue || resultErr != nil || got.Status != TaskCancelled) {
						t.Fatalf("empty control: %+v %v", got, resultErr)
					}
				})
			}
		})
	}
}
