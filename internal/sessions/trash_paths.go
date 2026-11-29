//go:build linux || darwin

package sessions

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// A record's parent is opened beneath a trusted home/trash root without
// following symlinks. Every file operation uses this fd, never its display path.
type recordRoot struct {
	file *os.File
	path string
}

type recordPath struct {
	root   *recordRoot
	parent *os.File
	rel    string
	path   string
	owner  *os.File // pinned parent of a private directory created by this move
}

func openRecordRoot(path string) (*recordRoot, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	fd, err := unix.Open(canonical, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return &recordRoot{os.NewFile(uintptr(fd), canonical), canonical}, nil
}

func (r *recordRoot) close() { r.file.Close() }

func openRecordDir(root *recordRoot, rel string) (*os.File, error) {
	fd, err := unix.Openat(int(root.file.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if rel != "." {
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			next, openErr := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			unix.Close(fd)
			if openErr != nil {
				if errors.Is(openErr, unix.ELOOP) || errors.Is(openErr, unix.ENOTDIR) {
					return nil, ErrUnownedRecord
				}
				return nil, openErr
			}
			fd = next
		}
	}
	return os.NewFile(uintptr(fd), filepath.Join(root.path, rel)), nil
}

func openRecordPath(root *recordRoot, path string) (recordPath, error) {
	rel, err := filepath.Rel(root.path, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return recordPath{}, ErrUnownedRecord
	}
	parent, err := openRecordDir(root, filepath.Dir(rel))
	if err != nil {
		return recordPath{}, err
	}
	return recordPath{root: root, parent: parent, rel: rel, path: path}, nil
}

func (p recordPath) close()       { p.parent.Close() }
func (p recordPath) base() string { return filepath.Base(p.rel) }

// The second lookup reports a changed parent explicitly. The pinned fd used
// by the syscall is the boundary: a later path swap cannot redirect it.
func (p recordPath) checkParent() error {
	current, err := openRecordDir(p.root, filepath.Dir(p.rel))
	if err != nil {
		return errors.Join(ErrUnownedRecord, err)
	}
	defer current.Close()
	want, err := p.parent.Stat()
	if err != nil {
		return err
	}
	got, err := current.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(want, got) {
		return ErrUnownedRecord
	}
	return nil
}

func (p recordPath) open(flags int, mode uint32) (*os.File, error) {
	fd, err := unix.Openat(int(p.parent.Fd()), p.base(), flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return nil, &os.PathError{Op: "openat", Path: p.path, Err: err}
	}
	return os.NewFile(uintptr(fd), p.path), nil
}

func (p recordPath) exists() (bool, error) {
	var st unix.Stat_t
	err := unix.Fstatat(int(p.parent.Fd()), p.base(), &st, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (p recordPath) remove() error {
	return unix.Unlinkat(int(p.parent.Fd()), p.base(), 0)
}

func (p recordPath) removeParent() error {
	if p.owner != nil {
		return unix.Unlinkat(int(p.owner.Fd()), filepath.Base(filepath.Dir(p.rel)), unix.AT_REMOVEDIR)
	}
	if err := p.checkParent(); err != nil {
		return err
	}
	grand, err := openRecordDir(p.root, filepath.Dir(filepath.Dir(p.rel)))
	if err != nil {
		return err
	}
	defer grand.Close()
	return unix.Unlinkat(int(grand.Fd()), filepath.Base(filepath.Dir(p.rel)), unix.AT_REMOVEDIR)
}

func (p recordPath) claim(name string) (recordPath, error) {
	if err := p.checkParent(); err != nil {
		return recordPath{}, err
	}
	if err := unix.Mkdirat(int(p.parent.Fd()), name, 0700); err != nil {
		return recordPath{}, err
	}
	claim, err := openRecordPath(p.root, filepath.Join(filepath.Dir(p.path), name, "record.jsonl"))
	if err != nil {
		_ = unix.Unlinkat(int(p.parent.Fd()), name, unix.AT_REMOVEDIR)
	} else {
		claim.owner = p.parent
	}
	return claim, err
}

var trashRenameRecord = renameRecord

func renameRecord(source, destination recordPath) error {
	if err := source.checkParent(); err != nil {
		return err
	}
	if err := destination.checkParent(); err != nil {
		return err
	}
	err := renameRecordAt(int(source.parent.Fd()), source.base(), int(destination.parent.Fd()), destination.base())
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%w：%s", ErrTrashDestinationExists, destination.path)
	}
	return err
}
