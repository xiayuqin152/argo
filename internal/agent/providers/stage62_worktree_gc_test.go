package providers

import (
	"os"
	"strings"
	"testing"

	"loom/internal/worktreesetup"
)

func hasWorktreeAllocation(t *testing.T, path string) bool {
	t.Helper()
	st, ok := worktreesetup.StatusForPath(path)
	return ok && st.State != worktreesetup.StateNone
}

func TestRemoveTaskWorktreeUnauthorizedDoesNotReleaseGoneWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	meta, plan := newRemovableTaskWorktree(t, "auth-no-release")
	meta.Run = "target-run"
	writeTaskFixture(t, meta, "do work")
	if _, err := worktreesetup.Skip(plan.Repo, plan.Path); err != nil {
		t.Fatalf("prepare allocation: %v", err)
	}
	if !hasWorktreeAllocation(t, plan.Path) {
		t.Fatalf("fixture allocation missing for %s", plan.Path)
	}
	if err := os.RemoveAll(plan.Path); err != nil {
		t.Fatal(err)
	}
	auth := &taskTeamAuth{run: "caller-run", scoped: true}
	_, err := removeTaskWorktreeWithAuth(meta.ID, true, RemoveOptions{}, auth)
	if err == nil || !strings.Contains(err.Error(), "does not belong to the caller's team") {
		t.Fatalf("unauthorized removal error = %v", err)
	}
	if !hasWorktreeAllocation(t, plan.Path) {
		t.Fatal("unauthorized caller released the vanished worktree's port allocation")
	}
	// An authorized retry cleans the vanished checkout's allocation
	// idempotently even though the directory is already gone.
	_, err = removeTaskWorktreeWithAuth(meta.ID, true, RemoveOptions{}, &taskTeamAuth{})
	if err == nil || !strings.Contains(err.Error(), "工作树目录不存在") {
		t.Fatalf("authorized removal of missing directory error = %v", err)
	}
	if hasWorktreeAllocation(t, plan.Path) {
		t.Fatal("authorized removal did not release the vanished worktree's allocation")
	}
}
