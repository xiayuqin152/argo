//go:build !linux && !darwin

package statefile

import "os"

func manifestFileIdentity(os.FileInfo) (uint64, uint64, int64, bool) {
	return 0, 0, 0, false
}
