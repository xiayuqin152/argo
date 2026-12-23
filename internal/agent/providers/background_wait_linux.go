//go:build linux

package providers

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

const hasWaitChildExitNoReap = true

// waitChildExitNoReap waits until child pid has exited without reaping it,
// leaving its zombie (and therefore PGID pid) pinned until cmd.Wait reaps it.
func waitChildExitNoReap(pid int) error {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}
