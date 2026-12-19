package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"loom/internal/agent/model"
	"loom/internal/automation"
	"loom/internal/server"
	"loom/internal/workspace"
	"loom/internal/workspace/workspacetest"
)

func TestE2EAutomationSettingsAreOffAndFullyWired(t *testing.T) {
	t.Parallel()
	e := newE2E(t)
	e.startDaemon()
	e.token = strings.TrimSpace(mustLoomd(t, e, "token"))
	var state automation.Status
	if code := e.api("GET", "/api/automation/settings", nil, &state); code != 200 {
		t.Fatal(code)
	}
	if state.CrossReview || state.FailureFeedback {
		t.Fatal("automation must start disabled")
	}
	if state.Unavailable.CrossReview != "" || state.Unavailable.FailureFeedback != "" {
		t.Fatalf("integration gaps: %+v", state)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"failureFeedback": true}, &state); code != 200 || !state.FailureFeedback {
		t.Fatal(code)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"crossReview": true}, &state); code != 200 || !state.CrossReview {
		t.Fatal(code, state)
	}
	if code := e.api("PUT", "/api/automation/settings", map[string]bool{"failureFeedback": false}, &state); code != 200 {
		t.Fatal(code)
	}
	path := filepath.Join(e.base, "config", "loom", "automation.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("settings not saved privately: %v %v", info, err)
	}
}

func mustLoomd(t *testing.T, e *e2e, args ...string) string {
	t.Helper()
	out, err := e.loomd(args...)
	if err != nil {
		t.Fatalf("argo %v: %v %s", args, err, out)
	}
	return out
}

func TestAutomationBranchOwnerRequiresUniqueExactCheckout(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q", "-b", "feature", repo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	branch := automation.Branch{WS: "ws", Repo: repo, Name: "feature"}
	view := func(id, cwd string) server.AgentSnapshot {
		return server.AgentSnapshot{Manifest: model.Manifest{ID: id, WorkspaceID: "ws", CWD: cwd}, Snapshot: model.Snapshot{Agents: []model.Agent{{Status: model.Active}}}}
	}
	views := []server.AgentSnapshot{view("outside-nongit-agent", base), view("owner", repo)}
	if owner, err := ownerInSnapshots(context.Background(), repo, branch, views); err != nil || owner != "owner" {
		t.Fatalf("owner: %q %v", owner, err)
	}
	views = append(views, view("another", repo))
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatal(err)
	}
	branch.Name = "wrong-branch"
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views[:2]); err == nil {
		t.Fatal("wrong-branch owner selected")
	}
	branch.Name = "feature"
	views[1].Snapshot.Agents[0].Interrupted = true
	if _, err := ownerInSnapshots(context.Background(), repo, branch, views[:2]); err == nil {
		t.Fatal("interrupted owner selected")
	}
}

func TestAutomationSameNamedTagDoesNotShadowBranch(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	t.Setenv("HOME", base)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "runtime"))

	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	gitRun := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.invalid",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.invalid",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun("init", "-q", "-b", "v1")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun("add", "a.txt")
	gitRun("commit", "-q", "-m", "init")
	gitRun("tag", "v1")
	if short := gitRun("symbolic-ref", "--quiet", "--short", "HEAD"); short != "heads/v1" {
		t.Fatalf("precondition: symbolic-ref --short HEAD = %q, want heads/v1", short)
	}

	store := workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	ws, err := workspacetest.Create(store, "auto-tag", []workspace.Root{{Path: repo, Name: "repo", Kind: "repo"}})
	if err != nil {
		t.Fatal(err)
	}
	f := &features{}
	f.srv.Store(&server.Server{WS: store})
	ctx := context.Background()

	got, err := f.branchAt(ctx, ws.ID, repo, "v1")
	if err != nil {
		t.Fatalf("branchAt with same-named tag: %v", err)
	}
	if got != (automation.Branch{WS: ws.ID, Repo: repo, Name: "v1"}) {
		t.Fatalf("branchAt = %+v, want Name=v1", got)
	}
	gotEmptyWant, err := f.branchAt(ctx, ws.ID, repo, "")
	if err != nil || gotEmptyWant.Name != "v1" {
		t.Fatalf("branchAt(want=\"\") = %+v err=%v, want Name=v1", gotEmptyWant, err)
	}
	if _, err := f.branchAt(ctx, ws.ID, repo, "other"); err == nil || !strings.Contains(err.Error(), "当前分支 v1 与失败来源分支 other 不一致") {
		t.Fatalf("branchAt mismatch err = %v", err)
	}

	views := []server.AgentSnapshot{{
		Manifest: model.Manifest{ID: "owner-v1", WorkspaceID: ws.ID, CWD: repo},
		Snapshot: model.Snapshot{Agents: []model.Agent{{Status: model.Active}}},
	}}
	if owner, err := ownerInSnapshots(ctx, repo, got, views); err != nil || owner != "owner-v1" {
		t.Fatalf("ownerInSnapshots on branch v1 with tag v1 = (%q, %v), want owner-v1", owner, err)
	}

	// Slash branch with same-named tag.
	gitRun("checkout", "-q", "-b", "release/v1")
	gitRun("tag", "release/v1")
	gotSlash, err := f.branchAt(ctx, ws.ID, repo, "release/v1")
	if err != nil || gotSlash.Name != "release/v1" {
		t.Fatalf("branchAt(release/v1) = %+v err=%v", gotSlash, err)
	}
	if owner, err := ownerInSnapshots(ctx, repo, gotSlash, views); err != nil || owner != "owner-v1" {
		t.Fatalf("ownerInSnapshots(release/v1) = (%q, %v), want owner-v1", owner, err)
	}

	// Literal branch named "heads/v1" retains its exact name.
	gitRun("checkout", "-q", "-b", "heads/v1")
	gotHeads, err := f.branchAt(ctx, ws.ID, repo, "heads/v1")
	if err != nil || gotHeads.Name != "heads/v1" {
		t.Fatalf("branchAt(heads/v1) = %+v err=%v", gotHeads, err)
	}

	// Detached HEAD and non-branch symbolic ref must fail in both branchAt and ownerInSnapshots.
	gitRun("checkout", "-q", "--detach", "HEAD")
	if _, err := f.branchAt(ctx, ws.ID, repo, ""); err == nil {
		t.Fatal("branchAt succeeded on detached HEAD")
	}
	if _, err := ownerInSnapshots(ctx, repo, got, views); err == nil {
		t.Fatal("ownerInSnapshots succeeded on detached HEAD")
	}
	gitRun("symbolic-ref", "HEAD", "refs/tags/v1")
	if _, err := f.branchAt(ctx, ws.ID, repo, ""); err == nil || !strings.Contains(err.Error(), "未检出本地分支") {
		t.Fatalf("branchAt(refs/tags/v1) err = %v, want non-branch ref error", err)
	}
	if _, err := ownerInSnapshots(ctx, repo, automation.Branch{WS: ws.ID, Repo: repo, Name: "refs/tags/v1"}, views); err == nil || !strings.Contains(err.Error(), "未检出本地分支") {
		t.Fatalf("ownerInSnapshots(refs/tags/v1) err = %v, want non-branch ref error", err)
	}
}

// Regression for automation-owner-aborts-on-unrelated-agent-missing-cwd:
// An unrelated live agent whose worktree/CWD was deleted (or is empty, ENOTDIR,
// or non-worktree .git dir) must not abort owner lookup for the active branch,
// while ambiguity ("多个") and real context/permission errors remain fail-closed.
func TestAutomationOwnerSkipsMissingOrNonWorktreeUnrelatedAgentCWD(t *testing.T) {
	if isolate(t) {
		return
	}
	base := t.TempDir()
	base, _ = filepath.EvalSymlinks(base)
	repo := filepath.Join(base, "repo")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", "-b", "feat/live", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	regularFile := filepath.Join(base, "not-a-dir")
	if err := os.WriteFile(regularFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := automation.Branch{WS: "ws", Repo: repo, Name: "feat/live"}
	view := func(id, cwd string) server.AgentSnapshot {
		return server.AgentSnapshot{
			Manifest: model.Manifest{ID: id, WorkspaceID: "ws", CWD: cwd},
			Snapshot: model.Snapshot{Agents: []model.Agent{{Status: model.Active}}},
		}
	}

	deletedBefore := filepath.Join(base, "wt-deleted-before")
	deletedAfter := filepath.Join(base, "wt-deleted-after")
	views := []server.AgentSnapshot{
		view("stale-before", deletedBefore),
		view("empty-cwd", ""),
		view("enotdir-cwd", filepath.Join(regularFile, "child")),
		view("dotgit-cwd", filepath.Join(repo, ".git")),
		view("live-owner", repo),
		view("stale-after", deletedAfter),
	}
	owner, err := ownerInSnapshots(context.Background(), repo, branch, views)
	if err != nil || owner != "live-owner" {
		t.Fatalf("ownerInSnapshots with deleted/non-worktree unrelated agents = (%q, %v), want (live-owner, nil)", owner, err)
	}

	// Ambiguity check stays fail-closed even alongside deleted unrelated agents.
	ambigViews := append(views, view("second-owner", repo))
	if _, err := ownerInSnapshots(context.Background(), repo, branch, ambigViews); err == nil || !strings.Contains(err.Error(), "多个") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}

	// Canceled context must fail closed rather than reporting "no online owner".
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ownerInSnapshots(canceledCtx, repo, branch, []server.AgentSnapshot{view("live-owner", repo)}); err == nil || strings.Contains(err.Error(), "没有在线的负责 Agent") {
		t.Fatalf("canceled context should fail closed, got %v", err)
	}

	// Permission error on an existing unreadable parent dir must fail closed (when not running as root).
	if os.Geteuid() != 0 {
		noPerm := filepath.Join(base, "no-perm")
		if err := os.Mkdir(noPerm, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(noPerm, 0000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(noPerm, 0700) })
		permViews := []server.AgentSnapshot{view("unreadable", filepath.Join(noPerm, "sub")), view("live-owner", repo)}
		if _, err := ownerInSnapshots(context.Background(), repo, branch, permViews); err == nil {
			t.Fatal("permission error on CWD must fail closed, not be swallowed")
		}
	}
}
