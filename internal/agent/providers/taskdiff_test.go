package providers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDiffTaskSeparatesCommittedStagedUnstagedUntracked(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	root := filepath.Join(t.TempDir(), "argo-worktrees")
	plan, err := planTaskWorktree(repo, "feat/diff", "HEAD", root)
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "diff-task", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")

	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(plan.Path, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Committed on the task branch.
	write("committed.txt", "one\n")
	gitFixture(t, plan.Path, "add", "committed.txt")
	gitFixture(t, plan.Path, "commit", "-qm", "add committed")
	// Staged but not committed.
	write("staged.txt", "staged\n")
	gitFixture(t, plan.Path, "add", "staged.txt")
	// Tracked file modified but not staged.
	write("committed.txt", "one\ntwo\n")
	// Untracked file.
	write("untracked.txt", "new file\n")
	write("untracked-empty.txt", "")

	d, err := DiffTask(meta.ID, "full")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Commits) != 1 || d.Commits[0].Subject != "add committed" || d.Commits[0].Hash == "" {
		t.Fatalf("commits: %+v", d)
	}
	if !strings.Contains(d.Committed, "committed.txt") || strings.Contains(d.Committed, "staged.txt") {
		t.Fatalf("committed diff: %q", d.Committed)
	}
	if !strings.Contains(d.Staged, "staged.txt") {
		t.Fatalf("staged diff: %q", d.Staged)
	}
	if !strings.Contains(d.Unstaged, "committed.txt") || !strings.Contains(d.Unstaged, "+two") || strings.Contains(d.Unstaged, "staged.txt") {
		t.Fatalf("unstaged diff: %q", d.Unstaged)
	}
	if len(d.Untracked) != 2 || d.Untracked[1] != "untracked.txt" || !strings.Contains(d.UntrackedDiff, "new file") || !strings.Contains(d.UntrackedDiff, "untracked-empty.txt") {
		t.Fatalf("untracked: %+v %q", d.Untracked, d.UntrackedDiff)
	}

	stat, err := DiffTask(meta.ID, "stat")
	if err != nil || !strings.Contains(stat.Committed, "1 file changed") || !strings.Contains(stat.Staged, "staged.txt") {
		t.Fatalf("stat: %+v err=%v", stat, err)
	}
	names, err := DiffTask(meta.ID, "name-only")
	if err != nil || !strings.Contains(names.Committed, "committed.txt") || strings.Contains(names.Committed, "@@") {
		t.Fatalf("name-only: %+v err=%v", names, err)
	}
	if _, err := DiffTask(meta.ID, "bogus"); err == nil {
		t.Fatal("unknown mode accepted")
	}

	plain := TaskMeta{ID: "plain-task", CLI: "claude", Engine: "claude", Workdir: repo, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, plain, "no worktree")
	if _, err := DiffTask(plain.ID, "full"); err == nil || !strings.Contains(err.Error(), "没有 Argo 工作树") {
		t.Fatalf("no worktree: %v", err)
	}
}
