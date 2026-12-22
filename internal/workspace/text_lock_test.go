package workspace

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"weak"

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

//go:noinline
func spawnTransientStores(t *testing.T, path string, n int) ([]weak.Pointer[Store], int) {
	t.Helper()
	strong := make([]*Store, 0, n)
	weaks := make([]weak.Pointer[Store], 0, n)
	for range n {
		s := OpenAt(path)
		if _, err := s.AdoptedWorktreePaths(); err != nil {
			t.Fatalf("AdoptedWorktreePaths: %v", err)
		}
		strong = append(strong, s)
		weaks = append(weaks, weak.Make(s))
	}
	open.mu.Lock()
	lenAfterSpawn := len(open.stores)
	open.mu.Unlock()
	runtime.KeepAlive(strong)
	return weaks, lenAfterSpawn
}

func TestOpenAtCompactsCollectedTransientStores(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "workspaces.json")
	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoDir, 0700); err != nil {
		t.Fatal(err)
	}

	live := OpenAt(path)
	if _, _, err := live.CreateProject("demo", repoDir); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if _, err := live.AdoptedWorktreePaths(); err != nil {
		t.Fatalf("AdoptedWorktreePaths(live): %v", err)
	}
	live.mu.RLock()
	liveCached := live.wsCache.valid
	live.mu.RUnlock()
	if !liveCached {
		t.Fatal("expected live store wsCache to be populated")
	}

	const count = 64
	weaks, lenAfterSpawn := spawnTransientStores(t, path, count)
	if lenAfterSpawn < count+1 {
		t.Fatalf("expected at least %d open stores after spawn, got %d", count+1, lenAfterSpawn)
	}

	collected := false
	for range 30 {
		runtime.GC()
		allNil := true
		for _, wp := range weaks {
			if wp.Value() != nil {
				allNil = false
				break
			}
		}
		if allNil {
			collected = true
			break
		}
		runtime.Gosched()
	}
	if !collected {
		t.Fatal("dropped transient stores were not garbage collected")
	}

	// Trigger compaction via OpenAt on another path.
	probe := OpenAt(filepath.Join(dir, "probe.json"))
	open.mu.Lock()
	lenAfterCompact := len(open.stores)
	foundLive := false
	foundProbe := false
	foundExtraOnPath := 0
	for _, wp := range open.stores {
		s := wp.Value()
		if s == nil {
			continue
		}
		if s == live {
			foundLive = true
		} else if s == probe {
			foundProbe = true
		} else if s.path == path {
			foundExtraOnPath++
		}
	}
	open.mu.Unlock()
	if !foundLive || !foundProbe {
		t.Fatalf("live/probe store missing after compaction: live=%v probe=%v", foundLive, foundProbe)
	}
	if foundExtraOnPath != 0 || lenAfterCompact > lenAfterSpawn-count+1 {
		t.Fatalf("open.stores did not compact dropped stores: extraOnPath=%d len=%d->%d", foundExtraOnPath, lenAfterSpawn, lenAfterCompact)
	}

	// Live store must remain locked by WithTextLock and have its cache invalidated.
	if err := stateKind.WithTextLock(path, func() error {
		if !open.mu.TryLock() {
			t.Fatal("WithTextLock held open.mu during callback")
		}
		open.mu.Unlock()
		if live.mu.TryLock() {
			live.mu.Unlock()
			t.Fatal("live store was not locked during WithTextLock")
		}
		return nil
	}); err != nil {
		t.Fatalf("WithTextLock: %v", err)
	}
	live.mu.RLock()
	afterLockValid := live.wsCache.valid
	live.mu.RUnlock()
	if afterLockValid {
		t.Fatal("live store wsCache was not invalidated by WithTextLock")
	}

	// Re-populate cache and verify TextRewritten still invalidates live store.
	if _, err := live.AdoptedWorktreePaths(); err != nil {
		t.Fatalf("AdoptedWorktreePaths(repopulate): %v", err)
	}
	live.mu.RLock()
	repopulated := live.wsCache.valid
	live.mu.RUnlock()
	if !repopulated {
		t.Fatal("live store wsCache was not repopulated")
	}
	statefile.TextRewritten()
	live.mu.RLock()
	afterRewriteValid := live.wsCache.valid
	live.mu.RUnlock()
	if afterRewriteValid {
		t.Fatal("live store wsCache was not invalidated by TextRewritten")
	}

	runtime.KeepAlive(live)
	runtime.KeepAlive(probe)
}
