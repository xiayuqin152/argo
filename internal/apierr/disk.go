package apierr

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// A write the file system refused for lack of room (ENOSPC, EDQUOT) or
// because it is mounted read-only (EROFS) is the same failure wherever it
// happens (FT47-02): one Chinese summary naming the mount point and what is
// left, code disk_full / disk_readonly, status 507 at every exit.
const (
	codeDiskFull     = "disk_full"
	codeDiskReadOnly = "disk_readonly"
)

// diskCode is the code of a refused write, "" for any other errno.
func diskCode(errno error) string {
	switch {
	case errors.Is(errno, syscall.ENOSPC), errors.Is(errno, syscall.EDQUOT):
		return codeDiskFull
	case errors.Is(errno, syscall.EROFS):
		return codeDiskReadOnly
	}
	return ""
}

// DiskCodeInText is the refused-write code named by a tool's own message
// (git's "fatal: …: No space left on device" or "sha1 file '…' write error.
// Out of diskspace", a ptyd reply carrying Go's "no space left on device"),
// "" when it names none. The texts are strerror(3) in the C locale, which
// is how loomd runs git, in either case, and git's own.
func DiskCodeInText(text string) string {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "no space left on device"), strings.Contains(low, "disk quota exceeded"), strings.Contains(low, "out of diskspace"):
		return codeDiskFull
	case strings.Contains(low, "read-only file system"):
		return codeDiskReadOnly
	}
	return ""
}

// DiskPaths is implemented by errors that know where a refused write may
// have been aimed without being an *fs.PathError: git's message names no
// file, and git writes the work tree, its git directory and a private index
// that may each be on another disk (BG143-01).
type DiskPaths interface {
	DiskPaths() []string
}

// IsDisk reports whether code is one of the refused-write codes.
func IsDisk(code string) bool { return code == codeDiskFull || code == codeDiskReadOnly }

// diskPathsOf are the paths the refused write may have been aimed at.
func diskPathsOf(err error) []string {
	var pe *fs.PathError
	var le *os.LinkError
	var dp DiskPaths
	switch {
	case errors.As(err, &dp):
		return dp.DiskPaths()
	case errors.As(err, &pe):
		return []string{pe.Path}
	case errors.As(err, &le):
		return []string{le.New}
	}
	return nil
}

// disk is the file system holding a path.
type disk struct {
	mount    string
	free     int64 // bytes an unprivileged writer can still use
	known    bool  // free and readOnly were read
	readOnly bool
}

// mountOf is the mount point holding path (the highest ancestor on the same
// device) and what statfs says of it. A path that does not exist yet is
// looked up through its nearest existing parent.
func mountOf(path string) disk {
	if path == "" || !filepath.IsAbs(path) {
		return disk{}
	}
	dir := filepath.Clean(path)
	var st syscall.Stat_t
	for syscall.Stat(dir, &st) != nil {
		parent := filepath.Dir(dir)
		if parent == dir {
			return disk{}
		}
		dir = parent
	}
	// Climb the real path: a symlinked component (macOS /tmp, a home
	// directory linked onto another disk) must not stop the climb early.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	dev := st.Dev
	for dir != "/" {
		parent := filepath.Dir(dir)
		var ps syscall.Stat_t
		if syscall.Stat(parent, &ps) != nil || ps.Dev != dev {
			break
		}
		dir = parent
	}
	var fsst syscall.Statfs_t
	if syscall.Statfs(dir, &fsst) != nil {
		return disk{mount: dir}
	}
	// ST_RDONLY (Linux) and MNT_RDONLY (macOS) are both 1.
	return disk{mount: dir, free: int64(fsst.Bavail) * int64(fsst.Bsize), known: true, readOnly: fsst.Flags&1 != 0}
}

// refusing is the disk of paths that refused the write: the read-only one
// for disk_readonly, the one with the least room for disk_full, the first
// path's when statfs tells nothing.
func refusing(code string, paths []string) disk {
	var pick disk
	for i, p := range paths {
		d := mountOf(p)
		switch {
		case d.mount == "":
		case i == 0 || pick.mount == "":
			pick = d
		case !d.known || !pick.known:
		case code == codeDiskReadOnly && d.readOnly && !pick.readOnly:
			pick = d
		case code == codeDiskFull && d.free < pick.free:
			pick = d
		}
	}
	return pick
}

// diskBody fills the summary, mount and free space of a refused write.
func diskBody(code string, paths []string) (summary, mount string, free *int64) {
	d := refusing(code, paths)
	where := "远程磁盘"
	if d.mount != "" {
		where = "远程 " + d.mount + " 磁盘"
	}
	if code == codeDiskReadOnly {
		return where + "是只读的，这次没有写入", d.mount, nil
	}
	if !d.known {
		return where + "已满，这次没有写入", d.mount, nil
	}
	n := d.free
	return fmt.Sprintf("%s已满（剩余 %s），这次没有写入", where, bytesText(n)), d.mount, &n
}

// bytesText is a size the way the status bar writes it.
func bytesText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	value, suffix := float64(n), ""
	for _, s := range []string{"KB", "MB", "GB", "TB"} {
		value /= unit
		suffix = s
		if value < unit {
			break
		}
	}
	if value >= 100 {
		return fmt.Sprintf("%.0f %s", value, suffix)
	}
	return fmt.Sprintf("%.1f %s", value, suffix)
}
