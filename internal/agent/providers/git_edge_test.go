package providers

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Worktree planning must handle repository states users actually hit: a
// detached HEAD, a merge conflict in progress, and a shallow clone.
func TestPlanTaskWorktreeGitEdgeStates(t *testing.T) {
	runGit := func(t *testing.T, dir string, args ...string) (string, error) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid",
			"GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
		b, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(b)), err
	}
	mkRepo := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"commit", "--allow-empty", "-qm", "base"}} {
			if out, err := runGit(t, dir, args...); err != nil {
				t.Fatalf("git %v: %v %s", args, err, out)
			}
		}
		return dir
	}
	t.Run("detached HEAD", func(t *testing.T) {
		repo := mkRepo(t)
		if out, err := runGit(t, repo, "checkout", "-q", "--detach"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		plan, err := planTaskWorktreeAt(repo, "race/edge/detached", "", "", t.TempDir())
		if err != nil || plan.Base != "HEAD" || plan.BaseCommit == "" {
			t.Fatalf("plan = %+v, %v", plan, err)
		}
	})
	t.Run("merge conflict", func(t *testing.T) {
		repo := mkRepo(t)
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("main\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runGit(t, repo, "add", "a.txt"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if out, err := runGit(t, repo, "commit", "-qm", "main"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if out, err := runGit(t, repo, "checkout", "-qb", "other"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("other\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runGit(t, repo, "commit", "-qam", "other"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if out, err := runGit(t, repo, "checkout", "-q", "main"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("main side\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runGit(t, repo, "commit", "-qam", "main side"); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		if out, err := runGit(t, repo, "merge", "other"); err == nil {
			t.Fatalf("merge unexpectedly succeeded: %s", out)
		}
		plan, err := planTaskWorktreeAt(repo, "race/edge/conflict", "main", "", t.TempDir())
		if err != nil || plan.BaseCommit == "" {
			t.Fatalf("plan = %+v, %v", plan, err)
		}
		if out, _ := runGit(t, repo, "status", "--porcelain"); !strings.Contains(out, "UU") && !strings.Contains(out, "AA") {
			t.Fatalf("merge conflict state was altered: %q", out)
		}
	})
	t.Run("shallow clone", func(t *testing.T) {
		src := mkRepo(t)
		clone := filepath.Join(t.TempDir(), "shallow")
		if out, err := runGit(t, filepath.Dir(clone), "clone", "-q", "--depth", "1", "file://"+src, clone); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		plan, err := planTaskWorktreeAt(clone, "race/edge/shallow", "", "", t.TempDir())
		if err != nil || plan.BaseCommit == "" {
			t.Fatalf("plan = %+v, %v", plan, err)
		}
		if err := createTaskWorktree(plan); err != nil {
			t.Fatalf("create in shallow clone: %v", err)
		}
	})
}
