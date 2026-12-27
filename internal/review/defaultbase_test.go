package review

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/gitx"
)

func writeTaskMeta(t *testing.T, m providers.TaskMeta) {
	t.Helper()
	dir, err := providers.TasksDir()
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(m)
	write(t, filepath.Join(dir, m.ID, "meta.json"), string(b))
}

// FT71-01: the default base of a review is, for a checkout Argo created for a
// task, the ref the task started from (its commit when the ref is gone);
// otherwise origin/HEAD, main, master as before. A base the user gives wins.
func TestDefaultBaseOfATaskWorktree(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	run(t, e.repo, "branch", "master") // the old default would pick it
	run(t, e.repo, "branch", "integrate/next")
	start := run(t, e.repo, "rev-parse", "HEAD")
	wt := filepath.Join(filepath.Dir(e.repo), "wt-task")
	run(t, e.repo, "worktree", "add", "-q", "-b", "fix/x", wt, "integrate/next")
	link := filepath.Join(filepath.Dir(e.repo), "wt-link")
	os.Symlink(wt, link)
	other := filepath.Join(filepath.Dir(e.repo), "wt-plain")
	run(t, e.repo, "worktree", "add", "-q", "-b", "fix/plain", other)
	gone := time.Now()
	for _, m := range []providers.TaskMeta{
		{ID: "t-old", Created: time.Now().Add(time.Minute), Worktree: &providers.TaskWorktree{Repo: e.repo, Branch: "fix/x", Base: "main", BaseCommit: start, Path: wt, RemovedAt: &gone}},
		{ID: "t-1", Created: time.Now(), Worktree: &providers.TaskWorktree{Repo: e.repo, Branch: "fix/x", Base: "integrate/next", BaseCommit: start, Path: link}},
		{ID: "t-2", Created: time.Now(), Worktree: &providers.TaskWorktree{Repo: e.repo, Branch: "fix/plain", Base: "fix/plain", BaseCommit: start, Path: other}},
	} {
		writeTaskMeta(t, m)
	}
	check := func(what, repo, ref, source string) {
		t.Helper()
		b, err := DefaultBaseOf(ctx, repo)
		if err != nil || b.Ref != ref || b.Source != source {
			t.Fatalf("%s: %+v %v, want %s (%s)", what, b, err, ref, source)
		}
	}
	check("task worktree (recorded through a symlink; a newer but removed task ignored)", wt, "integrate/next", BaseTask)
	check("the task's base is the branch itself: the old order", other, "main", BaseMain)
	check("not a task worktree", e.repo, "main", BaseMain)
	run(t, e.repo, "branch", "-D", "integrate/next")
	check("the task's ref is gone: its commit", wt, start, BaseTaskCommit)
	// WF-10: the start commit Argo recorded on a branch comes after the
	// task's ref (that one follows the task's merges of it) and before the
	// task's recorded commit and the default branch.
	if err := gitx.SetBranchBase(e.repo, "fix/x", start); err != nil {
		t.Fatal(err)
	}
	if err := gitx.SetBranchBase(e.repo, "fix/plain", start); err != nil {
		t.Fatal(err)
	}
	check("the task's ref is gone, the branch has a record", wt, start, BaseBranch)
	check("no task ref, a branch record", other, start, BaseBranch)
	run(t, e.repo, "branch", "integrate/next", start)
	check("task ref and branch record", wt, "integrate/next", BaseTask)

	// Resolve takes it when no base is given and says where it came from; a
	// base the user gives wins.
	c, err := Resolve(ctx, wt, Spec{Kind: KindBranch})
	if err != nil || c.BaseRef != "integrate/next" || c.BaseSource != BaseTask || !c.TaskBase {
		t.Fatalf("resolve default: %v %+v", err, c)
	}
	if c, err = Resolve(ctx, wt, Spec{Kind: KindBranch, Base: "master"}); err != nil || c.BaseRef != "master" || c.BaseSource != "" {
		t.Fatalf("resolve given base: %v %+v", err, c)
	}
	// The page reads the same value for its placeholder and range line.
	var got DefaultBaseInfo
	if code := e.do(t, "GET", "/api/review/default-base?"+q("ws", e.ws.ID, "repo", e.repo), nil, &got); code != http.StatusOK || got.Ref != "main" || got.Label != "main（默认分支）" {
		t.Fatalf("default-base %d %+v", code, got)
	}
}

func TestDefaultBaseLabels(t *testing.T) {
	for _, tc := range []struct {
		b    DefaultBaseInfo
		want string
	}{
		{DefaultBaseInfo{Ref: "integrate/argo-next", Source: BaseTask}, "integrate/argo-next（任务创建时的基准）"},
		{DefaultBaseInfo{Ref: "0123456789abcdef0123456789abcdef01234567", Source: BaseTaskCommit, TaskBase: "integrate/argo-next"}, "01234567（任务创建时的基准 integrate/argo-next 已不存在）"},
		{DefaultBaseInfo{Ref: "0123456789abcdef0123456789abcdef01234567", Source: BaseBranch}, "任务基线 01234567（创建分支时记录的提交）"},
		{DefaultBaseInfo{Ref: "origin/main", Source: BaseOrigin}, "origin/main（origin/HEAD）"},
		{DefaultBaseInfo{Ref: "master", Source: BaseMaster}, "master（默认分支）"},
	} {
		if got := tc.b.label(); got != tc.want {
			t.Errorf("%+v: %q, want %q", tc.b, got, tc.want)
		}
	}
}

func TestReviewBranchResolutionIgnoresSameNamedTag(t *testing.T) {
	base := isolate(t)
	ctx := context.Background()
	repo := newRepo(t, filepath.Join(base, "home/r"))
	oldMain := run(t, repo, "rev-parse", "HEAD")

	// Create a tag named "main" at the older commit, then advance branch "main".
	run(t, repo, "tag", "main", oldMain)
	write(t, filepath.Join(repo, "README.md"), "main moved on\n")
	run(t, repo, "add", "README.md")
	run(t, repo, "commit", "-q", "-m", "advance main")
	newMain := run(t, repo, "rev-parse", "HEAD")

	// Check out branch "v1" with a same-named tag "v1", proving symbolic-ref --short
	// outputs "heads/v1" while currentBranch returns "v1".
	run(t, repo, "checkout", "-q", "-b", "v1", newMain)
	write(t, filepath.Join(repo, "src/v1.go"), "package app\n\nfunc V1() {}\n")
	run(t, repo, "add", "src/v1.go")
	run(t, repo, "commit", "-q", "-m", "v1 commit")
	run(t, repo, "tag", "v1")
	if short := run(t, repo, "symbolic-ref", "-q", "--short", "HEAD"); short != "heads/v1" {
		t.Fatalf("precondition: symbolic-ref --short HEAD = %q, want heads/v1", short)
	}
	if got := currentBranch(ctx, repo); got != "v1" {
		t.Fatalf("currentBranch = %q, want v1", got)
	}

	// DefaultBaseOf falls back to main when no branch-base is recorded, and Resolve
	// must compare against refs/heads/main (newMain), not refs/tags/main (oldMain).
	c, err := Resolve(ctx, repo, Spec{Kind: KindBranch})
	if err != nil {
		t.Fatalf("Resolve(KindBranch) without branch base: %v", err)
	}
	if c.Branch != "v1" || c.BaseSource != BaseMain || c.BaseRef != "main" || c.Base != newMain {
		t.Fatalf("Resolve(KindBranch) = %+v, want Branch=v1 BaseSource=%s BaseRef=main Base=%s (not tag %s)", c, BaseMain, newMain, oldMain)
	}

	// Record branch.v1.argoBase and verify DefaultBaseOf + Resolve find it despite tag v1.
	if err := gitx.SetBranchBase(repo, "v1", newMain); err != nil {
		t.Fatal(err)
	}
	d, err := DefaultBaseOf(ctx, repo)
	if err != nil || d.Source != BaseBranch || d.Ref != newMain {
		t.Fatalf("DefaultBaseOf on branch v1 with tag v1 = %+v err=%v, want BaseBranch %s", d, err, newMain)
	}
	c, err = Resolve(ctx, repo, Spec{Kind: KindBranch})
	if err != nil {
		t.Fatalf("Resolve(KindBranch) with branch base: %v", err)
	}
	if c.Branch != "v1" || c.BaseSource != BaseBranch || c.Base != newMain || !c.TaskBase {
		t.Fatalf("Resolve(KindBranch) with branch base = %+v, want Branch=v1 BaseSource=%s Base=%s", c, BaseBranch, newMain)
	}

	// Slash branch with same-named tag.
	run(t, repo, "checkout", "-q", "-b", "release/v1")
	run(t, repo, "tag", "release/v1")
	if got := currentBranch(ctx, repo); got != "release/v1" {
		t.Fatalf("currentBranch(release/v1) = %q, want release/v1", got)
	}

	// Literal branch named "heads/v1" retains its full name.
	run(t, repo, "checkout", "-q", "-b", "heads/v1")
	if got := currentBranch(ctx, repo); got != "heads/v1" {
		t.Fatalf("currentBranch(heads/v1) = %q, want heads/v1", got)
	}

	// Detached HEAD and non-branch symbolic ref return "".
	run(t, repo, "checkout", "-q", "--detach", "HEAD")
	if got := currentBranch(ctx, repo); got != "" {
		t.Fatalf("currentBranch(detached) = %q, want empty", got)
	}
	run(t, repo, "symbolic-ref", "HEAD", "refs/tags/v1")
	if got := currentBranch(ctx, repo); got != "" {
		t.Fatalf("currentBranch(refs/tags/v1) = %q, want empty", got)
	}
}

// Regression for review-compare-explicit-base-and-mr-tag-shadow:
// explicit bare branch and remote-tracking refs in KindBranch and KindRefs must
// prefer refs/heads/ and refs/remotes/ over same-named tags (including
// non-commit blob tags), while preserving display labels, explicit refs/tags/,
// and tag-only names.
func TestResolveExplicitRefsIgnoreSameNamedTags(t *testing.T) {
	base := isolate(t)
	ctx := context.Background()
	repo := newRepo(t, filepath.Join(base, "home/explicit-tag"))
	c1 := run(t, repo, "rev-parse", "HEAD")

	// Tag "main" and "feat" at c1, then advance branch "main" to c2 and "feat" to c3.
	run(t, repo, "tag", "main", c1)
	write(t, filepath.Join(repo, "README.md"), "main at c2\n")
	run(t, repo, "add", "README.md")
	run(t, repo, "commit", "-q", "-m", "main c2")
	c2 := run(t, repo, "rev-parse", "HEAD")

	run(t, repo, "update-ref", "refs/remotes/origin/main", c2)
	run(t, repo, "tag", "origin/main", c1)

	run(t, repo, "branch", "release", c2)
	blob := run(t, repo, "rev-parse", "HEAD:README.md")
	run(t, repo, "tag", "release", blob)

	run(t, repo, "tag", "v1.0", c1)

	run(t, repo, "checkout", "-q", "-b", "feat", c2)
	write(t, filepath.Join(repo, "src/feat.go"), "package app\n\nfunc Feat() {}\n")
	run(t, repo, "add", "src/feat.go")
	run(t, repo, "commit", "-q", "-m", "feat c3")
	c3 := run(t, repo, "rev-parse", "HEAD")
	run(t, repo, "tag", "feat", c1)

	// 1. KindBranch with explicit bare Base="main" must agree with default KindBranch (c2, not tag c1).
	c, err := Resolve(ctx, repo, Spec{Kind: KindBranch, Base: "main"})
	if err != nil {
		t.Fatalf("Resolve(KindBranch, Base=main): %v", err)
	}
	if c.Base != c2 || c.BaseRef != "main" {
		t.Fatalf("Resolve(KindBranch, Base=main) = %+v, want Base=%s BaseRef=main (tag=%s)", c, c2, c1)
	}

	// 2. KindBranch with non-commit blob tag shadowing branch "release".
	c, err = Resolve(ctx, repo, Spec{Kind: KindBranch, Base: "release"})
	if err != nil || c.Base != c2 || c.BaseRef != "release" {
		t.Fatalf("Resolve(KindBranch, Base=release) = %+v err=%v, want Base=%s BaseRef=release", c, err, c2)
	}

	// 3. KindBranch with explicit bare remote ref "origin/main".
	c, err = Resolve(ctx, repo, Spec{Kind: KindBranch, Base: "origin/main"})
	if err != nil || c.Base != c2 || c.BaseRef != "origin/main" {
		t.Fatalf("Resolve(KindBranch, Base=origin/main) = %+v err=%v, want Base=%s", c, err, c2)
	}

	// 4. KindRefs with bare branch names for both Base and Head shadowed by tags.
	c, err = Resolve(ctx, repo, Spec{Kind: KindRefs, Base: "main", Head: "feat", Mode: ModeDirect})
	if err != nil || c.Base != c2 || c.Head != c3 || c.BaseRef != "main" || c.HeadRef != "feat" {
		t.Fatalf("Resolve(KindRefs, main..feat) = %+v err=%v, want Base=%s Head=%s", c, err, c2, c3)
	}

	// 5. KindRefs with bare remote ref "origin/main" and Head="feat".
	c, err = Resolve(ctx, repo, Spec{Kind: KindRefs, Base: "origin/main", Head: "feat", Mode: ModeDirect})
	if err != nil || c.Base != c2 || c.Head != c3 {
		t.Fatalf("Resolve(KindRefs, origin/main..feat) = %+v err=%v, want Base=%s Head=%s", c, err, c2, c3)
	}

	// 6. Explicit refs/tags/main and tag-only v1.0 still resolve to tag commit c1.
	c, err = Resolve(ctx, repo, Spec{Kind: KindRefs, Base: "refs/tags/main", Head: "feat", Mode: ModeDirect})
	if err != nil || c.Base != c1 || c.Head != c3 {
		t.Fatalf("Resolve(KindRefs, refs/tags/main..feat) = %+v err=%v, want Base=%s Head=%s", c, err, c1, c3)
	}
	c, err = Resolve(ctx, repo, Spec{Kind: KindRefs, Base: "v1.0", Head: "feat", Mode: ModeDirect})
	if err != nil || c.Base != c1 || c.Head != c3 {
		t.Fatalf("Resolve(KindRefs, v1.0..feat) = %+v err=%v, want Base=%s Head=%s", c, err, c1, c3)
	}
}

// Regression test: Grep, fileLines, blobsOf, blobOf, createNote, and
// mrCheckCache.commitOf must resolve bare branch/remote refs via
// commitOfBranchOrRef so same-named tags cannot shadow branches, while
// preserving explicit refs/tags/<name>, tag-only names, and GrepResult.Ref.
func TestGrepViewedAndNotesIgnoreSameNamedTags(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	e := newTestEnv(t)
	run(t, e.repo, "checkout", "-q", "-b", "release")
	write(t, filepath.Join(e.repo, "a.txt"), "needle\nsecond\n")
	run(t, e.repo, "add", "a.txt")
	run(t, e.repo, "commit", "-q", "-m", "release v1")
	shaA := run(t, e.repo, "rev-parse", "HEAD")
	run(t, e.repo, "tag", "release", shaA)
	run(t, e.repo, "tag", "tagonly", shaA)

	write(t, filepath.Join(e.repo, "a.txt"), "branch-v2\nsecond\n")
	run(t, e.repo, "add", "a.txt")
	run(t, e.repo, "commit", "-q", "-m", "release v2")
	shaB := run(t, e.repo, "rev-parse", "HEAD")

	// Branch shadowed by a non-commit blob tag: bare commitOf fails with 400,
	// while commitOfBranchOrRef resolves refs/heads/blobtag.
	run(t, e.repo, "branch", "blobtag", shaB)
	blobID := run(t, e.repo, "rev-parse", "HEAD:a.txt")
	run(t, e.repo, "tag", "blobtag", blobID)

	// Switch working tree back to main so ref resolution is exercised directly.
	run(t, e.repo, "checkout", "-q", "main")

	// 1. Grep resolves branch tip (shaB) for bare "release" and "blobtag",
	// preserves caller Ref label, and keeps explicit refs/tags/release + tagonly.
	res, err := Grep(ctx, e.repo, "release", "needle")
	if err != nil {
		t.Fatalf("Grep(release, needle): %v", err)
	}
	if res.Ref != "release" || len(res.Matches) != 0 {
		t.Fatalf("Grep(release, needle) = %+v, want Ref=release and 0 matches", res)
	}
	res, err = Grep(ctx, e.repo, "release", "branch-v2")
	if err != nil {
		t.Fatalf("Grep(release, branch-v2): %v", err)
	}
	if res.Ref != "release" || len(res.Matches) != 1 || res.Matches[0].Path != "a.txt" || res.Matches[0].Line != 1 {
		t.Fatalf("Grep(release, branch-v2) = %+v, want 1 match on a.txt:1 with Ref=release", res)
	}
	res, err = Grep(ctx, e.repo, "blobtag", "branch-v2")
	if err != nil || res.Ref != "blobtag" || len(res.Matches) != 1 {
		t.Fatalf("Grep(blobtag, branch-v2) = %+v err=%v, want 1 match", res, err)
	}
	res, err = Grep(ctx, e.repo, "refs/tags/release", "needle")
	if err != nil || res.Ref != "refs/tags/release" || len(res.Matches) != 1 {
		t.Fatalf("Grep(refs/tags/release, needle) = %+v err=%v, want 1 match from tag", res, err)
	}
	res, err = Grep(ctx, e.repo, "tagonly", "needle")
	if err != nil || res.Ref != "tagonly" || len(res.Matches) != 1 {
		t.Fatalf("Grep(tagonly, needle) = %+v err=%v, want 1 match from tagonly", res, err)
	}

	// 2. Viewed endpoints (blobOf via POST, blobsOf via GET) resolve branch shaB.
	if code := e.do(t, "POST", "/api/review/viewed", map[string]any{
		"ws": e.ws.ID, "repo": e.repo, "ref": "release", "path": "a.txt", "viewed": true,
	}, nil); code != http.StatusOK {
		t.Fatalf("POST /api/review/viewed ref=release: %d", code)
	}
	var viewed struct{ Paths []string }
	if code := e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo, "ref", "release"), nil, &viewed); code != http.StatusOK {
		t.Fatalf("GET /api/review/viewed ref=release: %d", code)
	}
	if len(viewed.Paths) != 1 || viewed.Paths[0] != "a.txt" {
		t.Fatalf("viewed at ref=release = %+v, want [a.txt]", viewed.Paths)
	}
	viewed.Paths = nil
	if code := e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo, "ref", shaB), nil, &viewed); code != http.StatusOK {
		t.Fatalf("GET /api/review/viewed ref=shaB: %d", code)
	}
	if len(viewed.Paths) != 1 || viewed.Paths[0] != "a.txt" {
		t.Fatalf("viewed at shaB = %+v, want [a.txt] (POST must have hashed shaB, not tag shaA)", viewed.Paths)
	}
	viewed.Paths = nil
	if code := e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo, "ref", shaA), nil, &viewed); code != http.StatusOK {
		t.Fatalf("GET /api/review/viewed ref=shaA: %d", code)
	}
	if len(viewed.Paths) != 0 {
		t.Fatalf("viewed at tag shaA = %+v, want empty", viewed.Paths)
	}
	viewed.Paths = nil
	if code := e.do(t, "GET", "/api/review/viewed?"+q("ws", e.ws.ID, "repo", e.repo, "ref", "blobtag"), nil, &viewed); code != http.StatusOK {
		t.Fatalf("GET /api/review/viewed ref=blobtag: %d", code)
	}
	if len(viewed.Paths) != 1 || viewed.Paths[0] != "a.txt" {
		t.Fatalf("viewed at blobtag = %+v, want [a.txt]", viewed.Paths)
	}

	// 3. Notes (fileLines + createNote MR SHA pinning + mrCheckCache.commitOf).
	var symNote Note
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{
		"ws": e.ws.ID, "repo": e.repo, "ref": "release", "path": "a.txt",
		"startLine": 1, "endLine": 1, "body": "check branch v2", "expectedText": "branch-v2",
	}, &symNote); code != http.StatusCreated {
		t.Fatalf("POST /api/review/notes ref=release: %d", code)
	}
	if symNote.Anchor.Selected != "branch-v2" {
		t.Fatalf("symbolic note anchor = %q, want branch-v2", symNote.Anchor.Selected)
	}
	if code := e.do(t, "POST", "/api/review/notes", map[string]any{
		"ws": e.ws.ID, "repo": e.repo, "ref": "release", "path": "a.txt",
		"startLine": 1, "endLine": 1, "body": "stale tag text", "expectedText": "needle",
	}, nil); code == http.StatusCreated {
		t.Fatal("POST /api/review/notes accepted tag text 'needle' instead of branch text 'branch-v2'")
	}

	// MR note creation pins symbolic "release" to shaB (not tag shaA).
	mrNote, err := e.svc.createNote(ctx, e.ws, e.repo, NewNote{
		Path: "a.txt", Ref: "release", StartLine: 1, EndLine: 1,
		Body: "mr comment", MR: "https://example.test/org/repo/pull/42",
	}, AuthorUser, "")
	if err != nil {
		t.Fatalf("createNote with mr + ref=release: %v", err)
	}
	if mrNote.Ref != shaB || mrNote.Anchor.Selected != "branch-v2" {
		t.Fatalf("MR note pinned to ref=%s selected=%q, want shaB=%s selected=branch-v2 (tag shaA=%s)", mrNote.Ref, mrNote.Anchor.Selected, shaB, shaA)
	}

	// mrCheckCache.commitOf also resolves branch shaB over tag shaA.
	cache := &mrCheckCache{}
	gotSHA, err := cache.commitOf(ctx, e.repo, "release")
	if err != nil || gotSHA != shaB {
		t.Fatalf("mrCheckCache.commitOf(release) = (%s, %v), want %s", gotSHA, err, shaB)
	}
}
