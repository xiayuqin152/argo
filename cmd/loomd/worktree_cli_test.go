package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"loom/internal/control"
	"loom/internal/workspace"
	"loom/internal/worktrees/protection"
	"loom/internal/worktreesetup"
)

func TestWorktreeSetupSetAtomic(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	git := filepath.Join(repo, ".git")
	if err := os.Mkdir(git, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(git, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		Copy:      []string{"fixture"},
		CopyModes: map[string]worktreesetup.CopyMode{"fixture": worktreesetup.CopyModeClone},
	}); err != nil {
		t.Fatal(err)
	}
	set := func(flags ...string) error {
		return worktreeSetupCommand(append([]string{"set", repo}, flags...), io.Discard)
	}
	show := func() worktreesetup.View {
		t.Helper()
		var out strings.Builder
		var view worktreesetup.View
		if err := worktreeSetupCommand([]string{"show", repo, "--json"}, &out); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(out.String()), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}
	if err := set("--port-base", "21000", "--timeout", "60"); err != nil {
		t.Fatal(err)
	}
	for _, badPort := range []string{"0", "65527"} {
		if err := set("--port-base", badPort, "--timeout", "90", "--copy", "other"); err == nil || !errors.Is(err, worktreesetup.ErrInvalid) || !strings.Contains(err.Error(), "端口起点不合法") {
			t.Fatalf("invalid port-base %s: %v", badPort, err)
		}
		if got := show(); got.PortBase != 21000 || got.Config.TimeoutSeconds != 60 || !slices.Equal(got.Config.Copy, []string{"fixture"}) {
			t.Fatalf("rejected port-base %s changed settings: %+v", badPort, got)
		}
	}
	nonRepo := t.TempDir()
	if err := worktreeSetupCommand([]string{"set", nonRepo, "--port-base", "22000"}, io.Discard); err == nil {
		t.Fatal("expected non-repository set to fail")
	}
	if got := show(); got.PortBase != 21000 || got.Config.TimeoutSeconds != 60 {
		t.Fatalf("non-repository set changed settings: %+v", got)
	}

	// Future-version state file must reject edits atomically without touching the file.
	statePath, err := worktreesetup.StatePath()
	if err != nil {
		t.Fatal(err)
	}
	origState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	futureBody := []byte(`{"version":999,"portBase":21000}`)
	if err := os.WriteFile(statePath, futureBody, 0600); err != nil {
		t.Fatal(err)
	}
	if err := set("--port-base", "22000", "--timeout", "90"); err == nil {
		t.Fatal("expected future-version state file set to fail")
	}
	if after, err := os.ReadFile(statePath); err != nil || string(after) != string(futureBody) {
		t.Fatalf("future-version state modified: %q err=%v", after, err)
	}
	if err := os.WriteFile(statePath, origState, 0600); err != nil {
		t.Fatal(err)
	}

	results := make(chan error, 2)
	go func() { results <- set("--port-base", "23000", "--init", "setup") }()
	go func() { results <- set("--archive", "archive") }()
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if got := show(); got.PortBase != 23000 || got.Config.Init != "setup" || got.Config.Archive != "archive" ||
		got.Config.CopyModes["fixture"] != worktreesetup.CopyModeClone {
		t.Fatalf("concurrent edits lost settings: %+v", got)
	}
}

func TestWorktreeSetupSetPrunesCopyModesAndValidatesArgs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	wt := filepath.Join(base, "wt")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", repo},
		{"-C", repo, "commit", "-q", "--allow-empty", "-m", "base"},
		{"-C", repo, "worktree", "add", "-q", "-b", "feat", wt},
	} {
		if out, err := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}

	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{
		Copy: []string{".env", "deps", "shared_dir", "old_shared"},
		CopyModes: map[string]worktreesetup.CopyMode{
			"deps":       worktreesetup.CopyModeClone,
			"shared_dir": worktreesetup.CopyModeShared,
			"old_shared": worktreesetup.CopyModeShared,
		},
		SharedConfirmed: []string{"shared_dir", "old_shared"},
	}); err != nil {
		t.Fatal(err)
	}
	show := func(args ...string) worktreesetup.View {
		t.Helper()
		var out strings.Builder
		var view worktreesetup.View
		if err := worktreeSetupCommand(append([]string{"show"}, args...), &out); err != nil {
			t.Fatalf("show %v: %v", args, err)
		}
		if err := json.Unmarshal([]byte(out.String()), &view); err != nil {
			t.Fatal(err)
		}
		return view
	}

	// Keeping clone/shared paths retains their CopyModes and SharedConfirmed,
	// while dropped paths are pruned from both.
	if err := worktreeSetupCommand([]string{"set", repo, "--copy", ".env,shared_dir"}, io.Discard); err != nil {
		t.Fatalf("set --copy with existing CopyModes: %v", err)
	}
	got := show(repo, "--json")
	if !slices.Equal(got.Config.Copy, []string{".env", "shared_dir"}) {
		t.Fatalf("Copy = %v", got.Config.Copy)
	}
	if len(got.Config.CopyModes) != 1 || got.Config.CopyModes["shared_dir"] != worktreesetup.CopyModeShared {
		t.Fatalf("CopyModes = %v, want only shared_dir=shared", got.Config.CopyModes)
	}
	if !slices.Equal(got.Config.SharedConfirmed, []string{"shared_dir"}) {
		t.Fatalf("SharedConfirmed = %v, want [shared_dir]", got.Config.SharedConfirmed)
	}

	// Clearing Copy with --copy "" clears Copy, CopyModes, and SharedConfirmed.
	if err := worktreeSetupCommand([]string{"set", "--copy", "", repo}, io.Discard); err != nil {
		t.Fatalf("set --copy '': %v", err)
	}
	got = show("--json", repo)
	if len(got.Config.Copy) != 0 || len(got.Config.CopyModes) != 0 || len(got.Config.SharedConfirmed) != 0 {
		t.Fatalf("cleared config still has copy fields: %+v", got.Config)
	}

	// Explicit --port-base 0 returns ErrInvalid without modifying saved settings.
	if err := worktreeSetupCommand([]string{"set", repo, "--port-base", "21500", "--init", "true"}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if err := worktreeSetupCommand([]string{"set", repo, "--port-base", "0"}, io.Discard); err == nil || !errors.Is(err, worktreesetup.ErrInvalid) || !strings.Contains(err.Error(), "端口起点不合法") {
		t.Fatalf("--port-base 0: %v", err)
	}
	if got := show(repo, "--json"); got.PortBase != 21500 || got.Config.Init != "true" {
		t.Fatalf("--port-base 0 modified settings: %+v", got)
	}

	// Trailing positional args after <path> are rejected as usage errors.
	isUsage := func(err error) bool {
		var ce *control.Error
		return errors.As(err, &ce) && ce.Code == control.CodeUsage
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"set-extra-after-flag", []string{"set", repo, "--init", "npm", "install"}},
		{"show-extra", []string{"show", repo, "/extra"}},
		{"run-extra", []string{"run", wt, "/extra"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := worktreeSetupCommand(tc.args, io.Discard); !isUsage(err) {
				t.Fatalf("worktreeSetupCommand(%v) = %v, want usage error", tc.args, err)
			}
		})
	}

	// Both <path> [flags] and [flags] <path> work for show, set, and run.
	if err := worktreeSetupCommand([]string{"run", wt, "--json"}, io.Discard); err != nil {
		t.Fatalf("run <path> --json: %v", err)
	}
	if err := worktreeSetupCommand([]string{"run", "--json", wt}, io.Discard); err != nil {
		t.Fatalf("run --json <path>: %v", err)
	}
}

// BG80-01 CLI entry: without paths `worktree prune` lists and clears
// nothing; with a path it clears only that record.
func TestWorktreePruneCLIClearsOnlyNamedRecords(t *testing.T) {
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(base, k))
	}
	run := func(dir string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
		return string(out)
	}
	repo := filepath.Join(base, "repo")
	run(base, "init", "-q", "-b", "main", repo)
	run(repo, "commit", "-q", "--allow-empty", "-m", "base")
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	run(repo, "worktree", "add", "-q", "-b", "a", a)
	run(repo, "worktree", "add", "-q", "-b", "b", b)
	os.RemoveAll(a)
	os.RemoveAll(b)
	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := store.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	listed := func(path string) bool {
		return strings.Contains(run(repo, "worktree", "list", "--porcelain"), "worktree "+path+"\n")
	}

	if err := worktreePrune([]string{"--project", p.ID}); err == nil || !strings.Contains(err.Error(), "以上 2 个失效记录未清理") || !listed(a) || !listed(b) {
		t.Fatalf("prune without paths: %v", err)
	}
	if err := worktreePrune([]string{"--project", p.ID, a}); err != nil || listed(a) || !listed(b) {
		t.Fatalf("prune a: %v", err)
	}
}

// BG150-01 CLI entry: `worktree remove --force` re-reads the files after the
// archive command; a file it (or anyone) wrote meanwhile stops the delete.
func TestWorktreeRemoveCLIStopsWhenFilesChangeDuringArchive(t *testing.T) {
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(base, k))
	}
	repo, wt := filepath.Join(base, "repo"), filepath.Join(base, "wt")
	for _, args := range [][]string{{"init", "-q", "-b", "main", repo}, {"-C", repo, "commit", "-q", "--allow-empty", "-m", "base"}, {"-C", repo, "worktree", "add", "-q", "-b", "wt", wt}} {
		if out, err := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t"}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "seen.txt"), []byte("seen\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Removal asks serve for the non-Git keep state (M4); this fixture keeps
	// none, and the archive re-read below is what the test is about.
	serveProtection(t, func(paths []string) (map[string]protection.Protection, error) {
		out := make(map[string]protection.Protection, len(paths))
		for _, path := range paths {
			out[path] = protection.Protection{}
		}
		return out, nil
	})
	if _, err := worktreesetup.SaveConfig(repo, worktreesetup.Config{Archive: "echo late > written-by-archive.txt"}); err != nil {
		t.Fatal(err)
	}
	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := store.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	// The shared process table may contain a same-UID helper with a protected
	// cwd; that is unknown occupancy, not safe, and needs the explicit
	// confirmation before the archive runs. The file change the archive makes
	// is what must still stop the delete afterwards.
	if err := worktreeRemove([]string{"--project", p.ID, "--force", "--ignore-occupants", wt}); err == nil {
		t.Fatal("forced remove went ahead after the archive wrote a file")
	}
	if _, err := os.Stat(filepath.Join(wt, "written-by-archive.txt")); err != nil {
		t.Fatalf("worktree removed: %v", err)
	}
}
