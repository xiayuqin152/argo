package paths

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrNotRegular is returned by OpenRegular for a path that is not a regular
// file (directory, FIFO, socket, device).
var ErrNotRegular = errors.New("不是普通文件")

// OpenRegular opens path (flags as for os.OpenFile) and requires a regular
// file. It opens with O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC, so a FIFO can neither
// block the open (a read-only open of a FIFO waits for a writer, and a
// blocked request pins an OS thread forever) nor be followed through a
// symlink; fstat decides on the opened inode, and O_NONBLOCK is cleared
// before the file is handed out.
func OpenRegular(path string, flags int, perm os.FileMode) (*os.File, error) {
	fd, err := syscall.Open(path, flags|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, uint32(perm.Perm()))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		syscall.Close(fd)
		return nil, &os.PathError{Op: "fstat", Path: path, Err: err}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		syscall.Close(fd)
		return nil, &os.PathError{Op: "open", Path: path, Err: ErrNotRegular}
	}
	if fl, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0); err == nil {
		unix.FcntlInt(uintptr(fd), unix.F_SETFL, fl&^unix.O_NONBLOCK)
	}
	return os.NewFile(uintptr(fd), path), nil
}
