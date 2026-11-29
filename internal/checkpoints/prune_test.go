package checkpoints

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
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
