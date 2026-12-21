package gitx

import (
	"context"
	"errors"
	"fmt"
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
		{name: "symbolic ref", kept: "符号引用", change: func(repo string) {
			git(repo, "branch", "other")
			git(repo, "symbolic-ref", "refs/heads/t", "refs/heads/other")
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
			id, err := WorktreeID(repo)
			if err != nil {
				t.Fatal(err)
			}
			c.change(repo)
			kept, err := DeleteCreatedBranchFor(ctx, repo, "t", start, id)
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
	t.Run("replaced repo", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "r")
		os.MkdirAll(repo, 0700)
		git(repo, "init", "-q", "-b", "main")
		git(repo, "commit", "-q", "--allow-empty", "-m", "a")
		start := strings.TrimSpace(git(repo, "rev-parse", "HEAD"))
		git(repo, "branch", "t", start)
		id, err := WorktreeID(repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(repo, repo+".old"); err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(repo, 0700)
		git(repo, "init", "-q", "-b", "main")
		git(repo, "commit", "-q", "--allow-empty", "-m", "other")
		git(repo, "branch", "t", "HEAD")
		if kept, err := DeleteCreatedBranchFor(ctx, repo, "t", start, id); err == nil || kept != "" {
			t.Fatalf("accepted replaced repo: kept=%q err=%v", kept, err)
		}
		if _, err := Run(ctx, repo, nil, "rev-parse", "--verify", "--quiet", "refs/heads/t"); err != nil {
			t.Fatal("deleted replacement repo's branch")
		}
	})
}

// installGitCounter prepends a thin git wrapper to PATH that appends one line
// per invocation to a log file and execs the real git binary.
func installGitCounter(t *testing.T) func() []string {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	dir := t.TempDir()
	logPath := filepath.Join(dir, "git.log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> %q\nexec %q \"$@\"\n", logPath, realGit)
	wrapper := filepath.Join(dir, "git")
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() []string {
		raw, err := os.ReadFile(logPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return nil
		}
		return strings.Split(trimmed, "\n")
	}
}

func TestReadStatusLimitAndChangedFilesSingleSubprocess(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	repo := changedFilesRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "new.txt"), []byte("hi\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	calls := installGitCounter(t)
	ctx := context.Background()

	st, truncated, err := ReadStatusLimit(ctx, filepath.Join(repo, "sub"), 100)
	if err != nil || truncated {
		t.Fatalf("ReadStatusLimit: err=%v truncated=%v", err, truncated)
	}
	if len(st.Files) != 1 || !filepath.IsAbs(st.Files[0].Path) || st.Files[0].Path != filepath.Join(RealPath(repo), "sub", "new.txt") {
		t.Fatalf("unexpected files: %+v", st.Files)
	}
	if got := calls(); len(got) != 1 {
		t.Fatalf("ReadStatusLimit spawned %d git processes, want 1: %v", len(got), got)
	}

	files, truncated, err := ChangedFiles(ctx, repo)
	if err != nil || truncated {
		t.Fatalf("ChangedFiles: err=%v truncated=%v", err, truncated)
	}
	if len(files) != 1 || files[0] != "sub/new.txt" {
		t.Fatalf("ChangedFiles = %v", files)
	}
	if got := calls(); len(got) != 2 {
		t.Fatalf("ChangedFiles spawned %d additional git processes, want 1: %v", len(got)-1, got)
	}
}

func TestReadStatusLimitEdgeCases(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()

	// Non-git dir -> ErrNotWorkTree.
	if _, _, err := ReadStatusLimit(ctx, t.TempDir(), 10); !errors.Is(err, ErrNotWorkTree) {
		t.Fatalf("non-git dir: got %v, want ErrNotWorkTree", err)
	}

	// Bare repo -> ErrNotWorkTree.
	bare := filepath.Join(t.TempDir(), "bare.git")
	if _, err := Run(ctx, t.TempDir(), nil, "init", "-q", "--bare", bare); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadStatusLimit(ctx, bare, 10); !errors.Is(err, ErrNotWorkTree) {
		t.Fatalf("bare repo: got %v, want ErrNotWorkTree", err)
	}

	// Truncation with GIT_DIR/GIT_WORK_TREE set must still allow fallback TopLevel(ctx, dir).
	repo := changedFilesRepo(t)
	for i := 0; i < 6; i++ {
		if err := os.WriteFile(filepath.Join(repo, fmt.Sprintf("u%d.txt", i)), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("truncated fallback TopLevel survives cmdCancel", func(t *testing.T) {
		t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
		t.Setenv("GIT_WORK_TREE", repo)
		st, truncated, err := ReadStatusLimit(ctx, repo, 2)
		if err != nil {
			t.Fatalf("truncated with env override failed: %v", err)
		}
		if !truncated || len(st.Files) != 2 {
			t.Fatalf("truncated=%v len=%d, want true and 2", truncated, len(st.Files))
		}
		for _, f := range st.Files {
			if !filepath.IsAbs(f.Path) {
				t.Fatalf("expected absolute path, got %q", f.Path)
			}
		}
	})

	// Broken config -> real *Error, not ErrNotWorkTree.
	broken := changedFilesRepo(t)
	cfg := filepath.Join(broken, ".git", "config")
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("[core\n garbage")
	f.Close()
	if _, _, err := ReadStatusLimit(ctx, broken, 10); err == nil || errors.Is(err, ErrNotWorkTree) {
		t.Fatalf("broken repo: got %v, want real error", err)
	}

	// Missing git binary -> Error with Code() == "git_not_installed".
	t.Run("missing git", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		_, _, err := ReadStatusLimit(ctx, repo, 10)
		var ge *Error
		if !errors.As(err, &ge) || ge.Code() != "git_not_installed" {
			t.Fatalf("missing git: got %v (ge=%+v), want git_not_installed", err, ge)
		}
	})
}

func TestUnpushedFastProbe(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()

	// 1. No remotes: 0 git spawns.
	noRemote := changedFilesRepo(t)
	if has, decided := hasRemoteRefsFast(noRemote); has || !decided {
		t.Fatalf("no remotes: has=%v decided=%v, want false true", has, decided)
	}
	t.Run("no remotes spawns zero git", func(t *testing.T) {
		calls := installGitCounter(t)
		if _, ok := Unpushed(ctx, noRemote); ok {
			t.Fatal("expected ok=false with no remotes")
		}
		if got := calls(); len(got) != 0 {
			t.Fatalf("spawned git for no-remote repo: %v", got)
		}
	})

	// 2. Only a .lock file under refs/remotes is skipped.
	lockDir := filepath.Join(noRemote, ".git", "refs", "remotes", "origin")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lockFile := filepath.Join(lockDir, "main.lock")
	if err := os.WriteFile(lockFile, []byte(strings.Repeat("a", 40)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if has, decided := hasRemoteRefsFast(noRemote); has || !decided {
		t.Fatalf("lock only: has=%v decided=%v, want false true", has, decided)
	}
	os.Remove(lockFile)

	// 3. Dangling symref refs/remotes/origin/HEAD -> ambiguous fallback, Unpushed returns ok=false.
	symFile := filepath.Join(lockDir, "HEAD")
	if err := os.WriteFile(symFile, []byte("ref: refs/remotes/origin/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if has, decided := hasRemoteRefsFast(noRemote); has || decided {
		t.Fatalf("dangling symref: has=%v decided=%v, want false false", has, decided)
	}
	if _, ok := Unpushed(ctx, noRemote); ok {
		t.Fatal("dangling symref should report ok=false via fallback")
	}
	os.Remove(symFile)

	// 4. Symlink inside refs/remotes -> ambiguous fallback.
	symLink := filepath.Join(lockDir, "link")
	if err := os.Symlink("/nonexistent", symLink); err != nil {
		t.Fatal(err)
	}
	if has, decided := hasRemoteRefsFast(noRemote); has || decided {
		t.Fatalf("symlink ref: has=%v decided=%v, want false false", has, decided)
	}
	os.Remove(symLink)

	// 5. Reftable presence -> bypasses fast path.
	reftableDir := filepath.Join(noRemote, ".git", "reftable")
	if err := os.MkdirAll(reftableDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if has, decided := hasRemoteRefsFast(noRemote); has || decided {
		t.Fatalf("reftable: has=%v decided=%v, want false false", has, decided)
	}
	os.RemoveAll(reftableDir)

	// 6. Loose remote ref and packed-refs -> 1 git spawn (rev-list only).
	base := t.TempDir()
	repo := filepath.Join(base, "r")
	os.MkdirAll(repo, 0o700)
	runGit(t, repo, "init", "-q", "-b", "main")
	runGit(t, repo, "commit", "-q", "--allow-empty", "-m", "a")
	runGit(t, base, "clone", "-q", "--bare", repo, filepath.Join(base, "o.git"))
	runGit(t, repo, "remote", "add", "origin", filepath.Join(base, "o.git"))
	runGit(t, repo, "fetch", "-q", "origin")
	runGit(t, repo, "commit", "-q", "--allow-empty", "-m", "b")

	if has, decided := hasRemoteRefsFast(repo); !has || !decided {
		t.Fatalf("loose remote ref: has=%v decided=%v, want true true", has, decided)
	}
	t.Run("loose remote ref spawns only rev-list", func(t *testing.T) {
		calls := installGitCounter(t)
		n, ok := Unpushed(ctx, repo)
		if !ok || n != 1 {
			t.Fatalf("Unpushed = (%d, %v), want (1, true)", n, ok)
		}
		if got := calls(); len(got) != 1 || !strings.Contains(got[0], "rev-list") {
			t.Fatalf("expected 1 rev-list call, got %v", got)
		}
	})

	// Pack all refs so refs/remotes is empty and remote ref lives only in packed-refs.
	runGit(t, repo, "pack-refs", "--all")
	if has, decided := hasRemoteRefsFast(repo); !has || !decided {
		t.Fatalf("packed-refs remote ref: has=%v decided=%v, want true true", has, decided)
	}
	t.Run("packed-refs remote ref spawns only rev-list", func(t *testing.T) {
		calls := installGitCounter(t)
		n, ok := Unpushed(ctx, repo)
		if !ok || n != 1 {
			t.Fatalf("Unpushed packed = (%d, %v), want (1, true)", n, ok)
		}
		if got := calls(); len(got) != 1 || !strings.Contains(got[0], "rev-list") {
			t.Fatalf("expected 1 rev-list call, got %v", got)
		}
	})

	// Env override bypasses fast probe.
	t.Run("GIT_DIR bypasses fast probe", func(t *testing.T) {
		t.Setenv("GIT_DIR", filepath.Join(repo, ".git"))
		if has, decided := hasRemoteRefsFast(repo); has || decided {
			t.Fatalf("GIT_DIR set: has=%v decided=%v, want false false", has, decided)
		}
	})
}

func TestBranchBaseCacheAndInvalidation(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()

	repo := changedFilesRepo(t)
	sha1 := runGit(t, repo, "rev-parse", "HEAD")
	runGit(t, repo, "commit", "-q", "--allow-empty", "-m", "second")
	sha2 := runGit(t, repo, "rev-parse", "HEAD")
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", "-q", "-b", "feat/cache", wt)

	t.Run("cache hit for absent and present keys", func(t *testing.T) {
		calls := installGitCounter(t)
		if got := BranchBase(ctx, wt, "feat/cache"); got != "" {
			t.Fatalf("initial BranchBase = %q, want empty", got)
		}
		if got := BranchBase(ctx, wt, "feat/cache"); got != "" {
			t.Fatalf("cached absent BranchBase = %q, want empty", got)
		}
		if got := calls(); len(got) != 1 {
			t.Fatalf("absent key should hit cache on second call; calls=%v", got)
		}

		if err := SetBranchBase(repo, "feat/cache", sha1); err != nil {
			t.Fatal(err)
		}
		if got := BranchBase(ctx, wt, "feat/cache"); got != sha1 {
			t.Fatalf("after SetBranchBase = %q, want %q", got, sha1)
		}
		nBefore := len(calls())
		if got := BranchBase(ctx, wt, "feat/cache"); got != sha1 {
			t.Fatalf("cached present BranchBase = %q, want %q", got, sha1)
		}
		if got := calls(); len(got) != nBefore {
			t.Fatalf("present key should hit cache on second call; extra calls=%v", got[nBefore:])
		}
	})

	// External config update invalidates via stat stamp.
	runGit(t, repo, "config", "branch.feat/cache."+BranchBaseKey, sha2)
	if got := BranchBase(ctx, wt, "feat/cache"); got != sha2 {
		t.Fatalf("after external config update = %q, want %q", got, sha2)
	}

	// Env override bypasses cache and does not pollute it.
	t.Run("GIT_CONFIG_PARAMETERS bypasses cache", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_PARAMETERS", "'branch.feat/cache."+BranchBaseKey+"="+sha1+"'")
		if got := BranchBase(ctx, wt, "feat/cache"); got != sha1 {
			t.Fatalf("env override = %q, want %q", got, sha1)
		}
	})
	if got := BranchBase(ctx, wt, "feat/cache"); got != sha2 {
		t.Fatalf("after env override cleared = %q, want %q", got, sha2)
	}

	// Canceled context must never be cached.
	repo2 := changedFilesRepo(t)
	sha3 := runGit(t, repo2, "rev-parse", "HEAD")
	if err := SetBranchBase(repo2, "main", sha3); err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got := BranchBase(canceled, repo2, "main"); got != "" {
		t.Fatalf("canceled ctx returned %q", got)
	}
	if got := BranchBase(ctx, repo2, "main"); got != sha3 {
		t.Fatalf("canceled result was cached; got %q, want %q", got, sha3)
	}

	// Cache cap resets cleanly past branchBaseCacheMax.
	branchBaseCache.Lock()
	branchBaseCache.m = map[branchBaseKey]branchBaseEntry{}
	for i := 0; i < branchBaseCacheMax; i++ {
		branchBaseCache.m[branchBaseKey{gitDir: "/fake", common: "/fake", branch: fmt.Sprintf("b%d", i)}] = branchBaseEntry{}
	}
	branchBaseCache.Unlock()
	if got := BranchBase(ctx, repo2, "main"); got != sha3 {
		t.Fatalf("after cap fill = %q, want %q", got, sha3)
	}
	branchBaseCache.Lock()
	size := len(branchBaseCache.m)
	branchBaseCache.Unlock()
	if size != 1 {
		t.Fatalf("cache size after overflow reset = %d, want 1", size)
	}
}

func TestMergeTreeResolvesCommonWithoutRevParse(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	ctx := context.Background()
	ok, _, err := MergeTreeSupported(ctx)
	if err != nil || !ok {
		t.Skip("merge-tree unsupported")
	}

	repo := changedFilesRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	runGit(t, repo, "worktree", "add", "-q", "-b", "feat/mt", wt)
	if err := os.WriteFile(filepath.Join(wt, "committed.txt"), []byte("wt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, wt, "add", "-A")
	runGit(t, wt, "commit", "-qm", "wt")
	if err := os.WriteFile(filepath.Join(repo, "committed.txt"), []byte("main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-qm", "main")
	base := runGit(t, repo, "rev-parse", "main")
	head := runGit(t, repo, "rev-parse", "feat/mt")

	calls := installGitCounter(t)
	conflicts, err := MergeTree(ctx, wt, base, head)
	if err != nil {
		t.Fatalf("MergeTree: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0] != "committed.txt" {
		t.Fatalf("conflicts = %v, want [committed.txt]", conflicts)
	}
	if got := calls(); len(got) != 1 || !strings.Contains(got[0], "merge-tree") {
		t.Fatalf("expected 1 merge-tree call without rev-parse, got %v", got)
	}
}

func TestMergeTreePreservesTrailingSpaceInCommonDir(t *testing.T) {
	ctx := context.Background()
	supported, _, err := MergeTreeSupported(ctx)
	if err != nil || !supported {
		t.Skip("merge-tree unsupported")
	}

	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	gitDir := filepath.Join(base, "gitdir ")
	runTestGit(t, base, "init", "-q", "--separate-git-dir", gitDir, repo)
	runTestGit(t, repo, "commit", "-q", "--allow-empty", "-m", "initial")
	// Starting below the root makes MergeTree resolve the common directory through git.
	sub := filepath.Join(repo, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if conflicts, err := MergeTree(ctx, sub, "HEAD", "HEAD"); err != nil || len(conflicts) != 0 {
		t.Fatalf("MergeTree in subdirectory = (%v, %v), want a clean merge", conflicts, err)
	}
}
