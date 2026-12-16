package providers

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTaskDiskHomeAlias(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "home")
	alias := filepath.Join(base, "alias")
	checkout := filepath.Join(home, "repo")
	if err := os.MkdirAll(checkout, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", alias)
	t.Setenv("XDG_STATE_HOME", "")
	if err := os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: elsewhere"), 0600); err != nil {
		t.Fatal(err)
	}
	for id, path := range map[string]string{"active": filepath.Join(alias, "repo"), "previous": checkout} {
		status := TaskRunning
		if id == "previous" {
			status = TaskDone
		}
		writeTaskRecord(t, TaskMeta{ID: id, Run: "team", Status: status, Worktree: &TaskWorktree{Path: path}})
	}
	result, err := ReadTaskDiskUsage("team")
	if err != nil || len(result.Records.Items) != 2 || len(result.Worktrees.Items) != 1 || result.Worktrees.ActiveBytes != int64(len("gitdir: elsewhere")) {
		t.Fatalf("task disk usage through HOME: %+v, %v", result, err)
	}
}
