package index

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func gitIndex(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestListFilesSkipsFilesOutsideAPartialCheckout: a sparse worktree's index
// knows every tracked file, but only the checked-out ones can be read. The
// listing must not offer the others (they are not deleted, just not on disk).
func TestListFilesSkipsFilesOutsideAPartialCheckout(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	for _, f := range []string{"src/a.go", "other/b.go"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, f)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, f), []byte("package x\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitIndex(t, repo, "init", "-q", "-b", "main")
	gitIndex(t, repo, "add", "-A")
	gitIndex(t, repo, "commit", "-qm", "base")
	wt := filepath.Join(base, "wt")
	gitIndex(t, repo, "worktree", "add", "--no-checkout", "-q", "-b", "feat", wt)
	gitIndex(t, wt, "sparse-checkout", "set", "--cone", "--", "src")
	gitIndex(t, wt, "checkout")

	l, err := listFiles(context.Background(), wt, 100, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(l.paths, ",") != "src/a.go" {
		t.Fatalf("listing: %v", l.paths)
	}
	// A full checkout still lists both.
	full := filepath.Join(base, "full")
	gitIndex(t, repo, "worktree", "add", "-q", "-b", "full", full)
	l, err = listFiles(context.Background(), full, 100, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(l.paths, ",") != "other/b.go,src/a.go" {
		t.Fatalf("full listing: %v", l.paths)
	}
}
