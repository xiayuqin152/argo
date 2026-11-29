package providers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/gitx"
	"loom/internal/worktreesetup"
)

// The LD task path (task start --worktree, race members) uses the same
// initialisation implementation as multi-repository tasks. It runs
// synchronously: the Agent starts only after it succeeds.
func TestCreateTaskWorktreeRunsConfiguredInitialisation(t *testing.T) {
	taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	repo := newGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("B=2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "node_modules", "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "node_modules", "pkg", "index.js"), []byte("shared\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		Copy:            []string{".env", "node_modules"},
		CopyModes:       map[string]worktreesetup.CopyMode{"node_modules": worktreesetup.CopyModeShared},
		SharedConfirmed: []string{"node_modules"},
		Init:            "test -f .env && echo initialized > initialized.txt",
	}); err != nil {
		t.Fatal(err)
	}
	plan, err := planTaskWorktree(repo, "feat/ld-setup", "HEAD", filepath.Join(t.TempDir(), "wt-root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	// WF-10: the review of this task compares against its start commit.
	if got := gitx.BranchBase(context.Background(), repo, "feat/ld-setup"); got != plan.BaseCommit {
		t.Fatalf("recorded base %q, want %s", got, plan.BaseCommit)
	}
	if err := prepareTaskWorktree(plan, false); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(plan.Path, ".env")); err != nil || !strings.Contains(string(b), "B=2") {
		t.Fatalf(".env: %v %q", err, b)
	}
	if info, err := os.Lstat(filepath.Join(plan.Path, "node_modules")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("RunSync did not create the configured shared link: %+v %v", info, err)
	}
	if b, err := os.ReadFile(filepath.Join(plan.Path, "initialized.txt")); err != nil || !strings.Contains(string(b), "initialized") {
		t.Fatalf("init: %v %q", err, b)
	}
	st, _ := worktreesetup.StatusForDir(plan.Path)
	if st.State != worktreesetup.StateSucceeded || st.PortRange == "" {
		t.Fatalf("status: %+v", st)
	}
	if env := worktreesetup.ParseEnvEntries(worktreesetup.EnvForDir(plan.Path)); env["ARGO_PORT"] == "" || env["ARGO_WORKTREE_PATH"] != plan.Path {
		t.Fatalf("env: %v", env)
	}
}

func TestTaskWorktreeInitFailureIsReportedAndRolledBack(t *testing.T) {
	taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	repo := newGitRepo(t)
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "echo nope; exit 5"}); err != nil {
		t.Fatal(err)
	}
	plan, err := planTaskWorktree(repo, "feat/ld-fail", "HEAD", filepath.Join(t.TempDir(), "wt-root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	err = prepareTaskWorktree(plan, false)
	if err == nil || !strings.Contains(err.Error(), "退出码 5") || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("expected explicit failure with log tail, got %v", err)
	}
	if err := rollbackTaskWorktree(plan); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if _, err := os.Stat(plan.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree not rolled back: %v", err)
	}
	if st, _ := worktreesetup.StatusForDir(plan.Path); st.State != worktreesetup.StateNone {
		t.Fatalf("allocation not released: %+v", st)
	}
}

func TestRemoveTaskWorktreeKeepsCheckoutWhenArchiveFails(t *testing.T) {
	taskTestEnvironment(t)
	t.Setenv("SHELL", "/bin/sh")
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/archive", "HEAD", filepath.Join(t.TempDir(), "wt-root"))
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	if err := prepareTaskWorktree(plan, false); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "wt-archive", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")
	gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge work", plan.Branch)
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Archive: "exit 9"}); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !strings.Contains(err.Error(), "退出码 9") || !strings.Contains(err.Error(), "未删除") {
		t.Fatalf("expected archive failure, got %v", err)
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatalf("worktree removed despite archive failure: %v", err)
	}
	// A successful archive lets the removal proceed and frees the segment.
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Archive: "echo archived > archived.txt"}); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err != nil {
		t.Fatalf("removal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(plan.Path, "archived.txt")); !os.IsNotExist(err) {
		t.Fatalf("worktree still present: %v", err)
	}
	if st, _ := worktreesetup.StatusForDir(plan.Path); st.State != worktreesetup.StateNone {
		t.Fatalf("segment not released: %+v", st)
	}
}
