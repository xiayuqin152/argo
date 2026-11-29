package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/gitx"
)

// sparseRepoWithDirs makes a repository with src/ and docs/ so a partial
// checkout has something to leave out.
func sparseRepoWithDirs(t *testing.T, base, name string) string {
	t.Helper()
	repo := filepath.Join(base, name)
	for _, d := range []string{"src", "docs"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "src", "main.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "readme.md"), []byte("# r\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "init", "-q", "-b", "main")
	gitTest(t, repo, "add", "-A")
	gitTest(t, repo, "commit", "-qm", "base")
	return repo
}

func sparseEnv(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("SHELL", "/bin/sh")
	if err := os.MkdirAll(filepath.Join(base, "home"), 0700); err != nil {
		t.Fatal(err)
	}
	return base
}

// TestAddRepoWorktreesSparse: the page's task path creates partial checkouts
// and reports the set it used; a repo without one stays full.
func TestAddRepoWorktreesSparse(t *testing.T) {
	base := sparseEnv(t)
	a := sparseRepoWithDirs(t, base, "repos/a")
	b := sparseRepoWithDirs(t, base, "repos/b")
	created, err := AddRepoWorktreesSparse([]string{a, b}, "feat/sparse", nil, [][]string{{"src"}, nil})
	if err != nil {
		t.Fatal(err)
	}
	if len(created) != 2 {
		t.Fatalf("created: %+v", created)
	}
	if strings.Join(created[0].Sparse, ",") != "src" || len(created[1].Sparse) != 0 {
		t.Fatalf("sparse sets: %+v / %+v", created[0].Sparse, created[1].Sparse)
	}
	if _, err := os.Stat(filepath.Join(created[0].Path, "src", "main.go")); err != nil {
		t.Fatalf("src missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(created[0].Path, "docs", "readme.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("docs should not be checked out: %v", err)
	}
	if _, err := os.Stat(filepath.Join(created[1].Path, "docs", "readme.md")); err != nil {
		t.Fatalf("the full checkout lost docs: %v", err)
	}
	st, err := gitx.ReadWorkTreeStatus(t.Context(), created[0].Path, 10, 5)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tracked+st.Untracked != 0 {
		t.Fatalf("the partial checkout reads as changed: %+v", st)
	}
}

// TestAddRepoWorktreesSparseRejectsBeforeCreating: every path is checked
// before the first worktree exists.
func TestAddRepoWorktreesSparseRejectsBeforeCreating(t *testing.T) {
	base := sparseEnv(t)
	a := sparseRepoWithDirs(t, base, "repos/a")
	b := sparseRepoWithDirs(t, base, "repos/b")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(b, "escape")); err != nil {
		t.Fatal(err)
	}
	for _, dirs := range [][]string{{"/abs"}, {"src/../docs"}, {"escape"}, {""}} {
		_, err := AddRepoWorktreesSparse([]string{a, b}, "feat/bad", nil, [][]string{{"src"}, dirs})
		if err == nil || !errors.Is(err, ErrInvalid) {
			t.Fatalf("%v: %v", dirs, err)
		}
		for _, repo := range []string{a, b} {
			if _, err := os.Stat(WorktreeDest(repo, "feat/bad")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("%v: a worktree was created anyway in %s", dirs, repo)
			}
			if _, err := gitRun(repo, "rev-parse", "--verify", "--quiet", "refs/heads/feat/bad"); err == nil {
				t.Fatalf("%v: the branch was created anyway in %s", dirs, repo)
			}
		}
	}
}

// TestAddRepoWorktreesSparseRollback: when a later repository fails, the
// partial checkout this call already made (all three git steps) is removed.
func TestAddRepoWorktreesSparseRollback(t *testing.T) {
	base := sparseEnv(t)
	a := sparseRepoWithDirs(t, base, "repos/a")
	b := sparseRepoWithDirs(t, base, "repos/b")
	hook(t, map[string]func(){"planned": func() { block(t, b) }})
	_, err := AddRepoWorktreesSparse([]string{a, b}, "t", nil, [][]string{{"src"}, nil})
	if err == nil || !strings.Contains(err.Error(), "已回滚") {
		t.Fatalf("err: %v", err)
	}
	if _, statErr := os.Stat(WorktreeDest(a, "t")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("a's partial worktree survived the rollback: %v", statErr)
	}
	if _, revErr := gitRun(a, "rev-parse", "--verify", "--quiet", "refs/heads/t"); revErr == nil {
		t.Fatal("a's branch survived the rollback")
	}
}
