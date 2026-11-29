//go:build darwin

package install

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
	"loom/internal/procid"
)

// Darwin has no Linux executable write lock; keep every same-user running
// version found through the kernel, and skip pruning if identity is unreadable.
func protectVersion(dir string) (release func(), inUse bool, err error) {
	all, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, false, err
	}
	for _, p := range all {
		if p.Eproc.Ucred.Uid != uint32(os.Getuid()) {
			continue
		}
		pid := int(p.Proc.P_pid)
		start := procid.Start(pid)
		if start == "" {
			continue
		}
		exe := procid.Executable(pid)
		if exe == "" && procid.Start(pid) == start {
			return nil, false, fmt.Errorf("cannot read executable for live same-user pid %d", pid)
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(exe))
		if err == nil && parent == dir {
			return nil, true, nil
		}
	}
	return func() {}, false, nil
}
