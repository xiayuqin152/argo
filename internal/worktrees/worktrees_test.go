package worktrees

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/agent/providers"
	"loom/internal/gitx"
	"loom/internal/paths"
	"loom/internal/workspace"
	"loom/internal/worktreesetup"
)

type fixture struct {
	t           *testing.T
	store       *workspace.Store
	project     workspace.Project
	repo        string
	wts         string
	terminals   []Terminal
	termErr     error
	hook        func(context.Context, BeforeRemoveRequest) error
	after       func(context.Context, BeforeRemoveRequest)
	sizeTO      time.Duration
	measure     func(context.Context, string) (int64, error)
	worktrees   map[string]string // branch -> path
	now         func() time.Time
	setupBusy   func(string) (bool, error)
	readStatus  func(context.Context, string, int, int) (gitx.WorkTreeStatus, error)
	sharedSetup bool
	protect     ProtectionReader
	occupants   func(context.Context, []string, []int) (map[string][]Occupant, error)
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture", "GIT_COMMITTER_EMAIL=fixture@invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(base, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("HOME", filepath.Join(base, "home"))

	f := &fixture{t: t, wts: filepath.Join(base, "wts"), worktrees: map[string]string{}}
	// Git-only fixtures explicitly have no outside processes. Nil means the
	// host could not observe its process table, not an empty table.
	f.occupants = func(context.Context, []string, []int) (map[string][]Occupant, error) { return nil, nil }
	if err := os.MkdirAll(f.wts, 0700); err != nil {
		t.Fatal(err)
	}
	f.repo = filepath.Join(base, "repo")
	if err := os.MkdirAll(f.repo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(f.repo, "base.txt"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-qm", "base")

	f.store = workspace.OpenAt(filepath.Join(base, "workspaces.json"))
	p, _, err := f.store.CreateProject("p", f.repo)
	if err != nil {
		t.Fatal(err)
	}
	f.project = p
	return f
}

func (f *fixture) add(branch string) string {
	f.t.Helper()
	path := filepath.Join(f.wts, strings.ReplaceAll(branch, "/", "-"))
	git(f.t, f.repo, "worktree", "add", "-q", "-b", branch, path)
	f.worktrees[branch] = path
	return path
}

func (f *fixture) commit(branch, file, body string) {
	f.t.Helper()
	path := f.worktrees[branch]
	if err := os.WriteFile(filepath.Join(path, file), []byte(body), 0600); err != nil {
		f.t.Fatal(err)
	}
	git(f.t, path, "add", "-A")
	git(f.t, path, "commit", "-qm", branch+" change")
}

func (f *fixture) service() *Service {
	opts := Options{
		Store: f.store,
		Terminals: func() ([]Terminal, error) {
			return f.terminals, f.termErr
		},
		BeforeRemove: f.hook,
		SetupBusy:    f.setupBusy,
		Protect:      f.protect,
		Occupants:    f.occupants,
		AfterRemove:  f.after,
		SizeTimeout:  f.sizeTO,
		Measure:      f.measure,
		Now:          f.now,
	}
	if f.readStatus != nil {
		opts.ReadStatus = f.readStatus
	} else if f.sharedSetup {
		opts.ReadStatus = worktreesetup.ReadWorkTreeStatus
		opts.DetachShared = worktreesetup.DetachSharedLinks
	}
	return New(opts)
}

func (f *fixture) withHeads(o BatchOptions) BatchOptions {
	f.t.Helper()
	res := f.listed(f.t)
	o.ExpectedHeads = map[string]string{}
	for _, path := range o.Paths {
		o.ExpectedHeads[path] = "not-a-worktree"
		for _, e := range res.Worktrees {
			if paths.Canonical(e.Path) == paths.Canonical(path) {
				o.ExpectedHeads[path] = e.Head
				break
			}
		}
	}
	return o
}

func (f *fixture) task(id, status, path string) {
	f.t.Helper()
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		f.t.Fatal(err)
	}
	meta := map[string]any{
		"id": id, "name": "任务 " + id, "cli": "claude", "engine": "claude", "autonomy": "full",
		"workdir": path, "status": status, "created": time.Now().UTC().Format(time.RFC3339Nano),
		"worktree": map[string]any{"repo": f.repo, "branch": "tasked", "base": "main", "path": path},
	}
	b, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) listed(t *testing.T) ListResult {
	t.Helper()
	res, err := f.service().List(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func entryOf(t *testing.T, res ListResult, path string) Entry {
	t.Helper()
	for _, e := range res.Worktrees {
		if paths.Canonical(e.Path) == paths.Canonical(path) {
			return e
		}
	}
	t.Fatalf("listing has no %s: %+v", path, res.Worktrees)
	return Entry{}
}

func TestListClassifiesWorktrees(t *testing.T) {
	f := newFixture(t)
	clean := f.add("clean")
	dirtyTracked := f.add("dirty-tracked")
	if err := os.WriteFile(filepath.Join(dirtyTracked, "base.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dirtyUntracked := f.add("dirty-untracked")
	if err := os.WriteFile(filepath.Join(dirtyUntracked, "new.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unmerged := f.add("unmerged")
	f.commit("unmerged", "a.txt", "a\n")
	merged := f.add("merged")
	f.commit("merged", "m.txt", "m\n")
	git(t, f.repo, "merge", "-q", "--ff-only", "merged")
	locked := f.add("locked")
	git(t, f.repo, "worktree", "lock", "--reason", "agent busy", locked)
	prunable := f.add("prunable")
	if err := os.RemoveAll(prunable); err != nil {
		t.Fatal(err)
	}
	runTerm := f.add("terminal-run")
	f.terminals = []Terminal{{ID: "t1", Title: "shell", CwdNow: filepath.Join(runTerm, "sub"), Alive: true}}
	runTask := f.add("task-run")
	f.task("run-task", "running", runTask)
	tasked := f.add("tasked")
	f.task("done-task", "done", tasked)

	res := f.listed(t)

	if e := entryOf(t, res, f.repo); !e.Main || e.Safe {
		t.Fatalf("main entry: %+v", e)
	}
	if e := entryOf(t, res, clean); !e.Safe || !e.Merged || e.Base != "main" || e.Tracked != 0 || e.Untracked != 0 {
		t.Fatalf("clean entry: %+v", e)
	}
	if e := entryOf(t, res, dirtyTracked); e.Safe || e.Tracked != 1 || len(e.Changed) == 0 {
		t.Fatalf("dirty tracked: %+v", e)
	}
	if e := entryOf(t, res, dirtyUntracked); e.Safe || e.Untracked != 1 {
		t.Fatalf("dirty untracked: %+v", e)
	}
	if e := entryOf(t, res, unmerged); e.Safe || e.Merged || e.Ahead != 1 {
		t.Fatalf("unmerged: %+v", e)
	}
	if e := entryOf(t, res, merged); !e.Safe || !e.Merged || e.Ahead != 0 {
		t.Fatalf("merged: %+v", e)
	}
	if e := entryOf(t, res, locked); e.Safe || !e.Locked || e.LockReason != "agent busy" {
		t.Fatalf("locked: %+v", e)
	}
	if e := entryOf(t, res, prunable); e.Safe || !e.Prunable || !e.Missing {
		t.Fatalf("prunable: %+v", e)
	}
	if e := entryOf(t, res, runTerm); e.Safe || !e.Running {
		t.Fatalf("terminal-run: %+v", e)
	}
	if e := entryOf(t, res, runTask); e.Safe || !e.Running {
		t.Fatalf("task-run: %+v", e)
	}
	if e := entryOf(t, res, tasked); !e.Safe || len(e.Associations) != 1 || e.Associations[0].Kind != "task" {
		t.Fatalf("tasked: %+v", e)
	}
	if res.SafeCount != 3 { // clean + merged + tasked
		t.Fatalf("safe count %d: %+v", res.SafeCount, res.Worktrees)
	}
	if res.PrunableCount != 1 {
		t.Fatalf("prunable count %d", res.PrunableCount)
	}
	// Disk usage is measured for existing checkout; the prunable one stays unknown.
	if e := entryOf(t, res, clean); e.SizeBytes == nil || *e.SizeBytes <= 0 {
		t.Fatalf("clean size: %+v", e)
	}
	if e := entryOf(t, res, prunable); e.SizeBytes != nil {
		t.Fatalf("prunable size should be unknown: %+v", e)
	}
}

func ignoreSetup(t *testing.T, repo string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte(".env.local\nnode_modules/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-qm", "ignore")
}

func TestIgnoredFilesAreCountedAndNotSafeToDeleteSilently(t *testing.T) {
	f := newFixture(t)
	ignoreSetup(t, f.repo)
	ignored := f.add("ignored")
	if err := os.WriteFile(filepath.Join(ignored, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(ignored, "node_modules", "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ignored, "node_modules", "pkg", "index.js"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := f.service()

	e := entryOf(t, f.listed(t), ignored)
	if e.Tracked != 0 || e.Untracked != 0 {
		t.Fatalf("ignored files counted as changes: %+v", e)
	}
	if e.Ignored != 2 {
		t.Fatalf("ignored count = %d: %+v", e.Ignored, e)
	}
	if !e.Safe || e.Unremovable != "" {
		t.Fatalf("ignored-only worktree should stay safe but require confirmation: %+v", e)
	}
	if strings.Join(e.IgnoredSample, ",") != ".env.local,node_modules/" {
		t.Fatalf("ignored sample = %v", e.IgnoredSample)
	}

	_, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: ignored})
	var force *ForceRequired
	if !errors.As(err, &force) {
		t.Fatalf("ignored files removed without confirmation: %v", err)
	}
	if !strings.Contains(force.Error(), "被 .gitignore 忽略") {
		t.Fatalf("refusal does not name ignored files: %v", force)
	}
	if _, err := os.Stat(filepath.Join(ignored, ".env.local")); err != nil {
		t.Fatal("ignored file disappeared on refusal")
	}

	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: ignored, ConfirmIgnored: true}); err != nil {
		t.Fatalf("confirmed removal: %v", err)
	}
	if _, err := os.Stat(ignored); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("confirmed worktree still exists")
	}
}

func TestIgnoredSampleIsBounded(t *testing.T) {
	f := newFixture(t)
	if err := os.WriteFile(filepath.Join(f.repo, ".gitignore"), []byte(".env.local\nnode_modules/\ncache-*\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, f.repo, "add", "-A")
	git(t, f.repo, "commit", "-qm", "ignore caches")
	path := f.add("many")
	for i := 0; i < 8; i++ {
		if err := os.WriteFile(filepath.Join(path, fmt.Sprintf("cache-%d", i)), []byte("x\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e := entryOf(t, f.listed(t), path)
	if e.Ignored != 8 {
		t.Fatalf("ignored count = %d", e.Ignored)
	}
	if len(e.IgnoredSample) != 5 {
		t.Fatalf("ignored sample = %v", e.IgnoredSample)
	}
}

func TestSafeBatchSkipsIgnoredWorktreesUntilConfirmed(t *testing.T) {
	f := newFixture(t)
	ignoreSetup(t, f.repo)
	plain := f.add("plain")
	withIgnored := f.add("with-ignored")
	if err := os.WriteFile(filepath.Join(withIgnored, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := f.service()

	batch, err := svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{Paths: []string{plain, withIgnored}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Removed) != 1 || paths.Canonical(batch.Removed[0].Path) != paths.Canonical(plain) {
		t.Fatalf("first batch = %+v", batch)
	}
	if _, err := os.Stat(withIgnored); err != nil {
		t.Fatal("ignored worktree removed by the first batch")
	}

	batch, err = svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{IncludeIgnored: true, Paths: []string{withIgnored}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Removed) != 1 || paths.Canonical(batch.Removed[0].Path) != paths.Canonical(withIgnored) {
		t.Fatalf("second batch = %+v", batch)
	}
	if _, err := os.Stat(withIgnored); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("confirmed ignored worktree still exists")
	}
}

func TestRemoveRefusesOtherProjectsMainAndUnknownPaths(t *testing.T) {
	f := newFixture(t)
	clean := f.add("clean")
	svc := f.service()

	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: f.repo}); !errors.Is(err, ErrMainCheckout) {
		t.Fatalf("main checkout: %v", err)
	}
	other := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(other, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: other}); !errors.Is(err, ErrNotWorktree) {
		t.Fatalf("arbitrary dir: %v", err)
	}
	// A worktree of a different Project must not be removable through this one.
	otherRepo := filepath.Join(t.TempDir(), "other-repo")
	if err := os.MkdirAll(otherRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, otherRepo, "init", "-q", "-b", "main")
	git(t, otherRepo, "commit", "--allow-empty", "-qm", "base")
	otherWT := filepath.Join(t.TempDir(), "other-wt")
	git(t, otherRepo, "worktree", "add", "-q", "-b", "x", otherWT)
	otherProject, _, err := f.store.CreateProject("other", otherRepo)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: otherWT}); !errors.Is(err, ErrNotWorktree) {
		t.Fatalf("other project worktree: %v", err)
	}
	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: otherProject.ID, Path: clean}); !errors.Is(err, ErrNotWorktree) {
		t.Fatalf("foreign project: %v", err)
	}
}

func TestForceConfirmationAndRemoval(t *testing.T) {
	f := newFixture(t)
	dirty := f.add("dirty")
	if err := os.WriteFile(filepath.Join(dirty, "base.txt"), []byte("changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirty, "new.txt"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := f.service()

	_, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: dirty})
	var force *ForceRequired
	if !errors.As(err, &force) {
		t.Fatalf("expected ForceRequired, got %v", err)
	}
	if force.Entry.Tracked != 1 || force.Entry.Untracked != 1 || len(force.Entry.Changed) != 2 {
		t.Fatalf("force details: %+v", force.Entry)
	}
	if !strings.Contains(force.Error(), "未提交") && !strings.Contains(force.Error(), "改动") {
		t.Fatalf("force message: %v", force)
	}
	if _, err := os.Stat(dirty); err != nil {
		t.Fatal("refused removal must keep the directory")
	}
	res, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: dirty, Force: true})
	if err != nil || !res.Removed {
		t.Fatalf("forced removal: %+v %v", res, err)
	}
	if _, err := os.Stat(dirty); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("forced removal left the directory")
	}
}

func TestRemoveRefusesLockedAndRunningEvenWithForce(t *testing.T) {
	f := newFixture(t)
	locked := f.add("locked")
	git(t, f.repo, "worktree", "lock", locked)
	running := f.add("running")
	f.terminals = []Terminal{{ID: "term", Title: "shell", CWD: running, Alive: true}}
	svc := f.service()
	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: locked, Force: true}); !errors.Is(err, ErrLocked) {
		t.Fatalf("locked force: %v", err)
	}
	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: running, Force: true}); !errors.Is(err, ErrRunning) {
		t.Fatalf("running force: %v", err)
	}
	// A dead terminal does not block.
	f.terminals[0].Alive = false
	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: running}); err != nil {
		t.Fatalf("dead terminal blocked removal: %v", err)
	}
}

func TestRemoveMarksTaskAndRunsBeforeRemoveHook(t *testing.T) {
	f := newFixture(t)
	tasked := f.add("tasked")
	f.task("done-task", "done", tasked)
	var got BeforeRemoveRequest
	var after BeforeRemoveRequest
	f.hook = func(_ context.Context, req BeforeRemoveRequest) error {
		got = req
		return nil
	}
	f.after = func(_ context.Context, req BeforeRemoveRequest) { after = req }
	svc := f.service()
	res, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: tasked})
	if err != nil || len(res.Tasks) != 1 || res.Tasks[0] != "done-task" {
		t.Fatalf("remove: %+v %v", res, err)
	}
	if got.Path != tasked || got.Project != f.project.ID || got.Repo != f.repo || got.Branch != "tasked" {
		t.Fatalf("hook request: %+v", got)
	}
	if after.Path != tasked || after.Project != f.project.ID || after.Repo != f.repo {
		t.Fatalf("after-remove request: %+v", after)
	}
	b, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "done-task", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Worktree struct {
			RemovedAt *time.Time `json:"removed_at"`
		} `json:"worktree"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Worktree.RemovedAt == nil {
		t.Fatalf("task not marked: %s", b)
	}
	// A hook failure aborts the deletion.
	other := f.add("hookfail")
	f.hook = func(context.Context, BeforeRemoveRequest) error { return errors.New("archive failed") }
	svc = f.service()
	if _, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: other}); err == nil || !strings.Contains(err.Error(), "archive failed") {
		t.Fatalf("hook failure: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("hook failure removed the worktree")
	}
}

func TestDeleteBranchOnlyMerged(t *testing.T) {
	f := newFixture(t)
	mergedBranch := "merged"
	mergedPath := f.add(mergedBranch)
	f.commit(mergedBranch, "m.txt", "m\n")
	git(t, f.repo, "merge", "-q", "--ff-only", mergedBranch)

	unmergedBranch := "unmerged"
	unmergedPath := f.add(unmergedBranch)
	f.commit(unmergedBranch, "u.txt", "u\n")

	svc := f.service()
	res, err := svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: mergedPath, DeleteBranch: true})
	if err != nil || !res.BranchDeleted {
		t.Fatalf("merged branch: %+v %v", res, err)
	}
	if out := git(t, f.repo, "branch", "--list", mergedBranch); out != "" {
		t.Fatalf("branch still exists: %s", out)
	}

	res, err = svc.Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: unmergedPath, Force: true, DeleteBranch: true})
	if err != nil || res.BranchDeleted || !strings.Contains(res.BranchError, "未合入") {
		t.Fatalf("unmerged branch: %+v %v", res, err)
	}
	if out := git(t, f.repo, "branch", "--list", unmergedBranch); !strings.Contains(out, unmergedBranch) {
		t.Fatalf("unmerged branch was deleted: %s", out)
	}
	_ = mergedBranch
}

func TestDeleteBranchKeepsNewTipAfterRemoval(t *testing.T) {
	f := newFixture(t)
	wt := f.add("task")
	git(t, f.repo, "commit", "-q", "--allow-empty", "-m", "later")
	f.after = func(context.Context, BeforeRemoveRequest) {
		// Both commits are merged. Git's branch -d would accept either.
		git(t, f.repo, "branch", "-f", "task", "main")
	}
	res, err := f.service().Remove(t.Context(), RemoveRequest{Project: f.project.ID, Path: wt, DeleteBranch: true})
	if err != nil || !res.Removed || res.BranchDeleted || res.BranchError == "" {
		t.Fatalf("branch changed during removal: %+v, %v", res, err)
	}
	if git(t, f.repo, "rev-parse", "task") != git(t, f.repo, "rev-parse", "main") {
		t.Fatal("lost the new branch tip")
	}
}

func TestSafeRemoveAndPrune(t *testing.T) {
	f := newFixture(t)
	f.add("clean")
	dirty := f.add("dirty")
	if err := os.WriteFile(filepath.Join(dirty, "x.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.add("prunable")
	prunablePath := f.worktrees["prunable"]
	f.task("pruned-task", "done", prunablePath)
	if err := os.RemoveAll(prunablePath); err != nil {
		t.Fatal(err)
	}
	svc := f.service()

	batch, err := svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{Paths: []string{f.worktrees["clean"], dirty}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Removed) != 1 || len(batch.Failed) != 1 {
		t.Fatalf("safe batch: %+v", batch)
	}
	if _, err := os.Stat(f.worktrees["clean"]); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("safe worktree still exists")
	}
	if _, err := os.Stat(dirty); err != nil {
		t.Fatal("unsafe worktree was removed")
	}

	pr, err := svc.Prune(context.Background(), PruneRequest{Project: f.project.ID, Paths: []string{prunablePath}})
	if err != nil || pr.RemovedCount != 1 {
		t.Fatalf("prune: %+v %v", pr, err)
	}
	if out := git(t, f.repo, "worktree", "list", "--porcelain"); strings.Contains(out, prunablePath) {
		t.Fatalf("prunable still registered: %s", out)
	}
	b, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "pruned-task", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Worktree struct {
			RemovedAt *time.Time `json:"removed_at"`
		} `json:"worktree"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Worktree.RemovedAt == nil {
		t.Fatalf("pruned task not marked: %s", b)
	}
}

func TestDiskUsageTimeoutIsReported(t *testing.T) {
	f := newFixture(t)
	f.add("clean")
	f.sizeTO = 10 * time.Millisecond
	f.measure = func(ctx context.Context, _ string) (int64, error) {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	res := f.listed(t)
	e := entryOf(t, res, f.worktrees["clean"])
	if e.SizeBytes != nil || !strings.Contains(e.SizeNote, "超时") {
		t.Fatalf("size timeout: %+v", e)
	}
}

func TestTerminalReadFailureBlocksRemovalAndSafe(t *testing.T) {
	f := newFixture(t)
	path := f.add("clean")
	f.termErr = errors.New("ptyd down")
	res := f.listed(t)
	if e := entryOf(t, res, path); e.Safe {
		t.Fatalf("entry marked safe without terminal state: %+v", e)
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true}); !errors.Is(err, ErrTerminalsFail) {
		t.Fatalf("removal without terminal state: %v", err)
	}
}

func TestTaskRecordReadFailureBlocksRemovalAndSafe(t *testing.T) {
	f := newFixture(t)
	path := f.add("clean")
	stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom")
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	// A file where the task directory belongs makes the records unreadable.
	if err := os.WriteFile(filepath.Join(stateDir, "tasks"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	res := f.listed(t)
	if e := entryOf(t, res, path); e.Safe {
		t.Fatalf("entry marked safe without task state: %+v", e)
	}
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true}); !errors.Is(err, ErrTasksFail) {
		t.Fatalf("removal without task state: %v", err)
	}
}

func TestPruneMarksTasksWhoseGitRegistrationIsAlsoGone(t *testing.T) {
	f := newFixture(t)
	path := f.add("manual-removed")
	f.task("manual-task", "done", path)
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	// Simulate `git worktree remove`: the directory is gone and git no longer
	// lists it as a prunable worktree.
	git(t, f.repo, "worktree", "prune")
	svc := f.service()
	// Marking a task whose registration is already gone needs no git step.
	pr, err := svc.Prune(context.Background(), PruneRequest{Project: f.project.ID, Paths: []string{path}})
	if err != nil || pr.RemovedCount != 1 {
		t.Fatalf("prune: %+v %v", pr, err)
	}
	b, err := os.ReadFile(filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "manual-task", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var meta struct {
		Worktree struct {
			RemovedAt *time.Time `json:"removed_at"`
		} `json:"worktree"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Worktree.RemovedAt == nil {
		t.Fatalf("task not marked: %s", b)
	}
}

func TestRemoveRefusesAQueuedTaskWorktree(t *testing.T) {
	f := newFixture(t)
	path := f.add("queued")
	f.task("queued-task", "queued", path)
	// A queued task will start in this checkout as soon as its slot or
	// dependency frees; force must not overtake it.
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path, Force: true}); !errors.Is(err, ErrRunning) {
		t.Fatalf("queued worktree removal: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("queued task's checkout was deleted: %v", err)
	}
}

func TestRemoveWaitsForWorktreeCreationOrReuse(t *testing.T) {
	f := newFixture(t)
	path := f.add("clean")
	unlock, err := providers.LockWorktreeMutation(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: path})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("removal did not wait for the mutation lock: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("removal after unlock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("removal did not resume after the lock was released")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("worktree still present: %v", err)
	}
}

func TestRemoveWaitsForRepoMutationLockBeforePathExists(t *testing.T) {
	t.Run("single_repo_blocks_on_repo_lock", func(t *testing.T) {
		f := newFixture(t)
		wt := filepath.Join(f.wts, "pending-single")

		unlock, err := providers.LockWorktreeMutation(f.repo)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := f.service().Remove(context.Background(), RemoveRequest{
				Project: f.project.ID,
				Path:    wt,
				Force:   true,
			})
			done <- err
		}()

		select {
		case err := <-done:
			unlock()
			t.Fatalf("removal did not wait for repo lock before path existed: %v", err)
		case <-time.After(150 * time.Millisecond):
		}

		// Simulate task creation: git worktree add happens before the task record is written.
		git(t, f.repo, "worktree", "add", "-q", "-b", "pending-single", wt)
		select {
		case err := <-done:
			unlock()
			t.Fatalf("removal raced before task record was written: %v", err)
		case <-time.After(150 * time.Millisecond):
		}

		f.task("creating-single", "running", wt)
		unlock()

		select {
		case err := <-done:
			if !errors.Is(err, ErrRunning) {
				t.Fatalf("removal after unlock = %v, want ErrRunning", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("removal did not resume after repo lock release")
		}
		if _, err := os.Stat(wt); err != nil {
			t.Fatalf("newly created worktree was deleted: %v", err)
		}
	})

	t.Run("multi_repo_relocks_on_repo_and_reruns_lookup", func(t *testing.T) {
		f := newFixture(t)
		repo2 := filepath.Join(t.TempDir(), "repo2")
		if err := os.MkdirAll(repo2, 0700); err != nil {
			t.Fatal(err)
		}
		git(t, repo2, "init", "-q", "-b", "main")
		if err := os.WriteFile(filepath.Join(repo2, "base.txt"), []byte("base2\n"), 0600); err != nil {
			t.Fatal(err)
		}
		git(t, repo2, "add", "-A")
		git(t, repo2, "commit", "-qm", "base2")
		if _, _, err := f.store.AddProjectRoot(f.project.ID, repo2); err != nil {
			t.Fatal(err)
		}

		wt := filepath.Join(f.wts, "pending-multi")
		unlock, err := providers.LockWorktreeMutation(repo2)
		if err != nil {
			t.Fatal(err)
		}

		// Pause the first lookup right after Remove acquires its initial lock on the
		// non-existent req.Path key so we deterministically exercise the multi-repo
		// re-lock path when git worktree add lands before the task record is written.
		inFirstLookup := make(chan struct{})
		proceedFirstLookup := make(chan struct{})
		lookupCalls := 0
		svc := New(Options{
			Store: f.store,
			Terminals: func() ([]Terminal, error) {
				lookupCalls++
				if lookupCalls == 1 {
					close(inFirstLookup)
					<-proceedFirstLookup
				}
				return nil, nil
			},
			Occupants: f.occupants,
		})

		done := make(chan error, 1)
		go func() {
			_, err := svc.Remove(context.Background(), RemoveRequest{
				Project: f.project.ID,
				Path:    wt,
				Force:   true,
			})
			done <- err
		}()

		select {
		case <-inFirstLookup:
		case <-time.After(5 * time.Second):
			unlock()
			t.Fatal("timed out waiting for Remove to enter initial lookup")
		}

		git(t, repo2, "worktree", "add", "-q", "-b", "pending-multi", wt)
		close(proceedFirstLookup)

		select {
		case err := <-done:
			unlock()
			t.Fatalf("multi-repo removal did not re-lock on repo2: %v", err)
		case <-time.After(200 * time.Millisecond):
		}

		dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", "creating-multi")
		if err := os.MkdirAll(dir, 0700); err != nil {
			unlock()
			t.Fatal(err)
		}
		meta := map[string]any{
			"id": "creating-multi", "name": "任务 creating-multi", "cli": "claude", "engine": "claude", "autonomy": "full",
			"workdir": wt, "status": "running", "created": time.Now().UTC().Format(time.RFC3339Nano),
			"worktree": map[string]any{"repo": repo2, "branch": "pending-multi", "base": "main", "path": wt},
		}
		b, _ := json.Marshal(meta)
		if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
			unlock()
			t.Fatal(err)
		}
		unlock()

		select {
		case err := <-done:
			if !errors.Is(err, ErrRunning) {
				t.Fatalf("multi-repo removal after unlock = %v, want ErrRunning", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("multi-repo removal did not resume after repo2 lock release")
		}
		if lookupCalls != 2 {
			t.Fatalf("lookup calls = %d, want 2 (initial + re-run under repo lock)", lookupCalls)
		}
		if _, err := os.Stat(wt); err != nil {
			t.Fatalf("multi-repo newly created worktree was deleted: %v", err)
		}
	})
}

func (f *fixture) adoptedTask(id, status, path string) {
	f.t.Helper()
	dir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom", "tasks", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		f.t.Fatal(err)
	}
	meta := map[string]any{
		"id": id, "name": "任务 " + id, "cli": "claude", "engine": "claude", "autonomy": "full",
		"workdir": path, "status": status, "created": time.Now().UTC().Format(time.RFC3339Nano),
		"worktree": map[string]any{"repo": f.repo, "branch": "adopted", "base": "main", "path": path, "adopted": true},
	}
	b, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), b, 0600); err != nil {
		f.t.Fatal(err)
	}
}

func TestPruneWaitsForRepoMutationLock(t *testing.T) {
	for _, kind := range []string{"registered_stale", "unregistered_missing_task"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			wt := f.add("stale-locked")
			if kind == "unregistered_missing_task" {
				f.task("unreg-task", "done", wt)
			}
			if err := os.RemoveAll(wt); err != nil {
				t.Fatal(err)
			}
			if kind == "unregistered_missing_task" {
				git(t, f.repo, "worktree", "prune")
			}

			unlock, err := providers.LockWorktreeMutation(f.repo)
			if err != nil {
				t.Fatal(err)
			}
			type result struct {
				pr  PruneResult
				err error
			}
			done := make(chan result, 1)
			go func() {
				pr, err := f.service().Prune(context.Background(), PruneRequest{
					Project: f.project.ID,
					Paths:   []string{wt},
				})
				done <- result{pr, err}
			}()

			select {
			case r := <-done:
				unlock()
				t.Fatalf("prune did not wait for repo mutation lock: %+v %v", r.pr, r.err)
			case <-time.After(300 * time.Millisecond):
			}
			unlock()

			select {
			case r := <-done:
				if r.err != nil || r.pr.RemovedCount != 1 {
					t.Fatalf("prune after unlock = %+v, err=%v", r.pr, r.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("prune did not resume after repo mutation lock was released")
			}
			if kind == "registered_stale" {
				if list := git(t, f.repo, "worktree", "list", "--porcelain"); strings.Contains(list, wt) {
					t.Fatalf("stale registration still present: %s", list)
				}
			} else {
				task, err := providers.ReadTask("unreg-task")
				if err != nil || task.Worktree == nil || task.Worktree.RemovedAt == nil {
					t.Fatalf("unregistered task not marked removed: %+v, %v", task, err)
				}
			}
		})
	}
}

func TestPruneScopesResultsToRequestedPathsAndRechecksUnderLock(t *testing.T) {
	t.Run("unrequested_unregistered_tasks_do_not_pollute_results", func(t *testing.T) {
		f := newFixture(t)
		wantedWT := f.add("wanted-stale")
		otherWT := f.add("other-unreg")
		otherAdoptedWT := f.add("other-adopted")
		f.task("other-task", "done", otherWT)
		f.adoptedTask("other-adopted-task", "done", otherAdoptedWT)

		if err := os.RemoveAll(wantedWT); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(otherWT); err != nil {
			t.Fatal(err)
		}
		git(t, f.repo, "worktree", "remove", otherWT)
		if err := os.RemoveAll(otherAdoptedWT); err != nil {
			t.Fatal(err)
		}
		git(t, f.repo, "worktree", "remove", otherAdoptedWT)

		pr, err := f.service().Prune(context.Background(), PruneRequest{
			Project: f.project.ID,
			Paths:   []string{wantedWT},
		})
		if err != nil {
			t.Fatal(err)
		}
		if pr.RemovedCount != 1 || len(pr.Failed) != 0 {
			t.Fatalf("prune polluted by unrequested tasks: %+v", pr)
		}
		if len(pr.Repos) != 1 || len(pr.Repos[0].Removed) != 1 || paths.Canonical(pr.Repos[0].Removed[0]) != paths.Canonical(wantedWT) {
			t.Fatalf("repo removed = %+v, want only %s", pr.Repos, wantedWT)
		}
		// Documented BG80-01 backfill still marks non-adopted unregistered task metadata.
		otherTask, err := providers.ReadTask("other-task")
		if err != nil || otherTask.Worktree == nil || otherTask.Worktree.RemovedAt == nil {
			t.Fatalf("other-task should be backfilled with removed_at: %+v, %v", otherTask, err)
		}
		// Unrequested adopted task must remain unmarked and not pollute Failed.
		adoptedTask, err := providers.ReadTask("other-adopted-task")
		if err != nil || adoptedTask.Worktree == nil || adoptedTask.Worktree.RemovedAt != nil {
			t.Fatalf("adopted task must not be marked removed: %+v, %v", adoptedTask, err)
		}
	})

	t.Run("reappeared_dir_under_lock_is_not_marked_removed", func(t *testing.T) {
		f := newFixture(t)
		wt := f.add("reappear")
		f.task("reappear-task", "done", wt)
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}
		git(t, f.repo, "worktree", "prune")

		unlock, err := providers.LockWorktreeMutation(f.repo)
		if err != nil {
			t.Fatal(err)
		}
		type result struct {
			pr  PruneResult
			err error
		}
		done := make(chan result, 1)
		go func() {
			pr, err := f.service().Prune(context.Background(), PruneRequest{
				Project: f.project.ID,
				Paths:   []string{wt},
			})
			done <- result{pr, err}
		}()

		// Give Prune time to pass the fast-path Lstat and block on the repo lock.
		time.Sleep(150 * time.Millisecond)
		if err := os.MkdirAll(wt, 0700); err != nil {
			unlock()
			t.Fatal(err)
		}
		unlock()

		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("prune err = %v", r.err)
			}
			if r.pr.RemovedCount != 0 || len(r.pr.Failed) != 1 || !strings.Contains(r.pr.Failed[0].Error, ErrNotStaleRecord.Error()) {
				t.Fatalf("reappeared prune result = %+v, want ErrNotStaleRecord", r.pr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("prune timed out after unlock")
		}
		task, err := providers.ReadTask("reappear-task")
		if err != nil || task.Worktree == nil || task.Worktree.RemovedAt != nil {
			t.Fatalf("reappeared task was wrongly marked removed: %+v, %v", task, err)
		}
	})
}

func TestPruneProtectsTaskAdoptedWorktreesAndFailsClosedOnTaskReadError(t *testing.T) {
	t.Run("registered_task_adopted", func(t *testing.T) {
		f := newFixture(t)
		wt := f.add("task-adopted-reg")
		f.adoptedTask("adopted-reg", "done", wt)
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}

		pr, err := f.service().Prune(context.Background(), PruneRequest{
			Project: f.project.ID,
			Paths:   []string{wt},
		})
		if err != nil {
			t.Fatal(err)
		}
		if pr.RemovedCount != 0 || len(pr.Failed) != 1 || !strings.Contains(pr.Failed[0].Error, ErrAdopted.Error()) {
			t.Fatalf("prune of task-adopted registered worktree = %+v, want ErrAdopted", pr)
		}
		if list := git(t, f.repo, "worktree", "list", "--porcelain"); !strings.Contains(list, wt) {
			t.Fatalf("task-adopted git registration was pruned: %s", list)
		}
		task, err := providers.ReadTask("adopted-reg")
		if err != nil || task.Worktree == nil || task.Worktree.RemovedAt != nil {
			t.Fatalf("task-adopted record was marked removed: %+v, %v", task, err)
		}
	})

	t.Run("unregistered_task_adopted", func(t *testing.T) {
		f := newFixture(t)
		wt := f.add("task-adopted-unreg")
		f.adoptedTask("adopted-unreg", "done", wt)
		git(t, f.repo, "worktree", "remove", wt)

		pr, err := f.service().Prune(context.Background(), PruneRequest{
			Project: f.project.ID,
			Paths:   []string{wt},
		})
		if err != nil {
			t.Fatal(err)
		}
		if pr.RemovedCount != 0 || len(pr.Failed) != 1 || !strings.Contains(pr.Failed[0].Error, ErrAdopted.Error()) {
			t.Fatalf("prune of task-adopted unregistered worktree = %+v, want ErrAdopted", pr)
		}
		task, err := providers.ReadTask("adopted-unreg")
		if err != nil || task.Worktree == nil || task.Worktree.RemovedAt != nil {
			t.Fatalf("task-adopted record was marked removed: %+v, %v", task, err)
		}
	})

	t.Run("list_tasks_error_fails_closed", func(t *testing.T) {
		f := newFixture(t)
		wt := f.add("unreadable-tasks")
		if err := os.RemoveAll(wt); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "loom")
		if err := os.MkdirAll(stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stateDir, "tasks"), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := f.service().Prune(context.Background(), PruneRequest{
			Project: f.project.ID,
			Paths:   []string{wt},
		}); !errors.Is(err, ErrTasksFail) {
			t.Fatalf("prune with unreadable tasks = %v, want ErrTasksFail", err)
		}
		if list := git(t, f.repo, "worktree", "list", "--porcelain"); !strings.Contains(list, wt) {
			t.Fatalf("git registration was pruned despite ListTasks error: %s", list)
		}
	})
}
