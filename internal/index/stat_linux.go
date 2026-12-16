package index

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func fileCtime(st *syscall.Stat_t) int64 { return st.Ctim.Nano() }

// Linux can give two writes the same ctime within a coarse clock tick.
func fileClock() int64 {
	var now unix.Timespec
	if unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now) != nil {
		return 0 // no reliable tick, recheck the file next time
	}
	return now.Nano()
}
