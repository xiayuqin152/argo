//go:build !linux && !darwin

package logrotate

import "syscall"

// dupTo is the same non-close-on-exec duplicate on the remaining Unix-like
// platforms. Loom builds Linux and Darwin; other Go ports keep a fail-safe
// implementation where dup2 exists.
func dupTo(fd, target int) error { return syscall.Dup2(fd, target) }
