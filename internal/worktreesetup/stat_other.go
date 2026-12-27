//go:build !linux && !darwin

package worktreesetup

import "os"

func setupFileMeta(os.FileInfo) (uint32, uint32, int64, int64, bool) {
	return 0, 0, 0, 0, false
}
