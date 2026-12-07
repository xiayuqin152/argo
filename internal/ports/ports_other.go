//go:build !linux && !darwin

package ports

import "loom/internal/procid"

// scanPlatform refuses to invent process data on a platform where Loom has no
// process observation.
func scanPlatform([]int) (map[int][]Listen, error) {
	return nil, ErrUnsupported
}

func scanAll(procid.TreeSnapshot) (map[int][]Listen, error) {
	return nil, ErrUnsupported
}
