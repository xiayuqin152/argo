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
)

func crossTrashSeed(t *testing.T) (*Index, string, string, string, bool) {
	t.Helper()
	ix, id, native, old := reviewSeed(t)
	realFS := runtime.GOOS == "linux"
	if realFS {
		root, err := os.MkdirTemp("/dev/shm", "trash-r2-t1115-161442-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(root) })
		ix.opts.TrashDir = root
		if err := os.Link(native, filepath.Join(root, ".exdev-probe")); !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("real EXDEV fixture: %v", err)
		}
		t.Log("R2_REAL_DELETE_EXDEV")
	}
	return ix, id, native, old, realFS
}

func TestTrashCrossFilesystemDeleteSource(t *testing.T) {
	for _, mode := range []string{"success", "new-source", "read-failure", "cancel", "new-source-read-failure"} {
		t.Run(mode, func(t *testing.T) {
			ix, id, native, old, realFS := crossTrashSeed(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			real, reader := trashLinkRecord, recordReader
			t.Cleanup(func() { trashLinkRecord, recordReader = real, reader })
			injected := false
			trashLinkRecord = func(src, dst string) error {
				if !realFS && src == native && filepath.Dir(filepath.Dir(dst)) == ix.opts.TrashDir {
					return syscall.EXDEV
				}
				err := real(src, dst)
				if err == nil && src == native && strings.HasPrefix(filepath.Base(filepath.Dir(dst)), ".argo-trash-") {
					injected = true
					if mode == "new-source" || mode == "new-source-read-failure" {
						reviewExclusive(t, native+".next", "NEW_NATIVE_SOURCE\n")
						if err := os.Rename(native+".next", native); err != nil {
							t.Fatal(err)
						}
					}
				}
				return err
			}
			fault := errors.New("R2 synthetic partial copy failure")
			recordReader = func(f *os.File) io.Reader {
				if f.Name() == native {
					if mode == "read-failure" || mode == "new-source-read-failure" {
						return io.MultiReader(io.LimitReader(f, 7), trashErrorReader{fault})
					}
					if mode == "cancel" {
						return trashCancelReader{f, cancel}
					}
				}
				return reader(f)
			}
			snapshot, _ := ix.Snapshot()
			entry, err := ix.Delete(ctx, "claude", id, SessionSource(snapshot[0]), nil)
			if !injected {
				t.Fatal("Delete never atomically claimed the cross-filesystem source")
			}
			switch mode {
			case "success", "new-source":
				if err != nil || trashRead(t, filepath.Join(ix.opts.TrashDir, entry.Token, "record.jsonl")) != old {
					t.Fatalf("cross Delete: %v", err)
				}
				if mode == "new-source" && trashRead(t, native) != "NEW_NATIVE_SOURCE\n" {
					t.Fatal("Delete removed the new native source")
				}
			case "read-failure", "cancel":
				want := fault
				if mode == "cancel" {
					want = context.Canceled
				}
				if !errors.Is(err, want) || trashRead(t, native) != old {
					t.Fatalf("failed copy did not compensate: %v", err)
				}
				items, readErr := os.ReadDir(ix.opts.TrashDir)
				if readErr != nil || len(items) != 0 {
					t.Fatalf("compensated Delete left receipts: %v %v", items, readErr)
				}
			case "new-source-read-failure":
				if !errors.Is(err, fault) || !errors.Is(err, ErrTrashDestinationExists) || trashRead(t, native) != "NEW_NATIVE_SOURCE\n" {
					t.Fatalf("blocked compensation: %v", err)
				}
				page, listErr := ix.ListTrash(0, TrashPageMax)
				if listErr != nil || page.Total != 1 {
					t.Fatalf("lost pending receipt: %+v %v", page, listErr)
				}
				pending := page.Entries[0]
				claim := filepath.Join(filepath.Dir(native), ".argo-trash-"+pending.Token, "record.jsonl")
				manifest := filepath.Join(ix.opts.TrashDir, pending.Token, "manifest.json")
				if trashRead(t, claim) != old {
					t.Fatal("lost the claimed source")
				}
				before := trashRead(t, manifest)
				if _, err := ix.Restore(context.Background(), pending.Token); !errors.Is(err, ErrTrashDestinationExists) || trashRead(t, manifest) != before {
					t.Fatalf("pending restore ignored the new native file: %v", err)
				}
				trashLinkRecord, recordReader = real, reader
				if err := os.Remove(native); err != nil {
					t.Fatal(err)
				}
				if _, err := ix.Restore(context.Background(), pending.Token); err != nil || trashRead(t, native) != old {
					t.Fatalf("receipt could not recover the private claim: %v", err)
				}
				if _, err := os.Stat(filepath.Dir(claim)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("recovered claim directory survived: %v", err)
				}
			}
		})
	}
}

func TestTrashCrossFilesystemRollback(t *testing.T) {
	for _, mode := range []string{"success", "new-native", "canceled-delete"} {
		t.Run(mode, func(t *testing.T) {
			ix, id, native, old, realFS := crossTrashSeed(t)
			ix.cachePath = t.TempDir()
			writeFile(t, filepath.Join(ix.cachePath, "keep"), "synthetic")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			real := trashLinkRecord
			t.Cleanup(func() { trashLinkRecord = real })
			injected := false
			trashLinkRecord = func(src, dst string) error {
				if dst == native && mode == "new-native" && !injected {
					reviewExclusive(t, native, "NEW_ROLLBACK_NATIVE\n")
					injected = true
				}
				if !realFS && (src == native && filepath.Dir(filepath.Dir(dst)) == ix.opts.TrashDir || dst == native && filepath.Dir(filepath.Dir(src)) == ix.opts.TrashDir) {
					return syscall.EXDEV
				}
				err := real(src, dst)
				if err == nil && strings.HasPrefix(filepath.Base(filepath.Dir(src)), ".argo-copy-") && mode == "canceled-delete" {
					cancel()
				}
				return err
			}
			snapshot, _ := ix.Snapshot()
			_, err := ix.Delete(ctx, "claude", id, SessionSource(snapshot[0]), nil)
			if err == nil {
				t.Fatal("cache save unexpectedly succeeded")
			}
			page, listErr := ix.ListTrash(0, TrashPageMax)
			if listErr != nil {
				t.Fatal(listErr)
			}
			if mode == "new-native" {
				if !injected || !errors.Is(err, ErrTrashDestinationExists) || trashRead(t, native) != "NEW_ROLLBACK_NATIVE\n" || page.Total != 1 {
					t.Fatalf("cross rollback conflict: %v %+v", err, page)
				}
				if trashRead(t, filepath.Join(ix.opts.TrashDir, page.Entries[0].Token, "record.jsonl")) != old {
					t.Fatal("rollback conflict lost the old record")
				}
			} else {
				if trashRead(t, native) != old || page.Total != 0 {
					t.Fatalf("cross rollback failed: %v %+v", err, page)
				}
				if mode == "canceled-delete" && ctx.Err() == nil {
					t.Fatal("request was not canceled")
				}
			}
		})
	}
}

func TestTrashCopyParentSwapKeepsSourceAndCleanup(t *testing.T) {
	ix, entry, native, old := trashFixture(t)
	dir := filepath.Join(ix.opts.TrashDir, entry.Token)
	record := filepath.Join(dir, "record.jsonl")
	manifest := trashRead(t, filepath.Join(dir, "manifest.json"))
	parent, outside := filepath.Dir(native), t.TempDir()
	outsideTemp := filepath.Join(outside, filepath.Base(native)+".copying")
	writeFile(t, outsideTemp, "OUTSIDE_SENTINEL\n")
	real := trashLinkRecord
	t.Cleanup(func() { trashLinkRecord = real })
	injected := false
	trashLinkRecord = func(src, dst string) error {
		if src == record && dst == native {
			return syscall.EXDEV
		}
		err := real(src, dst)
		if err == nil && src == record {
			if err := os.Rename(parent, parent+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, parent); err != nil {
				t.Fatal(err)
			}
			injected = true
		}
		return err
	}
	_, err := ix.Restore(context.Background(), entry.Token)
	if !injected || !errors.Is(err, ErrUnownedRecord) {
		t.Fatalf("copy parent swap: %v", err)
	}
	if trashRead(t, record) != old || trashRead(t, filepath.Join(dir, "manifest.json")) != manifest || trashRead(t, outsideTemp) != "OUTSIDE_SENTINEL\n" {
		t.Fatal("copy followed or cleaned up through a swapped parent")
	}
	if _, err := os.Lstat(filepath.Join(parent+".saved", filepath.Base(native)+".copying")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pinned temporary copy survived: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(outside, filepath.Base(native))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published outside home: %v", err)
	}
}

func TestTrashSyscallPinnedAfterParentCheck(t *testing.T) {
	ix, entry, native, old := trashFixture(t)
	home, err := openRecordRoot(entry.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer home.close()
	root, err := openRecordRoot(ix.opts.TrashDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.close()
	src, err := openRecordPath(root, filepath.Join(root.path, entry.Token, "record.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.close()
	dst, err := openRecordPath(home, native)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.close()
	if err := dst.checkParent(); err != nil {
		t.Fatal(err)
	}
	parent, outside := filepath.Dir(native), t.TempDir()
	if err := os.Rename(parent, parent+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, parent); err != nil {
		t.Fatal(err)
	}
	// This is the exact platform call made after the production checks. A
	// swap in that last gap still cannot change either syscall directory fd.
	if err := renameRecordAt(int(src.parent.Fd()), src.base(), int(dst.parent.Fd()), dst.base()); err != nil {
		t.Fatal(err)
	}
	if trashRead(t, filepath.Join(parent+".saved", filepath.Base(native))) != old {
		t.Fatal("syscall lost the pinned directory")
	}
	if _, err := os.Lstat(filepath.Join(outside, filepath.Base(native))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("syscall escaped through a late symlink: %v", err)
	}
}

func TestTrashCopyConsumedTemporaryNameSurvives(t *testing.T) {
	ix, entry, native, old := trashFixture(t)
	dir := filepath.Join(ix.opts.TrashDir, entry.Token)
	record := filepath.Join(dir, "record.jsonl")
	manifest := trashRead(t, filepath.Join(dir, "manifest.json"))
	real := trashLinkRecord
	t.Cleanup(func() { trashLinkRecord = real })
	var newSource string
	trashLinkRecord = func(src, dst string) error {
		if src == record && dst == native {
			return syscall.EXDEV
		}
		err := real(src, dst)
		if err == nil && dst == native {
			newSource = src
			reviewExclusive(t, src, "NEW_PRIVATE_COPY_SOURCE\n")
		}
		return err
	}
	_, err := ix.Restore(context.Background(), entry.Token)
	if !errors.Is(err, syscall.ENOTEMPTY) || newSource == "" {
		t.Fatalf("late temporary source not reported: %v", err)
	}
	if trashRead(t, newSource) != "NEW_PRIVATE_COPY_SOURCE\n" || trashRead(t, native) != old || trashRead(t, filepath.Join(dir, "manifest.json")) != manifest {
		t.Fatal("cleanup removed a new temporary source or the recovery receipt")
	}
}

func TestTrashCopyLateParentSwapKeepsPrivateCleanupBound(t *testing.T) {
	ix, entry, native, old := trashFixture(t)
	dir := filepath.Join(ix.opts.TrashDir, entry.Token)
	record := filepath.Join(dir, "record.jsonl")
	manifest := trashRead(t, filepath.Join(dir, "manifest.json"))
	parent, outside := filepath.Dir(native), t.TempDir()
	real := trashLinkRecord
	t.Cleanup(func() { trashLinkRecord = real })
	var outsideCopy string
	trashLinkRecord = func(src, dst string) error {
		if src == record && dst == native {
			return syscall.EXDEV
		}
		if dst == native {
			if err := os.Rename(parent, parent+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, parent); err != nil {
				t.Fatal(err)
			}
			outsideCopy = filepath.Join(outside, filepath.Base(filepath.Dir(src)), "record.jsonl")
			writeFile(t, outsideCopy, "OUTSIDE_PRIVATE_COPY_SENTINEL\n")
		}
		return real(src, dst)
	}
	_, err := ix.Restore(context.Background(), entry.Token)
	if !errors.Is(err, ErrUnownedRecord) || outsideCopy == "" {
		t.Fatalf("late copy parent swap: %v", err)
	}
	if trashRead(t, outsideCopy) != "OUTSIDE_PRIVATE_COPY_SENTINEL\n" || trashRead(t, record) != old || trashRead(t, filepath.Join(dir, "manifest.json")) != manifest {
		t.Fatal("private cleanup escaped or lost the source/manifest")
	}
	items, err := os.ReadDir(parent + ".saved")
	if err != nil || len(items) != 0 {
		t.Fatalf("pinned private copy did not clean up: %v %v", items, err)
	}
}

func testMoveRecord(t *testing.T, ctx context.Context, source, destination string) error {
	t.Helper()
	root, err := openRecordRoot(string(filepath.Separator))
	if err != nil {
		t.Fatal(err)
	}
	defer root.close()
	src, err := openRecordPath(root, source)
	if err != nil {
		t.Fatal(err)
	}
	defer src.close()
	dst, err := openRecordPath(root, destination)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.close()
	_, err = moveRecord(ctx, src, dst, ".unit-claim")
	return err
}

func TestTrashRestoreNewSourceSurvives(t *testing.T) {
	for _, copying := range []bool{false, true} {
		name := "atomic-rename"
		if copying {
			name = "copy"
		}
		t.Run(name, func(t *testing.T) {
			ix, entry, native, old := trashFixture(t)
			dir := filepath.Join(ix.opts.TrashDir, entry.Token)
			record := filepath.Join(dir, "record.jsonl")
			manifest := trashRead(t, filepath.Join(dir, "manifest.json"))
			real := trashLinkRecord
			t.Cleanup(func() { trashLinkRecord = real })
			injected := false
			trashLinkRecord = func(src, dst string) error {
				if copying && src == record && dst == native {
					return syscall.EXDEV
				}
				err := real(src, dst)
				if err == nil && src == record {
					if injected {
						t.Fatal("duplicate capture")
					}
					reviewExclusive(t, record, "NEW_TRASH_SOURCE\n")
					injected = true
				}
				return err
			}
			_, err := ix.Restore(context.Background(), entry.Token)
			if !injected || !errors.Is(err, ErrRecordChanged) {
				t.Fatalf("late source: injected=%v err=%v", injected, err)
			}
			if trashRead(t, native) != old || trashRead(t, record) != "NEW_TRASH_SOURCE\n" || trashRead(t, filepath.Join(dir, "manifest.json")) != manifest {
				t.Fatal("restore removed a new source or its receipt")
			}
		})
	}
}

func TestTrashCopyClaimCleanupFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions must be enforced")
	}
	for _, newTarget := range []bool{false, true} {
		name := "published-target"
		if newTarget {
			name = "new-target"
		}
		t.Run(name, func(t *testing.T) {
			ix, entry, native, old := trashFixture(t)
			dir := filepath.Join(ix.opts.TrashDir, entry.Token)
			record := filepath.Join(dir, "record.jsonl")
			claim := filepath.Join(dir, ".moving", "record.jsonl")
			manifest := trashRead(t, filepath.Join(dir, "manifest.json"))
			real := trashLinkRecord
			t.Cleanup(func() { trashLinkRecord = real })
			t.Cleanup(func() { os.Chmod(filepath.Dir(claim), 0700) })
			trashLinkRecord = func(src, dst string) error {
				if src == record && dst == native {
					return syscall.EXDEV
				}
				err := real(src, dst)
				if err == nil && strings.HasPrefix(filepath.Base(filepath.Dir(src)), ".argo-copy-") {
					if newTarget {
						if err := os.Remove(native); err != nil {
							t.Fatal(err)
						}
						reviewExclusive(t, native, "NEW_TARGET\n")
					}
					if err := os.Chmod(filepath.Dir(claim), 0500); err != nil {
						t.Fatal(err)
					}
				}
				return err
			}
			_, err := ix.Restore(context.Background(), entry.Token)
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("claim cleanup: %v", err)
			}
			want := old
			if newTarget {
				want = "NEW_TARGET\n"
			}
			if trashRead(t, native) != want || trashRead(t, claim) != old || trashRead(t, filepath.Join(dir, "manifest.json")) != manifest {
				t.Fatal("claim cleanup removed a new target or recovery data")
			}
		})
	}
}
