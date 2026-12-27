//go:build !linux && !darwin

package procid

import "os"

// HoldsLock cannot establish ownership on unsupported platforms.
func HoldsLock(int, string, *os.File) bool { return false }
