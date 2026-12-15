package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/gitx"
	"loom/internal/watch"
	"loom/internal/workspace"
)

func TestLinkedSyncFindsGitInitializedInSavedFolder(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	repo := filepath.Join(base, " checkout ")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	_, saved, err := store.CreateProject("project", repo)
	if err != nil || len(saved.Roots) != 1 || saved.Roots[0].Kind != workspace.KindFolder {
		t.Fatalf("registration before git init = %+v, %v", saved, err)
	}
	if _, err := store.Get(saved.ID); err != nil {
		t.Fatal(err)
	}
	common := filepath.Join(base, " metadata ")
	linked := filepath.Join(base, " linked ")
	git(t, repo, "init", "-q", "--separate-git-dir", common)
	git(t, repo, "commit", "-q", "--allow-empty", "-m", "initial")
	git(t, repo, "worktree", "add", "-qb", "feature", linked)
	admin, _, ok := gitx.Dirs(linked)
	if !ok {
		t.Fatalf("Git metadata missing for %q", linked)
	}
	write(t, filepath.Join(admin, "commondir"), common+"\n")

	hub := watch.NewHub()
	t.Cleanup(func() { hub.Close() })
	l := newLinkedWorktrees(store, hub)
	t.Cleanup(l.close)
	store.SetLinked(l.roots)
	l.sync(context.Background())

	got, err := store.Get(saved.ID)
	if err != nil || got.Name != "default" || got.Path != repo || len(got.Roots) != 2 {
		t.Fatalf("workspace after linked sync = %+v, %v", got, err)
	}
	if got.Roots[0].Path != repo || got.Roots[1].Path != linked || got.Roots[1].Linked != repo || got.Roots[1].Worktree != filepath.Base(linked) {
		t.Fatalf("linked roots after git init = %+v", got.Roots)
	}
	if !l.known(common) {
		t.Fatalf("linked sync did not register %q", common)
	}
	if got := adminDir(linked); got != admin {
		t.Fatalf("linked administrative directory = %q, want %q", got, admin)
	}
}

func TestWorkspaceGitOperationUsesTheExactGitDirectory(t *testing.T) {
	base := gitx.RealPath(t.TempDir())
	repo := filepath.Join(base, "repo ")
	gitDir := filepath.Join(base, "gitdir ")
	git(t, base, "init", "-q", "--separate-git-dir", filepath.Join(base, "gitdir"), filepath.Join(base, "repo"))
	git(t, base, "init", "-q", "--separate-git-dir", gitDir, repo)
	write(t, filepath.Join(gitDir, "MERGE_HEAD"), "0000000000000000000000000000000000000001\n")
	cache := newGitStatusCache()
	if stamp := cache.stampOf(repo); !stamp.known || stamp.op.Kind != "merge" {
		t.Errorf("status cache did not read the merge from %q", gitDir)
	}
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	s := &Server{WS: workspace.OpenAt(filepath.Join(base, "workspaces.json"))}
	_, w, err := s.WS.CreateProject("project", sub)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if op := operationOf(ctx, sub); op == nil || op.Kind != "merge" {
		t.Fatalf("operation under the registered subdirectory = %+v", op)
	}
	target, err := s.abortTargetOf(ctx, w.ID, sub)
	if err != nil || target.top != repo || target.gitDir != gitDir || target.op == nil || target.op.Kind != "merge" {
		t.Fatalf("workspace operation target = %+v, %v", target, err)
	}
}

func BenchmarkLinkedAdminDirectory(b *testing.B) {
	base := b.TempDir()
	path := filepath.Join(base, "linked")
	admin := filepath.Join(base, "main", ".git", "worktrees", "linked")
	for _, dir := range []string{path, admin} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			b.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: "+admin+"\n"), 0600); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "commondir"), []byte("../..\n"), 0600); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if got := adminDir(path); got != admin {
			b.Fatalf("adminDir = %q, want %q", got, admin)
		}
	}
}
