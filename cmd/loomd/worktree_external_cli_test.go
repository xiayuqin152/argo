package main

import (
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"loom/internal/control"
	"loom/internal/workspace"
)

// CLI surface for external worktrees (2026-11-10): scan-root add/list/remove
// and show/adopt/release/hide, driven through the same command functions the
// binary dispatches to. State is read back from the isolated workspace Store.
func newExternalCLIFixture(t *testing.T) (base, repo, scanRoot, extWT string, store *workspace.Store, p workspace.Project) {
	t.Helper()
	base = t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(base, k))
	}
	gitCLI := func(dir string, args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	repo = filepath.Join(base, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitCLI(repo, "init", "-q", "-b", "main")
	gitCLI(repo, "commit", "--allow-empty", "-qm", "base")

	extRepo := filepath.Join(base, "other-repo")
	if err := os.MkdirAll(extRepo, 0700); err != nil {
		t.Fatal(err)
	}
	gitCLI(extRepo, "init", "-q", "-b", "main")
	gitCLI(extRepo, "commit", "--allow-empty", "-qm", "base")
	scanRoot = filepath.Join(base, "scan")
	extWT = filepath.Join(scanRoot, "hand-made")
	gitCLI(extRepo, "worktree", "add", "-q", "-b", "hand-made", extWT)

	var err error
	store, err = workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err = store.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	return base, repo, scanRoot, extWT, store, p
}

func extState(t *testing.T, store *workspace.Store, id, path string) string {
	t.Helper()
	p, err := store.GetProject(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range p.ExternalWorktrees {
		if filepath.Clean(e.Path) == filepath.Clean(path) {
			if e.Adopted {
				return workspace.ExternalAdopted
			}
			return workspace.ExternalShown
		}
	}
	return workspace.ExternalHidden
}

func TestWorktreeExternalCLIScanAndAdopt(t *testing.T) {
	_, repo, scanRoot, extWT, store, p := newExternalCLIFixture(t)

	// Add the scan root, then list it back.
	if err := worktreeScanRoot([]string{"add", scanRoot}); err != nil {
		t.Fatalf("scan-root add: %v", err)
	}
	if err := worktreeScanRoot([]string{"list"}); err != nil {
		t.Fatalf("scan-root list: %v", err)
	}
	got, err := store.GetProject(p.ID)
	if err != nil || len(got.ScanRoots) != 1 {
		t.Fatalf("scan root persisted: %+v %v", got, err)
	}

	// Discovery sees the hand-made worktree but keeps it hidden.
	if err := worktreeExternal(nil); err != nil {
		t.Fatalf("external list: %v", err)
	}
	if state := extState(t, store, p.ID, extWT); state != workspace.ExternalHidden {
		t.Fatalf("default state = %q, want hidden", state)
	}

	// With one project the id is inferred; show then adopt.
	if err := worktreeExternalSet([]string{extWT}, "show", workspace.ExternalShown); err != nil {
		t.Fatalf("show: %v", err)
	}
	if state := extState(t, store, p.ID, extWT); state != workspace.ExternalShown {
		t.Fatalf("shown state = %q", state)
	}
	if err := worktreeExternalSet([]string{extWT, "--project", p.ID}, "adopt", workspace.ExternalAdopted); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if state := extState(t, store, p.ID, extWT); state != workspace.ExternalAdopted {
		t.Fatalf("adopted state = %q", state)
	}

	// Release keeps it shown; hide forgets it.
	if err := worktreeExternalSet([]string{extWT}, "release", workspace.ExternalShown); err != nil {
		t.Fatalf("release: %v", err)
	}
	if state := extState(t, store, p.ID, extWT); state != workspace.ExternalShown {
		t.Fatalf("released state = %q", state)
	}
	if err := worktreeExternalSet([]string{extWT}, "hide", workspace.ExternalHidden); err != nil {
		t.Fatalf("hide: %v", err)
	}
	if state := extState(t, store, p.ID, extWT); state != workspace.ExternalHidden {
		t.Fatalf("hidden state = %q", state)
	}

	// Removing the scan root is accepted and the checkout is never touched.
	if err := worktreeScanRoot([]string{"remove", scanRoot}); err != nil {
		t.Fatalf("scan-root remove: %v", err)
	}
	if _, err := os.Stat(extWT); err != nil {
		t.Fatal("scan-root removal must not delete the checkout")
	}
	if _, err := os.Stat(repo); err != nil {
		t.Fatal("project repository touched")
	}
}

func TestWorktreeExternalCLIRefusesUnknownPath(t *testing.T) {
	_, _, scanRoot, _, _, p := newExternalCLIFixture(t)
	if err := worktreeScanRoot([]string{"add", scanRoot}); err != nil {
		t.Fatal(err)
	}
	// A path no scan root reaches cannot be shown.
	stranger := filepath.Join(t.TempDir(), "nowhere")
	if err := worktreeExternalSet([]string{stranger, "--project", p.ID}, "show", workspace.ExternalShown); err == nil {
		t.Fatal("arbitrary path was accepted for show")
	}
}

func TestWorktreeScanRootPathBeforeFlagAndHelp(t *testing.T) {
	base, _, scanRoot, _, store, p1 := newExternalCLIFixture(t)

	// Add a second project so --project is required when cwd is outside both repos.
	repo2 := filepath.Join(base, "repo2")
	if err := os.MkdirAll(repo2, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "-c", "user.email=t@example.com", "-c", "user.name=t", "-C", repo2, "init", "-q", "-b", "main")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init repo2: %v %s", err, out)
	}
	cmd = exec.Command("git", "-c", "user.email=t@example.com", "-c", "user.name=t", "-C", repo2, "commit", "--allow-empty", "-qm", "base")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit repo2: %v %s", err, out)
	}
	p2, _, err := store.CreateProject("p2", repo2)
	if err != nil {
		t.Fatal(err)
	}

	// Documented `<dir> --project ID` and `<dir> --project=ID` forms must work for add/remove/rm,
	// alongside flag-before-path order.
	if err := worktreeScanRoot([]string{"add", scanRoot, "--project", p1.ID}); err != nil {
		t.Fatalf("scan-root add <dir> --project ID: %v", err)
	}
	if got, err := store.GetProject(p1.ID); err != nil || len(got.ScanRoots) != 1 {
		t.Fatalf("p1 scan roots after path-before-flag add: %+v %v", got, err)
	}
	if err := worktreeScanRoot([]string{"remove", scanRoot, "--project", p1.ID}); err != nil {
		t.Fatalf("scan-root remove <dir> --project ID: %v", err)
	}
	if got, err := store.GetProject(p1.ID); err != nil || len(got.ScanRoots) != 0 {
		t.Fatalf("p1 scan roots after path-before-flag remove: %+v %v", got, err)
	}
	if err := worktreeScanRoot([]string{"add", scanRoot, "--project=" + p2.ID}); err != nil {
		t.Fatalf("scan-root add <dir> --project=ID: %v", err)
	}
	if got, err := store.GetProject(p2.ID); err != nil || len(got.ScanRoots) != 1 {
		t.Fatalf("p2 scan roots after --project=ID add: %+v %v", got, err)
	}
	if err := worktreeScanRoot([]string{"rm", "--project", p2.ID, scanRoot}); err != nil {
		t.Fatalf("scan-root rm --project ID <dir>: %v", err)
	}
	if got, err := store.GetProject(p2.ID); err != nil || len(got.ScanRoots) != 0 {
		t.Fatalf("p2 scan roots after flag-before-path rm: %+v %v", got, err)
	}

	// Explicit help requests exit 0 without requiring workspace state.
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "empty-state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(t.TempDir(), "empty-config"))
	for _, args := range [][]string{
		{"-h"},
		{"--help"},
		{"help"},
		{"list", "-h"},
		{"list", "--help"},
		{"add", "-h"},
		{"add", scanRoot, "--help"},
		{"remove", scanRoot, "-h"},
		{"rm", scanRoot, "--help"},
	} {
		err := worktreeScanRoot(args)
		if err != nil && !errors.Is(err, flag.ErrHelp) {
			t.Errorf("worktreeScanRoot(%v): unexpected err %v", args, err)
		}
		if code := commandExitCode(err); code != 0 {
			t.Errorf("worktreeScanRoot(%v): exit %d, want 0", args, code)
		}
	}

	// Missing action, unknown action, bad flag, and extra positional args stay exit 2.
	for _, args := range [][]string{
		nil,
		{"unknown"},
		{"list", "extra"},
		{"add", "--project", p1.ID},
		{"add", scanRoot, "extra", "--project", p1.ID},
		{"add", scanRoot, "--no-such-flag"},
	} {
		if code := commandExitCode(worktreeScanRoot(args)); code != control.CodeUsage {
			t.Errorf("worktreeScanRoot(%v): exit %d, want %d", args, code, control.CodeUsage)
		}
	}
}
