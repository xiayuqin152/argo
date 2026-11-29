//go:build !linux && !darwin

package providers

import "os/exec"

// Normal execution still works. A cancellation without a supported, held
// anchor explicitly reports incomplete cleanup, with no numeric fallback.
func newTaskCleanup(TaskMeta, *exec.Cmd) (*taskCleanup, error) {
	return &taskCleanup{}, nil
}
