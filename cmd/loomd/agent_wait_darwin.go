//go:build darwin

package main

import (
	"errors"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	hasWaitChildExitNoReap = true
	darwinSZOMB            = 5 // <sys/proc.h> SZOMB
)

func zombieExitedBySIGHUP(pid int) bool {
	// XNU sets P_LEXIT (causing EVFILT_PROC EV_ADD to return ESRCH) before
	// writing p_xstat and transitioning p_stat to SZOMB at the end of exit1().
	for attempt := 0; attempt < 50; attempt++ {
		kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil || kp == nil {
			return false
		}
		if kp.Proc.P_stat == darwinSZOMB {
			ws := syscall.WaitStatus(kp.Proc.P_xstat)
			return ws.Signaled() && ws.Signal() == syscall.SIGHUP
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// waitChildExitNoReap waits until child pid has exited without reaping it,
// leaving its zombie (and therefore PGID pid) pinned until cmd.Wait reaps it.
// Darwin lacks unix.Waitid in x/sys/unix and its waitid wakes on stopped
// processes, so EVFILT_PROC + NOTE_EXIT is used instead.
func waitChildExitNoReap(pid int) (exitedBySIGHUP bool, err error) {
	kq, err := unix.Kqueue()
	if err != nil {
		return false, err
	}
	unix.CloseOnExec(kq)
	defer unix.Close(kq)
	change := unix.Kevent_t{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT | unix.NOTE_EXITSTATUS,
	}
	for {
		_, err = unix.Kevent(kq, []unix.Kevent_t{change}, nil, nil)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	// Our process is the child's sole reaper and has not called cmd.Wait yet,
	// so ESRCH on EV_ADD means the child already exited into an unreaped zombie.
	if errors.Is(err, syscall.ESRCH) {
		return zombieExitedBySIGHUP(pid), nil
	}
	if err != nil {
		return false, err
	}
	var event [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(kq, nil, event[:], nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		if n == 1 && event[0].Fflags&unix.NOTE_EXIT != 0 {
			if event[0].Fflags&unix.NOTE_EXITSTATUS != 0 {
				ws := syscall.WaitStatus(event[0].Data)
				return ws.Signaled() && ws.Signal() == syscall.SIGHUP, nil
			}
			return zombieExitedBySIGHUP(pid), nil
		}
	}
}
