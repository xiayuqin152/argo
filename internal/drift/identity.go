package drift

import (
	"fmt"
	"os"
	"runtime"

	"loom/internal/procid"
)

// Proc identifies processes by the file they run. On Linux /proc/<pid>/exe
// still opens a binary that was replaced or pruned, so the comparison is by
// inode; elsewhere it is by the file now at the path the kernel resolved
// for the process (procid.ImagePath): never the path it was started by,
// the install link that always names the newest build (BG60-03).
type Proc struct {
	self os.FileInfo
}

// NewProc describes this process.
func NewProc() (*Proc, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if runtime.GOOS == "linux" {
		info, err = os.Stat("/proc/self/exe")
	}
	if err != nil {
		return nil, err
	}
	return &Proc{self: info}, nil
}

func (p *Proc) Same(pid int) bool {
	if pid == os.Getpid() {
		return true
	}
	if runtime.GOOS == "linux" {
		info, err := os.Stat(fmt.Sprintf("/proc/%d/exe", pid))
		return err == nil && os.SameFile(info, p.self)
	}
	path := procid.ImagePath(pid)
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && os.SameFile(info, p.self)
}

func (p *Proc) Executable(pid int) (string, bool) {
	path := procid.ImagePath(pid)
	if path == "" {
		return "", false
	}
	if runtime.GOOS == "linux" {
		raw, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		return path, err == nil && len(raw) > len(path) // " (deleted)"
	}
	_, err := os.Stat(path)
	return path, os.IsNotExist(err)
}
