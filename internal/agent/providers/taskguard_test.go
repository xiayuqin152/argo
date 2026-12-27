package providers

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// One rule per row, on unified-diff text: added lines only, with their new
// line numbers; a removed skip is no finding. Mutations: count removed
// lines, drop a rule, or lose the hunk's line numbers → red.
func TestGuardRules(t *testing.T) {
	diff := `diff --git a/x_test.go b/x_test.go
--- a/x_test.go
+++ b/x_test.go
@@ -10,3 +10,5 @@ func TestA(t *testing.T) {
 	a := 1
+	t.Skip("flaky")
-	t.Skip("old")
 	b := 2
+	// cleanup //nolint:errcheck
+	run() //nolint
diff --git a/web/a.test.mjs b/web/a.test.mjs
--- a/web/a.test.mjs
+++ b/web/a.test.mjs
@@ -1,2 +1,4 @@
+it.skip('later', () => {});
+xdescribe('off', () => {});
 test('x', () => {});
+// eslint-disable-next-line no-console
diff --git a/py/test_a.py b/py/test_a.py
--- a/py/test_a.py
+++ b/py/test_a.py
@@ -3 +3,2 @@
+@pytest.mark.skip(reason="later")
 def test_a():
diff --git a/src/lib.rs b/src/lib.rs
--- a/src/lib.rs
+++ b/src/lib.rs
@@ -7 +7,2 @@
+#[ignore]
 fn slow() {}
diff --git a/web/b.ts b/web/b.ts
--- a/web/b.ts
+++ b/web/b.ts
@@ -1 +1,2 @@
+// @ts-ignore
 const x: number = y;
diff --git a/web/stream.js b/web/stream.js
--- a/web/stream.js
+++ b/web/stream.js
@@ -1 +1,2 @@
+reader.skip(4);
 done();
`
	var got []string
	for _, h := range guardFindings(diff) {
		got = append(got, h.Rule+" "+h.Path+":"+strconv.Itoa(h.Line))
	}
	want := []string{
		"skip x_test.go:11", "lint x_test.go:13", "lint x_test.go:14",
		"skip web/a.test.mjs:1", "skip web/a.test.mjs:2", "lint web/a.test.mjs:4",
		"skip py/test_a.py:3", "skip src/lib.rs:7", "lint web/b.ts:1",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A deleted test file, and assertions removed net from a test file; a moved
// test file and assertions that were only rewritten are no finding.
func TestGuardDeletedTestsAndAssertions(t *testing.T) {
	diff := `diff --git a/old_test.go b/old_test.go
deleted file mode 100644
--- a/old_test.go
+++ /dev/null
@@ -1,2 +0,0 @@
-package x
-func TestOld(t *testing.T) {}
diff --git a/a_test.go b/b_test.go
similarity index 100%
rename from a_test.go
rename to b_test.go
diff --git a/c_test.go b/c_test.go
--- a/c_test.go
+++ b/c_test.go
@@ -1,4 +1,2 @@
-	assert.Equal(t, 1, got)
-	require.NoError(t, err)
-	if got != 2 { t.Fatalf("got %d", got) }
+	assert.Equal(t, 2, got)
diff --git a/d_test.go b/d_test.go
--- a/d_test.go
+++ b/d_test.go
@@ -1 +1 @@
-	assert.Equal(t, 1, got)
+	assert.Equal(t, 3, got)
diff --git a/lib.go b/lib.go
--- a/lib.go
+++ b/lib.go
@@ -1 +0,0 @@
-	assert(x)
`
	var got []string
	for _, h := range guardFindings(diff) {
		got = append(got, h.Rule+" "+h.Path+" "+h.Text)
	}
	if strings.Join(got, "\n") != "deleted old_test.go 删除了测试文件\nassert c_test.go 净删除 2 行断言" {
		t.Fatalf("%q", got)
	}
}

// The real git diff of a task worktree: committed, staged, unstaged and
// untracked changes against the base, read once each (nothing counted
// twice), with paths that hold glob characters and multibyte text.
// Mutation: read committed and uncommitted layers separately → a skip that
// is committed and then moved shows twice → red.
func TestTaskGuardReadsTheWorktree(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	write := func(dir, name, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(repo, "a[1]_test.go", "package a\n")
	write(repo, "测试_test.go", "package a\nfunc TestB(t *testing.T) {\n}\n")
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "base")
	base := gitFixture(t, repo, "rev-parse", "HEAD")
	wt := filepath.Join(t.TempDir(), "wt")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "task", wt, base)
	write(wt, "测试_test.go", "package a\nfunc TestB(t *testing.T) {\n\tt.Skip(\"x\")\n}\n")
	gitFixture(t, wt, "commit", "-qam", "skip")
	write(wt, "测试_test.go", "package a\n\nfunc TestB(t *testing.T) {\n\tt.Skip(\"x\")\n}\n") // unstaged: the skip moves down a line
	gitFixture(t, wt, "rm", "-q", "a[1]_test.go")                                            // staged deletion
	write(wt, "web/new.js", "// eslint-disable\n")                                           // untracked
	g := taskGuard(&TaskWorktree{Repo: repo, Branch: "task", Path: wt, BaseCommit: base})
	var got []string
	for _, h := range g.Hits {
		got = append(got, h.Rule+" "+h.Path+":"+strconv.Itoa(h.Line))
	}
	if g.Error != "" || strings.Join(got, ",") != "deleted a[1]_test.go:0,skip 测试_test.go:4,lint web/new.js:1" {
		t.Fatalf("%+v %q", g, got)
	}
	if s := GuardSummary(&g); s != "新增 1 处跳过测试、1 处 lint 忽略，删除 1 个测试文件" {
		t.Fatalf("summary %q", s)
	}
}

// task wait returns the guard with the result: it holds an ended worktree
// task until its live runner recorded the scan, not a cancelled one, and not
// once the runner is gone. `task wait --any` sorts tasks by TaskReady, which
// holds the same way. Mutations: drop guardPending from waitTasks or from
// TaskReady → red.
func TestWaitHoldsForTheGuard(t *testing.T) {
	if isolate(t) {
		return
	}
	dir := taskTestEnvironment(t)
	for _, c := range []struct {
		name   string
		status string
		runner int
		guard  *TaskGuard
		holds  bool
	}{
		{"not scanned, live runner", TaskDone, os.Getpid(), nil, true},
		{"scanned", TaskDone, os.Getpid(), &TaskGuard{Hits: []GuardHit{}}, false},
		{"cancelled", TaskCancelled, os.Getpid(), nil, false},
		{"runner gone", TaskDone, exitedTaskPID(t), nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := "g-" + filepath.Base(t.Name())
			done := time.Now()
			writeTaskFixture(t, TaskMeta{ID: id, CLI: "dscc", Engine: "claude", Workdir: dir, Status: c.status, Created: done, Finished: &done,
				Worktree: &TaskWorktree{Repo: dir, Branch: "b", Path: dir}, RunnerPID: c.runner, RunnerStart: ProcessStart(c.runner), Guard: c.guard,
				Coordination: &TaskCoordination{Messages: []TaskMessage{}, NativeComplete: true},
				Report:       &TaskReport{Status: "done", Summary: "ok", Verified: []VerifiedStep{{Cmd: "x", OK: true}}}}, "p")
			_, err := WaitTaskResults([]string{id}, 300*time.Millisecond)
			if held := err == ErrWaitTimeout; held != c.holds {
				t.Fatalf("held=%v err=%v", held, err)
			}
			if TaskReady(mustRead(t, id), false) == c.holds {
				t.Fatalf("TaskReady=%v, want %v", c.holds, !c.holds)
			}
		})
	}
}

// BG450-01 for guard findings: a long added line is cut to 200 runes; a
// token the cut lands in is masked first, so no prefix of it is kept.
// Mutation: plain model.Clip in guardFindings → red.
func TestGuardHitTextMasksBeforeCutting(t *testing.T) {
	const token = "ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	line := `	t.Skip("` + strings.Repeat("x", 180) + `") // ` + token
	hits := guardFindings("diff --git a/x_test.go b/x_test.go\n--- a/x_test.go\n+++ b/x_test.go\n@@ -1 +1,2 @@\n a\n+" + line + "\n")
	if len(hits) != 1 || strings.Contains(hits[0].Text, "ghp_") || !strings.HasPrefix(hits[0].Text, `t.Skip("x`) {
		t.Fatalf("hits %+v", hits)
	}
}

// BG496-02: inside a hunk, a removed `-- comment` line reads `--- comment`
// and an added `++ y` line reads `+++ y`; neither is a file header. Only the
// lines between `diff --git` and the first `@@` are.
// Mutation: match ---/+++ anywhere → red.
func TestGuardHeadersOnlyBeforeTheFirstHunk(t *testing.T) {
	hits := guardFindings(`diff --git a/q_test.sql b/q_test.sql
--- a/q_test.sql
+++ b/q_test.sql
@@ -1,3 +1,3 @@
--- old note
 SELECT 1;
-assert_eq(1, 1);
+++ y
`)
	if len(hits) != 1 || hits[0].Rule != GuardAssert || hits[0].Path != "q_test.sql" {
		t.Fatalf("hits %+v", hits)
	}
}

// BG497-01: untracked files are read within a per-file and a total byte
// budget; the rest is listed as 「超出扫描预算，未读取」, never read. The whole scan has
// a time limit and says when it ran out. Mutations: drop either budget, or
// the deadline → red.
func TestTaskGuardBoundsUntrackedFiles(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	repo := newGitRepo(t)
	base := gitFixture(t, repo, "rev-parse", "HEAD")
	wt := filepath.Join(t.TempDir(), "wt")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "task", wt, base)
	skip := "t.Skip(\"x\")\n"
	for name, body := range map[string]string{
		"a_test.go": skip,                           // read (12 of the 30 bytes)
		"b_test.go": skip + strings.Repeat("/", 20), // over the per-file 24
		"c_test.go": skip + strings.Repeat("/", 10), // fits alone, not with a (34 > 30)
	} {
		if err := os.WriteFile(filepath.Join(wt, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	oldFile, oldTotal := guardFileBytes, guardTotalBytes
	guardFileBytes, guardTotalBytes = 24, 100
	t.Cleanup(func() { guardFileBytes, guardTotalBytes = oldFile, oldTotal })
	// Keep the total roomy once, so the per-file limit is tested independently.
	g := taskGuard(&TaskWorktree{Repo: repo, Branch: "task", Path: wt, BaseCommit: base})
	if g.Error != "" || len(g.Hits) != 2 || strings.Join(g.Unscanned, ",") != "b_test.go" {
		t.Fatalf("per-file budget: %+v", g)
	}
	guardTotalBytes = 30
	g = taskGuard(&TaskWorktree{Repo: repo, Branch: "task", Path: wt, BaseCommit: base})
	if g.Error != "" || len(g.Hits) != 1 || g.Hits[0].Path != "a_test.go" || strings.Join(g.Unscanned, ",") != "b_test.go,c_test.go" {
		t.Fatalf("%+v", g)
	}
	if s := GuardSummary(&g); !strings.Contains(s, "2 个未跟踪文件超出扫描预算，未读取") {
		t.Fatalf("summary %q", s)
	}
	oldTimeout := guardTimeout
	guardTimeout = time.Nanosecond
	t.Cleanup(func() { guardTimeout = oldTimeout })
	if g := taskGuard(&TaskWorktree{Repo: repo, Branch: "task", Path: wt, BaseCommit: base}); !strings.Contains(g.Error, "没有扫完") {
		t.Fatalf("deadline: %+v", g)
	}
}

// Regression for taskguard-ignores-adopted-worktree-live-merge-base:
// Adopted worktrees always populate w.BaseCommit via planAdoptedWorktree, yet
// taskGuard must compute the live merge-base under guardTimeout (resolving
// w.Base in w.Repo so detached-HEAD main checkouts and same-named tags work),
// fall back to w.BaseCommit when w.Base is deleted, respect guardTimeout without
// falling back, and leave non-adopted worktrees pinned to w.BaseCommit.
func TestTaskGuardAdoptedWorktreeUsesLiveMergeBase(t *testing.T) {
	if isolate(t) {
		return
	}
	taskTestEnvironment(t)
	writeFile := func(dir, name, text string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// 1) Adopted worktree rebased onto an updated main whose upstream commits
	// contain guard patterns (t.Skip, // nolint): taskGuard must scan against
	// the live merge-base, not stale w.BaseCommit, while still flagging real
	// worker guard hits.
	repo := newGitRepo(t)
	gitFixture(t, repo, "branch", "-M", "main")
	c0 := gitFixture(t, repo, "rev-parse", "refs/heads/main")
	wt := filepath.Join(t.TempDir(), "adopted-rebase")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/adopt-rebase", wt, "refs/heads/main")
	adopted, err := planAdoptedWorktree(wt, "main")
	if err != nil {
		t.Fatal(err)
	}
	if adopted.BaseCommit != c0 || !adopted.Adopted {
		t.Fatalf("planAdoptedWorktree = %+v, want Adopted=true BaseCommit=%s", adopted, c0)
	}
	// Advance main with upstream guard lines and create a same-named tag at c0.
	gitFixture(t, repo, "tag", "main", c0)
	writeFile(repo, "upstream_test.go", "package u\nfunc TestU(t *testing.T) { t.Skip(\"upstream\") }\n")
	writeFile(repo, "upstream.go", "package u\nvar x = 1 // nolint\n")
	gitFixture(t, repo, "add", "-A")
	gitFixture(t, repo, "commit", "-qm", "upstream commits")
	// Rebase adopted worktree onto new main and add clean worker change.
	gitFixture(t, wt, "rebase", "-q", "refs/heads/main")
	writeFile(wt, "worker.go", "package u\nfunc Clean() int { return 1 }\n")
	gitFixture(t, wt, "add", "-A")
	gitFixture(t, wt, "commit", "-qm", "clean worker commit")

	g := taskGuard(adopted)
	if g.Error != "" || len(g.Hits) != 0 {
		t.Fatalf("rebased adopted worktree with same-named base tag got false hits: %+v", g)
	}
	// Adding a real worker guard hit on top of the rebased branch IS caught.
	writeFile(wt, "worker_test.go", "package u\nfunc TestW(t *testing.T) { t.Skip(\"worker\") }\n")
	gitFixture(t, wt, "add", "-A")
	gitFixture(t, wt, "commit", "-qm", "worker skip")
	g = taskGuard(adopted)
	if g.Error != "" || len(g.Hits) != 1 || g.Hits[0].Rule != GuardSkip || g.Hits[0].Path != "worker_test.go" {
		t.Fatalf("rebased adopted worktree real hit: %+v", g)
	}

	// 2) Non-adopted worktree stays pinned to w.BaseCommit even when Base moves.
	nonAdopted := *adopted
	nonAdopted.Adopted = false
	gPinned := taskGuard(&nonAdopted)
	if gPinned.Error != "" || len(gPinned.Hits) < 3 {
		t.Fatalf("non-adopted worktree must stay pinned to BaseCommit (seeing upstream + worker hits): %+v", gPinned)
	}

	// 3) Adopted worktree with deleted base ref falls back to w.BaseCommit.
	gitFixture(t, repo, "branch", "temp-base", "refs/heads/main")
	wtDel := filepath.Join(t.TempDir(), "adopted-delbase")
	gitFixture(t, repo, "worktree", "add", "-q", "-b", "feat/delbase", wtDel, "refs/heads/temp-base")
	adoptedDel, err := planAdoptedWorktree(wtDel, "temp-base")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(wtDel, "del_test.go", "package u\nfunc TestD(t *testing.T) { t.Skip(\"del\") }\n")
	gitFixture(t, wtDel, "add", "-A")
	gitFixture(t, wtDel, "commit", "-qm", "del skip")
	gitFixture(t, repo, "branch", "-D", "--", "temp-base")
	gDel := taskGuard(adoptedDel)
	if gDel.Error != "" || len(gDel.Hits) != 1 || gDel.Hits[0].Path != "del_test.go" {
		t.Fatalf("adopted worktree with deleted base ref must fall back to BaseCommit: %+v", gDel)
	}

	// 4) Adopted worktree whose main repo is detached (w.Base == "HEAD"):
	// w.Base must resolve in w.Repo (not w.Path) so committed changes are scanned.
	repoDet := newGitRepo(t)
	gitFixture(t, repoDet, "checkout", "-q", "--detach", "HEAD")
	wtDet := filepath.Join(t.TempDir(), "adopted-detached")
	gitFixture(t, repoDet, "worktree", "add", "-q", "-b", "feat/det", wtDet, "HEAD")
	adoptedDet, err := planAdoptedWorktree(wtDet, "")
	if err != nil {
		t.Fatal(err)
	}
	if adoptedDet.Base != "HEAD" {
		t.Fatalf("expected Base=HEAD on detached main repo, got %q", adoptedDet.Base)
	}
	writeFile(wtDet, "det_test.go", "package u\nfunc TestDet(t *testing.T) { t.Skip(\"det\") }\n")
	gitFixture(t, wtDet, "add", "-A")
	gitFixture(t, wtDet, "commit", "-qm", "committed skip on detached main")
	gDet := taskGuard(adoptedDet)
	if gDet.Error != "" || len(gDet.Hits) != 1 || gDet.Hits[0].Path != "det_test.go" {
		t.Fatalf("adopted worktree with w.Base=HEAD missed committed guard hit: %+v", gDet)
	}

	// 5) Timeout on adopted worktree must return timeout error, never silently fall back to BaseCommit.
	oldTimeout := guardTimeout
	guardTimeout = time.Nanosecond
	t.Cleanup(func() { guardTimeout = oldTimeout })
	if gTO := taskGuard(adopted); !strings.Contains(gTO.Error, "没有扫完") {
		t.Fatalf("adopted worktree timeout must return timeout error: %+v", gTO)
	}
}
