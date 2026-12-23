package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/control"
	"loom/internal/workspace"
	"loom/internal/worktrees/protection"
)

// M4: the deletion commands run in a CLI process, but the editor, review and
// ext keep state lives in serve. These tests run the real CLI entry points
// against a control socket that answers like serve's worktree.protection.

// cliHome gives the test a private HOME/XDG set, so the control socket and
// Argo state are its own.
func cliHome(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for _, k := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(k, filepath.Join(base, k))
	}
	return base
}

// serveProtection answers worktree.protection as serve does: one snapshot per
// requested path plus the caller's optional read error.
func serveProtection(t *testing.T, answer func(paths []string) (map[string]protection.Protection, error)) {
	t.Helper()
	path, err := control.SocketPath()
	if err != nil {
		t.Fatal(err)
	}
	srv := control.NewServer()
	srv.Handle("cli.operator", func(_ context.Context, _ control.Request) (any, error) {
		return map[string]any{"operator": true}, nil
	})
	srv.Handle("worktree.protection", func(_ context.Context, req control.Request) (any, error) {
		var p struct {
			Paths []string `json:"paths"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &control.Error{Msg: "参数无效：" + err.Error(), Code: control.CodeUsage}
		}
		got, err := answer(p.Paths)
		if err != nil {
			return nil, err
		}
		return map[string]any{"worktrees": got}, nil
	})
	if err := srv.Listen(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
}

// gitCLI runs git for the CLI tests and returns trimmed output.
func gitCLI(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.com", "-c", "user.name=t", "-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// cliWorktreeFixture makes a repository, one linked worktree on its own
// branch, and a Project containing the repository.
func cliWorktreeFixture(t *testing.T, base string) (repo, wt, project string) {
	t.Helper()
	repo, wt = filepath.Join(base, "repo"), filepath.Join(base, "wt")
	gitCLI(t, base, "init", "-q", "-b", "main", repo)
	gitCLI(t, repo, "commit", "-q", "--allow-empty", "-m", "base")
	gitCLI(t, repo, "worktree", "add", "-q", "-b", "wt", wt)
	store, err := workspace.Open()
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := store.CreateProject("p", repo)
	if err != nil {
		t.Fatal(err)
	}
	return repo, wt, p.ID
}

// cliTaskFixture records a finished task whose checkout is wt, exactly as
// `task start --worktree` records it (meta.json is the contract ReadTask
// reads).
func cliTaskFixture(t *testing.T, id, repo, wt string) {
	t.Helper()
	now := time.Now().UTC()
	m := providers.TaskMeta{
		ID: id, TaskID: id, ProtocolVersion: providers.TaskProtocolVersion, CLI: "claude", Engine: "claude", Profile: "CC", Autonomy: "full",
		Workdir: wt, WriteRoot: wt, Status: providers.TaskDone, Outcome: providers.OutcomeReportedDone,
		Created: now, Finished: &now,
		Worktree: &providers.TaskWorktree{Repo: repo, Branch: "wt", Base: "main", BaseCommit: gitCLI(t, repo, "rev-parse", "main"), Path: wt},
	}
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
		t.Fatal(err)
	}
}

func protectionReasons() protection.Protection {
	return protection.Protection{Reasons: []protection.KeepReason{
		{Kind: "editor", Label: "1 个未保存的编辑器修改", Items: []protection.KeepItem{{Label: "main.go", Stamp: "v1"}}},
		{Kind: "review", Label: "1 条未发送的审阅评论", Stamp: "c1"},
	}}
}

func TestWorktreeRemoveCLIRefusesNonGitKeepReasons(t *testing.T) {
	base := cliHome(t)
	_, wt, project := cliWorktreeFixture(t, base)
	serveProtection(t, func(paths []string) (map[string]protection.Protection, error) {
		out := make(map[string]protection.Protection, len(paths))
		for _, path := range paths {
			if filepath.Clean(path) == filepath.Clean(wt) {
				out[path] = protectionReasons()
			} else {
				out[path] = protection.Protection{}
			}
		}
		return out, nil
	})

	err := worktreeRemove([]string{"--project", project, wt})
	if err == nil || !strings.Contains(err.Error(), "1 个未保存的编辑器修改") || !strings.Contains(err.Error(), "--ignore-protection") || !strings.Contains(err.Error(), "工作树管理") {
		t.Fatalf("refusal: %v", err)
	}
	// --force covers Git changes and ignored files only.
	if err := worktreeRemove([]string{"--project", project, "--force", wt}); err == nil || !strings.Contains(err.Error(), "未发送的审阅评论") {
		t.Fatalf("--force bypassed non-Git keep reasons: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree removed: %v", err)
	}
	// The explicit override (whose refusal listed them) deletes it. A
	// partially readable process table is unknown, not safe, so the same
	// explicit occupant confirmation the refusal named is also required, and
	// the Git side is no longer "safe" for the --ignore-protection shortcut.
	if err := worktreeRemove([]string{"--project", project, "--force", "--ignore-protection", "--ignore-occupants", wt}); err != nil {
		t.Fatalf("--ignore-protection removal: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
}

func TestWorktreeRemoveCLIRefusesUnreadableProtection(t *testing.T) {
	base := cliHome(t)
	_, wt, project := cliWorktreeFixture(t, base)
	// No control socket at all: serve is not running, so the CLI cannot know
	// what is kept. It must not delete.
	err := worktreeRemove([]string{"--project", project, wt})
	if err == nil || !strings.Contains(err.Error(), "无法从 Argo 读取非 Git 保留状态") {
		t.Fatalf("removal without a daemon: %v", err)
	}
	if err := worktreeRemove([]string{"--project", project, "--ignore-protection", wt}); err == nil || !strings.Contains(err.Error(), "无法读取非 Git 保留状态") {
		t.Fatalf("--ignore-protection bypassed an unreadable snapshot: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("worktree removed: %v", err)
	}
}

func TestTaskWorktreeRemoveCLIRefusesNonGitKeepReasons(t *testing.T) {
	base := cliHome(t)
	repo, wt, _ := cliWorktreeFixture(t, base)
	cliTaskFixture(t, "tw", repo, wt)
	serveProtection(t, func(paths []string) (map[string]protection.Protection, error) {
		out := make(map[string]protection.Protection, len(paths))
		for _, path := range paths {
			if filepath.Clean(path) == filepath.Clean(wt) {
				out[path] = protectionReasons()
			} else {
				out[path] = protection.Protection{}
			}
		}
		return out, nil
	})

	err := taskWorktree([]string{"remove", "tw"})
	if err == nil || !strings.Contains(err.Error(), "1 个未保存的编辑器修改") || !strings.Contains(err.Error(), "--ignore-protection") {
		t.Fatalf("task worktree refusal: %v", err)
	}
	if err := taskWorktree([]string{"remove", "tw", "--force"}); err == nil || !strings.Contains(err.Error(), "未发送的审阅评论") {
		t.Fatalf("--force bypassed non-Git keep reasons: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("task worktree removed: %v", err)
	}
	if err := taskWorktree([]string{"remove", "tw", "--ignore-protection", "--ignore-occupants"}); err != nil {
		t.Fatalf("--ignore-protection removal: %v", err)
	}
	if _, err := os.Stat(wt); !os.IsNotExist(err) {
		t.Fatalf("task worktree still exists: %v", err)
	}
}

func TestTaskWorktreeRemoveCLIRefusesUnreadableProtection(t *testing.T) {
	base := cliHome(t)
	repo, wt, _ := cliWorktreeFixture(t, base)
	cliTaskFixture(t, "tw", repo, wt)

	err := taskWorktree([]string{"remove", "tw"})
	if err == nil || !strings.Contains(err.Error(), "无法读取非 Git 保留状态") {
		t.Fatalf("removal without a daemon: %v", err)
	}
	if _, err := os.Stat(wt); err != nil {
		t.Fatalf("task worktree removed: %v", err)
	}
}
