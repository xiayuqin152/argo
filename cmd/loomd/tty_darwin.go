//go:build darwin

package main

import (
	"os/signal"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func isTTY(fd int) bool {
	var pgrp int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCGPGRP), uintptr(unsafe.Pointer(&pgrp)))
	return errno == 0
}

func tcsetpgrp(fd int, pgrp int) error {
	if pgrp <= 0 {
		return syscall.EINVAL
	}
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
	_ = unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, 1) // FREAD
}
