package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"loom/internal/agent/model"
	"loom/internal/agent/providers"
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

func TestUsageRunsBindingFallbackAndLiveUpdate(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	for _, n := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(n, filepath.Join(base, n))
	}
	created := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	manifests := []model.Manifest{
		{
			Version:       1,
			ID:            "run-bound",
			Created:       created,
			CWD:           base,
			Profile:       model.Profile{Name: "claude", Engine: "claude"},
			RootSessionID: "root-1",
			Transcript:    "/tmp/root-1.jsonl",
			Title:         "bound",
		},
		{
			Version:       1,
			ID:            "run-missing-binding",
			Created:       created,
			CWD:           base,
			Profile:       model.Profile{Name: "claude", Engine: "claude"},
			RootSessionID: "root-2",
			Transcript:    "/tmp/root-2.jsonl",
			Title:         "missing",
		},
		{
			Version:       1,
			ID:            "run-empty-binding",
			Created:       created,
			CWD:           base,
			Profile:       model.Profile{Name: "codex", Engine: "codex"},
			RootSessionID: "root-3",
			Transcript:    "/tmp/root-3.jsonl",
			Title:         "empty",
		},
	}
	for _, m := range manifests {
		if err := agentstore.Create(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := agentstore.Write("run-bound", "binding.json", providers.Binding{
		SessionID:  "bound-1",
		Transcript: "/tmp/bound-1.jsonl",
	}); err != nil {
		t.Fatal(err)
	}
	if err := agentstore.Write("run-empty-binding", "binding.json", providers.Binding{
		SessionID:  "",
		Transcript: "/tmp/ignored.jsonl",
	}); err != nil {
		t.Fatal(err)
	}

	byID := func(t *testing.T) map[string]struct {
		sessions   []string
		transcript string
	} {
		t.Helper()
		runs, err := usageRuns(nil)
		if err != nil {
			t.Fatalf("usageRuns: %v", err)
		}
		out := map[string]struct {
			sessions   []string
			transcript string
		}{}
		for _, r := range runs {
			out[r.ID] = struct {
				sessions   []string
				transcript string
			}{sessions: r.Sessions, transcript: r.Transcript}
		}
		return out
	}

	got := byID(t)
	if b := got["run-bound"]; !slices.Equal(b.sessions, []string{"bound-1", "root-1"}) || b.transcript != "/tmp/bound-1.jsonl" {
		t.Fatalf("run-bound = %+v", b)
	}
	if b := got["run-missing-binding"]; !slices.Equal(b.sessions, []string{"root-2"}) || b.transcript != "/tmp/root-2.jsonl" {
		t.Fatalf("run-missing-binding = %+v", b)
	}
	if b := got["run-empty-binding"]; !slices.Equal(b.sessions, []string{"root-3"}) || b.transcript != "/tmp/root-3.jsonl" {
		t.Fatalf("run-empty-binding = %+v", b)
	}

	// Updating binding.json atomically via agentstore.Write must be observed immediately.
	if err := agentstore.Write("run-bound", "binding.json", providers.Binding{
		SessionID:  "bound-2",
		Transcript: "/tmp/bound-2.jsonl",
	}); err != nil {
		t.Fatal(err)
	}
	got2 := byID(t)
	if b := got2["run-bound"]; !slices.Equal(b.sessions, []string{"bound-2", "root-1"}) || b.transcript != "/tmp/bound-2.jsonl" {
		t.Fatalf("run-bound after update = %+v", b)
	}
}
