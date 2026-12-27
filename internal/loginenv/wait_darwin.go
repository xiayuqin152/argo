//go:build darwin

package loginenv

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

const hasWaitLoginEnvChildExitNoReap = true

// waitLoginEnvChildExitNoReap waits until child pid has exited without reaping
// it, leaving its zombie (and therefore PGID pid) pinned until cmd.Wait reaps it.
// Darwin lacks unix.Waitid in x/sys/unix and its waitid wakes on stopped
// processes, so EVFILT_PROC + NOTE_EXIT is used instead.
func waitLoginEnvChildExitNoReap(pid int) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	unix.CloseOnExec(kq)
	defer unix.Close(kq)
	change := unix.Kevent_t{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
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
		return nil
	}
	if err != nil {
		return err
	}
	var event [1]unix.Kevent_t
	for {
		n, err := unix.Kevent(kq, nil, event[:], nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 1 && event[0].Fflags&unix.NOTE_EXIT != 0 {
			return nil
		}
	}
}
