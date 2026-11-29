package discover

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// mkdirs creates directories under base.
func mkdirs(t *testing.T, base string, rels ...string) {
	t.Helper()
	for _, r := range rels {
		if err := os.MkdirAll(filepath.Join(base, r), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeRepo makes dir look like a checkout with a .git directory on branch.
func fakeRepo(t *testing.T, dir, branch string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, ".git", "HEAD"), "ref: refs/heads/"+branch+"\n")
	mkdirs(t, dir, ".git/objects", ".git/refs/heads")
}

// fakeWorktree makes wt a linked worktree of mainDir (a .git file pointing at
// mainDir/.git/worktrees/<name>, relative like `git worktree add` with
// relative paths would write it).
func fakeWorktree(t *testing.T, mainDir, wt, branch string) {
	t.Helper()
	name := filepath.Base(wt)
	gd := filepath.Join(mainDir, ".git", "worktrees", name)
	writeFile(t, filepath.Join(gd, "HEAD"), "ref: refs/heads/"+branch+"\n")
	rel, err := filepath.Rel(wt, gd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+rel+"\n")
}

func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// buildReposLayout mirrors ~/workspaces/<ws>: repos/<repo>/main,
// repos/<repo>/worktrees/<task>, a flat repos/main/<svc> layer, plus traps.
func buildReposLayout(t *testing.T, home string) string {
	ws := filepath.Join(home, "workspaces", "ws")
	writeFile(t, filepath.Join(ws, "AGENTS.md"), "x")
	mkdirs(t, ws, "memory/daily_memory")
	fakeRepo(t, filepath.Join(ws, ".claude", "worktrees", "hidden"), "x") // hidden: skipped
	fakeRepo(t, filepath.Join(ws, "workspace", "outside-repos"), "x")     // outside repos/: not scanned

	r := filepath.Join(ws, "repos")
	fakeRepo(t, filepath.Join(r, "alpha", "main"), "master")
	fakeWorktree(t, filepath.Join(r, "alpha", "main"), filepath.Join(r, "alpha", "worktrees", "feat-a"), "feat-a")
	fakeWorktree(t, filepath.Join(r, "alpha", "main"), filepath.Join(r, "alpha", "worktrees", "feat-b"), "feat/b")
	fakeRepo(t, filepath.Join(r, "beta", "main"), "main")
	fakeWorktree(t, filepath.Join(r, "beta", "main"), filepath.Join(r, "beta", "worktrees", "feat-a"), "feat-a")
	mkdirs(t, r, "beta/worktrees/stale-empty") // not a checkout

	// Flat layer: repos/main is a plain directory holding service checkouts.
	writeFile(t, filepath.Join(r, "main", "BLADE_ROOT"), "")
	fakeRepo(t, filepath.Join(r, "main", "svc1"), "master")
	fakeRepo(t, filepath.Join(r, "main", "svc1", "nested"), "x") // below a checkout: not found
	fakeRepo(t, filepath.Join(r, "main", "svc2"), "dev")
	mkdirs(t, r, "main/build64_release/obj")
	fakeRepo(t, filepath.Join(r, "main", "node_modules", "pkg"), "x") // skipped
	fakeRepo(t, filepath.Join(r, "main", ".blade_tools", "bpt"), "x") // hidden: skipped

	fakeRepo(t, filepath.Join(r, "gamma"), "trunk")                    // checkout directly under repos/
	fakeRepo(t, filepath.Join(r, "deep", "a", "b", "c"), "x")          // depth 4: found
	fakeRepo(t, filepath.Join(r, "deeper", "a", "b", "c", "d"), "x")   // depth 5: not found
	writeFile(t, filepath.Join(r, "broken", ".git"), "not a gitdir\n") // bad .git file
	writeFile(t, filepath.Join(r, "dangling", ".git"), "gitdir: /nonexistent/x\n")

	// Bare repository: not a checkout.
	writeFile(t, filepath.Join(r, "bare.git", "HEAD"), "ref: refs/heads/main\n")
	mkdirs(t, r, "bare.git/objects", "bare.git/refs/heads")

	// Symlinks are never followed: a cycle and a link to a real checkout.
	if err := os.Symlink("..", filepath.Join(r, "loop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(r, "alpha", "main"), filepath.Join(r, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(r, filepath.Join(r, "main", "back")); err != nil {
		t.Fatal(err)
	}
	return ws
}

func TestGitInfoFakeRepos(t *testing.T) {
	home := realTemp(t)
	ws := buildReposLayout(t, home)
	r := filepath.Join(ws, "repos")
	detached := filepath.Join(r, "det")
	writeFile(t, filepath.Join(detached, ".git", "HEAD"), "0123456789abcdef0123456789abcdef01234567\n")

	paths := []string{
		filepath.Join(r, "alpha/main"),
		filepath.Join(r, "alpha/worktrees/feat-b"),
		detached,
		filepath.Join(r, "bare.git"),
		filepath.Join(r, "broken"),
		ws,
	}
	got := GitInfo(paths)
	want := map[string]GitHead{
		filepath.Join(r, "alpha/main"):             {Branch: "master"},
		filepath.Join(r, "alpha/worktrees/feat-b"): {Branch: "feat/b"},
		detached: {Detached: true, Commit: "01234567"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v want %+v", got, want)
	}
}

// gitCmd runs git with an isolated config.
func gitCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func needGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

// TestRealGit uses real `git init` / `git worktree add` output, so the .git
// file format and HEAD layout come from git itself.
func TestRealGit(t *testing.T) {
	needGit(t)
	home := realTemp(t)
	ws := filepath.Join(home, "ws")
	main := filepath.Join(ws, "repos", "svc", "main")
	mkdirs(t, main, ".")
	gitCmd(t, main, "init", "-q")
	writeFile(t, filepath.Join(main, "a.txt"), "1\n")
	gitCmd(t, main, "add", "a.txt")
	gitCmd(t, main, "commit", "-qm", "init")
	wt := filepath.Join(ws, "repos", "svc", "worktrees", "task-x")
	gitCmd(t, main, "worktree", "add", "-q", "-b", "task-x", wt)
	det := filepath.Join(ws, "repos", "svc", "worktrees", "det")
	gitCmd(t, main, "worktree", "add", "-q", "--detach", det)
	bare := filepath.Join(ws, "repos", "mirror.git")
	gitCmd(t, ws, "clone", "-q", "--bare", main, bare)

	info := GitInfo([]string{main, wt, det, bare})
	if info[main].Branch != "main" || info[wt].Branch != "task-x" || !info[det].Detached || len(info[det].Commit) != 8 {
		t.Fatalf("info %+v", info)
	}
	if _, ok := info[bare]; ok {
		t.Fatal("bare repo reported as checkout")
	}

}

func TestParseRoots(t *testing.T) {
	allowed := []string{"/w/repos/a/main", "/w/repos/b/main", "/w", "/w/a,b", "/w/a", "/w/b", "/w/end", "/w/end ", "/w/repos/a/main/"}
	cases := []struct {
		param []string
		want  []string
		ok    bool
	}{
		{nil, allowed, true},
		{[]string{"/w/repos/a/main"}, []string{"/w/repos/a/main"}, true},
		{[]string{"/w/repos/a/main/"}, []string{"/w/repos/a/main/"}, true},
		{[]string{"/w/repos/b/main/", "/w//repos/a/main"}, []string{"/w/repos/b/main", "/w/repos/a/main/"}, true},
		{[]string{"/w", "/w/"}, []string{"/w"}, true},
		{[]string{"/w/a,b"}, []string{"/w/a,b"}, true},
		{[]string{"/w/b", "/w/a,b", "/w/a", "/w/b"}, []string{"/w/b", "/w/a,b", "/w/a"}, true},
		{[]string{"/w/end ", "/w/end"}, []string{"/w/end ", "/w/end"}, true},
		{[]string{"/w/repos/a"}, nil, false},
		{[]string{"/w/repos/a/main/.."}, nil, false}, // cleans to /w/repos/a
		{[]string{"/w/repos/a/main/sub"}, nil, false},
		{[]string{"w/repos/a/main"}, nil, false},
		{[]string{"/w/repos/a/main", ""}, nil, false},
		{[]string{""}, nil, false},
		{[]string{","}, nil, false},
		{[]string{"/w/repos/a/main", "/etc"}, nil, false},
		{[]string{"/w/repos/a/main,/w/repos/b/main"}, nil, false},
	}
	for _, c := range cases {
		got, err := ParseRoots(c.param, allowed)
		if c.ok {
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Errorf("ParseRoots(%q) = %v, %v; want %v", c.param, got, err, c.want)
			}
			continue
		}
		if err == nil || !errors.Is(err, ErrNotAllowed) {
			t.Errorf("ParseRoots(%q) = %v, %v; want ErrNotAllowed", c.param, got, err)
		}
	}
	// The default returned slice must not alias allowed.
	got, _ := ParseRoots(nil, allowed)
	got[0] = "x"
	if allowed[0] == "x" {
		t.Fatal("ParseRoots aliases allowed")
	}
}
