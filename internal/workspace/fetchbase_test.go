package workspace

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// remoteClone is a clone of a bare origin whose default branch is trunk; the
// origin then gets a commit the clone has not seen.
func remoteClone(t *testing.T) (clone, origin, newer string) {
	t.Helper()
	seed := setupRepo(t)
	base := filepath.Dir(seed)
	gitTest(t, seed, "branch", "-m", "trunk")
	origin = filepath.Join(base, "origin.git")
	gitTest(t, base, "clone", "-q", "--bare", seed, origin)
	clone = filepath.Join(base, "clone")
	gitTest(t, base, "clone", "-q", origin, clone)
	gitTest(t, clone, "checkout", "-q", "-b", "local-work")
	// The origin moves on after the clone (someone else merged).
	gitTest(t, seed, "remote", "add", "origin", origin)
	if err := os.WriteFile(filepath.Join(seed, "later.txt"), []byte("y"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, seed, "add", "later.txt")
	gitTest(t, seed, "commit", "-qm", "later")
	gitTest(t, seed, "push", "-q", "origin", "trunk")
	return clone, origin, gitOut(t, seed, "rev-parse", "HEAD")
}

func TestFetchRemoteBaseFetchesOnlyTheDefaultBranch(t *testing.T) {
	clone, origin, newer := remoteClone(t)
	gitTest(t, filepath.Dir(origin), "--git-dir", origin, "branch", "other", "trunk")
	config, _ := os.ReadFile(filepath.Join(clone, ".git", "config"))
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-x")
	if err != nil {
		t.Fatal(err)
	}
	if rb.Base != "origin/trunk" || rb.Commit != newer || !rb.Fetched || rb.Existing || rb.NoRemote || rb.Local != "local-work" {
		t.Fatalf("remote base: %+v, want origin/trunk at %s", rb, newer)
	}
	if got := gitOut(t, clone, "rev-parse", "refs/remotes/origin/trunk"); got != newer {
		t.Fatalf("origin/trunk after fetch: %s", got)
	}
	if out := gitOut(t, clone, "for-each-ref", "refs/remotes/origin/other", "refs/tags"); out != "" {
		t.Fatalf("fetched more than the default branch: %q", out)
	}
	if after, _ := os.ReadFile(filepath.Join(clone, ".git", "config")); !bytes.Equal(config, after) {
		t.Fatalf("git config changed:\n%s\n---\n%s", config, after)
	}
	// The created task starts at the fetched commit, the local branch is untouched.
	created, err := AddRepoWorktrees([]string{clone}, "feat-x", []string{rb.Base})
	if err != nil || created[0].Commit != newer || created[0].Base != "origin/trunk" {
		t.Fatalf("created from the remote base: %+v %v", created, err)
	}
	if gitOut(t, clone, "rev-parse", "local-work") == newer {
		t.Fatal("the local branch moved")
	}
}

func TestFetchRemoteBaseAsksTheRemoteWithoutOriginHEAD(t *testing.T) {
	clone, _, newer := remoteClone(t)
	gitTest(t, clone, "remote", "set-head", "origin", "--delete")
	rb, err := FetchRemoteBase(context.Background(), clone, "")
	if err != nil || rb.Base != "origin/trunk" || rb.Commit != newer {
		t.Fatalf("without origin/HEAD: %+v %v", rb, err)
	}
}

func TestFetchRemoteBaseWithoutFetching(t *testing.T) {
	repo := setupRepo(t)
	rb, err := FetchRemoteBase(context.Background(), repo, "feat-x")
	if err != nil || !rb.NoRemote || rb.Fetched || rb.Base != "main" || rb.Local != "main" {
		t.Fatalf("no origin: %+v %v", rb, err)
	}
	// An existing task branch is checked out as it is: no remote is read,
	// even an unreachable one.
	clone, _, _ := remoteClone(t)
	gitTest(t, clone, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "gone.git"))
	gitTest(t, clone, "branch", "feat-y")
	rb, err = FetchRemoteBase(context.Background(), clone, "feat-y")
	if err != nil || !rb.Existing || rb.Fetched || rb.Base != "feat-y" {
		t.Fatalf("existing branch: %+v %v", rb, err)
	}
}

func TestFetchRemoteBaseFailureKeepsGitsMessage(t *testing.T) {
	clone, _, _ := remoteClone(t)
	gone := filepath.Join(t.TempDir(), "gone.git")
	gitTest(t, clone, "remote", "set-url", "origin", gone)
	_, err := FetchRemoteBase(context.Background(), clone, "feat-x")
	var fe *FetchError
	if !errors.As(err, &fe) || !errors.Is(err, ErrFetch) || fe.Local != "local-work" {
		t.Fatalf("unreachable origin: %v", err)
	}
	// origin/HEAD is known locally, so the fetch itself fails, with git's words.
	if !strings.Contains(fe.Msg, "git fetch origin trunk") || !strings.Contains(fe.Msg, gone) || !strings.Contains(fe.Msg, "does not appear to be a git repository") {
		t.Fatalf("message: %q", fe.Msg)
	}
}

// A remote that never answers is stopped at the deadline, including a helper
// child that keeps git's output pipes open (ssh, a credential helper).
func TestFetchRemoteBaseTimesOut(t *testing.T) {
	clone, _, _ := remoteClone(t)
	bin := t.TempDir()
	helper := "#!/bin/sh\necho 'connecting to hang' >&2\nsleep 30 &\nsleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "git-remote-hang"), []byte(helper), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	gitTest(t, clone, "remote", "set-url", "origin", "hang::x")
	old := FetchTimeout
	FetchTimeout = 500 * time.Millisecond
	defer func() { FetchTimeout = old }()
	start := time.Now()
	_, err := FetchRemoteBase(context.Background(), clone, "feat-x")
	took := time.Since(start)
	var fe *FetchError
	if !errors.As(err, &fe) || !strings.Contains(fe.Msg, "超过 1 秒没有完成，已停止") || !strings.Contains(fe.Msg, "connecting to hang") {
		t.Fatalf("hanging origin: %v", err)
	}
	if took < 500*time.Millisecond || took > 10*time.Second {
		t.Fatalf("took %v", took)
	}
}

// ffClone is a clone whose local default branch trunk is checked out and
// whose origin moved on after the clone. old is the clone's trunk before the
// fetch; newer is origin's trunk tip.
func ffClone(t *testing.T) (clone, origin, newer, old string) {
	t.Helper()
	seed := setupRepo(t)
	base := filepath.Dir(seed)
	gitTest(t, seed, "branch", "-m", "trunk")
	origin = filepath.Join(base, "origin.git")
	gitTest(t, base, "clone", "-q", "--bare", seed, origin)
	clone = filepath.Join(base, "clone")
	gitTest(t, base, "clone", "-q", origin, clone)
	gitTest(t, seed, "remote", "add", "origin", origin)
	if err := os.WriteFile(filepath.Join(seed, "later.txt"), []byte("y"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, seed, "add", "later.txt")
	gitTest(t, seed, "commit", "-qm", "later")
	gitTest(t, seed, "push", "-q", "origin", "trunk")
	return clone, origin, gitOut(t, seed, "rev-parse", "HEAD"), gitOut(t, clone, "rev-parse", "trunk")
}

func enableLocalMainFastForward(t *testing.T) {
	t.Helper()
	if err := SetLocalMainFastForward(true); err != nil {
		t.Fatal(err)
	}
}

// The switch is off by default: the fetch happens, the local branch stays.
func TestLocalMainFastForwardIsOffByDefault(t *testing.T) {
	clone, _, _, old := ffClone(t)
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	if !rb.Fetched || rb.FastForward != nil {
		t.Fatalf("off by default: %+v", rb)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
		t.Fatalf("the local branch moved with the switch off: %s", got)
	}
}

func TestLocalMainFastForwardMovesACleanMainCheckout(t *testing.T) {
	clone, _, newer, old := ffClone(t)
	enableLocalMainFastForward(t)
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || !ff.Updated || ff.Branch != "trunk" || ff.From != old || ff.To != newer {
		t.Fatalf("fast-forward: %+v", ff)
	}
	want := "本地 trunk 已快进到 origin/trunk（" + old[:8] + " → " + newer[:8] + "）"
	if ff.Text != want {
		t.Fatalf("text: %q, want %q", ff.Text, want)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != newer {
		t.Fatalf("local trunk: %s, want %s", got, newer)
	}
	if got := gitOut(t, clone, "rev-parse", "HEAD"); got != newer {
		t.Fatalf("the main checkout was not moved with its branch: %s", got)
	}
	if b, err := os.ReadFile(filepath.Join(clone, "later.txt")); err != nil || string(b) != "y" {
		t.Fatalf("working tree: %q %v", b, err)
	}
	// The next creation has nothing to do and says so.
	rb, err = FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	if ff := rb.FastForward; ff == nil || ff.Updated || !strings.Contains(ff.Text, "已是最新") {
		t.Fatalf("second fetch: %+v", ff)
	}
}

func TestLocalMainFastForwardSkipsLocalOnlyCommits(t *testing.T) {
	clone, _, _, _ := ffClone(t)
	// The clone is level with origin, then gets a commit of its own: the
	// branch is ahead, not diverged.
	gitTest(t, clone, "fetch", "-q", "origin", "trunk")
	gitTest(t, clone, "merge", "-q", "--ff-only", "origin/trunk")
	enableLocalMainFastForward(t)
	if err := os.WriteFile(filepath.Join(clone, "mine.txt"), []byte("m"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, clone, "add", "mine.txt")
	gitTest(t, clone, "commit", "-qm", "mine")
	mine := gitOut(t, clone, "rev-parse", "trunk")
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || ff.Updated || !strings.Contains(ff.Text, "本地 trunk 有 1 个未推送提交，未快进") {
		t.Fatalf("local-only commits: %+v", ff)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != mine {
		t.Fatalf("the local branch moved: %s", got)
	}
}

func TestLocalMainFastForwardSkipsADirtyMainCheckout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, clone string)
	}{
		{"tracked", func(t *testing.T, clone string) {
			if err := os.WriteFile(filepath.Join(clone, "tracked.txt"), []byte("changed"), 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{"untracked", func(t *testing.T, clone string) {
			if err := os.WriteFile(filepath.Join(clone, "scratch.txt"), []byte("s"), 0644); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clone, _, _, old := ffClone(t)
			enableLocalMainFastForward(t)
			tc.setup(t, clone)
			rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
			if err != nil {
				t.Fatal(err)
			}
			ff := rb.FastForward
			if ff == nil || ff.Updated || !strings.Contains(ff.Text, "主检出有 1 个未提交改动，未快进") {
				t.Fatalf("dirty main checkout: %+v", ff)
			}
			if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
				t.Fatalf("the local branch moved: %s", got)
			}
		})
	}
}

// ffIgnoredClone is a clone whose .gitignore covers *.local and node_modules/,
// and whose origin later force-added upstreamPath. old is the clone's trunk
// before that commit.
func ffIgnoredClone(t *testing.T, upstreamPath, body string) (clone, old string) {
	t.Helper()
	seed := setupRepo(t)
	base := filepath.Dir(seed)
	gitTest(t, seed, "branch", "-m", "trunk")
	if err := os.WriteFile(filepath.Join(seed, ".gitignore"), []byte("*.local\nnode_modules/\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, seed, "add", ".gitignore")
	gitTest(t, seed, "commit", "-qm", "ignore local files")
	origin := filepath.Join(base, "origin.git")
	gitTest(t, base, "clone", "-q", "--bare", seed, origin)
	clone = filepath.Join(base, "clone")
	gitTest(t, base, "clone", "-q", origin, clone)
	gitTest(t, seed, "remote", "add", "origin", origin)
	if dir := filepath.Dir(filepath.Join(seed, upstreamPath)); dir != seed {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(seed, upstreamPath), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, seed, "add", "-f", upstreamPath)
	gitTest(t, seed, "commit", "-qm", "upstream adds "+upstreamPath)
	gitTest(t, seed, "push", "-q", "origin", "trunk")
	return clone, gitOut(t, clone, "rev-parse", "trunk")
}

// git replaces ignored files without asking, so a fast-forward that would
// touch one must be refused instead: the file exists in the main checkout and
// belongs to the user.
func TestLocalMainFastForwardSkipsIgnoredFilesItWouldOverwrite(t *testing.T) {
	clone, old := ffIgnoredClone(t, "app.local", "UPSTREAM TRACKED\n")
	if err := os.WriteFile(filepath.Join(clone, "app.local"), []byte("USER LOCAL DATA\n"), 0600); err != nil {
		t.Fatal(err)
	}
	enableLocalMainFastForward(t)
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || ff.Updated || !strings.Contains(ff.Text, "1 个被忽略的本地文件会被这次快进覆盖（app.local），未快进") {
		t.Fatalf("ignored overwrite: %+v", ff)
	}
	if body, err := os.ReadFile(filepath.Join(clone, "app.local")); err != nil || string(body) != "USER LOCAL DATA\n" {
		t.Fatalf("the ignored local file changed: %q %v", body, err)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
		t.Fatalf("the local branch moved: %s", got)
	}
}

// An ignored tree the merge does not touch (node_modules) must not disable the
// fast-forward: the check is per changed path, not "the checkout has ignored
// files".
func TestLocalMainFastForwardIgnoresUnrelatedIgnoredFiles(t *testing.T) {
	clone, _ := ffIgnoredClone(t, "later.txt", "y")
	if err := os.MkdirAll(filepath.Join(clone, "node_modules", "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clone, "node_modules", "pkg", "index.js"), []byte("shared\n"), 0644); err != nil {
		t.Fatal(err)
	}
	enableLocalMainFastForward(t)
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	if ff := rb.FastForward; ff == nil || !ff.Updated {
		t.Fatalf("fast-forward refused for an unrelated ignored tree: %+v", ff)
	}
	if body, err := os.ReadFile(filepath.Join(clone, "node_modules", "pkg", "index.js")); err != nil || string(body) != "shared\n" {
		t.Fatalf("the ignored tree changed: %q %v", body, err)
	}
	if body, err := os.ReadFile(filepath.Join(clone, "later.txt")); err != nil || string(body) != "y" {
		t.Fatalf("the fast-forwarded file: %q %v", body, err)
	}
}

func TestLocalMainFastForwardSkipsAMismatchedBranch(t *testing.T) {
	clone, _, _, _ := ffClone(t)
	enableLocalMainFastForward(t)
	gitTest(t, clone, "checkout", "-q", "--detach")
	gitTest(t, clone, "branch", "-D", "trunk")
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || ff.Updated || !strings.Contains(ff.Text, "本地没有 trunk 分支，未快进") {
		t.Fatalf("missing local branch: %+v", ff)
	}
}

func TestLocalMainFastForwardSkipsAnOperationInProgress(t *testing.T) {
	clone, _, _, old := ffClone(t)
	enableLocalMainFastForward(t)
	dir := filepath.Join(clone, ".git", "rebase-merge")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "msgnum"), []byte("1"), 0644); err != nil {
		t.Fatal(err)
	}
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || ff.Updated || !strings.Contains(ff.Text, "主检出正在 rebase，未快进") {
		t.Fatalf("rebase in progress: %+v", ff)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
		t.Fatalf("the local branch moved: %s", got)
	}
}

// Not checked out in the main checkout: only the branch ref moves, no file
// changes and no checkout switches.
func TestLocalMainFastForwardMovesOnlyTheRefWithoutACheckout(t *testing.T) {
	clone, _, newer, old := ffClone(t)
	enableLocalMainFastForward(t)
	gitTest(t, clone, "checkout", "-q", "-b", "side")
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || !ff.Updated || ff.Branch != "trunk" {
		t.Fatalf("ref-only fast-forward: %+v", ff)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != newer {
		t.Fatalf("local trunk: %s, want %s", got, newer)
	}
	if got := gitOut(t, clone, "rev-parse", "HEAD"); got != old {
		t.Fatalf("the checkout switched away from side: %s", got)
	}
	if b, err := os.ReadFile(filepath.Join(clone, "tracked.txt")); err != nil || string(b) != "x" {
		t.Fatalf("the working tree changed: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(clone, "later.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the working tree got a file from the branch it is not on: %v", err)
	}
}

func TestLocalMainFastForwardSkipsABranchInAnotherWorktree(t *testing.T) {
	clone, _, _, old := ffClone(t)
	enableLocalMainFastForward(t)
	gitTest(t, clone, "checkout", "-q", "-b", "side")
	wt := filepath.Join(filepath.Dir(clone), "wt")
	gitTest(t, clone, "worktree", "add", "-q", wt, "trunk")
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || ff.Updated || !strings.Contains(ff.Text, "本地 trunk 检出在另一个 worktree，未快进") {
		t.Fatalf("branch held elsewhere: %+v", ff)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
		t.Fatalf("the local branch moved: %s", got)
	}
}

func TestLocalMainFastForwardSkipsLiveWriters(t *testing.T) {
	clone, _, _, old := ffClone(t)
	enableLocalMainFastForward(t)
	prev := WritersIn
	WritersIn = func(path string) ([]string, error) { return []string{"Agent (r1)"}, nil }
	t.Cleanup(func() { WritersIn = prev })
	rb, err := FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	ff := rb.FastForward
	if ff == nil || ff.Updated || !strings.Contains(ff.Text, "主检出里有活跃写入者（Agent (r1)），未快进") {
		t.Fatalf("live writer: %+v", ff)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
		t.Fatalf("the local branch moved: %s", got)
	}
	// An unreadable writer list is not "nobody is writing".
	WritersIn = func(path string) ([]string, error) { return nil, errors.New("ptyd unavailable") }
	rb, err = FetchRemoteBase(context.Background(), clone, "feat-ff")
	if err != nil {
		t.Fatal(err)
	}
	if ff := rb.FastForward; ff == nil || ff.Updated || !strings.Contains(ff.Text, "无法确认主检出没有活跃写入者，未快进") {
		t.Fatalf("unreadable writers: %+v", ff)
	}
}

// SyncLocalDefault is the CLI task worktree's fetch; it does nothing with the
// switch off, and a remote that cannot be read is a skip, not an error.
func TestSyncLocalDefaultFetchesOnlyWhenEnabled(t *testing.T) {
	clone, _, newer, _ := ffClone(t)
	// Off: no fetch, the remote-tracking ref stays where the clone left it.
	if ff := SyncLocalDefault(context.Background(), clone); ff != nil {
		t.Fatalf("switch off: %+v", ff)
	}
	if got := gitOut(t, clone, "rev-parse", "refs/remotes/origin/trunk"); got == newer {
		t.Fatal("fetched with the switch off")
	}
	enableLocalMainFastForward(t)
	ff := SyncLocalDefault(context.Background(), clone)
	if ff == nil || !ff.Updated || ff.To != newer {
		t.Fatalf("sync: %+v", ff)
	}
	if got := gitOut(t, clone, "rev-parse", "trunk"); got != newer {
		t.Fatalf("local trunk after sync: %s", got)
	}
	// An unreachable origin is a skip reason, never an error for the caller.
	gone := filepath.Join(t.TempDir(), "gone.git")
	gitTest(t, clone, "remote", "set-url", "origin", gone)
	ff = SyncLocalDefault(context.Background(), clone)
	if ff == nil || ff.Updated || !strings.Contains(ff.Text, "未快进") {
		t.Fatalf("unreachable origin: %+v", ff)
	}
}

func TestFetchRemoteBaseAndFastForwardIgnoreShadowingOriginRefs(t *testing.T) {
	t.Run("shadowing-tag", func(t *testing.T) {
		clone, _, newer, old := ffClone(t)
		gitTest(t, clone, "tag", "origin/trunk", old)
		enableLocalMainFastForward(t)

		rb, err := FetchRemoteBase(context.Background(), clone, "feat-shadow-tag")
		if err != nil {
			t.Fatal(err)
		}
		if rb.Base != "origin/trunk" || rb.Commit != newer {
			t.Fatalf("FetchRemoteBase with shadowing tag = %+v, want Commit=%s", rb, newer)
		}
		if rb.FastForward == nil || !rb.FastForward.Updated || rb.FastForward.To != newer {
			t.Fatalf("FastForward with shadowing tag = %+v, want Updated to %s", rb.FastForward, newer)
		}
		if got := gitOut(t, clone, "rev-parse", "refs/heads/trunk"); got != newer {
			t.Fatalf("local trunk = %s, want %s", got, newer)
		}

		created, err := AddRepoWorktrees([]string{clone}, "feat-shadow-tag", []string{rb.Base})
		if err != nil || len(created) != 1 {
			t.Fatalf("AddRepoWorktrees(%q): %+v, %v", rb.Base, created, err)
		}
		if created[0].Commit != newer {
			t.Fatalf("created Commit = %s, want %s", created[0].Commit, newer)
		}
		if head := gitOut(t, created[0].Path, "rev-parse", "HEAD"); head != newer {
			t.Fatalf("worktree HEAD = %s, want %s", head, newer)
		}
	})

	t.Run("shadowing-local-branch", func(t *testing.T) {
		clone, _, newer, old := ffClone(t)
		gitTest(t, clone, "branch", "origin/trunk", old)
		enableLocalMainFastForward(t)

		rb, err := FetchRemoteBase(context.Background(), clone, "feat-shadow-branch")
		if err != nil {
			t.Fatal(err)
		}
		if rb.Base != "origin/trunk" || rb.Commit != newer {
			t.Fatalf("FetchRemoteBase with shadowing branch = %+v, want Commit=%s", rb, newer)
		}
		if rb.FastForward == nil || !rb.FastForward.Updated || rb.FastForward.To != newer {
			t.Fatalf("FastForward with shadowing branch = %+v, want Updated to %s", rb.FastForward, newer)
		}
		if got := gitOut(t, clone, "rev-parse", "refs/heads/trunk"); got != newer {
			t.Fatalf("local trunk = %s, want %s", got, newer)
		}
	})
}

func TestLocalMainFastForwardAncestorIgnoredFilesAndValidatedOID(t *testing.T) {
	t.Run("ancestor-ignored-regular-file-deduped", func(t *testing.T) {
		seed := setupRepo(t)
		base := filepath.Dir(seed)
		gitTest(t, seed, "branch", "-m", "trunk")
		if err := os.WriteFile(filepath.Join(seed, ".gitignore"), []byte("out\n"), 0644); err != nil {
			t.Fatal(err)
		}
		gitTest(t, seed, "add", ".gitignore")
		gitTest(t, seed, "commit", "-qm", "ignore out")
		origin := filepath.Join(base, "origin.git")
		gitTest(t, base, "clone", "-q", "--bare", seed, origin)
		clone := filepath.Join(base, "clone")
		gitTest(t, base, "clone", "-q", origin, clone)
		old := gitOut(t, clone, "rev-parse", "trunk")
		gitTest(t, seed, "remote", "add", "origin", origin)
		if err := os.MkdirAll(filepath.Join(seed, "out"), 0755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			if err := os.WriteFile(filepath.Join(seed, "out", name), []byte("tracked\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		gitTest(t, seed, "add", "-f", "out/a.txt", "out/b.txt")
		gitTest(t, seed, "commit", "-qm", "upstream adds out dir")
		gitTest(t, seed, "push", "-q", "origin", "trunk")

		if err := os.WriteFile(filepath.Join(clone, "out"), []byte("SECRET LOCAL DATA\n"), 0600); err != nil {
			t.Fatal(err)
		}
		enableLocalMainFastForward(t)
		rb, err := FetchRemoteBase(context.Background(), clone, "feat-anc-file")
		if err != nil {
			t.Fatal(err)
		}
		ff := rb.FastForward
		if ff == nil || ff.Updated || !strings.Contains(ff.Text, "1 个被忽略的本地文件会被这次快进覆盖（out），未快进") {
			t.Fatalf("ancestor ignored file: %+v", ff)
		}
		if body, err := os.ReadFile(filepath.Join(clone, "out")); err != nil || string(body) != "SECRET LOCAL DATA\n" {
			t.Fatalf("ancestor ignored file was modified or deleted: %q %v", body, err)
		}
		if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
			t.Fatalf("local trunk moved: %s, want %s", got, old)
		}
	})

	t.Run("ancestor-ignored-symlink-to-dir", func(t *testing.T) {
		seed := setupRepo(t)
		base := filepath.Dir(seed)
		gitTest(t, seed, "branch", "-m", "trunk")
		if err := os.WriteFile(filepath.Join(seed, ".gitignore"), []byte("out\n"), 0644); err != nil {
			t.Fatal(err)
		}
		gitTest(t, seed, "add", ".gitignore")
		gitTest(t, seed, "commit", "-qm", "ignore out")
		origin := filepath.Join(base, "origin.git")
		gitTest(t, base, "clone", "-q", "--bare", seed, origin)
		clone := filepath.Join(base, "clone")
		gitTest(t, base, "clone", "-q", origin, clone)
		old := gitOut(t, clone, "rev-parse", "trunk")
		gitTest(t, seed, "remote", "add", "origin", origin)
		if err := os.MkdirAll(filepath.Join(seed, "out"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, "out", "x.txt"), []byte("tracked\n"), 0644); err != nil {
			t.Fatal(err)
		}
		gitTest(t, seed, "add", "-f", "out/x.txt")
		gitTest(t, seed, "commit", "-qm", "upstream adds out/x.txt")
		gitTest(t, seed, "push", "-q", "origin", "trunk")

		realDir := filepath.Join(base, "target-dir")
		if err := os.MkdirAll(realDir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realDir, filepath.Join(clone, "out")); err != nil {
			t.Fatal(err)
		}
		enableLocalMainFastForward(t)
		rb, err := FetchRemoteBase(context.Background(), clone, "feat-anc-sym")
		if err != nil {
			t.Fatal(err)
		}
		ff := rb.FastForward
		if ff == nil || ff.Updated || !strings.Contains(ff.Text, "1 个被忽略的本地文件会被这次快进覆盖（out），未快进") {
			t.Fatalf("ancestor ignored symlink: %+v", ff)
		}
		if target, err := os.Readlink(filepath.Join(clone, "out")); err != nil || target != realDir {
			t.Fatalf("ignored symlink was unlinked or modified: %q %v", target, err)
		}
		if got := gitOut(t, clone, "rev-parse", "trunk"); got != old {
			t.Fatalf("local trunk moved: %s, want %s", got, old)
		}
	})

	t.Run("real-ancestor-dir-with-unrelated-ignored-tree-still-fast-forwards", func(t *testing.T) {
		clone, _ := ffIgnoredClone(t, "sub/new.txt", "upstream\n")
		if err := os.MkdirAll(filepath.Join(clone, "sub", "node_modules", "pkg"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(clone, "sub", "node_modules", "pkg", "index.js"), []byte("keep-nm\n"), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(clone, "sub", "unrelated.local"), []byte("keep-local\n"), 0644); err != nil {
			t.Fatal(err)
		}
		enableLocalMainFastForward(t)
		rb, err := FetchRemoteBase(context.Background(), clone, "feat-sub-nm")
		if err != nil {
			t.Fatal(err)
		}
		if ff := rb.FastForward; ff == nil || !ff.Updated {
			t.Fatalf("real ancestor dir with unrelated ignored files falsely refused fast-forward: %+v", ff)
		}
		if body, err := os.ReadFile(filepath.Join(clone, "sub", "unrelated.local")); err != nil || string(body) != "keep-local\n" {
			t.Fatalf("unrelated ignored file altered: %q %v", body, err)
		}
		if body, err := os.ReadFile(filepath.Join(clone, "sub", "new.txt")); err != nil || string(body) != "upstream\n" {
			t.Fatalf("fast-forwarded file missing: %q %v", body, err)
		}
	})

	t.Run("tracked-file-replaced-by-directory-upstream-allowed", func(t *testing.T) {
		seed := setupRepo(t)
		base := filepath.Dir(seed)
		gitTest(t, seed, "branch", "-m", "trunk")
		if err := os.WriteFile(filepath.Join(seed, "out"), []byte("tracked-v1\n"), 0644); err != nil {
			t.Fatal(err)
		}
		gitTest(t, seed, "add", "out")
		gitTest(t, seed, "commit", "-qm", "add tracked file out")
		origin := filepath.Join(base, "origin.git")
		gitTest(t, base, "clone", "-q", "--bare", seed, origin)
		clone := filepath.Join(base, "clone")
		gitTest(t, base, "clone", "-q", origin, clone)
		gitTest(t, seed, "remote", "add", "origin", origin)
		gitTest(t, seed, "rm", "-q", "out")
		if err := os.MkdirAll(filepath.Join(seed, "out"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(seed, "out", "x.txt"), []byte("dir-v2\n"), 0644); err != nil {
			t.Fatal(err)
		}
		gitTest(t, seed, "add", "out/x.txt")
		gitTest(t, seed, "commit", "-qm", "replace tracked file out with dir")
		gitTest(t, seed, "push", "-q", "origin", "trunk")
		newer := gitOut(t, seed, "rev-parse", "HEAD")

		enableLocalMainFastForward(t)
		rb, err := FetchRemoteBase(context.Background(), clone, "feat-tracked-dir")
		if err != nil {
			t.Fatal(err)
		}
		if ff := rb.FastForward; ff == nil || !ff.Updated || ff.To != newer {
			t.Fatalf("tracked file -> dir replacement refused: %+v", ff)
		}
		if body, err := os.ReadFile(filepath.Join(clone, "out", "x.txt")); err != nil || string(body) != "dir-v2\n" {
			t.Fatalf("new dir file missing: %q %v", body, err)
		}
		// Verify merge ran against the validated commit OID rather than mutable remote ref.
		reflog := gitOut(t, clone, "log", "-g", "-n", "1", "--format=%gs", "refs/heads/trunk")
		if !strings.Contains(reflog, "merge "+newer+": Fast-forward") {
			t.Fatalf("reflog = %q, want merge %s: Fast-forward", reflog, newer)
		}
	})
}
