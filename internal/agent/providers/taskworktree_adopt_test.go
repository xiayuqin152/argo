package providers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/workspace"
)

// The page's 「接管」 must protect an Argo-created task worktree from task
// cleanup exactly like the task's own --adopt-worktree flag. The task is put
// in every other way into a removable state (done, clean, merged), so if the
// adoption check is removed this test deletes the directory for real — it is
// also the mutation-verification guard.
func TestProjectAdoptionProtectsWorktreeFromTaskCleanup(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/adopt", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "adopt-cleanup", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")
	gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge work", plan.Branch)

	// Record the page-level adoption in the workspace Store (XDG_CONFIG_HOME
	// is the isolated test home set by taskTestEnvironment).
	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := store.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	// The task belongs to this repository, while a different Project records
	// the page's adoption. Both task and manager cleanup query all Projects.
	p, _, err = store.CreateProject("adopter", repo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetExternalWorktree(p.ID, plan.Path, workspace.ExternalAdopted); err != nil {
		t.Fatal(err)
	}

	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true}); err == nil ||
		!strings.Contains(err.Error(), "已在工作区接管") || !strings.Contains(err.Error(), "Argo 不删除") {
		t.Fatalf("task cleanup of a project-adopted worktree: %v", err)
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatal("adopted task worktree directory was deleted")
	}
	// The direct refusal helper reports the same protection.
	if err := checkTaskWorktreeRemovable(context.Background(), meta, true, RemoveOptions{Force: true}, false); err == nil ||
		!strings.Contains(err.Error(), "已在工作区接管") {
		t.Fatalf("removable check: %v", err)
	}

	// Releasing the adoption restores the normal cleanup path.
	if _, err := store.SetExternalWorktree(p.ID, plan.Path, workspace.ExternalHidden); err != nil {
		t.Fatal(err)
	}
	removed, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true})
	if err != nil {
		t.Fatalf("cleanup after release: %v", err)
	}
	if removed.Worktree.RemovedAt == nil {
		t.Fatal("removed_at not recorded after release")
	}
	if _, err := os.Stat(plan.Path); !os.IsNotExist(err) {
		t.Fatal("worktree still present after release and cleanup")
	}
}

// A Store that cannot be read is a fail-closed refusal, never a guess that
// deletion is allowed.
func TestProjectAdoptionReadFailureRefusesCleanup(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/nostore", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "nostore-cleanup", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull,
		Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")
	gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge work", plan.Branch)

	// Replace the config directory with a file so workspace.Open cannot read
	// the store; projectAdopted must turn that into a cleanup refusal.
	configHome := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "loom")
	if err := os.RemoveAll(configHome); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(configHome), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(configHome), "loom"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true}); err == nil ||
		!strings.Contains(err.Error(), "无法读取工作区接管记录") {
		t.Fatalf("unreadable store must fail closed: %v", err)
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatal("worktree deleted while the adoption record was unreadable")
	}
}
