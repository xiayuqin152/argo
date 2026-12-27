package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// WithRunLock serializes hook publication and question check-and-reply across
// loomd serve and the separate `loomd hook` processes. Keep the lock file in
// place: state files are atomically replaced and cannot themselves be locked.
// Callers holding an agentRun mutex acquire this lock after that mutex.
func WithRunLock(id string, change func() error) error {
	return WithRunLockContext(context.Background(), id, change)
}

// WithRunLockContext lets a request leave the lock wait. Once change starts,
// its result decides whether the write succeeded, even if the caller left.
func WithRunLockContext(ctx context.Context, id string, change func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dir, err := Dir(id)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, "events.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close() // releases flock, including when change fails
	mode := syscall.LOCK_EX
	if ctx.Done() != nil {
		mode |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), mode)
		switch {
		case err == nil:
			if err := ctx.Err(); err != nil {
				return err
			}
			return change()
		case errors.Is(err, syscall.EINTR):
			continue
		case errors.Is(err, syscall.EWOULDBLOCK):
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
		default:
			return err
		}
	}
}
