package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/gitx"
	"loom/internal/worktreesetup"
)

// sparseTaskRepo makes a repository with src/ and docs/ and returns its path.
func sparseTaskRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, d := range []string{"src", "docs"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "main.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "docs", "readme.md"), []byte("# r\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitFixture(t, dir, "init", "-q")
	gitFixture(t, dir, "add", "-A")
	gitFixture(t, dir, "commit", "-qm", "base")
	return dir
}

// TestTaskWorktreeSparse: `task start --worktree --sparse` creates the same
// partial checkout as the page's task path (one shared implementation), and
// the task record names the set.
func TestTaskWorktreeSparse(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := sparseTaskRepo(t)
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktreeSparse(repo, "feat/sparse", "HEAD", root, "src")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Sparse, ",") != "src" {
		t.Fatalf("plan sparse: %+v", plan.Sparse)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(plan.Path, "src", "main.go")); err != nil {
		t.Fatalf("src missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(plan.Path, "docs", "readme.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("docs should not be checked out: %v", err)
	}
	if dirs, err := gitx.SparseDirs(t.Context(), plan.Path); err != nil || strings.Join(dirs, ",") != "src" {
		t.Fatalf("git sparse state: %v %v", dirs, err)
	}
	// A committed change outside the set is still committed from here: the
	// index is complete.
	gitFixture(t, plan.Path, "commit", "--allow-empty", "-qm", "work")
	if out := gitFixture(t, plan.Path, "status", "--porcelain"); out != "" {
		t.Fatalf("status: %s", out)
	}
}

// TestTaskWorktreeSparsePresetName: the CLI value may name a saved preset.
func TestTaskWorktreeSparsePresetName(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := sparseTaskRepo(t)
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		SparsePresets: []worktreesetup.SparsePreset{{Name: "go", Paths: []string{"src"}}},
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := planTaskWorktreeSparse(repo, "feat/preset", "HEAD", t.TempDir(), "go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(plan.Sparse, ",") != "src" {
		t.Fatalf("preset did not resolve: %+v", plan.Sparse)
	}
	if _, err := planTaskWorktreeSparse(repo, "feat/bad", "HEAD", t.TempDir(), "nope/../.."); err == nil {
		t.Fatal("an invalid directory list was accepted")
	}
}

// TestTaskWorktreeSparseFailureCleansUp: a failure after git created the
// checkout (here the sparse set itself is refused by git) removes the
// worktree and the branch this call created.
func TestTaskWorktreeSparseFailureCleansUp(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := sparseTaskRepo(t)
	plan, err := planTaskWorktree(repo, "feat/broken", "HEAD", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Bypass validation: cone mode refuses this pattern at the sparse step,
	// after `worktree add --no-checkout` already succeeded.
	plan.Sparse = []string{"src*"}
	if err := createTaskWorktree(plan); err == nil {
		t.Fatal("createTaskWorktree accepted a refused sparse pattern")
	}
	if _, err := os.Stat(plan.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the failed checkout was left behind: %v", err)
	}
	if _, err := gitTrim(repo, "rev-parse", "--verify", "--quiet", "refs/heads/feat/broken"); err == nil {
		t.Fatal("the branch of the failed checkout was left behind")
	}
	if out, _ := gitTrim(repo, "worktree", "list", "--porcelain"); strings.Contains(out, plan.Path) {
		t.Fatalf("git still registers the failed checkout:\n%s", out)
	}
}

func TestSparseNeedsWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := sparseTaskRepo(t)
	_, err := StartTaskSpec(TaskSpec{CLI: "claude", Workdir: repo, Prompt: "x", Sparse: "src"}, "/bin/false")
	if err == nil || !strings.Contains(err.Error(), "--sparse") {
		t.Fatalf("err: %v", err)
	}
}
