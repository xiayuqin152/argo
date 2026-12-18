package index

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func gitIndex(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestListFilesSkipsFilesOutsideAPartialCheckout: a sparse worktree's index
// knows every tracked file, but only the checked-out ones can be read. The
// listing must not offer the others (they are not deleted, just not on disk).
func TestListFilesSkipsFilesOutsideAPartialCheckout(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	for _, f := range []string{"src/a.go", "other/b.go"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, f)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, f), []byte("package x\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	gitIndex(t, repo, "init", "-q", "-b", "main")
	gitIndex(t, repo, "add", "-A")
	gitIndex(t, repo, "commit", "-qm", "base")
	wt := filepath.Join(base, "wt")
	gitIndex(t, repo, "worktree", "add", "--no-checkout", "-q", "-b", "feat", wt)
	gitIndex(t, wt, "sparse-checkout", "set", "--cone", "--", "src")
	gitIndex(t, wt, "checkout")

	l, err := listFiles(context.Background(), wt, 100, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(l.paths, ",") != "src/a.go" {
		t.Fatalf("listing: %v", l.paths)
	}
	// A full checkout still lists both.
	full := filepath.Join(base, "full")
	gitIndex(t, repo, "worktree", "add", "-q", "-b", "full", full)
	l, err = listFiles(context.Background(), full, 100, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(l.paths, ",") != "other/b.go,src/a.go" {
		t.Fatalf("full listing: %v", l.paths)
	}
}

func TestSparseCheckoutChangesRefreshResidentIndex(t *testing.T) {
	needGit(t)
	checkLookup := func(t *testing.T, m *Manager, root, sym string, want bool) {
		t.Helper()
		matches, _, err := m.Lookup(context.Background(), sym, nil, []string{root})
		if err != nil {
			t.Fatalf("Lookup(%s): %v", sym, err)
		}
		if got := len(matches) > 0; got != want {
			t.Fatalf("Lookup(%s) found=%v, want %v (all=%v)", sym, got, want, names(m, root))
		}
	}

	makeRepo := func(t *testing.T) string {
		t.Helper()
		repo := filepath.Join(t.TempDir(), "repo")
		writeFiles(t, repo, map[string]string{
			"src/a.go":   "package src\nfunc SrcAlpha() {}\n",
			"other/b.go": "package other\nfunc OtherBeta() {}\n",
			"third/c.go": "package third\nfunc ThirdGamma() {}\n",
		})
		gitIndex(t, repo, "init", "-q", "-b", "main")
		gitIndex(t, repo, "add", "-A")
		gitIndex(t, repo, "commit", "-qm", "base")
		return repo
	}

	runLifecycle := func(t *testing.T, dir string) {
		t.Helper()
		m := newTestManagerWithOptions(t, Options{
			CacheDir:          t.TempDir(),
			Workers:           2,
			SaveDelay:         20 * time.Millisecond,
			HeadCheckInterval: time.Millisecond,
		})
		defer m.Close()

		build(t, m, dir)
		fp0 := gitHeadFingerprint(dir)
		if fp0 == "" {
			t.Fatal("empty fingerprint for sparse checkout")
		}
		checkLookup(t, m, dir, "SrcAlpha", true)
		checkLookup(t, m, dir, "OtherBeta", false)
		checkLookup(t, m, dir, "ThirdGamma", false)

		// Verify repeated calls without mutation keep the fingerprint stable.
		if fpStable := gitHeadFingerprint(dir); fpStable != fp0 {
			t.Fatalf("fingerprint drifted without mutation: %q != %q", fpStable, fp0)
		}

		// 1. sparse-checkout add other
		gitIndex(t, dir, "sparse-checkout", "add", "other")
		fp1 := gitHeadFingerprint(dir)
		if fp1 == fp0 {
			t.Fatalf("fingerprint unchanged after sparse-checkout add: %q", fp1)
		}
		time.Sleep(5 * time.Millisecond)
		build(t, m, dir)
		checkLookup(t, m, dir, "SrcAlpha", true)
		checkLookup(t, m, dir, "OtherBeta", true)
		checkLookup(t, m, dir, "ThirdGamma", false)

		// 2. sparse-checkout set --cone -- other (drops src)
		gitIndex(t, dir, "sparse-checkout", "set", "--cone", "--", "other")
		fp2 := gitHeadFingerprint(dir)
		if fp2 == fp1 {
			t.Fatalf("fingerprint unchanged after sparse-checkout set: %q", fp2)
		}
		time.Sleep(5 * time.Millisecond)
		build(t, m, dir)
		checkLookup(t, m, dir, "SrcAlpha", false)
		checkLookup(t, m, dir, "OtherBeta", true)
		checkLookup(t, m, dir, "ThirdGamma", false)

		// 3. sparse-checkout disable (restores full checkout while info/sparse-checkout stays on disk)
		gitIndex(t, dir, "sparse-checkout", "disable")
		fp3 := gitHeadFingerprint(dir)
		if fp3 == fp2 {
			t.Fatalf("fingerprint unchanged after sparse-checkout disable: %q", fp3)
		}
		time.Sleep(5 * time.Millisecond)
		build(t, m, dir)
		checkLookup(t, m, dir, "SrcAlpha", true)
		checkLookup(t, m, dir, "OtherBeta", true)
		checkLookup(t, m, dir, "ThirdGamma", true)
	}

	t.Run("linked worktree", func(t *testing.T) {
		repo := makeRepo(t)
		wt := filepath.Join(filepath.Dir(repo), "wt")
		gitIndex(t, repo, "worktree", "add", "--no-checkout", "-q", "-b", "feat", wt)
		gitIndex(t, wt, "sparse-checkout", "set", "--cone", "--", "src")
		gitIndex(t, wt, "checkout")
		runLifecycle(t, wt)
	})

	t.Run("main repo", func(t *testing.T) {
		repo := makeRepo(t)
		gitIndex(t, repo, "sparse-checkout", "set", "--cone", "--", "src")
		runLifecycle(t, repo)
	})
}
