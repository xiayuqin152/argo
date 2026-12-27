//go:build linux

package main

import (
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const hasWaitChildExitNoReap = true

const (
	linuxIs64Bit = ^uint(0) >> 63
	cldKilled    = 2
	cldDumped    = 3
)

type linuxSiginfoChild struct {
	Signo  int32
	Errno  int32
	Code   int32
	_      [linuxIs64Bit]int32
	Pid    int32
	Uid    uint32
	Status int32
}

// waitChildExitNoReap waits until child pid has exited without reaping it,
// leaving its zombie (and therefore PGID pid) pinned until cmd.Wait reaps it.
// exitedBySIGHUP reports whether the child died due to SIGHUP.
func waitChildExitNoReap(pid int) (exitedBySIGHUP bool, err error) {
	var info unix.Siginfo
	for {
		err = unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return false, err
	}
	if info.Code == cldKilled || info.Code == cldDumped {
		child := (*linuxSiginfoChild)(unsafe.Pointer(&info))
		return syscall.Signal(child.Status) == syscall.SIGHUP, nil
	}
	return false, nil
}
