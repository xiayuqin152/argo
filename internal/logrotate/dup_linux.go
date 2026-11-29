//go:build linux

package logrotate

import "syscall"

// dupTo makes target an alias of fd without close-on-exec, exactly what
// dup3(fd, target, 0) does on Linux.
func dupTo(fd, target int) error { return syscall.Dup3(fd, target, 0) }
