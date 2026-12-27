package paths

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// FileID identifies a file or directory across renames and ordinary edits.
// Birth time distinguishes reused inodes on filesystems that provide it.
type FileID struct{ Dev, Ino, Birth uint64 }

func (id FileID) String() string {
	return fmt.Sprintf("%x-%x-%x", id.Dev, id.Ino, id.Birth)
}

// FileUnchanged compares an Lstat result across a slow operation. A nil
// observation means the name was absent, possibly below a non-directory.
func FileUnchanged(path string, before os.FileInfo) bool {
	now, err := os.Lstat(path)
	if before == nil {
		return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
	}
	return err == nil && os.SameFile(before, now) && before.Size() == now.Size() &&
		before.Mode() == now.Mode() && before.ModTime().Equal(now.ModTime())
}
