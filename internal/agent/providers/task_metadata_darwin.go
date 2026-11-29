package providers

import (
	"fmt"
	"os"
	"syscall"
)

// ctime also detects in-place rewrites that preserve inode, length and mtime.
// atime is intentionally absent: reading the metadata must not invalidate it.
func taskMetaStamp(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d/%d/%d/%d/%d/%d", st.Dev, st.Ino, info.Size(), info.ModTime().UnixNano(), st.Ctimespec.Sec, st.Ctimespec.Nsec)
}
