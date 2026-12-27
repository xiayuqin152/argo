package worktrees

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"loom/internal/agent/providers"
	"loom/internal/paths"
	"loom/internal/workspace"
)

func TestEmptyProjectSkipsTerminalsAndOccupants(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("HOME", filepath.Join(base, "home"))

	plainFolder := filepath.Join(base, "plain-folder")
	if err := os.MkdirAll(plainFolder, 0o700); err != nil {
		t.Fatal(err)
	}
	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	proj, _, err := store.CreateProject("folder-only", plainFolder)
	if err != nil {
		t.Fatal(err)
	}

	termCalls := 0
	occCalls := 0
	svc := New(Options{
		Store: store,
		Terminals: func() ([]Terminal, error) {
			termCalls++
			return nil, nil
		},
		Occupants: func(context.Context, []string, []int) (map[string][]Occupant, error) {
			occCalls++
			return nil, nil
		},
	})

	res, err := svc.List(context.Background(), proj.ID)
	if err != nil {
		t.Fatalf("List(folder-only): %v", err)
	}
	if len(res.Repos) != 0 || len(res.Worktrees) != 0 || len(res.External) != 0 || len(res.Warnings) != 0 {
		t.Fatalf("unexpected non-empty result: %+v", res)
	}
	if termCalls != 0 || occCalls != 0 {
		t.Fatalf("empty folder project invoked Terminals=%d Occupants=%d, want 0/0", termCalls, occCalls)
	}

	resAll, err := svc.List(context.Background(), "all")
	if err != nil {
		t.Fatalf("List(all): %v", err)
	}
	if len(resAll.Worktrees) != 0 || termCalls != 0 || occCalls != 0 {
		t.Fatalf("empty all-projects invoked Terminals=%d Occupants=%d, want 0/0", termCalls, occCalls)
	}

	// Adding a scan root on a repo-less project must still discover external checkouts
	// while continuing to skip terminal/occupant scans when len(repos) == 0.
	extRoot := filepath.Join(base, "scan-root")
	if err := os.MkdirAll(extRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AddScanRoot(proj.ID, extRoot); err != nil {
		t.Fatal(err)
	}
	resWithScan, err := svc.List(context.Background(), proj.ID)
	if err != nil {
		t.Fatalf("List(with scanRoot): %v", err)
	}
	if len(resWithScan.ScanRoots) != 1 || resWithScan.ScanRoots[0] != extRoot {
		t.Fatalf("ScanRoots = %v, want [%s]", resWithScan.ScanRoots, extRoot)
	}
	if termCalls != 0 || occCalls != 0 {
		t.Fatalf("repo-less project with scanRoot invoked Terminals=%d Occupants=%d, want 0/0", termCalls, occCalls)
	}
}

func TestTasksForPathDeduplicatesSharedAndAliasedWorktrees(t *testing.T) {
	base := t.TempDir()
	realWT := filepath.Join(base, "real-wt")
	if err := os.MkdirAll(realWT, 0o700); err != nil {
		t.Fatal(err)
	}
	aliasWT := filepath.Join(base, "alias-wt")
	if err := os.Symlink(realWT, aliasWT); err != nil {
		t.Fatal(err)
	}

	tasks := []providers.TaskMeta{
		{ID: "t3", Worktree: &providers.TaskWorktree{Path: realWT}},
		{ID: "t2", Worktree: &providers.TaskWorktree{Path: realWT}},
		{ID: "t1", Worktree: &providers.TaskWorktree{Path: aliasWT}},
		{ID: "t0"},
	}
	byPath := tasksForPath(tasks)
	canon := paths.Canonical(realWT)
	got := byPath[canon]
	if len(got) != 3 || got[0].ID != "t3" || got[1].ID != "t2" || got[2].ID != "t1" {
		t.Fatalf("tasksForPath[%q] = %+v, want [t3 t2 t1]", canon, got)
	}
}
