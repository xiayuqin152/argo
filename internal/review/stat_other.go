//go:build !linux && !darwin

package review

import "os"

func sameFileCtime(_, _ os.FileInfo) bool { return false }
