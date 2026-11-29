package worktreesetup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSparseCheckoutWithSharedPathOutsideTheSet fixes the interaction of the
// two independent features: the sparse set decides which *tracked* files git
// checks out, while a configured shared path is an explicit, untracked
// materialisation afterwards. A shared directory outside the set still appears
// (its parents are created), the tracked files outside the set stay absent, the
// link is exempt from the worktree's change/ignored counts, and removal
// detaches only the link.
func TestSparseCheckoutWithSharedPathOutsideTheSet(t *testing.T) {
	testEnv(t)
	repo := testRepo(t)
	writeFile(t, filepath.Join(repo, ".gitignore"), "vendor/\n")
	writeFile(t, filepath.Join(repo, "src", "main.go"), "package main\n")
	writeFile(t, filepath.Join(repo, "docs", "readme.md"), "# readme\n")
	gitRun(t, repo, "add", "-A")
	gitRun(t, repo, "commit", "-qm", "dirs")
	// Untracked and ignored: the only content a shared link may point at.
	writeFile(t, filepath.Join(repo, "docs", "vendor", "lib.txt"), "dep\n")

	wt := filepath.Join(t.TempDir(), "sparse-shared")
	gitRun(t, repo, "worktree", "add", "--no-checkout", "-q", "-b", "feat/sparse-shared", wt)
	gitRun(t, wt, "sparse-checkout", "set", "--cone", "--", "src")
	gitRun(t, wt, "checkout")

	if _, err := SaveConfig(repo, Config{
		Copy:            []string{"docs/vendor"},
		CopyModes:       map[string]CopyMode{"docs/vendor": CopyModeShared},
		SharedConfirmed: []string{"docs/vendor"},
	}); err != nil {
		t.Fatal(err)
	}
	st, err := RunSync(repo, wt)
	if err != nil || st.State != StateSucceeded {
		t.Fatalf("run: %+v %v\n%s", st, err, st.LogTail)
	}

	if _, err := os.Stat(filepath.Join(wt, "src", "main.go")); err != nil {
		t.Fatalf("the sparse directory was not checked out: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wt, "docs", "readme.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a tracked file outside the sparse set appeared: %v", err)
	}
	link := filepath.Join(wt, "docs", "vendor")
	info, err := os.Lstat(link)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the shared path outside the sparse set is not a symlink: %v %+v", err, info)
	}
	target, err := os.Readlink(link)
	if err != nil || filepath.Clean(target) != filepath.Join(repo, "docs", "vendor") {
		t.Fatalf("shared target: %q, %v", target, err)
	}
	writeFile(t, filepath.Join(link, "written.txt"), "through the link\n")
	if got := readFile(t, filepath.Join(repo, "docs", "vendor", "written.txt")); got != "through the link\n" {
		t.Fatalf("write did not reach the main checkout: %q", got)
	}

	// git itself sees the untracked link; Argo's deletion paths use the
	// shared-aware reader, which exempts exactly that verified link and still
	// reports the sparse checkout as unchanged.
	if out := gitRun(t, wt, "status", "--porcelain"); !strings.Contains(out, "docs/vendor") {
		t.Fatalf("raw git status does not show the untracked link:\n%s", out)
	}
	ws, err := ReadWorkTreeStatus(context.Background(), wt, 0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if ws.Tracked != 0 || ws.Untracked != 0 || ws.Ignored != 0 {
		t.Fatalf("the sparse checkout with a shared link reads as changed: %+v", ws)
	}
	if strings.Join(ws.SharedPaths, ",") != "docs/vendor" {
		t.Fatalf("shared paths: %v", ws.SharedPaths)
	}

	// Removal detaches only the link; the main checkout's directory survives.
	if err := DetachSharedLinks(wt); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the shared link survived detach: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "docs", "vendor", "lib.txt")); err != nil {
		t.Fatalf("detaching deleted the main checkout's directory: %v", err)
	}
	gitRun(t, repo, "worktree", "remove", "--force", wt)
	if _, err := os.Stat(wt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the worktree survived removal: %v", err)
	}
}
