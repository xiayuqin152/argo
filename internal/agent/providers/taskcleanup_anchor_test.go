//go:build linux || darwin

package providers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"loom/internal/procid"
)

// The replacement is created only after the old group's last member is
// reaped. Close and Signal contend at that exact boundary, not at another stat.
func TestReviewFinalSignalBoundaryOffline(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(sig.String(), func(t *testing.T) {
			old := signalHeldTaskGroup
			t.Cleanup(func() { signalHeldTaskGroup = old })
			meta := TaskMeta{PID: 100, ProcessStart: "original"}
			reaped := make(chan struct{})
			trying := make(chan struct{})
			original, foreign := 0, 0
			group := &heldTaskGroup{worker: meta, reap: func() error { close(reaped); return nil }}
			signalHeldTaskGroup = func(pid int, got syscall.Signal) error {
				if pid != 100 || got != sig {
					t.Fatalf("unexpected group/signal: %d %v", pid, got)
				}
				if group.mu.TryLock() {
					group.mu.Unlock()
					t.Fatal("signal boundary did not exclude the anchor's Wait")
				}
				go func() { close(trying); _ = group.Close() }()
				<-trying
				select {
				case <-reaped:
					foreign++ // only now could an unrelated group reuse 100
				default:
					original++
				}
				return nil
			}
			if err := group.Signal(meta, sig); err != nil {
				t.Fatal(err)
			}
			select {
			case <-reaped:
			case <-time.After(time.Second):
				t.Fatal("anchor Wait not joined")
			}
			if err := group.Signal(meta, sig); !errors.Is(err, errTaskGroupUnverified) {
				t.Fatalf("released group reused: %v", err)
			}
			if original != 1 || foreign != 0 {
				t.Fatalf("original=%d foreign=%d", original, foreign)
			}
			t.Logf("original_signals=%d foreign_target=%v anchor_reaped=true later_signal_rejected=true", original, foreign != 0)
		})
	}
}

func TestTaskGroupPinIdentityOffline(t *testing.T) {
	old := signalHeldTaskGroup
	t.Cleanup(func() { signalHeldTaskGroup = old })
	calls, reaps := 0, 0
	signalHeldTaskGroup = func(int, syscall.Signal) error { calls++; return nil }
	meta := TaskMeta{PID: 100, ProcessStart: "original"}
	group := &heldTaskGroup{worker: meta, reap: func() error { reaps++; return nil }}
	for _, bad := range []TaskMeta{{PID: 101, ProcessStart: "original"}, {PID: 100, ProcessStart: "replacement"}, {PID: 100}} {
		if err := group.Signal(bad, syscall.SIGKILL); !errors.Is(err, errTaskGroupUnverified) {
			t.Fatal(err)
		}
	}
	if err := group.Close(); err != nil {
		t.Fatal(err)
	}
	if err := group.Close(); err != nil {
		t.Fatal(err)
	}
	if err := group.Signal(meta, syscall.SIGTERM); !errors.Is(err, errTaskGroupUnverified) {
		t.Fatal(err)
	}
	if calls != 0 || reaps != 1 {
		t.Fatalf("signals=%d reaps=%d", calls, reaps)
	}
}

func TestTaskCleanupResidualGroupAfterKillOffline(t *testing.T) {
	mockTaskCleanup(t, nil)
	taskCleanupGroupAlive = func(int) bool { return true }
	var signals []syscall.Signal
	cleanup := mockTaskSignals(t, func(_ int, sig syscall.Signal) error { signals = append(signals, sig); return nil })
	at := time.Unix(1000, 0)
	term := at.Add(-taskStopGrace)
	meta := TaskMeta{PID: 100, ProcessStart: "original", StopRequested: true, StopSignaled: &term}
	for _, elapsed := range []time.Duration{0, time.Second, taskCleanupWaitLimit} {
		done, err := cleanup.advance(&meta, func() time.Time { return at.Add(elapsed) }, taskStopGrace)
		if done || (err != nil) != (elapsed == taskCleanupWaitLimit) || err != nil && !strings.Contains(err.Error(), "cleanup incomplete") {
			t.Fatalf("residue at %v: done=%v err=%v", elapsed, done, err)
		}
	}
	if cleanup.group != nil || !reflect.DeepEqual(signals, []syscall.Signal{syscall.SIGKILL}) {
		t.Fatalf("released anchor reused: %v", signals)
	}
}

func TestTaskPrivateMembershipHelper(t *testing.T) {
	if os.Getenv("ARGO_PRIVATE_MEMBERSHIP_HELPER") != "1" {
		return
	}
	fmt.Println("ready")
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		if in.Text() == "detach" {
			if _, err := syscall.Setsid(); err != nil {
				t.Fatal(err)
			}
			fmt.Println("detached")
		}
	}
	if err := in.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestTaskGroupMembershipAtSignalPrivate(t *testing.T) {
	testTaskGroupMembershipAtSignalPrivate(t, syscall.SIGTERM)
}

func testTaskGroupMembershipAtSignalPrivate(t *testing.T, sig syscall.Signal) {
	for _, timing := range []string{"same_group", "detach_before_stat", "detach_after_stat"} {
		t.Run(timing, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			leader := exec.CommandContext(ctx, "cat")
			leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
			leader.Stdout, leader.Stderr, leader.WaitDelay = io.Discard, io.Discard, time.Second
			input, err := leader.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := leader.Start(); err != nil {
				input.Close()
				t.Fatal(err)
			}
			leaderWaited := false
			defer func() {
				input.Close()
				if !leaderWaited {
					_ = leader.Wait()
				}
			}()
			meta := TaskMeta{PID: leader.Process.Pid, ProcessStart: ProcessStart(leader.Process.Pid)}
			cleanup, err := newTaskCleanup(meta, leader)
			if err != nil {
				t.Fatal(err)
			}
			pin := cleanup.group.(*heldTaskGroup)
			reaps, realReap := 0, pin.reap
			pin.reap = func() error { reaps++; return realReap() }
			defer func() {
				if err := cleanup.closeGroup(); err != nil {
					t.Error(err)
				}
				if reaps != 1 {
					t.Errorf("anchor reaps=%d", reaps)
				}
			}()

			member := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTaskPrivateMembershipHelper$")
			member.Env = append(os.Environ(), "ARGO_PRIVATE_MEMBERSHIP_HELPER=1")
			member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: meta.PID}
			member.Stderr, member.WaitDelay = io.Discard, time.Second
			memberIn, err := member.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			memberOut, err := member.StdoutPipe()
			if err != nil {
				memberIn.Close()
				t.Fatal(err)
			}
			if err := member.Start(); err != nil {
				memberIn.Close()
				memberOut.Close()
				t.Fatal(err)
			}
			waited := false
			defer func() {
				memberIn.Close()
				if !waited {
					_ = member.Wait()
				}
			}()
			out := bufio.NewScanner(memberOut)
			if !out.Scan() || out.Text() != "ready" {
				t.Fatal("private member did not become ready")
			}
			want, ok := procid.Stat(member.Process.Pid)
			if !ok || want.Start == "" || want.PGID != meta.PID {
				t.Fatalf("private initial identity: %+v %v", want, ok)
			}
			after := want
			detach := func() {
				if _, err := io.WriteString(memberIn, "detach\n"); err != nil {
					t.Fatal(err)
				}
				if !out.Scan() || out.Text() != "detached" {
					t.Fatal("private setsid did not finish")
				}
				var ok bool
				after, ok = procid.Stat(member.Process.Pid)
				if !ok || after.Start != want.Start || after.PGID != after.PID || after.PGID == want.PGID {
					t.Fatalf("setsid failed: %+v", after)
				}
			}
			if timing == "detach_before_stat" {
				detach()
			}
			// Reap the original leader. Only our exited non-leader anchor now
			// keeps the original group allocated, independent of Cmd.Wait.
			input.Close()
			if err := leader.Wait(); err != nil {
				t.Fatal(err)
			}
			leaderWaited = true
			realSignal := signalHeldTaskGroup
			defer func() { signalHeldTaskGroup = realSignal }()
			signalHeldTaskGroup = func(pgid int, sig syscall.Signal) error {
				if timing == "detach_after_stat" {
					detach()
				}
				return realSignal(pgid, sig)
			}
			sent, signalErr := cleanup.signalGroup(meta, sig)
			// EOF also lets the helper exit cleanly. Only detached members
			// need it; a current member must exit from the group signal.
			if timing != "same_group" || signalErr != nil || !sent {
				memberIn.Close()
			}
			waitErr := member.Wait()
			waited = true
			gotSignal := member.ProcessState.Sys().(syscall.WaitStatus).Signal()
			signalObserved := gotSignal == sig || member.ProcessState.ExitCode() == 128+int(sig)
			if signalErr != nil || timing == "same_group" && !sent {
				t.Fatalf("pinned group signal: sent=%v err=%v", sent, signalErr)
			}
			if timing == "same_group" {
				if !signalObserved {
					t.Fatalf("current member did not receive %v", sig)
				}
			} else if signalObserved || waitErr != nil {
				t.Fatalf("REVIEW_F4: departed member signalled: %v", waitErr)
			}
			t.Logf("case=%s signal=%v leader_reaped=true pid=%d start=%s original_pgid=%d signal_time_pgid=%d signal_observed=%v member_waited=true", timing, sig, want.PID, want.Start, want.PGID, after.PGID, signalObserved)
		})
	}
}
