// Package diskspace turns a full disk into a Chinese sentence that names the
// directory and the free space, for the installers that write large files
// (gateway upgrade, VS Code and rg downloads). A raw "write …: no space left
// on device" tells the user neither where nor how much.
package diskspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// IsFull reports a full disk or an exhausted quota anywhere in err's chain.
func IsFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// Available is what an unprivileged writer may still write on the
// filesystem holding path (df's "Avail"). A path that does not exist yet is
// measured at its nearest existing parent.
func Available(path string) (uint64, error) {
	path = filepath.Clean(path)
	for {
		var st syscall.Statfs_t
		err := syscall.Statfs(path, &st)
		if err == nil {
			return st.Bavail * uint64(st.Bsize), nil
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, syscall.ENOENT) || parent == path {
			return 0, err
		}
		path = parent
	}
}

// Need refuses before writing when dir's filesystem has less than need
// bytes. An unreadable filesystem is not a refusal: the write itself will
// then report what is wrong.
func Need(dir string, need int64) error {
	avail, err := Available(dir)
	if err != nil || need <= 0 || avail >= uint64(need) {
		return nil
	}
	return fmt.Errorf("远程磁盘空间不足：%s 所在分区只剩 %s，需要 %s。清理空间后重试", display(dir), mb(int64(avail), false), mb(need, true))
}

// Message describes a full-disk error with the directory it hit, or "" when
// err is not one. dir is used when the error carries no path.
func Message(err error, dir string) string {
	if !IsFull(err) {
		return ""
	}
	var pe *fs.PathError
	if errors.As(err, &pe) && pe.Path != "" {
		dir = filepath.Dir(pe.Path)
	}
	if dir == "" {
		return "远程磁盘空间不足（ENOSPC）。清理空间后重试"
	}
	if avail, aerr := Available(dir); aerr == nil {
		return fmt.Sprintf("远程磁盘空间不足：%s 所在分区只剩 %s。清理空间后重试", display(dir), mb(int64(avail), false))
	}
	return fmt.Sprintf("远程磁盘空间不足：%s 所在分区已满。清理空间后重试", display(dir))
}

// display shortens the home directory to ~ so the sentence stays readable.
func display(dir string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return dir
	}
	rel, err := filepath.Rel(home, dir)
	switch {
	case err != nil || rel == ".." || strings.HasPrefix(rel, "../"):
		return dir
	case rel == ".":
		return "~"
	}
	return "~/" + rel
}

// mb rounds free space down and a requirement up, so the two never read as
// equal while the write would still fail.
func mb(n int64, up bool) string {
	if n < 0 {
		n = 0
	}
	if up {
		n += 1<<20 - 1
	}
	return fmt.Sprintf("%d MB", n>>20)
}
