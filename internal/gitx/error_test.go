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

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "init.defaultBranch=master"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func gitError(t *testing.T, err error) *Error {
	t.Helper()
	var ge *Error
	if !errors.As(err, &ge) {
		t.Fatalf("not a git error: %v", err)
	}
	return ge
}

// The four failures of audit item 5 get a code and a Chinese summary; the
// stderr stays the error text (the response's detail). The worktree cases run
// the installed git so its real wording is what is matched.
func TestErrorClassifiesTheCommonFailures(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	os.MkdirAll(repo, 0o755)
	mustGit(t, repo, "init", "-q")
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("a\n"), 0o644)
	mustGit(t, repo, "add", "-A")
	mustGit(t, repo, "commit", "-qm", "init")
	used := filepath.Join(base, "used")
	mustGit(t, repo, "worktree", "add", "-q", "-b", "feat", used)

	_, err := Run(context.Background(), repo, nil, "worktree", "add", filepath.Join(base, "second"), "feat")
	ge := gitError(t, err)
	if ge.Code() != "git_branch_in_use" || ge.Summary() != "分支 feat 已经在另一个工作树 "+used+" 里用着" || !strings.Contains(ge.Error(), "fatal:") {
		t.Fatalf("branch in use: %q %q %q", ge.Code(), ge.Summary(), ge.Error())
	}

	os.WriteFile(filepath.Join(used, "new.txt"), []byte("x\n"), 0o644)
	_, err = Run(context.Background(), repo, nil, "worktree", "remove", "--", used)
	ge = gitError(t, err)
	if ge.Code() != "git_worktree_dirty" || ge.Summary() != "工作树里有未提交的改动，没有删除" {
		t.Fatalf("dirty worktree: %q %q %q", ge.Code(), ge.Summary(), ge.Error())
	}

	dubious := &Error{Args: []string{"rev-parse"}, Err: errors.New("exit status 128"),
		Stderr: "fatal: detected dubious ownership in repository at '/srv/r'\nTo add an exception for this directory, call:\n\n\tgit config --global --add safe.directory /srv/r"}
	if dubious.Code() != "git_dubious_ownership" || dubious.Summary() != "Git 不信任这个仓库目录（属主不是当前用户），可执行 git config --global --add safe.directory /srv/r" {
		t.Fatalf("dubious: %q %q", dubious.Code(), dubious.Summary())
	}

	t.Setenv("PATH", t.TempDir())
	_, err = Run(context.Background(), repo, nil, "status")
	ge = gitError(t, err)
	if ge.Code() != "git_not_installed" || ge.Summary() != "远程上没找到 git，请先安装 git" {
		t.Fatalf("no git: %q %q %q", ge.Code(), ge.Summary(), ge.Error())
	}

	other := &Error{Args: []string{"diff"}, Err: errors.New("exit status 128"), Stderr: "fatal: bad object x"}
	if other.Code() != "" || other.Summary() != "git diff 执行失败" {
		t.Fatalf("other: %q %q", other.Code(), other.Summary())
	}
}

// BG143-01: a refused write of git may land in the private index, the git
// directory or the shared one of a linked worktree, not only where git ran.
func TestWritePathsNameEveryPlaceGitWrites(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "init", "-q")
	mustGit(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
	linked := filepath.Join(base, "linked")
	mustGit(t, repo, "worktree", "add", "-q", linked)
	for _, c := range []struct {
		dir  string
		env  []string
		want []string
	}{
		{filepath.Join(repo, "sub"), []string{"GIT_INDEX_FILE=/state/tmp/index-1", "LC_ALL=C"}, []string{"/state/tmp/index-1", filepath.Join(repo, ".git"), filepath.Join(repo, "sub")}},
		{linked, nil, []string{filepath.Join(repo, ".git", "worktrees", "linked"), filepath.Join(repo, ".git"), linked}},
		{"", []string{"GIT_INDEX_FILE=/i"}, []string{"/i"}},
	} {
		got := WritePaths(c.dir, c.env)
		for i := range got {
			got[i] = filepath.Clean(got[i])
		}
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s %v → %q, want %q", c.dir, c.env, got, c.want)
		}
	}
}
