package index

import (
	"syscall"
	"time"
)

func fileCtime(st *syscall.Stat_t) int64 { return st.Ctimespec.Nano() }

func fileClock() int64 { return time.Now().UnixNano() }
