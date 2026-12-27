//go:build linux

package loginenv

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

const hasWaitLoginEnvChildExitNoReap = true

// waitLoginEnvChildExitNoReap waits until child pid has exited without reaping
// it, leaving its zombie (and therefore PGID pid) pinned until cmd.Wait reaps it.
func waitLoginEnvChildExitNoReap(pid int) error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
