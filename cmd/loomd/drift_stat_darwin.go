//go:build darwin

package main

import (
	"os"
	"syscall"
)

func fillDriftStat(st *driftFileStamp, info os.FileInfo) {
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok || sys == nil {
		return
	}
	st.dev = uint64(sys.Dev)
	st.ino = uint64(sys.Ino)
	st.ctimeSec = int64(sys.Ctimespec.Sec)
	st.ctimeNsec = int64(sys.Ctimespec.Nsec)
}
