package workspace

import (
	"path/filepath"
	"slices"
	"testing"

	"loom/internal/statefile"
	"loom/internal/statefile/statefiletest"
)

// BG212-02: the purge rewrites workspaces.json holding the lock of every
// store of this process on that file, and of no other.
func TestPurgeRewritesWorkspacesUnderTheStoreLocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	a, b, other := OpenAt(path), OpenAt(path), OpenAt(filepath.Join(dir, "other.json"))
	if err := stateKind.WithTextLock(path, func() error {
		requireWorkspaceLock(t, path)
		if !open.mu.TryLock() {
			t.Fatal("text rewrite holds the registry lock")
		}
		open.mu.Unlock()
		for _, s := range []*Store{a, b} {
			if s.mu.TryLock() {
				s.mu.Unlock()
				t.Error("a store on the file was free during the rewrite")
			}
		}
		if !other.mu.TryLock() {
			t.Error("a store on another file was locked")
		} else {
			other.mu.Unlock()
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceTextRewriteDoesNotCreateMoreCopies(t *testing.T) {
	dirs := statefile.Dirs{Config: t.TempDir()}
	path := filepath.Join(dirs.Config, stateKind.Glob)
	for _, suffix := range []string{"", ".pre-v5-test", ".invalid-test", ".invalid-items-test"} {
		statefiletest.Write(t, path+suffix, []byte("{}"))
	}
	files, err := dirs.Files(stateKind, true)
	if err != nil || len(files) != 4 {
		t.Fatalf("workspace files = %v, %v", files, err)
	}
	for _, name := range files {
		if err := stateKind.WithTextLock(name, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if after, err := dirs.Files(stateKind, true); err != nil || !slices.Equal(after, files) {
		t.Fatalf("lock files included in copy list: %v, %v", after, err)
	}
	if err := stateKind.WithTextLock(path+".pre-v5-test", func() error {
		requireWorkspaceLock(t, path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
