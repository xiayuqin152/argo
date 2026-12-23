package devicetools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"loom/internal/paths"
)

// ErrToolBusy is returned by TryAcquireLock when another update for the same
// tool is already in progress in this process or another process.
var ErrToolBusy = errors.New("设备工具正在安装或更新中")

type toolLockEntry struct {
	sem  chan struct{}
	refs int
}

var (
	toolLocksMu sync.Mutex
	toolLocks   = map[string]*toolLockEntry{}
)

// ToolLock represents an exclusive in-process and cross-process update lock
// for one device tool ID. Always acquire ToolLock outside configfile.WithLock.
type ToolLock struct {
	id       string
	lockPath string
	entry    *toolLockEntry
	file     *os.File
	released atomic.Bool
	once     sync.Once
}

func toolLockPath(id string) (string, error) {
	if !component.MatchString(id) {
		return "", fmt.Errorf("插件 ID 无效")
	}
	dir, err := paths.ConfigDir()
	if err != nil {
		return "", err
	}
	// Mirror configfile.WithLock: keep persistent cross-process flock files
	// under ConfigDir alongside config.json.lock, never inside DataDir().
	home := paths.Canonical(filepath.Dir(dir))
	dir = filepath.Join(home, filepath.Base(dir))
	if err := paths.PrivateDir(dir); err != nil {
		return "", err
	}
	return filepath.Join(dir, "devicetools-"+id+".lock"), nil
}

func acquireInProcessLock(ctx context.Context, lockPath string, nonBlocking bool) (*toolLockEntry, error) {
	toolLocksMu.Lock()
	e := toolLocks[lockPath]
	if e == nil {
		e = &toolLockEntry{sem: make(chan struct{}, 1)}
		toolLocks[lockPath] = e
	}
	e.refs++
	toolLocksMu.Unlock()

	dropRef := func() {
		toolLocksMu.Lock()
		e.refs--
		if e.refs == 0 && toolLocks[lockPath] == e {
			delete(toolLocks, lockPath)
		}
		toolLocksMu.Unlock()
	}

	if nonBlocking {
		select {
		case e.sem <- struct{}{}:
			return e, nil
		default:
			dropRef()
			return nil, ErrToolBusy
		}
	}
	select {
	case e.sem <- struct{}{}:
		return e, nil
	case <-ctx.Done():
		dropRef()
		return nil, ctx.Err()
	}
}

func releaseInProcessLock(lockPath string, e *toolLockEntry) {
	<-e.sem
	toolLocksMu.Lock()
	e.refs--
	if e.refs == 0 && toolLocks[lockPath] == e {
		delete(toolLocks, lockPath)
	}
	toolLocksMu.Unlock()
}

// AcquireLock acquires the exclusive per-tool update lock (in-process and
// cross-process flock under ConfigDir), honoring ctx cancellation.
func AcquireLock(ctx context.Context, id string) (*ToolLock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockPath, err := toolLockPath(id)
	if err != nil {
		return nil, err
	}
	entry, err := acquireInProcessLock(ctx, lockPath, false)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseInProcessLock(lockPath, entry)
		return nil, err
	}
	if err := flockFile(ctx, f, false); err != nil {
		_ = f.Close()
		releaseInProcessLock(lockPath, entry)
		return nil, err
	}
	return &ToolLock{id: id, lockPath: lockPath, entry: entry, file: f}, nil
}

// TryAcquireLock attempts to acquire the exclusive per-tool update lock
// without blocking, returning ErrToolBusy if another update holds it.
func TryAcquireLock(id string) (*ToolLock, error) {
	lockPath, err := toolLockPath(id)
	if err != nil {
		return nil, err
	}
	entry, err := acquireInProcessLock(context.Background(), lockPath, true)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		releaseInProcessLock(lockPath, entry)
		return nil, err
	}
	if err := flockFile(context.Background(), f, true); err != nil {
		_ = f.Close()
		releaseInProcessLock(lockPath, entry)
		return nil, err
	}
	return &ToolLock{id: id, lockPath: lockPath, entry: entry, file: f}, nil
}

func flockFile(ctx context.Context, f *os.File, nonBlocking bool) error {
	if nonBlocking {
		for {
			err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				return nil
			}
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				return ErrToolBusy
			}
			return err
		}
	}
	if ctx.Done() == nil {
		for {
			err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
			if !errors.Is(err, syscall.EINTR) {
				return err
			}
		}
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return err
		}
		break
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		for {
			err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			if err == nil {
				return nil
			}
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
				break
			}
			return err
		}
	}
}

// ID returns the locked tool ID.
func (l *ToolLock) ID() string {
	if l == nil || l.released.Load() {
		return ""
	}
	return l.id
}

// Release unlocks the cross-process flock and in-process per-tool lock.
// It never unlinks the lock file so concurrent processes share the same inode.
func (l *ToolLock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		l.released.Store(true)
		if l.file != nil {
			_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
			_ = l.file.Close()
		}
		if l.entry != nil {
			releaseInProcessLock(l.lockPath, l.entry)
		}
	})
}

// InstallArtifact verifies and installs archive for s while holding this lock.
func (l *ToolLock) InstallArtifact(s Spec, archive string, art Artifact) (string, error) {
	if l == nil || l.released.Load() || l.id != s.PublicIDString() {
		return "", fmt.Errorf("未持有设备工具 %s 的安装锁", s.PublicIDString())
	}
	if err := art.Verify(archive); err != nil {
		return "", err
	}
	return s.installVerifiedArtifact(archive)
}
