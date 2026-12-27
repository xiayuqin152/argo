//go:build darwin

package statefile

import (
	"os"
	"syscall"
)

func manifestFileIdentity(info os.FileInfo) (dev, ino uint64, ctimNano int64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), st.Ctimespec.Nano(), true
}
