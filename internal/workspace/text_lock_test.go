package workspace

import (
	"path/filepath"
	"testing"
)

// BG212-02: the purge rewrites workspaces.json holding the lock of every
// store of this process on that file, and of no other.
func TestPurgeRewritesWorkspacesUnderTheStoreLocks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	a, b, other := OpenAt(path), OpenAt(path), OpenAt(filepath.Join(dir, "other.json"))
	if err := stateKind.WithTextLock(path, func() error {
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
