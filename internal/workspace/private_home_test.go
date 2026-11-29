package workspace

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/paths"
	"loom/internal/testisolate"
	"loom/internal/worktreesetup"
)

// Deliberately use the process default paths, including after a per-test
// override has been restored. Async completion must still have a private home.
func TestDefaultWorktreeSetupUsesPrivateTestContext(t *testing.T) {
	testisolate.RequirePrivate(t)
	t.Run("temporary override", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_STATE_HOME", t.TempDir())
	})
	testisolate.RequirePrivate(t)
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "tracked"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "tracked")
	gitTest(t, repo, "commit", "-qm", "fixture")
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Init: "echo private > initialized.txt"}); err != nil {
		t.Fatal(err)
	}
	created, err := AddRepoWorktrees([]string{repo}, "private-home", nil)
	if err != nil || len(created) != 1 {
		t.Fatalf("created: %+v, %v", created, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	st, err := worktreesetup.Wait(ctx, created[0].Path)
	if err != nil || st.State != worktreesetup.StateSucceeded {
		t.Fatalf("initialization: %+v, %v", st, err)
	}
	p, err := paths.State("worktree-setup.json")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), created[0].Path) {
		t.Fatalf("default private allocation missing: %s, %v", b, err)
	}
}
