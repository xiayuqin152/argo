package providers

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

func newTaskCleanup(worker TaskMeta, cmd *exec.Cmd) (c *taskCleanup, err error) {
	c = &taskCleanup{}
	if cmd.Process == nil || cmd.Process.Pid != worker.PID {
		return c, fmt.Errorf("%w: invalid un-waited launch", errTaskGroupUnverified)
	}
	binary, err := os.Executable()
	if err != nil {
		return c, err
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return c, fmt.Errorf("create task anchor kqueue: %w", err)
	}
	unix.CloseOnExec(kq)
	defer unix.Close(kq)
	anchor := exec.Command(binary, taskGroupAnchorArg)
	anchor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: worker.PID}
	release, err := anchor.StdinPipe()
	if err != nil {
		return c, err
	}
	defer release.Close()
	if err := anchor.Start(); err != nil {
		return c, fmt.Errorf("start task group anchor: %w", err)
	}
	defer func() {
		if err != nil {
			// This private child has no other Wait owner. Its PID is still
			// reserved, including when NOTE_EXIT setup failed or timed out.
			_ = anchor.Process.Kill()
			err = errors.Join(err, anchor.Wait())
		}
	}()
	change := unix.Kevent_t{Ident: uint64(anchor.Process.Pid), Filter: unix.EVFILT_PROC,
		Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
	if _, err := unix.Kevent(kq, []unix.Kevent_t{change}, nil, nil); err != nil {
		return c, fmt.Errorf("register task anchor exit: %w", err)
	}
	if err := release.Close(); err != nil {
		return c, err
	}
	deadline := time.Now().Add(taskCleanupWaitLimit)
	var event [1]unix.Kevent_t
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return c, errors.New("task group anchor exit timed out; cleanup incomplete")
		}
		timeout := unix.NsecToTimespec(remaining.Nanoseconds())
		n, err := unix.Kevent(kq, nil, event[:], &timeout)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return c, fmt.Errorf("wait for task anchor exit: %w", err)
		}
		if n != 1 || event[0].Fflags&unix.NOTE_EXIT == 0 {
			return c, errors.New("task group anchor exit not confirmed; cleanup incomplete")
		}
		break
	}
	// Start completed Setpgid; this fixed helper only reads stdin and exits.
	// NOTE_EXIT follows detachment of its user task (before SZOMB is published),
	// so it cannot change groups. XNU retains the group until our sole Wait:
	// no live-member stat or zombie visibility check supplies this authority.
	c.group = &heldTaskGroup{reap: anchor.Wait, worker: worker, anchor: anchor.Process.Pid}
	return c, nil
}

func (g *heldTaskGroup) Empty() (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false, errTaskGroupUnverified
	}
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", g.worker.PID)
	if err != nil {
		return false, nil // observation failure retains the pin and grace deadline
	}
	for _, member := range members {
		if int(member.Proc.P_pid) != g.anchor {
			return false, nil
		}
	}
	return true, nil
}
