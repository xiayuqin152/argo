package sessions

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMoveRecordNoClobber(t *testing.T) {
	for _, kind := range []string{"file", "directory", "symlink", "same-path", "missing-source"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			source, destination := filepath.Join(dir, "source"), filepath.Join(dir, "destination")
			writeFile(t, source, "OLD")
			switch kind {
			case "file":
				writeFile(t, destination, "NEW")
			case "directory":
				if err := os.Mkdir(destination, 0700); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Symlink("missing-target", destination); err != nil {
					t.Fatal(err)
				}
			case "same-path":
				destination = source
			case "missing-source":
				if err := os.Remove(source); err != nil {
					t.Fatal(err)
				}
			}
			err := testMoveRecord(t, context.Background(), source, destination)
			// Darwin's RENAME_EXCL treats an identical pathname as a no-op;
			// Linux returns EEXIST. Both must preserve the source byte for byte.
			if kind == "same-path" && err == nil {
				if got := trashRead(t, source); got != "OLD" {
					t.Fatalf("same-path rename changed the source: %q", got)
				}
				return
			}
			if kind == "missing-source" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing source: %v", err)
				}
				if _, err := os.Lstat(destination); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("missing source published a destination: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrTrashDestinationExists) {
				t.Fatalf("occupied %s: %v", kind, err)
			}
			if got := trashRead(t, source); got != "OLD" {
				t.Fatalf("source changed: %q", got)
			}
			switch kind {
			case "file":
				if got := trashRead(t, destination); got != "NEW" {
					t.Fatalf("new file changed: %q", got)
				}
			case "directory":
				if st, err := os.Lstat(destination); err != nil || !st.IsDir() {
					t.Fatalf("directory changed: %v, %v", st, err)
				}
			case "symlink":
				if got, err := os.Readlink(destination); err != nil || got != "missing-target" {
					t.Fatalf("symlink changed: %q, %v", got, err)
				}
			}
		})
	}
}

func TestTrashCopyFailureAndCancellation(t *testing.T) {
	for _, failure := range []string{"read", "cancel-before", "cancel-during", "occupied-temp", "publish", "success"} {
		t.Run(failure, func(t *testing.T) {
			ix, entry, native, old := trashFixture(t)
			dir := filepath.Join(ix.opts.TrashDir, entry.Token)
			record := filepath.Join(dir, "record.jsonl")
			manifest := trashRead(t, filepath.Join(dir, "manifest.json"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			realLink, realReader := trashLinkRecord, recordReader
			t.Cleanup(func() { trashLinkRecord, recordReader = realLink, realReader })
			trashLinkRecord = func(source, destination string) error {
				if source == record && destination == native {
					return &os.LinkError{Op: "link", Old: source, New: destination, Err: syscall.EXDEV}
				}
				if failure == "publish" && destination == native {
					return &os.LinkError{Op: "link", Old: source, New: destination, Err: syscall.EIO}
				}
				return realLink(source, destination)
			}
			readFailure := errors.New("synthetic copy read failure")
			recordReader = func(f *os.File) io.Reader {
				if f.Name() != record {
					return realReader(f)
				}
				switch failure {
				case "read":
					return io.MultiReader(io.LimitReader(f, 9), trashErrorReader{readFailure})
				case "cancel-during":
					return trashCancelReader{f, cancel}
				}
				return f
			}
			if failure == "cancel-before" {
				cancel()
			}
			if failure == "occupied-temp" {
				writeFile(t, native+".copying", "someone else's temporary file")
			}
			stamp := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
			if err := os.Chtimes(record, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			_, err := ix.Restore(ctx, entry.Token)
			switch failure {
			case "success", "occupied-temp":
				if err != nil || trashRead(t, native) != old {
					t.Fatalf("copy restore: %v", err)
				}
				st, err := os.Stat(native)
				if err != nil || !st.ModTime().Equal(stamp) || st.Mode().Perm() != 0600 {
					t.Fatalf("copy metadata: %v, %v", st, err)
				}
				if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("successful restore retained receipt: %v", err)
				}
				if failure == "occupied-temp" && trashRead(t, native+".copying") != "someone else's temporary file" {
					t.Fatal("private copy changed another writer's temporary file")
				}
				return
			case "read":
				if !errors.Is(err, readFailure) {
					t.Fatalf("copy failure: %v", err)
				}
			case "cancel-before", "cancel-during":
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("canceled restore: %v", err)
				}
			case "publish":
				if !errors.Is(err, syscall.EIO) {
					t.Fatalf("copy publication failure: %v", err)
				}
			}
			if trashRead(t, record) != old || trashRead(t, filepath.Join(dir, "manifest.json")) != manifest {
				t.Fatal("failed copy changed the source or manifest")
			}
			if _, err := os.Lstat(native); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("failed copy published a native file: %v", err)
			}
			if failure != "occupied-temp" {
				if _, err := os.Lstat(native + ".copying"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("failed copy left its temporary file: %v", err)
				}
			}
		})
	}
}

type trashErrorReader struct{ err error }

func (r trashErrorReader) Read([]byte) (int, error) { return 0, r.err }

type trashCancelReader struct {
	io.Reader
	cancel context.CancelFunc
}

func (r trashCancelReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p[:min(len(p), 9)])
	r.cancel()
	return n, err
}

func TestTrashDeleteRollback(t *testing.T) {
	for _, mode := range []string{"success", "late-writer", "canceled-delete"} {
		t.Run(mode, func(t *testing.T) {
			ix, entry, native, old := trashFixture(t)
			if _, err := ix.Restore(context.Background(), entry.Token); err != nil {
				t.Fatal(err)
			}
			list, _ := ix.Snapshot()
			// A nonempty directory forces saveCache to fail after the native
			// record has moved. No permissions or user configuration is changed.
			ix.cachePath = t.TempDir()
			writeFile(t, filepath.Join(ix.cachePath, "keep"), "synthetic")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			realLink := trashLinkRecord
			t.Cleanup(func() { trashLinkRecord = realLink })
			rollback := false
			var receiptDir, manifest string
			trashLinkRecord = func(source, destination string) error {
				if source == native {
					receiptDir = filepath.Dir(destination)
					manifest = trashRead(t, filepath.Join(receiptDir, "manifest.json"))
				}
				if destination == native {
					rollback = true
					if mode == "late-writer" {
						writeFile(t, native, "synthetic-NEW-native\n")
					}
				}
				err := realLink(source, destination)
				if err == nil && source == native && mode == "canceled-delete" {
					cancel()
				}
				return err
			}
			_, err := ix.Delete(ctx, "claude", entry.ID, SessionSource(list[0]), nil)
			if err == nil || !strings.Contains(err.Error(), "保存索引失败") || !rollback {
				t.Fatalf("cache failure did not reach rollback: %v, rollback=%v", err, rollback)
			}
			if mode == "late-writer" {
				if !errors.Is(err, ErrTrashDestinationExists) || trashRead(t, native) != "synthetic-NEW-native\n" {
					t.Fatalf("rollback overwrote a new file: %v", err)
				}
				if trashRead(t, filepath.Join(receiptDir, "record.jsonl")) != old || trashRead(t, filepath.Join(receiptDir, "manifest.json")) != manifest {
					t.Fatal("rollback conflict lost the trash record or receipt")
				}
				if got, _ := ix.Snapshot(); len(got) != 0 {
					t.Fatal("rollback conflict republished the old session in the index")
				}
			} else {
				if trashRead(t, native) != old {
					t.Fatal("rollback did not restore the original record")
				}
				if _, err := os.Stat(receiptDir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("successful rollback retained its receipt: %v", err)
				}
				if got, _ := ix.Snapshot(); len(got) != 1 || got[0].ID != entry.ID {
					t.Fatal("successful rollback did not restore the index")
				}
			}
		})
	}
}

func TestTrashRestoreRealCrossFilesystem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("real second filesystem fixture uses Linux /dev/shm")
	}
	for _, lateWriter := range []bool{false, true} {
		name := "success"
		if lateWriter {
			name = "late-writer"
		}
		t.Run(name, func(t *testing.T) {
			ix, entry, native, old := trashFixture(t)
			dir, err := os.MkdirTemp("/dev/shm", "loom-trash-no-clobber-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(dir) })
			oldDir := filepath.Join(ix.opts.TrashDir, entry.Token)
			newDir := filepath.Join(dir, entry.Token)
			if err := os.Mkdir(newDir, 0700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"manifest.json", "record.jsonl"} {
				writeFile(t, filepath.Join(newDir, name), trashRead(t, filepath.Join(oldDir, name)))
			}
			if err := os.RemoveAll(oldDir); err != nil {
				t.Fatal(err)
			}
			ix.opts.TrashDir = dir
			record := filepath.Join(newDir, "record.jsonl")
			probe := filepath.Join(filepath.Dir(native), "cross-device-probe")
			if err := os.Link(record, probe); !errors.Is(err, syscall.EXDEV) {
				t.Fatalf("fixture must cross real filesystems: %v", err)
			}
			t.Log("real source→native os.Link returned EXDEV")
			manifest := trashRead(t, filepath.Join(newDir, "manifest.json"))
			realLink := trashLinkRecord
			t.Cleanup(func() { trashLinkRecord = realLink })
			publishedCopy := false
			trashLinkRecord = func(source, destination string) error {
				if strings.HasPrefix(filepath.Base(filepath.Dir(source)), ".argo-copy-") && destination == native {
					publishedCopy = true
					if got := trashRead(t, source); got != old {
						t.Fatal("cross-device publication saw an incomplete copy")
					}
					if lateWriter {
						writeFile(t, native, "synthetic-NEW-native\n")
					}
				}
				return realLink(source, destination)
			}
			_, err = ix.Restore(context.Background(), entry.Token)
			if !publishedCopy {
				t.Fatal("Index.Restore did not reach real cross-filesystem publication")
			}
			if lateWriter {
				if !errors.Is(err, ErrTrashDestinationExists) || trashRead(t, native) != "synthetic-NEW-native\n" || trashRead(t, record) != old || trashRead(t, filepath.Join(newDir, "manifest.json")) != manifest {
					t.Fatalf("real cross-filesystem conflict changed records: %v", err)
				}
			} else {
				if err != nil || trashRead(t, native) != old {
					t.Fatalf("real cross-filesystem restore failed: %v", err)
				}
				if _, err := os.Stat(newDir); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("successful real copy retained receipt: %v", err)
				}
			}
			if _, err := os.Lstat(native + ".copying"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("real cross-filesystem copy left a temporary file: %v", err)
			}
		})
	}
}
