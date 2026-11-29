//go:build darwin

package worktreesetup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func platformCloneRegularFile(root *os.Root, rel, realSrc string, _ os.FileMode) error {
	srcDir, err := os.Open(filepath.Dir(realSrc))
	if err != nil {
		return err
	}
	defer srcDir.Close()
	dstDir, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer dstDir.Close()
	if err := unix.Clonefileat(int(srcDir.Fd()), filepath.Base(realSrc), int(dstDir.Fd()), filepath.Base(rel), 0); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return os.ErrExist
		}
		return fmt.Errorf("%w：%v", errCloneUnsupported, err)
	}
	return nil
}

func createSharedLink(root *os.Root, rel, target string) error {
	dir, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := unix.Symlinkat(target, int(dir.Fd()), filepath.Base(rel)); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return os.ErrExist
		}
		return err
	}
	return nil
}

func readSharedLink(root *os.Root, rel string) (string, error) {
	dir, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return "", err
	}
	defer dir.Close()
	return readlinkAt(int(dir.Fd()), filepath.Base(rel))
}

func readlinkAt(dirfd int, name string) (string, error) {
	for size := 256; size <= 1<<20; size *= 2 {
		buf := make([]byte, size)
		n, err := unix.Readlinkat(dirfd, name, buf)
		if err != nil {
			return "", err
		}
		if n < len(buf) {
			return string(buf[:n]), nil
		}
	}
	return "", fmt.Errorf("符号链接目标过长")
}

func removeSharedLink(root *os.Root, rel, expected string) error {
	dir, err := root.Open(filepath.Dir(rel))
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(rel)
	target, err := readlinkAt(int(dir.Fd()), name)
	if err != nil {
		return err
	}
	if filepath.Clean(target) != filepath.Clean(expected) {
		return fmt.Errorf("共享软链 %s 的目标已改变，保留不删", rel)
	}
	return unix.Unlinkat(int(dir.Fd()), name, 0)
}
