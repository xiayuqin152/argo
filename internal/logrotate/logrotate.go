// Package logrotate writes loomd's logs with size-based rotation
// (docs/api.md v1.22 #15): a file grows to MaxSize, then path.1 … path.N-1
// shift by one and a new path starts, so a log never takes more than
// MaxSize × Files. Rotation is safe across processes: every write holds an
// flock on the file it writes and reopens the path when another process
// has rotated it meanwhile. Write errors are returned as *WriteError, which
// names a full disk (ENOSPC) as such.
package logrotate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// Defaults of api.md: 10 MiB × 3 files (the current one and two old ones).
const (
	DefaultMaxSize = 10 << 20
	DefaultFiles   = 3
	// DefaultCheckEvery is how often a writer that owns stdout/stderr
	// (TakeOverStd) looks at the size of what was written past it.
	DefaultCheckEvery = 2 * time.Second
)

// Options bound a log; zero values take the defaults.
type Options struct {
	MaxSize    int64
	Files      int // at least 2: the current file and one old one
	CheckEvery time.Duration
}

func (o Options) withDefaults() Options {
	if o.MaxSize <= 0 {
		o.MaxSize = DefaultMaxSize
	}
	if o.Files < 2 {
		o.Files = DefaultFiles
	}
	if o.CheckEvery <= 0 {
		o.CheckEvery = DefaultCheckEvery
	}
	return o
}

// WriteError is a failed log write or rotation.
type WriteError struct {
	Path string
	Err  error
}

func (e *WriteError) Error() string {
	if errors.Is(e.Err, syscall.ENOSPC) {
		return fmt.Sprintf("写入日志 %s 失败：磁盘空间已满（ENOSPC）", e.Path)
	}
	return fmt.Sprintf("写入日志 %s 失败：%v", e.Path, e.Err)
}

func (e *WriteError) Unwrap() error { return e.Err }

// IsNoSpace reports whether err is a full disk.
func IsNoSpace(err error) bool { return errors.Is(err, syscall.ENOSPC) }

// Name is the i-th file of the log: path itself for 0, path.i otherwise.
func Name(path string, i int) string {
	if i == 0 {
		return path
	}
	return path + "." + strconv.Itoa(i)
}

// Files lists the existing files of the log, oldest first.
func Files(path string, o Options) []string {
	o = o.withDefaults()
	var out []string
	for i := o.Files - 1; i >= 0; i-- {
		if _, err := os.Stat(Name(path, i)); err == nil {
			out = append(out, Name(path, i))
		}
	}
	return out
}

// Writer is an open log. It is safe for concurrent use.
type Writer struct {
	path string
	o    Options

	mu      sync.Mutex
	f       *os.File
	lk      *os.File // per-path lock serializing open/rotate/write across processes
	std     bool     // fds 1 and 2 follow f (TakeOverStd)
	stop    chan struct{}
	err     error
	onError func(error)
	closed  bool
}

// Open opens (creating, mode 0600) the log at path for appending. It also
// opens the per-path lock; a lock that cannot be opened is an error, never a
// silent downgrade to the unlocked protocol.
func Open(path string, o Options) (*Writer, error) {
	w := &Writer{path: path, o: o.withDefaults()}
	lk, err := openPathLock(path)
	if err != nil {
		return nil, &WriteError{path, err}
	}
	f, err := openLog(path)
	if err != nil {
		lk.Close()
		return nil, &WriteError{path, err}
	}
	w.f, w.lk = f, lk
	return w, nil
}

// lockPath is the cross-process lock for a log: a hidden file next to the log,
// in the log's private directory (loom's state directories are 0700). It is
// never a log file: Name, Files, shift and the readers only look at
// path and path.N, so rotation, cleanup and listings never see it.
func lockPath(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".lock")
}

// openPathLock opens the per-path lock. O_NOFOLLOW refuses a symlink planted
// at the predictable name, and O_CLOEXEC keeps the descriptor out of terminal
// children. The log's directory is private, so no other local user can create
// the file or hold this lock.
func openPathLock(path string) (*os.File, error) {
	p := lockPath(path)
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, fmt.Errorf("打开日志锁 %s：%w", p, err)
	}
	return f, nil
}

func openLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
}

// Path is the log's current file.
func (w *Writer) Path() string { return w.path }

// OnError is called (outside the lock, from the writing goroutine) when a
// write fails after the previous one succeeded, so a full disk is reported
// once and not on every line.
func (w *Writer) OnError(fn func(error)) {
	w.mu.Lock()
	w.onError = fn
	w.mu.Unlock()
}

// Err is the error of the last write, nil when it succeeded.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// Write appends p, rotating first when p would take the file past MaxSize.
func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.writeLocked(p)
	was := w.err
	w.err = err
	fn := w.onError
	w.mu.Unlock()
	if err != nil && was == nil && fn != nil {
		fn(err)
	}
	return n, err
}

func (w *Writer) writeLocked(p []byte) (int, error) {
	if w.closed {
		return 0, &WriteError{w.path, os.ErrClosed}
	}
	// One path lock serializes open, rotation and write across processes.
	// Without it another writer can rotate between openLog and the file
	// flock; under many concurrent appenders one writer may then lose that
	// race enough times to hit lockCurrent's retry bound and fail its append.
	// Binaries from before this lock still write the same file without it;
	// the inode check and retry in lockCurrent keep that mixed-version case
	// working.
	if err := syscall.Flock(int(w.lk.Fd()), syscall.LOCK_EX); err != nil {
		return 0, &WriteError{w.path, err}
	}
	defer syscall.Flock(int(w.lk.Fd()), syscall.LOCK_UN) //nolint:errcheck
	// Rotation closes the old file and drops its flock. Another process can
	// fill or rotate the new file before this writer reacquires it, so the
	// size condition must be re-evaluated on every actual current file until
	// a locked file needs no rotation. A single rotate/relock is not enough.
	for {
		if err := w.lockCurrent(); err != nil {
			return 0, err
		}
		rotated, err := w.rotateIfNeeded(int64(len(p)))
		if err != nil {
			syscall.Flock(int(w.f.Fd()), syscall.LOCK_UN)
			return 0, err
		}
		if rotated {
			continue
		}
		break
	}
	n, err := w.f.Write(p)
	syscall.Flock(int(w.f.Fd()), syscall.LOCK_UN)
	if err != nil {
		return n, &WriteError{w.path, err}
	}
	return n, nil
}

// lockCurrent takes the flock of the file at path, reopening it when
// another process rotated the log since w.f was opened.
func (w *Writer) lockCurrent() error {
	for range 8 {
		if err := syscall.Flock(int(w.f.Fd()), syscall.LOCK_EX); err != nil {
			return &WriteError{w.path, err}
		}
		held, err1 := w.f.Stat()
		now, err2 := os.Stat(w.path)
		if err1 == nil && err2 == nil && os.SameFile(held, now) {
			return nil
		}
		syscall.Flock(int(w.f.Fd()), syscall.LOCK_UN)
		if err := w.reopen(); err != nil {
			return err
		}
	}
	return &WriteError{w.path, errors.New("日志文件反复被替换")}
}

func (w *Writer) reopen() error {
	f, err := openLog(w.path)
	if err != nil {
		return &WriteError{w.path, err}
	}
	if w.std {
		if err := dupStd(f); err != nil {
			f.Close()
			return &WriteError{w.path, err}
		}
	}
	w.f.Close()
	w.f = f
	return nil
}

// rotateIfNeeded runs with the flock of w.f held. A file that is still
// empty is never rotated, so one oversized write cannot rotate forever.
func (w *Writer) rotateIfNeeded(adding int64) (bool, error) {
	info, err := w.f.Stat()
	if err != nil {
		return false, &WriteError{w.path, err}
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || info.Size()+adding <= w.o.MaxSize {
		return false, nil
	}
	if err := shift(w.path, w.o.Files); err != nil {
		return false, &WriteError{w.path, err}
	}
	// The old fd keeps its lock until reopen closes it; writers of other
	// processes that were waiting for it then see a new file at path.
	return true, w.reopen()
}

// shift renames path.N-2 → path.N-1 … path → path.1.
func shift(path string, files int) error {
	for i := files - 1; i >= 1; i-- {
		err := os.Rename(Name(path, i-1), Name(path, i))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// TakeOverStd points fds 1 and 2 of this process at the log, also after
// each rotation, so whatever the process prints — the Go runtime's panic
// and fatal error reports included — lands in the current file. A goroutine
// rotates the log every CheckEvery when those direct writes took it past
// MaxSize.
func (w *Writer) TakeOverStd() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.std {
		return nil
	}
	if err := dupStd(w.f); err != nil {
		return &WriteError{w.path, err}
	}
	w.std = true
	w.stop = make(chan struct{})
	go w.watch(w.stop)
	return nil
}

func dupStd(f *os.File) error {
	for _, fd := range []int{1, 2} {
		if err := dupTo(int(f.Fd()), fd); err != nil {
			return err
		}
	}
	return nil
}

func (w *Writer) watch(stop chan struct{}) {
	t := time.NewTicker(w.o.CheckEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			w.Write(nil) // rotates when the file is past MaxSize
		}
	}
}

// Close stops the size watch and closes the file. Fds 1 and 2 keep
// pointing at it after TakeOverStd.
func (w *Writer) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.stop != nil {
		close(w.stop)
	}
	return errors.Join(w.f.Close(), w.lk.Close())
}

// Sink is w for a child process's output: it never fails, so the copy from
// the child's pipe keeps draining (a failing writer would stop the copy and
// block or kill the child); errors still reach Err and OnError.
func (w *Writer) Sink() *Sink { return &Sink{w} }

// Sink is Writer.Sink.
type Sink struct{ w *Writer }

func (s *Sink) Write(p []byte) (int, error) {
	s.w.Write(p)
	return len(p), nil
}

// Append writes data to the log at path in one call (open, rotate when
// needed, write, close): for processes that log one record and exit, like
// `loomd hook`. data should be one whole record, so a rotation never splits
// it.
func Append(path string, data []byte, o Options) error {
	w, err := Open(path, o)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	if cerr := w.Close(); err == nil && cerr != nil {
		err = &WriteError{path, cerr}
	}
	return err
}

// TakeOverIfStderr calls TakeOverStd on the log at path when this
// process's stderr already is that file, i.e. when the spawner pointed it
// there (ptyd, the VS Code supervisor, task runners). Run by hand from a
// terminal it does nothing. The returned writer is nil then.
func TakeOverIfStderr(path string, o Options) (*Writer, error) {
	stderr, err := os.Stderr.Stat()
	if err != nil {
		return nil, nil
	}
	target, err := os.Stat(path)
	if err != nil || !os.SameFile(stderr, target) {
		return nil, nil
	}
	w, err := Open(path, o)
	if err != nil {
		return nil, err
	}
	if err := w.TakeOverStd(); err != nil {
		w.Close()
		return nil, err
	}
	return w, nil
}
