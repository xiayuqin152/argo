package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"loom/internal/agent/model"
	agentstore "loom/internal/agent/store"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

// FT143-03: the usage statistics name each run's worktree from its
// workspace's roots (the sidebar's place) and date it by its manifest, so
// same-titled runs can be told apart.
func TestUsageRunsCarryPlaceAndStart(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	for _, n := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(n, filepath.Join(base, n))
	}
	a, b := filepath.Join(base, "wt", "feat-a"), filepath.Join(base, "wt", "feat-b")
	for _, d := range []string{filepath.Join(a, "sub"), b} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	ws, err := workspacetest.Create(store, "tags", []workspace.Root{{Path: a, Name: "feat-a", Kind: "folder"}, {Path: b, Name: "feat-b", Kind: "folder"}})
	if err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 11, 6, 7, 41, 0, 0, time.UTC)
	for id, cwd := range map[string]string{"r1": filepath.Join(a, "sub"), "r2": b, "r3": filepath.Join(base, "elsewhere")} {
		m := model.Manifest{Version: 1, ID: id, Created: created, CWD: cwd, WorkspaceID: ws.ID, Profile: model.Profile{Name: "dscc", Engine: "claude"}, Title: "fix-card"}
		if err := agentstore.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := usageRuns(store)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range runs {
		if !r.Started.Equal(created) {
			t.Fatalf("%s started %v", r.ID, r.Started)
		}
		got[r.ID] = r.Place
	}
	if got["r1"] != "feat-a" || got["r2"] != "feat-b" || got["r3"] != "" || len(got) != 3 {
		t.Fatalf("places = %v", got)
	}
	// tpsAgents only needs names: no workspace store, every run, no place.
	if runs, err := usageRuns(nil); err != nil || len(runs) != 3 || runs[0].Place != "" {
		t.Fatalf("without a store: %+v %v", runs, err)
	}
}
