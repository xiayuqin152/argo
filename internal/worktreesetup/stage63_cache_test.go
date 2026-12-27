package worktreesetup

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestSetupSnapshotCacheCanonicalLookupAndPermissionInvalidation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	invalidateSetupStateCache()

	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@invalid")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit(repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("ok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "-A")
	runGit(repo, "commit", "-qm", "init")

	realWT := filepath.Join(base, "real-wt")
	runGit(repo, "worktree", "add", "-q", "-b", "feat", realWT)
	if _, err := RunSync(repo, realWT); err != nil {
		t.Fatalf("RunSync: %v", err)
	}

	aliasParent := filepath.Join(base, "alias-parent")
	if err := os.Symlink(base, aliasParent); err != nil {
		t.Fatal(err)
	}
	aliasWT := filepath.Join(aliasParent, "real-wt")

	sf, err := stateFile()
	if err != nil {
		t.Fatal(err)
	}
	// Backdate >2s so readCachedSetupSnapshot populates setupStateCache.
	past := time.Now().Add(-5 * time.Second)
	if err := os.Chtimes(sf, past, past); err != nil {
		t.Fatal(err)
	}

	st, ok := StatusForPath(aliasWT)
	if !ok || st.Port <= 0 || st.State != StateSucceeded {
		t.Fatalf("StatusForPath(alias) = %+v, %v; want positive port & succeeded", st, ok)
	}
	if env := EnvForDir(realWT); len(env) == 0 {
		t.Fatalf("EnvForDir(realWT) returned empty")
	}
	if miss, ok := StatusForPath(filepath.Join(base, "missing-wt")); ok || miss.State != StateNone {
		t.Fatalf("StatusForPath(missing) = %+v, %v; want StateNone/false", miss, ok)
	}

	// Chmod 0 must invalidate the cached snapshot immediately and surface StateUnknown.
	if err := os.Chmod(sf, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sf, 0o600) })
	broken, ok := StatusForPath(realWT)
	if !ok || broken.State != StateUnknown {
		t.Fatalf("StatusForPath on chmod 0000 = %+v, %v; want StateUnknown", broken, ok)
	}
}
