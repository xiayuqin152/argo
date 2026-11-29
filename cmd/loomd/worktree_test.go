package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

}
