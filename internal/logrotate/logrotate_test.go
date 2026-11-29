package logrotate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func size(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func TestRotatesBySizeAndKeepsFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	w, err := Open(path, Options{MaxSize: 100, Files: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	line := strings.Repeat("a", 39) + "\n" // 40 bytes
	for i := 0; i < 20; i++ {
		if _, err := w.Write([]byte(line)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{path, path + ".1", path + ".2"} {
		if s := size(t, p); s > 100 || s == 0 {
			t.Fatalf("%s: %d bytes", p, s)
		}
	}
	if _, err := os.Stat(path + ".3"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a fourth file exists: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0600 {
		t.Fatalf("mode %v", info.Mode())
	}
	if got := Files(path, Options{Files: 3}); len(got) != 3 || got[0] != path+".2" || got[2] != path {
		t.Fatalf("Files: %v", got)
	}
}

func TestOversizedRecordDoesNotLoop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	big := []byte(strings.Repeat("b", 500) + "\n")
	for i := 0; i < 3; i++ {
		if err := Append(path, big, Options{MaxSize: 100, Files: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if s := size(t, path); s != int64(len(big)) {
		t.Fatalf("current file %d bytes", s)
	}
}

// Many processes append through Append at once (like concurrent `loomd
// hook`s): no record is lost or split while the log rotates.
func TestAppendAcrossProcesses(t *testing.T) {
	if os.Getenv("LOGROTATE_CHILD") != "" {
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	const procs, each = 6, 200
	var wg sync.WaitGroup
	for p := 0; p < procs; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			cmd := exec.Command(os.Args[0], "-test.run=^TestAppendChild$")
			cmd.Env = append(os.Environ(), "LOGROTATE_CHILD="+path, fmt.Sprintf("LOGROTATE_ID=%d", p))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("child %d: %v %s", p, err, out)
			}
		}(p)
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, f := range Files(path, Options{Files: 50}) {
		b, _ := os.ReadFile(f)
		if len(b) > 4000 {
			t.Fatalf("%s has %d bytes: a writer kept writing to a rotated file", f, len(b))
		}
		// Only a full file is rotated: a writer that missed another
		// process's rotation would rotate the fresh file again.
		if f != path && len(b) < 4000-40 {
			t.Fatalf("%s rotated at %d bytes", f, len(b))
		}
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if !strings.HasPrefix(l, "rec ") || len(l) != 39 {
				t.Fatalf("split record %q in %s", l, f)
			}
			seen[strings.TrimRight(l, ".")] = true
		}
	}
	if len(seen) != procs*each {
		t.Fatalf("%d records, want %d", len(seen), procs*each)
	}
}

func TestAppendChild(t *testing.T) {
	path := os.Getenv("LOGROTATE_CHILD")
	if path == "" {
		t.Skip("helper")
	}
	// Even children use Append, odd ones keep one Writer open: both must
	// notice a rotation done by another process.
	o := Options{MaxSize: 4000, Files: 50}
	w, err := Open(path, o)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i := 0; i < 200; i++ {
		rec := fmt.Sprintf("rec %s %d ", os.Getenv("LOGROTATE_ID"), i)
		rec += strings.Repeat(".", 40-len(rec)-1) + "\n"
		if strings.Trim("02468", os.Getenv("LOGROTATE_ID")) != "02468" {
			err = Append(path, []byte(rec), o)
		} else {
			_, err = w.Write([]byte(rec))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// /dev/full fails every write with ENOSPC.
func TestNoSpaceIsReported(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("no /dev/full")
	}
	// The log's lock lives next to the log, so use a private directory and
	// point the log at /dev/full through a symlink.
	path := filepath.Join(t.TempDir(), "full.log")
	if err := os.Symlink("/dev/full", path); err != nil {
		t.Fatal(err)
	}
	err := Append(path, []byte("x\n"), Options{})
	var we *WriteError
	if !errors.As(err, &we) || !IsNoSpace(err) || !strings.Contains(err.Error(), "磁盘空间已满（ENOSPC）") || !strings.Contains(err.Error(), path) {
		t.Fatalf("Append to a full disk: %v", err)
	}
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var reported []error
	w.OnError(func(err error) { reported = append(reported, err) })
	for i := 0; i < 3; i++ {
		if _, err := w.Write([]byte("y\n")); !IsNoSpace(err) {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if len(reported) != 1 || !IsNoSpace(w.Err()) {
		t.Fatalf("OnError calls %v, Err %v", reported, w.Err())
	}
	// The sink keeps a child's pipe draining but still records the error.
	if n, err := w.Sink().Write([]byte("zz")); n != 2 || err != nil || !IsNoSpace(w.Err()) {
		t.Fatalf("sink: %d %v %v", n, err, w.Err())
	}
}

func TestTailAcrossRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	o := Options{MaxSize: 60, Files: 3}
	w, _ := Open(path, o)
	for i := 0; i < 12; i++ {
		fmt.Fprintf(w, "line %02d\n", i) // 8 bytes
	}
	w.Close()
	got, err := Tail(path, 10, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 10 || got[0] != "line 02" || got[9] != "line 11" {
		t.Fatalf("tail: %q", got)
	}
	if _, err := Tail(filepath.Join(t.TempDir(), "none"), 5, o); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing log: %v", err)
	}
}

func TestFollowAcrossRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	o := Options{MaxSize: 30, Files: 3}
	w, _ := Open(path, o)
	defer w.Close()
	fmt.Fprintln(w, "before")
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	go func() {
		Follow(ctx, path, 20*time.Millisecond, func(l string) {
			mu.Lock()
			got = append(got, l)
			mu.Unlock()
		})
		close(done)
	}()
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < 8; i++ {
		fmt.Fprintf(w, "after %d\n", i)
		time.Sleep(40 * time.Millisecond)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 8 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	want := []string{"after 0", "after 1", "after 2", "after 3", "after 4", "after 5", "after 6", "after 7"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("followed %q", got)
	}
}

// TakeOverStd: what the process writes to fd 2 directly (as the runtime
// does for a panic) lands in the log and is rotated by the size watch.
//
// The child waits after every write until the watcher has brought the log
// back under MaxSize, so how far a rotated file overshoots depends on the
// line length, not on how quickly the watcher goroutine gets scheduled (a
// loaded machine delays it by whole seconds). The panic trace is longer than
// MaxSize, so the watcher may rotate it away before the process exits: the
// panic must be somewhere in the log files, not necessarily in the current one.
func TestTakeOverStdRotatesDirectWrites(t *testing.T) {
	if os.Getenv("LOGROTATE_STD") != "" {
		path := os.Getenv("LOGROTATE_STD")
		os.WriteFile(path, nil, 0600)
		f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
		dupTo(int(f.Fd()), 2) // as a spawner would
		w, err := TakeOverIfStderr(path, Options{MaxSize: 200, Files: 3, CheckEvery: 20 * time.Millisecond})
		if err != nil || w == nil {
			fmt.Fprintln(os.Stdout, "no takeover", err)
			os.Exit(3)
		}
		for i := 0; i < 30; i++ {
			fmt.Fprintf(os.Stderr, "direct %02d %s\n", i, strings.Repeat("x", 20))
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if info, err := os.Stat(path); err == nil && info.Size() <= 200 {
					break
				}
				if time.Now().After(deadline) {
					fmt.Fprintln(os.Stdout, "the size watch never rotated the log")
					os.Exit(4)
				}
			}
		}
		panic("boom-in-child")
	}
	path := filepath.Join(t.TempDir(), "std.log")
	cmd := exec.Command(os.Args[0], "-test.run=^TestTakeOverStdRotatesDirectWrites$")
	cmd.Env = append(os.Environ(), "LOGROTATE_STD="+path)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 2 {
		t.Fatalf("child did not panic (exit %v): %s", err, out)
	}
	var panicIn string
	rotated := 0
	for _, name := range []string{path, path + ".1", path + ".2"} {
		b, err := os.ReadFile(name)
		if err != nil {
			continue
		}
		if name != path {
			rotated++
		}
		if strings.Contains(string(b), "panic: boom-in-child") {
			panicIn = name
			continue
		}
		// A file that holds only direct lines was rotated at the first look
		// after it passed MaxSize, so it is at most one line past it.
		if name != path && len(b) > 200+100 {
			t.Fatalf("rotated file %s has %d bytes", name, len(b))
		}
	}
	if panicIn == "" {
		t.Fatalf("panic is in none of the log files (child output %q)", out)
	}
	if rotated == 0 {
		t.Fatalf("never rotated")
	}
	// Run from a terminal (stderr not the log), nothing is taken over.
	if w, err := TakeOverIfStderr(path, Options{}); w != nil || err != nil {
		t.Fatalf("took over a foreign stderr: %v %v", w, err)
	}
}

// The path lock is what keeps another process from rotating between a
// writer's openLog and its flock; it must be exclusive and released.
func TestPathLockIsExclusive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	a, err := openPathLock(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := openPathLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	defer b.Close()
	if err := syscall.Flock(int(a.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(b.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		t.Fatal("a second writer acquired the path lock")
	}
	if err := syscall.Flock(int(a.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(b.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("the lock was not released: %v", err)
	}
}

// A symlink planted at the predictable lock name must be refused, not
// followed into a file chosen by another local user.
func TestPathLockRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.log")
	target := filepath.Join(dir, "elsewhere")
	if err := os.WriteFile(target, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, lockPath(path)); err != nil {
		t.Fatal(err)
	}
	w, err := Open(path, Options{})
	if err == nil {
		w.Close()
		t.Fatal("Open followed the symlinked lock")
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("symlinked lock: %v", err)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "keep" {
		t.Fatalf("lock target changed: %q %v", b, err)
	}
}

// The hidden lock is not a log: rotation, listing and cleanup never touch it.
func TestPathLockIsNotALogFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "x.log")
	w, err := Open(path, Options{MaxSize: 50, Files: 2})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := w.Write([]byte(strings.Repeat("x", 40) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	files := Files(path, Options{Files: 10})
	if len(files) == 0 {
		t.Fatal("no rotated log files")
	}
	for _, f := range files {
		if strings.HasSuffix(f, ".lock") {
			t.Fatalf("Files listed the lock: %v", files)
		}
	}
	if _, err := os.Stat(lockPath(path)); err != nil {
		t.Fatalf("rotation removed the lock: %v", err)
	}
}

// A write takes the path lock: while another description holds it the write
// must not reach the file. This is the integration that serializes
// open/rotate/write across processes.
func TestWriteTakesThePathLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.log")
	w, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	held, err := openPathLock(path)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := w.Write([]byte("late\n"))
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("Write ran while the path lock was held: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := syscall.Flock(int(held.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Write did not resume after the path lock was released")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "late\n" {
		t.Fatalf("write after unlock: %q %v", b, err)
	}
}
