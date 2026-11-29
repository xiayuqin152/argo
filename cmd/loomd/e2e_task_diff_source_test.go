package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

// Only the diff CLI runs: no daemon, native CLI, terminal or review view.
func TestE2ETaskDiffReportSources(t *testing.T) {
	e := newE2E(t)
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	base := gitIn(t, repo, "rev-parse", "HEAD")
	wt := filepath.Join(e.base, "worktree")
	gitIn(t, repo, "worktree", "add", "-qb", "registered", wt)
	gitIn(t, wt, "commit", "--allow-empty", "-qm", "registered change")
	head := gitIn(t, wt, "rev-parse", "HEAD")
	gitIn(t, repo, "commit", "--allow-empty", "-qm", "evidence or delivery elsewhere")
	outside := gitIn(t, repo, "rev-parse", "HEAD")
	const id = "source-cli"
	m := providers.TaskMeta{ID: id, Workdir: wt, WriteRoot: wt, Status: providers.TaskDone, Created: time.Now(),
		Worktree: &providers.TaskWorktree{Repo: repo, Path: wt, Branch: "registered", Base: "main", BaseCommit: base}}
	dir := filepath.Join(e.state, "loom", "tasks", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ commit, status, text string }{
		{head, "match", "均在登记分支历史中"},
		{outside, "mismatch", "source mismatch"},
		{"deadbeef", "unknown", "来源未知"},
		{base, "match", "已在基线历史中"},
	} {
		m.Report = &providers.TaskReport{Commits: []string{tc.commit}, Summary: "evidence or delivery"}
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "meta.json")
		if err := os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
		out, code := e.loomdIn(nil, "task", "diff", id, "--stat")
		if code != 0 {
			t.Fatalf("CLI diff: %d %s", code, out)
		}
		for _, text := range []string{wt, repo, "登记工作树差量", tc.commit, tc.text, "交付覆盖未知", "argo review --repo"} {
			if !strings.Contains(out, text) {
				t.Fatalf("missing %q in CLI output: %s", text, out)
			}
		}
		out, code = e.loomdIn(nil, "task", "diff", id, "--json", "--name-only")
		var d providers.TaskDiff
		if code != 0 || json.Unmarshal([]byte(out), &d) != nil || d.Source.Status != tc.status || d.Source.Head != head || len(d.Commits) != 1 || d.Commits[0].Hash != head {
			t.Fatalf("JSON source and diff disagree: %d %s", code, out)
		}
		after, err := os.ReadFile(file)
		if err != nil || string(after) != string(data) {
			t.Fatalf("CLI diff rewrote metadata: %v", err)
		}
	}
}
