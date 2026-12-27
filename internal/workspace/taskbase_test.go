package workspace

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/gitx"
)

// WF-10: a branch AddRepoWorktrees creates records the commit it started
// from; an existing branch it only checks out records nothing.
func TestAddRepoWorktreesRecordsTheTaskBase(t *testing.T) {
	repo := setupRepo(t)
	start := gitOut(t, repo, "rev-parse", "HEAD")
	created, err := AddRepoWorktrees([]string{repo}, "feat-base", nil)
	if err != nil || len(created) != 1 {
		t.Fatalf("created: %+v, %v", created, err)
	}
	if got := gitx.BranchBase(context.Background(), repo, "feat-base"); got != start {
		t.Fatalf("recorded base %q, want %s", got, start)
	}
	gitTest(t, repo, "branch", "already")
	if _, err := AddRepoWorktrees([]string{repo}, "already", nil); err != nil {
		t.Fatal(err)
	}
	if got := gitx.BranchBase(context.Background(), repo, "already"); got != "" {
		t.Fatalf("existing branch got a base: %q", got)
	}
}

// FT39-02: the task progress row of a worktree counts the commits since the
// recorded start and those on no remote branch; without a record, -1.
func TestChangesCountsCommitsSinceTheTaskBase(t *testing.T) {
	repo := setupRepo(t)
	origin := repo + "-origin.git"
	gitTest(t, repo, "clone", "-q", "--bare", repo, origin)
	gitTest(t, repo, "remote", "add", "origin", origin)
	gitTest(t, repo, "fetch", "-q", "origin")
	created, err := AddRepoWorktrees([]string{repo}, "prog", nil)
	if err != nil {
		t.Fatal(err)
	}
	wt := created[0].Path
	for _, m := range []string{"one", "two"} {
		gitTest(t, wt, "commit", "-q", "--allow-empty", "-m", m)
	}
	if err := os.WriteFile(filepath.Join(wt, "new.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := Changes(context.Background(), []Root{{Path: wt, Name: "repo · prog", Worktree: "prog"}, {Path: repo, Name: "repo"}})
	if got[0].BaseAhead != 2 || got[0].Unpushed != 2 || got[0].Count != 1 {
		t.Fatalf("worktree: %+v", got[0])
	}
	if got[1].BaseAhead != -1 || got[1].Unpushed != 0 {
		t.Fatalf("main checkout (no task base, everything pushed): %+v", got[1])
	}
	lone := setupRepo(t)
	gitTest(t, lone, "checkout", "-q", "-b", "local-only")
	if got := Changes(context.Background(), []Root{{Path: lone, Name: "lone"}}); got[0].Unpushed != -1 {
		t.Fatalf("no remote at all: %+v", got[0])
	}
}

func TestAddRepoWorktreesAndFetchRefsIgnoreShadowingTag(t *testing.T) {
	repo := setupRepo(t)
	c1 := gitOut(t, repo, "rev-parse", "HEAD")
	gitTest(t, repo, "tag", "release", c1)
	gitTest(t, repo, "checkout", "-q", "-b", "release")
	gitTest(t, repo, "commit", "-q", "--allow-empty", "-m", "release-tip")
	c2 := gitOut(t, repo, "rev-parse", "HEAD")
	if c1 == c2 {
		t.Fatalf("expected distinct commits, got %s", c1)
	}

	// Empty base while checked out on branch "release" with tag "release" at C1.
	created, err := AddRepoWorktrees([]string{repo}, "feat-from-empty", nil)
	if err != nil || len(created) != 1 {
		t.Fatalf("empty base: %+v, %v", created, err)
	}
	if created[0].Base != "release" || created[0].Commit != c2 {
		t.Fatalf("empty base created = %+v, want Base=release Commit=%s", created[0], c2)
	}
	if head := gitOut(t, created[0].Path, "rev-parse", "HEAD"); head != c2 {
		t.Fatalf("empty base worktree HEAD = %s, want %s", head, c2)
	}
	if recorded := gitx.BranchBase(context.Background(), repo, "feat-from-empty"); recorded != c2 {
		t.Fatalf("empty base argoBase = %q, want %s", recorded, c2)
	}

	// Explicit base "release" resolves refs/heads/release (C2), not refs/tags/release (C1).
	created, err = AddRepoWorktrees([]string{repo}, "feat-from-explicit", []string{"release"})
	if err != nil || len(created) != 1 {
		t.Fatalf("explicit base: %+v, %v", created, err)
	}
	if created[0].Base != "release" || created[0].Commit != c2 {
		t.Fatalf("explicit base created = %+v, want Base=release Commit=%s", created[0], c2)
	}
	if head := gitOut(t, created[0].Path, "rev-parse", "HEAD"); head != c2 {
		t.Fatalf("explicit base worktree HEAD = %s, want %s", head, c2)
	}
	if recorded := gitx.BranchBase(context.Background(), repo, "feat-from-explicit"); recorded != c2 {
		t.Fatalf("explicit base argoBase = %q, want %s", recorded, c2)
	}

	// FetchRefs(ctx, repo, []string{""}) must recognize branch.release.argoBase
	// when checked out on "release" despite same-named tag "release".
	if err := gitx.SetBranchBase(repo, "release", c1); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "unreachable.git")
	gitTest(t, repo, "remote", "add", "origin", gone)
	fetched, err := FetchRefs(context.Background(), repo, []string{""})
	if err != nil || len(fetched) != 0 {
		t.Fatalf("FetchRefs with branch.release.argoBase: fetched=%v err=%v", fetched, err)
	}

	// Existing branch "release" checked out from another branch reports Commit == C2.
	gitTest(t, repo, "checkout", "-q", "main")
	created, err = AddRepoWorktrees([]string{repo}, "release", nil)
	if err != nil || len(created) != 1 {
		t.Fatalf("existing branch: %+v, %v", created, err)
	}
	if created[0].NewBranch || created[0].Base != "release" || created[0].Commit != c2 {
		t.Fatalf("existing branch created = %+v, want NewBranch=false Base=release Commit=%s", created[0], c2)
	}
	if head := gitOut(t, created[0].Path, "rev-parse", "HEAD"); head != c2 {
		t.Fatalf("existing branch worktree HEAD = %s, want %s", head, c2)
	}
}
