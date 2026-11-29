package index

import (
	"context"
	"os"
	"path/filepath"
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
