package index

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
)

func linkedCheckout(t *testing.T) (string, string) {
	t.Helper()
	needGit(t)
	base := t.TempDir()
	main, wt := filepath.Join(base, "main"), filepath.Join(base, "wt")
	writeFiles(t, main, map[string]string{
		"clean.go":      "package p\nfunc Shared() {}\n",
		"dirty.go":      "package p\nfunc Original() {}\n",
		"staged.go":     "package p\nfunc BeforeStage() {}\n",
		"main-dirty.go": "package p\nfunc CleanOnWorktree() {}\n",
		"tab\tname.py":  "def tabbed():\n    pass\n",
	})
	git(t, main, "init", "-q")
	git(t, main, "add", ".")
	git(t, main, "commit", "-qm", "initial")
	git(t, main, "worktree", "add", "-qb", "task", wt)
	return main, wt
}

func indexedFile(t *testing.T, m *Manager, root, path string) *fileData {
	t.Helper()
	r, err := m.runner(root, false)
	if err != nil || r == nil {
		t.Fatalf("runner: %v %v", r, err)
	}
	r.idx.opMu.Lock()
	defer r.idx.opMu.Unlock()
	f := r.idx.files[path]
	if f == nil {
		t.Fatalf("missing %s in %s", path, root)
	}
	return f
}

func TestWorktreeSharesVerifiedMainSymbolsByBlob(t *testing.T) {
	main, wt := linkedCheckout(t)
	writeFiles(t, main, map[string]string{"main-dirty.go": "package p\nfunc DirtyOnMain() {}\n"})
	m := newTestManager(t, "")
	build(t, m, main)
	writeFiles(t, wt, map[string]string{
		"dirty.go":  "package p\nfunc UnstagedEdit() {}\n",
		"staged.go": "package p\nfunc StagedEdit() {}\n",
		"new.go":    "package p\nfunc Untracked() {}\n",
	})
	git(t, wt, "add", "staged.go")
	git(t, wt, "mv", "clean.go", "renamed.go")
	build(t, m, wt)
	a, b := indexedFile(t, m, main, "clean.go"), indexedFile(t, m, wt, "renamed.go")
	if a.blob == "" || b.blob != a.blob || &a.syms[0] != &b.syms[0] {
		t.Fatal("equal blobs did not share the immutable symbols after rename")
	}
	a, b = indexedFile(t, m, main, "tab\tname.py"), indexedFile(t, m, wt, "tab\tname.py")
	if &a.syms[0] != &b.syms[0] {
		t.Fatal("NUL listing did not preserve a tab in the filename")
	}
	if got := names(m, wt); !has(got, "UnstagedEdit") || !has(got, "StagedEdit") || !has(got, "Untracked") || !has(got, "CleanOnWorktree") || has(got, "DirtyOnMain") || has(got, "Original") {
		t.Fatalf("wrong worktree symbols: %v", got)
	}
	if indexedFile(t, m, wt, "dirty.go").blob != "" || indexedFile(t, m, main, "main-dirty.go").blob != "" {
		t.Fatal("dirty content was identified as a staged blob")
	}
	hits, err := m.Symbols(context.Background(), "Shared", []string{wt}, 5)
	if err != nil || len(hits) != 1 || hits[0].Root != wt || hits[0].Path != filepath.Join(wt, "renamed.go") {
		t.Fatalf("reused symbols kept main's path: %+v %v", hits, err)
	}
}

func TestWorktreeRefreshReusesRestoredBlob(t *testing.T) {
	main, wt := linkedCheckout(t)
	writeFiles(t, wt, map[string]string{"dirty.go": "package p\nfunc WorktreeOnly() {}\n"})
	m := newTestManager(t, "")
	build(t, m, main)
	build(t, m, wt)
	a := indexedFile(t, m, main, "dirty.go")
	if f := indexedFile(t, m, wt, "dirty.go"); f.blob != "" || f.staged != a.blob || !has(names(m, wt), "WorktreeOnly") {
		t.Fatalf("unstaged edit: %+v", f)
	}

	// Checkout restores the bytes without changing the staged oid.
	git(t, wt, "checkout", "--", "dirty.go")
	if err := m.Refresh(wt); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, wt)
	b := indexedFile(t, m, wt, "dirty.go")
	if a.blob == "" || b.blob != a.blob || len(a.syms) != 1 || len(b.syms) != 1 || &a.syms[0] != &b.syms[0] {
		t.Fatal("restored blob did not share main's symbols")
	}
}

func TestReleasedMainCacheCanSupplyWorktreeSymbols(t *testing.T) {
	main, wt := linkedCheckout(t)
	m := newTestManager(t, "")
	build(t, m, main)
	if err := m.Release(main); err != nil {
		t.Fatal(err)
	}
	base := m.mainSnapshot(wt)
	if base == nil || len(base.files) == 0 || base.files[0].blob == "" {
		t.Fatal("released main's blob metadata was not persisted")
	}
	// Hold the single disk load used by this build, to verify actual slice sharing.
	m.cfg.reuse = func(string) *snapshot { return base }
	build(t, m, wt)
	for _, a := range base.files {
		b := indexedFile(t, m, wt, a.path)
		if len(a.syms) > 0 && &a.syms[0] != &b.syms[0] {
			t.Fatalf("disk symbols were re-extracted: %s", a.path)
		}
	}
	if st := m.Status([]string{main})[0]; st.State != StateIdle {
		t.Fatal("worktree usage kept main resident")
	}
}

func TestWorktreeDoesNotReuseAnotherRepositoryOrLanguage(t *testing.T) {
	main, wt := linkedCheckout(t)
	m := newTestManager(t, "")
	build(t, m, main)
	other := t.TempDir()
	writeFiles(t, other, map[string]string{"clean.go": "package p\nfunc Shared() {}\n"})
	git(t, other, "init", "-q")
	git(t, other, "add", ".")
	build(t, m, other)
	a, b := indexedFile(t, m, main, "clean.go"), indexedFile(t, m, other, "clean.go")
	if &a.syms[0] == &b.syms[0] {
		t.Fatal("symbols shared across unrelated repositories")
	}
	git(t, wt, "mv", "clean.go", "clean.py")
	build(t, m, wt)
	if b := indexedFile(t, m, wt, "clean.py"); len(b.syms) != 0 {
		t.Fatalf("Go extraction reused for Python: %+v", b.syms)
	}
	// A target symlink is excluded, even when its index has the same oid.
	if err := os.Remove(filepath.Join(wt, "dirty.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(main, "dirty.go"), filepath.Join(wt, "dirty.go")); err != nil {
		t.Fatal(err)
	}
	if err := m.Refresh(wt); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, wt)
	if has(names(m, wt), "Original") {
		t.Fatal("symlink source indexed")
	}
}

func TestWorktreeDoesNotBorrowReplacedMain(t *testing.T) {
	needGit(t)
	base := t.TempDir()
	main, wt := filepath.Join(base, "main"), filepath.Join(base, "wt")
	initMain := func() {
		writeFiles(t, main, map[string]string{"same.go": "package p\nfunc Same() {}\n"})
		git(t, main, "init", "-q")
		git(t, main, "add", "same.go")
	}
	initMain()
	m := newTestManager(t, "")
	build(t, m, main)
	old := indexedFile(t, m, main, "same.go")

	// The replacement has the same blob, but its main has never been indexed.
	if err := os.Rename(main, filepath.Join(base, "previous")); err != nil {
		t.Fatal(err)
	}
	initMain()
	git(t, main, "commit", "-qm", "initial")
	git(t, main, "worktree", "add", "-q", "--detach", wt)
	build(t, m, wt)
	current := indexedFile(t, m, wt, "same.go")
	if old.blob == "" || old.blob != current.blob || len(old.syms) != 1 || len(current.syms) != 1 {
		t.Fatalf("expected identical indexed blobs: old=%+v current=%+v", old, current)
	}
	if &old.syms[0] == &current.syms[0] {
		t.Fatal("worktree borrowed symbols from the previous repository at the same path")
	}
}

func TestWorktreeIncrementalSyncSkipsReuseAndCachesBlobMap(t *testing.T) {
	main, wt := linkedCheckout(t)
	m := newTestManager(t, "")
	build(t, m, main)
	mainRunner, err := m.runner(main, false)
	if err != nil || mainRunner == nil {
		t.Fatalf("main runner: %v", err)
	}
	mainSnap := mainRunner.idx.snap.Load()
	if mainSnap == nil {
		t.Fatal("missing main snapshot")
	}

	var reuseCalls atomic.Int32
	origReuse := m.cfg.reuse
	m.cfg.reuse = func(root string) *snapshot {
		reuseCalls.Add(1)
		return origReuse(root)
	}

	// Initial worktree build uses main snapshot and lazily builds byBlob once.
	build(t, m, wt)
	if reuseCalls.Load() != 1 {
		t.Fatalf("initial worktree build reuse calls = %d, want 1", reuseCalls.Load())
	}
	if len(mainSnap.byBlob) == 0 {
		t.Fatal("main snapshot did not populate lazy byBlob map")
	}
	firstMapPtr := reflect.ValueOf(mainSnap.byBlob).Pointer()

	// Incremental file save (paths != nil) must skip reuse entirely.
	writeFiles(t, wt, map[string]string{"dirty.go": "package p\nfunc SavedEdit() {}\n"})
	if err := m.Update(wt, []string{filepath.Join(wt, "dirty.go")}); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, wt)
	if reuseCalls.Load() != 1 {
		t.Fatalf("incremental save triggered reuse: calls = %d, want 1", reuseCalls.Load())
	}
	if !has(names(m, wt), "SavedEdit") {
		t.Fatalf("incremental save did not index SavedEdit: %v", names(m, wt))
	}

	// Full refresh with zero jobs needing symbol extraction for a staged blob
	// (only dirty.go is unstaged, all clean files already match their blob) skips reuse.
	writeFiles(t, wt, map[string]string{"dirty.go": "package p\nfunc SavedEdit2() {}\n"})
	git(t, wt, "add", "dirty.go")
	writeFiles(t, wt, map[string]string{"dirty.go": "package p\nfunc UnstagedAgain() {}\n"})
	if err := m.Refresh(wt); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, wt)
	if got := reuseCalls.Load(); got != 1 {
		t.Fatalf("refresh loaded main for an unverified edit: calls = %d", got)
	}
	// Restore dirty.go to staged so every file already has matching blob, then refresh again.
	git(t, wt, "checkout", "--", "dirty.go")
	if err := m.Refresh(wt); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, wt)
	beforeNoop := reuseCalls.Load()
	if err := m.Refresh(wt); err != nil {
		t.Fatal(err)
	}
	waitRoots(t, m, wt)
	if reuseCalls.Load() != beforeNoop {
		t.Fatalf("no-op full refresh triggered reuse: before=%d after=%d", beforeNoop, reuseCalls.Load())
	}

	// A second linked worktree reuses the exact same cached byBlob map on mainSnap.
	wt2 := filepath.Join(filepath.Dir(main), "wt2")
	git(t, main, "worktree", "add", "-qb", "task2", wt2)
	build(t, m, wt2)
	if gotPtr := reflect.ValueOf(mainSnap.byBlob).Pointer(); gotPtr != firstMapPtr {
		t.Fatalf("byBlob map was rebuilt instead of cached via sync.Once")
	}
}
