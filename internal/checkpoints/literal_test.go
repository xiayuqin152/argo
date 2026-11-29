package checkpoints

import (
	"errors"
	"path/filepath"
	"testing"
)

// globRepo has files whose names are pathspec wildcards next to files those
// wildcards would match: a*/abc, f?.txt/fx.txt, [ab].md/a.md.
func globRepo(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t, Options{})
	repo := f.repos[0]
	for _, n := range []string{"a*", "abc", "f?.txt", "fx.txt", "[ab].md", "a.md"} {
		writeFile(t, filepath.Join(repo, n), n+" base\n")
	}
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "glob names")
	return f, repo
}

var globPairs = [][2]string{{"a*", "abc"}, {"f?.txt", "fx.txt"}, {"[ab].md", "a.md"}}

// C-1 (review_batch5): a single-file restore with resetIndex of a file named
// like a wildcard must reset only that index entry, never the files the
// wildcard would match.
func TestResetIndexTreatsNamesLiterally(t *testing.T) {
	for _, pair := range globPairs {
		t.Run(pair[0], func(t *testing.T) {
			f, repo := globRepo(t)
			base := f.create(TriggerManual)
			for _, n := range pair {
				writeFile(t, filepath.Join(repo, n), n+" agent\n")
			}
			gitRun(t, repo, "add", "-A")
			other := stagedBlob(t, repo, pair[1])
			plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, repo, []string{pair[0]})
			if err != nil {
				t.Fatal(err)
			}
			res, err := f.restoreConfirmed(f.ws.ID, base.ID, repo, []string{pair[0]}, RestoreOptions{ResetIndex: true, Staged: confirmedStaged(plan)})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Unstaged) != 1 || res.Unstaged[0].Rel != pair[0] {
				t.Fatalf("只应重置 %s：%+v", pair[0], res.Unstaged)
			}
			if got := stagedBlob(t, repo, pair[1]); got != other {
				t.Fatalf("批量重置：%s 不在确认清单里，暂存内容被改了", pair[1])
			}
			// The per-file fallback (used when the batch reset fails).
			gitRun(t, repo, "add", "-A")
			other = stagedBlob(t, repo, pair[1])
			if err := f.svc.restoreStagedOne(t.Context(), repo, repoIndex(base, repo), pair[0]); err != nil {
				t.Fatal(err)
			}
			if stagedBlob(t, repo, pair[0]) != treeBlob(t, repo, "HEAD", pair[0]) {
				t.Fatalf("%s 的暂存内容应回到检查点", pair[0])
			}
			if got := stagedBlob(t, repo, pair[1]); got != other {
				t.Fatalf("%s 不在确认清单里，暂存内容被改了", pair[1])
			}
			if readFile(t, filepath.Join(repo, pair[1])) != pair[1]+" agent\n" {
				t.Fatalf("%s 不在确认清单里，工作树被改了", pair[1])
			}
		})
	}
}

// C-1: the worktree restore of a wildcard-named file is literal as well,
// including the per-file fallback.
func TestWorktreeRestoreTreatsNamesLiterally(t *testing.T) {
	for _, pair := range globPairs {
		t.Run(pair[0], func(t *testing.T) {
			f, repo := globRepo(t)
			base := f.create(TriggerManual)
			for _, n := range pair {
				writeFile(t, filepath.Join(repo, n), n+" agent\n")
			}
			res, err := f.restoreConfirmed(f.ws.ID, base.ID, repo, []string{pair[0]}, RestoreOptions{})
			if err != nil || len(res.Failed) != 0 {
				t.Fatalf("%+v %v", res, err)
			}
			if readFile(t, filepath.Join(repo, pair[0])) != pair[0]+" base\n" {
				t.Fatalf("%s 应恢复", pair[0])
			}
			if readFile(t, filepath.Join(repo, pair[1])) != pair[1]+" agent\n" {
				t.Fatalf("%s 不在确认清单里，工作树被改了", pair[1])
			}
			// The per-file fallback (used when the batch restore fails).
			writeFile(t, filepath.Join(repo, pair[0]), pair[0]+" agent\n")
			if err := f.svc.restoreOne(t.Context(), repo, repoCommit(base, repo), pair[0]); err != nil {
				t.Fatal(err)
			}
			if readFile(t, filepath.Join(repo, pair[1])) != pair[1]+" agent\n" {
				t.Fatalf("逐文件回退时 %s 被 %s 匹配到了", pair[1], pair[0])
			}
		})
	}
}

func repoIndex(cp Checkpoint, path string) string {
	for _, r := range cp.Repos {
		if r.Path == path {
			return r.Index
		}
	}
	return ""
}

func repoCommit(cp Checkpoint, path string) string {
	for _, r := range cp.Repos {
		if r.Path == path {
			return r.Commit
		}
	}
	return ""
}

// C-2 (review_batch5): the index changed after the dialog showed its staged
// list: the restore stops before writing anything.
func TestResetIndexStopsWhenStagedListChanged(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(repo, "a.txt"), "agent\n")
	gitRun(t, repo, "add", "a.txt")
	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	// After the dialog opened, the user stages another file.
	writeFile(t, filepath.Join(repo, "sub", "b.txt"), "later\n")
	gitRun(t, repo, "add", "sub/b.txt")
	idx := indexHash(t, repo)
	before, _ := f.svc.List(f.ws.ID)
	_, err = f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{ResetIndex: true, Staged: confirmedStaged(plan)})
	if !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("应返回 ErrPlanChanged：%v", err)
	}
	if indexHash(t, repo) != idx || readFile(t, filepath.Join(repo, "a.txt")) != "agent\n" {
		t.Fatal("计划变化时不得改任何文件或暂存区")
	}
	if after, _ := f.svc.List(f.ws.ID); len(after) != len(before) {
		t.Fatal("计划变化时不应创建恢复前检查点")
	}
	// The same restore with the refreshed list goes through.
	if _, err := f.resetConfirmed(base.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	// An entry the dialog showed that no longer differs is a change too.
	writeFile(t, filepath.Join(repo, "a.txt"), "again\n")
	gitRun(t, repo, "add", "a.txt")
	plan, err = f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	stale := append(confirmedStaged(plan), StagedRef{Repo: repo, Rel: "gone.txt"})
	if _, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{ResetIndex: true, Staged: stale}); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("确认清单里有已消失的条目也应返回 ErrPlanChanged：%v", err)
	}
	// Missing an entry the plan has now.
	if _, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{ResetIndex: true, Staged: []StagedRef{}}); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("确认清单少了条目也应返回 ErrPlanChanged：%v", err)
	}
	if _, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{ResetIndex: true}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("没有确认清单应返回 ErrInvalid：%v", err)
	}
}

// C-2: an entry staged between the check and the pre-restore snapshot is
// recorded by the snapshot but not reset; it is reported, not silently done.
func TestResetIndexOnlyTouchesConfirmedEntries(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	base := f.create(TriggerManual)
	writeFile(t, filepath.Join(repo, "a.txt"), "agent\n")
	gitRun(t, repo, "add", "a.txt")
	plan, err := f.svc.PlanRestore(f.ws.ID, base.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	afterStagedCheck = func() {
		writeFile(t, filepath.Join(repo, "sub", "b.txt"), "raced\n")
		gitRun(t, repo, "add", "sub/b.txt")
	}
	t.Cleanup(func() { afterStagedCheck = func() {} })
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{ResetIndex: true, Staged: confirmedStaged(plan)})
	if err != nil {
		t.Fatal(err)
	}
	raced := stagedBlob(t, repo, "sub/b.txt")
	if raced == treeBlob(t, repo, "HEAD", "sub/b.txt") {
		t.Fatal("未确认的暂存条目被重置了")
	}
	found := false
	for _, fl := range res.Failed {
		if fl.Rel == "sub/b.txt" && fl.Index {
			found = true
		}
	}
	if len(res.Unstaged) != 1 || res.Unstaged[0].Rel != "a.txt" || !found {
		t.Fatalf("只应重置 a.txt，并报告 sub/b.txt：unstaged=%+v failed=%+v", res.Unstaged, res.Failed)
	}
}
