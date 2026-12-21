package procid

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

func TestHoldsLockRequiresTheExclusiveDescription(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.pid")
	open := func() *os.File {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	owner, other := open(), open()
	child := exec.Command("sleep", "30")
	child.ExtraFiles = []*os.File{owner}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	pid := child.Process.Pid
	start := Start(pid)
	lock := func(f *os.File, how int) {
		t.Helper()
		if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
	}
	lock(other, syscall.LOCK_EX)
	if HoldsLock(pid, start, other) {
		t.Fatal("child only has an unlocked descriptor for the same inode")
	}
	lock(other, syscall.LOCK_UN)
	lock(owner, syscall.LOCK_SH)
	if HoldsLock(pid, start, other) {
		t.Fatal("shared cleanup lock identified as a running service")
	}
	lock(owner, syscall.LOCK_EX)
	if !HoldsLock(pid, start, other) || HoldsLock(pid, "stale", other) {
		t.Fatal("exclusive ownership did not match the child's start token")
	}
}
