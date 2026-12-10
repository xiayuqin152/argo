//go:build linux

package main

import (
	"os/signal"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"loom/internal/procid"
)

func isTTY(fd int) bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	return errno == 0
}

func tcgetpgrp(fd int) (int, bool) {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	if errno != 0 || pgrp <= 0 {
		return 0, false
	}
	return int(pgrp), true
}

func procTTY(pid int) (uint64, bool) {
	st, ok := procid.StatMeta(pid)
	if !ok || st.TTY == 0 {
		return 0, false
	}
	return st.TTY, true
}

func tcsetpgrp(fd int, pgrp int) error {
	if pgrp <= 0 {
		return syscall.EINVAL
	}
	// CRITICAL: kernel tty_check_change requires SIG_IGN (or blocked SIGTTOU) for
	// a background process group calling TIOCSPGRP; a catching SA_RESTART handler
	// causes an infinite ERESTARTSYS loop! Reset to SIG_DFL immediately after so
	// exec'd children inherit default disposition.
	signal.Ignore(syscall.SIGTTOU)
	defer signal.Reset(syscall.SIGTTOU)
	p := int32(pgrp)
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCSPGRP), uintptr(unsafe.Pointer(&p)))
	if errno != 0 {
		return errno
	}
	return nil
}

func flushTTYInputFD(fd int) {
	if !isTTY(fd) {
		return
	}
	_ = unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH)
}
