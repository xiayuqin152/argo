package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseStatus(t *testing.T) {
	out := "# branch.oid abc\x00# branch.head feat/x\x00# branch.upstream origin/feat/x\x00# branch.ab +2 -1\x00" +
		"1 .M N... 100644 100644 100644 aaa bbb a b.go\x00" +
		"1 A. N... 000000 100644 100644 000 bbb new.go\x00" +
		"2 R. N... 100644 100644 100644 aaa bbb R100 to name.go\x00from.go\x00" +
		"u UU N... 100644 100644 100644 100644 aaa bbb ccc conflict.go\x00" +
		"? dir/untracked file.txt\x00" +
		"1 .D N... 100644 100644 000000 aaa aaa gone.go\x00"
	s := ParseStatus("/repo", []byte(out))
	if s.Branch != "feat/x" || s.Upstream != "origin/feat/x" || s.Ahead != 2 || s.Behind != 1 {
		t.Fatalf("branch: %+v", s)
	}
	want := []FileStatus{
		{"/repo/a b.go", "M", false},
		{"/repo/new.go", "A", true},
		{"/repo/to name.go", "R", true},
		{"/repo/conflict.go", "U", false},
		{"/repo/dir/untracked file.txt", "?", false},
		{"/repo/gone.go", "D", false},
	}
	if len(s.Files) != len(want) {
		t.Fatalf("files: %+v", s.Files)
	}
	for i := range want {
		if s.Files[i] != want[i] {
			t.Errorf("file %d: %+v, want %+v", i, s.Files[i], want[i])
		}
	}
	if d := ParseStatus("/r", []byte("# branch.head (detached)\x00")); d.Branch != "" {
		t.Fatalf("detached: %+v", d)
	}
}

func TestValidBranch(t *testing.T) {
	for _, b := range []string{"feat/login", "fix-1", "release/2026.10"} {
		if !ValidBranch(b) {
			t.Errorf("branch %q refused", b)
		}
	}
	for _, b := range []string{"", "-b", "--force", "a..b", "a b", "a~1", "HEAD@{1}", "@{-1}", "feat/", ".hidden", "x.lock"} {
		if ValidBranch(b) {
			t.Errorf("branch %q accepted", b)
		}
	}
}

func TestMergeTreeNeedsGit238(t *testing.T) {
	for v, want := range map[string]bool{
		"git version 2.37.9": false, "git version 2.38.0": true, "git version 2.39.5": true,
		"git version 3.0.0": true, "git version 1.99.0": false, "git version 2.45.2.windows.1": true, "": false,
	} {
		if got := mergeTreeOK(v); got != want {
			t.Errorf("%q: %v, want %v", v, got, want)
		}
	}
}

// WF-18: unpushed = commits of HEAD on no remote-tracking branch; a repository
// without remote refs has no answer.
func TestUnpushed(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base := t.TempDir()
	repo := filepath.Join(base, "r")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	os.MkdirAll(repo, 0700)
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "a")
	ctx := context.Background()
	if _, ok := Unpushed(ctx, repo); ok {
		t.Fatal("no remotes: want no answer")
	}
	git(base, "clone", "-q", "--bare", repo, filepath.Join(base, "o.git"))
	git(repo, "remote", "add", "origin", filepath.Join(base, "o.git"))
	git(repo, "fetch", "-q", "origin")
	git(repo, "checkout", "-q", "-b", "task")
	git(repo, "commit", "-q", "--allow-empty", "-m", "b")
	git(repo, "commit", "-q", "--allow-empty", "-m", "c")
	if n, ok := Unpushed(ctx, repo); !ok || n != 2 {
		t.Fatalf("never pushed branch: %d %v", n, ok)
	}
	git(repo, "push", "-q", "origin", "task")
	if n, ok := Unpushed(ctx, repo); !ok || n != 0 {
		t.Fatalf("after push: %d %v", n, ok)
	}
}

// WT-RB: a branch is deleted only as it was created, never one that moved or
// is checked out somewhere.
func TestDeleteCreatedBranch(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return string(out)
	}
	ctx := context.Background()
	cases := []struct {
		name, kept string
		change     func(repo string) // after the branch was "created" at start
	}{
		{name: "as created", change: func(string) {}},
		{name: "moved", kept: "已不在创建时的提交", change: func(repo string) {
			git(repo, "commit", "-q", "--allow-empty", "-m", "more")
			git(repo, "branch", "-f", "t", "HEAD")
		}},
		{name: "checked out elsewhere", kept: "正在别的工作树里检出", change: func(repo string) {
			git(repo, "worktree", "add", "-q", filepath.Join(filepath.Dir(repo), "wt"), "t")
		}},
		{name: "already gone", change: func(repo string) { git(repo, "branch", "-D", "t") }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := filepath.Join(t.TempDir(), "r")
			os.MkdirAll(repo, 0700)
			git(repo, "init", "-q", "-b", "main")
			git(repo, "commit", "-q", "--allow-empty", "-m", "a")
			start := strings.TrimSpace(git(repo, "rev-parse", "HEAD"))
			git(repo, "branch", "t", start)
			if err := SetBranchBase(repo, "t", start); err != nil {
				t.Fatal(err)
			}
			c.change(repo)
			kept, err := DeleteCreatedBranch(ctx, repo, "t", start)
			if err != nil || !strings.Contains(kept, c.kept) || (c.kept == "") != (kept == "") {
				t.Fatalf("kept %q err %v, want %q", kept, err, c.kept)
			}
			_, gone := Run(ctx, repo, nil, "rev-parse", "--verify", "--quiet", "refs/heads/t")
			if (gone != nil) != (c.kept == "") {
				t.Fatalf("branch present = %v, kept %q", gone == nil, kept)
			}
			if c.kept == "" && BranchBase(ctx, repo, "t") != "" {
				t.Fatal("the task base record outlived the branch")
			}
		})
	}
}
