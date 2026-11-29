package providers

import (
	"os"
	"runtime"
)

const taskGroupAnchorArg = "_task-group-anchor"

// TaskGroupAnchorCommand is the fixed, no-work child entry point. On Darwin
// the parent closes stdin after registering NOTE_EXIT, then the child exits.
// It runs no supplied command and changes no group/scope.
// Signal authority comes solely from the parent's unreaped child, never argv.
func TaskGroupAnchorCommand(args []string) bool {
	if len(args) != 1 || args[0] != taskGroupAnchorArg {
		return false
	}
	if runtime.GOOS == "darwin" {
		var release [1]byte
		_, _ = os.Stdin.Read(release[:])
	}
	return true
}
