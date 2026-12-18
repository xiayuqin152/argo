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
