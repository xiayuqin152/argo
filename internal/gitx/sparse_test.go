package gitx

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sparseRepo makes a repository with dirs a/, b/nested/, c/ and one
// top-level file, and returns its path.
func sparseRepo(t *testing.T) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), "repo")
	for _, d := range []string{"a", "b/nested", "c"} {
		if err := os.MkdirAll(filepath.Join(repo, d), 0755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"a/one.txt": "one\n", "b/two.txt": "two\n", "b/nested/three.txt": "three\n", "c/four.txt": "four\n", "top.txt": "top\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	sparseGit(t, repo, "init", "-q", "-b", "main")
	sparseGit(t, repo, "add", "-A")
	sparseGit(t, repo, "commit", "-qm", "init")
	return repo
}

func sparseGit(t *testing.T, dir string, args ...string) string {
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

// TestAddWorktreeSparse checks the one creation path both Argo entry points
// use: only the chosen directories (and cone mode's root and parent
// directories) are on disk, the index is complete, and neither status nor
// diff reports the files outside the set as deleted.
func TestAddWorktreeSparse(t *testing.T) {
	repo := sparseRepo(t)
	dest := filepath.Join(filepath.Dir(repo), "wt")
	if err := AddWorktree(context.Background(), repo, dest, []string{"-b", "feat", dest, "HEAD"}, []string{"a", "b/nested"}); err != nil {
		t.Fatal(err)
	}
	// Cone mode always keeps the repository root's files and the files of a
	// chosen directory's parents (b/), but not c/.
	for _, present := range []string{"a/one.txt", "b/nested/three.txt", "top.txt", "b/two.txt"} {
		if _, err := os.Stat(filepath.Join(dest, present)); err != nil {
			t.Errorf("%s missing from the partial checkout: %v", present, err)
		}
	}
	for _, absent := range []string{"c/four.txt"} {
		if _, err := os.Stat(filepath.Join(dest, absent)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s should not be checked out: %v", absent, err)
		}
	}
	dirs, err := SparseDirs(context.Background(), dest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(dirs, ",") != "a,b/nested" {
		t.Fatalf("sparse dirs: %v", dirs)
	}
	st, err := ReadWorkTreeStatus(context.Background(), dest, 10, 5)
	if err != nil {
		t.Fatal(err)
	}
	if st.Tracked != 0 || st.Untracked != 0 || st.Ignored != 0 {
		t.Fatalf("a fresh partial checkout reads as changed: %+v", st)
	}
	// The whole index is there: committing from the partial checkout works
	// and the files outside the set are untouched, not deletions.
	if out := sparseGit(t, dest, "status", "--porcelain"); out != "" {
		t.Fatalf("status is not clean:\n%s", out)
	}
	if out := sparseGit(t, dest, "diff", "HEAD", "--name-only"); out != "" {
		t.Fatalf("diff HEAD reports changes:\n%s", out)
	}
	if out := sparseGit(t, dest, "ls-files"); !strings.Contains(out, "top.txt") || !strings.Contains(out, "c/four.txt") {
		t.Fatalf("index lost files outside the set:\n%s", out)
	}
	// The set is per worktree: a second checkout (of an existing branch)
	// keeps its own, and neither leaks into the other.
	sparseGit(t, repo, "branch", "feat2", "HEAD")
	dest2 := filepath.Join(filepath.Dir(repo), "wt2")
	if err := AddWorktree(context.Background(), repo, dest2, []string{dest2, "feat2"}, []string{"c"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest2, "c", "four.txt")); err != nil {
		t.Fatalf("existing branch checkout missing c/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest2, "a", "one.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the second set leaked into the first worktree: %v", err)
	}
	dirs2, err := SparseDirs(context.Background(), dest2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(dirs2, ",") != "c" {
		t.Fatalf("second worktree dirs: %v", dirs2)
	}
	dirs, err = SparseDirs(context.Background(), dest)
	if err != nil || strings.Join(dirs, ",") != "a,b/nested" {
		t.Fatalf("the first worktree's set changed: %v %v", dirs, err)
	}
}

// TestAddWorktreeFullCheckout keeps the no-sparse path exactly as before.
func TestAddWorktreeFullCheckout(t *testing.T) {
	repo := sparseRepo(t)
	dest := filepath.Join(filepath.Dir(repo), "wt")
	if err := AddWorktree(context.Background(), repo, dest, []string{"-b", "feat", dest, "HEAD"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "top.txt")); err != nil {
		t.Fatalf("full checkout missing top.txt: %v", err)
	}
	dirs, err := SparseDirs(context.Background(), dest)
	if err != nil || len(dirs) != 0 {
		t.Fatalf("a full checkout reports sparse dirs %v (%v)", dirs, err)
	}
}

func TestValidateSparseDirsAcceptsAndNormalizes(t *testing.T) {
	repo := sparseRepo(t)
	got, err := ValidateSparseDirs(repo, []string{"a", " b/nested ", "./a", "a/", "missing/dir"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a,b/nested,missing/dir" {
		t.Fatalf("normalized: %v", got)
	}
}

func TestValidateSparseDirsRejects(t *testing.T) {
	repo := sparseRepo(t)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, "..", "outside")), 0755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(filepath.Dir(repo), "outside")
	if err := os.MkdirAll(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "gone"), filepath.Join(repo, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "a"), filepath.Join(repo, "inside-link")); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"":            "空",
		" ":           "空",
		"/etc":        "绝对路径",
		"a/../b":      "..",
		"..":          "..",
		".git":        ".git",
		"a/.git/hook": ".git",
		"a*":          "保留字符",
		"!x":          "保留字符",
		"a\nb":        "控制字符",
		"escape":      "仓库外",
		"escape/x":    "仓库外",
		"dangling":    "仓库外",
	}
	for input, want := range cases {
		_, err := ValidateSparseDirs(repo, []string{input})
		if err == nil {
			t.Errorf("%q accepted", input)
			continue
		}
		if !errors.Is(err, ErrSparseInvalid) || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v (want %q)", input, err, want)
		}
	}
	if _, err := ValidateSparseDirs(repo, []string{"."}); err == nil {
		t.Error("./ accepted")
	}
	// A link that stays inside the repository is a normal directory.
	got, err := ValidateSparseDirs(repo, []string{"inside-link"})
	if err != nil || len(got) != 1 || got[0] != "inside-link" {
		t.Fatalf("inside link: %v %v", got, err)
	}
}

// TestSparseDirsWithoutSparseFileReadsNoGit: a plain checkout answers from
// the filesystem, so listing hundreds of worktrees does not start git.
func TestSparseDirsWithoutSparseFileReadsNoGit(t *testing.T) {
	repo := sparseRepo(t)
	dirs, err := SparseDirs(context.Background(), repo)
	if err != nil || len(dirs) != 0 {
		t.Fatalf("dirs=%v err=%v", dirs, err)
	}
	// A directory inside the worktree (a workspace root may be a subfolder)
	// still finds the worktree's git directory.
	sub := filepath.Join(repo, "a")
	dirs, err = SparseDirs(context.Background(), sub)
	if err != nil || len(dirs) != 0 {
		t.Fatalf("subdir dirs=%v err=%v", dirs, err)
	}
}

func TestAddWorktreeReplacedInHook(t *testing.T) {
	for _, exit := range []string{"0", "1"} {
		t.Run(exit, func(t *testing.T) {
			repo := sparseRepo(t)
			dest := filepath.Join(filepath.Dir(repo), "wt")
			sparseGit(t, repo, "worktree", "add", "-q", "--detach", "../spare")
			hook := `#!/bin/sh
set -e
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE
cd ../repo
git worktree move ../wt ../created
git worktree move ../spare ../wt
exit ` + exit
			if err := os.WriteFile(filepath.Join(repo, ".git", "hooks", "post-checkout"), []byte(hook), 0700); err != nil {
				t.Fatal(err)
			}
			id, err := AddWorktreeID(t.Context(), repo, dest, []string{"-b", "feat", dest}, nil)
			if err == nil || id != "" {
				t.Fatalf("claimed replacement: id=%q err=%v", id, err)
			}
			if got := sparseGit(t, dest, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
				t.Fatalf("hook did not install the detached checkout: %s", got)
			}
		})
	}
}

func TestSparseDirsAfterDisableAndConfigPrecedence(t *testing.T) {
	t.Run("linked worktree disable returns nil without spawning git", func(t *testing.T) {
		repo := sparseRepo(t)
		dest := filepath.Join(filepath.Dir(repo), "wt")
		if err := AddWorktree(context.Background(), repo, dest, []string{"-b", "feat", dest, "HEAD"}, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		sparseGit(t, dest, "sparse-checkout", "disable")
		gitDir, _, err := worktreeGitDirs(dest)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(filepath.Join(gitDir, "info", "sparse-checkout"))
		if err != nil || fi.Size() == 0 {
			t.Fatalf("expected non-empty info/sparse-checkout to remain after disable: fi=%v err=%v", fi, err)
		}
		t.Setenv("PATH", "")
		dirs, err := SparseDirs(context.Background(), dest)
		if err != nil || len(dirs) != 0 {
			t.Fatalf("SparseDirs after disable with empty PATH = (%v, %v), want (nil, nil)", dirs, err)
		}
	})

	t.Run("main repo disable returns nil without spawning git", func(t *testing.T) {
		repo := sparseRepo(t)
		sparseGit(t, repo, "sparse-checkout", "set", "--cone", "--", "a")
		sparseGit(t, repo, "sparse-checkout", "disable")
		fi, err := os.Stat(filepath.Join(repo, ".git", "info", "sparse-checkout"))
		if err != nil || fi.Size() == 0 {
			t.Fatalf("expected non-empty info/sparse-checkout to remain after disable: fi=%v err=%v", fi, err)
		}
		t.Setenv("PATH", "")
		dirs, err := SparseDirs(context.Background(), repo)
		if err != nil || len(dirs) != 0 {
			t.Fatalf("SparseDirs on main repo after disable with empty PATH = (%v, %v), want (nil, nil)", dirs, err)
		}
	})

	t.Run("worktreeConfig inherits core.sparseCheckout from common config", func(t *testing.T) {
		repo := sparseRepo(t)
		dest := filepath.Join(filepath.Dir(repo), "wt")
		if err := AddWorktree(context.Background(), repo, dest, []string{"-b", "feat", dest, "HEAD"}, []string{"a"}); err != nil {
			t.Fatal(err)
		}
		sparseGit(t, repo, "config", "core.sparseCheckout", "true")
		sparseGit(t, repo, "config", "core.sparseCheckoutCone", "true")
		gitDir, _, err := worktreeGitDirs(dest)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "config.worktree"), []byte("[user]\n\tname = tester\n"), 0644); err != nil {
			t.Fatal(err)
		}
		dirs, err := SparseDirs(context.Background(), dest)
		if err != nil || strings.Join(dirs, ",") != "a" {
			t.Fatalf("SparseDirs with common sparseCheckout=true and unrelated config.worktree = (%v, %v), want [a]", dirs, err)
		}
	})

	t.Run("stale sparse-checkout file with unset core.sparseCheckout returns nil", func(t *testing.T) {
		repo := sparseRepo(t)
		infoDir := filepath.Join(repo, ".git", "info")
		if err := os.MkdirAll(infoDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(infoDir, "sparse-checkout"), []byte("/*\n!/*/\n/a/\n"), 0644); err != nil {
			t.Fatal(err)
		}
		dirs, err := SparseDirs(context.Background(), repo)
		if err != nil || len(dirs) != 0 {
			t.Fatalf("SparseDirs with unset core.sparseCheckout = (%v, %v), want (nil, nil)", dirs, err)
		}
	})

	t.Run("config parser handles comments quotes and bails on include or syntax error", func(t *testing.T) {
		var st sparseConfigState
		cfg := []byte("[CORE]\n\tsparseCheckout = \"FALSE\" # disabled\n[extensions]\n\tworktreeConfig = off ; nope\n")
		if !parseSparseConfig(cfg, &st) || !st.hasSparse || st.sparse || !st.hasWorktreeCfg || st.worktreeCfg {
			t.Fatalf("unexpected parse state: %+v", st)
		}
		for _, bail := range []string{
			"[include]\n\tpath = other\n[core]\n\tsparseCheckout = false\n",
			"[includeIf \"gitdir:/tmp/\"]\n\tpath = other\n[core]\n\tsparseCheckout = false\n",
			"[core]\n\tsparseCheckout = false \\\n",
			"[core\n\tsparseCheckout = false\n",
			"[core]\n\tsparseCheckout = maybe\n",
		} {
			var s sparseConfigState
			if parseSparseConfig([]byte(bail), &s) {
				t.Errorf("expected parseSparseConfig to bail out on %q", bail)
			}
		}
	})
}
