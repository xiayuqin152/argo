package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

func reviewSeed(t *testing.T) (*Index, string, string, string) {
	t.Helper()
	ix, home, _ := newIndex(t)
	ix.opts.TrashDir = filepath.Join(t.TempDir(), "review-trash")
	id := "review-synthetic"
	native := filepath.Join(home, ".claude", "projects", "-review", id+".jsonl")
	old := `{"type":"user","sessionId":"` + id + `","cwd":"/review","message":{"role":"user","content":"REVIEW_OLD"}}` + "\n"
	writeFile(t, native, old)
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	return ix, id, native, old
}

func reviewDelete(t *testing.T, ix *Index, id string) TrashEntry {
	t.Helper()
	snapshot, _ := ix.Snapshot()
	if len(snapshot) != 1 {
		t.Fatalf("fixture session count: %d", len(snapshot))
	}
	entry, err := ix.Delete(context.Background(), "claude", id, SessionSource(snapshot[0]), nil)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func reviewRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func reviewExclusive(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, writeErr := f.WriteString(content)
	closeErr := f.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		t.Fatal(err)
	}
}

// The seam lies after restoreDestination's checks and immediately before the
// real final publication. All Index/receipt/copy code is the selected source.
func TestReviewRestorePublication(t *testing.T) {
	for _, mode := range []string{"same-filesystem", "injected-copy", "real-cross-filesystem"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "real-cross-filesystem" && runtime.GOOS != "linux" {
				t.Skip("second real mount fixture is Linux /dev/shm")
			}
			ix, id, native, old := reviewSeed(t)
			entry := reviewDelete(t, ix, id)
			dir := filepath.Join(ix.opts.TrashDir, entry.Token)
			if mode == "real-cross-filesystem" {
				root, err := os.MkdirTemp("/dev/shm", "trash-review-t1115-155122-")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.RemoveAll(root) })
				newDir := filepath.Join(root, entry.Token)
				if err := os.Mkdir(newDir, 0700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"record.jsonl", "manifest.json"} {
					writeFile(t, filepath.Join(newDir, name), reviewRead(t, filepath.Join(dir, name)))
				}
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
				ix.opts.TrashDir, dir = root, newDir
				if err := os.Link(filepath.Join(dir, "record.jsonl"), native+".exdev-probe"); !errors.Is(err, syscall.EXDEV) {
					t.Fatalf("real mount must return EXDEV: %v", err)
				}
				t.Log("REVIEW_REAL_EXDEV_CONFIRMED")
			}
			record := filepath.Join(dir, "record.jsonl")
			manifest := reviewRead(t, filepath.Join(dir, "manifest.json"))
			realPublish := trashLinkRecord
			t.Cleanup(func() { trashLinkRecord = realPublish })
			injected := false
			trashLinkRecord = func(src, dst string) error {
				if dst == native {
					if mode == "injected-copy" && src == record {
						return &os.LinkError{Op: "review-exdev", Old: src, New: dst, Err: syscall.EXDEV}
					}
					if mode != "same-filesystem" && src == record {
						return realPublish(src, dst)
					}
					if injected {
						t.Fatal("unexpected second final publication")
					}
					if mode != "same-filesystem" && reviewRead(t, src) != old {
						t.Fatal("publication did not see a complete copied record")
					}
					reviewExclusive(t, native, "REVIEW_NEW_NATIVE\n")
					injected = true
				}
				return realPublish(src, dst)
			}
			_, err := ix.Restore(context.Background(), entry.Token)
			if !injected {
				t.Fatal("the exact late writer window was not reached")
			}
			if !errors.Is(err, ErrTrashDestinationExists) {
				t.Errorf("REVIEW_CONFLICT_NOT_REPORTED: %v", err)
			}
			if b, err := os.ReadFile(native); err != nil || string(b) != "REVIEW_NEW_NATIVE\n" {
				t.Errorf("REVIEW_NEW_NATIVE_OVERWRITTEN: %q %v", b, err)
			}
			if b, err := os.ReadFile(record); err != nil || string(b) != old {
				t.Errorf("REVIEW_TRASH_SOURCE_LOST: %q %v", b, err)
			}
			if b, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err != nil || string(b) != manifest {
				t.Errorf("REVIEW_MANIFEST_LOST: %q %v", b, err)
			}
			if _, err := os.Lstat(native + ".copying"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("REVIEW_TEMP_REMAINS: %v", err)
			}
		})
	}
}

// A synchronizer atomically publishes a new native log after the old log has
// been published to trash. Rename moves the old name atomically; link+unlink
// leaves a new window in which unlink can delete the synchronizer's new file.
func TestReviewDeleteSourceReplacement(t *testing.T) {
	ix, id, native, old := reviewSeed(t)
	realPublish := trashLinkRecord
	t.Cleanup(func() { trashLinkRecord = realPublish })
	injected := false
	trashLinkRecord = func(src, dst string) error {
		err := realPublish(src, dst)
		if err == nil && src == native {
			if injected || reviewRead(t, dst) != old {
				t.Fatal("invalid delete publication window")
			}
			reviewExclusive(t, native+".next", "REVIEW_NEW_SOURCE\n")
			if err := os.Rename(native+".next", native); err != nil {
				t.Fatal(err)
			}
			injected = true
		}
		return err
	}
	entry := reviewDelete(t, ix, id)
	if !injected {
		t.Fatal("new native source was never published")
	}
	if b, err := os.ReadFile(native); err != nil || string(b) != "REVIEW_NEW_SOURCE\n" {
		t.Errorf("REVIEW_NEW_SOURCE_REMOVED: %q %v", b, err)
	}
	if got := reviewRead(t, filepath.Join(ix.opts.TrashDir, entry.Token, "record.jsonl")); got != old {
		t.Errorf("REVIEW_OLD_TRASH_CHANGED: %q", got)
	}
	if _, err := os.Stat(filepath.Join(ix.opts.TrashDir, entry.Token, "manifest.json")); err != nil {
		t.Errorf("REVIEW_DELETE_RECEIPT_LOST: %v", err)
	}
}

// The documented directory constraint also has a check/use boundary. This
// probe distinguishes an existing limitation from a candidate regression.
func TestReviewRestoreParentSwap(t *testing.T) {
	ix, id, native, old := reviewSeed(t)
	entry := reviewDelete(t, ix, id)
	dir := filepath.Join(ix.opts.TrashDir, entry.Token)
	parent := filepath.Dir(native)
	outside := t.TempDir()
	realPublish := trashLinkRecord
	t.Cleanup(func() { trashLinkRecord = realPublish })
	injected := false
	trashLinkRecord = func(src, dst string) error {
		if dst == native {
			if err := os.Rename(parent, parent+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, parent); err != nil {
				t.Fatal(err)
			}
			injected = true
		}
		return realPublish(src, dst)
	}
	_, err := ix.Restore(context.Background(), entry.Token)
	if !injected {
		t.Fatal("parent replacement window not reached")
	}
	if !errors.Is(err, ErrUnownedRecord) {
		t.Errorf("REVIEW_PARENT_SWAP_NOT_REJECTED: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(outside, filepath.Base(native))); err == nil {
		t.Errorf("REVIEW_RECORD_ESCAPED_HOME: %q", b)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "record.jsonl")); err != nil || string(b) != old {
		t.Errorf("REVIEW_PARENT_SWAP_SOURCE_LOST: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); err != nil {
		t.Errorf("REVIEW_PARENT_SWAP_MANIFEST_LOST: %v", err)
	}
}
