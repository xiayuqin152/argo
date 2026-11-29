package sessions

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// The writer runs at publication, after restoreDestination has accepted the
// empty native path. It does not take the Index's process-local trashMu.
func TestTrashRestoreLateWriter(t *testing.T) {
	for _, crossDevice := range []bool{false, true} {
		name := "same-filesystem"
		if crossDevice {
			name = "copy-publication"
		}
		t.Run(name, func(t *testing.T) {
			ix, entry, native, old := trashFixture(t)
			dir := filepath.Join(ix.opts.TrashDir, entry.Token)
			manifest := trashRead(t, filepath.Join(dir, "manifest.json"))
			realLink := trashLinkRecord
			t.Cleanup(func() { trashLinkRecord = realLink })
			injected := false
			trashLinkRecord = func(source, destination string) error {
				if destination == native {
					if crossDevice && source == filepath.Join(dir, "record.jsonl") {
						return &os.LinkError{Op: "link", Old: source, New: destination, Err: syscall.EXDEV}
					}
					if injected {
						t.Fatal("publication attempted twice")
					}
					injected = true
					f, err := os.OpenFile(native, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.WriteString("synthetic-NEW-native\n")
					if closeErr := f.Close(); err == nil {
						err = closeErr
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				return realLink(source, destination)
			}
			_, err := ix.Restore(context.Background(), entry.Token)
			if !injected {
				t.Fatal("late writer was not reached through Index.Restore")
			}
			if !errors.Is(err, ErrTrashDestinationExists) {
				t.Errorf("LATE_WRITER_CONFLICT_NOT_REPORTED: %v", err)
			}
			if got, _ := os.ReadFile(native); string(got) != "synthetic-NEW-native\n" {
				t.Errorf("NEW_NATIVE_WAS_OVERWRITTEN: %q", got)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "record.jsonl")); err != nil || string(got) != old {
				t.Errorf("TRASH_SOURCE_WAS_LOST: %q, %v", got, err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err != nil || string(got) != manifest {
				t.Errorf("TRASH_MANIFEST_WAS_LOST: %q, %v", got, err)
			}
			if _, err := os.Lstat(native + ".copying"); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("temporary copy survived: %v", err)
			}
		})
	}
}

func trashFixture(t *testing.T) (*Index, TrashEntry, string, string) {
	t.Helper()
	ix, home, _ := newIndex(t)
	ix.opts.TrashDir = filepath.Join(t.TempDir(), "trash")
	id := "no-clobber"
	native := filepath.Join(home, ".claude", "projects", "-work", id+".jsonl")
	old := `{"type":"user","sessionId":"` + id + `","cwd":"/work","message":{"role":"user","content":"synthetic-OLD-trash"}}` + "\n"
	writeFile(t, native, old)
	if err := ix.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := ix.Snapshot()
	if len(list) != 1 {
		t.Fatalf("private fixture sessions: %d", len(list))
	}
	entry, err := ix.Delete(context.Background(), "claude", id, SessionSource(list[0]), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ix, entry, native, old
}

func trashRead(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}
