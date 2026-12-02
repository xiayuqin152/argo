//go:build !linux && !darwin

package quickcommands

import "syscall"

func fileCtime(_ *syscall.Stat_t) (int64, int64) {
	return 0, 0
}
