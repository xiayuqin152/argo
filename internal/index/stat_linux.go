package index

import (
	"syscall"

	"golang.org/x/sys/unix"
)

func fileCtime(st *syscall.Stat_t) int64 { return st.Ctim.Nano() }

func statDirectory(root string) (directoryID, error) {
	var st unix.Statx_t
	err := unix.Statx(unix.AT_FDCWD, root, 0, unix.STATX_INO|unix.STATX_BTIME, &st)
	if err == unix.ENOSYS || err == unix.EPERM {
		// Older kernels and some sandboxes only support stat.
		var s syscall.Stat_t
		err := syscall.Stat(root, &s)
		return directoryID{dev: uint64(s.Dev), ino: uint64(s.Ino)}, err
	}
	if err != nil {
		return directoryID{}, err
	}
	dir := directoryID{dev: unix.Mkdev(st.Dev_major, st.Dev_minor), ino: st.Ino}
	if st.Mask&unix.STATX_BTIME != 0 {
		dir.birth = uint64(st.Btime.Sec)*1e9 + uint64(st.Btime.Nsec)
	}
	return dir, nil
}

// Linux can give two writes the same ctime within a coarse clock tick.
func fileClock() int64 {
	var now unix.Timespec
	if unix.ClockGettime(unix.CLOCK_REALTIME_COARSE, &now) != nil {
		return 0 // no reliable tick, recheck the file next time
	}
	return now.Nano()
}
