package worktrees

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"loom/internal/gitx"
	"loom/internal/paths"
)

// commitAt commits in dir with both dates set to when.
func commitAt(t *testing.T, dir, file string, when time.Time) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(file+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-A")
	cmd := exec.Command("git", "-C", dir, "commit", "-qm", file)
	stamp := when.Format(time.RFC3339)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=fixture", "GIT_AUTHOR_EMAIL=fixture@invalid", "GIT_COMMITTER_NAME=fixture",
		"GIT_COMMITTER_EMAIL=fixture@invalid", "GIT_AUTHOR_DATE="+stamp, "GIT_COMMITTER_DATE="+stamp)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("commit: %v\n%s", err, out)
	}
}

// W-07: 「陈旧可删」 is the existing safe judgement plus StaleAge without a
// commit or a directory change. It may only narrow the safe set: uncommitted,
// untracked, unpushed (not merged), ignored, locked, running or recently
// touched worktrees are never part of the batch, and a worktree that stops
// being stale between list and removal is kept.
func TestStaleBatchRemovesOnlyOldSafeWorktrees(t *testing.T) {
	f := newFixture(t)
	ignoreSetup(t, f.repo)
	real := time.Now()
	later := real.Add(StaleAge + 24*time.Hour)

	clean := f.add("clean")
	tracked := f.add("tracked")
	if err := os.WriteFile(filepath.Join(tracked, "base.txt"), []byte("edited\n"), 0600); err != nil {
		t.Fatal(err)
	}
	untracked := f.add("untracked")
	if err := os.WriteFile(filepath.Join(untracked, "new.txt"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unpushed := f.add("unpushed")
	f.commit("unpushed", "local.txt", "only here\n")
	ignored := f.add("ignored")
	if err := os.WriteFile(filepath.Join(ignored, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	locked := f.add("locked")
	git(t, f.repo, "worktree", "lock", locked)
	running := f.add("running")
	f.terminals = []Terminal{{ID: "term", Title: "shell", CWD: running, Alive: true}}
	// Created before the recent commit below: merged, clean, old commit, but its directory changed 10 days before `later`.
	recentDir := f.add("recent-dir")
	if err := os.Chtimes(recentDir, later.Add(-10*24*time.Hour), later.Add(-10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Merged, clean, but committed 10 days before `later`.
	recentCommit := f.add("recent-commit")
	commitAt(t, recentCommit, "recent.txt", later.Add(-10*24*time.Hour))
	git(t, f.repo, "merge", "-q", "--ff-only", "recent-commit")

	f.now = func() time.Time { return later }
	res := f.listed(t)
	stale := map[string]bool{}
	for _, e := range res.Worktrees {
		if e.Stale && !e.Safe {
			t.Fatalf("stale but not safe: %+v", e)
		}
		if e.Stale {
			stale[paths.Canonical(e.Path)] = true
		}
	}
	if want := map[string]bool{paths.Canonical(clean): true, paths.Canonical(ignored): true}; len(stale) != len(want) || !stale[paths.Canonical(clean)] || !stale[paths.Canonical(ignored)] {
		t.Fatalf("stale set = %v, want clean and ignored", stale)
	}
	if e := entryOf(t, res, recentCommit); !e.Safe {
		t.Fatalf("recent-commit fixture should be safe: %+v", e)
	}
	if e := entryOf(t, res, recentDir); !e.Safe {
		t.Fatalf("recent-dir fixture should be safe: %+v", e)
	}

	// Even with every path confirmed, only the stale one goes.
	var all []string
	for _, e := range res.Worktrees {
		all = append(all, e.Path)
	}
	batch, err := f.service().RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{StaleOnly: true, Paths: all}))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Removed) != 1 || paths.Canonical(batch.Removed[0].Path) != paths.Canonical(clean) || len(batch.Failed) != len(all)-1 {
		t.Fatalf("stale batch = %+v", batch)
	}
	for _, kept := range []string{tracked, untracked, unpushed, ignored, locked, running, recentCommit, recentDir} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s removed by the stale batch: %v", kept, err)
		}
	}
	if got := git(t, tracked, "status", "--porcelain"); got != "M base.txt" {
		t.Fatalf("tracked change lost: %q", got)
	}
	if got := git(t, unpushed, "log", "-1", "--format=%s"); got != "unpushed change" {
		t.Fatalf("unpushed commit lost: %q", got)
	}

	// The removal re-checks staleness under the lock: a safe worktree that is
	// not stale (now) is refused even when asked for directly.
	if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: recentCommit, RequireStale: true}); !errors.Is(err, ErrNotStale) {
		t.Fatalf("recent commit with RequireStale: %v", err)
	}
	if _, err := os.Stat(recentCommit); err != nil {
		t.Fatal("recent-commit removed")
	}

	// With the real clock nothing in the fixture is stale.
	f.now = nil
	for _, e := range f.listed(t).Worktrees {
		if e.Stale {
			t.Fatalf("stale with the real clock: %+v", e)
		}
	}
	if (&Service{}).idle(time.Time{}) {
		t.Fatal("an unknown time counts as idle")
	}
}

// W-06: the listing reads worktrees concurrently but never more than
// describeWorkers at once.
func TestListDescribesConcurrentlyWithABound(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 3*describeWorkers; i++ {
		f.add("wt-" + string(rune('a'+i)))
	}
	svc := f.service()
	var active, peak atomic.Int32
	var mu sync.Mutex
	svc.onDescribe = func() {
		n := active.Add(1)
		mu.Lock()
		if n > peak.Load() {
			peak.Store(n)
		}
		mu.Unlock()
		time.Sleep(40 * time.Millisecond)
		active.Add(-1)
	}
	res, err := svc.List(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Worktrees) != 3*describeWorkers+1 {
		t.Fatalf("listed %d", len(res.Worktrees))
	}
	if p := peak.Load(); p < 2 || p > describeWorkers {
		t.Fatalf("peak concurrent describes = %d, want 2..%d", p, describeWorkers)
	}
	// Order stays repo, main first, then path.
	if !res.Worktrees[0].Main {
		t.Fatalf("main not first: %+v", res.Worktrees[0])
	}
	for i := 2; i < len(res.Worktrees); i++ {
		if res.Worktrees[i-1].Path > res.Worktrees[i].Path {
			t.Fatalf("order broken at %d", i)
		}
	}
}

// W-06 grouping: a `<repo>/main` checkout with worktrees is shown under the
// Project root's own label (discover names it <repo>), not as "main".
func TestRepoNameComesFromTheRootLabel(t *testing.T) {
	f := newFixture(t)
	base := t.TempDir()
	m := filepath.Join(base, "repos", "alpha", "main")
	git(t, base, "init", "-q", "-b", "main", m)
	git(t, m, "commit", "-q", "--allow-empty", "-m", "x")
	// Only the main checkout is registered; its worktree is found by git.
	git(t, m, "worktree", "add", "-q", "-b", "a1", filepath.Join(base, "repos", "alpha", "worktrees", "a1"))
	wt := filepath.Join(base, "repos", "beta", "worktrees", "t1")
	bm := filepath.Join(base, "repos", "beta", "main")
	git(t, base, "init", "-q", "-b", "main", bm)
	git(t, bm, "commit", "-q", "--allow-empty", "-m", "x")
	git(t, bm, "worktree", "add", "-q", "-b", "t1", wt)
	for _, p := range []string{m, wt} {
		if _, _, err := f.store.AddProjectRoot(f.project.ID, p); err != nil {
			t.Fatal(err)
		}
	}
	res := f.listed(t)
	names := map[string]string{}
	for _, r := range res.Repos {
		names[paths.Canonical(r.Path)] = r.Name
	}
	if names[paths.Canonical(m)] != "alpha" || names[paths.Canonical(bm)] != "beta" || names[paths.Canonical(f.repo)] != "repo" {
		t.Fatalf("repo names = %v", names)
	}
	if e := entryOf(t, res, wt); e.RepoName != "beta" {
		t.Fatalf("worktree row repoName = %q", e.RepoName)
	}
}

// WS-1: the batch removes only the paths the user confirmed. A worktree that
// became safe (or holds ignored files) after the dialog was read is never
// part of it, includeIgnored applies to the listed paths only, and a listed
// path that is no longer safe is reported, not skipped silently.
func TestSafeBatchRemovesOnlyConfirmedPaths(t *testing.T) {
	f := newFixture(t)
	ignoreSetup(t, f.repo)
	a := f.add("a")
	b := f.add("b")
	x := f.add("x")
	if err := os.WriteFile(filepath.Join(x, ".env.local"), []byte("secret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dirty := f.add("dirty")
	svc := f.service()
	exists := func(p string) bool { _, err := os.Stat(p); return err == nil }

	if _, err := svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{})); !errors.Is(err, ErrInvalid) {
		t.Fatalf("batch without paths: %v", err)
	}
	// The user confirmed A only; B is safe and X is safe with ignored files.
	batch, err := svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{Paths: []string{a}, IncludeIgnored: true}))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Removed) != 1 || paths.Canonical(batch.Removed[0].Path) != paths.Canonical(a) || len(batch.Failed) != 0 {
		t.Fatalf("batch = %+v", batch)
	}
	if !exists(b) || !exists(x) || !exists(filepath.Join(x, ".env.local")) {
		t.Fatal("an unconfirmed worktree was removed")
	}
	// A listed path that got a change since the list was read is reported.
	if err := os.WriteFile(filepath.Join(dirty, "new.txt"), []byte("new\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// X without includeIgnored is reported too, never removed silently.
	batch, err = svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{Paths: []string{dirty, x, filepath.Join(f.wts, "nope")}}))
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Removed) != 0 || len(batch.Failed) != 3 {
		t.Fatalf("batch = %+v", batch)
	}
	if !exists(dirty) || !exists(x) {
		t.Fatal("unsafe or unconfirmed-ignored worktree removed")
	}
	batch, err = svc.RemoveSafe(context.Background(), f.project.ID, f.withHeads(BatchOptions{Paths: []string{x}, IncludeIgnored: true}))
	if err != nil || len(batch.Removed) != 1 || exists(x) {
		t.Fatalf("confirmed ignored batch = %+v %v", batch, err)
	}
	if !exists(b) {
		t.Fatal("b removed")
	}
}

// WS-2: a commit made while the archive hook runs keeps the worktree.
func TestRemoveKeepsAWorktreeThatMovedDuringTheHook(t *testing.T) {
	f := newFixture(t)
	wt := f.add("moving")
	git(t, wt, "checkout", "-q", "--detach")
	f.hook = func(context.Context, BeforeRemoveRequest) error {
		if err := os.WriteFile(filepath.Join(wt, "late.txt"), []byte("late\n"), 0600); err != nil {
			return err
		}
		git(t, wt, "add", "-A")
		git(t, wt, "commit", "-qm", "late work")
		return nil
	}
	_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt})
	var changed *ChangedSinceConfirm
	if !errors.As(err, &changed) {
		t.Fatalf("remove after a commit in the hook: %v", err)
	}
	if got := git(t, wt, "log", "-1", "--format=%s"); got != "late work" {
		t.Fatalf("late commit lost: %q", got)
	}
}

// BG80-01: stale records are cleared one by one and only when confirmed. A
// record whose HEAD commit no ref contains is kept unless rescued (then a
// refs/argo/rescue/ ref keeps the commit), a record whose directory came back
// after the list was read is kept, and a failed rescue leaves nothing behind
// and can be retried.
func TestPruneClearsOnlyConfirmedRecords(t *testing.T) {
	f := newFixture(t)
	gone := func(branch string) string {
		p := f.add(branch)
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	confirmed := gone("confirmed")
	unconfirmed := gone("unconfirmed")
	// Glob characters in the directory name (branch names cannot hold them).
	glob := filepath.Join(f.wts, "wt-[1]*?")
	git(t, f.repo, "worktree", "add", "-q", "-b", "glob", glob)
	if err := os.RemoveAll(glob); err != nil {
		t.Fatal(err)
	}
	detached := f.add("detached")
	git(t, detached, "checkout", "-q", "--detach")
	f.commit("detached", "only.txt", "only here\n")
	lost := git(t, detached, "rev-parse", "HEAD")
	git(t, f.repo, "branch", "-q", "-D", "detached")
	if err := os.RemoveAll(detached); err != nil {
		t.Fatal(err)
	}
	// git still calls it prunable (no .git file), but the directory holds data.
	recreated := gone("recreated")
	if err := os.MkdirAll(recreated, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(recreated, "data.txt"), []byte("keep\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// A detached HEAD that an Argo ref already holds (rescued earlier).
	held := f.add("held")
	git(t, held, "checkout", "-q", "--detach")
	f.commit("held", "held.txt", "held\n")
	git(t, f.repo, "update-ref", "refs/argo/rescue/held-earlier", git(t, held, "rev-parse", "HEAD"))
	git(t, f.repo, "branch", "-q", "-D", "held")
	if err := os.RemoveAll(held); err != nil {
		t.Fatal(err)
	}
	moved := f.add("moved")
	away := moved + "-away"
	if err := os.Rename(moved, away); err != nil {
		t.Fatal(err)
	}
	// A symlinked spelling of the worktrees directory (like macOS /tmp).
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(f.wts, alias); err != nil {
		t.Fatal(err)
	}
	viaAlias := filepath.Join(alias, filepath.Base(confirmed))

	res := f.listed(t)
	if !entryOf(t, res, detached).Unreferenced || entryOf(t, res, unconfirmed).Unreferenced {
		t.Fatalf("unreferenced flags: %+v", res.Worktrees)
	}
	if !entryOf(t, res, moved).Prunable {
		t.Fatal("moved record should be stale when listed")
	}
	// Between confirmation and execution the moved directory comes back.
	if err := os.Rename(away, moved); err != nil {
		t.Fatal(err)
	}
	svc := f.service()
	for _, bad := range []PruneRequest{{Project: f.project.ID}, {Project: f.project.ID, Paths: []string{confirmed}, Rescue: []string{detached}}} {
		if _, err := svc.Prune(context.Background(), bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	// The rescue ref name is taken by another commit: the rescue fails.
	git(t, f.repo, "update-ref", rescueRef(detached, lost), git(t, f.repo, "rev-parse", "main"))
	pr, err := svc.Prune(context.Background(), PruneRequest{Project: f.project.ID, Paths: []string{viaAlias, glob, held, detached, moved, recreated, f.repo}, Rescue: []string{detached}})
	if err != nil {
		t.Fatal(err)
	}
	failed := map[string]string{}
	for _, x := range pr.Failed {
		failed[paths.Canonical(x.Path)] = x.Error
	}
	registered := git(t, f.repo, "worktree", "list", "--porcelain")
	has := func(p string) bool { return strings.Contains(registered, "worktree "+p+"\n") }
	if pr.RemovedCount != 3 || has(confirmed) || has(glob) || has(held) || !has(unconfirmed) || !has(detached) || !has(moved) || !has(recreated) || len(failed) != 4 ||
		failed[paths.Canonical(detached)] == "" || !strings.Contains(failed[paths.Canonical(moved)], ErrNotStaleRecord.Error()) ||
		!strings.Contains(failed[paths.Canonical(recreated)], ErrNotStaleRecord.Error()) || failed[paths.Canonical(f.repo)] == "" {
		t.Fatalf("prune = %+v\n%s", pr, registered)
	}
	for _, keep := range []string{filepath.Join(moved, "base.txt"), filepath.Join(recreated, "data.txt")} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("a directory that came back was touched: %v", err)
		}
	}
	// Without rescue the unreferenced record is kept; with the conflicting
	// ref gone the retry saves the commit and clears it.
	pr, err = svc.Prune(context.Background(), PruneRequest{Project: f.project.ID, Paths: []string{detached}})
	if err != nil || len(pr.Failed) != 1 || !strings.Contains(pr.Failed[0].Error, ErrUnreferenced.Error()) {
		t.Fatalf("unrescued prune = %+v %v", pr, err)
	}
	git(t, f.repo, "update-ref", "-d", rescueRef(detached, lost))
	pr, err = svc.Prune(context.Background(), PruneRequest{Project: f.project.ID, Paths: []string{detached}, Rescue: []string{detached}})
	if err != nil || pr.RemovedCount != 1 || len(pr.Rescued) != 1 {
		t.Fatalf("rescued prune = %+v %v", pr, err)
	}
	if got := git(t, f.repo, "rev-parse", pr.Rescued[0].Ref); got != lost {
		t.Fatalf("rescue ref = %s, want %s", got, lost)
	}
	if ref := rescueRef(glob, lost); ref != "refs/argo/rescue/wt--1-"+lost[:8] {
		t.Fatalf("rescue ref name for %q: %s", glob, ref)
	} else {
		git(t, f.repo, "check-ref-format", ref)
	}
}

// BG150-01: the archive hook can run for a while. A terminal or Agent opened
// in the worktree meanwhile, or new uncommitted files (even with force, which
// the user confirmed for the files listed before), keep the worktree.
func TestRemoveRechecksAfterTheArchiveHook(t *testing.T) {
	cases := []struct {
		name  string
		force bool
		hook  func(f *fixture, wt string)
		want  func(error) bool
	}{
		{"terminal opened", true, func(f *fixture, wt string) {
			f.terminals = []Terminal{{ID: "t", Title: "agent", CwdNow: wt, Alive: true, AgentRun: "r1"}}
		}, func(err error) bool { return errors.Is(err, ErrRunning) }},
		{"terminals unreadable", true, func(f *fixture, wt string) { f.termErr = errors.New("ptyd down") },
			func(err error) bool { return errors.Is(err, ErrTerminalsFail) }},
		{"new file while forcing", true, func(f *fixture, wt string) {
			if err := os.WriteFile(filepath.Join(wt, "新[1]*?.txt"), []byte("new\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}, func(err error) bool { var c *ChangedSinceConfirm; return errors.As(err, &c) && c.Entry.Untracked == 2 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			ignoreSetup(t, f.repo)
			wt := f.add("wt")
			if err := os.WriteFile(filepath.Join(wt, "seen.txt"), []byte("seen\n"), 0600); err != nil {
				t.Fatal(err)
			}
			f.hook = func(context.Context, BeforeRemoveRequest) error { c.hook(f, wt); return nil }
			_, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: c.force, ConfirmIgnored: true})
			if !c.want(err) {
				t.Fatalf("remove: %v", err)
			}
			if _, err := os.Stat(filepath.Join(wt, "seen.txt")); err != nil {
				t.Fatal("worktree removed")
			}
			// Retry once the state is settled: the hook no longer changes anything.
			f.terminals, f.termErr, f.hook = nil, nil, nil
			if _, err := f.service().Remove(context.Background(), RemoveRequest{Project: f.project.ID, Path: wt, Force: true}); err != nil {
				t.Fatalf("retry: %v", err)
			}
		})
	}
}

// FT139-01: commits saved by the confirmed prune are listed, can become a
// worktree again and can be deleted; each action works only on the commit
// the user saw, and only on refs/argo/rescue/.
func TestRescuedCommitsListCheckoutDelete(t *testing.T) {
	f := newFixture(t)
	gone := f.add("fix-skip")
	git(t, gone, "checkout", "-q", "--detach")
	f.commit("fix-skip", "only.txt", "only here\n")
	lost := git(t, gone, "rev-parse", "HEAD")
	git(t, f.repo, "branch", "-q", "-D", "fix-skip")
	other := f.add("other")
	git(t, other, "checkout", "-q", "--detach")
	f.commit("other", "o.txt", "o\n")
	git(t, f.repo, "branch", "-q", "-D", "other")
	for _, p := range []string{gone, other} {
		if err := os.RemoveAll(p); err != nil {
			t.Fatal(err)
		}
	}
	svc := f.service()
	if _, err := svc.Prune(context.Background(), PruneRequest{Project: f.project.ID, Paths: []string{gone, other}, Rescue: []string{gone, other}}); err != nil {
		t.Fatal(err)
	}
	all := f.listed(t).Rescued
	var list []Rescued
	for _, r := range all {
		if r.Worktree == "fix-skip" {
			list = append(list, r)
		}
	}
	if len(all) != 2 || len(list) != 1 || list[0].Commit != lost || list[0].Worktree != "fix-skip" || list[0].Ahead != 1 || list[0].Subject != "fix-skip change" || list[0].Time.IsZero() {
		t.Fatalf("rescued = %+v", list)
	}
	r := list[0]
	if got, err := svc.RescuedFor(context.Background(), f.project.ID, f.repo, gone); err != nil || len(got) != 1 || got[0].Ref != r.Ref {
		t.Fatalf("RescuedFor = %+v %v", got, err)
	}
	// Not a saved commit, a bad branch name, an existing directory: refused,
	// nothing created.
	if _, err := svc.CheckoutRescued(context.Background(), CheckoutRequest{Project: f.project.ID, Repo: f.repo, Ref: "refs/heads/main", Commit: lost, Branch: "x"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("branch ref: %v", err)
	}
	if _, err := svc.CheckoutRescued(context.Background(), CheckoutRequest{Project: f.project.ID, Repo: f.repo, Ref: r.Ref, Commit: lost, Branch: "a[1]*?"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad branch: %v", err)
	}
	busy := filepath.Join(f.wts, "busy")
	if err := os.MkdirAll(busy, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CheckoutRescued(context.Background(), CheckoutRequest{Project: f.project.ID, Repo: f.repo, Ref: r.Ref, Commit: lost, Branch: "fix-skip", Path: busy}); err == nil {
		t.Fatal("checkout over an existing directory")
	}
	if out := git(t, f.repo, "branch", "--list", "fix-skip"); out != "" {
		t.Fatalf("a failed checkout left a branch: %q", out)
	}
	// The ref moved after the list was read: neither checkout nor delete.
	git(t, f.repo, "update-ref", r.Ref, git(t, f.repo, "rev-parse", "main"))
	if _, err := svc.CheckoutRescued(context.Background(), CheckoutRequest{Project: f.project.ID, Repo: f.repo, Ref: r.Ref, Commit: lost, Branch: "fix-skip"}); !errors.Is(err, ErrRescueMoved) {
		t.Fatalf("moved ref checkout: %v", err)
	}
	if err := svc.DeleteRescued(context.Background(), f.project.ID, f.repo, r.Ref, lost); !errors.Is(err, ErrRescueMoved) {
		t.Fatalf("moved ref delete: %v", err)
	}
	git(t, f.repo, "update-ref", r.Ref, lost)
	// Retry: the worktree comes back with the commit; the saved ref stays.
	path, err := svc.CheckoutRescued(context.Background(), CheckoutRequest{Project: f.project.ID, Repo: f.repo, Ref: r.Ref, Commit: lost, Branch: "fix-skip", Path: gone})
	if err != nil || path != gone || git(t, gone, "rev-parse", "HEAD") != lost || git(t, gone, "rev-parse", "--abbrev-ref", "HEAD") != "fix-skip" {
		t.Fatalf("checkout: %q %v", path, err)
	}
	if err := svc.DeleteRescued(context.Background(), f.project.ID, f.repo, r.Ref, lost); err != nil {
		t.Fatal(err)
	}
	if left := f.listed(t).Rescued; len(left) != 1 || left[0].Worktree != "other" {
		t.Fatalf("after delete: %+v", left)
	}
}

func TestListPrunableParityAndNoProbes(t *testing.T) {
	f := newFixture(t)
	_ = f.add("alive-wt")
	goneBranch := f.add("gone-branch")
	goneDetached := filepath.Join(f.wts, "gone-detached")
	git(t, f.repo, "worktree", "add", "-q", "--detach", goneDetached)
	if err := os.WriteFile(filepath.Join(goneDetached, "orphan.txt"), []byte("x\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, goneDetached, "add", "orphan.txt")
	git(t, goneDetached, "commit", "-qm", "unreferenced")
	if err := os.RemoveAll(goneBranch); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(goneDetached); err != nil {
		t.Fatal(err)
	}

	listed, err := f.service().List(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	var want []Entry
	for _, e := range listed.Worktrees {
		if !e.Main && (e.Prunable || e.Missing) {
			want = append(want, e)
		}
	}

	var probesCalled atomic.Int32
	strict := New(Options{
		Store: f.store,
		Terminals: func() ([]Terminal, error) {
			probesCalled.Add(1)
			return nil, errors.New("Terminals should not be called by ListPrunable")
		},
		Occupants: func(context.Context, []string, []int) (map[string][]Occupant, error) {
			probesCalled.Add(1)
			return nil, errors.New("Occupants should not be called by ListPrunable")
		},
		Protect: func(context.Context, []string) map[string]Protection {
			probesCalled.Add(1)
			return nil
		},
		SetupBusy: func(string) (bool, error) {
			probesCalled.Add(1)
			return false, nil
		},
		ReadStatus: func(context.Context, string, int, int) (gitx.WorkTreeStatus, error) {
			probesCalled.Add(1)
			return gitx.WorkTreeStatus{}, nil
		},
		Measure: func(context.Context, string) (int64, error) {
			probesCalled.Add(1)
			return 0, nil
		},
	})
	got, err := strict.ListPrunable(context.Background(), f.project.ID)
	if err != nil {
		t.Fatalf("ListPrunable failed: %v", err)
	}
	if probesCalled.Load() != 0 {
		t.Fatalf("ListPrunable invoked %d probe/measure callbacks, want 0", probesCalled.Load())
	}
	if len(got) != len(want) || len(got) != 2 {
		t.Fatalf("ListPrunable count = %d, want %d (got=%+v want=%+v)", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i].Repo != want[i].Repo ||
			got[i].Path != want[i].Path ||
			got[i].Branch != want[i].Branch ||
			got[i].Head != want[i].Head ||
			got[i].Missing != want[i].Missing ||
			got[i].Prunable != want[i].Prunable ||
			got[i].Unreferenced != want[i].Unreferenced {
			t.Fatalf("entry[%d] mismatch:\n got=%+v\nwant=%+v", i, got[i], want[i])
		}
	}
	// Verify goneDetached is marked Unreferenced while goneBranch is not.
	for _, e := range got {
		switch paths.Canonical(e.Path) {
		case paths.Canonical(goneDetached):
			if !e.Unreferenced {
				t.Fatalf("expected detached missing worktree to be Unreferenced: %+v", e)
			}
		case paths.Canonical(goneBranch):
			if e.Unreferenced {
				t.Fatalf("expected branch missing worktree to be referenced: %+v", e)
			}
		}
	}
}

func TestRemoveSafeSkipsMeasureAndNonWantedProtect(t *testing.T) {
	f := newFixture(t)
	wt1 := f.add("safe-one")
	wt2 := f.add("safe-two")
	head1 := git(t, wt1, "rev-parse", "HEAD")

	var measureCalls atomic.Int32
	f.measure = func(context.Context, string) (int64, error) {
		measureCalls.Add(1)
		return 123, nil
	}
	var mu sync.Mutex
	var protectedSeen []string
	f.protect = func(_ context.Context, list []string) map[string]Protection {
		mu.Lock()
		protectedSeen = append(protectedSeen, list...)
		mu.Unlock()
		return map[string]Protection{}
	}

	batch, err := f.service().RemoveSafe(context.Background(), f.project.ID, BatchOptions{
		Paths:         []string{wt1},
		ExpectedHeads: map[string]string{wt1: head1},
	})
	if err != nil {
		t.Fatalf("RemoveSafe failed: %v", err)
	}
	if len(batch.Removed) != 1 || len(batch.Failed) != 0 {
		t.Fatalf("unexpected batch result: %+v", batch)
	}
	if measureCalls.Load() != 0 {
		t.Fatalf("RemoveSafe must skip Measure, got %d calls", measureCalls.Load())
	}
	wantKey := protectionKey(wt1)
	unwantedKey := protectionKey(wt2)
	for _, p := range protectedSeen {
		if p == unwantedKey {
			t.Fatalf("Protect was called for non-wanted path %q: %v", unwantedKey, protectedSeen)
		}
		if p != wantKey {
			t.Fatalf("unexpected Protect path %q, want only %q", p, wantKey)
		}
	}
	if len(protectedSeen) == 0 {
		t.Fatal("expected Protect to be called for wanted path")
	}
	if _, err := os.Stat(wt2); err != nil {
		t.Fatalf("non-wanted worktree wt2 must remain: %v", err)
	}
}

func TestListOrphanUnbornHeadsAndRepoBase(t *testing.T) {
	// Test RepoBase across origin/HEAD, main, master, and none.
	base := t.TempDir()
	// 1. Only master.
	masterRepo := filepath.Join(base, "master-only")
	if err := os.MkdirAll(masterRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, masterRepo, "init", "-q", "-b", "master")
	git(t, masterRepo, "commit", "-q", "--allow-empty", "-m", "m")
	wantMaster := git(t, masterRepo, "rev-parse", "HEAD")
	name, sha, err := RepoBase(context.Background(), masterRepo)
	if err != nil || name != "master" || sha != wantMaster {
		t.Fatalf("RepoBase(master-only) = (%q, %q, %v), want (master, %s, nil)", name, sha, err, wantMaster)
	}

	// 2. origin/HEAD pointing to origin/develop.
	originRepo := filepath.Join(base, "origin-head")
	if err := os.MkdirAll(originRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, originRepo, "init", "-q", "-b", "develop")
	git(t, originRepo, "commit", "-q", "--allow-empty", "-m", "d")
	wantDev := git(t, originRepo, "rev-parse", "HEAD")
	git(t, originRepo, "update-ref", "refs/remotes/origin/develop", wantDev)
	git(t, originRepo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/develop")
	name, sha, err = RepoBase(context.Background(), originRepo)
	if err != nil || name != "origin/develop" || sha != wantDev {
		t.Fatalf("RepoBase(origin/HEAD) = (%q, %q, %v), want (origin/develop, %s, nil)", name, sha, err, wantDev)
	}

	// 3. No default base (only custom branch).
	customRepo := filepath.Join(base, "custom")
	if err := os.MkdirAll(customRepo, 0700); err != nil {
		t.Fatal(err)
	}
	git(t, customRepo, "init", "-q", "-b", "custom")
	git(t, customRepo, "commit", "-q", "--allow-empty", "-m", "c")
	if _, _, err := RepoBase(context.Background(), customRepo); err == nil {
		t.Fatal("RepoBase(custom) expected error when no origin/HEAD, main, or master")
	}

	// 4. List with an orphan-history branch and an unborn worktree (all-zero HEAD).
	f := newFixture(t)
	orphanCommit := filepath.Join(f.wts, "orphan-commit")
	git(t, f.repo, "worktree", "add", "-q", "--detach", orphanCommit)
	git(t, orphanCommit, "checkout", "-q", "--orphan", "orphan-committed")
	if err := os.WriteFile(filepath.Join(orphanCommit, "o.txt"), []byte("o\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, orphanCommit, "add", "o.txt")
	git(t, orphanCommit, "commit", "-qm", "orphan root")

	unborn := filepath.Join(f.wts, "unborn-wt")
	git(t, f.repo, "worktree", "add", "-q", "--detach", unborn)
	git(t, unborn, "checkout", "-q", "--orphan", "orphan-unborn")

	res := f.listed(t)
	eOrphan := entryOf(t, res, orphanCommit)
	if eOrphan.Merged || eOrphan.Ahead == 0 || eOrphan.LastCommit.IsZero() {
		t.Fatalf("orphan committed worktree: want unmerged, ahead>0, LastCommit set, got %+v", eOrphan)
	}
	eUnborn := entryOf(t, res, unborn)
	if eUnborn.Head != "" || eUnborn.Merged || !eUnborn.LastCommit.IsZero() {
		t.Fatalf("unborn worktree: want empty Head, unmerged, and zero LastCommit, got %+v", eUnborn)
	}
	// batchCommitTimes with empty/zero/missing inputs returns empty non-nil map or handles cleanly.
	if m := batchCommitTimes(context.Background(), f.repo, []string{"", "0000000000000000000000000000000000000000"}); m == nil || len(m) != 0 {
		t.Fatalf("batchCommitTimes(zero/empty) = %v, want empty non-nil map", m)
	}
}

func TestUnbornWorktreePrecheckListPrunableAndPrune(t *testing.T) {
	f := newFixture(t)
	unborn := filepath.Join(f.wts, "unborn-wt")
	git(t, f.repo, "worktree", "add", "-q", "--detach", unborn)
	git(t, unborn, "checkout", "-q", "--orphan", "orphan-unborn")

	svc := f.service()
	ctx := context.Background()

	// While on disk, Precheck treats the unborn worktree as having no HEAD and
	// does not invoke git merge-tree or git diff on an all-zero OID.
	pre, err := svc.Precheck(ctx, f.project.ID, "")
	if err != nil {
		t.Fatalf("Precheck failed: %v", err)
	}
	var unbornCheck *MergeCheck
	for i := range pre.Merges {
		if paths.Canonical(pre.Merges[i].Path) == paths.Canonical(unborn) {
			unbornCheck = &pre.Merges[i]
			break
		}
	}
	if unbornCheck == nil {
		t.Fatalf("Precheck missing unborn worktree %s: %+v", unborn, pre.Merges)
	}
	if unbornCheck.Head != "" || unbornCheck.Error != "工作树没有 HEAD" || unbornCheck.Clean {
		t.Fatalf("unborn Precheck MergeCheck = %+v, want Head=\"\" Error=%q Clean=false", *unbornCheck, "工作树没有 HEAD")
	}
	for _, w := range pre.Warnings {
		if strings.Contains(w, unborn) || strings.Contains(w, "git diff") {
			t.Fatalf("unexpected Precheck warning for unborn worktree: %v", pre.Warnings)
		}
	}

	// Remove the unborn worktree directory so Git marks its registration prunable.
	if err := os.RemoveAll(unborn); err != nil {
		t.Fatal(err)
	}

	listed, err := svc.List(ctx, f.project.ID)
	if err != nil {
		t.Fatalf("List failed: %v", err)
	}
	eList := entryOf(t, listed, unborn)
	if !eList.Prunable || !eList.Missing || eList.Head != "" || eList.Unreferenced {
		t.Fatalf("List unborn prunable entry = %+v, want Prunable=true Missing=true Head=\"\" Unreferenced=false", eList)
	}

	prunable, err := svc.ListPrunable(ctx, f.project.ID)
	if err != nil {
		t.Fatalf("ListPrunable failed: %v", err)
	}
	if len(prunable) != 1 || paths.Canonical(prunable[0].Path) != paths.Canonical(unborn) {
		t.Fatalf("ListPrunable = %+v, want only %s", prunable, unborn)
	}
	if !prunable[0].Prunable || !prunable[0].Missing || prunable[0].Head != "" || prunable[0].Unreferenced {
		t.Fatalf("ListPrunable unborn entry = %+v, want Prunable=true Missing=true Head=\"\" Unreferenced=false", prunable[0])
	}

	// Prune must remove the stale unborn worktree registration without Rescue.
	pruned, err := svc.Prune(ctx, PruneRequest{Project: f.project.ID, Paths: []string{unborn}})
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	if len(pruned.Failed) != 0 || pruned.RemovedCount != 1 || len(pruned.Rescued) != 0 {
		t.Fatalf("Prune result = %+v, want RemovedCount=1 Failed=0 Rescued=0", pruned)
	}

	afterPrunable, err := svc.ListPrunable(ctx, f.project.ID)
	if err != nil {
		t.Fatalf("ListPrunable after Prune failed: %v", err)
	}
	if len(afterPrunable) != 0 {
		t.Fatalf("ListPrunable after Prune = %+v, want empty", afterPrunable)
	}
}
