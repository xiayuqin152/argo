//go:build linux

package tailtransport

import (
	"errors"
	"os"
	"syscall"
)

// Hold O_WRONLY across unlink so a binary currently executing (ETXTBSY) or
// raced into execve between the check and unlink is never removed.
func removeIfUnusedExecutable(path string) {
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ETXTBSY) {
			return
		}
		return
	}
	defer f.Close()
	_ = os.Remove(path)
}
