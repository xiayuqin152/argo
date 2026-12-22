package worktrees

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/paths"
)

func (f *fixture) taskWithBase(id, status, branch, base, path string) {
	f.t.Helper()
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		f.t.Fatal(err)
	}
	meta := map[string]any{
		"id": id, "name": "task " + id, "cli": "claude", "engine": "claude", "autonomy": "full",
		"workdir": path, "status": status, "created": time.Now().UTC().Format(time.RFC3339Nano),
		"worktree": map[string]any{"repo": f.repo, "branch": branch, "base": base, "path": path},
	}
	b, err := json.Marshal(meta)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
		f.t.Fatal(err)
	}
}

func findEntry(t *testing.T, res ListResult, wtPath string) Entry {
	t.Helper()
	want := paths.Canonical(wtPath)
	for _, e := range res.Worktrees {
		if paths.Canonical(e.Path) == want {
			return e
		}
	}
	t.Fatalf("worktree %s not found in list", wtPath)
	return Entry{}
}

func TestResolveBaseCommitAndBatchPrefersBranchesAndRemotesOverTags(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	c1 := git(t, f.repo, "rev-parse", "HEAD")
	git(t, f.repo, "branch", "release", c1)
	git(t, f.repo, "update-ref", "refs/remotes/origin/rel", c1)

	wt := f.add("feat-tip")
	f.commit("feat-tip", "feat.txt", "feat\n")
	c2 := git(t, wt, "rev-parse", "HEAD")

	// Shadow both local branch and remote-tracking ref with same-named tags
	// (annotated and lightweight), plus add a tag-only ref.
	git(t, f.repo, "tag", "-a", "release", "-m", "shadow branch", c2)
	git(t, f.repo, "tag", "origin/rel", c2)
	git(t, f.repo, "tag", "-a", "v1.0", "-m", "tag only", c2)

	cases := map[string]string{
		"release":           c1,
		"origin/rel":        c1,
		"v1.0":              c2,
		"refs/tags/release": c2,
		"HEAD":              c1,
		c2:                  c2,
		"does-not-exist":    "",
		"-not-a-flag":       "",
	}

	// Single-ref path (resolveBaseCommit + batchResolveCommits with len == 1).
	for ref, want := range cases {
		if got := resolveBaseCommit(ctx, f.repo, ref); got != want {
			t.Errorf("resolveBaseCommit(%q) = %q, want %q", ref, got, want)
		}
		single := batchResolveCommits(ctx, f.repo, []string{ref})
		if got := single[ref]; got != want {
			t.Errorf("batchResolveCommits([%q]) = %q, want %q", ref, got, want)
		}
	}

	// Multi-ref cat-file --batch-check path.
	refs := make([]string, 0, len(cases))
	for ref := range cases {
		refs = append(refs, ref)
	}
	batched := batchResolveCommits(ctx, f.repo, refs)
	for ref, want := range cases {
		if got := batched[ref]; got != want {
			t.Errorf("batchResolveCommits(multi)[%q] = %q, want %q", ref, got, want)
		}
	}
}

func TestSameNamedTagDoesNotBypassUnmergedSafetyInListRemoveAndRemoveSafe(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	c1 := git(t, f.repo, "rev-parse", "HEAD")
	git(t, f.repo, "branch", "release", c1)
	git(t, f.repo, "update-ref", "refs/remotes/origin/rel", c1)

	// Two task worktrees with distinct custom bases so Service.List exercises
	// batchResolveCommits's multi-base cat-file path.
	wtBranch := f.add("feat-branch-unmerged")
	f.commit("feat-branch-unmerged", "a.txt", "unmerged branch work\n")
	cBranch := git(t, wtBranch, "rev-parse", "HEAD")
	f.taskWithBase("t-branch", "done", "feat-branch-unmerged", "release", wtBranch)

	wtRemote := f.add("feat-remote-unmerged")
	f.commit("feat-remote-unmerged", "b.txt", "unmerged remote work\n")
	cRemote := git(t, wtRemote, "rev-parse", "HEAD")
	f.taskWithBase("t-remote", "done", "feat-remote-unmerged", "origin/rel", wtRemote)

	// Point same-named tags at the unmerged heads.
	git(t, f.repo, "tag", "-a", "release", "-m", "shadow release", cBranch)
	git(t, f.repo, "tag", "origin/rel", cRemote)

	svc := f.service()
	listed, err := svc.List(ctx, f.project.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, tc := range []struct {
		path string
		base string
	}{
		{wtBranch, "release"},
		{wtRemote, "origin/rel"},
	} {
		e := findEntry(t, listed, tc.path)
		if e.Base != tc.base || e.BaseCommit != c1 {
			t.Fatalf("%s: base=%q baseCommit=%q, want base=%q baseCommit=%q", tc.path, e.Base, e.BaseCommit, tc.base, c1)
		}
		if e.Merged || e.Safe {
			t.Fatalf("%s: unmerged worktree shadowed by tag marked merged=%v safe=%v", tc.path, e.Merged, e.Safe)
		}

		// Non-forced Remove goes through lookup -> describe(..., baseCommits=nil).
		_, err := svc.Remove(ctx, RemoveRequest{Project: f.project.ID, Path: tc.path, Force: false})
		var fr *ForceRequired
		if !errors.As(err, &fr) {
			t.Fatalf("Remove(%s, Force:false) = %v, want *ForceRequired", tc.path, err)
		}
		if _, statErr := os.Stat(tc.path); statErr != nil {
			t.Fatalf("unmerged worktree %s was deleted: %v", tc.path, statErr)
		}
	}

	// RemoveSafe must reject both unmerged worktrees.
	batch, err := svc.RemoveSafe(ctx, f.project.ID, f.withHeads(BatchOptions{
		Paths: []string{wtBranch, wtRemote},
	}))
	if err != nil {
		t.Fatalf("RemoveSafe: %v", err)
	}
	if len(batch.Removed) != 0 || len(batch.Failed) != 2 {
		t.Fatalf("RemoveSafe = %+v, want 0 removed and 2 failed", batch)
	}
	for _, wt := range []string{wtBranch, wtRemote} {
		if _, statErr := os.Stat(wt); statErr != nil {
			t.Fatalf("unmerged worktree %s disappeared after RemoveSafe: %v", wt, statErr)
		}
	}
}

func TestSameNamedOlderTagDoesNotBlockMergedCleanup(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	c1 := git(t, f.repo, "rev-parse", "HEAD")
	git(t, f.repo, "branch", "release", c1)

	wt1 := f.add("feat-merged-remove")
	f.commit("feat-merged-remove", "m1.txt", "merged 1\n")
	cMerged1 := git(t, wt1, "rev-parse", "HEAD")
	f.taskWithBase("t-merged-1", "done", "feat-merged-remove", "release", wt1)

	wt2 := f.add("feat-merged-safe")
	f.commit("feat-merged-safe", "m2.txt", "merged 2\n")
	cMerged2 := git(t, wt2, "rev-parse", "HEAD")
	git(t, f.repo, "branch", "release-2", cMerged2)
	f.taskWithBase("t-merged-2", "done", "feat-merged-safe", "release-2", wt2)

	// Advance refs/heads/release to cMerged1 while leaving older tags at c1.
	git(t, f.repo, "branch", "-f", "release", cMerged1)
	git(t, f.repo, "tag", "release", c1)
	git(t, f.repo, "tag", "release-2", c1)

	svc := f.service()
	listed, err := svc.List(ctx, f.project.ID)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	e1 := findEntry(t, listed, wt1)
	if e1.BaseCommit != cMerged1 || !e1.Merged || !e1.Safe {
		t.Fatalf("wt1: BaseCommit=%q (want %q) Merged=%v Safe=%v", e1.BaseCommit, cMerged1, e1.Merged, e1.Safe)
	}
	e2 := findEntry(t, listed, wt2)
	if e2.BaseCommit != cMerged2 || !e2.Merged || !e2.Safe {
		t.Fatalf("wt2: BaseCommit=%q (want %q) Merged=%v Safe=%v", e2.BaseCommit, cMerged2, e2.Merged, e2.Safe)
	}

	// Non-forced Remove with DeleteBranch succeeds (note git branch -d checks
	// HEAD/upstream, so ensure main does not block only via e.Merged; verify wt1
	// removes cleanly without Force).
	res, err := svc.Remove(ctx, RemoveRequest{Project: f.project.ID, Path: wt1, Force: false})
	if err != nil || !res.Removed {
		t.Fatalf("Remove(wt1) = %+v, %v, want Removed=true", res, err)
	}

	// RemoveSafe removes wt2 cleanly (single-base path now that wt1 is gone).
	batch, err := svc.RemoveSafe(ctx, f.project.ID, f.withHeads(BatchOptions{
		Paths: []string{wt2},
	}))
	if err != nil {
		t.Fatalf("RemoveSafe(wt2): %v", err)
	}
	if len(batch.Removed) != 1 || len(batch.Failed) != 0 {
		t.Fatalf("RemoveSafe(wt2) = %+v, want 1 removed, 0 failed", batch)
	}
}

func TestPrecheckSameNamedTagDoesNotShadowBranchOrRemoteBase(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	c1 := git(t, f.repo, "rev-parse", "HEAD")

	// Create branch `release` with a conflicting edit to base.txt, while leaving
	// tags `release` and `origin/rel` at the non-conflicting ancestor c1.
	wtRel := f.add("release")
	f.commit("release", "base.txt", "release-side\n")
	cRel := git(t, wtRel, "rev-parse", "HEAD")
	git(t, f.repo, "update-ref", "refs/remotes/origin/rel", cRel)
	git(t, f.repo, "tag", "-a", "release", "-m", "old release tag", c1)
	git(t, f.repo, "tag", "origin/rel", c1)

	// Feature worktree branched from c1 makes a conflicting change to base.txt.
	wtFeat := f.add("feat-conflict")
	f.commit("feat-conflict", "base.txt", "feat-side\n")

	findRow := func(res PrecheckResult, path string) MergeCheck {
		t.Helper()
		want := paths.Canonical(path)
		for _, m := range res.Merges {
			if paths.Canonical(m.Path) == want {
				return m
			}
		}
		t.Fatalf("no precheck row for %s", path)
		return MergeCheck{}
	}

	svc := f.service()
	for _, baseRef := range []string{"release", "origin/rel"} {
		res, err := svc.Precheck(ctx, f.project.ID, baseRef)
		if err != nil {
			t.Fatalf("Precheck(%q): %v", baseRef, err)
		}
		row := findRow(res, wtFeat)
		if row.BaseCommit != cRel {
			t.Fatalf("Precheck(%q): BaseCommit=%q, want branch/remote commit %q (tag was %q)", baseRef, row.BaseCommit, cRel, c1)
		}
		if res.Supported {
			if row.Clean || len(row.Conflicts) == 0 {
				t.Fatalf("Precheck(%q): row=%+v, want conflict on base.txt", baseRef, row)
			}
		}
	}

	// Explicit refs/tags/release still resolves to the tag commit c1 (clean merge).
	tagRes, err := svc.Precheck(ctx, f.project.ID, "refs/tags/release")
	if err != nil {
		t.Fatalf("Precheck(refs/tags/release): %v", err)
	}
	tagRow := findRow(tagRes, wtFeat)
	if tagRow.BaseCommit != c1 {
		t.Fatalf("Precheck(refs/tags/release): BaseCommit=%q, want tag commit %q", tagRow.BaseCommit, c1)
	}
	if tagRes.Supported && !tagRow.Clean {
		t.Fatalf("Precheck(refs/tags/release): row=%+v, want Clean=true", tagRow)
	}
}
