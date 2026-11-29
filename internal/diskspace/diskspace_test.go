package diskspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestMessageNamesTheDirectoryOfAFullWrite(t *testing.T) {
	// /dev/full fails every write with ENOSPC, like a full filesystem.
	f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Skip("/dev/full is not available")
	}
	defer f.Close()
	_, werr := f.Write([]byte("x"))
	if !IsFull(werr) {
		t.Fatalf("write to /dev/full: %v", werr)
	}
	// Wrapping with %w (fetch, vscode) keeps it recognisable.
	msg := Message(fmt.Errorf("下载 x 中断：%w", werr), "")
	if !strings.HasPrefix(msg, "远程磁盘空间不足：/dev 所在分区") || !strings.Contains(msg, "清理空间后重试") {
		t.Fatalf("message = %q", msg)
	}
	if Message(errors.New("connection reset"), "/tmp") != "" {
		t.Fatal("a network error was called a full disk")
	}
	if got := Message(syscall.EDQUOT, ""); got != "远程磁盘空间不足（ENOSPC）。清理空间后重试" {
		t.Fatalf("quota without a path: %q", got)
	}
}

func TestNeedRefusesOnlyWhenTheFilesystemIsTooSmall(t *testing.T) {
	dir := t.TempDir()
	avail, err := Available(filepath.Join(dir, "not", "yet"))
	if err != nil || avail == 0 {
		t.Fatalf("available below a missing path: %d %v", avail, err)
	}
	if err := Need(dir, 1); err != nil {
		t.Fatal(err)
	}
	err = Need(dir, int64(avail)+10<<30)
	if err == nil || !strings.Contains(err.Error(), "只剩") || !strings.Contains(err.Error(), "需要") {
		t.Fatalf("need = %v", err)
	}
	t.Setenv("HOME", filepath.Dir(dir))
	if err := Need(dir, int64(avail)+10<<30); !strings.Contains(err.Error(), "~/"+filepath.Base(dir)) {
		t.Fatalf("home not shortened: %v", err)
	}
}
