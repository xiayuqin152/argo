//go:build linux

package providers

import (
	"time"

	"golang.org/x/sys/unix"
)

// fileBirth is when the file was created. A filesystem without birth times
// gives no answer, never a guess.
func fileBirth(path string) (time.Time, bool) {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, 0, unix.STATX_BTIME, &st); err != nil || st.Mask&unix.STATX_BTIME == 0 {
		return time.Time{}, false
	}
	return time.Unix(st.Btime.Sec, int64(st.Btime.Nsec)), true
}
