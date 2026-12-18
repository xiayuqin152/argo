package gitx

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBaseDistancesReuseAndInvalidate(t *testing.T) {
	ctx, repo := context.Background(), t.TempDir()
	git := func(input string, args ...string) string {
		t.Helper()
		out, err := Run(ctx, repo, []byte(input), args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init", "-q", "-b", "main")
	tree := git("", "hash-object", "-w", "-t", "tree", "--stdin")
	object := func(parent string) string {
		return git("tree "+tree+"\n"+parent+"author Test <test@invalid> 1700000000 +0000\ncommitter Test <test@invalid> 1700000000 +0000\n\nfixture\n",
			"hash-object", "-w", "-t", "commit", "--stdin")
	}
	first := object("")
	next := object("parent " + first + "\n")
	const base = "refs/heads/main"
	git("", "update-ref", base, first)
	git("", "update-ref", "refs/heads/one", first)
	git("", "update-ref", "refs/heads/two", first)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, log := t.TempDir(), filepath.Join(repo, "calls")
	shim := `#!/bin/sh
if [ "${2-}" = rev-list ]; then
    printf '%s\n' rev-list >> "$ARGO_DIST_TEST_LOG"
    if [ "${ARGO_DIST_TEST_DENY-}" = 1 ]; then
        printf '%s\n' 'fatal: Permission denied' >&2
        exit 128
    fi
fi
exec "$ARGO_DIST_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("ARGO_DIST_TEST_GIT", realGit)
	t.Setenv("ARGO_DIST_TEST_LOG", log)
	check := func(batch *BaseDistances, branch string, want int, fail bool) {
		t.Helper()
		d, err := batch.Compare(ctx, repo, base, branch)
		if (err != nil) != fail || d.Behind != want || d.Ahead != 0 {
			t.Fatalf("%s: distance %+v, err %v, want behind=%d error=%v", branch, d, err, want, fail)
		}
	}
	calls := func(want int) {
		t.Helper()
		raw, err := os.ReadFile(log)
		if err != nil || strings.Count(string(raw), "\n") != want {
			t.Fatalf("rev-list calls = %q (%v), want %d", raw, err, want)
		}
	}
	var initial BaseDistances
	check(&initial, "one", 0, false)
	check(&initial, "two", 0, false)
	calls(1)
	stamp := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(repo, ".git", filepath.FromSlash(base)), stamp, stamp); err != nil {
		t.Fatal(err)
	}
	check(&BaseDistances{}, "one", 0, false)
	calls(1)
	git("", "update-ref", base, next)
	var changed BaseDistances
	check(&changed, "one", 1, false)
	check(&changed, "two", 1, false)
	calls(2)
	check(&changed, "missing", 0, true)
	check(&changed, "missing", 0, true)
	check(&BaseDistances{}, "missing", 0, true)
	calls(3)
	git("", "update-ref", "refs/heads/missing", first)
	check(&BaseDistances{}, "missing", 1, false)
	calls(4)
	t.Setenv("ARGO_DIST_TEST_DENY", "1")
	check(&BaseDistances{}, "denied", 0, true)
	t.Setenv("ARGO_DIST_TEST_DENY", "")
	check(&BaseDistances{}, "denied", 0, true)
	calls(6)
	git("", "update-ref", "refs/tags/refs/heads/denied", first)
	git("", "pack-refs", "--all")
	check(&BaseDistances{}, "denied", 1, false)
	calls(7)
}

func TestBaseDistanceInvalidatesWorktreeHeadSymrefsAndRevExpressions(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	mainRepo := filepath.Join(root, "repo")
	mustGit := func(dir string, args ...string) {
		t.Helper()
		if _, err := Run(ctx, dir, nil, args...); err != nil {
			t.Fatalf("git %v in %s: %v", args, dir, err)
		}
	}
	if err := os.MkdirAll(mainRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(mainRepo, "init", "-b", "main")
	mustGit(mainRepo, "config", "user.name", "Test")
	mustGit(mainRepo, "config", "user.email", "test@example.com")

	writeCommit := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(dir, "add", name)
		mustGit(dir, "commit", "-m", name)
	}

	writeCommit(mainRepo, "a.txt", "1\n")
	mustGit(mainRepo, "branch", "feature")
	mustGit(mainRepo, "update-ref", "refs/remotes/origin/main", "HEAD")
	mustGit(mainRepo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")

	// 1. Linked worktree with base="HEAD": moving the linked worktree's HEAD
	// while mainRepo's HEAD stays fixed must immediately invalidate BaseDistance.
	wt := filepath.Join(root, "wt")
	mustGit(mainRepo, "worktree", "add", "-b", "wt-base", wt, "main")
	d0, err := BaseDistance(ctx, wt, "HEAD", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if d0.Ahead != 0 || d0.Behind != 0 {
		t.Fatalf("initial wt HEAD distance = %+v, want 0/0", d0)
	}
	writeCommit(wt, "wt.txt", "wt\n")
	d1, err := BaseDistance(ctx, wt, "HEAD", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if d1.Behind != 1 || d1.Ahead != 0 {
		t.Fatalf("after wt commit distance = %+v, want Behind=1 Ahead=0", d1)
	}

	// 2. Symbolic ref base ("origin" -> refs/remotes/origin/HEAD -> refs/remotes/origin/main):
	// advancing refs/remotes/origin/main without touching refs/remotes/origin/HEAD must invalidate.
	dOrig0, err := BaseDistance(ctx, mainRepo, "origin", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dOrig0.Ahead != 0 || dOrig0.Behind != 0 {
		t.Fatalf("initial origin distance = %+v, want 0/0", dOrig0)
	}
	writeCommit(mainRepo, "b.txt", "2\n")
	mustGit(mainRepo, "update-ref", "refs/remotes/origin/main", "HEAD")
	dOrig1, err := BaseDistance(ctx, mainRepo, "origin", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dOrig1.Behind != 1 || dOrig1.Ahead != 0 {
		t.Fatalf("after origin/main advance distance = %+v, want Behind=1 Ahead=0", dOrig1)
	}

	// 3. Loose remote-tracking branch ("origin/main") must produce a non-empty
	// refStamp (tolerating ENOTDIR on refs/remotes/origin/main/HEAD), populate
	// distCache, and invalidate on update-ref.
	stamp0 := refStamp(mainRepo, "origin/main", "feature")
	if stamp0 == "" {
		t.Fatal("expected non-empty refStamp for origin/main with loose refs/remotes/origin/main")
	}
	dRemote0, err := BaseDistance(ctx, mainRepo, "origin/main", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dRemote0.Behind != 1 || dRemote0.Ahead != 0 {
		t.Fatalf("origin/main distance = %+v, want Behind=1 Ahead=0", dRemote0)
	}

	// 4. Revision expression ("main~1") must never serve stale cached counts.
	dRev0, err := BaseDistance(ctx, mainRepo, "main~1", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dRev0.Behind != 0 || dRev0.Ahead != 0 {
		t.Fatalf("main~1 distance = %+v, want 0/0", dRev0)
	}
	writeCommit(mainRepo, "c.txt", "3\n")
	dRev1, err := BaseDistance(ctx, mainRepo, "main~1", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if dRev1.Behind != 1 || dRev1.Ahead != 0 {
		t.Fatalf("after second main commit main~1 distance = %+v, want Behind=1 Ahead=0", dRev1)
	}
}

// Regression for gitx-basedist-same-named-tag-shadows-branch-base:
// BaseDistance must disambiguate bare branch and remote-tracking base names
// (refs/heads/<base> then refs/remotes/<base>) so a same-named Git tag never
// shadows the base branch or breaks rev-list on a non-commit tag.
func TestBaseDistanceDisambiguatesSameNamedTag(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	mustGit := func(args ...string) string {
		t.Helper()
		out, err := Run(ctx, repo, nil, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	mustGit("init", "-q", "-b", "main")
	mustGit("config", "user.name", "Test")
	mustGit("config", "user.email", "test@example.com")

	writeCommit := func(name, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit("add", name)
		mustGit("commit", "-q", "-m", name)
		return mustGit("rev-parse", "HEAD")
	}

	c1 := writeCommit("a.txt", "1\n")
	c2 := writeCommit("b.txt", "2\n")
	c3 := writeCommit("c.txt", "3\n")
	// Fork feat from c2 with one extra commit c4; against refs/heads/main (c3),
	// feat is Behind=1, Ahead=1. Against c1, feat is Behind=0, Ahead=2.
	mustGit("checkout", "-q", "-b", "feat", c2)
	writeCommit("d.txt", "4\n")
	mustGit("checkout", "-q", "main")

	// Shadow local branch "main" with a commit tag at c1.
	mustGit("tag", "main", c1)
	d, err := BaseDistance(ctx, repo, "main", "feat")
	if err != nil {
		t.Fatalf("BaseDistance(main, feat): %v", err)
	}
	if d.Behind != 1 || d.Ahead != 1 {
		t.Fatalf("BaseDistance(main, feat) = %+v, want Behind=1 Ahead=1 (shadowed by tag?)", d)
	}

	// Shadow local branch "rel" with a non-commit blob tag.
	mustGit("branch", "rel", c3)
	blob := mustGit("rev-parse", "HEAD:a.txt")
	mustGit("tag", "rel", blob)
	dBlob, err := BaseDistance(ctx, repo, "rel", "feat")
	if err != nil {
		t.Fatalf("BaseDistance(rel with blob tag, feat): %v", err)
	}
	if dBlob.Behind != 1 || dBlob.Ahead != 1 {
		t.Fatalf("BaseDistance(rel, feat) = %+v, want Behind=1 Ahead=1", dBlob)
	}

	// Shadow remote-tracking branch "origin/main" with refs/tags/origin/main at c1.
	mustGit("update-ref", "refs/remotes/origin/main", c3)
	mustGit("tag", "origin/main", c1)
	dRemote, err := BaseDistance(ctx, repo, "origin/main", "feat")
	if err != nil {
		t.Fatalf("BaseDistance(origin/main, feat): %v", err)
	}
	if dRemote.Behind != 1 || dRemote.Ahead != 1 {
		t.Fatalf("BaseDistance(origin/main, feat) = %+v, want Behind=1 Ahead=1", dRemote)
	}

	// Explicit full tag ref and tag-only name still resolve to the tag (c1).
	dExplicitTag, err := BaseDistance(ctx, repo, "refs/tags/main", "feat")
	if err != nil || dExplicitTag.Behind != 0 || dExplicitTag.Ahead != 2 {
		t.Fatalf("BaseDistance(refs/tags/main, feat) = %+v %v, want Behind=0 Ahead=2", dExplicitTag, err)
	}
	mustGit("tag", "v1.0", c1)
	dTagOnly, err := BaseDistance(ctx, repo, "v1.0", "feat")
	if err != nil || dTagOnly.Behind != 0 || dTagOnly.Ahead != 2 {
		t.Fatalf("BaseDistance(v1.0, feat) = %+v %v, want Behind=0 Ahead=2", dTagOnly, err)
	}

	// Advancing refs/heads/main must invalidate the cached distance cleanly.
	writeCommit("e.txt", "5\n")
	dAfter, err := BaseDistance(ctx, repo, "main", "feat")
	if err != nil || dAfter.Behind != 2 || dAfter.Ahead != 1 {
		t.Fatalf("after advancing main, BaseDistance(main, feat) = %+v %v, want Behind=2 Ahead=1", dAfter, err)
	}
}
