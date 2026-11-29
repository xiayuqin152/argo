package worktrees

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sparseWorktree makes other and selected directories in the fixture's main
// checkout, commits them, and creates a partial (sparse) linked worktree of
// the selected ones. Directories in other are not materialised.
func (f *fixture) sparseWorktree(branch string, other, selected []string) string {
	f.t.Helper()
	for _, d := range append(append([]string{}, other...), selected...) {
		if err := os.MkdirAll(filepath.Join(f.repo, d), 0755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.repo, d, "file.txt"), []byte(d+"\n"), 0644); err != nil {
			f.t.Fatal(err)
		}
	}
	git(f.t, f.repo, "add", "-A")
	git(f.t, f.repo, "commit", "-qm", "dirs")
	path := filepath.Join(f.wts, strings.ReplaceAll(branch, "/", "-"))
	git(f.t, f.repo, "worktree", "add", "--no-checkout", "-q", "-b", branch, path)
	git(f.t, path, append([]string{"sparse-checkout", "set", "--cone", "--"}, selected...)...)
	git(f.t, path, "checkout")
	f.worktrees[branch] = path
	return path
}

// TestListShowsSparseSetAndKeepsStatusHonest: the manager names a partial
// checkout's directory set, and the files outside it are not changes — the
// entry stays safe to delete.
func TestListShowsSparseSetAndKeepsStatusHonest(t *testing.T) {
	f := newFixture(t)
	wt := f.sparseWorktree("partial", []string{"other", "vendor"}, []string{"src", "docs"})
	if _, err := os.Stat(filepath.Join(wt, "src", "file.txt")); err != nil {
		t.Fatalf("src missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "other", "file.txt")); !os.IsNotExist(err) {
		t.Fatalf("other/ should not be checked out: %v", err)
	}
	e := entryOf(t, f.listed(t), wt)
	if strings.Join(e.Sparse, ",") != "docs,src" { // git lists the set sorted
		t.Fatalf("entry sparse: %+v", e.Sparse)
	}
	if e.Tracked != 0 || e.Untracked != 0 {
		t.Fatalf("files outside the set read as changes: %+v", e)
	}
	if !e.Safe || !e.Merged {
		t.Fatalf("a clean partial checkout is not safe: %+v", e)
	}
	// Deleting it works exactly like a full checkout.
	res, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, ExpectedHead: e.Head})
	if err != nil || res.BranchError != "" {
		t.Fatalf("remove: %+v %v", res, err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("the partial checkout survived: %v", err)
	}
}

// TestSparseWorktreeStillNeedsProtection: a partial checkout is not a way
// around the non-Git keep reasons; a forced deletion with a reason is
// refused until the caller accepts it.
func TestSparseWorktreeStillNeedsProtection(t *testing.T) {
	f := newFixture(t)
	wt := f.sparseWorktree("partial", nil, []string{"src"})
	f.protect = func(_ context.Context, paths []string) map[string]Protection {
		out := map[string]Protection{}
		for _, path := range paths {
			out[path] = Protection{Reasons: []KeepReason{{Kind: "editor", Label: "1 个未保存的编辑器修改"}}}
		}
		return out
	}
	e := entryOf(t, f.listed(t), wt)
	if e.Safe || !e.GitSafe || len(e.KeepReasons) != 1 {
		t.Fatalf("protection must narrow safety only: %+v", e)
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: true}); err == nil {
		t.Fatal("a forced delete ignored the keep reason")
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatal("the protected partial checkout was deleted")
	}
}
