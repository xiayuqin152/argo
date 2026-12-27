//go:build linux

package install

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"loom/internal/binname"
)

// Linux denies write-open with ETXTBSY while any process executes the inode.
// This covers serve, supervisors and orphan ptyd across all state directories,
// even if /proc hides their executable paths. No bytes are written. Holding the
// descriptors until removal also prevents a new exec between this check and
// unlink. A directory can hold the binary under both names (a 1.0.9 install
// that was later given the new name); either one running keeps the version.
func protectVersion(dir string) (release func(), inUse bool, err error) {
	var held []*os.File
	closeAll := func() {
		for _, f := range held {
			_ = f.Close()
		}
	}
	for _, name := range []string{binname.Name, binname.Legacy} {
		// A rollback check can encounter an unrelated sibling of a live
		// binary. Never open a symlink target for writing or wait on a FIFO.
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, syscall.ETXTBSY) {
			closeAll()
			return nil, true, nil
		}
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			closeAll()
			return nil, false, err
		}
		held = append(held, f)
	}
	if len(held) == 0 {
		return nil, false, os.ErrNotExist
	}
	return closeAll, false, nil
}
