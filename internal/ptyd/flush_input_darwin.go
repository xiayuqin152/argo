//go:build darwin

package ptyd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"loom/internal/procid"
)

func flushAgentInput(master *os.File) error {
	raw, err := master.SyscallConn()
	if err != nil {
		return err
	}
	var flushErr error
	err = raw.Control(func(masterFD uintptr) {
		var name [128]byte
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, masterFD, unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
			flushErr = errno
			return
		}
		fd, err := unix.Open(string(bytes.TrimRight(name[:], "\x00")), unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
		if err != nil {
			flushErr = err
			return
		}
		defer unix.Close(fd)
		flushErr = unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, 1) // FREAD: slave input only
	})
	if err != nil {
		return err
	}
	return flushErr
}

var (
	darwinTTYCacheMu sync.Mutex
	darwinTTYCache   = map[uint64]string{}
)

func resolveDarwinSlaveTTY(tdev uint64) (string, error) {
	if tdev == 0 {
		return "", unix.ENOTTY
	}
	uid := uint32(os.Getuid())
	darwinTTYCacheMu.Lock()
	cached := darwinTTYCache[tdev]
	darwinTTYCacheMu.Unlock()
	if cached != "" {
		if fi, err := os.Stat(cached); err == nil {
			if st, ok := fi.Sys().(*syscall.Stat_t); ok && uint64(uint32(st.Rdev)) == tdev && st.Uid == uid {
				return cached, nil
			}
		}
		darwinTTYCacheMu.Lock()
		if darwinTTYCache[tdev] == cached {
			delete(darwinTTYCache, tdev)
		}
		darwinTTYCacheMu.Unlock()
	}
	minor := tdev & 0xffffff
	fast := fmt.Sprintf("/dev/ttys%03d", minor)
	if fi, err := os.Stat(fast); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && uint64(uint32(st.Rdev)) == tdev && st.Uid == uid {
			cacheDarwinSlaveTTY(tdev, fast)
			return fast, nil
		}
	}
	matches, _ := filepath.Glob("/dev/ttys*")
	for _, m := range matches {
		fi, err := os.Stat(m)
		if err != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && uint64(uint32(st.Rdev)) == tdev && st.Uid == uid {
			cacheDarwinSlaveTTY(tdev, m)
			return m, nil
		}
	}
	return "", unix.ENOTTY
}

func cacheDarwinSlaveTTY(tdev uint64, path string) {
	darwinTTYCacheMu.Lock()
	if len(darwinTTYCache) >= 256 {
		clear(darwinTTYCache)
	}
	darwinTTYCache[tdev] = path
	darwinTTYCacheMu.Unlock()
}

func openSlaveTTYByPID(pid int, start string, mode int) (int, error) {
	if pid <= 0 || start == "" {
		return -1, errTerminalIdentityChanged
	}
	st, ok := procid.Stat(pid)
	if !ok || st.Start != start {
		return -1, errTerminalIdentityChanged
	}
	ttyPath, err := resolveDarwinSlaveTTY(st.TTY)
	if err != nil {
		return -1, err
	}
	fd, err := unix.Open(ttyPath, mode|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	if procid.Start(pid) != start {
		unix.Close(fd)
		return -1, errTerminalIdentityChanged
	}
	return fd, nil
}

func flushSlaveInputByPID(pid int, start string) error {
	fd, err := openSlaveTTYByPID(pid, start, unix.O_RDWR)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, 1) // FREAD: slave input only
}

// darwinFIONREAD is _IOR('f', 127, int32) from macOS <sys/filio.h>.
const darwinFIONREAD = 0x4004667f

func unreadSlaveInputByPID(pid int, start string) int {
	fd, err := openSlaveTTYByPID(pid, start, unix.O_RDONLY)
	if err != nil {
		return 0
	}
	defer unix.Close(fd)
	var n int32
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), darwinFIONREAD, uintptr(unsafe.Pointer(&n)))
	if errno != 0 || n < 0 {
		return 0
	}
	return int(n)
}

func setSlaveOutputPausedByPID(pid int, start string, paused bool) {
	fd, err := openSlaveTTYByPID(pid, start, unix.O_RDWR)
	if err != nil {
		return
	}
	defer unix.Close(fd)
	req := uintptr(unix.TIOCSTART)
	if paused {
		req = uintptr(unix.TIOCSTOP)
	}
	_, _, _ = unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, 0)
}
