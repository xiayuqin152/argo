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
