package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"loom/internal/discover"
)

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@x", "-c", "user.name=t"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// W-03: every Store read relabels every saved root. An unchanged checkout
// must not be inspected again, and a changed one must be.
func TestLabelsReuseInspectionUntilTheCheckoutChanges(t *testing.T) {
	calls := 0
	inspect = func(p string) (discover.Checkout, error) { calls++; return discover.Inspect(p) }
	t.Cleanup(func() { inspect = discover.Inspect })
	base, _ := filepath.EvalSymlinks(t.TempDir())
	var roots []Root
	for _, n := range []string{"a", "b", "c"} {
		m := filepath.Join(base, n, "main")
		os.MkdirAll(m, 0o700)
		gitIn(t, m, "init", "-q")
		gitIn(t, m, "commit", "-q", "--allow-empty", "-m", "x")
		roots = append(roots, Root{Path: m})
	}
	first := LabelManualRoots(roots)
	if calls != 3 {
		t.Fatalf("first labeling inspected %d", calls)
	}
	calls = 0
	LabelManualRoots(roots)
	if calls != 0 {
		t.Fatalf("unchanged checkouts inspected again: %d", calls)
	}
	// The first worktree turns a repo into a main checkout (its label changes).
	gitIn(t, roots[0].Path, "worktree", "add", "-q", "-b", "w", filepath.Join(base, "a", "worktrees", "w"))
	// A re-created repository is a different checkout.
	os.RemoveAll(filepath.Join(roots[1].Path, ".git"))
	again := LabelManualRoots(roots)
	if calls != 1 && calls != 2 {
		t.Fatalf("changed checkouts re-inspected %d times", calls)
	}
	if first[0].Kind != "repo" || again[0].Kind != "main" || again[1].Kind == first[1].Kind && again[1].Repo == first[1].Repo {
		t.Fatalf("labels did not follow the change: %+v → %+v", first[:2], again[:2])
	}
}
