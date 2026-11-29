package store

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// WithRunLock serializes hook publication and question check-and-reply across
// loomd serve and the separate `loomd hook` processes. Keep the lock file in
// place: state files are atomically replaced and cannot themselves be locked.
// Callers holding an agentRun mutex acquire this lock after that mutex.
func WithRunLock(id string, change func() error) error {
	dir, err := Dir(id)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "events.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close() // releases flock, including when change fails
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		return err
	}
	return change()
}
