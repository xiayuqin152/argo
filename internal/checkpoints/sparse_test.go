package checkpoints

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/workspace"
)

type sparseMode struct {
	name string
	init func(t *testing.T, wt string)
}

var sparseModes = []sparseMode{
	{
		name: "cone",
		init: func(t *testing.T, wt string) {
			t.Helper()
			gitRun(t, wt, "sparse-checkout", "init", "--cone")
			gitRun(t, wt, "sparse-checkout", "set", "a")
		},
	},
	{
		name: "sparse-index",
		init: func(t *testing.T, wt string) {
			t.Helper()
			gitRun(t, wt, "sparse-checkout", "init", "--cone", "--sparse-index")
			gitRun(t, wt, "sparse-checkout", "set", "a")
		},
	},
	{
		name: "no-cone",
		init: func(t *testing.T, wt string) {
			t.Helper()
			gitRun(t, wt, "sparse-checkout", "init", "--no-cone")
			gitDir := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
			writeFile(t, filepath.Join(gitDir, "info", "sparse-checkout"), "/*\n!/b/\n")
			gitRun(t, wt, "sparse-checkout", "reapply")
		},
	},
}

func confirmPlan(plan Plan, resetIndex bool) RestoreOptions {
	opts := confirmAllFiles(plan)
	if resetIndex {
		opts.ResetIndex = true
		opts.Staged = make([]StagedRef, 0, plan.Staged)
		for _, rp := range plan.Repos {
			for _, c := range rp.Staged {
				opts.Staged = append(opts.Staged, StagedRef{Repo: rp.Path, Rel: c.Rel})
			}
		}
	}
	return opts
}

func changeRels(list []FileChange) []string {
	out := make([]string, len(list))
	for i, c := range list {
		out[i] = c.Rel
	}
	return out
}

func stagedRels(list []StagedChange) []string {
	out := make([]string, len(list))
	for i, c := range list {
		out[i] = c.Rel
	}
	return out
}

// Regression for checkpoints-sparse-snapshot-drops-out-of-cone-tracked-edits:
// snapshotOpts must capture working-tree edits (content, mode, force-tracked
// ignored) to materialized out-of-cone tracked files while CE_SKIP_WORKTREE is
// still set in .git/index, keep absent CE_SKIP_WORKTREE entries intact, leave
// real .git/index untouched, align with WorktreeIndex diff, and preserve those
// edits in Restore's pre-restore undo checkpoint.
func TestSnapshotCapturesOutOfConeTrackedEdits(t *testing.T) {
	for _, mode := range sparseModes {
		t.Run(mode.name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			repo := filepath.Join(base, "repo")
			initRepo(t, repo, map[string]string{
				"a/keep.txt":      "a0\n",
				"b/f.txt":         "b0\n",
				"b/untouched.txt": "u0\n",
				"b/run.sh":        "#!/bin/sh\necho 0\n",
				".gitignore":      "*.gen\n",
			})
			writeFile(t, filepath.Join(repo, "b/force.gen"), "gen0\n")
			gitRun(t, repo, "add", "-f", "b/force.gen")
			gitRun(t, repo, "commit", "-qm", "C0")

			wt := filepath.Join(base, "wt")
			gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "feat-"+mode.name, wt, "HEAD")
			mode.init(t, wt)
			gitRun(t, wt, "checkout", "-q", "HEAD")

			store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
			_, ws, err := store.CreateProject("sparse-edit", wt)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := New(Options{Store: store})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()

			// CP0 records C0 where b/f.txt is "b0\n".
			cp0, err := svc.Create(ws.ID, TriggerManual, "at C0", "")
			if err != nil {
				t.Fatalf("Create CP0: %v", err)
			}

			// Advance HEAD to C1 in main checkout and fast-forward wt so b/f.txt is "b1\n" and absent on disk.
			writeFile(t, filepath.Join(repo, "a/keep.txt"), "a1\n")
			writeFile(t, filepath.Join(repo, "b/f.txt"), "b1\n")
			gitRun(t, repo, "add", "-A")
			gitRun(t, repo, "commit", "-qm", "C1")
			gitRun(t, wt, "merge", "-q", "--ff-only", "main")
			if _, err := os.Stat(filepath.Join(wt, "b", "f.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("b/f.txt should be absent outside sparse checkout: %v", err)
			}

			// Materialize and edit out-of-cone tracked files directly on disk without
			// staging, preserving CE_SKIP_WORKTREE in .git/index.
			writeFile(t, filepath.Join(wt, "b/f.txt"), "b-edited\n")
			writeFile(t, filepath.Join(wt, "b/run.sh"), "#!/bin/sh\necho edited\n")
			if err := os.Chmod(filepath.Join(wt, "b/run.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(wt, "b/force.gen"), "gen-edited\n")
			writeFile(t, filepath.Join(wt, "b/new-out.txt"), "new-out\n")
			if err := os.Remove(filepath.Join(wt, "a/keep.txt")); err != nil {
				t.Fatal(err)
			}

			wtGitDir := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
			indexBefore := mustReadBytes(t, filepath.Join(wtGitDir, "index"))

			// Verify CE_SKIP_WORKTREE is actually still set on disk in .git/index
			// (core.sparseCheckout=false suppresses in-memory clearing so ls-files -v
			// prints the raw on-disk index bits).
			lsBefore := gitRun(t, wt, "--no-optional-locks", "-c", "core.sparseCheckout=false", "ls-files", "-v")
			if !strings.Contains(lsBefore, "S b/f.txt") {
				t.Fatalf("expected on-disk S b/f.txt before snapshot, got:\n%s", lsBefore)
			}

			ctx := context.Background()
			// 1) Service.snapshot / Service.Create captures all out-of-cone tracked edits.
			cp1, err := svc.Create(ws.ID, TriggerManual, "edited out-of-cone", "")
			if err != nil {
				t.Fatalf("Create CP1: %v", err)
			}
			tree := cp1.Checkpoint.Repos[0].Tree
			for p, want := range map[string]string{
				"b/f.txt":         "b-edited",
				"b/run.sh":        "#!/bin/sh\necho edited",
				"b/force.gen":     "gen-edited",
				"b/new-out.txt":   "new-out",
				"b/untouched.txt": "u0",
			} {
				if got := gitRun(t, wt, "show", tree+":"+p); got != want {
					t.Errorf("CP1.Tree %s = %q, want %q", p, got, want)
				}
			}
			if modeStr := strings.Fields(gitRun(t, wt, "ls-tree", tree, "--", "b/run.sh"))[0]; modeStr != "100755" {
				t.Errorf("CP1.Tree b/run.sh mode = %s, want 100755", modeStr)
			}
			if strings.Contains(gitRun(t, wt, "ls-tree", "-r", "--name-only", tree), "a/keep.txt") {
				t.Errorf("in-cone deletion a/keep.txt was not recorded in CP1.Tree")
			}

			// 2) WorktreeCommit and WorktreeCommitPair capture the same edits and align with WorktreeIndex diff.
			wc, _, err := WorktreeCommit(ctx, wt, 0, nil)
			if err != nil {
				t.Fatalf("WorktreeCommit: %v", err)
			}
			if got := gitRun(t, wt, "show", wc+":b/f.txt"); got != "b-edited" {
				t.Fatalf("WorktreeCommit b/f.txt = %q, want b-edited", got)
			}
			baseC, overC, _, baseErr, overErr := WorktreeCommitPair(ctx, wt, 0, nil)
			if baseErr != nil || overErr != nil || baseC != wc || overC != wc {
				t.Fatalf("WorktreeCommitPair: base=%s over=%s baseErr=%v overErr=%v", baseC, overC, baseErr, overErr)
			}

			privIdx, done, err := WorktreeIndex(ctx, wt, 0)
			if err != nil {
				t.Fatalf("WorktreeIndex: %v", err)
			}
			defer done()
			diffCmd := exec.Command("git", "--no-optional-locks", "-c", "index.sparse=false", "diff", "--name-status", wc)
			diffCmd.Dir = wt
			diffCmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+privIdx)
			if diffOut, err := diffCmd.Output(); err != nil || strings.TrimSpace(string(diffOut)) != "" {
				t.Fatalf("git diff <WorktreeCommit> via WorktreeIndex = %q (err=%v), want empty", diffOut, err)
			}

			// Real .git/index must remain byte-for-byte unchanged.
			if !bytes.Equal(indexBefore, mustReadBytes(t, filepath.Join(wtGitDir, "index"))) {
				t.Fatal("snapshot/WorktreeCommit mutated real .git/index")
			}

			// 3) Restoring CP0 overwrites materialized b/f.txt with "b0\n", and the
			// pre-restore undo checkpoint captures "b-edited\n" so undo recovers it.
			plan, err := svc.PlanRestore(ws.ID, cp0.Checkpoint.ID, "", nil)
			if err != nil {
				t.Fatalf("PlanRestore CP0: %v", err)
			}
			if !slices.Contains(changeRels(plan.Repos[0].Rewrite), "b/f.txt") {
				t.Fatalf("expected materialized b/f.txt in Rewrite, got %+v", plan.Repos[0].Rewrite)
			}
			res, err := svc.Restore(ws.ID, cp0.Checkpoint.ID, "", nil, confirmPlan(plan, false))
			if err != nil {
				t.Fatalf("Restore CP0: %v", err)
			}
			if len(res.Failed) != 0 {
				t.Fatalf("Restore CP0 failed: %+v", res.Failed)
			}
			if got := readFile(t, filepath.Join(wt, "b/f.txt")); got != "b0\n" {
				t.Fatalf("after Restore CP0, b/f.txt = %q, want b0", got)
			}
			if got := gitRun(t, wt, "show", res.PreCheckpoint.Repos[0].Tree+":b/f.txt"); got != "b-edited" {
				t.Fatalf("pre-restore undo checkpoint lost b-edited: got %q", got)
			}
			undoPlan, err := svc.PlanRestore(ws.ID, res.PreCheckpoint.ID, "", nil)
			if err != nil {
				t.Fatalf("PlanRestore undo: %v", err)
			}
			undoRes, err := svc.Restore(ws.ID, res.PreCheckpoint.ID, "", nil, confirmPlan(undoPlan, false))
			if err != nil || len(undoRes.Failed) != 0 {
				t.Fatalf("Restore undo: res=%+v err=%v", undoRes, err)
			}
			if got := readFile(t, filepath.Join(wt, "b/f.txt")); got != "b-edited\n" {
				t.Fatalf("after undo restore, b/f.txt = %q, want b-edited", got)
			}
		})
	}
}

// Regression for checkpoints-restore-fails-and-materializes-sparse-out-of-cone-drift:
// after HEAD advances with out-of-cone additions, modifications, and deletions,
// PlanRestore and Restore (both with and without ResetIndex) must not list
// phantom out-of-cone deletions, must not materialize out-of-cone files onto
// disk, must preserve CE_SKIP_WORKTREE / sparse-index state, and must not fail
// resetIndex with Git pathspec errors or bogus unconfirmed index failures.
func TestRestoreSparseCheckoutAfterHeadDrift(t *testing.T) {
	for _, mode := range sparseModes {
		t.Run(mode.name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			repo := filepath.Join(base, "repo")
			initRepo(t, repo, map[string]string{
				"a/f.txt":   "a1\n",
				"a/del.txt": "adel\n",
				"b/f.txt":   "b1\n",
				"b/del.txt": "bdel\n",
			})

			wt := filepath.Join(base, "wt")
			gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "drift-"+mode.name, wt, "HEAD")
			mode.init(t, wt)
			gitRun(t, wt, "checkout", "-q", "HEAD")

			store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
			_, ws, err := store.CreateProject("sparse-drift", wt)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := New(Options{Store: store})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()

			cp1, err := svc.Create(ws.ID, TriggerManual, "at C1", "")
			if err != nil {
				t.Fatalf("Create CP1: %v", err)
			}

			// Advance main to C2: in-cone and out-of-cone modify/add/delete.
			writeFile(t, filepath.Join(repo, "a/f.txt"), "a2\n")
			writeFile(t, filepath.Join(repo, "a/new.txt"), "anew\n")
			gitRun(t, repo, "rm", "-q", "a/del.txt")
			writeFile(t, filepath.Join(repo, "b/f.txt"), "b2\n")
			writeFile(t, filepath.Join(repo, "b/new.txt"), "bnew\n")
			gitRun(t, repo, "rm", "-q", "b/del.txt")
			gitRun(t, repo, "add", "-A")
			gitRun(t, repo, "commit", "-qm", "C2")
			gitRun(t, wt, "merge", "-q", "--ff-only", "main")

			if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("b/ should be absent after ff-only merge: %v", err)
			}

			plan, err := svc.PlanRestore(ws.ID, cp1.Checkpoint.ID, "", nil)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			rp := plan.Repos[0]
			if got := changeRels(rp.Rewrite); !slices.Equal(got, []string{"a/del.txt", "a/f.txt"}) {
				t.Fatalf("Rewrite = %v, want [a/del.txt a/f.txt]", got)
			}
			if got := changeRels(rp.Delete); !slices.Equal(got, []string{"a/new.txt"}) {
				t.Fatalf("Delete = %v, want [a/new.txt]", got)
			}
			if got := stagedRels(rp.Staged); !slices.Equal(got, []string{"a/del.txt", "a/f.txt", "a/new.txt"}) {
				t.Fatalf("Staged = %v, want [a/del.txt a/f.txt a/new.txt]", got)
			}

			// 1) Restore with ResetIndex: false.
			res, err := svc.Restore(ws.ID, cp1.Checkpoint.ID, "", nil, confirmPlan(plan, false))
			if err != nil {
				t.Fatalf("Restore (ResetIndex=false): %v", err)
			}
			if len(res.Failed) != 0 {
				t.Fatalf("Restore (ResetIndex=false) failures: %+v", res.Failed)
			}
			if got := readFile(t, filepath.Join(wt, "a/f.txt")); got != "a1\n" {
				t.Fatalf("a/f.txt = %q, want a1", got)
			}
			if got := readFile(t, filepath.Join(wt, "a/del.txt")); got != "adel\n" {
				t.Fatalf("a/del.txt = %q, want adel", got)
			}
			if _, err := os.Stat(filepath.Join(wt, "a/new.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a/new.txt should be deleted: %v", err)
			}
			if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("out-of-cone b/ was materialized on disk: %v", err)
			}
			lsAfter := gitRun(t, wt, "--no-optional-locks", "ls-files", "-v")
			if !strings.Contains(lsAfter, "S b/f.txt") || !strings.Contains(lsAfter, "S b/new.txt") {
				t.Fatalf("CE_SKIP_WORKTREE lost after Restore (ResetIndex=false):\n%s", lsAfter)
			}
			if mode.name == "sparse-index" {
				if se := gitRun(t, wt, "--no-optional-locks", "ls-files", "--sparse"); !strings.Contains(se, "b/") {
					t.Fatalf("collapsed sparse-index entry b/ was expanded:\n%s", se)
				}
			}

			// 2) Reset back to C2 and restore with ResetIndex: true.
			gitRun(t, wt, "reset", "-q", "--hard", "HEAD")
			if err := os.Remove(filepath.Join(wt, "a/del.txt")); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			plan2, err := svc.PlanRestore(ws.ID, cp1.Checkpoint.ID, "", nil)
			if err != nil {
				t.Fatalf("PlanRestore 2: %v", err)
			}
			res2, err := svc.Restore(ws.ID, cp1.Checkpoint.ID, "", nil, confirmPlan(plan2, true))
			if err != nil {
				t.Fatalf("Restore (ResetIndex=true): %v", err)
			}
			if len(res2.Failed) != 0 {
				t.Fatalf("Restore (ResetIndex=true) failures: %+v", res2.Failed)
			}
			if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("out-of-cone b/ was materialized on disk after ResetIndex=true: %v", err)
			}
			lsAfter2 := gitRun(t, wt, "--no-optional-locks", "ls-files", "-v")
			if !strings.Contains(lsAfter2, "S b/f.txt") || !strings.Contains(lsAfter2, "S b/new.txt") {
				t.Fatalf("CE_SKIP_WORKTREE lost after Restore (ResetIndex=true):\n%s", lsAfter2)
			}
			if st := status(t, wt); strings.Contains(st, "b/") {
				t.Fatalf("git status unexpectedly dirty in out-of-cone b/:\n%s", st)
			}

			// 3) Pure out-of-cone HEAD drift produces an empty restore plan and no-op Restore.
			gitRun(t, wt, "reset", "-q", "--hard", "HEAD")
			if err := os.Remove(filepath.Join(wt, "a/del.txt")); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			cp2, err := svc.Create(ws.ID, TriggerManual, "at C2", "")
			if err != nil {
				t.Fatalf("Create CP2: %v", err)
			}
			writeFile(t, filepath.Join(repo, "b/f.txt"), "b3\n")
			writeFile(t, filepath.Join(repo, "b/only-out.txt"), "out3\n")
			gitRun(t, repo, "rm", "-q", "b/new.txt")
			gitRun(t, repo, "add", "-A")
			gitRun(t, repo, "commit", "-qm", "C3 out-of-cone only")
			gitRun(t, wt, "merge", "-q", "--ff-only", "main")

			plan3, err := svc.PlanRestore(ws.ID, cp2.Checkpoint.ID, "", nil)
			if err != nil {
				t.Fatalf("PlanRestore C2->C3: %v", err)
			}
			if plan3.Files != 0 || plan3.Staged != 0 || !plan3.HeadMoved {
				t.Fatalf("pure out-of-cone drift plan: Files=%d Staged=%d HeadMoved=%v repos=%+v", plan3.Files, plan3.Staged, plan3.HeadMoved, plan3.Repos)
			}
			res3, err := svc.Restore(ws.ID, cp2.Checkpoint.ID, "", nil, confirmPlan(plan3, true))
			if err != nil || !res3.Empty || len(res3.Failed) != 0 {
				t.Fatalf("pure out-of-cone drift Restore: res=%+v err=%v", res3, err)
			}
		})
	}
}

// Explicitly staged out-of-cone changes (e.g. git cherry-pick --no-commit) are
// Carried relative to HEAD, so ResetIndex=true must reset them using
// --ignore-skip-worktree-bits and preserve CE_SKIP_WORKTREE on restored absent
// index entries without materializing b/ or leaving false " D b/..." deletions.
func TestRestoreSparseCheckoutExplicitlyStagedOutOfConeResetIndex(t *testing.T) {
	for _, mode := range sparseModes[:2] { // cone and sparse-index
		t.Run(mode.name, func(t *testing.T) {
			base := t.TempDir()
			t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
			repo := filepath.Join(base, "repo")
			initRepo(t, repo, map[string]string{
				"a/f.txt":   "a1\n",
				"b/f.txt":   "b1\n",
				"b/del.txt": "bdel\n",
				"b/g*.txt":  "glob1\n",
			})
			c1 := gitRun(t, repo, "rev-parse", "HEAD")

			writeFile(t, filepath.Join(repo, "a/f.txt"), "a2\n")
			writeFile(t, filepath.Join(repo, "b/f.txt"), "b2\n")
			writeFile(t, filepath.Join(repo, "b/g*.txt"), "glob2\n")
			writeFile(t, filepath.Join(repo, "b/new.txt"), "bnew\n")
			gitRun(t, repo, "rm", "-q", "b/del.txt")
			gitRun(t, repo, "add", "-A")
			gitRun(t, repo, "commit", "-qm", "C2")
			c2 := gitRun(t, repo, "rev-parse", "HEAD")

			wt := filepath.Join(base, "wt")
			gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "cp-"+mode.name, wt, c1)
			mode.init(t, wt)
			gitRun(t, wt, "checkout", "-q", "HEAD")

			store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
			_, ws, err := store.CreateProject("sparse-cherry", wt)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := New(Options{Store: store})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()

			cp1, err := svc.Create(ws.ID, TriggerManual, "clean C1", "")
			if err != nil {
				t.Fatalf("Create CP1: %v", err)
			}

			gitRun(t, wt, "cherry-pick", "--no-commit", c2)
			if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("b/ should stay absent during sparse cherry-pick --no-commit: %v", err)
			}

			plan, err := svc.PlanRestore(ws.ID, cp1.Checkpoint.ID, "", nil)
			if err != nil {
				t.Fatalf("PlanRestore: %v", err)
			}
			rp := plan.Repos[0]
			if got := changeRels(rp.Rewrite); !slices.Equal(got, []string{"a/f.txt"}) {
				t.Fatalf("Rewrite = %v, want [a/f.txt]", got)
			}
			if len(rp.Delete) != 0 {
				t.Fatalf("Delete = %v, want empty", rp.Delete)
			}
			wantStaged := []string{"a/f.txt", "b/del.txt", "b/f.txt", "b/g*.txt", "b/new.txt"}
			if got := stagedRels(rp.Staged); !slices.Equal(got, wantStaged) {
				t.Fatalf("Staged = %v, want %v", got, wantStaged)
			}
			for _, sc := range rp.Staged {
				if !sc.Carried {
					t.Errorf("expected Carried=true for %s", sc.Rel)
				}
			}

			res, err := svc.Restore(ws.ID, cp1.Checkpoint.ID, "", nil, confirmPlan(plan, true))
			if err != nil {
				t.Fatalf("Restore (ResetIndex=true): %v", err)
			}
			if len(res.Failed) != 0 {
				t.Fatalf("Restore (ResetIndex=true) failures: %+v", res.Failed)
			}
			if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("out-of-cone b/ was materialized: %v", err)
			}
			if st := status(t, wt); st != "" {
				t.Fatalf("expected clean status after resetting staged cherry-pick, got:\n%s", st)
			}
			ls := gitRun(t, wt, "--no-optional-locks", "ls-files", "-v")
			for _, want := range []string{"H a/f.txt", "S b/del.txt", "S b/f.txt", "S b/g*.txt"} {
				if !strings.Contains(ls, want) {
					t.Errorf("expected %q in ls-files -v:\n%s", want, ls)
				}
			}
			if strings.Contains(ls, "b/new.txt") {
				t.Errorf("b/new.txt should have been removed from index:\n%s", ls)
			}
		})
	}
}

// Restoring a checkpoint that recorded an out-of-cone untracked file must still
// recover that file if the user deleted it from disk (not conflated with
// sparse-tracked HEAD-drift deletions).
func TestRestoreSparseCheckoutRecoversDeletedUntrackedOutOfConeFile(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	repo := filepath.Join(base, "repo")
	initRepo(t, repo, map[string]string{"a/f.txt": "a1\n", "b/tracked.txt": "b1\n"})

	wt := filepath.Join(base, "wt")
	gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "untracked-out", wt, "HEAD")
	sparseModes[0].init(t, wt)
	gitRun(t, wt, "checkout", "-q", "HEAD")

	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	_, ws, err := store.CreateProject("sparse-untracked", wt)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(Options{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	writeFile(t, filepath.Join(wt, "b/user-note.txt"), "important\n")
	cp, err := svc.Create(ws.ID, TriggerManual, "with untracked out-of-cone", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(wt, "b")); err != nil {
		t.Fatal(err)
	}

	plan, err := svc.PlanRestore(ws.ID, cp.Checkpoint.ID, "", nil)
	if err != nil {
		t.Fatalf("PlanRestore: %v", err)
	}
	if got := changeRels(plan.Repos[0].Rewrite); !slices.Equal(got, []string{"b/user-note.txt"}) {
		t.Fatalf("Rewrite = %v, want [b/user-note.txt]", got)
	}
	res, err := svc.Restore(ws.ID, cp.Checkpoint.ID, "", nil, confirmPlan(plan, false))
	if err != nil || len(res.Failed) != 0 {
		t.Fatalf("Restore: res=%+v err=%v", res, err)
	}
	if got := readFile(t, filepath.Join(wt, "b/user-note.txt")); got != "important\n" {
		t.Fatalf("b/user-note.txt = %q, want important", got)
	}
	if _, err := os.Stat(filepath.Join(wt, "b/tracked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("out-of-cone tracked b/tracked.txt should remain absent: %v", err)
	}
}

// Regression for Git 2.39.5 SIGSEGV when WorktreeIndex / Snapshot run on a
// --cone --sparse-index worktree whose out-of-cone directory contains ONLY an
// untracked file (no materialized tracked files in that directory).
func TestSparseIndexUntrackedOnlyOutOfConeSnapshotAndWorktreeIndex(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	repo := filepath.Join(base, "repo")
	initRepo(t, repo, map[string]string{
		"a/f.txt":          "a1\n",
		"b/tracked.txt":    "b1\n",
		"b/sub/nested.txt": "sub1\n",
	})

	wt := filepath.Join(base, "wt")
	gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "sparse-untracked-only", wt, "HEAD")
	sparseModes[1].init(t, wt) // --cone --sparse-index
	gitRun(t, wt, "checkout", "-q", "HEAD")

	if se := gitRun(t, wt, "--no-optional-locks", "ls-files", "--sparse"); !strings.Contains(se, "b/") {
		t.Fatalf("expected collapsed sparse-index entry b/, got:\n%s", se)
	}

	// Materialize ONLY an untracked file under out-of-cone b/, leaving all
	// tracked files in b/ absent on disk.
	writeFile(t, filepath.Join(wt, "b/new.txt"), "new-only\n")
	if _, err := os.Stat(filepath.Join(wt, "b/tracked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("b/tracked.txt should remain absent: %v", err)
	}

	wtGitDir := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
	indexBefore := mustReadBytes(t, filepath.Join(wtGitDir, "index"))

	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	_, ws, err := store.CreateProject("sparse-untracked-only", wt)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := New(Options{Store: store})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()

	// 1) Checkpoint Snapshot (add --sparse -A + write-tree) captures b/new.txt
	// while preserving absent CE_SKIP_WORKTREE entries under b/.
	cp, err := svc.Create(ws.ID, TriggerManual, "untracked-only out-of-cone", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	tree := cp.Checkpoint.Repos[0].Tree
	for p, want := range map[string]string{
		"a/f.txt":          "a1",
		"b/new.txt":        "new-only",
		"b/tracked.txt":    "b1",
		"b/sub/nested.txt": "sub1",
	} {
		if got := gitRun(t, wt, "show", tree+":"+p); got != want {
			t.Errorf("Snapshot tree %s = %q, want %q", p, got, want)
		}
	}

	// 2) WorktreeCommit + WorktreeIndex (add --sparse -N) must succeed without
	// crashing and produce an empty diff against the working tree.
	ctx := context.Background()
	wc, _, err := WorktreeCommit(ctx, wt, 0, nil)
	if err != nil {
		t.Fatalf("WorktreeCommit: %v", err)
	}
	if got := gitRun(t, wt, "show", wc+":b/new.txt"); got != "new-only" {
		t.Fatalf("WorktreeCommit b/new.txt = %q, want new-only", got)
	}
	privIdx, done, err := WorktreeIndex(ctx, wt, 0)
	if err != nil {
		t.Fatalf("WorktreeIndex: %v", err)
	}
	defer done()
	diffCmd := exec.Command("git", "--no-optional-locks", "-c", "index.sparse=false", "diff", "--name-status", wc)
	diffCmd.Dir = wt
	diffCmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+privIdx)
	if diffOut, err := diffCmd.CombinedOutput(); err != nil || strings.TrimSpace(string(diffOut)) != "" {
		t.Fatalf("git diff <WorktreeCommit> via WorktreeIndex = %q (err=%v), want empty", diffOut, err)
	}

	// Real .git/index must stay byte-for-byte untouched.
	if !bytes.Equal(indexBefore, mustReadBytes(t, filepath.Join(wtGitDir, "index"))) {
		t.Fatal("Snapshot/WorktreeIndex mutated real .git/index")
	}
}

// Restoring a checkpoint that captured out-of-cone tracked edits (both unstaged
// and staged) after `git reset --hard && git sparse-checkout reapply` must
// recover those edits onto disk (and into the index when ResetIndex=true) and
// clear CE_SKIP_WORKTREE on paths materialized onto disk, both at the same HEAD
// and after an unrelated in-cone commit (while still ignoring pure HEAD drift
// on untouched absent out-of-cone paths).
func TestRestoreSparseCheckoutRecoversCheckpointOutOfConeEditsAfterReapply(t *testing.T) {
	for _, mode := range sparseModes {
		t.Run(mode.name, func(t *testing.T) {
			for _, staged := range []bool{false, true} {
				caseName := "unstaged"
				if staged {
					caseName = "staged"
				}
				t.Run(caseName, func(t *testing.T) {
					for _, advanceHead := range []bool{false, true} {
						headName := "same-head"
						if advanceHead {
							headName = "after-in-cone-commit"
						}
						t.Run(headName, func(t *testing.T) {
							base := t.TempDir()
							t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
							t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
							repo := filepath.Join(base, "repo")
							initRepo(t, repo, map[string]string{
								"a/f.txt":         "a1\n",
								"b/f.txt":         "b1\n",
								"b/untouched.txt": "u1\n",
							})

							wt := filepath.Join(base, "wt")
							gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "recover-"+mode.name+"-"+caseName+"-"+headName, wt, "HEAD")
							mode.init(t, wt)
							gitRun(t, wt, "checkout", "-q", "HEAD")

							store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
							_, ws, err := store.CreateProject("sparse-recover", wt)
							if err != nil {
								t.Fatal(err)
							}
							svc, err := New(Options{Store: store})
							if err != nil {
								t.Fatal(err)
							}
							defer svc.Close()

							// Materialize and edit out-of-cone tracked b/f.txt.
							writeFile(t, filepath.Join(wt, "b/f.txt"), "b-edited\n")
							if staged {
								gitRun(t, wt, "add", "--sparse", "b/f.txt")
								writeFile(t, filepath.Join(wt, "b/new.txt"), "b-new\n")
								gitRun(t, wt, "add", "--sparse", "b/new.txt")
							}
							cp1, err := svc.Create(ws.ID, TriggerManual, "out-of-cone edit", "")
							if err != nil {
								t.Fatalf("Create CP1: %v", err)
							}

							// Revert & re-sparsify so b/ is absent on disk with CE_SKIP_WORKTREE.
							gitRun(t, wt, "reset", "-q", "--hard", "HEAD")
							if err := os.RemoveAll(filepath.Join(wt, "b")); err != nil {
								t.Fatal(err)
							}
							gitRun(t, wt, "sparse-checkout", "reapply")

							if advanceHead {
								// Commit an unrelated in-cone edit AND an untouched out-of-cone
								// pure-HEAD-drift edit on main, then fast-forward wt.
								writeFile(t, filepath.Join(repo, "a/f.txt"), "a2\n")
								writeFile(t, filepath.Join(repo, "b/untouched.txt"), "u2\n")
								gitRun(t, repo, "add", "-A")
								gitRun(t, repo, "commit", "-qm", "C2")
								gitRun(t, wt, "merge", "-q", "--ff-only", "main")
							}

							if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
								t.Fatalf("b/ should be absent before Restore: %v", err)
							}
							lsBefore := gitRun(t, wt, "--no-optional-locks", "-c", "core.sparseCheckout=false", "ls-files", "-v")
							if !strings.Contains(lsBefore, "S b/f.txt") || !strings.Contains(lsBefore, "S b/untouched.txt") {
								t.Fatalf("expected S b/f.txt and S b/untouched.txt before Restore, got:\n%s", lsBefore)
							}

							plan, err := svc.PlanRestore(ws.ID, cp1.Checkpoint.ID, "", nil)
							if err != nil {
								t.Fatalf("PlanRestore: %v", err)
							}
							rp := plan.Repos[0]

							var wantRewrite []string
							if advanceHead {
								wantRewrite = append(wantRewrite, "a/f.txt")
							}
							wantRewrite = append(wantRewrite, "b/f.txt")
							if staged {
								wantRewrite = append(wantRewrite, "b/new.txt")
							}
							if got := changeRels(rp.Rewrite); !slices.Equal(got, wantRewrite) {
								t.Fatalf("Rewrite = %v, want %v", got, wantRewrite)
							}
							if len(rp.Delete) != 0 {
								t.Fatalf("Delete = %v, want empty", rp.Delete)
							}

							var wantStaged []string
							if advanceHead {
								wantStaged = append(wantStaged, "a/f.txt")
							}
							if staged {
								wantStaged = append(wantStaged, "b/f.txt", "b/new.txt")
							}
							if got := stagedRels(rp.Staged); !slices.Equal(got, wantStaged) {
								t.Fatalf("Staged = %v, want %v", got, wantStaged)
							}

							res, err := svc.Restore(ws.ID, cp1.Checkpoint.ID, "", nil, confirmPlan(plan, staged))
							if err != nil {
								t.Fatalf("Restore: %v", err)
							}
							if len(res.Failed) != 0 {
								t.Fatalf("Restore failures: %+v", res.Failed)
							}
							if got := readFile(t, filepath.Join(wt, "b/f.txt")); got != "b-edited\n" {
								t.Fatalf("b/f.txt = %q, want b-edited", got)
							}
							if advanceHead {
								if got := readFile(t, filepath.Join(wt, "a/f.txt")); got != "a1\n" {
									t.Fatalf("a/f.txt = %q, want a1", got)
								}
							}
							if _, err := os.Stat(filepath.Join(wt, "b/untouched.txt")); !errors.Is(err, os.ErrNotExist) {
								t.Fatalf("untouched out-of-cone b/untouched.txt should remain absent: %v", err)
							}

							// CE_SKIP_WORKTREE must be cleared on materialized b/f.txt (and b/new.txt),
							// while untouched absent b/untouched.txt keeps S.
							lsAfter := gitRun(t, wt, "--no-optional-locks", "-c", "core.sparseCheckout=false", "ls-files", "-v")
							if !strings.Contains(lsAfter, "H b/f.txt") {
								t.Fatalf("expected H b/f.txt (CE_SKIP_WORKTREE cleared) after Restore, got:\n%s", lsAfter)
							}
							if !strings.Contains(lsAfter, "S b/untouched.txt") {
								t.Fatalf("expected S b/untouched.txt preserved after Restore, got:\n%s", lsAfter)
							}
							if staged {
								if got := readFile(t, filepath.Join(wt, "b/new.txt")); got != "b-new\n" {
									t.Fatalf("b/new.txt = %q, want b-new", got)
								}
								if !strings.Contains(lsAfter, "H b/new.txt") {
									t.Fatalf("expected H b/new.txt after staged Restore, got:\n%s", lsAfter)
								}
								if got := gitRun(t, wt, "show", ":b/f.txt"); got != "b-edited" {
									t.Fatalf("staged :b/f.txt = %q, want b-edited", got)
								}
								if got := gitRun(t, wt, "show", ":b/new.txt"); got != "b-new" {
									t.Fatalf("staged :b/new.txt = %q, want b-new", got)
								}
							}
							stCmd := exec.Command("git", "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=all")
							stCmd.Dir = wt
							stOut, err := stCmd.CombinedOutput()
							if err != nil {
								t.Fatalf("git status: %v\n%s", err, stOut)
							}
							stLines := strings.Split(strings.TrimRight(string(stOut), "\n"), "\n")
							if slices.ContainsFunc(stLines, func(l string) bool { return strings.Contains(l, "b/untouched.txt") }) {
								t.Fatalf("unexpected status on b/untouched.txt:\n%s", stOut)
							}
							if staged {
								if !slices.Contains(stLines, "M  b/f.txt") || !slices.Contains(stLines, "A  b/new.txt") {
									t.Fatalf("expected staged M/A for b/f.txt and b/new.txt, got:\n%s", stOut)
								}
							} else {
								if !slices.Contains(stLines, " M b/f.txt") {
									t.Fatalf("expected unstaged M for b/f.txt, got:\n%s", stOut)
								}
							}
						})
					}
				})
			}
		})
	}
}

// Regression for Git 2.39.5 --cone --sparse-index: restoring a staged
// out-of-cone addition (Status == "A", absent from the checkpoint index) or
// staged out-of-cone deletion (Status == "D") via Restore(..., ResetIndex:true)
// and per-file restoreStagedOne must succeed even when the out-of-cone
// directory is collapsed in the sparse index, without materializing it or
// leaving false working-tree deletions.
func TestRestoreSparseIndexStagedOutOfConeAddAndDeleteResetIndex(t *testing.T) {
	setup := func(t *testing.T) (repo, wt string, svc *Service, wsID string, cp0 Checkpoint, cAdd, cDel string) {
		t.Helper()
		base := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
		repo = filepath.Join(base, "repo")
		initRepo(t, repo, map[string]string{
			"a/f.txt":    "a1\n",
			"b/f.txt":    "b1\n",
			"b/del.txt":  "bdel\n",
			"c/only.txt": "conly\n",
		})
		c1 := gitRun(t, repo, "rev-parse", "HEAD")

		gitRun(t, repo, "checkout", "-q", "-b", "add-out", c1)
		writeFile(t, filepath.Join(repo, "b/added.txt"), "badded\n")
		gitRun(t, repo, "add", "b/added.txt")
		gitRun(t, repo, "commit", "-qm", "add out-of-cone")
		cAdd = gitRun(t, repo, "rev-parse", "HEAD")

		gitRun(t, repo, "checkout", "-q", "-b", "del-out", c1)
		gitRun(t, repo, "rm", "-q", "b/del.txt", "c/only.txt")
		gitRun(t, repo, "commit", "-qm", "delete out-of-cone")
		cDel = gitRun(t, repo, "rev-parse", "HEAD")

		wt = filepath.Join(base, "wt")
		gitRun(t, repo, "worktree", "add", "-q", "--no-checkout", "-b", "sparse-wt", wt, c1)
		sparseModes[1].init(t, wt) // --cone --sparse-index
		gitRun(t, wt, "checkout", "-q", "HEAD")

		store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
		_, ws, err := store.CreateProject("sparse-index-staged", wt)
		if err != nil {
			t.Fatal(err)
		}
		svc, err = New(Options{Store: store})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(svc.Close)

		res, err := svc.Create(ws.ID, TriggerManual, "clean C1", "")
		if err != nil {
			t.Fatalf("Create cp0: %v", err)
		}
		return repo, wt, svc, ws.ID, res.Checkpoint, cAdd, cDel
	}

	t.Run("staged-out-of-cone-addition", func(t *testing.T) {
		_, wt, svc, wsID, cp0, cAdd, _ := setup(t)

		gitRun(t, wt, "cherry-pick", "--no-commit", cAdd)
		if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("b/ should remain absent after cherry-pick --no-commit: %v", err)
		}
		if se := gitRun(t, wt, "--no-optional-locks", "ls-files", "--sparse"); !strings.Contains(se, "b/") {
			t.Fatalf("expected collapsed sparse-index entry b/, got:\n%s", se)
		}

		plan, err := svc.PlanRestore(wsID, cp0.ID, "", nil)
		if err != nil {
			t.Fatalf("PlanRestore: %v", err)
		}
		rp := plan.Repos[0]
		if len(rp.Rewrite) != 0 || len(rp.Delete) != 0 {
			t.Fatalf("expected empty worktree plan, got Rewrite=%v Delete=%v", changeRels(rp.Rewrite), changeRels(rp.Delete))
		}
		if got := stagedRels(rp.Staged); !slices.Equal(got, []string{"b/added.txt"}) {
			t.Fatalf("Staged = %v, want [b/added.txt]", got)
		}
		if rp.Staged[0].Status != "A" || !rp.Staged[0].Carried {
			t.Fatalf("Staged[0] = %+v, want Status=A Carried=true", rp.Staged[0])
		}

		res, err := svc.Restore(wsID, cp0.ID, "", nil, confirmPlan(plan, true))
		if err != nil {
			t.Fatalf("Restore (ResetIndex=true): %v", err)
		}
		if len(res.Failed) != 0 {
			t.Fatalf("Restore (ResetIndex=true) failures: %+v", res.Failed)
		}
		if len(res.Unstaged) != 1 || res.Unstaged[0].Rel != "b/added.txt" {
			t.Fatalf("Unstaged = %+v, want [b/added.txt]", res.Unstaged)
		}
		if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("out-of-cone b/ was materialized: %v", err)
		}
		if st := status(t, wt); st != "" {
			t.Fatalf("expected clean status after resetting staged out-of-cone addition, got:\n%s", st)
		}
		ls := gitRun(t, wt, "--no-optional-locks", "-c", "core.sparseCheckout=false", "ls-files", "-v")
		if strings.Contains(ls, "b/added.txt") {
			t.Fatalf("b/added.txt should have been removed from index:\n%s", ls)
		}
		if !strings.Contains(ls, "S b/f.txt") || !strings.Contains(ls, "S b/del.txt") {
			t.Fatalf("expected S b/f.txt and S b/del.txt preserved:\n%s", ls)
		}

		// Also cover the per-file restoreStagedOne fallback on a collapsed sparse-index entry.
		gitRun(t, wt, "cherry-pick", "--no-commit", cAdd)
		gitRun(t, wt, "sparse-checkout", "reapply")
		if se := gitRun(t, wt, "--no-optional-locks", "ls-files", "--sparse"); !strings.Contains(se, "b/") {
			t.Fatalf("expected collapsed sparse-index entry b/ before restoreStagedOne, got:\n%s", se)
		}
		if err := svc.restoreStagedOne(context.Background(), wt, cp0.Repos[0].Index, "b/added.txt"); err != nil {
			t.Fatalf("restoreStagedOne(b/added.txt): %v", err)
		}
		if st := status(t, wt); st != "" {
			t.Fatalf("expected clean status after restoreStagedOne, got:\n%s", st)
		}
	})

	t.Run("staged-out-of-cone-deletion", func(t *testing.T) {
		_, wt, svc, wsID, cp0, _, cDel := setup(t)

		gitRun(t, wt, "cherry-pick", "--no-commit", cDel)
		if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("b/ should remain absent after cherry-pick --no-commit: %v", err)
		}
		if _, err := os.Stat(filepath.Join(wt, "c")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("c/ should remain absent after cherry-pick --no-commit: %v", err)
		}
		if se := gitRun(t, wt, "--no-optional-locks", "ls-files", "--sparse"); !strings.Contains(se, "b/") {
			t.Fatalf("expected collapsed sparse-index entry b/, got:\n%s", se)
		}

		plan, err := svc.PlanRestore(wsID, cp0.ID, "", nil)
		if err != nil {
			t.Fatalf("PlanRestore: %v", err)
		}
		rp := plan.Repos[0]
		if len(rp.Rewrite) != 0 || len(rp.Delete) != 0 {
			t.Fatalf("expected empty worktree plan, got Rewrite=%v Delete=%v", changeRels(rp.Rewrite), changeRels(rp.Delete))
		}
		if got := stagedRels(rp.Staged); !slices.Equal(got, []string{"b/del.txt", "c/only.txt"}) {
			t.Fatalf("Staged = %v, want [b/del.txt c/only.txt]", got)
		}
		for _, sc := range rp.Staged {
			if sc.Status != "D" || !sc.Carried {
				t.Fatalf("Staged entry = %+v, want Status=D Carried=true", sc)
			}
		}

		res, err := svc.Restore(wsID, cp0.ID, "", nil, confirmPlan(plan, true))
		if err != nil {
			t.Fatalf("Restore (ResetIndex=true): %v", err)
		}
		if len(res.Failed) != 0 {
			t.Fatalf("Restore (ResetIndex=true) failures: %+v", res.Failed)
		}
		if len(res.Unstaged) != 2 {
			t.Fatalf("Unstaged = %+v, want 2 entries", res.Unstaged)
		}
		if _, err := os.Stat(filepath.Join(wt, "b")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("out-of-cone b/ was materialized: %v", err)
		}
		if _, err := os.Stat(filepath.Join(wt, "c")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("out-of-cone c/ was materialized: %v", err)
		}
		if st := status(t, wt); st != "" {
			t.Fatalf("expected clean status after resetting staged out-of-cone deletion, got:\n%s", st)
		}
		ls := gitRun(t, wt, "--no-optional-locks", "-c", "core.sparseCheckout=false", "ls-files", "-v")
		for _, want := range []string{"S b/del.txt", "S b/f.txt", "S c/only.txt"} {
			if !strings.Contains(ls, want) {
				t.Errorf("expected %q in ls-files -v:\n%s", want, ls)
			}
		}

		// Also cover restoreStagedOne on a collapsed sparse-index staged deletion.
		gitRun(t, wt, "cherry-pick", "--no-commit", cDel)
		gitRun(t, wt, "sparse-checkout", "reapply")
		if se := gitRun(t, wt, "--no-optional-locks", "ls-files", "--sparse"); !strings.Contains(se, "b/") {
			t.Fatalf("expected collapsed sparse-index entry b/ before restoreStagedOne, got:\n%s", se)
		}
		if err := svc.restoreStagedOne(context.Background(), wt, cp0.Repos[0].Index, "b/del.txt"); err != nil {
			t.Fatalf("restoreStagedOne(b/del.txt): %v", err)
		}
		if got := gitRun(t, wt, "show", ":b/del.txt"); got != "bdel" {
			t.Fatalf("staged :b/del.txt = %q, want bdel", got)
		}
	})
}

// Regression for filterStagedSparseWithState on unborn-branch checkpoints:
// restoring an unborn-branch checkpoint (cpHead == "") with ResetIndex=true
// after advancing to an initial commit under sparse-checkout must treat absent
// out-of-cone files with Status == "A" (absent from both unborn HEAD and
// cpIndex) as pure HEAD drift instead of staging deletions of them, while still
// restoring any out-of-cone entries that were actually staged in the checkpoint.
func TestRestoreSparseCheckoutUnbornCheckpointAfterInitialCommit(t *testing.T) {
	for _, mode := range sparseModes {
		t.Run(mode.name, func(t *testing.T) {
			initUnborn := func(t *testing.T) (repo string, svc *Service, wsID string) {
				t.Helper()
				base := t.TempDir()
				t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
				t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
				repo = filepath.Join(base, "repo")
				if err := os.MkdirAll(repo, 0755); err != nil {
					t.Fatal(err)
				}
				gitRun(t, repo, "init", "-q", "-b", "main")
				gitRun(t, repo, "config", "user.name", "Test")
				gitRun(t, repo, "config", "user.email", "test@example.com")
				mode.init(t, repo)

				store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
				_, ws, err := store.CreateProject("sparse-unborn", repo)
				if err != nil {
					t.Fatal(err)
				}
				svc, err = New(Options{Store: store})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(svc.Close)
				return repo, svc, ws.ID
			}

			t.Run("absent-out-of-cone-only", func(t *testing.T) {
				repo, svc, wsID := initUnborn(t)
				writeFile(t, filepath.Join(repo, "a/f.txt"), "a0\n")

				cp0, err := svc.Create(wsID, TriggerManual, "unborn checkpoint", "")
				if err != nil {
					t.Fatalf("Create cp0: %v", err)
				}
				if got := cp0.Checkpoint.Repos[0].Head; got != "" {
					t.Fatalf("cp0.Head = %q, want empty (unborn)", got)
				}

				// Advance from unborn branch to initial commit including an out-of-cone file.
				writeFile(t, filepath.Join(repo, "a/f.txt"), "a1\n")
				writeFile(t, filepath.Join(repo, "b/out.txt"), "b1\n")
				gitRun(t, repo, "add", "--sparse", "a/f.txt", "b/out.txt")
				gitRun(t, repo, "commit", "-qm", "initial")
				if err := os.RemoveAll(filepath.Join(repo, "b")); err != nil {
					t.Fatal(err)
				}
				gitRun(t, repo, "sparse-checkout", "reapply")
				if _, err := os.Stat(filepath.Join(repo, "b")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("b/ should be absent after reapply: %v", err)
				}

				plan, err := svc.PlanRestore(wsID, cp0.Checkpoint.ID, "", nil)
				if err != nil {
					t.Fatalf("PlanRestore: %v", err)
				}
				rp := plan.Repos[0]
				if got := changeRels(rp.Rewrite); !slices.Equal(got, []string{"a/f.txt"}) {
					t.Fatalf("Rewrite = %v, want [a/f.txt]", got)
				}
				if len(rp.Delete) != 0 {
					t.Fatalf("Delete = %v, want empty", changeRels(rp.Delete))
				}
				if got := stagedRels(rp.Staged); !slices.Equal(got, []string{"a/f.txt"}) {
					t.Fatalf("Staged = %v, want [a/f.txt]", got)
				}

				res, err := svc.Restore(wsID, cp0.Checkpoint.ID, "", nil, confirmPlan(plan, true))
				if err != nil {
					t.Fatalf("Restore (ResetIndex=true): %v", err)
				}
				if len(res.Failed) != 0 {
					t.Fatalf("Restore (ResetIndex=true) failures: %+v", res.Failed)
				}
				if got := readFile(t, filepath.Join(repo, "a/f.txt")); got != "a0\n" {
					t.Fatalf("a/f.txt = %q, want a0", got)
				}
				if _, err := os.Stat(filepath.Join(repo, "b")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("out-of-cone b/ was materialized: %v", err)
				}
				lsAfter := gitRun(t, repo, "--no-optional-locks", "-c", "core.sparseCheckout=false", "ls-files", "-v")
				if !strings.Contains(lsAfter, "S b/out.txt") {
					t.Fatalf("expected S b/out.txt preserved in index, got:\n%s", lsAfter)
				}
				if st := status(t, repo); strings.Contains(st, "b/out.txt") {
					t.Fatalf("unexpected status on absent out-of-cone b/out.txt:\n%s", st)
				}
			})

			t.Run("preserves-staged-out-of-cone", func(t *testing.T) {
				repo, svc, wsID := initUnborn(t)
				writeFile(t, filepath.Join(repo, "a/f.txt"), "a0\n")
				writeFile(t, filepath.Join(repo, "b/cp-staged.txt"), "cp\n")
				gitRun(t, repo, "add", "--sparse", "a/f.txt", "b/cp-staged.txt")

				cp0, err := svc.Create(wsID, TriggerManual, "unborn with staged out-of-cone", "")
				if err != nil {
					t.Fatalf("Create cp0: %v", err)
				}
				if got := cp0.Checkpoint.Repos[0].Head; got != "" {
					t.Fatalf("cp0.Head = %q, want empty (unborn)", got)
				}

				// Advance to initial commit modifying b/cp-staged.txt and adding new absent b/out.txt.
				writeFile(t, filepath.Join(repo, "a/f.txt"), "a1\n")
				writeFile(t, filepath.Join(repo, "b/cp-staged.txt"), "c1\n")
				writeFile(t, filepath.Join(repo, "b/out.txt"), "b1\n")
				gitRun(t, repo, "add", "--sparse", "a/f.txt", "b/cp-staged.txt", "b/out.txt")
				gitRun(t, repo, "commit", "-qm", "initial")
				if err := os.RemoveAll(filepath.Join(repo, "b")); err != nil {
					t.Fatal(err)
				}
				gitRun(t, repo, "sparse-checkout", "reapply")

				plan, err := svc.PlanRestore(wsID, cp0.Checkpoint.ID, "", nil)
				if err != nil {
					t.Fatalf("PlanRestore: %v", err)
				}
				rp := plan.Repos[0]
				if got := changeRels(rp.Rewrite); !slices.Equal(got, []string{"a/f.txt", "b/cp-staged.txt"}) {
					t.Fatalf("Rewrite = %v, want [a/f.txt b/cp-staged.txt]", got)
				}
				if len(rp.Delete) != 0 {
					t.Fatalf("Delete = %v, want empty", changeRels(rp.Delete))
				}
				if got := stagedRels(rp.Staged); !slices.Equal(got, []string{"a/f.txt", "b/cp-staged.txt"}) {
					t.Fatalf("Staged = %v, want [a/f.txt b/cp-staged.txt]", got)
				}

				res, err := svc.Restore(wsID, cp0.Checkpoint.ID, "", nil, confirmPlan(plan, true))
				if err != nil {
					t.Fatalf("Restore (ResetIndex=true): %v", err)
				}
				if len(res.Failed) != 0 {
					t.Fatalf("Restore (ResetIndex=true) failures: %+v", res.Failed)
				}
				if got := readFile(t, filepath.Join(repo, "a/f.txt")); got != "a0\n" {
					t.Fatalf("a/f.txt = %q, want a0", got)
				}
				if got := readFile(t, filepath.Join(repo, "b/cp-staged.txt")); got != "cp\n" {
					t.Fatalf("b/cp-staged.txt = %q, want cp", got)
				}
				if got := gitRun(t, repo, "show", ":b/cp-staged.txt"); got != "cp" {
					t.Fatalf("staged :b/cp-staged.txt = %q, want cp", got)
				}
				if _, err := os.Stat(filepath.Join(repo, "b/out.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("absent out-of-cone b/out.txt was materialized: %v", err)
				}
				lsAfter := gitRun(t, repo, "--no-optional-locks", "-c", "core.sparseCheckout=false", "ls-files", "-v")
				if !strings.Contains(lsAfter, "H b/cp-staged.txt") {
					t.Fatalf("expected H b/cp-staged.txt after Restore, got:\n%s", lsAfter)
				}
				if !strings.Contains(lsAfter, "S b/out.txt") {
					t.Fatalf("expected S b/out.txt preserved in index, got:\n%s", lsAfter)
				}
				st := status(t, repo)
				if strings.Contains(st, "b/out.txt") {
					t.Fatalf("unexpected status on absent out-of-cone b/out.txt:\n%s", st)
				}
				if !strings.Contains(st, "M  b/cp-staged.txt") {
					t.Fatalf("expected staged M on b/cp-staged.txt, got:\n%s", st)
				}
			})
		})
	}
}
