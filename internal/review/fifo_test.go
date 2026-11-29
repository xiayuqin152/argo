package review

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"loom/internal/workspace"
)

// 审计 #1：工作区内的 FIFO 让 fileLines 立即报错，而不是阻塞在 open。
func TestFileLinesRefusesFIFO(t *testing.T) {
	root := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	ws := workspace.Workspace{Roots: []workspace.Root{{Path: root, Kind: "folder"}}}
	done := make(chan error, 1)
	go func() { _, err := fileLines(context.Background(), ws, root, "", "pipe"); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, errInvalid) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fileLines blocked on the FIFO")
	}
}
