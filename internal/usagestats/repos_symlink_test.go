package usagestats

import (
	"os"
	"path/filepath"
	"testing"
)

// P2-1: a symlink to the repository root, and a path reached through it, share
// the main checkout's identity instead of opening a second row.
func TestRepoOfResolvesSymlinkRootAndSubdir(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "repos", "loom", "main")
	makeGitRepo(t, main)
	if err := os.MkdirAll(filepath.Join(main, "internal", "server"), 0o700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "loom-alias")
	if err := os.Symlink(main, alias); err != nil {
		t.Fatal(err)
	}
	var cache repoCache
	direct := cache.repoOf(main)
	viaRoot := cache.repoOf(alias)
	if !viaRoot.ok || viaRoot.repo != main || viaRoot.worktree != main {
		t.Fatalf("symlink root identity: %+v want repo/worktree %s", viaRoot, main)
	}
	if viaRoot.repo != direct.repo || viaRoot.worktree != direct.worktree {
		t.Fatalf("symlink split one repo into two rows: %+v vs %+v", viaRoot, direct)
	}
	// A cwd below a link that points at a repository subdirectory still walks
	// up to the same work tree once the symlink is normalised.
	subLink := filepath.Join(base, "internal-link")
	if err := os.Symlink(filepath.Join(main, "internal"), subLink); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(subLink, "server")
	viaSub := cache.repoOf(deep)
	if !viaSub.ok || viaSub.worktree != main || viaSub.repo != main {
		t.Fatalf("symlinked subdirectory: %+v want worktree/repo %s", viaSub, main)
	}
}

// P2-1: retargeting one link path at a different repository re-attributes it,
// because the cache key is the resolved real path, not the lexical link name.
func TestRepoOfSymlinkRetargetReattributes(t *testing.T) {
	base := t.TempDir()
	repoA := filepath.Join(base, "a")
	repoB := filepath.Join(base, "b")
	makeGitRepo(t, repoA)
	makeGitRepo(t, repoB)
	link := filepath.Join(base, "link")
	if err := os.Symlink(repoA, link); err != nil {
		t.Fatal(err)
	}
	var cache repoCache
	if info := cache.repoOf(link); !info.ok || info.repo != repoA {
		t.Fatalf("initial link target: %+v", info)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repoB, link); err != nil {
		t.Fatal(err)
	}
	info := cache.repoOf(link)
	if !info.ok || info.repo != repoB || info.worktree != repoB {
		t.Fatalf("retargeted link kept the old repository: %+v want %s", info, repoB)
	}
}

// P2-1: a deleted cwd (including a symlink that no longer resolves) falls back
// to the explicit missing-cwd rule instead of guessing an identity.
func TestRepoOfDeletedSymlinkDoesNotGuess(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "repo")
	makeGitRepo(t, main)
	link := filepath.Join(base, "gone-link")
	if err := os.Symlink(main, link); err != nil {
		t.Fatal(err)
	}
	var cache repoCache
	if info := cache.repoOf(link); !info.ok {
		t.Fatalf("existing link did not resolve: %+v", info)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if info := cache.repoOf(link); info.ok {
		t.Fatalf("deleted symlink kept a guessed identity: %+v", info)
	}
}

// P3-1: with the worktree's .git file untouched (same mtime), changing the
// commondir it resolves through must invalidate the cached identity.
func TestRepoCacheInvalidatesWhenCommonDirChanges(t *testing.T) {
	base := t.TempDir()
	mainA := filepath.Join(base, "a")
	mainB := filepath.Join(base, "b")
	wt := filepath.Join(base, "wt")
	makeGitRepo(t, mainA)
	makeGitRepo(t, mainB)
	makeLinkedWorktree(t, mainA, wt, "one")

	var cache repoCache
	if info := cache.repoOf(wt); !info.ok || info.repo != mainA {
		t.Fatalf("initial: %+v", info)
	}
	gitFile := filepath.Join(wt, ".git")
	gitStat, err := os.Stat(gitFile)
	if err != nil {
		t.Fatal(err)
	}
	admin := filepath.Join(mainA, ".git", "worktrees", "one")
	// Point commondir at repository B's common directory without touching the
	// worktree's .git file, so its mtime stays identical.
	writeFile(t, filepath.Join(admin, "commondir"), filepath.Join(mainB, ".git")+"\n")
	if info, err := os.Stat(gitFile); err != nil || !info.ModTime().Equal(gitStat.ModTime()) {
		t.Fatalf(".git mtime must stay unchanged: %v %v", info, err)
	}
	info := cache.repoOf(wt)
	if !info.ok || info.repo != mainB {
		t.Fatalf("commondir change did not re-attribute the worktree: %+v want %s", info, mainB)
	}
}

// P3-1: when the gitdir the .git file names disappears (the .git file itself
// keeps its mtime), the stale cache entry is dropped rather than reused.
func TestRepoCacheInvalidatesWhenGitDirTargetVanishes(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt")
	makeGitRepo(t, main)
	makeLinkedWorktree(t, main, wt, "one")

	var cache repoCache
	if info := cache.repoOf(wt); !info.ok || info.repo != main {
		t.Fatalf("initial: %+v", info)
	}
	gitFile := filepath.Join(wt, ".git")
	gitStat, err := os.Stat(gitFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(main, ".git", "worktrees", "one")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(gitFile); err != nil || !info.ModTime().Equal(gitStat.ModTime()) {
		t.Fatalf(".git mtime must stay unchanged: %v %v", info, err)
	}
	if info := cache.repoOf(wt); info.ok && info.repo == main {
		t.Fatalf("vanished gitdir target kept the stale repository: %+v", info)
	}
}

// P2-3: only the established repos/<name>/main layout relabels a "main" row to
// its parent; an ordinary .../main keeps the basename, so adding it as a
// project uses the real name.
func TestRepoNameLayoutRule(t *testing.T) {
	cases := map[string]string{
		"/workspaces/repos/loom/main": "loom",
		"/work/main":                  "main",
		"/home/repos/main":            "main", // bare repos/main has no <name> segment
		"/repos/main":                 "main", // no name segment above repos/
		"/r/foo":                      "foo",
		"/r/repos/bar/main":           "bar",
	}
	for repo, want := range cases {
		if got := repoName(repo); got != want {
			t.Errorf("repoName(%q) = %q, want %q", repo, got, want)
		}
	}
}
