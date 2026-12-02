//go:build darwin

package review

import (
	"os"
	"syscall"
)

func sameFileCtime(a, b os.FileInfo) bool {
	stA, okA := a.Sys().(*syscall.Stat_t)
	stB, okB := b.Sys().(*syscall.Stat_t)
	return okA && okB && stA.Ctimespec == stB.Ctimespec
}
