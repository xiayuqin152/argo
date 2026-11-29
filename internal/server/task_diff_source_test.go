package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/providers"
)

func TestMemberDiffSourceIsPerRequestAndKeepsRegisteredScope(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	scopeRepoFixture(t, repo)
	base := git(t, repo, "rev-parse", "HEAD")
	wt := filepath.Join(t.TempDir(), "registered")
	git(t, repo, "worktree", "add", "-qb", "registered", wt)
	git(t, wt, "commit", "--allow-empty", "-qm", "registered change")
	head := git(t, wt, "rev-parse", "HEAD")
	native := filepath.Join(t.TempDir(), "native")
	git(t, repo, "worktree", "add", "-qb", "native", native, base)
	git(t, native, "commit", "--allow-empty", "-qm", "native delivery")
	delivery := git(t, native, "rev-parse", "HEAD")
	c := &taskCard{Workdir: wt, Worktree: &taskWorktreeView{Repo: repo, Path: wt, Branch: "registered", Base: "master", BaseCommit: base},
		Report: &providers.TaskReport{Summary: "delivery in " + native, Commits: []string{delivery}}}
	v := memberDetail{Task: c, checkout: wt}
	got := memberWithScopes(context.Background(), v)
	source := got.Task.Worktree.Source
	if source == nil || source.Status != "mismatch" || source.Head != head || source.ReportCommits[0].Hash != delivery {
		t.Fatalf("member source: %+v", source)
	}
	if got.Task.Worktree.Path != wt || got.Task.Worktree.Repo != repo || got.Task.Worktree.Branch != "registered" {
		t.Fatalf("report redirected registered scope: %+v", got.Task.Worktree)
	}
	if c.Worktree.Source != nil || got.Task == c || got.Task.Worktree == c.Worktree {
		t.Fatal("member source mutated cached projection")
	}
	// A later branch move is observed on the next request, without a cache or
	// metadata update. The team roster itself does not run this inspection.
	git(t, wt, "merge", "--no-ff", "-qm", "merge native delivery", "native")
	fresh := memberWithScopes(context.Background(), v)
	if fresh.Task.Worktree.Source.Status != "match" || source.Status != "mismatch" {
		t.Fatalf("stale request/source mutation: old=%+v new=%+v", source, fresh.Task.Worktree.Source)
	}
	list := withScopes(context.Background(), teamView{CWD: repo, Members: []memberView{{Task: c}}})
	if list.Members[0].Task.Worktree.Source != nil {
		t.Fatal("roster acquired detail-only Git inspection")
	}
}

func TestMemberDiffSourceGitFailureStaysUnknown(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	scopeRepoFixture(t, repo)
	head := git(t, repo, "rev-parse", "HEAD")
	scopeGitWrapper(t, "case \"$*\" in *'merge-base --is-ancestor'*) echo 'fixture ancestry failure' >&2; exit 128;; esac\nexec \"$SCOPE_TEST_GIT\" \"$@\"\n")
	c := &taskCard{Worktree: &taskWorktreeView{Repo: repo, Path: repo, Branch: "master", BaseCommit: head}, Report: &providers.TaskReport{Commits: []string{head}}}
	got := memberWithScopes(context.Background(), memberDetail{Task: c})
	source := got.Task.Worktree.Source
	if source.Status != "unknown" || source.ReportCommits[0].Relation != "unknown" || !strings.Contains(source.ReportCommits[0].Message, "fixture ancestry failure") {
		t.Fatalf("failed Git query was treated as evidence: %+v", source)
	}
}
