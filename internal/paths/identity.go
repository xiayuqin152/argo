package paths

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"loom/internal/procid"
)

// Open each private component without following links. Only ancestors of
// the state root (HOME and XDG_STATE_HOME) may be aliases.
func identityDir(parent int, dir string, create bool) (int, error) {
	const flags = unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Openat(parent, dir, flags, 0)
	if create && errors.Is(err, os.ErrNotExist) {
		if parent == unix.AT_FDCWD {
			err = os.MkdirAll(dir, 0700)
		} else {
			err = unix.Mkdirat(parent, dir, 0700)
		}
		if err == nil || errors.Is(err, os.ErrExist) {
			fd, err = unix.Openat(parent, dir, flags, 0)
		}
	}
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: dir, Err: err}
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil {
		if int(st.Uid) != os.Getuid() {
			err = fmt.Errorf("%s 属于其他用户", dir)
		} else if create && st.Mode&0077 != 0 {
			err = unix.Fchmod(fd, 0700)
		}
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// A supervisor record is one level below the private state root.
func identityParent(path string, create bool) (int, error) {
	dir := filepath.Dir(path)
	if filepath.Base(dir) != "supervise" {
		return identityDir(unix.AT_FDCWD, dir, create)
	}
	root, err := identityDir(unix.AT_FDCWD, filepath.Dir(dir), create)
	if err != nil {
		return -1, err
	}
	defer unix.Close(root)
	return identityDir(root, "supervise", create)
}

func openIdentity(path string, flags int) (*os.File, error) {
	dir, err := identityParent(path, flags&os.O_CREATE != 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(dir)
	return openRegular(dir, path, flags, 0600)
}

// LockFile opens and locks a private state file without changing its contents.
func LockFile(path string, how int) (*os.File, error) {
	f, err := openIdentity(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// OpenLocked returns the exclusively held file, or nil for an absent or
// idle file. Readers and temporary cleanup locks are both shared.
func OpenLocked(path string) (*os.File, error) {
	f, err := openIdentity(path, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return f, nil
	}
	f.Close()
	return nil, err
}

// LockOwnedBy verifies that the same process still holds this state's lock.
func LockOwnedBy(path string, pid int, start string) bool {
	f, err := OpenLocked(path)
	if err != nil || f == nil {
		return false
	}
	defer f.Close()
	return procid.HoldsLock(pid, start, f)
}

// LockedFields reads an exclusively held PID record. A locked empty file
// means publication is in progress and callers must wait or refuse.
func LockedFields(path string) ([]string, error) {
	f, err := OpenLocked(path)
	if err != nil || f == nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return nil, fmt.Errorf("%s 已持锁，PID 尚未就绪", path)
	}
	return fields, nil
}

// ReadIdentity reads a private record without following redirected paths.
func ReadIdentity(path string) ([]byte, error) {
	f, err := openIdentity(path, os.O_RDONLY)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// ReadIdentityText reads a start token or executable path. A published
// but empty record is invalid, even when the file contains only whitespace.
func ReadIdentityText(path string) (string, error) {
	b, err := ReadIdentity(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(b))
	if value == "" {
		return "", fmt.Errorf("%s 身份记录为空", path)
	}
	return value, nil
}

// WriteIdentity publishes a sidecar or local status under the PID lock.
// Keep the temporary file and rename relative to the same open directory.
func WriteIdentity(path string, data []byte) error {
	dir, err := identityParent(path, true)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	name := filepath.Base(path)
	var st unix.Stat_t
	if err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil {
		if err := checkRegular(&st, true); err != nil {
			return &os.PathError{Op: "write", Path: path, Err: err}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := name + ".tmp." + rand.Text()
	f, err := openRegular(dir, tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err == nil {
		err = unix.Renameat(dir, tmp, dir, name)
	}
	if err != nil {
		unix.Unlinkat(dir, tmp, 0)
	}
	return err
}

// RemoveIdentity removes the checked local status while its PID lock is held.
func RemoveIdentity(path string) error {
	dir, err := identityParent(path, false)
	if err != nil {
		return err
	}
	defer unix.Close(dir)
	return unix.Unlinkat(dir, filepath.Base(path), 0)
}
