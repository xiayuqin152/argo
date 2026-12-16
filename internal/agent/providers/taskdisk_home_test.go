package providers

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTaskDiskHomeAlias(t *testing.T) {
	t.Run("home", func(t *testing.T) { testTaskDiskAlias(t, "HOME") })
	t.Run("state", func(t *testing.T) { testTaskDiskAlias(t, "XDG_STATE_HOME") })
	t.Run("both", func(t *testing.T) { testTaskDiskAlias(t, "HOME", "XDG_STATE_HOME") })
}

func testTaskDiskAlias(t *testing.T, vars ...string) {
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
	t.Setenv("XDG_STATE_HOME", "")
	for _, name := range vars {
		t.Setenv(name, alias)
	}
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
		t.Fatalf("records=%d trees=%d active=%d err=%v", len(result.Records.Items), len(result.Worktrees.Items), result.Worktrees.ActiveBytes, err)
	}
}

func TestTaskDiskNestedWorktrees(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", base)
	outer := filepath.Join(base, "outer")
	inner := filepath.Join(outer, "sub", "inner")
	if err := os.MkdirAll(inner, 0700); err != nil {
		t.Fatal(err)
	}
	const gitfile = "gitdir: elsewhere"
	for _, path := range []string{outer, inner} {
		if err := os.WriteFile(filepath.Join(path, ".git"), []byte(gitfile), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeTaskRecord(t, TaskMeta{ID: "old", Run: "one", Status: TaskDone, Worktree: &TaskWorktree{Path: outer}})
	writeTaskRecord(t, TaskMeta{ID: "live", Run: "two", Status: TaskRunning, Worktree: &TaskWorktree{Path: inner}})

	const size = int64(len(gitfile))
	all, err := ReadTaskDiskUsage("")
	if g := all.Worktrees; err != nil || len(g.Items) != 2 || g.ActiveBytes != size || g.EndedBytes != size || g.Bytes != 2*size {
		t.Fatalf("nested trees: bytes=%d active=%d ended=%d err=%v", g.Bytes, g.ActiveBytes, g.EndedBytes, err)
	}
	// A checkout outside the selected run has no separate row.
	one, err := ReadTaskDiskUsage("one")
	if g := one.Worktrees; err != nil || len(g.Items) != 1 || g.EndedBytes != 2*size {
		t.Fatalf("outer tree alone: %+v, %v", g, err)
	}
}
