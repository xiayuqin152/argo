package gitx

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestBaseDistanceInvalidatesWorktreeHeadSymrefsAndRevExpressions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mainRepo := filepath.Join(root, "repo")
	mustGit := func(dir string, args ...string) {
		t.Helper()
		if _, err := Run(ctx, dir, nil, args...); err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
	}
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(mainRepo, "init", "-b", "main")
	mustGit(mainRepo, "config", "user.name", "Test")
	mustGit(mainRepo, "config", "user.email", "test@example.com")

	writeCommit := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(dir, "add", name)
		mustGit(dir, "commit", "-m", name)
	}

	writeCommit(mainRepo, "a.txt", "1\n")
	mustGit(mainRepo, "branch", "feature")
	mustGit(mainRepo, "update-ref", "refs/remotes/origin/main", "HEAD")
	mustGit(mainRepo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

	// 1. Linked worktree with base="HEAD": moving the linked worktree's HEAD
	// while mainRepo's HEAD stays fixed must immediately invalidate BaseDistance.
	wt := filepath.Join(root, "wt")
	mustGit(mainRepo, "worktree", "add", "-b", "wt-base", wt, "main")
	d0, err := BaseDistance(ctx, wt, "HEAD", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if d0.Ahead != 0 || d0.Behind != 0 {
		t.Fatalf("initial wt HEAD distance = %+v, want 0/0", d0)
	}
	writeCommit(wt, "wt.txt", "wt\n")
	d1, err := BaseDistance(ctx, wt, "HEAD", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if d1.Behind != 1 || d1.Ahead != 0 {
		t.Fatalf("after wt commit distance = %+v, want Behind=1 Ahead=0", d1)
	}

	// 2. Symbolic ref base ("origin" -> refs/remotes/origin/HEAD -> refs/remotes/origin/main):
	// advancing refs/remotes/origin/main without touching refs/remotes/origin/HEAD must invalidate.
	dOrig0, err := BaseDistance(ctx, mainRepo, "origin", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dOrig0.Ahead != 0 || dOrig0.Behind != 0 {
		t.Fatalf("initial origin distance = %+v, want 0/0", dOrig0)
	}
	writeCommit(mainRepo, "b.txt", "2\n")
	mustGit(mainRepo, "update-ref", "refs/remotes/origin/main", "HEAD")
	dOrig1, err := BaseDistance(ctx, mainRepo, "origin", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dOrig1.Behind != 1 || dOrig1.Ahead != 0 {
		t.Fatalf("after origin/main advance distance = %+v, want Behind=1 Ahead=0", dOrig1)
	}

	// 3. Loose remote-tracking branch ("origin/main") must produce a non-empty
	// refStamp (tolerating ENOTDIR on refs/remotes/origin/main/HEAD), populate
	// distCache, and invalidate on update-ref.
	stamp0 := refStamp(mainRepo, "origin/main", "feature")
	if stamp0 == "" {
		t.Fatal("expected non-empty refStamp for origin/main with loose refs/remotes/origin/main")
	}
	dRemote0, err := BaseDistance(ctx, mainRepo, "origin/main", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dRemote0.Behind != 1 || dRemote0.Ahead != 0 {
		t.Fatalf("origin/main distance = %+v, want Behind=1 Ahead=0", dRemote0)
	}

	// 4. Revision expression ("main~1") must never serve stale cached counts.
	dRev0, err := BaseDistance(ctx, mainRepo, "main~1", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dRev0.Behind != 0 || dRev0.Ahead != 0 {
		t.Fatalf("main~1 distance = %+v, want 0/0", dRev0)
	}
	writeCommit(mainRepo, "c.txt", "3\n")
	dRev1, err := BaseDistance(ctx, mainRepo, "main~1", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dRev1.Behind != 1 || dRev1.Ahead != 0 {
		t.Fatalf("after second main commit main~1 distance = %+v, want Behind=1 Ahead=0", dRev1)
	}
}
