package index

import (
	"syscall"
	"time"
)

func fileCtime(st *syscall.Stat_t) int64 { return st.Ctimespec.Nano() }

func statDirectory(root string) (directoryID, error) {
	var st syscall.Stat_t
	err := syscall.Stat(root, &st)
	return directoryID{dev: uint64(st.Dev), ino: uint64(st.Ino), birth: uint64(st.Birthtimespec.Nano())}, err
}

func fileClock() int64 { return time.Now().UnixNano() }
