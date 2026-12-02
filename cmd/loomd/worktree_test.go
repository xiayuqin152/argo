package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/workspace"
)

func cliGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func TestWorktreeSetupCLI(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("SHELL", "/bin/sh")
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	cliGit(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	cliGit(t, repo, "add", "README.md")
	cliGit(t, repo, "commit", "-qm", "base")
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("K=V\n"), 0644); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(base, "wt")
	cliGit(t, repo, "worktree", "add", "-q", "-b", "feat/cli", wt)

	var out bytes.Buffer
	if err := worktreeSetupSet([]string{repo, "--copy", ".env", "--init", "test -f .env && echo cli > cli.txt", "--timeout", "30", "--port-base", "32000"}, &out); err != nil {
		t.Fatalf("set: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := worktreeSetupShow([]string{repo, "--json"}, &out); err != nil {
		t.Fatalf("show: %v", err)
	}
	var view struct {
		Config struct {
			Init           string   `json:"init"`
			Copy           []string `json:"copy"`
			TimeoutSeconds int      `json:"timeoutSeconds"`
		} `json:"config"`
	}
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("show json: %v\n%s", err, out.String())
	}
	if view.Config.Init == "" || len(view.Config.Copy) != 1 || view.Config.TimeoutSeconds != 30 {
		t.Fatalf("show: %+v", view)
	}
	out.Reset()
	if err := worktreeSetupRun([]string{wt, "--json"}, &out); err != nil {
		t.Fatalf("run: %v\n%s", err, out.String())
	}
	if got, err := os.ReadFile(filepath.Join(wt, "cli.txt")); err != nil || !strings.Contains(string(got), "cli") {
		t.Fatalf("run result: %v %q", err, got)
	}

	// Non-JSON worktreeSetupShow on both primary repo and linked worktree.
	out.Reset()
	if err := worktreeSetupShow([]string{repo}, &out); err != nil {
		t.Fatalf("show text repo: %v", err)
	}
	if !strings.Contains(out.String(), "仓库：") || !strings.Contains(out.String(), "端口起点：32000") {
		t.Fatalf("unexpected text output for repo:\n%s", out.String())
	}
	out.Reset()
	if err := worktreeSetupShow([]string{wt}, &out); err != nil {
		t.Fatalf("show text worktree: %v", err)
	}
	text := out.String()
	if !strings.Contains(text, "工作树：") || !strings.Contains(text, "状态：succeeded") || !strings.Contains(text, "端口段：") {
		t.Fatalf("unexpected text output for worktree:\n%s", text)
	}
}

func TestWorktreePruneDryRunAndScanRootList(t *testing.T) {
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))

	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	cliGit(t, repo, "init", "-q", "-b", "main")
	cliGit(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	gone := filepath.Join(base, "gone-wt")
	cliGit(t, repo, "worktree", "add", "-q", "-b", "stale-branch", gone)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	proj, _, err := store.CreateProject("demo", repo)
	if err != nil {
		t.Fatal(err)
	}

	// Dry-run prune (no paths) uses ListPrunable and reports the 1 stale record.
	err = worktreePrune([]string{"--project", proj.ID})
	if err == nil || !strings.Contains(err.Error(), "1 个失效记录") {
		t.Fatalf("expected dry-run prune error reporting 1 stale record, got: %v", err)
	}

	// scan-root list works without constructing worktreeService.
	if err := worktreeScanRoot([]string{"list", "--project", proj.ID}); err != nil {
		t.Fatalf("scan-root list failed: %v", err)
	}
}
