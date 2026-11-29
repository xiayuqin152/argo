package checkpoints

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/apierr"
	"loom/internal/testdisk"
)

// FT47-02: git refusing to write a checkpoint on a full disk is disk_full
// with the repository's mount; any other git failure keeps the caller's
// prefix and puts git's stderr in the detail.
func TestGitErrorInTheErrorResponse(t *testing.T) {
	repo := t.TempDir()
	full := &gitError{args: []string{"write-tree"}, dir: repo, err: errors.New("exit status 128"), stderr: "error: unable to write new index file: No space left on device"}
	b := apierr.BodyOf(fmt.Errorf("创建检查点失败：%w", full))
	if b.Code != "disk_full" || b.Mount == "" || b.Free == nil || b.Detail != full.Error() {
		t.Fatalf("disk full: %+v", b)
	}
	other := &gitError{args: []string{"write-tree"}, dir: repo, err: errors.New("exit status 128"), stderr: "fatal: bad object HEAD"}
	b = apierr.BodyOf(fmt.Errorf("没有仓库能创建检查点：repo（%w）", other))
	if b.Error != "没有仓库能创建检查点：repo" || b.Detail != "git write-tree: fatal: bad object HEAD" || b.Code != "" {
		t.Fatalf("other: %+v", b)
	}
}

// BG143-01: git refusing to write the private index on a full disk names
// the disk that holds the index, not the repository's. The checkpoint
// state's tmp directory is a filled tmpfs here; the repository is on the
// test's own disk, with room to spare.
func TestFullIndexDiskIsTheOneNamed(t *testing.T) {
	tiny := testdisk.Tiny(t, "256k")
	if tiny == "" {
		return
	}
	f := newFixture(t, Options{})
	tmp := filepath.Join(f.base, "state", "loom", "checkpoints", "tmp")
	if err := os.RemoveAll(tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(tiny, tmp); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.repos[0], "new.txt"), strings.Repeat("x", 64<<10))
	testdisk.Fill(t, tiny)
	_, err := f.svc.Create(f.ws.ID, "manual", "", "")
	b := apierr.BodyOf(err)
	if err == nil || b.Code != "disk_full" || b.Mount != tiny || b.Free == nil || *b.Free > 4096 {
		t.Fatalf("%v → %+v", err, b)
	}
}
