package review

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/gitx"
)

// TestSparseWorktreeReviewSeesNoPhantomChanges: in a partial checkout the
// files outside the directory set are not on disk, but they are not deleted
// either — the worktree comparison and the unchanged-file list read the
// repository's index, not the missing files.
func TestSparseWorktreeReviewSeesNoPhantomChanges(t *testing.T) {
	isolate(t)
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	for _, d := range []string{"src", "other"} {
		write(t, filepath.Join(repo, d, "file.txt"), d+"\n")
	}
	run(t, repo, "init", "-q", "-b", "main")
	run(t, repo, "add", "-A")
	run(t, repo, "commit", "-qm", "base")
	wt := filepath.Join(base, "wt")
	if err := gitx.AddWorktree(context.Background(), repo, wt, []string{"-b", "feat", wt, "HEAD"}, []string{"src"}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := Resolve(ctx, wt, Spec{Kind: KindWorktree})
	if err != nil {
		t.Fatal(err)
	}
	files, totals, err := Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 || totals.Files != 0 {
		t.Fatalf("a fresh partial checkout has changes: %+v %+v", files, totals)
	}
	unchanged, err := Unchanged(ctx, c, files)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(unchanged, ",")
	if !strings.Contains(joined, "other/file.txt") || !strings.Contains(joined, "src/file.txt") {
		t.Fatalf("unchanged files: %v", unchanged)
	}
	// A real edit inside the set is the only change; nothing outside appears.
	write(t, filepath.Join(wt, "src", "file.txt"), "changed\n")
	files, _, err = Files(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "src/file.txt" || files[0].Status != "M" {
		t.Fatalf("files: %+v", files)
	}
}
