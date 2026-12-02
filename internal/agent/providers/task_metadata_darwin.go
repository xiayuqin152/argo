package providers

import (
	"fmt"
	"os"
	"syscall"
	"time"
)

// ctime also detects in-place rewrites that preserve inode, length and mtime.
// atime is intentionally absent: reading the metadata must not invalidate it.
func taskMetaStamp(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d/%d/%d/%d/%d/%d", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano(), st.Ctimespec.Sec, st.Ctimespec.Nsec)
}

func taskMetaCtime(info os.FileInfo) time.Time {
	st := info.Sys().(*syscall.Stat_t)
	return time.Unix(int64(st.Ctimespec.Sec), int64(st.Ctimespec.Nsec))
}
