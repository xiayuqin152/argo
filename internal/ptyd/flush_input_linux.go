//go:build linux

package ptyd

import (
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"

	"loom/internal/procid"
)

func flushAgentInput(master *os.File) error {
	// Flushing the master discards output, not the slave's pending input.
	// TIOCGPTPEER opens this exact master's slave without a /dev/pts path race.
	raw, err := master.SyscallConn()
	if err != nil {
		return err
	}
	var flushErr error
	err = raw.Control(func(masterFD uintptr) {
		fd, _, errno := unix.Syscall(unix.SYS_IOCTL, masterFD, unix.TIOCGPTPEER, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC)
		if errno != 0 {
			flushErr = errno
			return
		}
		defer unix.Close(int(fd))
		flushErr = unix.IoctlSetInt(int(fd), unix.TCFLSH, unix.TCIFLUSH)
	})
	if err != nil {
		return err
	}
	return flushErr
}

// openSlaveTTYByPID opens the controlling TTY slave fd of a verified same-user
// terminal leader process on Linux without retaining the fd past the call.
func openSlaveTTYByPID(pid int, start string, mode int) (int, error) {
	if pid <= 0 || start == "" || procid.Start(pid) != start {
		return -1, errTerminalIdentityChanged
	}
	var lastErr error = unix.ENOTTY
	for _, stdFD := range []int{0, 1, 2} {
		path := fmt.Sprintf("/proc/%d/fd/%d", pid, stdFD)
		// Only open real PTY slave devices and always pass O_NONBLOCK so a
		// child whose stdio points at a FIFO (e.g. startup gate or test gate)
		// can never block unix.Open in fifo_open() while holding terminal locks.
		target, err := os.Readlink(path)
		if err != nil || !strings.HasPrefix(target, "/dev/pts/") {
			if err != nil {
				lastErr = err
			}
			continue
		}
		fd, err := unix.Open(path, mode|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		if err != nil {
			lastErr = err
			continue
		}
		st, ok := procid.StatMeta(pid)
		if !ok || st.Start != start {
			unix.Close(fd)
			return -1, errTerminalIdentityChanged
		}
		// A redirected standard descriptor can point at another pane's
		// perfectly valid PTY. Check the opened device before any ioctl.
		var dev unix.Stat_t
		if err := unix.Fstat(fd, &dev); err != nil {
			unix.Close(fd)
			lastErr = err
			continue
		}
		if st.TTY == 0 || dev.Rdev != st.TTY {
			unix.Close(fd)
			lastErr = unix.ENOTTY
			continue
		}
		return fd, nil
	}
	return -1, lastErr
}

func flushSlaveInputByPID(pid int, start string) error {
	fd, err := openSlaveTTYByPID(pid, start, unix.O_RDWR)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
}

func unreadSlaveInputByPID(pid int, start string) int {
	fd, err := openSlaveTTYByPID(pid, start, unix.O_RDONLY)
	if err != nil {
		return 0
	}
	defer unix.Close(fd)
	n, err := unix.IoctlGetInt(fd, unix.TIOCINQ)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func setSlaveOutputPausedByPID(pid int, start string, paused bool) {
	fd, err := openSlaveTTYByPID(pid, start, unix.O_RDWR)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	action := 1 // TCOON
	if paused {
		action = 0 // TCOOFF
	}
	_ = unix.IoctlSetInt(fd, unix.TCXONC, action)
}
