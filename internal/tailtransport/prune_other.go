//go:build !linux

package tailtransport

import "os"

func removeIfUnusedExecutable(path string) {
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		_ = os.Remove(path)
	}
}
