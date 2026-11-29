package worktrees

import (
	"os"
	"path/filepath"
	"testing"
)

// W-08: a branch squash-merged into the base is not an ancestor of it, so it
// reads as unmerged. When the base already has every file the branch changed,
// exactly as the branch has it, the row says 「可能已 squash 合入」; it is
// still never safe to delete without force.
func TestSquashMergedBranchIsHintedNotSafe(t *testing.T) {
	f := newFixture(t)
	squashed := f.add("squashed")
	f.commit("squashed", "s1.txt", "one\n")
	f.commit("squashed", "s2.txt", "two\n")
	// A file named like a glob: compared as that one file, not as a pattern
	// that also matches m.txt (which differs between this branch and main).
	f.commit("squashed", "*.txt", "star\n")
	moved := f.add("moved")
	f.commit("moved", "m.txt", "branch\n")
	open := f.add("open")
	f.commit("open", "o.txt", "only here\n")
	// Squash both branches into main; main then changes m.txt again.
	git(t, f.repo, "merge", "-q", "--squash", "squashed")
	git(t, f.repo, "commit", "-qm", "squash squashed")
	git(t, f.repo, "merge", "-q", "--squash", "moved")
	git(t, f.repo, "commit", "-qm", "squash moved")
	if err := os.WriteFile(filepath.Join(f.repo, "m.txt"), []byte("main moved on\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "commit", "-qam", "later")
	res := f.listed(t)
	for _, c := range []struct {
		path   string
		squash bool
	}{{squashed, true}, {moved, false}, {open, false}} {
		e := entryOf(t, res, c.path)
		if e.SquashMerged != c.squash || e.Merged || e.Safe {
			t.Errorf("%s: squash %v merged %v safe %v, want squash %v", filepath.Base(c.path), e.SquashMerged, e.Merged, e.Safe, c.squash)
		}
	}
}
