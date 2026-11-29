//go:build !linux

package server

import "os"

// evictPageCache has no portable form; off Linux the measurement reads a warm file.
func evictPageCache(*os.File) {}
