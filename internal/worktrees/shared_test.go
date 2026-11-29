package worktrees

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/worktreesetup"
)

func sharedRemoveFixture(t *testing.T, branch string) (*fixture, string, string) {
	t.Helper()
	f := newFixture(t)
	f.sharedSetup = true
	if err := os.WriteFile(filepath.Join(f.repo, ".gitignore"), []byte("node_modules/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "add", ".gitignore")
	git(t, f.repo, "commit", "-qm", "ignore dependencies")
	source := filepath.Join(f.repo, "node_modules")
	if err := os.MkdirAll(filepath.Join(source, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "pkg", "index.js"), []byte("main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wt := f.add(branch)
	if _, err := worktreesetup.SaveConfig(f.repo, worktreesetup.Config{
		Copy:            []string{"node_modules"},
		CopyModes:       map[string]worktreesetup.CopyMode{"node_modules": worktreesetup.CopyModeShared},
		SharedConfirmed: []string{"node_modules"},
	}); err != nil {
		t.Fatal(err)
	}
	if st, err := worktreesetup.RunSync(f.repo, wt); err != nil || st.State != worktreesetup.StateSucceeded {
		t.Fatalf("shared setup: %+v %v", st, err)
	}
	return f, wt, source
}

func TestRemoveSharedPathDeletesOnlyLink(t *testing.T) {
	f, wt, source := sharedRemoveFixture(t, "feat/shared-remove")
	e := entryOf(t, f.listed(t), wt)
	if !e.Safe || e.Ignored != 0 || e.Untracked != 0 {
		t.Fatalf("verified shared link blocked cleanup: %+v", e)
	}
	res, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Fingerprint: e.Fingerprint})
	if err != nil || !res.Removed {
		t.Fatalf("remove shared worktree: %+v %v", res, err)
	}
	if _, err := os.Lstat(wt); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still exists: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(source, "pkg", "index.js"))
	if err != nil || string(body) != "main\n" {
		t.Fatalf("main checkout shared target changed: %q %v", body, err)
	}
}

func TestRemoveRetargetedSharedLinkKeepsOutsideTarget(t *testing.T) {
	f, wt, source := sharedRemoveFixture(t, "feat/shared-retarget")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wt, "node_modules")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(wt, "node_modules")); err != nil {
		t.Fatal(err)
	}
	e := entryOf(t, f.listed(t), wt)
	if e.Ignored+e.Untracked == 0 {
		t.Fatalf("retargeted link kept the shared exemption: %+v", e)
	}
	_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Fingerprint: e.Fingerprint})
	var required *ForceRequired
	if !errors.As(err, &required) {
		t.Fatalf("retargeted ignored link did not require confirmation: %v", err)
	}
	if _, statErr := os.Lstat(wt); statErr != nil {
		t.Fatalf("refused removal changed the worktree: %v", statErr)
	}
	res, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: true, Fingerprint: e.Fingerprint})
	if err != nil || !res.Removed {
		t.Fatalf("forced removal: %+v %v", res, err)
	}
	body, err := os.ReadFile(filepath.Join(outside, "keep.txt"))
	if err != nil || string(body) != "keep\n" {
		t.Fatalf("outside target was cleaned: %q %v", body, err)
	}
	if body, err = os.ReadFile(filepath.Join(source, "pkg", "index.js")); err != nil || string(body) != "main\n" {
		t.Fatalf("main target was cleaned: %q %v", body, err)
	}
}
