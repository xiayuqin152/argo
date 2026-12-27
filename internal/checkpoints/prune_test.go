package checkpoints

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// C-3 (review_batch5): the cleanup preview names what goes, never selects a
// pre-restore checkpoint, and estimates the space; keep 0 needs the second
// confirmation; only the confirmed list is deleted.
func TestPrunePreviewKeepsRestoreCheckpoints(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	big := make([]byte, 256<<10)
	writeBig := func() {
		if _, err := rand.Read(big); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "big.bin"), big, 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeBig()
	base := f.create(TriggerManual)
	writeBig()
	f.create(TriggerManual)
	// The pre-restore checkpoint shares the second big blob with the second
	// manual checkpoint (only a small file differs), so deleting that one
	// frees nothing of it.
	writeFile(t, filepath.Join(repo, "small.txt"), "small\n")
	res, err := f.restoreConfirmed(f.ws.ID, base.ID, "", nil, RestoreOptions{})
	if err != nil || res.PreCheckpoint.Trigger != TriggerRestore {
		t.Fatalf("需要一个恢复前检查点：%+v %v", res.PreCheckpoint, err)
	}
	plan, err := f.svc.PlanPrune(f.ws.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Remove) != 2 || plan.RestoreKept != 1 {
		t.Fatalf("应删 2 个手动、保留 1 个恢复前：%+v", plan)
	}
	for _, it := range plan.Remove {
		if it.Trigger == TriggerRestore {
			t.Fatalf("清理不应选中恢复前检查点：%+v", it)
		}
	}
	// Only the first random 256 KiB blob is freed: the second is still held
	// by the kept pre-restore checkpoint.
	if plan.Bytes < 200<<10 || plan.Bytes > 400<<10 {
		t.Fatalf("释放空间估计不对：%d", plan.Bytes)
	}
	ids := []string{plan.Remove[0].ID, plan.Remove[1].ID}
	if _, err := f.svc.Prune(f.ws.ID, 0, ids, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("keep 0 未二次确认应拒绝：%v", err)
	}
	if _, err := f.svc.Prune(f.ws.ID, 1, nil, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("没有确认清单应拒绝：%v", err)
	}
	// Only the confirmed one goes, even though keep 0 selects both.
	left, err := f.svc.Prune(f.ws.ID, 0, ids[:1], true)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 || left[0].Trigger != TriggerRestore {
		t.Fatalf("应剩恢复前检查点和未确认的那个：%+v", left)
	}
	for _, cp := range left {
		if cp.ID == ids[0] {
			t.Fatal("确认的检查点应已删除")
		}
	}
	if out, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, ids[0])); err == nil {
		t.Fatalf("确认的检查点引用应已删除：%s", out)
	}
	if _, err := pruneConfirmed(f, f.ws.ID, 0); err != nil {
		t.Fatal(err)
	}
	left, _ = f.svc.List(f.ws.ID)
	if len(left) != 1 || left[0].ID != res.PreCheckpoint.ID {
		t.Fatalf("全部清理后只剩恢复前检查点：%+v", left)
	}
	// The undo still works.
	if _, err := f.restoreConfirmed(f.ws.ID, res.PreCheckpoint.ID, "", nil, RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestPruneKeepsReusedPreRestoreCheckpoint(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	path := filepath.Join(repo, "a.txt")
	base := f.create(TriggerManual)
	writeFile(t, path, "B staged\n")
	gitRun(t, repo, "add", "a.txt")
	writeFile(t, path, "B working tree\n")
	saved, err := f.svc.Create(f.ws.ID, TriggerManual, "B", "")
	if err != nil {
		t.Fatal(err)
	}
	prior, err := f.svc.PlanPrune(f.ws.ID, 0)
	if err != nil || len(prior.Remove) != 2 || prior.RestoreKept != 0 {
		t.Fatalf("both manual checkpoints should initially be eligible: %+v %v", prior, err)
	}

	res, err := f.resetConfirmed(base.ID, "", nil)
	if err != nil || !res.PreUnchanged || res.PreCheckpoint.ID != saved.Checkpoint.ID || len(res.Failed) != 0 {
		t.Fatalf("restore should reuse B: %+v %v", res, err)
	}
	if got := readFile(t, path); got != "one\n" {
		t.Fatalf("restored working tree = %q, want A", got)
	}
	if got := gitRun(t, repo, "show", ":a.txt"); got != "one" {
		t.Fatalf("restored index = %q, want A", got)
	}

	f.svc.Close()
	f.svc, err = New(Options{Store: f.store})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.svc.Close)
	plan, err := f.svc.PlanPrune(f.ws.ID, 0)
	if err != nil || len(plan.Remove) != 1 || plan.Remove[0].ID != base.ID || plan.RestoreKept != 1 || plan.OtherRefs != 0 {
		t.Fatalf("reopened cleanup preview must retain reused checkpoint: %+v %v", plan, err)
	}
	// Even a confirmation from before the restore must leave B intact.
	left, err := f.svc.Prune(f.ws.ID, 0, []string{prior.Remove[0].ID, prior.Remove[1].ID}, true)
	if err != nil || len(left) != 1 || left[0].ID != saved.Checkpoint.ID || left[0].Trigger != TriggerManual || left[0].Note != "B" {
		t.Fatalf("cleanup should keep B with its original metadata: %+v %v", left, err)
	}
	for _, r := range saved.Checkpoint.Repos {
		if got := gitRun(t, r.Path, "rev-parse", "--verify", repoRef(f.ws.ID, saved.Checkpoint.ID, r)); got != r.Commit {
			t.Fatalf("B ref in %s points to %s, want %s", r.Path, got, r.Commit)
		}
	}
	if _, err := gitTry(t, repo, "rev-parse", "--verify", refName(f.ws.ID, base.ID)); err == nil {
		t.Fatal("cleanup left A's ref behind")
	}

	undo, err := f.resetConfirmed(res.PreCheckpoint.ID, "", nil)
	if err != nil || undo.Empty || len(undo.Failed) != 0 {
		t.Fatalf("undo should restore B: %+v %v", undo, err)
	}
	if got := readFile(t, path); got != "B working tree\n" {
		t.Fatalf("undo working tree = %q, want B", got)
	}
	if got := gitRun(t, repo, "show", ":a.txt"); got != "B staged" {
		t.Fatalf("undo index = %q, want B", got)
	}
}

// Usage does not count what a branch the Agent committed to also holds: the
// checkpoint is a sibling of that commit, not its ancestor.
func TestUsageExcludesObjectsCommittedAfterTheCheckpoint(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	big := make([]byte, 256<<10)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "big.bin"), big, 0644); err != nil {
		t.Fatal(err)
	}
	f.create(TriggerManual)
	gitRun(t, repo, "add", "big.bin")
	gitRun(t, repo, "commit", "-qm", "agent commits the file")
	u, err := f.svc.Usage(f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if u.Bytes > 16<<10 {
		t.Fatalf("已提交到分支的对象不应计入检查点占用：%+v", u)
	}
}

func TestDeleteRefsBatchedLooseAndPacked(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	head := gitRun(t, repo, "rev-parse", "HEAD")

	// Create 4 refs: pack the first 2, leave the last 2 loose.
	refs := []string{
		refName(f.ws.ID, "packed-1"),
		refName(f.ws.ID, "packed-2"),
		refName(f.ws.ID, "loose-1"),
		refName(f.ws.ID, "loose-2"),
	}
	for _, r := range refs[:2] {
		gitRun(t, repo, "update-ref", r, head)
	}
	gitRun(t, repo, "pack-refs", "--all")
	for _, r := range refs[2:] {
		gitRun(t, repo, "update-ref", r, head)
	}

	dir := filepath.Join(repo, ".git")
	planned, err := f.svc.directRefs(context.Background(), dir, refPrefix(f.ws.ID))
	f.requireOK(err)
	if errs := f.svc.deleteRefs(context.Background(), dir, planned); len(errs) != 0 {
		t.Fatalf("batched deleteRefs failed: %+v", errs)
	}
	left, err := f.svc.listRefs(context.Background(), repo, f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("expected all refs deleted, remaining: %v", left)
	}
}

func TestDeleteRefsPartialLockFallback(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	head := gitRun(t, repo, "rev-parse", "HEAD")

	r1 := refName(f.ws.ID, "ref-1")
	r2 := refName(f.ws.ID, "ref-2")
	r3 := refName(f.ws.ID, "ref-3")
	for _, r := range []string{r1, r2, r3} {
		gitRun(t, repo, "update-ref", r, head)
	}
	lockPath := filepath.Join(repo, ".git", filepath.FromSlash(r2)+".lock")
	if err := os.WriteFile(lockPath, []byte("lock"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(lockPath) })

	errs := f.svc.deleteRefs(context.Background(), filepath.Join(repo, ".git"), map[string]string{r1: head, r2: head, r3: head})
	if len(errs) != 1 || errs[0].ref != r2 {
		t.Fatalf("expected only locked ref %s to fail, got: %+v", r2, errs)
	}
	var ge *gitError
	if !errors.As(errs[0].err, &ge) {
		t.Fatalf("expected *gitError on fallback failure, got %T: %v", errs[0].err, errs[0].err)
	}
	// Unlocked refs r1 and r3 must still have been deleted by the fallback.
	if _, err := gitTry(t, repo, "rev-parse", "--verify", r1); err == nil {
		t.Fatalf("expected %s to be deleted", r1)
	}
	if _, err := gitTry(t, repo, "rev-parse", "--verify", r3); err == nil {
		t.Fatalf("expected %s to be deleted", r3)
	}
	if _, err := gitTry(t, repo, "rev-parse", "--verify", r2); err != nil {
		t.Fatalf("expected locked ref %s to remain: %v", r2, err)
	}
}

func TestPruneAndCleanupCommonDirDedup(t *testing.T) {
	f := newFixture(t, Options{})
	repo := f.repos[0]
	wt := filepath.Join(f.base, "api-wt")
	gitRun(t, repo, "worktree", "add", "-q", "-b", "wt-dedup", wt)
	t.Cleanup(func() { _, _ = gitTry(t, repo, "worktree", "remove", "--force", wt) })

	if _, _, err := f.store.AddProjectRoot(f.ws.ProjectID, wt); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		writeFile(t, filepath.Join(repo, "a.txt"), fmt.Sprintf("v%d\n", i))
		writeFile(t, filepath.Join(wt, "a.txt"), fmt.Sprintf("w%d\n", i))
		f.create(TriggerManual)
	}
	plan, err := f.svc.PlanPrune(f.ws.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Remove) != 2 {
		t.Fatalf("expected 2 checkpoints to prune, got %d", len(plan.Remove))
	}
	ids := []string{plan.Remove[0].ID, plan.Remove[1].ID}
	if _, err := f.svc.Prune(f.ws.ID, 1, ids, false); err != nil {
		t.Fatalf("Prune with shared CommonDir failed: %v", err)
	}
	// Only the 1 retained checkpoint's 2 refs (main + wt) should remain in the shared git dir.
	left, err := f.svc.listRefs(context.Background(), repo, f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 2 {
		t.Fatalf("expected 2 remaining refs in shared CommonDir, got %v", left)
	}
	// CleanupWorkspace deletes all remaining refs from the shared CommonDir in one batch.
	if err := f.svc.CleanupWorkspace(f.ws.ID); err != nil {
		t.Fatalf("CleanupWorkspace failed: %v", err)
	}
	left, err = f.svc.listRefs(context.Background(), repo, f.ws.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		t.Fatalf("expected 0 refs after CleanupWorkspace, got %v", left)
	}

	// Verify CleanupWorkspace does NOT deduplicate unreachable (dir == "") repos.
	ws2 := f.ws.ID
	st := stateFile{
		Version: stateVersion,
		Checkpoints: []Checkpoint{{
			ID: "cp-gone",
			Repos: []Repo{
				{Name: "gone-a", Path: filepath.Join(f.base, "missing-a")},
				{Name: "gone-b", Path: filepath.Join(f.base, "missing-b")},
			},
		}},
	}
	if err := f.svc.writeState(ws2, st); err != nil {
		t.Fatal(err)
	}
	err = f.svc.CleanupWorkspace(ws2)
	if err == nil || !strings.Contains(err.Error(), "gone-a") || !strings.Contains(err.Error(), "gone-b") {
		t.Fatalf("expected both unreachable repos in CleanupWorkspace error, got: %v", err)
	}
}

func TestPruneKeepsChangedRefOnRetry(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	r := cp.Repos[0]
	ref := repoRef(f.ws.ID, cp.ID, r)
	gitRun(t, r.Path, "update-ref", ref, r.Head, r.Commit)
	for range 2 {
		left, err := f.svc.Prune(f.ws.ID, 0, []string{cp.ID}, true)
		if !errors.Is(err, ErrUnsafe) || len(left) != 1 || gitRun(t, r.Path, "rev-parse", ref) != r.Head {
			t.Fatalf("lost changed tip or its original record: %v %v", left, err)
		}
	}
	gitRun(t, r.Path, "symbolic-ref", ref, "refs/heads/other")
	gitRun(t, r.Path, "update-ref", "refs/heads/other", r.Commit)
	f.requireOK(f.store.Delete(f.ws.ID))
	if err := f.svc.CleanupWorkspace(f.ws.ID); err == nil || gitRun(t, r.Path, "symbolic-ref", ref) != "refs/heads/other" || gitRun(t, r.Path, "rev-parse", ref) != r.Commit {
		t.Fatalf("followed a symbolic ref during cleanup: %v", err)
	}
}

func TestSaveKeepsConcurrentIndex(t *testing.T) {
	f := newFixture(t, Options{})
	cp := f.create(TriggerManual)
	index, err := f.svc.statePath(f.ws.ID)
	f.requireOK(err)
	t.Setenv("INDEX", index)
	f.afterRefCommit(cp.Repos[0], `echo concurrent > "$INDEX"`)
	if _, err := f.svc.Create(f.ws.ID, TriggerManual, "second", ""); !errors.Is(err, ErrUnsafe) || readFile(t, index) != "concurrent\n" {
		t.Fatalf("overwrote checkpoint index changed by git hook: %v", err)
	}
	for _, r := range cp.Repos {
		if refs := checkpointRefs(t, r.Path); refs != repoRef(f.ws.ID, cp.ID, r) {
			t.Fatalf("unexpected refs after rollback: %q", refs)
		}
	}
}
