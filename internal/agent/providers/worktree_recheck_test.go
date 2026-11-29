package providers

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/worktreesetup"
)

// BG2-02: what changes in the checkout between the removal checks and the
// forced delete (during the archive) keeps it.
func TestRemoveTaskWorktreeRechecksAfterTheArchive(t *testing.T) {
	cases := []struct {
		name    string
		archive func(wt string) string // archive command, "" = none
		terms   func(wt string) func(string) ([]string, error)
		want    string // "" = removed
	}{
		{name: "archive commits", archive: func(string) string { return "git commit -q --allow-empty -m late" }, want: "新提交"},
		{name: "archive edits a tracked file", archive: func(string) string { return "echo more >> f.txt" }, want: "未提交改动"},
		{name: "archive writes its own file", archive: func(string) string { return "echo done > archived.txt" }},
		{name: "terminal already open", terms: func(string) func(string) ([]string, error) {
			return func(string) ([]string, error) { return []string{"bash"}, nil }
		}, want: "运行中的终端（bash）"},
		{name: "terminal opens during the removal", terms: func(string) func(string) ([]string, error) {
			calls := 0
			return func(string) ([]string, error) {
				if calls++; calls > 1 {
					return []string{"vim"}, nil
				}
				return nil, nil
			}
		}, want: "运行中的终端（vim）"},
		{name: "user writes a file, no archive", terms: func(wt string) func(string) ([]string, error) {
			return func(string) ([]string, error) {
				return nil, os.WriteFile(filepath.Join(wt, "notes.md"), []byte("x"), 0600)
			}
		}, want: "未提交改动"},
		{name: "terminals unreadable", terms: func(string) func(string) ([]string, error) {
			return func(string) ([]string, error) { return nil, errors.New("ptyd 没有回应") }
		}, want: "无法读取运行中的终端"},
		{name: "quiet", want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			taskTestEnvironment(t)
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("GIT_AUTHOR_NAME", "t")
			t.Setenv("GIT_AUTHOR_EMAIL", "t@x")
			t.Setenv("GIT_COMMITTER_NAME", "t")
			t.Setenv("GIT_COMMITTER_EMAIL", "t@x")
			repo := newGitRepo(t)
			plan, err := planTaskWorktree(repo, "feat/q", "HEAD", filepath.Join(t.TempDir(), "wt-root"))
			if err != nil {
				t.Fatal(err)
			}
			if err := createTaskWorktree(plan); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(plan.Path, "f.txt"), []byte("a\n"), 0600)
			gitFixture(t, plan.Path, "add", "f.txt")
			gitFixture(t, plan.Path, "commit", "-qm", "work")
			gitFixture(t, repo, "merge", "--no-ff", "-qm", "merge", plan.Branch)
			meta := TaskMeta{ID: "wt-q", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
			writeTaskFixture(t, meta, "do work")
			if c.archive != nil {
				if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Archive: c.archive(plan.Path)}); err != nil {
					t.Fatal(err)
				}
			}
			old := TerminalsIn
			TerminalsIn = nil
			if c.terms != nil {
				TerminalsIn = c.terms(plan.Path)
			}
			t.Cleanup(func() { TerminalsIn = old })
			_, err = RemoveTaskWorktree(meta.ID, RemoveOptions{})
			_, statErr := os.Stat(plan.Path)
			if c.want == "" {
				if err != nil || statErr == nil {
					t.Fatalf("quiet checkout not removed: %v (dir err %v)", err, statErr)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err %v, want %q", err, c.want)
			}
			if statErr != nil {
				t.Fatal("the checkout was deleted although it changed")
			}
			if got, _ := ReadTask(meta.ID); got.Worktree.RemovedAt != nil {
				t.Fatal("the task records a removal that did not happen")
			}
		})
	}
}
