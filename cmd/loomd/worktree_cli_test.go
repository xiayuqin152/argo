package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	if err := set("--port-base", "22000", "--copy", "other"); err == nil || !strings.Contains(err.Error(), "路径不在复制列表里") {
		t.Fatalf("invalid copy configuration: %v", err)
	}
	if got := show(); got.PortBase != 21000 || got.Config.TimeoutSeconds != 60 || !slices.Equal(got.Config.Copy, []string{"fixture"}) {
		t.Fatalf("rejected save changed settings: %+v", got)
	}

	results := make(chan error, 2)
	go func() { results <- set("--port-base", "23000", "--init", "setup") }()
	go func() { results <- set("--port-base", "0", "--archive", "archive") }()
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
