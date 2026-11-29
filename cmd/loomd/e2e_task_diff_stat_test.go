package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
)

func TestE2ETaskDiffStatUntrackedSummary(t *testing.T) {
	e := newE2E(t)
	t.Parallel()
	repo := filepath.Join(e.base, "repo")
	workloadRepo(t, repo)
	wt := filepath.Join(e.base, "worktree")
	gitIn(t, repo, "worktree", "add", "-qb", "feat/stat", wt, "main")
	const id = "diff-stat"
	m := providers.TaskMeta{
		ID: id, Workdir: wt, WriteRoot: wt, Status: providers.TaskDone, Created: time.Now(),
		Worktree: &providers.TaskWorktree{
			Repo: repo, Path: wt, Branch: "feat/stat", Base: "main", BaseCommit: gitIn(t, repo, "rev-parse", "main"),
		},
	}
	dir := filepath.Join(e.state, "loom", "tasks", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	meta, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0600); err != nil {
		t.Fatal(err)
	}
	if out, code := e.loomdIn(nil, "task", "diff", id, "--stat"); code != 0 || strings.Contains(out, "未跟踪文件") {
		t.Fatalf("clean stat: %d %q", code, out)
	}

	// Cache-shaped paths, all private and empty. Summary modes must enumerate
	// every path without producing a patch or reading cache file contents.
	const files = 1025
	paths := make([]string, 0, files)
	for i := 0; i < files; i++ {
		path := fmt.Sprintf(".cache/go-build/%02x/%064x-a", i%256, i)
		paths = append(paths, path)
		file := filepath.Join(wt, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	wantPaths := strings.Split(gitIn(t, wt, "ls-files", "--others", "--exclude-standard"), "\n")
	if len(wantPaths) != files {
		t.Fatalf("fixture has %d untracked paths, want %d", len(wantPaths), files)
	}
	out, code := e.loomdIn(nil, "task", "diff", id, "--stat")
	t.Logf("stat: files=%d bytes=%d lines=%d", files, len(out), strings.Count(out, "\n"))
	if code != 0 || !strings.Contains(out, "1025 个未跟踪文件") ||
		!strings.Contains(out, "argo task diff "+id+" --name-only") ||
		strings.Contains(out, ".cache/go-build/") || len(out) > 1024 || strings.Count(out, "\n") > 8 {
		t.Fatalf("stat summary must show 1025 untracked files and a full-path command within 1024 bytes/8 lines: exit=%d bytes=%d lines=%d", code, len(out), strings.Count(out, "\n"))
	}

	for _, mode := range []string{"--stat", "--name-only"} {
		out, code := e.loomdIn(nil, "task", "diff", id, mode, "--json")
		if code != 0 {
			t.Fatalf("%s JSON: exit=%d", mode, code)
		}
		var d providers.TaskDiff
		if err := json.Unmarshal([]byte(out), &d); err != nil {
			t.Fatal(err)
		}
		if d.Mode != strings.TrimPrefix(mode, "--") || !reflect.DeepEqual(d.Untracked, wantPaths) || d.UntrackedDiff != "" {
			t.Fatalf("%s JSON lost paths or read content: mode=%q paths=%d patchBytes=%d", mode, d.Mode, len(d.Untracked), len(d.UntrackedDiff))
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &fields); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"task", "repo", "branch", "base", "base_commit", "path", "mode", "source", "commits", "committed", "staged", "unstaged", "untracked"} {
			if _, ok := fields[key]; !ok {
				t.Fatalf("%s JSON missing field %s", mode, key)
			}
		}
		if len(fields) != 13 {
			t.Fatalf("%s JSON schema changed: %d fields", mode, len(fields))
		}
	}
	out, code = e.loomdIn(nil, "task", "diff", id, "--name-only")
	if code != 0 || strings.Contains(out, "@@") {
		t.Fatalf("name-only: exit=%d", code)
	}
	var listed []string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "  .cache/go-build/") {
			listed = append(listed, strings.TrimPrefix(line, "  "))
		}
	}
	if !reflect.DeepEqual(listed, wantPaths) {
		t.Fatalf("name-only lost paths: got=%d want=%d", len(listed), len(wantPaths))
	}
	t.Logf("name-only: paths=%d bytes=%d; JSON stat/name-only: all 13 fields and %d paths retained", len(listed), len(out), files)

	for _, path := range paths[1:] {
		if err := os.Remove(filepath.Join(wt, filepath.FromSlash(path))); err != nil {
			t.Fatal(err)
		}
	}
	out, code = e.loomdIn(nil, "task", "diff", id, "--stat")
	if code != 0 || !strings.Contains(out, "1 个未跟踪文件") || strings.Contains(out, paths[0]) || len(out) > 1024 {
		t.Fatalf("one-file stat: %d %q", code, out)
	}
}
