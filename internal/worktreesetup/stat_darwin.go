//go:build darwin

package worktreesetup

import (
	"os"
	"syscall"
)

func setupFileMeta(info os.FileInfo) (uid, gid uint32, csec, cnsec int64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, 0, 0, false
	}
	return st.Uid, st.Gid, int64(st.Ctimespec.Sec), int64(st.Ctimespec.Nsec), true
}
