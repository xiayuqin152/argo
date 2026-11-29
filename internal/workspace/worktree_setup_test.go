package workspace

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/worktreesetup"
)

func gitTest(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@invalid", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@invalid")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func setupRepo(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", filepath.Join(base, "home"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("SHELL", "/bin/sh")
	if err := os.MkdirAll(filepath.Join(base, "home"), 0700); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "tracked.txt")
	gitTest(t, repo, "commit", "-qm", "base")
	return repo
}

// Both Argo worktree creation paths call the same worktreesetup package. This
// covers the multi-repository task path (AddRepoWorktrees); the LD task path
// is covered in internal/agent/providers.
func TestAddRepoWorktreesRunsConfiguredInitialisation(t *testing.T) {
	repo := setupRepo(t)
	if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("A=1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "node_modules", "pkg"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "node_modules", "pkg", "index.js"), []byte("shared\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		Copy:            []string{".env", "node_modules"},
		CopyModes:       map[string]worktreesetup.CopyMode{"node_modules": worktreesetup.CopyModeShared},
		SharedConfirmed: []string{"node_modules"},
		Init:            "test -f .env && echo initialized > initialized.txt",
	}); err != nil {
		t.Fatal(err)
	}
	created, err := AddRepoWorktrees([]string{repo}, "feat/setup", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(created) != 1 {
		t.Fatalf("created: %+v", created)
	}
	wt := created[0].Path
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := worktreesetup.Wait(ctx, wt)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if st.State != worktreesetup.StateSucceeded {
		t.Fatalf("state: %+v\nlog: %s", st, st.LogTail)
	}
	if b, err := os.ReadFile(filepath.Join(wt, ".env")); err != nil || !strings.Contains(string(b), "A=1") {
		t.Fatalf(".env not copied: %v %q", err, b)
	}
	if info, err := os.Lstat(filepath.Join(wt, "node_modules")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Begin did not create the configured shared link: %+v %v", info, err)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "initialized.txt")); err != nil || !strings.Contains(string(b), "initialized") {
		t.Fatalf("init not run: %v %q", err, b)
	}
	if st.PortRange == "" {
		t.Fatalf("no port segment: %+v", st)
	}
}
