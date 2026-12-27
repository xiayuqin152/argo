//go:build darwin

package install

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"loom/internal/procid"
)

var (
	listDarwinProcs = func() ([]unix.KinfoProc, error) {
		return unix.SysctlKinfoProcSlice("kern.proc.all")
	}
	darwinProcStart     = procid.Start
	darwinProcImagePath = procid.ImagePath
)

// Darwin has no Linux executable write lock; keep every same-user running
// version found through the kernel, and skip pruning if identity is unreadable.
func protectVersion(dir string) (release func(), inUse bool, err error) {
	if dir == "" {
		return nil, false, os.ErrNotExist
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, false, err
	}
	realDir, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return nil, false, err
	}
	all, err := listDarwinProcs()
	if err != nil {
		return nil, false, err
	}
	uid := uint32(os.Getuid())
	for _, p := range all {
		if p.Eproc.Ucred.Uid != uid {
			continue
		}
		pid := int(p.Proc.P_pid)
		start := darwinProcStart(pid)
		if start == "" {
			continue
		}
		exe := darwinProcImagePath(pid)
		if exe == "" {
			if darwinProcStart(pid) == start {
				return nil, false, fmt.Errorf("cannot read executable for live same-user pid %d", pid)
			}
			continue
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(exe))
		if err == nil && parent == realDir {
			return nil, true, nil
		}
	}
	return func() {}, false, nil
}
