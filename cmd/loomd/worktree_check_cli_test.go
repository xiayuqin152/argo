package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/workspace"
)

// captureStdout runs fn while os.Stdout is redirected to a pipe and returns
// everything it wrote.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = stdout
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// featscan4 #5: `argo worktree check` predicts merge conflicts and same-file
// overlaps read-only. It exercises the full CLI -> worktrees.Service path.
func TestWorktreeCheckCLIPredictsConflictsAndOverlaps(t *testing.T) {
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(base, k))
	}
	git := func(dir string, args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", "-A")
	git(repo, "commit", "-qm", "base")

	wtA := filepath.Join(base, "a")
	wtB := filepath.Join(base, "b")
	git(repo, "worktree", "add", "-q", "-b", "feat/a", wtA)
	git(repo, "worktree", "add", "-q", "-b", "feat/b", wtB)
	// Both branches and main change shared.txt differently -> predicted
	// conflicts on both merges and a same-file overlap.
	if err := os.WriteFile(filepath.Join(wtA, "shared.txt"), []byte("from A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(wtA, "add", "-A")
	git(wtA, "commit", "-qm", "A changes shared")
	if err := os.WriteFile(filepath.Join(wtB, "shared.txt"), []byte("from B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(wtB, "add", "-A")
	git(wtB, "commit", "-qm", "B changes shared")
	if err := os.WriteFile(filepath.Join(repo, "shared.txt"), []byte("from main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", "-A")
	git(repo, "commit", "-qm", "main changes shared")
	// An uncommitted edit in both worktrees must surface as a same-file
	// overlap even though nothing was committed.
	for _, dir := range []string{wtA, wtB} {
		if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("wip\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	project, _, err := store.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}

	// A predicted conflict makes the command exit 1 (scripts must stop before
	// the real merge).
	err = worktreeCheck([]string{"--project", project.ID})
	if err == nil {
		t.Fatal("worktree check must fail when a merge is predicted to conflict")
	}
	msg := err.Error()
	if !strings.Contains(msg, "冲突") {
		t.Fatalf("error %q does not name a conflict", msg)
	}

	// --json still writes the complete structured answer to stdout first, then
	// reports the conflict as an error so the process exit code is 1: a merge
	// script gating on the status is protected in JSON mode too.
	var jsonErr error
	got := captureStdout(t, func() {
		jsonErr = worktreeCheck([]string{"--project", project.ID, "--json"})
	})
	if jsonErr == nil {
		t.Fatal("json mode must still signal the predicted conflict via exit status")
	}
	if !strings.Contains(jsonErr.Error(), "冲突") {
		t.Fatalf("json conflict error %q does not name a conflict", jsonErr.Error())
	}
	if !strings.Contains(got, `"clean": false`) || !strings.Contains(got, "shared.txt") {
		t.Fatalf("json output missing conflict details: %s", got)
	}
	if !strings.Contains(got, `"dirty.txt"`) {
		t.Fatalf("json output missing the uncommitted same-file overlap: %s", got)
	}

	// A real read failure (unknown project id) is an error in both modes, with
	// no partial stdout presented as success.
	if err := worktreeCheck([]string{"--project", "no-such-project"}); err == nil {
		t.Fatal("text mode must fail when the project cannot be read")
	}
	var failJSON string
	captureStdout(t, func() {
		if e := worktreeCheck([]string{"--project", "no-such-project", "--json"}); e == nil {
			t.Fatal("json mode must fail when the project cannot be read")
		} else {
			failJSON = e.Error()
		}
	})
	if failJSON == "" {
		t.Fatal("json read failure did not surface an error")
	}

	// An explicit base that does not resolve is a usage-level failure path
	// reported per row, not a command crash; --json still answers.
	got = captureStdout(t, func() {
		if err := worktreeCheck([]string{"--project", project.ID, "--base", "refs/heads/no-such-branch", "--json"}); err != nil {
			t.Fatalf("bad base json mode: %v", err)
		}
	})
	if !strings.Contains(got, "目标基准分支无法解析") {
		t.Fatalf("bad base not reported on the rows: %s", got)
	}
}

// TestWorktreeCheckCLICleanExitsZero: a worktree with no divergence reports a
// clean merge and a zero exit code.
func TestWorktreeCheckCLICleanExitsZero(t *testing.T) {
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(base, k))
	}
	repo := filepath.Join(base, "repo")
	cmd := exec.Command("git", "init", "-q", "-b", "main", repo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(repo, "base.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitc := func(args ...string) {
		c := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-C", repo}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitc("add", "-A")
	gitc("commit", "-qm", "base")
	wt := filepath.Join(base, "wt")
	gitc("worktree", "add", "-q", "-b", "feat/clean", wt)
	gitc2 := func(args ...string) {
		c := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-C", wt}, args...)...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitc2("commit", "-q", "--allow-empty", "-m", "no file change")

	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	project, _, err := store.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := worktreeCheck([]string{"--project", project.ID}); err != nil {
		t.Fatalf("clean precheck should exit zero: %v", err)
	}
	// JSON mode on a clean prediction also exits zero: only a real conflict
	// turns into a non-zero status.
	cleanJSON := captureStdout(t, func() {
		if err := worktreeCheck([]string{"--project", project.ID, "--json"}); err != nil {
			t.Fatalf("clean json precheck should exit zero: %v", err)
		}
	})
	if !strings.Contains(cleanJSON, `"clean": true`) {
		t.Fatalf("clean json output missing the clean row: %s", cleanJSON)
	}
}
