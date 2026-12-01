//go:build !linux && !darwin

package store

import "os"

func sameFileCtime(_, _ os.FileInfo) bool { return false }
