package providers

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/worktrees/protection"
)

// The task and race removals must read the same non-Git keep state as the
// worktree manager (M4). These tests pin each refusal: a removal the manager
// would keep must also keep here, and an unreadable snapshot never deletes.

// stubWorktreeProtection replaces the reader for one test and restores it.
func stubWorktreeProtection(t *testing.T, f func(context.Context, []string) (map[string]protection.Protection, error)) {
	t.Helper()
	old := WorktreeProtection
	WorktreeProtection = f
	t.Cleanup(func() { WorktreeProtection = old })
}

// protectionFor returns a reader that keeps only the named path.
func protectionFor(path string, p protection.Protection) func(context.Context, []string) (map[string]protection.Protection, error) {
	return func(_ context.Context, paths []string) (map[string]protection.Protection, error) {
		out := make(map[string]protection.Protection, len(paths))
		for _, got := range paths {
			if filepath.Clean(got) == filepath.Clean(path) {
				out[got] = p
			} else {
				out[got] = protection.Protection{}
			}
		}
		return out, nil
	}
}

// keptWork is what the editor and review features report: an unsaved buffer
// and a comment that was written but never sent.
var keptWork = protection.Protection{Reasons: []protection.KeepReason{
	{Kind: "editor", Label: "1 个未保存的编辑器修改", Items: []protection.KeepItem{{Label: "main.go", Stamp: "v1"}}},
	{Kind: "review", Label: "1 条未发送的审阅评论", Stamp: "c1"},
}}

func TestRemoveTaskWorktreeRefusesNonGitWork(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/protected", "HEAD", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "wt-protected", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")
	stubWorktreeProtection(t, protectionFor(plan.Path, keptWork))

	_, err = RemoveTaskWorktree(meta.ID, RemoveOptions{})
	if err == nil || !errors.Is(err, ErrWorktreeProtected) {
		t.Fatalf("protected removal: %v", err)
	}
	for _, want := range []string{"1 个未保存的编辑器修改", "main.go", "1 条未发送的审阅评论", "工作树管理", "--ignore-protection"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal lacks %q: %v", want, err)
		}
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatalf("protected worktree was removed: %v", err)
	}
	// --force covers .gitignore and Git state, never unsaved editor work.
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{Force: true}); err == nil || !errors.Is(err, ErrWorktreeProtected) {
		t.Fatalf("forced removal bypassed protection: %v", err)
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatalf("forced removal deleted the worktree: %v", err)
	}
	// The explicit override deletes it; the branch stays as usual.
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{IgnoreProtection: true}); err != nil {
		t.Fatalf("--ignore-protection removal: %v", err)
	}
	if _, err := os.Stat(plan.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
	if out := gitFixture(t, repo, "branch", "--list", plan.Branch); out == "" {
		t.Fatal("branch was deleted")
	}
}

func TestRemoveTaskWorktreeRefusesUnreadableProtection(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	plan, err := planTaskWorktree(repo, "feat/unknown", "HEAD", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := createTaskWorktree(plan); err != nil {
		t.Fatal(err)
	}
	meta := TaskMeta{ID: "wt-unknown", CLI: "claude", Engine: "claude", Autonomy: AutonomyFull, Workdir: plan.Path, WriteRoot: plan.Path, Worktree: plan, Status: TaskDone, Created: time.Now()}
	writeTaskFixture(t, meta, "do work")

	stubWorktreeProtection(t, func(context.Context, []string) (map[string]protection.Protection, error) {
		return nil, errors.New("编辑器没有连接")
	})
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !errors.Is(err, ErrProtectionUnreadable) || !strings.Contains(err.Error(), "编辑器没有连接") {
		t.Fatalf("unreadable protection removal: %v", err)
	}
	// An explicit override does not make an unreadable snapshot deletable:
	// nothing could be listed for the user to accept.
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{IgnoreProtection: true}); err == nil || !errors.Is(err, ErrProtectionUnreadable) {
		t.Fatalf("--ignore-protection bypassed an unreadable snapshot: %v", err)
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatalf("worktree was removed with unreadable protection: %v", err)
	}
	// A process with no reader at all refuses too, never assumes empty.
	stubWorktreeProtection(t, nil)
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err == nil || !errors.Is(err, ErrProtectionUnreadable) {
		t.Fatalf("nil protection reader removal: %v", err)
	}
	if _, err := os.Stat(plan.Path); err != nil {
		t.Fatalf("worktree removed without a protection reader: %v", err)
	}
	// The refusal was not a permanent state: with a readable, empty snapshot
	// the same removal goes through.
	stubWorktreeProtection(t, protectionFor(plan.Path, protection.Protection{}))
	if _, err := RemoveTaskWorktree(meta.ID, RemoveOptions{}); err != nil {
		t.Fatalf("removal with empty protection: %v", err)
	}
	if _, err := os.Stat(plan.Path); !os.IsNotExist(err) {
		t.Fatalf("worktree still exists: %v", err)
	}
}

func TestRacePickRefusesLoserWithNonGitWork(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "rp", "alpha", "beta")
	loser := rec.Members[0] // picking beta removes alpha
	if loser.Name != "alpha" {
		t.Fatalf("fixture order: %+v", rec.Members)
	}
	stubWorktreeProtection(t, protectionFor(loser.Path, keptWork))

	before := snapshot(t, e, rec)
	_, err := PickRace(rec.ID, "beta", false, RemoveOptions{})
	var re *RaceError
	if err == nil || !errors.As(err, &re) || re.Kind != "conflict" {
		t.Fatalf("expected a conflict refusal, got %v", err)
	}
	for _, want := range []string{"1 个未保存的编辑器修改", "1 条未发送的审阅评论", "工作树管理", "--ignore-protection"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("refusal lacks %q: %v", want, err)
		}
	}
	if after := snapshot(t, e, rec); after != before {
		t.Fatalf("a refused pick changed state:\nbefore %q\nafter  %q", before, after)
	}

	res, err := PickRace(rec.ID, "beta", false, RemoveOptions{IgnoreProtection: true})
	if err != nil {
		t.Fatalf("--ignore-protection pick: %v", err)
	}
	if res.Winner != "beta" || len(res.Removed) != 1 || res.Removed[0].Member != "alpha" {
		t.Fatalf("pick result: %+v", res)
	}
	if _, err := os.Stat(loser.Path); !os.IsNotExist(err) {
		t.Fatalf("loser worktree still exists: %v", err)
	}
}

func TestRacePickRefusesUnreadableProtection(t *testing.T) {
	if isolate(t) {
		return
	}
	e := raceEnv(t)
	rec := e.fixtureRace(t, "ru", "alpha", "beta")
	stubWorktreeProtection(t, func(context.Context, []string) (map[string]protection.Protection, error) {
		return nil, errors.New("审阅评论读取失败")
	})

	before := snapshot(t, e, rec)
	_, err := PickRace(rec.ID, "beta", false, RemoveOptions{})
	var re *RaceError
	if err == nil || !errors.As(err, &re) || re.Kind != "conflict" || !strings.Contains(err.Error(), "审阅评论读取失败") {
		t.Fatalf("unreadable protection pick: %v", err)
	}
	if after := snapshot(t, e, rec); after != before {
		t.Fatalf("a refused pick changed state:\nbefore %q\nafter  %q", before, after)
	}
}
