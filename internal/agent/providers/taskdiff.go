package providers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"loom/internal/gitx"
)

// TaskDiff is one task worktree's changes against its base (v1.33). Committed
// and uncommitted changes are separate sections so a reviewer can tell which
// work is already on the branch and which is still in the checkout.
type TaskDiff struct {
	Task          string         `json:"task"`
	Repo          string         `json:"repo"`
	Branch        string         `json:"branch"`
	Base          string         `json:"base"`
	BaseCommit    string         `json:"base_commit"`
	Path          string         `json:"path"`
	Mode          string         `json:"mode"` // full, stat or name-only
	Source        TaskDiffSource `json:"source"`
	Commits       []TaskCommit   `json:"commits"`
	Committed     string         `json:"committed"`
	Staged        string         `json:"staged"`
	Unstaged      string         `json:"unstaged"`
	Untracked     []string       `json:"untracked"`
	UntrackedDiff string         `json:"untracked_diff,omitempty"`
}

type TaskCommit struct {
	Hash    string `json:"hash"`
	Subject string `json:"subject"`
	Author  string `json:"author"`
	At      string `json:"at"`
}

func diffArgs(mode string) ([]string, error) {
	switch mode {
	case "", "full":
		return nil, nil
	case "stat", "name-only":
		return []string{"--" + mode}, nil
	}
	return nil, fmt.Errorf("unknown diff mode %q (full, stat, name-only)", mode)
}

func gitText(dir string, args ...string) (string, error) {
	out, err := gitx.Run(context.Background(), dir, nil, args...)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// DiffTask reads the commits on the task branch after base and the committed,
// staged, unstaged and untracked changes of its checkout. It never writes.
func DiffTask(id, mode string) (TaskDiff, error) {
	if err := AuthorizeTaskObservationReadOnly(id); err != nil {
		return TaskDiff{}, err
	}
	t, err := ReadTaskReadOnly(id)
	if err != nil {
		return TaskDiff{}, err
	}
	w := t.Worktree
	if w == nil {
		return TaskDiff{}, errors.New("这个任务没有 Argo 工作树；只有 task start --worktree 或 --adopt-worktree 的任务有分支改动")
	}
	if w.RemovedAt != nil {
		return TaskDiff{}, fmt.Errorf("任务的工作树已经删除（%s）", w.RemovedAt.Format("2006-01-02 15:04:05"))
	}
	flags, err := diffArgs(mode)
	if err != nil {
		return TaskDiff{}, err
	}
	if info, err := os.Stat(w.Path); err != nil || !info.IsDir() {
		return TaskDiff{}, fmt.Errorf("任务的工作树不存在：%s", w.Path)
	}
	source := InspectTaskDiffSource(context.Background(), w, t.Report)
	if source.Error != "" {
		return TaskDiff{}, errors.New(source.Error)
	}
	baseCommit := source.BaseCommit
	d := TaskDiff{
		Task: t.ID, Repo: w.Repo, Branch: w.Branch, Base: w.Base, BaseCommit: baseCommit, Path: w.Path,
		Mode: firstNonEmpty(mode, "full"), Source: source, Commits: []TaskCommit{}, Untracked: []string{},
	}

	// Use the head inspected above for both the commit list and diff.
	branch := source.Head
	logArgs := []string{"log", "--format=%H%x00%s%x00%an%x00%aI", "--reverse", baseCommit + ".." + branch}
	if out, err := gitText(w.Repo, logArgs...); err == nil {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line == "" {
				continue
			}
			parts := strings.Split(line, "\x00")
			if len(parts) < 4 {
				continue
			}
			d.Commits = append(d.Commits, TaskCommit{Hash: parts[0], Subject: parts[1], Author: parts[2], At: parts[3]})
		}
	}

	committedArgs := append([]string{"diff"}, flags...)
	committedArgs = append(committedArgs, baseCommit+".."+branch)
	if d.Committed, err = gitText(w.Repo, committedArgs...); err != nil {
		return d, err
	}
	stagedArgs := append([]string{"diff", "--cached"}, flags...)
	if d.Staged, err = gitText(w.Path, stagedArgs...); err != nil {
		return d, err
	}
	unstagedArgs := append([]string{"diff"}, flags...)
	if d.Unstaged, err = gitText(w.Path, unstagedArgs...); err != nil {
		return d, err
	}
	out, err := gitText(w.Path, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return d, err
	}
	for _, path := range strings.Split(out, "\x00") {
		if path != "" {
			d.Untracked = append(d.Untracked, path)
		}
	}
	// Full mode shows untracked file content as additions. `git diff
	// --no-index` exits 1 when the files differ; that is the expected result.
	if d.Mode == "full" {
		d.UntrackedDiff, err = taskUntrackedDiff(w.Path, d.Untracked)
		if err != nil {
			return d, err
		}
	}
	return d, nil
}
