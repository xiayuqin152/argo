//go:build linux

package server

import (
	"os"

	"golang.org/x/sys/unix"
)

// evictPageCache drops a file from the page cache.
func evictPageCache(f *os.File) { _ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED) }
