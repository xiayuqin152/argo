package paths

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// RenameNoReplace atomically refuses to overwrite an existing destination.
func RenameNoReplace(from, to string) error {
	return unix.RenameatxNp(unix.AT_FDCWD, from, unix.AT_FDCWD, to, unix.RENAME_EXCL)
}

// StatID follows symlinks like os.Stat.
func StatID(path string) (FileID, error) {
	var st syscall.Stat_t
	err := syscall.Stat(path, &st)
	return FileID{Dev: uint64(st.Dev), Ino: st.Ino, Birth: uint64(st.Birthtimespec.Nano())}, err
}
