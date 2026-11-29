package worktrees

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPrecheckDetectsMergeConflicts builds two branches that each change the
// same file differently while main advances with its own edit to that file:
// merging either branch into the new main must predict that file as a
// conflict, and the same-file warning must name both feature worktrees.
func TestPrecheckDetectsMergeConflicts(t *testing.T) {
	f := newFixture(t)
	wtA := f.add("feat/a")
	wtB := f.add("feat/b")
	if err := os.WriteFile(filepath.Join(wtA, "shared.txt"), []byte("from A\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, wtA, "add", "-A")
	git(t, wtA, "commit", "-qm", "A changes shared")
	if err := os.WriteFile(filepath.Join(wtB, "shared.txt"), []byte("from B\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, wtB, "add", "-A")
	git(t, wtB, "commit", "-qm", "B changes shared")
	// main advances with its own change to the same file, so each branch now
	// diverges from the merge base on shared.txt.
	if err := os.WriteFile(filepath.Join(f.repo, "shared.txt"), []byte("from main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-qm", "main changes shared")

	res, err := f.service().Precheck(context.Background(), f.project.ID, "")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	if !res.Supported {
		t.Skipf("merge-tree unsupported on %s", res.Git)
	}
	mergeFor := func(path string) MergeCheck {
		for _, m := range res.Merges {
			if m.Path == path {
				return m
			}
		}
		t.Fatalf("no merge row for %s: %+v", path, res.Merges)
		return MergeCheck{}
	}
	for _, path := range []string{wtA, wtB} {
		m := mergeFor(path)
		if m.Clean || m.Error != "" {
			t.Fatalf("%s: want predicted conflict, got clean=%v err=%q", path, m.Clean, m.Error)
		}
		if !contains(m.Conflicts, "shared.txt") {
			t.Fatalf("%s: conflicts %v do not name shared.txt", path, m.Conflicts)
		}
	}
	var warning *SameFileWarning
	for i := range res.SameFiles {
		if res.SameFiles[i].Path == "shared.txt" {
			warning = &res.SameFiles[i]
		}
	}
	if warning == nil {
		t.Fatalf("no same-file warning for shared.txt: %+v", res.SameFiles)
	}
	if len(warning.Worktrees) < 2 || !contains(warning.Worktrees, wtA) || !contains(warning.Worktrees, wtB) {
		t.Fatalf("same-file owners = %v, want both feature worktrees", warning.Worktrees)
	}
}

// TestPrecheckIncludesUncommittedChanges: two worktrees editing one file
// without committing must still trigger the same-file warning, and a branch
// that only touches its own file merges cleanly. This is the unmanaged-session
// path: no Argo run exists, only working-tree state.
func TestPrecheckIncludesUncommittedChanges(t *testing.T) {
	f := newFixture(t)
	wtC := f.add("feat/c")
	wtD := f.add("feat/d")
	wtClean := f.add("feat/clean")
	for _, path := range []string{wtC, wtD} {
		if err := os.WriteFile(filepath.Join(path, "dirty.txt"), []byte("uncommitted\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f.commit("feat/clean", "only-here.txt", "clean branch\n")

	res, err := f.service().Precheck(context.Background(), f.project.ID, "")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	found := false
	for _, w := range res.SameFiles {
		if w.Path == "dirty.txt" {
			found = true
			if len(w.Worktrees) != 2 || !contains(w.Worktrees, wtC) || !contains(w.Worktrees, wtD) {
				t.Fatalf("dirty.txt owners = %v, want %s and %s", w.Worktrees, wtC, wtD)
			}
		}
	}
	if !found {
		t.Fatalf("uncommitted same-file edit not reported: %+v", res.SameFiles)
	}
	if res.Supported {
		for _, m := range res.Merges {
			if m.Path == wtClean && (!m.Clean || m.Error != "") {
				t.Fatalf("clean worktree predicted dirty: %+v", m)
			}
		}
	}
}

// TestPrecheckExplicitBase resolves the target ref per repository and reports
// an unresolvable base on the merge row instead of failing the whole answer.
func TestPrecheckExplicitBase(t *testing.T) {
	f := newFixture(t)
	wt := f.add("feat/base-target")
	f.commit("feat/base-target", "x.txt", "x\n")

	res, err := f.service().Precheck(context.Background(), f.project.ID, "main")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	if res.Base != "main" {
		t.Fatalf("base = %q, want main", res.Base)
	}
	row := func() MergeCheck {
		for _, m := range res.Merges {
			if m.Path == wt {
				return m
			}
		}
		t.Fatalf("no row for %s", wt)
		return MergeCheck{}
	}()
	if row.Base != "main" || row.BaseCommit == "" {
		t.Fatalf("row base not resolved: %+v", row)
	}

	bad, err := f.service().Precheck(context.Background(), f.project.ID, "refs/heads/does-not-exist")
	if err != nil {
		t.Fatalf("precheck with bad base: %v", err)
	}
	for _, m := range bad.Merges {
		if m.Path == wt && m.Error == "" {
			t.Fatalf("unresolvable base left row without error: %+v", m)
		}
	}
}

// TestPrecheckMissingWorktree: a prunable record (directory gone) stays in the
// answer with an explicit error and contributes no same-file entry.
func TestPrecheckMissingWorktree(t *testing.T) {
	f := newFixture(t)
	wt := f.add("feat/gone")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	res, err := f.service().Precheck(context.Background(), f.project.ID, "")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	for _, m := range res.Merges {
		if m.Path == wt {
			if m.Error == "" {
				t.Fatalf("missing worktree row without error: %+v", m)
			}
			return
		}
	}
	t.Fatalf("missing worktree not listed: %+v", res.Merges)
}

// warningMentions reports whether the precheck warned that one worktree's
// branch-side changes were left out of the same-file set.
func warningMentions(warnings []string, path, reason string) bool {
	for _, w := range warnings {
		if strings.Contains(w, path) && strings.Contains(w, "未计入同改预警") && strings.Contains(w, reason) {
			return true
		}
	}
	return false
}

// TestPrecheckWarnsWhenMergeBaseFails: a branch with no common ancestor with
// the base makes `git merge-base` fail. The answer must say that worktree's
// branch changes were skipped (never silently look complete), while its
// uncommitted changes still join the same-file set.
func TestPrecheckWarnsWhenMergeBaseFails(t *testing.T) {
	f := newFixture(t)
	wtOther := f.add("feat/other-line")
	wtOrphan := f.add("feat/orphan-start")
	git(t, wtOrphan, "checkout", "--orphan", "orphan-line")
	git(t, wtOrphan, "add", "-A")
	git(t, wtOrphan, "commit", "-qm", "orphan root")
	for _, dir := range []string{wtOrphan, wtOther} {
		if err := os.WriteFile(filepath.Join(dir, "wip.txt"), []byte("wip\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	res, err := f.service().Precheck(context.Background(), f.project.ID, "")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	if !warningMentions(res.Warnings, wtOrphan, "merge-base") {
		t.Fatalf("no merge-base warning for %s: %v", wtOrphan, res.Warnings)
	}
	var overlap *SameFileWarning
	for i := range res.SameFiles {
		if res.SameFiles[i].Path == "wip.txt" {
			overlap = &res.SameFiles[i]
		}
	}
	if overlap == nil || len(overlap.Worktrees) != 2 {
		t.Fatalf("uncommitted wip.txt lost after the branch-side failure: %+v", res.SameFiles)
	}
}

// TestPrecheckWarnsWhenBranchDiffFails: a failing `git diff` (the branch-side
// file list) is surfaced as a warning naming the worktree and the diff step,
// the merge prediction still works, and uncommitted changes still count.
func TestPrecheckWarnsWhenBranchDiffFails(t *testing.T) {
	f := newFixture(t)
	wt := f.add("feat/diff-fail")
	wt2 := f.add("feat/diff-fail-peer")
	f.commit("feat/diff-fail", "branch.txt", "branch\n")
	for _, dir := range []string{wt, wt2} {
		if err := os.WriteFile(filepath.Join(dir, "wip.txt"), []byte("wip\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// PATH-first git shim that only breaks `diff`, regardless of the leading
	// --no-optional-locks flag; every other git command is untouched.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := filepath.Join(bin, "git")
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"diff\" ]; then echo 'injected diff failure' >&2; exit 9; fi\ndone\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	res, err := f.service().Precheck(context.Background(), f.project.ID, "")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	if !warningMentions(res.Warnings, wt, "git diff 失败") {
		t.Fatalf("diff failure not surfaced as a warning for %s: %v", wt, res.Warnings)
	}
	var mergeOK bool
	for _, m := range res.Merges {
		if m.Path == wt && m.Error == "" {
			mergeOK = true
		}
	}
	if !mergeOK {
		t.Fatalf("diff shim must not break the merge prediction: %+v", res.Merges)
	}
	var overlap *SameFileWarning
	for i := range res.SameFiles {
		if res.SameFiles[i].Path == "wip.txt" {
			overlap = &res.SameFiles[i]
		}
	}
	if overlap == nil || len(overlap.Worktrees) != 2 {
		t.Fatalf("uncommitted wip.txt lost when the branch diff failed: %+v", res.SameFiles)
	}
}

// TestPrecheckWarnsWhenStatusFails: a failing `git status` leaves only the
// branch-side files in the same-file set. The answer must name the worktree
// and say the uncommitted side was skipped; the branch-side overlap must
// still be reported.
func TestPrecheckWarnsWhenStatusFails(t *testing.T) {
	f := newFixture(t)
	wt := f.add("feat/status-fail")
	f.add("feat/status-peer")
	f.commit("feat/status-fail", "shared.txt", "from fail\n")
	f.commit("feat/status-peer", "shared.txt", "from peer\n")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	shim := filepath.Join(bin, "git")
	script := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = \"status\" ]; then echo 'injected status failure' >&2; exit 9; fi\ndone\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	res, err := f.service().Precheck(context.Background(), f.project.ID, "")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	if !warningMentions(res.Warnings, wt, "git status 失败") {
		t.Fatalf("status failure not surfaced as a warning for %s: %v", wt, res.Warnings)
	}
	var mergeOK bool
	for _, m := range res.Merges {
		if m.Path == wt && m.Error == "" {
			mergeOK = true
		}
	}
	if !mergeOK {
		t.Fatalf("status shim must not break the merge prediction: %+v", res.Merges)
	}
	var overlap *SameFileWarning
	for i := range res.SameFiles {
		if res.SameFiles[i].Path == "shared.txt" {
			overlap = &res.SameFiles[i]
		}
	}
	if overlap == nil || len(overlap.Worktrees) != 2 {
		t.Fatalf("committed shared.txt lost when status failed: %+v", res.SameFiles)
	}
}

// TestPrecheckWarnsWhenUncommittedChangesTruncated: the same-file set keeps
// its 1000-entry cost bound, but a truncated uncommitted side must say so
// instead of looking complete.
func TestPrecheckWarnsWhenUncommittedChangesTruncated(t *testing.T) {
	f := newFixture(t)
	wt := f.add("feat/many-dirty")
	for i := 0; i < 1001; i++ {
		name := filepath.Join(wt, fmt.Sprintf("dirty-%04d.txt", i))
		if err := os.WriteFile(name, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, err := f.service().Precheck(context.Background(), f.project.ID, "")
	if err != nil {
		t.Fatalf("precheck: %v", err)
	}
	var found bool
	for _, w := range res.Warnings {
		if strings.Contains(w, wt) && strings.Contains(w, "超过 1000 个") && strings.Contains(w, "同改预警只覆盖前 1000 个") {
			found = true
		}
	}
	if !found {
		t.Fatalf("truncated uncommitted changes not surfaced for %s: %v", wt, res.Warnings)
	}
}
