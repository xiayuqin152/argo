package providers

import (
	"os"
	"strconv"
	"syscall"
	"time"
)

func appendTaskMetaStamp(dst []byte, info os.FileInfo) []byte {
	st := info.Sys().(*syscall.Stat_t)
	dst = strconv.AppendInt(dst, int64(st.Dev), 10)
	dst = append(dst, '/')
	dst = strconv.AppendUint(dst, uint64(st.Ino), 10)
	dst = append(dst, '/')
	dst = strconv.AppendInt(dst, info.Size(), 10)
	dst = append(dst, '/')
	dst = strconv.AppendInt(dst, info.ModTime().UnixNano(), 10)
	dst = append(dst, '/')
	dst = strconv.AppendInt(dst, int64(st.Ctimespec.Sec), 10)
	dst = append(dst, '/')
	dst = strconv.AppendInt(dst, int64(st.Ctimespec.Nsec), 10)
	return dst
}

// ctime also detects in-place rewrites that preserve inode, length and mtime.
// atime is intentionally absent: reading the metadata must not invalidate it.
func taskMetaStamp(info os.FileInfo) string {
	var buf [128]byte
	return string(appendTaskMetaStamp(buf[:0], info))
}

func taskMetaCtime(info os.FileInfo) time.Time {
	st := info.Sys().(*syscall.Stat_t)
	return time.Unix(int64(st.Ctimespec.Sec), int64(st.Ctimespec.Nsec))
}
