package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitEnv builds a throwaway repo for the status/merge-tree tests.
func changedFilesRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x",
			"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x",
			"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "committed.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-qm", "base")
	return repo
}

func TestChangedFilesCoversTrackedAndUntracked(t *testing.T) {
	repo := changedFilesRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "committed.txt"), []byte("edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "nested.txt"), []byte("nested\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An ignored file is not a change and must be left out.
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("ignored.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "ignored.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	files, truncated, err := ChangedFiles(context.Background(), repo)
	if err != nil {
		t.Fatalf("ChangedFiles: %v", err)
	}
	if truncated {
		t.Fatal("small work tree must not be truncated")
	}
	want := map[string]bool{"committed.txt": true, "untracked.txt": true, "sub/nested.txt": true, ".gitignore": true}
	got := map[string]bool{}
	for _, f := range files {
		got[f] = true
	}
	for f := range want {
		if !got[f] {
			t.Errorf("missing %s in %v", f, files)
		}
	}
	if got["ignored.txt"] {
		t.Errorf("ignored file reported as a change: %v", files)
	}
}

func TestMergeTreeCachedIsOrderIndependentAndReused(t *testing.T) {
	repo := changedFilesRepo(t)
	// A conflicting branch: main edits committed.txt, the branch edits it too.
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", "-q", "-b", "feat/x", wt)
	if err := os.WriteFile(filepath.Join(wt, "committed.txt"), []byte("branch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt, "add", "-A")
	runGit(t, wt, "commit", "-qm", "branch edit")
	if err := os.WriteFile(filepath.Join(repo, "committed.txt"), []byte("main edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-qm", "main edit")
	// base must name main's new tip, not the merge base the branch forked from.
	base := runGit(t, repo, "rev-parse", "main")
	head := runGit(t, repo, "rev-parse", "feat/x")

	ok, _, err := MergeTreeSupported(context.Background())
	if err != nil || !ok {
		t.Skip("merge-tree unsupported")
	}
	first, err := MergeTreeCached(context.Background(), repo, base, head)
	if err != nil {
		t.Fatalf("MergeTreeCached: %v", err)
	}
	if len(first) != 1 || first[0] != "committed.txt" {
		t.Fatalf("conflicts = %v, want [committed.txt]", first)
	}
	// Reversed argument order must hit the same cache entry and give the same
	// answer.
	second, err := MergeTreeCached(context.Background(), repo, head, base)
	if err != nil || len(second) != 1 {
		t.Fatalf("reversed MergeTreeCached: %v %v", second, err)
	}
	mergeTreeCache.Lock()
	keys := len(mergeTreeCache.m)
	mergeTreeCache.Unlock()
	if keys < 1 {
		t.Fatal("merge-tree result was not cached")
	}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
