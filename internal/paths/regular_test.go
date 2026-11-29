package paths

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOpenRegular(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	os.WriteFile(file, []byte("x"), 0600)
	f, err := OpenRegular(file, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := os.Symlink(file, filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRegular(filepath.Join(dir, "l"), os.O_RDONLY, 0); err == nil {
		t.Fatal("symlink followed")
	}
	if _, err := OpenRegular(dir, os.O_RDONLY, 0); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("dir: %v", err)
	}
}

// 审计 #1：FIFO 不能阻塞打开（读端和写端）。
func TestOpenRegularRefusesFIFOWithoutBlocking(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, flags := range []int{os.O_RDONLY, os.O_WRONLY | os.O_APPEND | os.O_CREATE} {
		done := make(chan error, 1)
		go func() { _, err := OpenRegular(fifo, flags, 0644); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Fatalf("flags %x: FIFO opened", flags)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("flags %x: OpenRegular blocked on a FIFO", flags)
		}
	}
}
