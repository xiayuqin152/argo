package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/testisolate"
	"loom/internal/workspace"
)

func TestE2ETaskDiff(t *testing.T) {
	e := newE2E(t)
	bin := filepath.Join(e.base, "bin")
	installFakeClaude(t, bin)
	t.Parallel()
	for i, kv := range e.env {
		if strings.HasPrefix(kv, "PATH=") {
			e.env[i] = "PATH=" + testisolate.Path(bin)
		}
	}
	e.env = append(e.env, "LOOM_CLI_PATH="+bin)
	if err := os.WriteFile(filepath.Join(e.base, "config", "loom", "config.json"), []byte(`{"tasks":{"maxCPU":1,"maxMem":1},"profiles":[{"name":"CC","command":"claude","engine":"claude"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	out, code := e.loomdIn(nil, "task", "start", "--cli", "CC", "--autonomy", "full", "-w", repo, "--worktree", "feat/diff", "--base", "main", "实现功能")
	if code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	id := strings.TrimSpace(strings.SplitN(out, "\n", 2)[0])
	if out, code := e.loomdIn(nil, "task", "wait", id, "--timeout", "30"); code != 0 {
		t.Fatalf("wait: %d %s", code, out)
	}
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	wt := workspace.WorktreeDest(realRepo, "feat/diff")
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(wt, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("committed.txt", "one\n")
	gitIn(t, wt, "add", "committed.txt")
	gitIn(t, wt, "commit", "-qm", "task commit")
	write("staged.txt", "staged\n")
	gitIn(t, wt, "add", "staged.txt")
	write("committed.txt", "one\ntwo\n")
	write("untracked.txt", "untracked body\n")

	out, code = e.loomdIn(nil, "task", "diff", id, "--json")
	if code != 0 {
		t.Fatalf("diff: %d %s", code, out)
	}
	var d struct {
		Branch        string `json:"branch"`
		Base          string `json:"base"`
		Commits       []struct{ Hash, Subject string }
		Committed     string `json:"committed"`
		Staged        string `json:"staged"`
		Unstaged      string `json:"unstaged"`
		Untracked     []string
		UntrackedDiff string `json:"untracked_diff"`
	}
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatal(err)
	}
	if d.Branch != "feat/diff" || d.Base != "main" || len(d.Commits) != 1 || d.Commits[0].Subject != "task commit" {
		t.Fatalf("meta: %+v", d)
	}
	if !strings.Contains(d.Committed, "committed.txt") || !strings.Contains(d.Staged, "staged.txt") || !strings.Contains(d.Unstaged, "+two") {
		t.Fatalf("sections: committed=%q staged=%q unstaged=%q", d.Committed, d.Staged, d.Unstaged)
	}
	if len(d.Untracked) != 1 || d.Untracked[0] != "untracked.txt" || !strings.Contains(d.UntrackedDiff, "untracked body") {
		t.Fatalf("untracked: %+v %q", d.Untracked, d.UntrackedDiff)
	}

	out, code = e.loomdIn(nil, "task", "diff", id, "--stat")
	if code != 0 || !strings.Contains(out, "task commit") || !strings.Contains(out, "1 file changed") || !strings.Contains(out, "未跟踪文件") {
		t.Fatalf("stat: %d %s", code, out)
	}
	out, code = e.loomdIn(nil, "task", "diff", id, "--name-only")
	if code != 0 || !strings.Contains(out, "committed.txt") || strings.Contains(out, "@@") {
		t.Fatalf("name-only: %d %s", code, out)
	}
	if out, code := e.loomdIn(nil, "task", "diff", id, "--stat", "--name-only"); code == 0 {
		t.Fatalf("conflicting modes accepted: %s", out)
	}
}
